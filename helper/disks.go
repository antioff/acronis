package main

// Работа с дисками: список, снятие в .tib, запись архива на диск. Нужны права root.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/atdt/untib/internal/tib"
	"github.com/atdt/untib/internal/tibw"
	"github.com/atdt/untib/internal/used"
)

func sys(parts ...string) string {
	b, _ := os.ReadFile(filepath.Join(append([]string{"/sys/block"}, parts...)...))
	return strings.TrimSpace(string(b))
}

func sysNum(parts ...string) int64 {
	n, _ := strconv.ParseInt(sys(parts...), 10, 64)
	return n
}

// unescape убирает \040 из /proc/self/mountinfo.
func unescape(s string) string {
	for _, r := range [][2]string{{`\040`, " "}, {`\011`, "\t"}, {`\012`, "\n"}, {`\134`, `\`}} {
		s = strings.ReplaceAll(s, r[0], r[1])
	}
	return s
}

type mount struct {
	Dir string `json:"dir"`
	RO  bool   `json:"ro"`
}

// mounts: номер устройства "8:1" -> куда подключено.
func mounts() map[string][]mount {
	out := map[string][]mount{}
	b, _ := os.ReadFile("/proc/self/mountinfo")
	for line := range strings.Lines(string(b)) {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		dev := f[2]
		if strings.HasPrefix(dev, "0:") { // btrfs и ntfs-3g: по имени устройства
			var st unix.Stat_t
			if i := slices.Index(f, "-"); i > 0 && i+2 < len(f) && unix.Stat(unescape(f[i+2]), &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFBLK {
				dev = fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev))
			}
		}
		out[dev] = append(out[dev], mount{unescape(f[4]), slices.Contains(strings.Split(f[5], ","), "ro")})
	}
	return out
}

// uses: кто держит раздел или диск: точки подключения, swap, LVM и RAID поверх.
func uses(name string, dir ...string) (m []mount, other []string) {
	path := filepath.Join(append([]string{"/sys/block"}, dir...)...)
	dev, _ := os.ReadFile(filepath.Join(path, "dev"))
	m = mounts()[strings.TrimSpace(string(dev))]
	if b, err := os.ReadFile("/proc/swaps"); err == nil {
		for line := range strings.Lines(string(b)) {
			if strings.HasPrefix(line, "/dev/"+name+" ") || strings.HasPrefix(line, "/dev/"+name+"\t") {
				other = append(other, "swap")
			}
		}
	}
	holders, _ := os.ReadDir(filepath.Join(path, "holders"))
	for _, h := range holders {
		label := h.Name()
		if n := sys(h.Name(), "dm", "name"); n != "" {
			label = n
		}
		other = append(other, label)
	}
	return
}

func partNames(disk string) []string {
	var out []string
	entries, _ := os.ReadDir("/sys/block/" + disk)
	for _, e := range entries {
		if sys(disk, e.Name(), "partition") != "" {
			out = append(out, e.Name())
		}
	}
	slices.SortFunc(out, func(a, b string) int { return int(sysNum(disk, a, "partition") - sysNum(disk, b, "partition")) })
	return out
}

func diskModel(name string) string {
	return strings.Join(strings.Fields(sys(name, "device", "vendor")+" "+sys(name, "device", "model")), " ")
}

func (s *session) disks(context.Context, request) (msg, error) {
	list := []msg{}
	entries, _ := os.ReadDir("/sys/block")
	for _, e := range entries {
		n := e.Name()
		if size := sysNum(n, "size"); size == 0 || slices.ContainsFunc([]string{"ram", "zram", "loop", "fd", "sr", "dm-", "md", "nbd"},
			func(p string) bool { return strings.HasPrefix(n, p) }) {
			continue
		}
		parts := []msg{}
		m, busy := uses(n, n)
		parts = append(parts, msg{"name": n, "num": 0, "mounts": m, "busy": busy})
		for _, p := range partNames(n) {
			m, busy := uses(p, n, p)
			parts = append(parts, msg{"name": p, "num": sysNum(n, p, "partition"), "mounts": m, "busy": busy,
				"size": sysNum(n, p, "size") * 512})
		}
		list = append(list, msg{"path": "/dev/" + n, "model": diskModel(n), "size": sysNum(n, "size") * 512,
			"serial": sys(n, "device", "serial"), "ro": sys(n, "ro") == "1", "removable": sys(n, "removable") == "1",
			"usb": usb(n), "parts": parts})
	}
	// Для проверок: файлы образов вместо дисков.
	for _, f := range filepath.SplitList(os.Getenv("ACRONIS_TEST_DISKS")) {
		if st, err := os.Stat(f); err == nil {
			list = append(list, msg{"path": f, "model": "Проверочный диск", "size": st.Size(), "serial": "", "ro": false, "removable": false,
				"usb": false, "parts": []msg{{"name": filepath.Base(f), "num": 0, "mounts": nil, "busy": nil}}})
		}
	}
	return msg{"disks": list, "root": os.Geteuid() == 0}, nil
}

func usb(name string) bool {
	p, _ := filepath.EvalSymlinks("/sys/block/" + name)
	return strings.Contains(p, "/usb")
}

// device: открытый диск или файл образа.
type device struct {
	*os.File
	sector, sectors int64
	block           bool
	name            string      // sda, у файла пусто
	data            io.ReaderAt // содержимое диска в VHD, иначе nil
}

func (d *device) ReadAt(p []byte, off int64) (int, error) {
	if d.data != nil {
		return d.data.ReadAt(p, off)
	}
	return d.File.ReadAt(p, off)
}

// foreign узнаёт файлы, которые нельзя принять за побайтный образ: на диск
// записалась бы упаковка, а не её содержимое.
func foreign(f *os.File, path string) error {
	b := make([]byte, 512)
	n, _ := f.ReadAt(b, 0)
	b = b[:n]
	for _, k := range []struct {
		off  int
		sign string
		name string
	}{{0, "vhdxfile", "VHDX"}, {64, "\x7f\x10\xda\xbe", "VDI"}, {0, "KDMV", "VMDK"}, {0, "# Disk DescriptorFile", "VMDK"}, {0, "QFI\xfb", "QCOW2"}} {
		if len(b) > k.off && strings.HasPrefix(string(b[k.off:]), k.sign) {
			return fmt.Errorf("это диск %s, программа его не читает. Переведите его в VHD командой: qemu-img convert -O vpc ИСХОДНЫЙ НОВЫЙ.vhd", k.name)
		}
	}
	if strings.EqualFold(filepath.Ext(path), ".vhd") {
		return errors.New("файл VHD повреждён или не дописан: в нём нет заголовка")
	}
	return nil
}

func openDevice(path string, flags int) (*device, error) {
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, err
	}
	d := &device{File: f, sector: 512}
	st, err := f.Stat()
	if err == nil && st.Mode()&os.ModeDevice != 0 {
		var ss int
		if ss, err = unix.IoctlGetInt(int(f.Fd()), unix.BLKSSZGET); err == nil {
			d.sector = int64(ss)
		}
		d.block, d.name = true, filepath.Base(path)
		if sys(d.name, "size") == "" {
			err = fmt.Errorf("%s: это не диск целиком", path)
		}
	} else if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s: не диск и не файл", path)
	}
	size := int64(0)
	if err == nil {
		size, err = f.Seek(0, io.SeekEnd)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	if !d.block {
		data, inside, err := tibw.OpenVHD(f, size)
		if err == nil && data == nil {
			err = foreign(f, path)
		} else if err == nil && flags&(os.O_RDWR|os.O_WRONLY) != 0 {
			err = errors.New("в файл VHD программа не записывает, выберите диск")
		}
		if err != nil {
			f.Close()
			return nil, err
		}
		if data != nil {
			d.data, size = data, inside
		}
	}
	d.sectors = size / d.sector
	return d, nil
}

func partMsg(p used.Part) msg {
	children := []msg{}
	for _, c := range p.Children {
		children = append(children, msg{"name": c.Name, "fs": c.FS, "size": c.Size, "used": c.Bytes(), "full": c.Full, "note": c.Note})
	}
	return msg{"num": p.Num, "fs": p.FS, "label": p.Label, "name": p.Name, "bytes": p.Bytes(), "full": p.Full, "note": p.Note,
		"children": children, "first": p.First, "sectors": p.Sectors}
}

// scan показывает, что и как попадёт в архив. Ничего не пишет.
func (s *session) scan(_ context.Context, r request) (msg, error) {
	d, err := openDevice(r.Path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	t, err := used.ReadTable(d, d.sector, d.sectors)
	if err != nil {
		return nil, err
	}
	t.ScanParts(d)
	parts := []msg{}
	for _, p := range t.Parts {
		parts = append(parts, partMsg(p))
	}
	return msg{"table": t.Table, "size": d.sectors * d.sector, "sector": d.sector, "parts": parts}, nil
}

func (s *session) bytes(done, total, written int64) {
	send(msg{"id": s.curID, "ev": "progress", "done": done, "total": total, "written": written, "disk": true})
}

// partName: sda+1=sda1, nvme0n1+1=nvme0n1p1, 0: сам диск.
func partName(disk string, n int) string {
	if n == 0 {
		return disk
	}
	if c := disk[len(disk)-1]; c >= '0' && c <= '9' {
		return fmt.Sprintf("%sp%d", disk, n)
	}
	return fmt.Sprintf("%s%d", disk, n)
}

// backup: path диск, dest архив, parts номера разделов (пусто: все), level сжатие.
func (s *session) backup(ctx context.Context, r request) (msg, error) {
	d, err := openDevice(r.Path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	t, err := used.ReadTable(d, d.sector, d.sectors)
	if err != nil {
		return nil, err
	}
	if len(r.Parts) > 0 {
		t.Parts = slices.DeleteFunc(t.Parts, func(p used.Part) bool { return !slices.Contains(r.Parts, p.Num) })
		if len(t.Parts) == 0 {
			return nil, errors.New("не выбран ни один раздел")
		}
	}
	model := "disk image"
	if d.block {
		model = diskModel(d.name)
		if err := idle(d.name, t.Parts); err != nil {
			return nil, err
		}
	}
	if d.block {
		if names := append(partNames(d.name), d.name); lies(r.Dest, names) {
			for _, p := range t.Parts {
				if lies(r.Dest, []string{partName(d.name, p.Num)}) {
					return nil, errors.New("архив нельзя писать на раздел, который снимается")
				}
			}
		}
	}
	t.ScanParts(d)
	split := int64(0)
	var st unix.Statfs_t
	if unix.Statfs(filepath.Dir(r.Dest), &st) == nil && st.Type == 0x4d44 {
		split = tibw.MaxFAT
	}
	if r.Split > 0 {
		split = r.Split
	}
	sum, err := tibw.Write(ctx, d, t, tibw.Options{Output: r.Dest, Level: r.Level, Split: split, Model: model, Progress: s.bytes})
	if err != nil {
		return nil, err
	}
	if uid := caller(); uid > 0 {
		for _, f := range sum.Files {
			os.Lchown(f, uid, -1)
		}
	}
	return msg{"files": sum.Files, "read": sum.Read, "written": sum.Written, "bad": sum.BadSectors, "bad_list": sum.Bad}, nil
}

// systemDirs: без этих папок система работать не сможет, их диск не отключается.
var systemDirs = []string{"/", "/usr", "/var", "/home", "/boot", "/boot/efi", "/etc", "/opt", "/tmp"}

// lies сообщает, лежит ли файл path на одном из разделов names.
func lies(path string, names []string) bool {
	best, dev := "", ""
	for d, list := range mounts() {
		for _, m := range list {
			if (path == m.Dir || strings.HasPrefix(path, strings.TrimSuffix(m.Dir, "/")+"/")) && len(m.Dir) >= len(best) {
				best, dev = m.Dir, d
			}
		}
	}
	for _, n := range names {
		if b, err := os.ReadFile("/sys/class/block/" + n + "/dev"); err == nil && strings.TrimSpace(string(b)) == dev {
			return true
		}
	}
	return false
}

// release отключает разделы parts диска path (пусто: все). dest: архив, который
// сейчас пишется или читается, на этих разделах он лежать не может.
func (s *session) release(_ context.Context, r request) (msg, error) {
	name := filepath.Base(r.Path)
	names := []string{}
	if len(r.Parts) == 0 || slices.Contains(r.Parts, 0) {
		names = append(partNames(name), name)
	} else {
		for _, n := range r.Parts {
			names = append(names, partName(name, n))
		}
	}
	if r.Dest != "" && lies(r.Dest, names) {
		return nil, errors.New("архив лежит на этом же диске, выберите для него другой")
	}
	dir := func(p string) []string {
		if p == name {
			return []string{name}
		}
		return []string{name, p}
	}
	left := []string{}
	for _, p := range names {
		m, _ := uses(p, dir(p)...)
		for _, x := range m {
			if slices.Contains(systemDirs, x.Dir) {
				left = append(left, x.Dir)
			}
		}
	}
	if len(left) > 0 {
		return msg{"left": left}, nil
	}
	for _, p := range names {
		m, _ := uses(p, dir(p)...)
		for _, x := range slices.Backward(m) {
			if unix.Unmount(x.Dir, unix.UMOUNT_NOFOLLOW) != nil {
				left = append(left, x.Dir)
			}
		}
		swapoff("/dev/" + p)
		_, busy := uses(p, dir(p)...)
		left = append(left, busy...)
	}
	return msg{"left": left}, nil
}

func swapoff(dev string) {
	if p, err := unix.BytePtrFromString(dev); err == nil {
		sysSwapoff(p)
	}
}

// restore записывает образ из открытого архива на диск dest. confirm: модель и
// размер, которые пользователь видел в окне подтверждения.
func (s *session) restore(ctx context.Context, r request) (msg, error) {
	from, err := s.archived(ctx, r)
	if err != nil {
		return nil, err
	}
	d, err := openTarget(r)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	if d.block && d.sector != from.sector {
		return nil, fmt.Errorf("в образе сектор %d байт, у диска %d: система с него не загрузится", from.sector, d.sector)
	}
	return s.write(ctx, from, d)
}

// origin: диск, который записывается, из архива или настоящий.
type origin struct {
	io.ReaderAt
	sector  int64
	table   *used.Disk
	present func(first int64) bool
	source  *tibw.Source // настоящий диск: счёт нечитаемых секторов
	driver  string       // и его контроллер (ahci, ata_piix, nvme)
	close   func()
}

func (o *origin) result(notes []string) msg {
	missing := []int{}
	for _, p := range o.table.Parts {
		if !o.present(p.First) {
			missing = append(missing, p.Num)
		}
	}
	m := msg{"missing": missing, "notes": notes, "bad": 0}
	if o.source != nil {
		m["bad"], m["bad_list"] = o.source.Bad()
	}
	return m
}

func (s *session) archived(ctx context.Context, r request) (*origin, error) {
	sn, err := s.snapshot(ctx, r.Snapshot)
	if err != nil {
		return nil, err
	}
	ds, ok := sn.(tib.DiskSnapshot)
	if !ok {
		return nil, errors.New("not a disk image")
	}
	src, err := ds.OpenDisk(tib.DiskOptions{Disk: r.Disk})
	if err != nil {
		return nil, err
	}
	parts := ds.Partitions()
	o := &origin{ReaderAt: src, sector: 512, close: func() {}}
	for _, p := range parts {
		if p.HasSectorSize {
			o.sector = p.SectorSize
		}
	}
	if o.table, err = used.ReadTable(src, o.sector, src.Size()/o.sector); err != nil {
		return nil, err
	}
	o.table.ScanParts(src)
	o.present = func(first int64) bool {
		return slices.ContainsFunc(parts, func(p tib.DiskDescriptor) bool { return int64(p.FirstSector) == first })
	}
	return o, nil
}

// live открывает для чтения настоящий диск path, который никто не меняет.
func live(path string) (*origin, error) {
	src, err := openDevice(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	t, err := used.ReadTable(src, src.sector, src.sectors)
	if err == nil && src.block {
		err = idle(src.name, t.Parts)
	}
	if err != nil {
		src.Close()
		return nil, err
	}
	t.ScanParts(src)
	from := tibw.NewSource(src, src.sector)
	o := &origin{ReaderAt: from, sector: src.sector, table: t, source: from, close: func() { src.Close() },
		present: func(int64) bool { return true }}
	if src.block { // имя драйвера у одного из устройств над диском
		dir, _ := filepath.EvalSymlinks("/sys/block/" + src.name + "/device")
		for ; len(dir) > len("/sys/devices"); dir = filepath.Dir(dir) {
			if d, err := os.Readlink(dir + "/driver"); err == nil && filepath.Base(d) != "sd" {
				o.driver = filepath.Base(d)
				break
			}
		}
	}
	return o, nil
}

// clone копирует диск path прямо на диск dest, без архива.
func (s *session) clone(ctx context.Context, r request) (msg, error) {
	if a, err := os.Stat(r.Path); err != nil {
		return nil, err
	} else if b, err := os.Stat(r.Dest); err != nil {
		return nil, err
	} else if os.SameFile(a, b) {
		return nil, errors.New("диск нельзя копировать на самого себя")
	}
	from, err := live(r.Path)
	if err != nil {
		return nil, err
	}
	defer from.close()
	d, err := openTarget(r)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	if d.block && lies(r.Path, append(partNames(d.name), d.name)) {
		return nil, errors.New("образ лежит на этом же диске, выберите другой диск")
	}
	if d.block && d.sector != from.sector {
		return nil, fmt.Errorf("у исходного диска сектор %d байт, у нового %d: система с него не загрузится", from.sector, d.sector)
	}
	return s.write(ctx, from, d)
}

// openTarget открывает для записи диск dest, если это тот диск, который
// подтвердил пользователь.
func openTarget(r request) (*device, error) {
	// O_EXCL: ядро не отдаст диск, с которого что-то подключено.
	d, err := openDevice(r.Dest, os.O_RDWR|os.O_EXCL)
	if errors.Is(err, unix.EBUSY) {
		return nil, fmt.Errorf("диск %s занят: с него что-то подключено", r.Dest)
	} else if err != nil {
		return nil, err
	}
	if d.block {
		if have := fmt.Sprintf("%s|%d", diskModel(d.name), d.sector*d.sectors); have != r.Confirm {
			d.Close()
			return nil, fmt.Errorf("диск %s не тот, что был подтверждён", r.Dest)
		}
	}
	return d, nil
}

// idle: разделы parts диска disk никто не меняет, пока они читаются.
func idle(disk string, parts []used.Part) error {
	for _, p := range parts {
		dir := []string{disk}
		if p.Num > 0 {
			dir = append(dir, partName(disk, p.Num))
		}
		m, busy := uses(partName(disk, p.Num), dir...)
		for _, x := range m { // подключённый для записи том меняется во время чтения
			if !x.RO {
				busy = append(busy, x.Dir)
			}
		}
		if len(busy) > 0 {
			return fmt.Errorf("раздел %d используется: %s", p.Num, strings.Join(busy, ", "))
		}
	}
	return nil
}

// fill переносит занятое место from на диск to размером sectors.
func (s *session) fill(ctx context.Context, from *origin, to tibw.Target, sectors int64) error {
	last := time.Time{}
	err := tibw.Restore(ctx, from, from.table, to, sectors, runtime.GOMAXPROCS(0), from.present, func(done, total int64) {
		if time.Since(last) > 200*time.Millisecond {
			last = time.Now()
			s.bytes(done, total, 0)
		}
	})
	if err == nil {
		s.bytes(1, 1, 0)
	}
	return err
}

// write записывает диск from на d и готовит его к загрузке.
func (s *session) write(ctx context.Context, from *origin, d *device) (msg, error) {
	err := s.fill(ctx, from, d, d.sectors*d.sector/from.sector)
	notes := []string{}
	if err == nil {
		if from.sector == 512 {
			notes = append(notes, awake(d, from)...)
		}
		err = d.Sync()
	}
	if err != nil {
		return nil, err
	}
	if d.block {
		if err := unix.IoctlSetInt(int(d.Fd()), unix.BLKRRPART, 0); err != nil {
			notes = append(notes, "ядро не перечитало таблицу разделов: "+err.Error())
		}
		d.Close()
		if from.table.Table == "gpt" {
			notes = append(notes, fixESP(d.name, from.table)...)
		}
	}
	return from.result(notes), nil
}

// fixESP: на другом компьютере в UEFI нет записи о загрузчике, и он ищет
// \EFI\BOOT\BOOTX64.EFI. Если его нет, туда копируется загрузчик системы.
const espGUID = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"

func fixESP(disk string, t *used.Disk) (notes []string) {
	for _, p := range t.Parts {
		if p.GUID != espGUID {
			continue
		}
		dev := "/dev/" + partName(disk, p.Num)
		for range 50 {
			if _, err := os.Stat(dev); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		dir, err := os.MkdirTemp("", "acronis-esp")
		if err != nil {
			return append(notes, err.Error())
		}
		if err := unix.Mount(dev, dir, "vfat", 0, ""); err != nil {
			os.Remove(dir)
			notes = append(notes, "раздел EFI не проверен: "+err.Error())
			continue
		}
		note, err := fallback(dir)
		if e := unix.Unmount(dir, 0); err == nil {
			err = e
		}
		os.Remove(dir)
		if err != nil {
			note = "запасной загрузчик EFI не записан: " + err.Error()
		}
		if note != "" {
			notes = append(notes, note)
		}
	}
	return notes
}

func fallback(esp string) (string, error) {
	target := filepath.Join(esp, "EFI/BOOT")
	if _, err := os.Stat(filepath.Join(target, "BOOTX64.EFI")); err == nil {
		return "", nil
	}
	copyTo := func(src, name string) error {
		b, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(target, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		_, err = f.Write(b)
		return errors.Join(err, f.Sync(), f.Close())
	}
	if win := filepath.Join(esp, "EFI/Microsoft/Boot/bootmgfw.efi"); exists(win) {
		return "добавлен запасной загрузчик EFI (Windows)", copyTo(win, "BOOTX64.EFI")
	}
	dirs, _ := filepath.Glob(filepath.Join(esp, "EFI/*"))
	for _, d := range dirs {
		shim, grub := filepath.Join(d, "shimx64.efi"), filepath.Join(d, "grubx64.efi")
		note := "добавлен запасной загрузчик EFI (" + filepath.Base(d) + ")"
		switch {
		case exists(shim) && exists(grub):
			return note, errors.Join(copyTo(grub, "grubx64.efi"), copyTo(shim, "BOOTX64.EFI"))
		case exists(grub):
			return note, copyTo(grub, "BOOTX64.EFI")
		}
	}
	return "на разделе EFI нет известного загрузчика", nil
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// caller: пользователь, который запустил помощника через pkexec или sudo.
func caller() int {
	for _, k := range []string{"PKEXEC_UID", "SUDO_UID"} {
		if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
			return n
		}
	}
	return -1
}

// giveBack отдаёт пользователю то, что root извлёк в папку dir после start.
func giveBack(dir string, start time.Time) {
	uid := caller()
	if uid <= 0 || os.Geteuid() != 0 {
		return
	}
	filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		var st unix.Stat_t
		if err == nil && unix.Lstat(p, &st) == nil && st.Uid == 0 && !time.Unix(st.Ctim.Unix()).Before(start.Truncate(time.Second)) {
			os.Lchown(p, uid, -1)
		}
		return nil
	})
}
