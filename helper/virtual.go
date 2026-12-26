package main

// Виртуализация: диск ПК или диск из архива превращается в VHD, рядом
// кладётся готовая машина VirtualBox (.vbox) с подходящими настройками. Правится
// только копия в VHD: в Windows включается драйвер контроллера дисков.

import (
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/atdt/untib/internal/tibw"
	"github.com/atdt/untib/internal/used"
)

// virtual: path диск ПК (пусто: диск disk копии snapshot открытого архива),
// dest файл .vhd, prepare подготовить Windows к запуску.
func (s *session) virtual(ctx context.Context, r request) (_ msg, err error) {
	var from *origin
	if r.Path != "" {
		from, err = live(r.Path)
	} else {
		from, err = s.archived(ctx, r)
	}
	if err != nil {
		return nil, err
	}
	defer from.close()
	if from.sector != 512 {
		return nil, fmt.Errorf("у диска сектор %d байт, а в VHD бывает только 512", from.sector)
	}
	if name := filepath.Base(r.Path); r.Path != "" && exists("/sys/block/"+name) && lies(r.Dest, append(partNames(name), name)) {
		return nil, errors.New("файл VHD нельзя писать на диск, который снимается")
	}
	need := int64(4 << 20)
	for _, p := range from.table.Parts {
		if from.present(p.First) {
			need += p.Bytes()
		}
	}
	var st unix.Statfs_t
	if err := unix.Statfs(filepath.Dir(r.Dest), &st); err != nil {
		return nil, err
	}
	if st.Type == 0x4d44 && need >= 4<<30 {
		return nil, errors.New("VHD будет больше 4 ГБ, на FAT32 такой файл не поместится: выберите диск с NTFS, exFAT или системой Linux")
	}
	if free := int64(st.Bavail) * int64(st.Bsize); free < need {
		return nil, fmt.Errorf("мало места: нужно до %d ГБ, свободно %d ГБ", need>>30+1, free>>30)
	}
	box := strings.TrimSuffix(r.Dest, filepath.Ext(r.Dest)) + ".vbox"
	if exists(box) {
		return nil, fmt.Errorf("файл %s уже есть", box)
	}
	v, err := tibw.CreateVHD(r.Dest, from.table.Sectors*512)
	if err != nil {
		return nil, err
	}
	defer func() {
		if e := v.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(r.Dest)
			os.Remove(box)
		}
	}()
	if err := s.fill(ctx, from, v, from.table.Sectors); err != nil {
		return nil, err
	}
	g := guest{id: v.ID(), name: strings.TrimSuffix(filepath.Base(box), ".vbox"), disk: filepath.Base(r.Dest), driver: from.driver}
	notes := g.study(v, from, r.Prepare)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := v.Finish(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(box, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	_, err = f.WriteString(g.xml())
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if uid := caller(); uid > 0 {
		os.Lchown(r.Dest, uid, -1)
		os.Lchown(box, uid, -1)
	}
	size, _ := os.Stat(r.Dest)
	m := from.result(notes)
	m["vbox"], m["system"], m["efi"], m["controller"], m["size"] = box, g.title, g.efi, g.controller(), size.Size()
	return m, nil
}

// guest: что известно о системе на диске и какой ей нужна машина.
type guest struct {
	id, name, disk, driver string
	title                  string  // «Windows XP», «Linux», пусто: неизвестно
	nt                     float64 // версия ядра Windows: 5.0, 5.1, 6.1, 10.0
	build                  int
	server, wide           bool // серверная, 64-битная
	linux, efi             bool
}

func (g *guest) controller() string {
	if g.nt > 0 && g.nt < 6 || g.title == "" || g.nt == 0 && (g.driver == "ata_piix" || g.driver == "pata_acpi") {
		return "IDE"
	}
	return "SATA"
}

// volume монтирует раздел p диска v и вызывает do. options: добавка к
// параметрам ntfs-3g при записи.
func volume(v tibw.Target, p used.Part, write bool, options string, do func(dir string) error) error {
	size := p.Sectors * 512
	var w io.WriterAt
	area := io.NewSectionReader(v, p.First*512, size)
	if write {
		w = io.NewOffsetWriter(v, p.First*512)
	}
	n, err := openNBD(area, w, size)
	if err != nil {
		return err
	}
	defer n.close()
	dir, err := os.MkdirTemp("", "acronis-vm")
	if err != nil {
		return err
	}
	defer os.Remove(dir)
	mode := "ro"
	if write {
		mode = "rw"
	}
	tries := [][]string{{"-t", "vfat", "-o", mode + ",utf8"}}
	if p.FS == "ntfs" {
		tries = [][]string{{"-t", "ntfs-3g", "-o", mode + "," + options}}
		if !write {
			tries = [][]string{{"-t", "ntfs-3g", "-o", "ro"}, {"-t", "ntfs3", "-o", "ro"}}
		}
	}
	var out []byte
	for _, t := range tries {
		if out, err = exec.Command("mount", append(t, n.path, dir)...).CombinedOutput(); err == nil {
			err = do(dir)
			return errors.Join(err, exec.Command("umount", dir).Run())
		}
	}
	return fmt.Errorf("раздел %d не подключился: %s", p.Num, strings.TrimSpace(string(out)))
}

// ci ищет путь без учёта регистра букв.
func ci(dir string, path ...string) string {
	for _, name := range path {
		list, _ := os.ReadDir(dir)
		i := slices.IndexFunc(list, func(e os.DirEntry) bool { return strings.EqualFold(e.Name(), name) })
		if i < 0 {
			return ""
		}
		dir = filepath.Join(dir, list[i].Name())
	}
	return dir
}

func windowsDir(dir string) string {
	for _, w := range []string{"windows", "winnt"} {
		if d := ci(dir, w); d != "" && ci(d, "system32", "config", "system") != "" {
			return d
		}
	}
	return ""
}

func (g *guest) study(v *tibw.VHD, from *origin, prepare bool) []string {
	notes := []string{}
	for _, p := range from.table.Parts {
		if !from.present(p.First) {
			continue
		}
		switch {
		case p.GUID == espGUID:
			g.efi = true
			if !prepare {
				continue
			}
			if err := volume(v, p, true, "", func(dir string) error {
				note, err := fallback(dir)
				if note != "" {
					notes = append(notes, note)
				}
				return err
			}); err != nil {
				notes = append(notes, "раздел EFI не проверен: "+err.Error())
			}
		case p.FS == "ntfs" || strings.HasPrefix(p.FS, "fat"):
			found := false
			err := volume(v, p, false, "", func(dir string) error {
				if w := windowsDir(dir); w != "" {
					found = true
					return g.windows(w)
				}
				return nil
			})
			if err == nil && found && prepare {
				// усыплённая Windows на другом оборудовании не проснётся: в копии
				// её сон отменяется, иначе раздел нельзя изменить
				err = volume(v, p, true, "remove_hiberfile", func(dir string) error {
					n, err := g.enable(windowsDir(dir))
					notes = append(notes, n...)
					return err
				})
			}
			if err != nil {
				what := "раздел не просмотрен"
				if found {
					what = g.title + ": драйвер контроллера дисков не включён, система может не загрузиться"
				}
				notes = append(notes, fmt.Sprintf("Раздел %d, %s: %v", p.Num, what, err))
			}
		case p.FS != "" && p.FS != "exfat" && p.FS != "hfs+" && p.FS != "zfs":
			g.linux = true
		}
	}
	if g.nt == 0 && g.linux {
		g.title = "Linux"
		notes = append(notes, "Если Linux не найдёт свой диск, загрузите в машине запасное ядро (recovery) и пересоздайте initrd: "+
			"в нём может не быть драйвера контроллера VirtualBox.")
	}
	return notes
}

func readHive(windows, name string) (*hive, string, error) {
	path := ci(windows, "system32", "config", name)
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, path, err
	}
	h, err := openHive(b)
	if err != nil {
		return nil, path, fmt.Errorf("%s: %w", name, err)
	}
	return h, path, nil
}

// windows узнаёт версию системы.
func (g *guest) windows(dir string) error {
	g.title, g.wide = "Windows", ci(dir, "SysWOW64") != ""
	h, _, err := readHive(dir, "software")
	if err != nil {
		return err
	}
	k, ok, err := h.key(h.root(), "Microsoft", "Windows NT", "CurrentVersion")
	if err != nil || !ok {
		return errors.Join(err, errors.New("версия Windows не определена"))
	}
	g.nt, _ = strconv.ParseFloat(h.text(k, "CurrentVersion"), 64)
	g.build, _ = strconv.Atoi(h.text(k, "CurrentBuildNumber"))
	if n, ok := h.dword(k, "CurrentMajorVersionNumber"); ok {
		g.nt = float64(n)
	}
	if t := h.text(k, "ProductName"); t != "" {
		g.title = t
		if !strings.Contains(t, "Windows") {
			g.title = "Windows " + t
		}
		g.server = strings.Contains(t, "Server")
	}
	if g.nt == 10 && g.build >= 22000 && !g.server { // в реестре Windows 11 написано «Windows 10»
		g.title = strings.Replace(g.title, "Windows 10", "Windows 11", 1)
	}
	if g.nt == 0 {
		return errors.New("версия Windows не определена")
	}
	return nil
}

type service struct {
	name, group, title string
	tag                uint32
}

// Стандартные драйверы IDE из состава Windows 2000, XP и 2003.
var ideServices = []service{
	{"atapi", "SCSI miniport", "Standard IDE/ESDI Hard Disk Controller", 25},
	{"IntelIde", "System Bus Extender", "", 4},
	{"PCIIde", "System Bus Extender", "", 3},
}

// Какой драйвер брать для оборудования, которого эта Windows ещё не видела
// (статья Microsoft KB314082). 7010 и 7111: контроллеры PIIX3 и PIIX4 в VirtualBox.
var ideDevices = [][2]string{
	{"primary_ide_channel", "atapi"}, {"secondary_ide_channel", "atapi"}, {"*pnp0600", "atapi"}, {"gendisk", "disk"},
	{"pci#cc_0101", "pciide"}, {"pci#ven_8086&dev_7010", "intelide"}, {"pci#ven_8086&dev_7111", "intelide"},
}

// enable включает в Windows из папки dir штатные драйверы IDE и SATA.
func (g *guest) enable(dir string) ([]string, error) {
	h, path, err := readHive(dir, "system")
	if err != nil {
		return nil, err
	}
	notes := []string{}
	if g.nt < 6 {
		n, err := oldDrivers(dir)
		notes = append(notes, n...)
		if err != nil {
			return notes, err
		}
	}
	if err := eachSet(h, func(set, services uint32) error {
		if g.nt < 6 {
			return oldSet(h, set, services)
		}
		return newSet(h, services)
	}); err != nil {
		return notes, err
	}
	if err := h.save(path); err != nil {
		return notes, err
	}
	return append(notes, g.title+": включён драйвер контроллера дисков VirtualBox"), nil
}

// eachSet обходит наборы настроек ControlSet001, ControlSet002...
func eachSet(h *hive, do func(set, services uint32) error) error {
	sets, err := h.subkeys(h.root())
	if err != nil {
		return err
	}
	done := 0
	for _, set := range slices.Clone(sets) {
		name, err := h.keyName(set)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(strings.ToLower(name), "controlset") {
			continue
		}
		services, ok, err := h.key(set, "Services")
		if err != nil {
			return err
		} else if !ok {
			continue
		}
		if err := do(set, services); err != nil {
			return err
		}
		done++
	}
	if done == 0 {
		return errHive
	}
	return nil
}

func (h *hive) save(path string) error {
	b := h.bytes()
	if _, err := openHive(b); err != nil {
		return err
	}
	// Сначала рядом целиком, потом на место: недописанный файл Windows не увидит.
	tmp := path + ".acronis"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

func oldSet(h *hive, set, services uint32) error {
	if err := park(h, services); err != nil {
		return err
	}
	for _, s := range ideServices {
		k, err := h.create(services, s.name)
		if err != nil {
			return err
		}
		values := [][2]any{{"ErrorControl", uint32(1)}, {"Group", s.group}, {"Start", uint32(0)}, {"Tag", s.tag}, {"Type", uint32(1)},
			{"ImagePath", ideImage(s)}}
		if s.title != "" {
			values = append(values, [2]any{"DisplayName", s.title})
		}
		for _, v := range values {
			if err := h.set(k, v[0].(string), v[1]); err != nil {
				return err
			}
		}
	}
	control, ok, err := h.key(set, "Control")
	if err != nil || !ok {
		return errors.Join(err, errHive)
	}
	base, err := h.create(control, "CriticalDeviceDatabase")
	if err != nil {
		return err
	}
	for _, d := range ideDevices {
		k, err := h.create(base, d[0])
		if err != nil {
			return err
		}
		class := "{4D36E96A-E325-11CE-BFC1-08002BE10318}"
		if d[1] == "disk" {
			class = "{4D36E967-E325-11CE-BFC1-08002BE10318}"
		}
		if err := errors.Join(h.set(k, "Service", d[1]), h.set(k, "ClassGUID", class)); err != nil {
			return err
		}
	}
	return nil
}

// newSet: Vista и новее. Драйверы в системе есть, но выключаются, если при
// установке не понадобились.
func newSet(h *hive, services uint32) error {
	found := false
	for _, name := range []string{"storahci", "msahci", "atapi", "intelide", "pciide"} {
		k, ok, err := h.key(services, name)
		if err != nil {
			return err
		} else if !ok {
			continue
		}
		found = found || strings.HasSuffix(name, "ahci")
		if err := h.set(k, "Start", uint32(0)); err != nil {
			return err
		}
		o, ok, err := h.key(k, "StartOverride") // Windows 8 и новее
		if err != nil {
			return err
		} else if ok {
			if err := h.set(o, "0", uint32(0)); err != nil {
				return err
			}
		}
	}
	if !found {
		return errors.New("в системе нет драйвера AHCI")
	}
	return nil
}

// oldDrivers проверяет файлы драйверов IDE и достаёт недостающие из архивов
// драйверов самой Windows.
func oldDrivers(dir string) (notes []string, err error) {
	drivers := ci(dir, "system32", "drivers")
	if drivers == "" {
		return nil, errors.New("нет папки system32\\drivers")
	}
	for _, name := range []string{"atapi.sys", "pciidex.sys", "pciide.sys", "intelide.sys"} {
		if ci(drivers, name) != "" {
			continue
		}
		target := filepath.Join(drivers, name)
		if src := ci(dir, "ServicePackFiles", "i386", name); src != "" {
			b, err := os.ReadFile(src)
			if err != nil {
				return notes, err
			}
			if err := os.WriteFile(target, b, 0o644); err != nil {
				return notes, err
			}
			continue
		}
		cabs := ci(dir, "Driver Cache", "i386")
		for _, cab := range []string{"sp4.cab", "sp3.cab", "sp2.cab", "sp1.cab", "driver.cab"} {
			if f := ci(cabs, cab); cabs != "" && f != "" {
				exec.Command("cabextract", "-q", "-L", "-F", name, "-d", drivers, f).Run()
			}
			if exists(target) {
				break
			}
		}
		if !exists(target) {
			return notes, fmt.Errorf("в Windows нет файла %s, и в её архивах драйверов он не нашёлся", name)
		}
		notes = append(notes, "добавлен драйвер "+name+" из архива самой Windows")
	}
	return notes, nil
}

func (g *guest) osType() string {
	t := "Other"
	switch {
	case g.nt == 0 && g.linux:
		return "Linux26_64"
	case g.nt == 0:
		return t
	case g.nt < 5.1:
		return "Windows2000"
	case g.nt == 5.1:
		return "WindowsXP"
	case g.nt == 5.2:
		t = "Windows2003"
	case g.nt == 6.0:
		t = "WindowsVista"
		if g.server {
			t = "Windows2008"
		}
	case g.nt == 6.1:
		t = "Windows7"
		if g.server {
			return "Windows2008_64"
		}
	case g.nt == 6.2:
		t = "Windows8"
		if g.server {
			return "Windows2012_64"
		}
	case g.nt == 6.3:
		t = "Windows81"
		if g.server {
			return "Windows2012_64"
		}
	default:
		t = "Windows10"
		if g.server {
			return "Windows2016_64"
		}
	}
	if g.wide {
		t += "_64"
	}
	return t
}

func esc(s string) string {
	var b strings.Builder
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

// xml: описание машины. Версия 1.15 (VirtualBox 5.0): более новые читают её и
// обновляют сами.
func (g *guest) xml() string {
	var id [16]byte
	var mac [3]byte
	rand.Read(id[:])
	rand.Read(mac[:])
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	memory, cpus, video, net, audio := 2048, 1, "VBoxVGA", "82540EM", "HDA"
	switch {
	case g.nt >= 10:
		memory, cpus, video = 4096, 2, "VBoxSVGA"
	case g.nt >= 6:
		video = "VBoxSVGA"
	case g.nt > 0:
		memory, net, audio = 512, "Am79C973", "AC97"
	case !g.linux:
		memory, net, audio = 64, "Am79C973", "SB16"
	}
	firmware := ""
	if g.efi {
		firmware = "\n      <Firmware type=\"EFI\"/>"
	}
	kind, ports, order := "AHCI", 2, `port="1" device="0"`
	if g.controller() == "IDE" {
		kind, order = "PIIX4", `port="1" device="0"`
	}
	return fmt.Sprintf(`<?xml version="1.0"?>
<VirtualBox xmlns="http://www.virtualbox.org/" version="1.15-linux">
  <Machine uuid="{%x-%x-%x-%x-%x}" name="%s" OSType="%s" snapshotFolder="Snapshots">
    <MediaRegistry>
      <HardDisks>
        <HardDisk uuid="{%s}" location="%s" format="VHD" type="Normal"/>
      </HardDisks>
    </MediaRegistry>
    <Hardware>
      <CPU count="%d">
        <PAE enabled="true"/>
        <LongMode enabled="%t"/>
      </CPU>
      <Memory RAMSize="%d"/>%s
      <Boot>
        <Order position="1" device="HardDisk"/>
        <Order position="2" device="DVD"/>
        <Order position="3" device="None"/>
        <Order position="4" device="None"/>
      </Boot>
      <Display controller="%s" VRAMSize="32"/>
      <BIOS>
        <IOAPIC enabled="true"/>
      </BIOS>
      <USB>
        <Controllers>
          <Controller name="OHCI" type="OHCI"/>
        </Controllers>
      </USB>
      <Network>
        <Adapter slot="0" enabled="true" MACAddress="080027%X" cable="true" type="%s">
          <NAT/>
        </Adapter>
      </Network>
      <AudioAdapter controller="%s" driver="Null" enabled="false"/>
      <RTC localOrUTC="%s"/>
    </Hardware>
    <StorageControllers>
      <StorageController name="%s" type="%s" PortCount="%d" useHostIOCache="true" Bootable="true">
        <AttachedDevice type="HardDisk" port="0" device="0">
          <Image uuid="{%s}"/>
        </AttachedDevice>
        <AttachedDevice passthrough="false" type="DVD" %s/>
      </StorageController>
    </StorageControllers>
  </Machine>
</VirtualBox>
`, id[:4], id[4:6], id[6:8], id[8:10], id[10:], esc(g.name), g.osType(), g.id, esc(g.disk), cpus, g.wide || g.linux, memory, firmware,
		video, mac[:], net, audio, map[bool]string{true: "UTC", false: "local"}[g.linux], g.controller(), kind, ports, g.id, order)
}
