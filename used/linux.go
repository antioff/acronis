package used

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"strconv"
	"strings"
)

// add переносит занятое место вложенного тома, который лежит с байта base.
func (m *Map) add(c *Map, from, to, base int64) {
	if c.Full {
		m.mark(base, to-from)
		return
	}
	for off := from; off < to; {
		if off%(Unit*64) == 0 && c.bits[off/(Unit*64)] == 0 {
			off += Unit * 64
			continue
		}
		n := min(Unit-off%Unit, to-off)
		if c.Used(off, n) {
			m.mark(base+off-from, n)
		}
		off += n
	}
}

// --- Btrfs ---

type btrfsChunk struct {
	logical, length, kind int64
	stripes               [][2]int64 // номер устройства, смещение на нём
	stripeLen             int64
	sub                   int64
}

type btrfsVol struct {
	r      io.ReaderAt
	dev    int64
	node   int64
	chunks []btrfsChunk
}

func (v *btrfsVol) addChunk(logical int64, b []byte) (size int) {
	c := btrfsChunk{logical: logical, length: int64(le.Uint64(b)), stripeLen: int64(le.Uint64(b[16:])),
		kind: int64(le.Uint64(b[24:])), sub: int64(le.Uint16(b[46:]))}
	n := int(le.Uint16(b[44:]))
	for i := range n {
		c.stripes = append(c.stripes, [2]int64{int64(le.Uint64(b[48+32*i:])), int64(le.Uint64(b[56+32*i:]))})
	}
	v.chunks = append(v.chunks, c)
	return 48 + 32*n
}

func (v *btrfsVol) chunk(logical int64) (btrfsChunk, error) {
	for _, c := range v.chunks {
		if logical >= c.logical && logical < c.logical+c.length {
			return c, nil
		}
	}
	return btrfsChunk{}, fmt.Errorf("нет участка для адреса %d", logical)
}

const btrfsStriped = 1<<3 | 1<<6 | 1<<7 | 1<<8 // RAID0, 10, 5, 6

// walk обходит дерево и отдаёт записи листьев.
func (v *btrfsVol) walk(addr int64, level int, item func(objectid uint64, kind byte, offset int64, data []byte) error) error {
	c, err := v.chunk(addr)
	if err != nil {
		return err
	}
	if c.kind&btrfsStriped != 0 {
		return errors.New("метаданные распределены по нескольким дискам")
	}
	var b []byte
	err = errors.New("метаданные на другом диске")
	for _, s := range c.stripes { // вторая копия, если первая испорчена
		if s[0] != v.dev {
			continue
		}
		if b, err = read(v.r, s[1]+addr-c.logical, int(v.node)); err != nil {
			continue
		}
		if int64(le.Uint64(b[0x30:])) == addr && int(b[0x64]) == level || level < 0 {
			break
		}
		err = errors.New("неверный узел дерева")
	}
	if err != nil {
		return err
	}
	level = int(b[0x64])
	if level > 7 || int64(le.Uint64(b[0x30:])) != addr {
		return errors.New("неверный узел дерева")
	}
	for i := range int(le.Uint32(b[0x60:])) {
		if level > 0 {
			if err := v.walk(int64(le.Uint64(b[101+33*i+17:])), level-1, item); err != nil {
				return err
			}
			continue
		}
		k := b[101+25*i:]
		data := b[101+le.Uint32(k[17:]):][:le.Uint32(k[21:])]
		if err := item(le.Uint64(k), k[8], int64(le.Uint64(k[9:])), data); err != nil {
			return err
		}
	}
	return nil
}

func scanBtrfs(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("btrfs", size)
	sb := h[65536:]
	u64 := func(o int) int64 { return int64(le.Uint64(sb[o:])) }
	m.Label = cstr(sb[0x12b:][:256])
	if u64(0x88) > 1 {
		return m, errors.New("том лежит на нескольких дисках")
	}
	if le.Uint64(sb[0xbc:])&(1<<12|1<<13|1<<14) != 0 {
		return m, errors.New("новый вариант формата")
	}
	if u64(0x60) != 0 {
		return m, errDirty
	}
	v := &btrfsVol{r: r, dev: u64(0xc9), node: int64(le.Uint32(sb[0x94:]))}
	if v.node < 4096 || v.node > 65536 {
		return m, errors.New("неверный суперблок")
	}
	for a := sb[0x32b:][:le.Uint32(sb[0xa0:])]; len(a) > 17; {
		a = a[17+v.addChunk(int64(le.Uint64(a[9:])), a[17:]):]
	}
	sys := len(v.chunks)
	err := v.walk(u64(0x58), -1, func(_ uint64, kind byte, off int64, d []byte) error {
		if kind == 228 {
			v.addChunk(off, d)
		}
		return nil
	})
	if err != nil {
		return m, err
	}
	v.chunks = v.chunks[sys:]
	var extents int64
	err = v.walk(u64(0x50), -1, func(id uint64, kind byte, _ int64, d []byte) error {
		if id == 2 && kind == 132 {
			extents = int64(le.Uint64(d[176:]))
		}
		return nil
	})
	if err != nil {
		return m, err
	}
	for _, c := range v.chunks {
		if c.kind&btrfsStriped != 0 { // на одном диске такого не бывает
			return m, errors.New("том лежит на нескольких дисках")
		}
	}
	err = v.walk(extents, -1, func(id uint64, kind byte, off int64, d []byte) error {
		if kind == 169 {
			off = v.node
		} else if kind != 168 {
			return nil
		}
		c, err := v.chunk(int64(id))
		if err != nil {
			return err
		}
		for _, s := range c.stripes {
			if s[0] == v.dev {
				m.mark(s[1]+int64(id)-c.logical, off)
			}
		}
		return nil
	})
	for _, off := range []int64{64 << 10, 64 << 20, 256 << 30} {
		m.mark(off, 4096)
	}
	m.mark(0, 1<<20)
	return m, err
}

// --- F2FS ---

func scanF2FS(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("f2fs", size)
	sb := h[1024:]
	u := func(o int) int64 { return int64(le.Uint32(sb[o:])) }
	m.Label = strings.TrimRight(utf16le(sb[124:][:128]), "\x00")
	const seg = 512
	if u(16) != 12 || u(20) != 9 || int64(le.Uint64(sb[36:]))*4096 > size {
		return m, errors.New("неверный суперблок")
	}
	cpAddr, sitAddr, mainAddr, mainSegs := u(76), u(80), u(92), u(68)
	var cp []byte
	var base int64
	for i := range int64(2) {
		b, err := read(r, (cpAddr+i*seg)*4096, 4096)
		if err != nil {
			return m, err
		}
		total := int64(le.Uint32(b[136:]))
		if total < 2 || total > seg {
			continue
		}
		e, err := read(r, (cpAddr+i*seg+total-1)*4096, 8)
		if err == nil && bytes.Equal(b[:8], e) && (cp == nil || le.Uint64(b) > le.Uint64(cp)) {
			cp, base = b, cpAddr+i*seg
		}
	}
	if cp == nil {
		return m, errors.New("нет контрольной точки")
	}
	flags := le.Uint32(cp[132:])
	if flags&1 == 0 || flags&8 != 0 {
		return m, errDirty
	}
	m.mark(0, mainAddr*4096)
	mark := func(segno int64, e []byte) {
		for i, x := range e[2:66] {
			for ; x != 0; x &= x - 1 {
				bit := 7 - bits.TrailingZeros8(x)
				m.mark((mainAddr+segno*seg+int64(i*8+bit))*4096, 4096)
			}
		}
	}
	// У каждого блока таблицы две копии. Берутся обе: лишнее не вредит.
	copyBlocks := u(56) / 2 * seg
	for s := int64(0); s < mainSegs; s += 55 {
		for c := range int64(2) {
			b, err := read(r, (sitAddr+c*copyBlocks+s/55)*4096, 4096)
			if err != nil {
				return m, err
			}
			for i := int64(0); i < 55 && s+i < mainSegs; i++ {
				mark(s+i, b[74*i:])
			}
		}
	}
	// Последние изменения таблицы лежат в журнале внутри контрольной точки.
	at := (base + int64(le.Uint32(cp[140:]))) * 4096
	if flags&4 != 0 {
		at += 507
	} else {
		at += 2*4096 + 3584
	}
	j, err := read(r, at, 507)
	if err != nil {
		return m, err
	}
	n := int(le.Uint16(j))
	if n > 6 {
		return m, errors.New("неверный журнал")
	}
	for i := range n {
		e := j[2+78*i:]
		mark(int64(le.Uint32(e)), e[4:])
	}
	m.mark((mainAddr+mainSegs*seg)*4096, size)
	return m, nil
}

// --- JFS ---

func scanJFS(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("jfs", size)
	sb := h[32768:]
	m.Label = cstr(sb[152:168])
	bs := int64(le.Uint32(sb[16:]))
	blocks := int64(le.Uint64(sb[8:])) * 512 / max(bs, 512)
	if bs != 4096 || blocks*bs > size {
		return m, errors.New("неверный суперблок")
	}
	if le.Uint32(sb[40:]) != 0 {
		return m, errDirty
	}
	type run struct{ off, n, at int64 }
	var runs []run
	var walk func(p []byte, depth int) error
	walk = func(p []byte, depth int) error {
		n := int(le.Uint16(p[18:]))
		for i := 2; i < n; i++ {
			x := p[16*i:]
			off := int64(x[3])<<32 | int64(le.Uint32(x[4:]))
			w := le.Uint32(x[8:])
			at := int64(w>>24)<<32 | int64(le.Uint32(x[12:]))
			if p[16]&2 != 0 {
				runs = append(runs, run{off, int64(w & 0xffffff), at})
				continue
			}
			b, err := read(r, at*bs, 4096)
			if err != nil || depth > 8 {
				return errors.Join(err, errors.New("неверная карта занятого места"))
			}
			if err := walk(b, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	ino, err := read(r, 0xb000+2*512, 512)
	if err != nil {
		return m, err
	}
	if err := walk(ino[224:], 0); err != nil {
		return m, err
	}
	for d := int64(0); d*8192 < blocks; d++ {
		page, at := d+d>>10+d>>20+4, int64(-1)
		for _, x := range runs {
			if page >= x.off && page < x.off+x.n {
				at = x.at + page - x.off
			}
		}
		if at < 0 {
			return m, errors.New("карта занятого места неполная")
		}
		b, err := read(r, at*bs, 4096)
		if err != nil {
			return m, err
		}
		for w := range int64(256) {
			x := le.Uint32(b[2048+4*w:]) | le.Uint32(b[3072+4*w:])
			for ; x != 0; x &= x - 1 {
				if n := d*8192 + w*32 + int64(31-bits.TrailingZeros32(x)); n < blocks {
					m.mark(n*bs, bs)
				}
			}
		}
	}
	m.mark(blocks*bs, size) // журнал и место fsck лежат после карты
	return m, nil
}

// --- программный RAID (mdadm) ---

func mdSuper(h []byte) []byte {
	for _, off := range []int{0, 4096} {
		if le.Uint32(h[off:]) == 0xa92b4efc && le.Uint32(h[off+4:]) == 1 {
			return h[off:]
		}
	}
	return nil
}

func isMD(h []byte) bool { return mdSuper(h) != nil }

// Метаданные 0.90 и 1.0 лежат в конце раздела, а том начинается с нуля: он
// опознаётся сам, конец раздела отмечается занятым всегда.
func scanMD(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	sb := mdSuper(h)
	m := newMap("mdraid", size)
	m.Label = cstr(sb[32:64])
	level, disks := int32(le.Uint32(sb[72:])), le.Uint32(sb[92:])
	off, n := int64(le.Uint64(sb[128:]))*512, int64(le.Uint64(sb[80:]))*512
	if level != 1 && !(disks == 1 && (level == 0 || level == -1)) {
		return m, fmt.Errorf("RAID %d распределён по дискам", level)
	}
	if n == 0 {
		n = int64(le.Uint64(sb[136:])) * 512
	}
	if off < 4096 || n <= 0 || off+n > size {
		return m, errors.New("неверный заголовок")
	}
	depth := r.(*nested).depth
	if depth > 3 {
		return m, errors.New("слишком глубокая вложенность")
	}
	inner := io.NewSectionReader(r, off, n)
	c := scan(inner, n, depth+1)
	m.mark(0, off)
	m.mark(off+n, size)
	m.add(c, 0, n, off)
	m.Children = []Child{{c, m.Label, n, inner}}
	return m, nil
}

// --- LVM ---

func lvmLabel(h []byte) int {
	for off := 0; off < 2048; off += 512 {
		if at(h, off, "LABELONE") && at(h, off+24, "LVM2 001") {
			return off
		}
	}
	return -1
}

func isLVM(h []byte) bool { return lvmLabel(h) >= 0 }

type segment struct{ log, n, phys int64 }

// linear читает том, собранный из кусков одного диска.
type linear struct {
	r    io.ReaderAt
	segs []segment
}

func (l *linear) ReadAt(p []byte, off int64) (int, error) {
	done := 0
	for done < len(p) {
		at := off + int64(done)
		ok := false
		for _, s := range l.segs {
			if at >= s.log && at < s.log+s.n {
				n := min(int64(len(p)-done), s.log+s.n-at)
				k, err := l.r.ReadAt(p[done:][:n], s.phys+at-s.log)
				done += k
				if int64(k) < n {
					return done, err
				}
				ok = true
				break
			}
		}
		if !ok {
			return done, io.EOF
		}
	}
	return done, nil
}

func scanLVM(r io.ReaderAt, h []byte, size int64) (*Map, error) {
	m := newMap("LVM", size)
	label := lvmLabel(h)
	pv := h[label+int(le.Uint32(h[label+20:])):]
	id := string(pv[:32])
	p := pv[40:]
	for le.Uint64(p) != 0 || le.Uint64(p[8:]) != 0 {
		p = p[16:]
	}
	p = p[16:]
	mda, mdaSize := int64(le.Uint64(p)), int64(le.Uint64(p[8:]))
	if mda == 0 {
		return m, errors.New("на этом диске нет описания группы томов")
	}
	head, err := read(r, mda, 512)
	if err != nil {
		return m, err
	}
	off, n := int64(le.Uint64(head[40:])), int64(le.Uint64(head[48:]))
	if off < 512 || off >= mdaSize || n <= 0 || n > mdaSize {
		return m, errors.New("неверное описание группы томов")
	}
	text, err := read(r, mda+off, int(min(n, mdaSize-off)))
	if err != nil {
		return m, err
	}
	if rest := n - int64(len(text)); rest > 0 { // описание записано по кругу
		b, err := read(r, mda+512, int(rest))
		if err != nil {
			return m, err
		}
		text = append(text, b...)
	}
	vgName, vg := lvmParse(string(text))
	if vg == nil {
		return m, errors.New("неверное описание группы томов")
	}
	m.Label = vgName
	extent := vg.num("extent_size") * 512
	self, start, count := "", int64(0), int64(0)
	for name, v := range vg.sub["physical_volumes"].sub {
		if strings.ReplaceAll(v.str("id"), "-", "") == id {
			self, start, count = name, v.num("pe_start")*512, v.num("pe_count")
		}
	}
	if self == "" || extent <= 0 || start+count*extent > size {
		return m, errors.New("диск не найден в описании группы томов")
	}
	depth := r.(*nested).depth
	if depth > 3 {
		return m, errors.New("слишком глубокая вложенность")
	}
	m.mark(0, start)
	m.mark(start+count*extent, size)
	if vg.sub["logical_volumes"] == nil {
		return m, nil
	}
	for name, lv := range vg.sub["logical_volumes"].sub {
		l := &linear{r: r}
		simple, end := strings.Contains(lv.val["status"], "VISIBLE"), int64(0)
		for k, s := range lv.sub {
			if !strings.HasPrefix(k, "segment") {
				continue
			}
			list := strings.Split(strings.Trim(s.val["stripes"], "[] "), ",")
			from, n := s.num("start_extent")*extent, s.num("extent_count")*extent
			if s.str("type") != "striped" || len(list) != 2 {
				simple = false
			}
			per := n / max(s.num("stripe_count"), 1)
			for i := 0; i+1 < len(list); i += 2 {
				at, err := strconv.ParseInt(strings.TrimSpace(list[i+1]), 10, 64)
				if err != nil {
					return m, errors.New("неверное описание группы томов")
				}
				if strings.Trim(strings.TrimSpace(list[i]), `"`) != self {
					simple = false
					continue
				}
				l.segs = append(l.segs, segment{from, per, start + at*extent})
			}
			end = max(end, from+n)
		}
		if !simple { // часть тома на другом диске, снимок, тонкий том, RAID
			for _, s := range l.segs {
				m.mark(s.phys, s.n)
			}
			continue
		}
		c := scan(l, end, depth+1)
		for _, s := range l.segs {
			m.add(c, s.log, s.log+s.n, s.phys)
		}
		m.Children = append(m.Children, Child{c, name, end, l})
	}
	return m, nil
}

// lvmNode: раздел описания LVM.
type lvmNode struct {
	val map[string]string
	sub map[string]*lvmNode
}

func (n *lvmNode) str(k string) string { return strings.Trim(n.val[k], `"`) }
func (n *lvmNode) num(k string) int64  { v, _ := strconv.ParseInt(n.val[k], 10, 64); return v }

func lvmParse(text string) (string, *lvmNode) {
	root := &lvmNode{map[string]string{}, map[string]*lvmNode{}}
	stack := []*lvmNode{root}
	pending := ""
	for line := range strings.SplitSeq(strings.TrimRight(text, "\x00"), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 && strings.Count(line[:i], `"`)%2 == 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if pending != "" || strings.HasSuffix(line, "[") { // список на нескольких строках
			pending += line
			if !strings.HasSuffix(line, "]") {
				continue
			}
			line, pending = pending, ""
		}
		top := stack[len(stack)-1]
		if name, ok := strings.CutSuffix(line, "{"); ok {
			n := &lvmNode{map[string]string{}, map[string]*lvmNode{}}
			top.sub[strings.TrimSpace(name)] = n
			stack = append(stack, n)
		} else if line == "}" && len(stack) > 1 {
			stack = stack[:len(stack)-1]
		} else if k, v, ok := strings.Cut(line, "="); ok {
			top.val[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	for name, n := range root.sub {
		if n.sub["physical_volumes"] != nil {
			return name, n
		}
	}
	return "", nil
}
