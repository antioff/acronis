package main

// Правка файла реестра Windows (SYSTEM) без самой Windows: столько, сколько
// нужно, чтобы включить драйвер контроллера диска. Новые ключи и значения
// дописываются отдельным куском в конец файла, прежние данные не двигаются.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"
)

var le = binary.LittleEndian

type hive struct {
	b    []byte // файл целиком
	free uint32 // свободное место в дописанном куске: смещение ячейки
	room uint32 // и его размер
}

const (
	hiveBase = 4096
	noCell   = 0xffffffff
	regSZ    = 1
	regEXP   = 2
	regDWORD = 4
)

var errHive = errors.New("файл реестра повреждён")

func openHive(b []byte) (*hive, error) {
	if len(b) < 2*hiveBase || string(b[:4]) != "regf" || le.Uint32(b[508:]) != hiveSum(b) {
		return nil, errHive
	}
	size := int(le.Uint32(b[40:]))
	if size == 0 || size%4096 != 0 || hiveBase+size > len(b) {
		return nil, errHive
	}
	h := &hive{b: slices.Clone(b[:hiveBase+size])}
	for off := 0; off < size; { // куски и ячейки идут подряд без пропусков
		bin := h.b[hiveBase+off:]
		n := int(le.Uint32(bin[8:]))
		if string(bin[:4]) != "hbin" || int(le.Uint32(bin[4:])) != off || n < 4096 || n%4096 != 0 || off+n > size {
			return nil, errHive
		}
		for c := 32; c < n; {
			k := int(int32(le.Uint32(bin[c:])))
			if k < 0 {
				k = -k
			}
			if k < 8 || k%8 != 0 || c+k > n {
				return nil, errHive
			}
			c += k
		}
		off += n
	}
	if k, err := h.cell(h.root(), 76); err != nil || string(k[:2]) != "nk" {
		return nil, errHive
	}
	return h, nil
}

func hiveSum(b []byte) uint32 {
	s := uint32(0)
	for i := 0; i < 508; i += 4 {
		s ^= le.Uint32(b[i:])
	}
	switch s {
	case 0:
		return 1
	case 0xffffffff:
		return 0xfffffffe
	}
	return s
}

func (h *hive) root() uint32 { return le.Uint32(h.b[36:]) }

// cell возвращает содержимое занятой ячейки, в котором не меньше need байт.
func (h *hive) cell(off uint32, need int) ([]byte, error) {
	at := int64(hiveBase) + int64(off)
	if off == noCell || at+4 > int64(len(h.b)) {
		return nil, errHive
	}
	n := -int64(int32(le.Uint32(h.b[at:])))
	if n < 4+int64(need) || at+n > int64(len(h.b)) {
		return nil, errHive
	}
	return h.b[at+4 : at+n], nil
}

// alloc занимает новую ячейку под n байт в конце файла.
func (h *hive) alloc(n int) uint32 {
	need := uint32(n+4+7) &^ 7
	if need > h.room {
		size := (need + 32 + 4095) &^ 4095
		off := uint32(len(h.b) - hiveBase)
		bin := make([]byte, size)
		copy(bin, "hbin")
		le.PutUint32(bin[4:], off)
		le.PutUint32(bin[8:], size)
		le.PutUint32(bin[32:], size-32)
		h.b = append(h.b, bin...)
		le.PutUint32(h.b[40:], uint32(len(h.b)-hiveBase))
		h.free, h.room = off+32, size-32
	}
	at := h.free
	h.free, h.room = h.free+need, h.room-need
	le.PutUint32(h.b[hiveBase+at:], uint32(-int32(need)))
	if h.room > 0 {
		le.PutUint32(h.b[hiveBase+h.free:], h.room)
	}
	return at
}

func (h *hive) put(data []byte) uint32 {
	at := h.alloc(len(data))
	copy(h.b[hiveBase+at+4:], data)
	return at
}

func regName(b []byte, narrow bool) string {
	if narrow {
		r := make([]rune, len(b))
		for i, c := range b {
			r[i] = rune(c)
		}
		return string(r)
	}
	return wide(b)
}

func wide(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = le.Uint16(b[2*i:])
	}
	return strings.TrimRight(string(utf16.Decode(u)), "\x00")
}

func (h *hive) keyName(off uint32) (string, error) {
	k, err := h.cell(off, 76)
	if err != nil || string(k[:2]) != "nk" {
		return "", errHive
	}
	n := int(le.Uint16(k[72:]))
	if 76+n > len(k) {
		return "", errHive
	}
	return regName(k[76:76+n], le.Uint16(k[2:])&0x20 != 0), nil
}

// list собирает смещения подключей из ячейки списка.
func (h *hive) list(off uint32, depth int) ([]uint32, error) {
	l, err := h.cell(off, 4)
	if err != nil {
		return nil, err
	}
	n, step := int(le.Uint16(l[2:])), 4
	kind := string(l[:2])
	if kind == "lf" || kind == "lh" {
		step = 8
	}
	if 4+n*step > len(l) || depth > 2 {
		return nil, errHive
	}
	var out []uint32
	for i := range n {
		o := le.Uint32(l[4+i*step:])
		switch kind {
		case "lf", "lh", "li":
			out = append(out, o)
		case "ri":
			sub, err := h.list(o, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
		default:
			return nil, errHive
		}
	}
	return out, nil
}

func (h *hive) subkeys(key uint32) ([]uint32, error) {
	k, err := h.cell(key, 76)
	if err != nil {
		return nil, err
	}
	if le.Uint32(k[20:]) == 0 {
		return nil, nil
	}
	return h.list(le.Uint32(k[28:]), 0)
}

// key ищет ключ path от key; ключа нет: ok=false.
func (h *hive) key(key uint32, path ...string) (_ uint32, ok bool, err error) {
next:
	for _, name := range path {
		subs, err := h.subkeys(key)
		if err != nil {
			return 0, false, err
		}
		for _, s := range subs {
			n, err := h.keyName(s)
			if err != nil {
				return 0, false, err
			}
			if strings.EqualFold(n, name) {
				key = s
				continue next
			}
		}
		return 0, false, nil
	}
	return key, true, nil
}

// create возвращает подключ name, если надо, создаёт его.
func (h *hive) create(parent uint32, name string) (uint32, error) {
	if k, ok, err := h.key(parent, name); ok || err != nil {
		return k, err
	}
	p, err := h.cell(parent, 76)
	if err != nil {
		return 0, err
	}
	// права доступа общие с родителем
	sk := le.Uint32(p[44:])
	s, err := h.cell(sk, 20)
	if err != nil || string(s[:2]) != "sk" {
		return 0, errHive
	}
	le.PutUint32(s[12:], le.Uint32(s[12:])+1)
	nk := make([]byte, 76+len(name))
	copy(nk, "nk")
	le.PutUint16(nk[2:], 0x20)
	copy(nk[4:12], p[4:12])
	le.PutUint32(nk[16:], parent)
	for _, o := range []int{28, 32, 40, 48} {
		le.PutUint32(nk[o:], noCell)
	}
	le.PutUint32(nk[44:], sk)
	le.PutUint16(nk[72:], uint16(len(name)))
	copy(nk[76:], name)
	subs, err := h.subkeys(parent)
	if err != nil {
		return 0, err
	}
	at := h.put(nk)
	i := 0
	for ; i < len(subs); i++ {
		n, err := h.keyName(subs[i])
		if err != nil {
			return 0, err
		}
		if strings.ToUpper(n) > strings.ToUpper(name) {
			break
		}
	}
	subs = slices.Insert(subs, i, at)
	var leaves []uint32
	for part := range slices.Chunk(subs, 500) {
		l, err := h.leaf(part)
		if err != nil {
			return 0, err
		}
		leaves = append(leaves, l)
	}
	top := leaves[0]
	if len(leaves) > 1 {
		ri := []byte("ri\x00\x00")
		le.PutUint16(ri[2:], uint16(len(leaves)))
		for _, l := range leaves {
			ri = le.AppendUint32(ri, l)
		}
		top = h.put(ri)
	}
	if p, err = h.cell(parent, 76); err != nil { // h.b мог переехать
		return 0, err
	}
	le.PutUint32(p[20:], uint32(len(subs)))
	le.PutUint32(p[28:], top)
	le.PutUint32(p[52:], max(le.Uint32(p[52:]), uint32(2*len(name))))
	return at, nil
}

// leaf: список подключей lh (Windows XP и новее) или lf (Windows 2000).
func (h *hive) leaf(keys []uint32) (uint32, error) {
	lh := le.Uint32(h.b[24:]) >= 5
	l := []byte("lf\x00\x00")
	if lh {
		l[1] = 'h'
	}
	le.PutUint16(l[2:], uint16(len(keys)))
	for _, k := range keys {
		n, err := h.keyName(k)
		if err != nil {
			return 0, err
		}
		l = le.AppendUint32(l, k)
		if lh {
			sum := uint32(0)
			for _, c := range utf16.Encode([]rune(strings.ToUpper(n))) {
				sum = sum*37 + uint32(c)
			}
			l = le.AppendUint32(l, sum)
			continue
		}
		hint := make([]byte, 4)
		for i, c := range utf16.Encode([]rune(n)) {
			if i == 4 || c > 255 {
				break
			}
			hint[i] = byte(c)
		}
		l = append(l, hint...)
	}
	return h.put(l), nil
}

// value возвращает ячейку значения name.
func (h *hive) value(key uint32, name string) ([]byte, error) {
	k, err := h.cell(key, 76)
	if err != nil {
		return nil, err
	}
	n := int(le.Uint32(k[36:]))
	if n == 0 {
		return nil, nil
	}
	l, err := h.cell(le.Uint32(k[40:]), 4*n)
	if err != nil {
		return nil, err
	}
	for i := range n {
		v, err := h.cell(le.Uint32(l[4*i:]), 20)
		if err != nil || string(v[:2]) != "vk" {
			return nil, errHive
		}
		m := int(le.Uint16(v[2:]))
		if 20+m > len(v) {
			return nil, errHive
		}
		if strings.EqualFold(regName(v[20:20+m], le.Uint16(v[16:])&1 != 0), name) {
			return v, nil
		}
	}
	return nil, nil
}

func (h *hive) dword(key uint32, name string) (uint32, bool) {
	v, err := h.value(key, name)
	if err != nil || v == nil || le.Uint32(v[12:]) != regDWORD || le.Uint32(v[4:]) != 0x80000004 {
		return 0, false
	}
	return le.Uint32(v[8:]), true
}

func (h *hive) text(key uint32, name string) string {
	v, err := h.value(key, name)
	if err != nil || v == nil {
		return ""
	}
	n := le.Uint32(v[4:])
	if n&0x80000000 != 0 {
		return wide(v[8 : 8+min(n&0x7fffffff, 4)])
	}
	d, err := h.cell(le.Uint32(v[8:]), int(min(n, 1<<20)))
	if err != nil {
		return ""
	}
	return wide(d[:min(int(n), len(d))])
}

// set записывает значение: uint32 как REG_DWORD, строку как REG_SZ или REG_EXPAND_SZ.
func (h *hive) set(key uint32, name string, value any) error {
	var kind, size, data uint32
	switch x := value.(type) {
	case uint32:
		kind, size, data = regDWORD, 0x80000004, x
	case string:
		kind = regSZ
		if strings.HasPrefix(strings.ToLower(x), `system32\`) {
			kind = regEXP
		}
		var b []byte
		for _, c := range utf16.Encode([]rune(x + "\x00")) {
			b = le.AppendUint16(b, c)
		}
		size, data = uint32(len(b)), h.put(b)
	default:
		return fmt.Errorf("неизвестный тип значения %T", value)
	}
	v, err := h.value(key, name)
	if err != nil {
		return err
	}
	if v == nil {
		vk := make([]byte, 20+len(name))
		copy(vk, "vk")
		le.PutUint16(vk[2:], uint16(len(name)))
		le.PutUint16(vk[16:], 1)
		copy(vk[20:], name)
		at := h.put(vk)
		k, err := h.cell(key, 76)
		if err != nil {
			return err
		}
		n := int(le.Uint32(k[36:]))
		var l []byte
		if n > 0 {
			old, err := h.cell(le.Uint32(k[40:]), 4*n)
			if err != nil {
				return err
			}
			l = slices.Clone(old[:4*n])
		}
		list := h.put(le.AppendUint32(l, at))
		if k, err = h.cell(key, 76); err != nil {
			return err
		}
		le.PutUint32(k[36:], uint32(n+1))
		le.PutUint32(k[40:], list)
		le.PutUint32(k[60:], max(le.Uint32(k[60:]), uint32(2*len(name))))
		if v, err = h.cell(at, 20); err != nil {
			return err
		}
	}
	le.PutUint32(v[4:], size)
	le.PutUint32(v[8:], data)
	le.PutUint32(v[12:], kind)
	k, err := h.cell(key, 76)
	if err != nil {
		return err
	}
	le.PutUint32(k[64:], max(le.Uint32(k[64:]), size&0x7fffffff))
	return nil
}

// bytes: файл для записи. Номера изменений равны: журналы рядом с файлом
// (SYSTEM.LOG) Windows применять не станет.
func (h *hive) bytes() []byte {
	seq := max(le.Uint32(h.b[4:]), le.Uint32(h.b[8:])) + 1
	le.PutUint32(h.b[4:], seq)
	le.PutUint32(h.b[8:], seq)
	le.PutUint32(h.b[508:], hiveSum(h.b))
	return h.b
}
