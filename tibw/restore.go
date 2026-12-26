package tibw

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/atdt/untib/internal/used"
)

func isIO(err error) bool { return errors.Is(err, syscall.EIO) || errors.Is(err, syscall.EREMOTEIO) }

// Target: куда записывается диск.
type Target interface {
	io.ReaderAt
	io.WriterAt
}

// Need возвращает наименьший размер диска в секторах, на который образ встанет.
func Need(d *used.Disk) int64 {
	end := int64(1)
	for _, p := range d.Parts {
		end = max(end, p.First+p.Sectors)
	}
	if d.Table == "gpt" {
		end += (128*128+d.Sector-1)/d.Sector + 1
	}
	return end
}

// Restore записывает образ диска src с таблицей d на диск dst размером sectors.
// Свободное место разделов не трогает. present сообщает, есть ли раздел в архиве.
func Restore(ctx context.Context, src io.ReaderAt, d *used.Disk, dst Target, sectors int64, jobs int,
	present func(first int64) bool, progress func(done, total int64)) error {
	if sectors < Need(d) {
		return fmt.Errorf("диск мал: нужно не меньше %d секторов по %d байт, в нём %d", Need(d), d.Sector, sectors)
	}
	if jobs < 1 {
		jobs = runtime.NumCPU()
	}
	type area struct {
		off, size int64
		m         *used.Map
	}
	var areas []area
	var total int64
	for _, p := range d.Parts {
		if present(p.First) {
			areas = append(areas, area{p.First * d.Sector, p.Sectors * d.Sector, p.Map})
			total += p.Bytes()
		}
	}
	limit := sectors * d.Sector
	for _, g := range d.Gaps {
		if g[0] == 0 && d.Table != "" { // нулевой сектор пишется отдельно, в конце
			g = [2]int64{1, g[1] - 1}
		}
		if off := g[0] * d.Sector; off < limit && g[1] > 0 {
			n := min(g[1]*d.Sector, limit-off)
			areas = append(areas, area{off, n, nil})
			total += n
		}
	}
	// Таблица разделов пишется последней: прерванная запись не оставит диск,
	// который выглядит целым.
	head := make([]byte, d.Sector)
	if d.Table != "" {
		if _, err := dst.WriteAt(head, 0); err != nil {
			return err
		}
	}
	var done atomic.Int64
	var mu sync.Mutex
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	type job struct {
		a   area
		off int64
	}
	work := make(chan job, jobs)
	var wg sync.WaitGroup
	for range jobs {
		wg.Go(func() {
			buf := make([]byte, chunkSize)
			for j := range work {
				if runCtx.Err() != nil {
					continue
				}
				n := min(chunkSize, j.a.size-j.off)
				if err := copyChunk(src, dst, j.a.m, j.a.off, j.off, buf[:n], &done); err != nil {
					cancel(err)
				} else if progress != nil {
					mu.Lock()
					progress(done.Load(), total)
					mu.Unlock()
				}
			}
		})
	}
	for _, a := range areas {
		for off := int64(0); off < a.size && runCtx.Err() == nil; off += chunkSize {
			if a.m == nil || a.m.Used(off, chunkSize) {
				work <- job{a, off}
			}
		}
	}
	close(work)
	wg.Wait()
	if err := context.Cause(runCtx); err != nil {
		return err
	}
	if d.Table == "" {
		return nil
	}
	if d.Table == "gpt" {
		if err := moveGPT(src, dst, d, sectors); err != nil {
			return err
		}
	}
	if _, err := src.ReadAt(head, 0); err != nil && err != io.EOF {
		return err
	}
	if d.Table == "gpt" { // защитная запись MBR должна покрывать диск
		for i := range 4 {
			if e := head[446+16*i:]; e[4] == 0xee && le.Uint32(e[8:]) == 1 && int64(le.Uint32(e[12:]))+1 >= min(d.Sectors, 1<<32) {
				le.PutUint32(e[12:], uint32(min(sectors-1, 0xffffffff)))
			}
		}
	}
	_, err := dst.WriteAt(head, 0)
	return err
}

func copyChunk(src io.ReaderAt, dst io.WriterAt, m *used.Map, base, off int64, buf []byte, done *atomic.Int64) error {
	if n, err := src.ReadAt(buf, base+off); n < len(buf) {
		return fmt.Errorf("чтение архива: %w", cmpErr(err, io.ErrUnexpectedEOF))
	}
	size := int64(len(buf))
	for a := int64(0); a < size; {
		if m != nil && !m.Used(off+a, min(blockSize, size-a)) {
			a += blockSize
			continue
		}
		b := a
		for b < size && (m == nil || m.Used(off+b, min(blockSize, size-b))) {
			b += blockSize
		}
		b = min(b, size)
		if _, err := dst.WriteAt(buf[a:b], base+off+a); err != nil {
			return err
		}
		done.Add(b - a)
		a = b
	}
	return nil
}

func cmpErr(err, other error) error {
	if err != nil {
		return err
	}
	return other
}

// moveGPT пишет обе копии GPT под размер нового диска.
func moveGPT(src io.ReaderAt, dst io.WriterAt, d *used.Disk, sectors int64) error {
	ss := d.Sector
	h := make([]byte, ss)
	ok := false
	for _, at := range []int64{1, d.Sectors - 1} {
		if n, _ := src.ReadAt(h, at*ss); int64(n) != ss || string(h[:8]) != "EFI PART" {
			continue
		}
		size := le.Uint32(h[12:])
		if size < 92 || int64(size) > ss {
			continue
		}
		c := slices.Clone(h[:size])
		clear(c[16:20])
		if ok = crc32.ChecksumIEEE(c) == le.Uint32(h[16:]); ok {
			break
		}
	}
	if !ok {
		return errors.New("в образе нет исправного заголовка GPT")
	}
	table := make([]byte, int64(le.Uint32(h[80:]))*int64(le.Uint32(h[84:])))
	if n, err := src.ReadAt(table, int64(le.Uint64(h[72:]))*ss); n < len(table) {
		return err
	}
	if crc32.ChecksumIEEE(table) != le.Uint32(h[88:]) {
		return errors.New("таблица GPT в образе повреждена")
	}
	table = append(table, make([]byte, -int64(len(table))&(ss-1))...)
	n := int64(len(table)) / ss
	le.PutUint64(h[48:], uint64(sectors-n-2)) // последний сектор для разделов
	write := func(self, other, at int64) error {
		c := bytes.Clone(h)
		le.PutUint64(c[24:], uint64(self))
		le.PutUint64(c[32:], uint64(other))
		le.PutUint64(c[72:], uint64(at))
		clear(c[16:20])
		binary.LittleEndian.PutUint32(c[16:], crc32.ChecksumIEEE(c[:le.Uint32(c[12:])]))
		if _, err := dst.WriteAt(table, at*ss); err != nil {
			return err
		}
		_, err := dst.WriteAt(c, self*ss)
		return err
	}
	if err := write(sectors-1, 1, sectors-1-n); err != nil {
		return err
	}
	return write(1, sectors-1, 2)
}

// Source читает диск, заменяя нечитаемые секторы нулями и считая их.
type Source struct{ r reader }

func NewSource(r io.ReaderAt, sector int64) *Source {
	return &Source{reader{r: r, sector: sector}}
}

func (s *Source) ReadAt(p []byte, off int64) (int, error) {
	if err := s.r.read(p, off); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *Source) Bad() (int64, []int64) { return s.r.bad.Load(), s.r.list }
