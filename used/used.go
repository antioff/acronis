// Package used находит на томе занятые места: по картам самой файловой системы,
// без монтирования и без чужих программ. Нужен для снятия образов: свободное
// место в архив не попадает.
//
// Правило одно: сомневаешься, считай занятым. Незнакомая, испорченная или
// неправильно отключённая файловая система копируется целиком.
package used

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
)

// Unit: точность карты в байтах.
const Unit = 4096

// Map описывает том.
type Map struct {
	FS    string // "ext4", "ntfs"..., "" если не опознана
	Label string
	Full  bool   // карты нет, том копируется целиком
	Note  string // почему целиком
	// Children: тома внутри этого (LVM, RAID)
	Children []Child

	size int64
	bits []uint64 // бит на Unit байт, nil при Full
}

// Child: том внутри другого тома.
type Child struct {
	*Map
	Name string
	Size int64
	io.ReaderAt
}

var le, be = binary.LittleEndian, binary.BigEndian

func newMap(fs string, size int64) *Map {
	return &Map{FS: fs, size: size, bits: make([]uint64, (size+Unit*64-1)/(Unit*64))}
}

// mark отмечает занятыми байты [off, off+n).
func (m *Map) mark(off, n int64) {
	end := min(off+n, m.size)
	off = max(off, 0)
	if off >= end {
		return
	}
	m.set(off/Unit, (end+Unit-1)/Unit, true)
}

// free отмечает свободными блоки, которые лежат в [off, off+n) целиком.
func (m *Map) free(off, n int64) {
	end := min(off+n, m.size)
	if off = (max(off, 0) + Unit - 1) / Unit; off < end/Unit {
		m.set(off, end/Unit, false)
	}
}

func (m *Map) set(from, to int64, v bool) {
	for from < to {
		w, b := from/64, uint(from%64)
		n := min(64-int64(b), to-from)
		mask := (^uint64(0) >> (64 - uint(n))) << b
		if v {
			m.bits[w] |= mask
		} else {
			m.bits[w] &^= mask
		}
		from += n
	}
}

// Used сообщает, есть ли занятое в [off, off+n).
func (m *Map) Used(off, n int64) bool {
	if m.Full {
		return true
	}
	for u := off / Unit; u < (min(off+n, m.size)+Unit-1)/Unit; u++ {
		if m.bits[u/64]>>(u%64)&1 != 0 {
			return true
		}
	}
	return false
}

// Bytes: сколько байт попадёт в архив до сжатия.
func (m *Map) Bytes() int64 {
	if m.Full {
		return m.size
	}
	n := 0
	for _, w := range m.bits {
		n += bits.OnesCount64(w)
	}
	return min(int64(n)*Unit, m.size)
}

func full(fs, note string, size int64) *Map { return &Map{FS: fs, Full: true, Note: note, size: size} }

// dirty: карта на диске может отставать от журнала.
const dirtyNote = "том не был отключён как положено, поэтому копируется целиком"

var errDirty = errors.New(dirtyNote)

func read(r io.ReaderAt, off int64, n int) ([]byte, error) {
	if off < 0 || n < 0 || n > 1<<30 {
		return nil, fmt.Errorf("bad read at %d, %d bytes", off, n)
	}
	b := make([]byte, n)
	if k, err := r.ReadAt(b, off); k < n {
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return b, nil
}

type prober struct {
	name  string
	match func(h []byte) bool
	scan  func(r io.ReaderAt, h []byte, size int64) (*Map, error)
}

// headSize: начало тома, по которому он опознаётся.
const headSize = 160 << 10

func at(h []byte, off int, magic string) bool {
	return off+len(magic) <= len(h) && string(h[off:off+len(magic)]) == magic
}

var probers []prober

func init() {
	probers = []prober{
		{"LUKS", func(h []byte) bool { return at(h, 0, "LUKS\xba\xbe") }, nil},
		{"BitLocker", func(h []byte) bool {
			return at(h, 3, "-FVE-FS-") || at(h, 3, "MSWIN4.1") && at(h, 0x1a8, "\x3b\xd6\x67\x49")
		}, nil},
		{"ReFS", func(h []byte) bool { return at(h, 3, "ReFS\x00") }, nil},
		{"APFS", func(h []byte) bool { return at(h, 32, "NXSB") }, nil},
		{"mdraid", isMD, scanMD},
		{"LVM", isLVM, scanLVM},
		{"swap", isSwap, scanSwap},
		{"ntfs", func(h []byte) bool { return at(h, 3, "NTFS    ") }, scanNTFS},
		{"exfat", func(h []byte) bool { return at(h, 3, "EXFAT   ") }, scanExFAT},
		{"btrfs", func(h []byte) bool { return at(h, 0x10040, "_BHRfS_M") }, scanBtrfs},
		{"xfs", func(h []byte) bool { return at(h, 0, "XFSB") }, scanXFS},
		{"ext", func(h []byte) bool { return at(h, 0x438, "\x53\xef") }, scanExt},
		{"f2fs", func(h []byte) bool { return at(h, 0x400, "\x10\x20\xf5\xf2") }, scanF2FS},
		{"jfs", func(h []byte) bool { return at(h, 0x8000, "JFS1") }, scanJFS},
		{"hfs+", func(h []byte) bool { return at(h, 0x400, "H+") || at(h, 0x400, "HX") }, scanHFS},
		{"reiserfs", func(h []byte) bool {
			return at(h, 0x10034, "ReIsEr2Fs") || at(h, 0x10034, "ReIsEr3Fs") || at(h, 0x10034, "ReIsErFs")
		}, scanReiser},
		{"zfs", isZFS, nil},
		{"fat", isFAT, scanFAT},
	}
}

// Scan опознаёт том размером size, который начинается с нуля r.
func Scan(r io.ReaderAt, size int64) *Map { return scan(r, size, 0) }

func scan(r io.ReaderAt, size int64, depth int) (m *Map) {
	h := make([]byte, min(headSize, size))
	if n, err := r.ReadAt(h, 0); n < len(h) && err != io.EOF {
		return full("", "начало тома не читается: "+err.Error(), size)
	}
	if len(h) < headSize {
		h = append(h, make([]byte, headSize-len(h))...)
	}
	for _, p := range probers {
		if !p.match(h) {
			continue
		}
		if p.scan == nil {
			return full(p.name, "свободное место в "+p.name+" не определяется, копируется целиком", size)
		}
		m, err := func() (m *Map, err error) {
			// Карта испорченного тома может увести за границы: это не повод падать.
			defer func() {
				if e := recover(); e != nil {
					m, err = nil, fmt.Errorf("испорченные данные: %v", e)
				}
			}()
			return p.scan(&nested{r, depth}, h, size)
		}()
		if err != nil {
			fs := p.name
			if m != nil {
				fs = m.FS
			}
			note := err.Error()
			if err != errDirty {
				note = "карта занятого места не прочитана (" + note + "), копируется целиком"
			}
			return full(fs, note, size)
		}
		if !m.Full {
			// Начало и конец тома: загрузчики, запасные заголовки, метки.
			m.mark(0, 64<<10)
			m.mark(size-1<<20, 1<<20)
		}
		return m
	}
	return full("", "файловая система не опознана, копируется целиком", size)
}

// nested помнит глубину вложенности томов.
type nested struct {
	io.ReaderAt
	depth int
}

func (m *Map) bitmap(b []byte, count, base, block int64, lsb bool) {
	for i := int64(0); i < count; {
		if i%8 == 0 && b[i/8] == 0 {
			i += 8
			continue
		}
		bit := uint(i % 8)
		if !lsb {
			bit = 7 - bit
		}
		if b[i/8]>>bit&1 != 0 {
			m.mark(base+i*block, block)
		}
		i++
	}
}

// --- ext2, ext3, ext4 ---

func scanExt(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	sb := h[1024:2048]
	u32 := func(o int) int64 { return int64(le.Uint32(sb[o:])) }
	compat, incompat, ro := u32(0x5c), u32(0x60), u32(0x64)
	name := "ext2"
	if incompat&(0x40|0x80|0x200) != 0 || ro&(0x8|0x10|0x20|0x40|0x400) != 0 {
		name = "ext4"
	} else if compat&4 != 0 {
		name = "ext3"
	}
	m := newMap(name, size)
	m.Label = cstr(sb[0x78:0x88])
	if incompat&0x8 != 0 {
		return m, errors.New("внешний журнал")
	}
	if incompat&0x4 != 0 || le.Uint16(sb[0x3a:])&1 == 0 {
		return m, errDirty
	}
	block := int64(1024) << u32(0x18)
	cluster := block
	if ro&0x200 != 0 {
		cluster = 1024 << u32(0x1c)
	}
	blocks, first, perGroup := u32(4), u32(0x14), u32(0x20)
	descSize := int64(32)
	if incompat&0x80 != 0 {
		blocks |= u32(0x150) << 32
		descSize = int64(le.Uint16(sb[0xfe:]))
	}
	if block > 65536 || perGroup == 0 || descSize < 32 || blocks*block > size+block {
		return m, errors.New("неверный суперблок")
	}
	groups := (blocks - first + perGroup - 1) / perGroup
	perDesc := block / descSize
	descBlocks := (groups + perDesc - 1) / perDesc
	metaBG, firstMeta := incompat&0x10 != 0, u32(0x104)
	inodeBlocks := (u32(0x28)*max(int64(le.Uint16(sb[0x58:])), 128) + block - 1) / block
	hasSuper := func(g int64) bool {
		if g <= 1 || ro&1 == 0 || compat&0x200 != 0 {
			return true
		}
		for _, p := range []int64{3, 5, 7} {
			n := g
			for n%p == 0 {
				n /= p
			}
			if n == 1 {
				return true
			}
		}
		return false
	}
	shift := int64(0) // bigalloc с блоком 1 КиБ: группа начинается с нулевого блока, а не с суперблока
	if block == 1024 && first == 0 {
		shift = 1
	}
	var desc []byte
	for g := range groups {
		if g%perDesc == 0 {
			at := first + 1 + g/perDesc + shift
			if metaBG && g/perDesc >= firstMeta {
				at = first + g*perGroup
				if hasSuper(g) {
					at++
				}
				if g == 0 {
					at += shift
				}
			}
			var err error
			if desc, err = read(r, at*block, int(block)); err != nil {
				return m, err
			}
		}
		d := desc[g%perDesc*descSize:][:descSize]
		addr := func(lo, hi int) int64 {
			v := int64(le.Uint32(d[lo:]))
			if descSize >= 64 {
				v |= int64(le.Uint32(d[hi:])) << 32
			}
			return v
		}
		start := first + g*perGroup
		count := min(perGroup, blocks-start)
		// Служебное отмечается всегда: у части групп карта на диске не заполнена.
		m.mark(addr(0, 0x20)*block, block)
		m.mark(addr(4, 0x24)*block, block)
		m.mark(addr(8, 0x28)*block, inodeBlocks*block)
		if metaBG && g/perDesc >= firstMeta {
			m.mark(start*block, (2+shift)*block)
		} else if hasSuper(g) {
			m.mark(start*block, (1+shift+descBlocks+int64(le.Uint16(sb[0xce:])))*block)
		}
		if le.Uint16(d[0x12:])&2 != 0 && ro&(0x10|0x400) != 0 { // BLOCK_UNINIT
			continue
		}
		b, err := read(r, addr(0, 0x20)*block, int(block))
		if err != nil {
			return m, err
		}
		per := cluster / block
		m.bitmap(b, (count+per-1)/per, start*block, cluster, true)
	}
	m.mark(blocks*block, size)
	return m, nil
}

func cstr(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(bytes.TrimRight(b, " "))
}

// --- FAT12, FAT16, FAT32 ---

func isFAT(h []byte) bool {
	ss, sc := le.Uint16(h[11:]), h[13]
	return h[510] == 0x55 && h[511] == 0xaa && (h[0] == 0xeb || h[0] == 0xe9) && ss >= 512 && ss <= 4096 && ss&(ss-1) == 0 &&
		sc != 0 && sc&(sc-1) == 0 && le.Uint16(h[14:]) != 0 && (h[16] == 1 || h[16] == 2) && h[21] >= 0xf0
}

func scanFAT(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	ss, sc := int64(le.Uint16(h[11:])), int64(h[13])
	fatLen, total := int64(le.Uint16(h[22:])), int64(le.Uint16(h[19:]))
	if fatLen == 0 {
		fatLen = int64(le.Uint32(h[36:]))
	}
	if total == 0 {
		total = int64(le.Uint32(h[32:]))
	}
	fat := int64(le.Uint16(h[14:]))
	data := fat + int64(h[16])*fatLen + (int64(le.Uint16(h[17:]))*32+ss-1)/ss
	clusters := (total - data) / sc
	width, name, label := int64(32), "fat32", h[71:82]
	if clusters < 4085 {
		width, name = 12, "fat12"
	} else if clusters < 65525 {
		width, name = 16, "fat16"
	}
	active := int64(0)
	if width != 32 {
		label = h[43:54]
	} else if f := h[40]; f&0x80 != 0 { // зеркала нет, работает одна копия FAT
		active = int64(f & 15)
	}
	m := newMap(name, size)
	if m.Label = cstr(label); m.Label == "NO NAME" {
		m.Label = ""
	}
	if clusters < 1 || total*ss > size+ss || (clusters+2)*width/8 > fatLen*ss {
		return m, errors.New("неверный загрузочный сектор")
	}
	t, err := read(r, (fat+active*fatLen)*ss, int((clusters+2)*width/8+4)&^3+4)
	if err != nil {
		return m, err
	}
	m.mark(0, data*ss)
	for c := int64(2); c < clusters+2; c++ {
		var v, bad uint32
		switch width {
		case 32:
			v, bad = le.Uint32(t[c*4:])&0x0fffffff, 0x0ffffff7
		case 16:
			v, bad = uint32(le.Uint16(t[c*2:])), 0xfff7
		default:
			v, bad = uint32(le.Uint16(t[c*3/2:]))>>(c%2*4)&0xfff, 0xff7
		}
		if v != 0 && v != bad {
			m.mark((data+(c-2)*sc)*ss, sc*ss)
		}
	}
	m.mark((data+clusters*sc)*ss, size)
	return m, nil
}

// --- exFAT ---

func scanExFAT(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("exfat", size)
	ss := int64(1) << h[108]
	cs := ss << h[109]
	fat, heap := int64(le.Uint32(h[80:]))*ss, int64(le.Uint32(h[88:]))*ss
	clusters := int64(le.Uint32(h[92:]))
	if cs < 512 || cs > 32<<20 || heap+clusters*cs > size {
		return m, errors.New("неверный загрузочный сектор")
	}
	if le.Uint16(h[106:])&1 != 0 {
		fat += int64(le.Uint32(h[84:])) * ss
	}
	// chain читает цепочку кластеров, не больше limit байт
	chain := func(c, limit int64) ([]byte, error) {
		var out []byte
		for int64(len(out)) < limit && c >= 2 && c < clusters+2 {
			b, err := read(r, heap+(c-2)*cs, int(cs))
			if err != nil {
				return nil, err
			}
			out = append(out, b...)
			n, err := read(r, fat+c*4, 4)
			if err != nil {
				return nil, err
			}
			c = int64(le.Uint32(n))
		}
		return out, nil
	}
	root, err := chain(int64(le.Uint32(h[96:])), 64<<20)
	if err != nil {
		return m, err
	}
	second := le.Uint16(h[106:]) & 1
	var bm []byte
	for ; len(root) >= 32 && root[0] != 0; root = root[32:] {
		switch root[0] {
		case 0x81:
			if uint16(root[1]&1) == second || bm == nil {
				if bm, err = chain(int64(le.Uint32(root[20:])), int64(le.Uint64(root[24:]))); err != nil {
					return m, err
				}
			}
		case 0x83:
			m.Label = utf16le(root[2:][:min(int(root[1]), 11)*2])
		}
	}
	if int64(len(bm)) < (clusters+7)/8 {
		return m, errors.New("нет карты кластеров")
	}
	m.mark(0, heap)
	m.bitmap(bm, clusters, heap, cs, true)
	m.mark(heap+clusters*cs, size)
	return m, nil
}

func utf16le(b []byte) string {
	var r []rune
	for ; len(b) >= 2; b = b[2:] {
		r = append(r, rune(le.Uint16(b)))
	}
	return string(r)
}

// --- NTFS ---

type ntfsVol struct {
	r             io.ReaderAt
	ss, cs, mft   int64
	record, total int64
}

func ntfsOpen(r io.ReaderAt, h []byte) (v ntfsVol, err error) {
	v = ntfsVol{r: r, ss: int64(le.Uint16(h[11:]))}
	sc := int64(h[13])
	if h[13] > 0x80 {
		sc = 1 << (256 - int(h[13]))
	}
	v.cs, v.total = sc*v.ss, int64(le.Uint64(h[40:]))
	v.mft = int64(le.Uint64(h[48:])) * v.cs
	if v.record = int64(int8(h[64])) * v.cs; v.record < 0 {
		v.record = 1 << -int8(h[64])
	}
	if v.ss < 512 || v.ss > 4096 || v.cs < v.ss || v.cs > 2<<20 || v.record < 512 || v.record > 65536 {
		err = errors.New("неверный загрузочный сектор")
	}
	return
}

// attr возвращает атрибут записи n: резидентное значение или карту участков.
func (v ntfsVol) attr(n int64, kind uint32) (value []byte, runs [][2]int64, size int64, err error) {
	b, err := read(v.r, v.mft+n*v.record, int(v.record))
	if err != nil {
		return
	}
	if string(b[:4]) != "FILE" {
		return nil, nil, 0, errors.New("неверная запись MFT")
	}
	usa, count := int(le.Uint16(b[4:])), int(le.Uint16(b[6:]))
	for i := 1; i < count; i++ {
		copy(b[i*512-2:], b[usa+2*i:usa+2*i+2])
	}
	for a := b[le.Uint16(b[20:]):]; ; {
		t, n := le.Uint32(a), le.Uint32(a[4:])
		if t == 0xffffffff || n < 16 {
			return nil, nil, 0, errors.New("атрибут не найден")
		}
		if t != kind || a[9] != 0 { // только без имени
			a = a[n:]
			continue
		}
		if a[8] == 0 {
			o := le.Uint16(a[20:])
			return a[o:][:le.Uint32(a[16:])], nil, 0, nil
		}
		size = int64(le.Uint64(a[48:]))
		lcn, p := int64(0), a[le.Uint16(a[32:]):]
		for p[0] != 0 {
			ln, on := int(p[0]&15), int(p[0]>>4)
			num := func(b []byte, signed bool) (x int64) {
				for i := len(b) - 1; i >= 0; i-- {
					x = x<<8 | int64(b[i])
				}
				if signed && len(b) > 0 && b[len(b)-1]&0x80 != 0 {
					x -= 1 << (8 * len(b))
				}
				return
			}
			lcn += num(p[1+ln:1+ln+on], true)
			runs = append(runs, [2]int64{lcn, num(p[1:1+ln], false)})
			p = p[1+ln+on:]
		}
		return nil, runs, size, nil
	}
}

// clean: журнал пуст, том отключён как положено. Быстрый запуск и гибернация
// Windows оставляют его открытым.
func (v ntfsVol) clean() (bool, error) {
	if info, _, _, err := v.attr(3, 0x70); err != nil {
		return false, err
	} else if le.Uint16(info[10:])&1 != 0 {
		return false, nil
	}
	_, runs, _, err := v.attr(2, 0x80)
	if err != nil {
		return false, err
	}
	b, err := read(v.r, runs[0][0]*v.cs, 8192)
	if err != nil {
		return false, err
	}
	best, ok := uint64(0), true
	for page := 0; page+4096 <= len(b); page += 4096 {
		p := b[page:]
		if string(p[:4]) != "RSTR" {
			continue // 0xff: журнал очищен
		}
		area := p[le.Uint16(p[24:]):]
		if lsn := le.Uint64(area); lsn >= best {
			best, ok = lsn, le.Uint16(area[12:]) == 0xffff || le.Uint16(area[14:])&2 != 0
		}
	}
	return ok, nil
}

func scanNTFS(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("ntfs", size)
	v, err := ntfsOpen(r, h)
	if err != nil {
		return m, err
	}
	if v.total*v.ss > size {
		return m, errors.New("том больше раздела")
	}
	if name, _, _, err := v.attr(3, 0x60); err == nil {
		m.Label = utf16le(name)
	}
	if ok, err := v.clean(); err != nil {
		return m, err
	} else if !ok {
		return m, errors.New("Windows не выключена полностью (быстрый запуск или гибернация) либо том отключён неправильно")
	}
	_, runs, length, err := v.attr(6, 0x80)
	if err != nil {
		return m, err
	}
	clusters := v.total * v.ss / v.cs
	if length < (clusters+7)/8 {
		return m, errors.New("карта кластеров короче тома")
	}
	base := int64(0) // первый кластер, который описывает участок карты
	for _, run := range runs {
		for off := int64(0); off < run[1]*v.cs && base < clusters; {
			n := min(run[1]*v.cs-off, 1<<20)
			b, err := read(r, run[0]*v.cs+off, int(n))
			if err != nil {
				return m, err
			}
			m.bitmap(b, min(n*8, clusters-base), base*v.cs, v.cs, true)
			base += n * 8
			off += n
		}
	}
	if base < clusters {
		return m, errors.New("карта кластеров неполная")
	}
	m.mark(clusters*v.cs, size) // хвост и запасной загрузочный сектор
	return m, nil
}

// --- XFS ---

func scanXFS(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("xfs", size)
	m.Label = cstr(h[108:120])
	bs, blocks := int64(be.Uint32(h[4:])), int64(be.Uint64(h[8:]))
	agBlocks, agCount := int64(be.Uint32(h[84:])), int64(be.Uint32(h[88:]))
	v5, ss := be.Uint16(h[100:])&15 == 5, int64(be.Uint16(h[102:]))
	if bs < 512 || bs > 65536 || ss < 512 || blocks*bs > size {
		return m, errors.New("неверный суперблок")
	}
	if ok, err := xfsClean(r, h, bs, agBlocks); err != nil {
		return m, err
	} else if !ok {
		return m, errDirty
	}
	hdr, magic := int64(16), "ABTB"
	if v5 {
		hdr, magic = 56, "AB3B"
	}
	m.mark(0, size)
	for ag := range agCount {
		base := ag * agBlocks * bs
		agf, err := read(r, base+ss, 512)
		if err != nil {
			return m, err
		}
		if string(agf[:4]) != "XAGF" {
			return m, errors.New("неверный заголовок группы")
		}
		node, level := be.Uint32(agf[16:]), be.Uint32(agf[28:])
		for steps := int64(0); node != 0xffffffff; steps++ {
			b, err := read(r, base+int64(node)*bs, int(bs))
			if err != nil {
				return m, err
			}
			if string(b[:4]) != magic || steps > agBlocks {
				return m, errors.New("неверное дерево свободного места")
			}
			level = uint32(be.Uint16(b[4:]))
			n := int64(be.Uint16(b[6:]))
			if level > 0 { // спуск по левому краю
				node = be.Uint32(b[hdr+(bs-hdr)/12*8:])
				continue
			}
			for i := range n {
				rec := b[hdr+8*i:]
				start, count := int64(be.Uint32(rec)), int64(be.Uint32(rec[4:]))
				if start+count > agBlocks {
					return m, errors.New("неверное дерево свободного места")
				}
				m.free(base+start*bs, count*bs)
			}
			node = be.Uint32(b[12:])
		}
	}
	return m, nil
}

// xfsClean: последняя запись журнала сделана при отключении тома.
func xfsClean(r io.ReaderAt, h []byte, bs, agBlocks int64) (bool, error) {
	start, blocks := int64(be.Uint64(h[48:])), int64(be.Uint32(h[96:]))
	if start == 0 {
		return false, errors.New("внешний журнал")
	}
	agLog := uint(h[124])
	base := (start>>agLog*agBlocks + start&(1<<agLog-1)) * bs
	end := blocks * bs
	var last []byte
	var lastLSN uint64
	const step = 4 << 20
	for off := int64(0); off < end; off += step {
		b, err := read(r, base+off, int(min(step, end-off)))
		if err != nil {
			return false, err
		}
		for i := 0; i+512 <= len(b); i += 512 {
			if be.Uint32(b[i:]) != 0xfeedbabe {
				continue
			}
			if lsn := be.Uint64(b[i+16:]); int64(lsn&0xffffffff)*512 == off+int64(i) && lsn >= lastLSN {
				lastLSN, last = lsn, bytes.Clone(b[i:i+512])
			}
		}
	}
	if last == nil {
		return true, nil // журнал ещё не использовался
	}
	hblocks := int64(1)
	if be.Uint32(last[8:])&2 != 0 {
		hblocks = max(1, (int64(be.Uint32(last[320:]))+32767)/32768)
	}
	if be.Uint32(last[40:]) != 1 {
		return false, nil
	}
	op, err := read(r, base+(int64(lastLSN&0xffffffff)+hblocks)*512%end, 512)
	return err == nil && op[9]&0x20 != 0, err
}

// --- ReiserFS ---

func scanReiser(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("reiserfs", size)
	sb := h[65536:]
	blocks, bs := int64(le.Uint32(sb)), int64(le.Uint16(sb[44:]))
	m.Label = cstr(sb[100:116])
	if bs < 512 || blocks*bs > size {
		return m, errors.New("неверный суперблок")
	}
	if le.Uint16(sb[50:]) != 1 {
		return m, errDirty
	}
	for g := int64(0); g*bs*8 < blocks; g++ {
		at := g * bs * 8
		if g == 0 {
			at = 65536/bs + 1
		}
		b, err := read(r, at*bs, int(bs))
		if err != nil {
			return m, err
		}
		m.bitmap(b, min(bs*8, blocks-g*bs*8), g*bs*8*bs, bs, true)
	}
	m.mark(blocks*bs, size)
	return m, nil
}

// --- HFS+ ---

func scanHFS(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("hfs+", size)
	v := h[1024:]
	bs, blocks := int64(be.Uint32(v[40:])), int64(be.Uint32(v[44:]))
	if bs < 512 || blocks*bs > size+bs {
		return m, errors.New("неверный заголовок тома")
	}
	if be.Uint32(v[4:])&0x100 == 0 {
		return m, errDirty
	}
	base := int64(0)
	for e := v[128:192]; len(e) > 0 && base < blocks; e = e[8:] {
		n := int64(be.Uint32(e[4:])) * bs
		if n == 0 {
			break
		}
		b, err := read(r, int64(be.Uint32(e))*bs, int(n))
		if err != nil {
			return m, err
		}
		m.bitmap(b, min(n*8, blocks-base), base*bs, bs, false)
		base += n * 8
	}
	if base < blocks {
		return m, errors.New("карта занятого места разбросана по диску")
	}
	m.mark(blocks*bs, size)
	return m, nil
}

// --- swap ---

var swapMagic = map[string]bool{"SWAPSPACE2": true, "SWAP-SPACE": true}

func swapSig(h []byte) string { return string(h[4086:4096]) }

func isSwap(h []byte) bool {
	s := swapSig(h)
	return swapMagic[s] || s[:9] == "S1SUSPEND" || s[:9] == "S2SUSPEND" || s[:9] == "ULSUSPEND"
}

func scanSwap(_ io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("swap", size)
	m.Label = cstr(h[1052:1068])
	if !swapMagic[swapSig(h)] {
		return full("swap", "в разделе подкачки спящая система, копируется целиком", size), nil
	}
	m.mark(0, 64<<10)
	return m, nil
}

// --- ZFS ---

func isZFS(h []byte) bool {
	for off := 128 << 10; off+8 <= len(h); off += 1024 {
		if v := le.Uint64(h[off:]); v == 0x00bab10c || bits.ReverseBytes64(v) == 0x00bab10c {
			return true
		}
	}
	return false
}
