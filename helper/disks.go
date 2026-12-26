package main

// Работа с дисками: список, снятие в .tib, запись архива на диск. Нужны права root.

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	entries, err := os.ReadDir("/sys/block")
	if err != nil {
		return nil, err
	}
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
	name            string // sda, у файла пусто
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
		for _, p := range t.Parts {
			dir := []string{d.name}
			if p.Num > 0 {
				dir = append(dir, partName(d.name, p.Num))
			}
			m, busy := uses(partName(d.name, p.Num), dir...)
			// Подключённый для записи том меняется во время чтения.
			for _, x := range m {
				if !x.RO {
					busy = append(busy, x.Dir)
				}
			}
			if len(busy) > 0 {
				return nil, fmt.Errorf("раздел %d используется: %s", p.Num, strings.Join(busy, ", "))
			}
		}
	}
	t.ScanParts(d)
	split := int64(0)
	var fs unix.Statfs_t
	if unix.Statfs(filepath.Dir(r.Dest), &fs) == nil && fs.Type == 0x4d44 {
		split = tibw.MaxFAT
	}
	if r.Split > 0 {
		split = r.Split
	}
	sum, err := tibw.Write(ctx, d, t, tibw.Options{Output: r.Dest, Level: r.Level, Split: split, Model: model, Progress: s.bytes})
	if err != nil {
		return nil, err
	}
	if uid, err := strconv.Atoi(os.Getenv("PKEXEC_UID")); err == nil {
		for _, f := range sum.Files {
			os.Lchown(f, uid, -1)
		}
	}
	return msg{"files": sum.Files, "read": sum.Read, "written": sum.Written, "bad": sum.BadSectors, "bad_list": sum.Bad}, nil
}

// release отключает всё, что подключено с диска path, кроме самой системы.
func (s *session) release(_ context.Context, r request) (msg, error) {
	name := filepath.Base(r.Path)
	left := []string{}
	for _, p := range append(partNames(name), name) {
		dir := []string{name}
		if p != name {
			dir = append(dir, p)
		}
		m, _ := uses(p, dir...)
		for _, x := range slices.Backward(m) {
			if x.Dir == "/" || unix.Unmount(x.Dir, unix.UMOUNT_NOFOLLOW) != nil {
				left = append(left, x.Dir)
			}
		}
		swapoff("/dev/" + p)
		if _, busy := uses(p, dir...); len(busy) > 0 {
			left = append(left, busy...)
		}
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
	// O_EXCL: ядро не отдаст диск, с которого что-то подключено.
	d, err := openDevice(r.Dest, os.O_RDWR|os.O_EXCL)
	if errors.Is(err, unix.EBUSY) {
		return nil, fmt.Errorf("диск %s занят: с него что-то подключено", r.Dest)
	} else if err != nil {
		return nil, err
	}
	defer d.Close()
	if d.block {
		if have := fmt.Sprintf("%s|%d", diskModel(d.name), d.sector*d.sectors); have != r.Confirm {
			return nil, fmt.Errorf("диск %s не тот, что был подтверждён", r.Dest)
		}
	}
	sector := d.sector
	parts := ds.Partitions()
	for _, p := range parts {
		if p.HasSectorSize && p.SectorSize != sector {
			if d.block {
				return nil, fmt.Errorf("в образе сектор %d байт, у диска %d: система с него не загрузится", p.SectorSize, sector)
			}
			sector = p.SectorSize
		}
	}
	t, err := used.ReadTable(src, sector, src.Size()/sector)
	if err != nil {
		return nil, err
	}
	t.ScanParts(src)
	present := func(first int64) bool {
		return slices.ContainsFunc(parts, func(p tib.DiskDescriptor) bool { return int64(p.FirstSector) == first })
	}
	missing := []int{}
	for _, p := range t.Parts {
		if !present(p.First) {
			missing = append(missing, p.Num)
		}
	}
	start := time.Now()
	last := time.Time{}
	err = tibw.Restore(ctx, src, t, d, d.sectors*d.sector/sector, runtime.GOMAXPROCS(0), present, func(done, total int64) {
		if time.Since(last) > 200*time.Millisecond {
			last = time.Now()
			s.bytes(done, total, 0)
		}
	})
	if err == nil {
		s.bytes(1, 1, 0)
		err = d.Sync()
	}
	if err != nil {
		return nil, err
	}
	notes := []string{}
	if d.block {
		if err := unix.IoctlSetInt(int(d.Fd()), unix.BLKRRPART, 0); err != nil {
			notes = append(notes, "ядро не перечитало таблицу разделов: "+err.Error())
		}
		d.Close()
		if t.Table == "gpt" {
			notes = append(notes, fixESP(d.name, t)...)
		}
	}
	return msg{"missing": missing, "notes": notes, "seconds": int(time.Since(start).Seconds())}, nil
}

// fixESP: на другом компьютере в UEFI нет записи о загрузчике, и он ищет
// \EFI\BOOT\BOOTX64.EFI. Если его нет, туда копируется загрузчик системы.
func fixESP(disk string, t *used.Disk) (notes []string) {
	const espGUID = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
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
