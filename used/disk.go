package used

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
)

// Part: раздел диска.
type Part struct {
	Num            int   // как в Linux: sda1, sda5...
	First, Sectors int64 // в секторах диска
	Type           byte  // тип MBR; у GPT подобран по GUID
	GUID           string
	Name           string // имя раздела GPT
	Active         bool
	*Map
}

// Disk: таблица разделов.
type Disk struct {
	Sector, Sectors int64
	Table           string // "mbr", "gpt", "" если таблицы нет
	Parts           []Part
	// Gaps: места вне разделов, которые нужны для загрузки (таблицы, загрузчик).
	Gaps [][2]int64
}

const (
	guidESP     = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	guidLDMMeta = "5808c8aa-7e8f-42e0-85d2-e1e90434cfb3"
	guidLDMData = "af9b60a0-1431-4f62-bc68-3311714a69ad"
)

func guid(b []byte) string {
	return fmt.Sprintf("%08x-%04x-%04x-%x-%x", le.Uint32(b), le.Uint16(b[4:]), le.Uint16(b[6:]), b[8:10], b[10:16])
}

// ReadTable разбирает таблицу разделов диска r. Карты разделов не читает.
func ReadTable(r io.ReaderAt, sector, sectors int64) (*Disk, error) {
	d := &Disk{Sector: sector, Sectors: sectors}
	mbr, err := read(r, 0, int(max(sector, 512)))
	if err != nil {
		return nil, err
	}
	h := make([]byte, headSize)
	r.ReadAt(h, 0)
	entries := func(b []byte) (out []Part) {
		for i := range 4 {
			e := b[446+16*i:]
			out = append(out, Part{Num: i + 1, Type: e[4], First: int64(le.Uint32(e[8:])), Sectors: int64(le.Uint32(e[12:])), Active: e[0] == 0x80})
		}
		return
	}
	plain := func() *Disk { // ФС на диске без таблицы
		d.Parts = []Part{{Num: 0, Sectors: sectors}}
		return d
	}
	if mbr[510] != 0x55 || mbr[511] != 0xaa {
		return plain(), nil
	}
	if isFAT(h) || at(h, 3, "NTFS    ") || at(h, 3, "EXFAT   ") || at(h, 3, "-FVE-FS-") {
		return plain(), nil
	}
	table := entries(mbr)
	if slices.ContainsFunc(table, func(p Part) bool { return p.Type == 0xee }) {
		if err := d.readGPT(r); err != nil {
			return nil, err
		}
	} else {
		d.Table = "mbr"
		for _, p := range table {
			if p.Type == 0 || p.Sectors == 0 {
				continue
			}
			if p.Type != 5 && p.Type != 0xf && p.Type != 0x85 {
				d.Parts = append(d.Parts, p)
				continue
			}
			// Цепочка логических разделов.
			next, seen := p.First, 0
			for next != 0 {
				if seen++; seen > 256 || next >= sectors {
					return nil, errors.New("неверная цепочка логических разделов")
				}
				b, err := read(r, next*sector, 512)
				if err != nil {
					return nil, err
				}
				if b[510] != 0x55 || b[511] != 0xaa {
					break
				}
				d.Gaps = append(d.Gaps, [2]int64{next, 1})
				e := entries(b)
				if e[0].Type != 0 && e[0].Sectors != 0 {
					l := e[0]
					l.Num, l.First = 4+seen, l.First+next
					d.Parts = append(d.Parts, l)
				}
				if e[1].Type == 0 || e[1].First == 0 {
					break
				}
				next = p.First + e[1].First
			}
		}
	}
	slices.SortStableFunc(d.Parts, func(a, b Part) int { return int(min(max(a.First-b.First, -1), 1)) })
	end := int64(0)
	for i := range d.Parts {
		p := &d.Parts[i]
		if p.First < end || p.First == 0 || p.First >= sectors {
			return nil, fmt.Errorf("раздел %d пересекается с другим или лежит за концом диска", p.Num)
		}
		if p.First+p.Sectors > sectors {
			return nil, fmt.Errorf("раздел %d выходит за конец диска", p.Num)
		}
		end = p.First + p.Sectors
	}
	d.addGaps()
	return d, nil
}

// addGaps: небольшие промежутки берутся целиком (загрузчики, скрытые секторы),
// от больших берутся края: начало диска и служебные области в конце.
func (d *Disk) addGaps() {
	edge := int64(1<<20) / d.Sector
	add := func(from, to int64) {
		if to-from <= 8*edge {
			d.Gaps = append(d.Gaps, [2]int64{from, to - from})
			return
		}
		d.Gaps = append(d.Gaps, [2]int64{from, edge}, [2]int64{to - edge, edge})
	}
	pos := int64(0)
	for _, p := range d.Parts {
		if p.First > pos {
			add(pos, p.First)
		}
		pos = p.First + p.Sectors
	}
	if pos < d.Sectors {
		add(pos, d.Sectors)
	}
	// Без повторов и наложений.
	slices.SortFunc(d.Gaps, func(a, b [2]int64) int { return int(min(max(a[0]-b[0], -1), 1)) })
	var out [][2]int64
	for _, g := range d.Gaps {
		if k := len(out) - 1; k >= 0 && g[0] <= out[k][0]+out[k][1] {
			out[k][1] = max(out[k][1], g[0]+g[1]-out[k][0])
			continue
		}
		out = append(out, g)
	}
	d.Gaps = out
}

func (d *Disk) readGPT(r io.ReaderAt) error {
	d.Table = "gpt"
	h, err := read(r, d.Sector, 512)
	if err != nil || string(h[:8]) != "EFI PART" {
		if h, err = read(r, (d.Sectors-1)*d.Sector, 512); err != nil || string(h[:8]) != "EFI PART" {
			return errors.New("в таблице GPT нет заголовка")
		}
	}
	n, size := int(le.Uint32(h[80:])), int(le.Uint32(h[84:]))
	if n > 4096 || size < 128 || size > 4096 {
		return errors.New("неверный заголовок GPT")
	}
	b, err := read(r, int64(le.Uint64(h[72:]))*d.Sector, n*size)
	if err != nil {
		return err
	}
	for i := range n {
		e := b[i*size:]
		if bytes.Equal(e[:16], make([]byte, 16)) {
			continue
		}
		p := Part{Num: i + 1, GUID: guid(e), First: int64(le.Uint64(e[32:])), Name: string(bytes.TrimRight([]byte(utf16le(e[56:128])), "\x00"))}
		p.Sectors = int64(le.Uint64(e[40:])) - p.First + 1
		switch p.GUID {
		case guidESP:
			p.Type = 0xef
		case "ebd0a0a2-b9e5-4433-87c0-68b6b72699c7":
			p.Type = 7
		default:
			p.Type = 0x83
		}
		d.Parts = append(d.Parts, p)
	}
	return nil
}

// ScanParts читает карты занятого места всех разделов.
func (d *Disk) ScanParts(r io.ReaderAt) {
	for i := range d.Parts {
		p := &d.Parts[i]
		size := p.Sectors * d.Sector
		if p.Type == 0x42 || p.GUID == guidLDMMeta || p.GUID == guidLDMData {
			p.Map = full("LDM", "динамический диск Windows, копируется целиком", size)
			continue
		}
		p.Map = Scan(io.NewSectionReader(r, p.First*d.Sector, size), size)
	}
}
