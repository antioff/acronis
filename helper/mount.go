package main

// Файлы на томах, которые untib и ext не читают: том из архива отдаётся ядру как
// блочное устройство только для чтения (nbd), ядро его монтирует. Так же
// открываются тома внутри LVM и RAID. Нужны права root.

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/atdt/untib/internal/tib"
	"github.com/atdt/untib/internal/used"
)

const (
	nbdSetSock    = 0xab00
	nbdSetBlkSize = 0xab01
	nbdDoIt       = 0xab03
	nbdClearSock  = 0xab04
	nbdSetBlocks  = 0xab07
	nbdDisconnect = 0xab08
	nbdSetFlags   = 0xab0a
	nbdHasFlags   = 1
	nbdReadOnly   = 2
	nbdFlush      = 4
)

// nbd: подключённое устройство.
type nbd struct {
	path string
	dev  *os.File
	done chan struct{}
	err  error // чем кончился NBD_DO_IT; читать после done
}

// openNBD отдаёт ядру r как блочное устройство. Запись возможна, только если w не nil.
func openNBD(r io.ReaderAt, w io.WriterAt, size int64) (*nbd, error) {
	flags := nbdHasFlags | nbdReadOnly
	if w != nil {
		flags = nbdHasFlags | nbdFlush
	}
	if !exists("/sys/block/nbd0") {
		exec.Command("modprobe", "nbd").Run()
	}
	var fault error
	for try, end := 0, time.Now().Add(30*time.Second); ; try++ {
		i := try % 16
		if i == 0 && try > 0 {
			// Прежнее устройство освобождается не сразу, пока диски заняты.
			if fault != nil || !exists("/sys/block/nbd0") || time.Now().After(end) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		name := fmt.Sprintf("nbd%d", i)
		if !exists("/sys/block/"+name) || exists("/sys/block/"+name+"/pid") {
			continue
		}
		n := &nbd{path: "/dev/" + name, done: make(chan struct{})}
		for range 30 {
			if exists(n.path) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		dev, err := os.OpenFile(n.path, os.O_RDWR, 0) // без O_EXCL: иначе том не смонтировать
		if err != nil {
			continue
		}
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			dev.Close()
			return nil, err
		}
		// Fd() переводит файл в блокирующий режим: ioctl NBD_DO_IT ждёт до отключения.
		fd := int(dev.Fd())
		for _, c := range [][2]int{{nbdSetBlkSize, 512}, {nbdSetBlocks, int(size / 512)}, {nbdSetFlags, flags}, {nbdSetSock, pair[1]}} {
			if err = unix.IoctlSetInt(fd, uint(c[0]), c[1]); err != nil {
				break
			}
		}
		if err != nil {
			unix.Close(pair[0])
			unix.Close(pair[1])
			dev.Close()
			continue
		}
		n.dev = dev
		sock := os.NewFile(uintptr(pair[0]), "nbd")
		go serveNBD(sock, r, w)
		go func() {
			n.err = unix.IoctlSetInt(fd, nbdDoIt, 0)
			unix.IoctlSetInt(fd, nbdClearSock, 0)
			unix.Close(pair[1])
			sock.Close()
			close(n.done)
		}()
		// Размер появляется после начала обмена. Пока система сбрасывает на диск
		// гигабайты только что записанного, это занимает и секунды.
		over := false
		for end := time.Now().Add(30 * time.Second); !over && time.Now().Before(end); {
			if sysNum(name, "size") == size/512 && exists("/sys/block/"+name+"/pid") {
				return n, nil
			}
			select {
			case <-n.done:
				over = true
			case <-time.After(20 * time.Millisecond):
			}
		}
		n.close()
		fault = errors.New("устройство nbd не запустилось")
		if over && n.err != nil {
			fault = fmt.Errorf("%w: %w", fault, n.err)
		}
	}
	if fault != nil {
		return nil, fault
	}
	return nil, errors.New("в ядре нет свободного устройства nbd")
}

func (n *nbd) close() {
	unix.IoctlSetInt(int(n.dev.Fd()), nbdDisconnect, 0)
	select {
	case <-n.done:
	case <-time.After(30 * time.Second):
	}
	n.dev.Close()
}

// serveNBD отвечает на запросы ядра.
func serveNBD(sock *os.File, r io.ReaderAt, w io.WriterAt) {
	defer sock.Close() // иначе ядро ждёт конца обмена и не отпускает устройство
	var h [28]byte
	be := binary.BigEndian
	for {
		if _, err := io.ReadFull(sock, h[:]); err != nil || be.Uint32(h[:]) != 0x25609513 {
			return
		}
		out := make([]byte, 16, 16+128<<10)
		be.PutUint32(out, 0x67446698)
		copy(out[8:16], h[8:16])
		switch be.Uint32(h[4:]) {
		case 0:
			data := make([]byte, be.Uint32(h[24:]))
			if n, _ := r.ReadAt(data, int64(be.Uint64(h[16:]))); n < len(data) {
				be.PutUint32(out[4:], 5) // EIO
			} else {
				out = append(out, data...)
			}
		case 1:
			data := make([]byte, be.Uint32(h[24:]))
			if _, err := io.ReadFull(sock, data); err != nil {
				return
			}
			if w == nil {
				be.PutUint32(out[4:], 1) // EPERM
			} else if _, err := w.WriteAt(data, int64(be.Uint64(h[16:]))); err != nil {
				be.PutUint32(out[4:], 5)
			}
		case 2:
			return
		case 3: // на диск данные сбросит VHD.Finish
		default:
			be.PutUint32(out[4:], 1) // EPERM
		}
		if _, err := sock.Write(out); err != nil {
			return
		}
	}
}

// Каждая ФС монтируется без проигрывания журнала: устройство только для чтения.
// Второй вариант для ядер, где первый параметр называется иначе.
var mountOptions = map[string][]string{
	"xfs": {"norecovery,nouuid"}, "btrfs": {"rescue=nologreplay", "nologreplay", ""}, "f2fs": {"norecovery", "disable_roll_forward"},
	"reiserfs": {"nolog"}, "jfs": {""}, "hfs+": {""}, "ntfs": {""}, "exfat": {""}, "fat12": {"utf8"}, "fat16": {"utf8"}, "fat32": {"utf8"},
	"zfs": nil, "ext2": {"noload", ""}, "ext3": {"noload"}, "ext4": {"noload"},
}

var kernelFS = map[string]string{"hfs+": "hfsplus", "ntfs": "ntfs3", "fat12": "vfat", "fat16": "vfat", "fat32": "vfat", "ext2": "ext4", "ext3": "ext4"}

// mounted: всё, что надо отключить в конце, по порядку подключения.
type mounted struct {
	undo []func()
	fs   map[string]fs.FS
}

func (m *mounted) close() {
	for _, f := range slices.Backward(m.undo) {
		f()
	}
	m.undo, m.fs = nil, nil
}

func (m *mounted) volume(c *used.Map, r io.ReaderAt, size int64, dir string) error {
	options, ok := mountOptions[c.FS]
	if !ok {
		name := c.FS
		if name == "" {
			name = "неизвестная"
		}
		return fmt.Errorf("файлы на томе не читаются (файловая система: %s)", name)
	}
	n, err := openNBD(r, nil, size)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		n.close()
		return err
	}
	kind := c.FS
	if k := kernelFS[kind]; k != "" {
		kind = k
	}
	if kind == "zfs" {
		if err := m.zfs(n, dir); err != nil {
			os.Remove(dir)
			n.close()
			return err
		}
		return nil
	}
	exec.Command("modprobe", kind).Run()
	for _, o := range options {
		if err = unix.Mount(n.path, dir, kind, unix.MS_RDONLY|unix.MS_NODEV|unix.MS_NOSUID|unix.MS_NOEXEC|unix.MS_NOATIME, o); err == nil {
			break
		}
	}
	if err != nil {
		os.Remove(dir)
		n.close()
		if errors.Is(err, unix.ENODEV) {
			return fmt.Errorf("в ядре этой системы нет поддержки %s", kind)
		}
		return fmt.Errorf("том %s не открылся: %w", c.FS, err)
	}
	m.undo = append(m.undo, func() {
		if unix.Unmount(dir, 0) != nil {
			unix.Unmount(dir, unix.MNT_DETACH)
		}
		os.Remove(dir)
		n.close()
	})
	return nil
}

// zfs импортирует пул только для чтения программой zpool, если она установлена.
func (m *mounted) zfs(n *nbd, dir string) error {
	if _, err := exec.LookPath("zpool"); err != nil {
		return errors.New("для файлов на ZFS нужны пакеты zfs-utils и kernel-modules-zfs, здесь их нет")
	}
	exec.Command("modprobe", "zfs").Run()
	out, err := exec.Command("zpool", "import", "-d", n.path).CombinedOutput()
	id := ""
	for line := range strings.Lines(string(out)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "id: "); ok {
			id = v
		}
	}
	if id == "" {
		return fmt.Errorf("пул ZFS не найден: %v %s", err, strings.TrimSpace(string(out)))
	}
	// Новое имя: в системе может быть пул с таким же.
	name := "acronis" + filepath.Base(n.path)
	if out, err := exec.Command("zpool", "import", "-d", n.path, "-f", "-o", "readonly=on", "-o", "cachefile=none", "-R", dir, id, name).CombinedOutput(); err != nil {
		return fmt.Errorf("пул ZFS не открылся: %s", strings.TrimSpace(string(out)))
	}
	m.undo = append(m.undo, func() {
		if exec.Command("zpool", "export", "-f", name).Run() == nil {
			os.RemoveAll(dir) // остались только пустые папки точек подключения
		}
		n.close()
	})
	return nil
}

// open вызывается из internal/tib, когда ФС раздела никто не прочитал.
func (m *mounted) open(key string, desc tib.DiskDescriptor, r io.ReaderAt, size int64) (fs.FS, error) {
	if f := m.fs[key]; f != nil {
		return f, nil
	}
	c := used.Scan(r, size)
	unsupported := &tib.ErrUnsupportedPartitionFS{Partition: desc.Partition, FSType: c.FS}
	type volume struct {
		used.Child
		dir string
	}
	var list []volume
	var collect func(c used.Child, dir string)
	collect = func(c used.Child, dir string) {
		if len(c.Children) == 0 {
			if _, ok := mountOptions[c.FS]; ok {
				list = append(list, volume{c, dir})
			}
			return
		}
		for _, x := range c.Children {
			d := dir
			if c.FS == "LVM" {
				d = filepath.Join(dir, strings.ReplaceAll(x.Name, "/", "_"))
			}
			collect(x, d)
		}
	}
	collect(used.Child{Map: c, Size: size, ReaderAt: r}, "root")
	if len(list) == 0 {
		return nil, unsupported
	}
	if os.Geteuid() != 0 {
		return nil, errNeedRoot
	}
	base, err := os.MkdirTemp("/run", "acronis-")
	if err != nil {
		return nil, err
	}
	m.undo = append(m.undo, func() { os.Remove(filepath.Join(base, "root")); os.Remove(base) })
	var failed []error
	for _, v := range list {
		if err := m.volume(v.Map, v.ReaderAt, v.Size, filepath.Join(base, v.dir)); err != nil {
			failed = append(failed, err)
		}
	}
	if len(failed) == len(list) {
		return nil, errors.Join(failed...)
	}
	// os.Root не выпускает по ссылкам за пределы тома.
	root, err := os.OpenRoot(filepath.Join(base, "root"))
	if err != nil {
		return nil, err
	}
	m.undo = append(m.undo, func() { root.Close() })
	if m.fs == nil {
		m.fs = map[string]fs.FS{}
	}
	m.fs[key] = plainFS{root}
	return m.fs[key], nil
}

var errNeedRoot = errors.New("нужны права администратора")

// --- раздел, где лежат архивы (LiveCD) ---

// stores: разделы, на которые можно сохранить архив.
func (s *session) stores(ctx context.Context, r request) (msg, error) {
	res, err := s.disks(ctx, r)
	if err != nil {
		return nil, err
	}
	list := []msg{}
	for _, d := range res["disks"].([]msg) {
		for _, p := range d["parts"].([]msg) {
			name := p["name"].(string)
			f, err := os.Open("/dev/" + name)
			if err != nil {
				continue
			}
			fs := used.Name(f)
			size, _ := f.Seek(0, io.SeekEnd)
			f.Close()
			if !slices.Contains([]string{"ntfs", "exfat", "fat", "ext", "xfs", "btrfs"}, fs) || p["num"] == 0 && len(d["parts"].([]msg)) > 1 {
				continue
			}
			list = append(list, msg{"path": "/dev/" + name, "disk": d["path"], "model": d["model"], "usb": d["usb"], "fs": fs, "size": size, "mounts": p["mounts"]})
		}
	}
	return msg{"stores": list}, nil
}

// mount подключает раздел path для записи архива и возвращает папку.
func (s *session) mount(_ context.Context, r request) (msg, error) {
	name := filepath.Base(r.Path)
	disk := name
	if !exists("/sys/block/" + name) {
		p, err := filepath.EvalSymlinks("/sys/class/block/" + name)
		if err != nil {
			return nil, err
		}
		disk = filepath.Base(filepath.Dir(p))
	}
	where := []string{disk}
	if disk != name {
		where = append(where, name)
	}
	m, _ := uses(name, where...)
	for _, x := range m {
		if !x.RO {
			return msg{"dir": x.Dir}, nil
		}
	}
	dir := "/run/acronis-store/" + name
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.Open(r.Path)
	if err != nil {
		return nil, err
	}
	fs := used.Name(f)
	f.Close()
	tries := [][]string{{r.Path, dir}}
	switch fs {
	case "ntfs": // ntfs-3g есть в обоих LiveCD, ntfs3 только в новых ядрах
		tries = [][]string{{"-t", "ntfs-3g", "-o", "big_writes", r.Path, dir}, {"-t", "ntfs-3g", r.Path, dir}, {"-t", "ntfs3", r.Path, dir}}
	case "exfat":
		tries = [][]string{{"-t", "exfat", r.Path, dir}, {"-t", "exfat-fuse", r.Path, dir}}
	case "fat":
		tries = [][]string{{"-t", "vfat", "-o", "utf8", r.Path, dir}}
	}
	var out []byte
	for _, t := range tries {
		if out, err = exec.Command("mount", t...).CombinedOutput(); err == nil {
			var st unix.Statfs_t
			if unix.Statfs(dir, &st) == nil && st.Flags&unix.ST_RDONLY != 0 {
				unix.Unmount(dir, 0)
				return nil, errors.New("раздел подключается только для чтения: на нём защита от записи или усыплённая Windows")
			}
			return msg{"dir": dir}, nil
		}
	}
	os.Remove(dir)
	return nil, fmt.Errorf("раздел не подключился: %s", strings.TrimSpace(string(out)))
}

// plainFS показывает только файлы, папки и ссылки: открытие канала или
// устройства повесило бы программу.
type plainFS struct{ root *os.Root }

const special = fs.ModeNamedPipe | fs.ModeDevice | fs.ModeSocket | fs.ModeIrregular

func (p plainFS) Open(name string) (fs.File, error) {
	if st, err := p.root.Lstat(name); err != nil {
		return nil, err
	} else if st.Mode()&(special|fs.ModeSymlink) != 0 {
		return nil, &fs.PathError{Op: "open", Path: name, Err: errors.New("это не файл и не папка")}
	}
	return p.root.Open(name)
}

func (p plainFS) ReadDir(name string) ([]fs.DirEntry, error) {
	list, err := fs.ReadDir(p.root.FS(), name)
	return slices.DeleteFunc(list, func(e fs.DirEntry) bool { return e.Type()&special != 0 }), err
}

func (p plainFS) ReadLink(name string) (string, error)   { return p.root.Readlink(name) }
func (p plainFS) Lstat(name string) (fs.FileInfo, error) { return p.root.Lstat(name) }
