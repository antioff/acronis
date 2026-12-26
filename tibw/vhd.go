package tibw

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// VHD: растущий образ диска формата Microsoft (Virtual Hard Disk Image Format
// Specification 1.0). В файл попадают только блоки, в которых есть данные.
//
// Раскладка: копия концовки (512), заголовок (1024), таблица блоков, блоки
// (карта секторов 512 и 2 МиБ данных), концовка (512).
type VHD struct {
	f    *os.File
	size int64
	id   [16]byte
	mu   sync.RWMutex
	bat  []uint32
	next int64 // сюда ляжет следующий блок
}

// MaxVHD: больше этого формат и VirtualBox не допускают (2040 ГиБ).
const (
	MaxVHD   = 2040 << 30
	vhdBlock = 2 << 20
	vhdTable = 512 + 1024
)

// CreateVHD создаёт новый файл path для диска в size байт.
func CreateVHD(path string, size int64) (*VHD, error) {
	if size > MaxVHD {
		return nil, fmt.Errorf("диск больше 2040 ГБ, в формат VHD он не помещается")
	}
	if size <= 0 || size%512 != 0 {
		return nil, errors.New("неверный размер диска")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	v := &VHD{f: f, size: size, id: newID(), bat: make([]uint32, (size+vhdBlock-1)/vhdBlock)}
	for i := range v.bat {
		v.bat[i] = 0xffffffff
	}
	v.next = vhdTable + (int64(len(v.bat))*4+511)/512*512
	return v, nil
}

func (v *VHD) Size() int64 { return v.size }

// ID: под этим UUID диск знает VirtualBox.
func (v *VHD) ID() string {
	b, l := v.id, binary.LittleEndian
	return fmt.Sprintf("%08x-%04x-%04x-%x-%x", l.Uint32(b[:]), l.Uint16(b[4:]), l.Uint16(b[6:]), b[8:10], b[10:])
}

// each делит обращение на куски по блокам.
func (v *VHD) each(p []byte, off int64, do func(p []byte, block, in int64) error) (int, error) {
	n := 0
	for len(p) > 0 {
		if off < 0 || off >= v.size {
			return n, io.EOF
		}
		in := off % vhdBlock
		k := min(int64(len(p)), vhdBlock-in, v.size-off)
		if err := do(p[:k], off/vhdBlock, in); err != nil {
			return n, err
		}
		p, off, n = p[k:], off+k, n+int(k)
	}
	return n, nil
}

func (v *VHD) place(block int64) uint32 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.bat[block]
}

func (v *VHD) ReadAt(p []byte, off int64) (int, error) {
	return v.each(p, off, func(p []byte, block, in int64) error {
		at := v.place(block)
		if at == 0xffffffff {
			clear(p)
			return nil
		}
		_, err := v.f.ReadAt(p, int64(at)*512+512+in)
		return err
	})
}

func (v *VHD) WriteAt(p []byte, off int64) (int, error) {
	n, err := v.each(p, off, func(p []byte, block, in int64) error {
		at := v.place(block)
		if at == 0xffffffff {
			if len(bytes.TrimLeft(p, "\x00")) == 0 {
				return nil
			}
			var err error
			if at, err = v.add(block); err != nil {
				return err
			}
		}
		_, err := v.f.WriteAt(p, int64(at)*512+512+in)
		return err
	})
	if err == io.EOF {
		err = io.ErrShortWrite
	}
	return n, err
}

func (v *VHD) add(block int64) (uint32, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.bat[block] != 0xffffffff {
		return v.bat[block], nil
	}
	// Файл растёт сразу на блок: непрочитанные места в нём нулевые.
	if err := v.f.Truncate(v.next + 512 + vhdBlock); err != nil {
		return 0, err
	}
	if _, err := v.f.WriteAt(bytes.Repeat([]byte{0xff}, 512), v.next); err != nil {
		return 0, err
	}
	v.bat[block] = uint32(v.next / 512)
	v.next += 512 + vhdBlock
	return v.bat[block], nil
}

func vhdSum(b []byte) uint32 {
	s := uint32(0)
	for _, x := range b {
		s += uint32(x)
	}
	return ^s
}

// geometry: расчёт цилиндров, головок и секторов из приложения к спецификации.
func geometry(total int64) uint32 {
	total = min(total, 65535*16*255)
	var spt, heads, cyl int64
	if total >= 65535*16*63 {
		spt, heads, cyl = 255, 16, total/255
	} else {
		spt, cyl = 17, total/17
		heads = max((cyl+1023)/1024, 4)
		if cyl >= heads*1024 || heads > 16 {
			spt, heads, cyl = 31, 16, total/31
		}
		if cyl >= heads*1024 {
			spt, heads, cyl = 63, 16, total/63
		}
	}
	return uint32(cyl/heads<<16 | heads<<8 | spt)
}

// Finish дописывает заголовки. Без них файл не открывается: прерванное
// преобразование не выглядит готовым диском.
func (v *VHD) Finish() error {
	be := binary.BigEndian
	foot := vhdFooter(v.size, 3, v.id)
	head := make([]byte, 1024)
	copy(head, "cxsparse")
	be.PutUint64(head[8:], ^uint64(0))
	be.PutUint64(head[16:], vhdTable)
	be.PutUint32(head[24:], 0x10000)
	be.PutUint32(head[28:], uint32(len(v.bat)))
	be.PutUint32(head[32:], vhdBlock)
	be.PutUint32(head[36:], vhdSum(head))
	bat := bytes.Repeat([]byte{0xff}, (len(v.bat)*4+511)/512*512)
	for i, b := range v.bat {
		be.PutUint32(bat[4*i:], b)
	}
	if _, err := v.f.WriteAt(foot, v.next); err != nil {
		return err
	}
	if _, err := v.f.WriteAt(append(head, bat...), 512); err != nil {
		return err
	}
	if err := v.f.Sync(); err != nil {
		return err
	}
	if _, err := v.f.WriteAt(foot, 0); err != nil {
		return err
	}
	return v.f.Sync()
}

func (v *VHD) Close() error { return v.f.Close() }

func newID() (id [16]byte) {
	rand.Read(id[:])
	id[7], id[8] = id[7]&0x0f|0x40, id[8]&0x3f|0x80
	return id
}

// vhdFooter: концовка файла; kind 2 фиксированный, 3 растущий.
func vhdFooter(size int64, kind uint32, id [16]byte) []byte {
	be := binary.BigEndian
	foot := make([]byte, 512)
	copy(foot, "conectix")
	be.PutUint32(foot[8:], 2)
	be.PutUint32(foot[12:], 0x10000)
	data := uint64(512)
	if kind == 2 {
		data = ^uint64(0)
	}
	be.PutUint64(foot[16:], data)
	be.PutUint32(foot[24:], uint32(time.Now().Unix()-946684800))
	copy(foot[28:], "win ") // для этой пометки qemu и другие берут размер, а не цилиндры
	be.PutUint32(foot[32:], 0x60001)
	copy(foot[36:], "Wi2k")
	be.PutUint64(foot[40:], uint64(size))
	be.PutUint64(foot[48:], uint64(size))
	be.PutUint32(foot[56:], geometry(size/512))
	be.PutUint32(foot[60:], kind)
	copy(foot[68:], id[:])
	be.PutUint32(foot[64:], vhdSum(foot))
	return foot
}

// IsFixedVHD: файл размером size байт это побайтный образ с концовкой VHD.
func IsFixedVHD(r io.ReaderAt, size int64) bool {
	b := make([]byte, 512)
	if size < 1024 {
		return false
	}
	if _, err := r.ReadAt(b, size-512); err != nil || string(b[:8]) != "conectix" || binary.BigEndian.Uint32(b[60:]) != 2 {
		return false
	}
	sum := binary.BigEndian.Uint32(b[64:])
	clear(b[64:68])
	return vhdSum(b) == sum && int64(binary.BigEndian.Uint64(b[48:])) == size-512
}

// MakeFixedVHD превращает побайтный образ f диска в size байт в VHD: дописывает
// концовку. Уже дописанная остаётся как была.
func MakeFixedVHD(f *os.File, size int64) error {
	if size > MaxVHD {
		return errors.New("диск больше 2040 ГБ, в формат VHD он не помещается")
	}
	if st, err := f.Stat(); err != nil {
		return err
	} else if IsFixedVHD(f, st.Size()) && st.Size() == size+512 {
		return nil
	}
	if err := f.Truncate(size); err != nil {
		return err
	}
	if _, err := f.WriteAt(vhdFooter(size, 2, newID()), size); err != nil {
		return err
	}
	return f.Sync()
}
