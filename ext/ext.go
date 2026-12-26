// Package ext reads ext2, ext3 and ext4 volumes. It never writes.
//
// Пакет добавлен к untib: сам untib читает файлы только с NTFS, FAT и exFAT.
// При сборке каталог копируется в untib/internal/ext.
//
// Журнал не проигрывается: том читается таким, каким он лежит на диске.
package ext

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"
)

// ErrNotExt reports that the volume has no ext superblock.
var ErrNotExt = errors.New("not an ext2, ext3 or ext4 volume")

var le = binary.LittleEndian

const (
	incompatCompression = 0x1
	incompatJournalDev  = 0x8
	incompatMetaBG      = 0x10
	incompat64Bit       = 0x80
	// filetype, recover, meta_bg, extents, 64bit, mmp, flex_bg, ea_inode, dirdata,
	// csum_seed, largedir, inline_data, encrypt, casefold
	incompatKnown = 0x2 | 0x4 | 0x10 | 0x40 | 0x80 | 0x100 | 0x200 | 0x400 | 0x1000 | 0x2000 | 0x4000 | 0x8000 | 0x10000 | 0x20000

	flagEncrypted = 0x800
	flagExtents   = 0x80000
	flagInline    = 0x10000000

	rootInode     = 2
	maxDirSize    = 1 << 30
	maxCachedDirs = 4096
)

// FS is a read-only ext volume. It is not safe for concurrent use.
type FS struct {
	r          io.ReaderAt
	blockSize  int64
	blocks     uint64
	inodes     uint32
	perGroup   uint32
	blocksPerG uint32
	firstBlock uint64
	firstMeta  uint32
	inodeSize  int64
	descSize   int64
	metaBG     bool
	shift      uint64
	dirs       map[uint32][]dirEntry // прочитанные каталоги
}

func readFull(r io.ReaderAt, p []byte, off int64) error {
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil || err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// Open reads the superblock of the volume that starts at offset 0 of r.
func Open(r io.ReaderAt) (*FS, error) {
	sb := make([]byte, 1024)
	if err := readFull(r, sb, 1024); err != nil {
		if err == io.ErrUnexpectedEOF {
			return nil, ErrNotExt
		}
		return nil, err
	}
	if le.Uint16(sb[0x38:]) != 0xef53 {
		return nil, ErrNotExt
	}
	incompat := le.Uint32(sb[0x60:])
	if incompat&incompatJournalDev != 0 {
		return nil, errors.New("this is an external ext journal, it holds no files")
	}
	if bad := incompat &^ incompatKnown; bad != 0 {
		return nil, fmt.Errorf("ext volume uses unknown features %#x", bad)
	}
	logBlock := le.Uint32(sb[0x18:])
	v := &FS{
		r:          r,
		inodes:     le.Uint32(sb[0x00:]),
		blocks:     uint64(le.Uint32(sb[0x04:])),
		firstBlock: uint64(le.Uint32(sb[0x14:])),
		blocksPerG: le.Uint32(sb[0x20:]),
		perGroup:   le.Uint32(sb[0x28:]),
		inodeSize:  128,
		descSize:   32,
		metaBG:     incompat&incompatMetaBG != 0,
		firstMeta:  le.Uint32(sb[0x104:]),
		dirs:       map[uint32][]dirEntry{},
	}
	if le.Uint32(sb[0x4c:]) > 0 { // динамическая ревизия
		v.inodeSize = int64(le.Uint16(sb[0x58:]))
	}
	if incompat&incompat64Bit != 0 {
		v.blocks |= uint64(le.Uint32(sb[0x150:])) << 32
		v.descSize = int64(le.Uint16(sb[0xfe:]))
	}
	if logBlock > 6 || v.perGroup == 0 || v.blocksPerG == 0 || v.inodeSize < 128 || v.inodeSize > 1024<<logBlock ||
		v.descSize < 32 || v.descSize > 1024 || v.blocks == 0 || v.blocks > 1<<48 {
		return nil, errors.New("invalid ext superblock")
	}
	v.blockSize = 1024 << logBlock
	if v.blockSize == 1024 && v.firstBlock == 0 {
		v.shift = 1 // bigalloc: суперблок лежит в первом блоке, а группа начинается с нулевого
	}
	return v, nil
}

// descOffset returns the byte offset of a group descriptor.
func (v *FS) descOffset(group uint32) int64 {
	perBlock := uint32(v.blockSize / v.descSize)
	block := group / perBlock
	base := v.firstBlock + 1 + v.shift + uint64(block)
	if v.metaBG && block >= v.firstMeta {
		// Описатели лежат в начале первой группы своей метагруппы, после копии
		// суперблока, если она там есть.
		first := block * perBlock
		base = v.firstBlock + uint64(first)*uint64(v.blocksPerG)
		if hasSuper(first) {
			base++
		}
		if first == 0 {
			base += v.shift
		}
	}
	return int64(base)*v.blockSize + int64(group%perBlock)*v.descSize
}

// hasSuper: копии суперблока лежат в группах 0, 1 и степенях 3, 5 и 7.
func hasSuper(group uint32) bool {
	if group <= 1 {
		return true
	}
	for _, p := range []uint32{3, 5, 7} {
		n := group
		for n%p == 0 {
			n /= p
		}
		if n == 1 {
			return true
		}
	}
	return false
}

type inode struct {
	num   uint32
	mode  uint16
	flags uint32
	size  int64
	mtime time.Time
	block [60]byte
	extra []byte // хвост записи с расширенными атрибутами
}

func (v *FS) inode(num uint32) (*inode, error) {
	if num == 0 || num > v.inodes {
		return nil, fmt.Errorf("invalid inode number %d", num)
	}
	group := (num - 1) / v.perGroup
	desc := make([]byte, v.descSize)
	if err := readFull(v.r, desc, v.descOffset(group)); err != nil {
		return nil, err
	}
	table := uint64(le.Uint32(desc[0x08:]))
	if v.descSize >= 64 {
		table |= uint64(le.Uint32(desc[0x28:])) << 32
	}
	if table == 0 || table >= v.blocks {
		return nil, fmt.Errorf("invalid inode table of group %d", group)
	}
	b := make([]byte, v.inodeSize)
	if err := readFull(v.r, b, int64(table)*v.blockSize+int64((num-1)%v.perGroup)*v.inodeSize); err != nil {
		return nil, err
	}
	n := &inode{num: num, mode: le.Uint16(b), flags: le.Uint32(b[0x20:]), size: int64(le.Uint32(b[0x04:]))}
	if n.mode&0xf000 == 0x8000 || n.mode&0xf000 == 0x4000 {
		n.size |= int64(le.Uint32(b[0x6c:])) << 32
	}
	if n.size < 0 {
		return nil, fmt.Errorf("invalid size of inode %d", num)
	}
	copy(n.block[:], b[0x28:])
	sec, nsec := int64(int32(le.Uint32(b[0x10:]))), int64(0)
	if v.inodeSize > 128 {
		extra := int64(le.Uint16(b[0x80:]))
		if extra >= 0x0c && 128+extra <= v.inodeSize {
			x := le.Uint32(b[0x88:])
			sec += int64(x&3) << 32
			nsec = int64(x >> 2)
		}
		if 128+extra <= v.inodeSize {
			n.extra = b[128+extra:]
		}
	}
	if sec != 0 || nsec != 0 {
		n.mtime = time.Unix(sec, nsec).UTC()
	}
	return n, nil
}

type extent struct {
	file   uint64 // первый блок файла
	count  uint64
	volume uint64 // первый блок тома; 0: выделено, но не записано, читается нулями
}

// maxExtents ограничивает карту испорченного файла.
const maxExtents = 1 << 24

func (v *FS) checkBlock(b, n uint64) error {
	if b == 0 || b >= v.blocks || n > v.blocks-b {
		return fmt.Errorf("block %d is outside the volume", b)
	}
	return nil
}

func (v *FS) extents(node []byte, depth int, out []extent) ([]extent, error) {
	if len(node) < 12 || le.Uint16(node) != 0xf30a {
		return nil, errors.New("invalid extent tree")
	}
	count, level := int(le.Uint16(node[2:])), int(le.Uint16(node[6:]))
	if 12+count*12 > len(node) || level > 5 || (depth >= 0 && level != depth) {
		return nil, errors.New("invalid extent tree")
	}
	for i := range count {
		e := node[12+12*i:]
		file := uint64(le.Uint32(e))
		if level == 0 {
			n := uint64(le.Uint16(e[4:]))
			start := uint64(le.Uint16(e[6:]))<<32 | uint64(le.Uint32(e[8:]))
			unwritten := n > 32768
			if unwritten {
				n -= 32768
			}
			if n == 0 {
				return nil, errors.New("invalid extent tree")
			}
			if err := v.checkBlock(start, n); err != nil {
				return nil, err
			}
			if unwritten {
				start = 0
			}
			if len(out) >= maxExtents {
				return nil, errors.New("too many extents")
			}
			out = append(out, extent{file, n, start})
			continue
		}
		child := uint64(le.Uint16(e[8:]))<<32 | uint64(le.Uint32(e[4:]))
		if err := v.checkBlock(child, 1); err != nil {
			return nil, err
		}
		b := make([]byte, v.blockSize)
		if err := readFull(v.r, b, int64(child)*v.blockSize); err != nil {
			return nil, err
		}
		var err error
		if out, err = v.extents(b, level-1, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// indirect разбирает старую карту блоков ext2 и ext3.
func (v *FS) indirect(n *inode) ([]extent, error) {
	var out []extent
	last := uint64((n.size + v.blockSize - 1) / v.blockSize)
	add := func(file, block uint64) error {
		if err := v.checkBlock(block, 1); err != nil {
			return err
		}
		if k := len(out) - 1; k >= 0 && out[k].file+out[k].count == file && out[k].volume+out[k].count == block {
			out[k].count++
			return nil
		}
		if len(out) >= maxExtents {
			return errors.New("too many extents")
		}
		out = append(out, extent{file, 1, block})
		return nil
	}
	per := uint64(v.blockSize / 4)
	var walk func(block, file uint64, level int) error
	walk = func(block, file uint64, level int) error {
		if block == 0 || file >= last {
			return nil
		}
		if level == 0 {
			return add(file, block)
		}
		if err := v.checkBlock(block, 1); err != nil {
			return err
		}
		b := make([]byte, v.blockSize)
		if err := readFull(v.r, b, int64(block)*v.blockSize); err != nil {
			return err
		}
		span := uint64(1)
		for range level - 1 {
			span *= per
		}
		for i := range per {
			if err := walk(uint64(le.Uint32(b[4*i:])), file+i*span, level-1); err != nil {
				return err
			}
		}
		return nil
	}
	file := uint64(0)
	for i := range 15 {
		level, span := max(i-11, 0), uint64(1)
		for range level {
			span *= per
		}
		if err := walk(uint64(le.Uint32(n.block[4*i:])), file, level); err != nil {
			return nil, err
		}
		file += span
	}
	return out, nil
}

// inlineData возвращает содержимое, которое хранится в самой записи inode.
func (v *FS) inlineData(n *inode) ([]byte, error) {
	data := slices.Clone(n.block[:])
	x := n.extra
	if len(x) >= 4 && le.Uint32(x) == 0xea020000 {
		x = x[4:]
		for e := x; len(e) >= 16 && le.Uint32(e) != 0; {
			nameLen, index := int(e[0]), e[1]
			off, size := int(le.Uint16(e[2:])), int(le.Uint32(e[8:]))
			next := (16 + nameLen + 3) &^ 3
			if next > len(e) {
				return nil, errors.New("invalid extended attributes")
			}
			if index == 7 && string(e[16:16+nameLen]) == "data" {
				if size < 0 || off > len(x) || size > len(x)-off {
					return nil, errors.New("invalid inline data")
				}
				data = append(data, x[off:off+size]...)
				break
			}
			e = e[next:]
		}
	}
	return data, nil
}

type content struct {
	v    *FS
	size int64
	ext  []extent
	data []byte // встроенное содержимое вместо карты
}

func (v *FS) content(n *inode) (*content, error) {
	c := &content{v: v, size: n.size}
	var err error
	switch {
	case n.flags&flagEncrypted != 0:
		return nil, fmt.Errorf("encrypted: %w", errors.ErrUnsupported)
	case n.flags&flagInline != 0:
		c.data, err = v.inlineData(n)
		if err == nil && int64(len(c.data)) < n.size {
			err = errors.New("inline data is shorter than the file")
		}
	case n.flags&flagExtents != 0:
		c.ext, err = v.extents(n.block[:], -1, nil)
	default:
		c.ext, err = v.indirect(n)
	}
	if err != nil {
		return nil, err
	}
	for i := 1; i < len(c.ext); i++ {
		if c.ext[i].file < c.ext[i-1].file+c.ext[i-1].count {
			return nil, errors.New("extents overlap")
		}
	}
	return c, nil
}

func (c *content) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fs.ErrInvalid
	}
	if off >= c.size {
		return 0, io.EOF
	}
	short := int64(len(p)) > c.size-off
	if short {
		p = p[:c.size-off]
	}
	if c.data != nil {
		copy(p, c.data[off:c.size])
	} else {
		clear(p)
		bs := c.v.blockSize
		end := off + int64(len(p))
		i, _ := slices.BinarySearchFunc(c.ext, off, func(e extent, want int64) int {
			if int64(e.file+e.count)*bs <= want {
				return -1
			}
			return 1
		})
		for _, e := range c.ext[i:] {
			from, to := max(int64(e.file)*bs, off), min(int64(e.file+e.count)*bs, end)
			if int64(e.file)*bs >= end {
				break
			}
			if e.volume == 0 || from >= to {
				continue
			}
			at := int64(e.volume)*bs + from - int64(e.file)*bs
			if err := readFull(c.v.r, p[from-off:to-off], at); err != nil {
				return int(from - off), err
			}
		}
	}
	if short {
		return len(p), io.EOF
	}
	return len(p), nil
}

type dirEntry struct {
	name string
	ino  uint32
}

// readDir возвращает прочитанные записи и ошибку, если часть каталога испорчена.
func (v *FS) readDir(n *inode) ([]dirEntry, error) {
	if d, ok := v.dirs[n.num]; ok {
		return d, nil
	}
	if n.size > maxDirSize {
		return nil, errors.New("directory is too large")
	}
	c, err := v.content(n)
	if err != nil {
		return nil, err
	}
	var out []dirEntry
	var bad error
	parse := func(b []byte) {
		for len(b) >= 8 {
			ino, size, nameLen := le.Uint32(b), int(le.Uint16(b[4:])), int(b[6])
			if size == 0 && len(b) == 65536 || size == 65535 { // блок 64 КиБ
				size = len(b)
			}
			if size < 8 || size > len(b) || nameLen > size-8 {
				bad = errors.New("invalid directory entry")
				return
			}
			name := string(b[8 : 8+nameLen])
			if ino != 0 && name != "." && name != ".." {
				if name == "" || strings.ContainsAny(name, "/\x00") {
					bad = errors.New("invalid name in the directory")
				} else {
					out = append(out, dirEntry{name, ino})
				}
			}
			b = b[size:]
		}
	}
	if c.data != nil {
		// Встроенный каталог: 4 байта номера родителя, записи до 60 байт, дальше
		// вторая часть из атрибута.
		if len(c.data) >= 60 {
			parse(c.data[4:60])
			if n.size > 60 {
				parse(c.data[60:n.size])
			}
		}
	} else {
		b := make([]byte, v.blockSize)
		for off := int64(0); off < n.size; off += v.blockSize {
			if _, err := c.ReadAt(b, off); err != nil && err != io.EOF {
				bad = err
				continue
			}
			parse(b)
		}
	}
	slices.SortFunc(out, func(a, b dirEntry) int { return strings.Compare(a.name, b.name) })
	if bad == nil {
		if len(v.dirs) >= maxCachedDirs {
			clear(v.dirs)
		}
		v.dirs[n.num] = out
	}
	return out, bad
}

// lookup не использует fs.ValidPath: имена в ext бывают не в UTF-8.
func (v *FS) lookup(name string) (*inode, error) {
	n, err := v.inode(rootInode)
	if err != nil || name == "." {
		return n, err
	}
	path := []uint32{rootInode}
	for part := range strings.SplitSeq(name, "/") {
		if n.mode&0xf000 != 0x4000 {
			return nil, fs.ErrNotExist
		}
		entries, err := v.readDir(n)
		i, ok := slices.BinarySearchFunc(entries, part, func(e dirEntry, want string) int { return strings.Compare(e.name, want) })
		if !ok {
			if err != nil {
				return nil, err
			}
			return nil, fs.ErrNotExist
		}
		if slices.Contains(path, entries[i].ino) {
			return nil, errors.New("directory contains itself")
		}
		if n, err = v.inode(entries[i].ino); err != nil {
			return nil, err
		}
		if n.mode&0xf000 == 0x4000 {
			path = append(path, n.num)
		}
	}
	return n, nil
}

type info struct {
	name string
	n    *inode
}

func (i info) Name() string               { return i.name }
func (i info) Size() int64                { return i.n.size }
func (i info) IsDir() bool                { return i.n.mode&0xf000 == 0x4000 }
func (i info) Type() fs.FileMode          { return i.Mode().Type() }
func (i info) Info() (fs.FileInfo, error) { return i, nil }
func (i info) ModTime() time.Time         { return i.n.mtime }
func (i info) Sys() any                   { return nil }

func (i info) Mode() fs.FileMode {
	m := fs.FileMode(i.n.mode & 0o777)
	switch i.n.mode & 0xf000 {
	case 0x8000:
	case 0x4000:
		m |= fs.ModeDir
	case 0xa000:
		m |= fs.ModeSymlink
	case 0x2000:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case 0x6000:
		m |= fs.ModeDevice
	case 0x1000:
		m |= fs.ModeNamedPipe
	case 0xc000:
		m |= fs.ModeSocket
	default:
		m |= fs.ModeIrregular
	}
	return m
}

// badEntry стоит вместо файла, запись о котором не читается.
type badEntry struct {
	name string
	err  error
}

func (b badEntry) Name() string               { return b.name }
func (b badEntry) IsDir() bool                { return false }
func (b badEntry) Type() fs.FileMode          { return fs.ModeIrregular }
func (b badEntry) Info() (fs.FileInfo, error) { return nil, b.err }

var _ fs.ReadDirFS = (*FS)(nil)

// ReadDir returns the entries of a directory sorted by name. If a part of the
// directory is damaged, it returns the other entries and an error.
func (v *FS) ReadDir(name string) ([]fs.DirEntry, error) {
	n, err := v.lookup(name)
	if err == nil && n.mode&0xf000 != 0x4000 {
		err = errors.New("not a directory")
	}
	if err != nil {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	entries, err := v.readDir(n)
	out := make([]fs.DirEntry, len(entries))
	for i, e := range entries {
		if c, err := v.inode(e.ino); err != nil {
			out[i] = badEntry{e.name, err}
		} else {
			out[i] = info{e.name, c}
		}
	}
	if err != nil {
		return out, &fs.PathError{Op: "readdir", Path: name, Err: err}
	}
	return out, nil
}

type file struct {
	*io.SectionReader
	info info
}

func (f *file) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *file) Close() error               { return nil }

type directory struct{ info info }

func (d *directory) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *directory) Read([]byte) (int, error)   { return 0, errors.New("is a directory") }
func (d *directory) Close() error               { return nil }

// Open opens a regular file or a directory. Other kinds, and files encrypted
// by the file system, return an error that wraps errors.ErrUnsupported.
func (v *FS) Open(name string) (fs.File, error) {
	f, err := v.open(name)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return f, nil
}

func (v *FS) open(name string) (fs.File, error) {
	n, err := v.lookup(name)
	if err != nil {
		return nil, err
	}
	i := info{name[strings.LastIndexByte(name, '/')+1:], n}
	switch n.mode & 0xf000 {
	case 0x4000:
		return &directory{i}, nil
	case 0x8000:
		c, err := v.content(n)
		if err != nil {
			return nil, err
		}
		return &file{io.NewSectionReader(c, 0, n.size), i}, nil
	}
	return nil, fmt.Errorf("not a regular file: %w", errors.ErrUnsupported)
}
