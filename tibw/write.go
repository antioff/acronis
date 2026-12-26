// Package tibw снимает диск в архив .tib и записывает архив обратно на диск.
//
// Формат: образ диска, тома 0x44686EB4 (описание в untib/TIB_FORMAT.md). Поля
// 0x4a в записи диска и 0x66 в записи NTFS нужны самому Acronis: без них Acronis
// True Image 2020 архив не открывает (проверено 2026-12-26).
package tibw

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/klauspost/compress/zlib"

	"github.com/atdt/untib/internal/used"
)

var le = binary.LittleEndian

const (
	volumeMagic   = 0x44686eb4
	trailerMagic  = 0x179631b4
	blockSize     = 4096 // блок карты раздела
	perChunk      = 64   // блоков в куске
	chunkSize     = blockSize * perChunk
	sectorsInDisk = 512 // секторов в куске карты диска
	// MaxFAT: наибольший кусок архива на FAT32.
	MaxFAT = 4_000_000_000
)

// Options: как снимать.
type Options struct {
	Output   string
	Level    int   // 1..9, 9: сжатие максимальное
	Jobs     int   // 0: по числу процессоров
	Split    int64 // размер одного файла, 0: не делить
	Model    string
	Progress func(done, total, written int64)
}

// Summary: итог снятия.
type Summary struct {
	Files      []string
	Read       int64 // прочитано с диска
	Written    int64
	BadSectors int64
	Bad        []int64 // первые нечитаемые секторы
}

type entry struct {
	off  int64
	size uint32
	key  uint64
}

type reader struct {
	r      io.ReaderAt
	sector int64
	bad    atomic.Int64
	mu     sync.Mutex
	list   []int64
}

// read читает и заменяет нечитаемые секторы нулями.
func (r *reader) read(p []byte, off int64) error {
	n, err := r.r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		return fmt.Errorf("диск короче, чем указано: %w", io.ErrUnexpectedEOF)
	}
	if !isIO(err) {
		return err
	}
	for i := int64(0); i < int64(len(p)); i += r.sector {
		s := p[i:min(i+r.sector, int64(len(p)))]
		if n, err := r.r.ReadAt(s, off+i); n < len(s) {
			if !isIO(err) {
				return err
			}
			clear(s)
			r.bad.Add(1)
			r.mu.Lock()
			if len(r.list) < 100 {
				r.list = append(r.list, (off+i)/r.sector)
			}
			r.mu.Unlock()
		}
	}
	return nil
}

// output пишет поток данных архива и делит его на файлы.
type output struct {
	path  string
	split int64
	key   uint32
	files []string
	sizes []int64
	f     *os.File
	total int64
}

// volumeName: первые части NAME1.tib, NAME2.tib, последняя NAME.tib, как у Acronis.
func (o *output) volumeName(n int) string {
	ext := filepath.Ext(o.path)
	return fmt.Sprintf("%s%d%s", strings.TrimSuffix(o.path, ext), n, ext)
}

func (o *output) next() error {
	name := o.path
	if o.split > 0 {
		name = o.volumeName(len(o.files) + 1)
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	o.f, o.files, o.sizes = f, append(o.files, name), append(o.sizes, 0)
	var h [12]byte
	le.PutUint32(h[0:], volumeMagic)
	le.PutUint32(h[4:], o.key)
	le.PutUint32(h[8:], uint32(len(o.files)))
	_, err = f.Write(h[:])
	return err
}

func (o *output) closeVolume() error {
	if o.f == nil {
		return nil
	}
	f := o.f
	o.f = nil
	return errors.Join(f.Sync(), f.Close())
}

func (o *output) Write(p []byte) (int, error) {
	done := 0
	for done < len(p) {
		k := len(o.sizes) - 1
		// место под концевую таблицу остаётся в каждом томе
		room := int64(1) << 62
		if o.split > 0 {
			room = o.split - 12 - 65536 - o.sizes[k]
		}
		if room <= 0 {
			if err := o.closeVolume(); err != nil {
				return done, err
			}
			if err := o.next(); err != nil {
				return done, err
			}
			continue
		}
		n, err := o.f.Write(p[done:][:min(int64(len(p)-done), room)])
		done += n
		o.sizes[k] += int64(n)
		o.total += int64(n)
		if err != nil {
			return done, err
		}
	}
	return done, nil
}

func (o *output) finish() error {
	var b []byte
	for _, n := range o.sizes {
		b = le.AppendUint64(b, uint64(n))
	}
	if _, err := o.f.Write(le.AppendUint32(b, trailerMagic)); err != nil {
		return err
	}
	if err := o.closeVolume(); err != nil {
		return err
	}
	if o.split > 0 { // последняя часть без номера
		last := len(o.files) - 1
		if err := os.Link(o.files[last], o.path); err != nil {
			if _, e := os.Lstat(o.path); e == nil { // на FAT ссылок нет
				return fmt.Errorf("%s: %w", o.path, os.ErrExist)
			}
			if err := os.Rename(o.files[last], o.path); err != nil {
				return err
			}
		} else if err := os.Remove(o.files[last]); err != nil {
			return err
		}
		o.files[last] = o.path
	}
	if d, err := os.Open(filepath.Dir(o.path)); err == nil {
		d.Sync() // не все ФС это умеют
		d.Close()
	}
	return nil
}

func (o *output) drop() {
	if o.f != nil {
		o.f.Close()
	}
	for _, f := range o.files {
		os.Remove(f)
	}
}

func tag(b []byte, t uint16, v []byte) []byte {
	b = le.AppendUint16(b, t)
	if n := len(v); n < 128 {
		b = append(b, byte(n))
	} else {
		b = append(b, 0x80|byte(n>>8), byte(n))
	}
	return append(b, v...)
}

func num(b []byte, t uint16, v uint64) []byte {
	n := le.AppendUint64(nil, v)
	return tag(b, t, trim(n, 1))
}

// trim убирает старшие нули, оставляя не меньше keep байт.
func trim(b []byte, keep int) []byte {
	for len(b) > keep && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}

func deflate(level int, prefix []byte, data ...[]byte) []byte {
	var out bytes.Buffer
	out.Write(prefix)
	w := getWriter(level)
	w.Reset(&out)
	for _, d := range data {
		w.Write(d)
	}
	w.Close()
	writers.Put(w)
	return out.Bytes()
}

var writers sync.Pool

func getWriter(level int) *zlib.Writer {
	if w, ok := writers.Get().(*zlib.Writer); ok {
		return w
	}
	w, _ := zlib.NewWriterLevel(nil, level)
	return w
}

type writer struct {
	ctx         context.Context
	src         *reader
	out         *output
	opt         Options
	done, total int64
	last        time.Time
	zeroRaw     []byte // целый кусок нулей: сжимается один раз
	zero        []byte
	zeroMD5     [16]byte
}

func (w *writer) progress(n int64) {
	w.done += n
	if w.opt.Progress != nil && time.Since(w.last) > 200*time.Millisecond {
		w.last = time.Now()
		w.opt.Progress(w.done, w.total, w.out.total)
	}
}

// addMap записывает карту: заголовок и таблицу кусков, разложенную по байтам.
func (w *writer) addMap(head []byte, entries []entry, width int) (off, size int64, err error) {
	table := make([]byte, width*len(entries))
	n := len(entries)
	run := int64(0)
	for i, e := range entries {
		var b [20]byte
		if e.size != 0 {
			d := e.off - run
			v := uint64(d) << 1
			if d < 0 {
				v = uint64(-d)<<1 | 1
			}
			le.PutUint64(b[:], v)
			run = e.off + int64(e.size)
		}
		le.PutUint32(b[8:], e.size)
		le.PutUint64(b[12:], e.key)
		for k := range width {
			table[k*n+i] = b[k]
		}
	}
	off = w.out.total
	data := append([]byte{byte(len(head))}, head...)
	_, err = w.out.Write(append(data, deflate(9, nil, table)...))
	return off, w.out.total - off, err
}

// disk записывает секторы вне разделов.
func (w *writer) disk(d *used.Disk) (off, size int64, err error) {
	ss := d.Sector
	groups := map[int64][][2]int64{}
	var order []int64
	gaps := d.Gaps
	if len(gaps) == 0 {
		gaps = [][2]int64{{0, 1}}
	}
	for _, g := range gaps {
		for s, end := g[0], g[0]+g[1]; s < end; {
			k := s / sectorsInDisk
			n := min((k+1)*sectorsInDisk, end) - s
			if groups[k] == nil {
				order = append(order, k)
			}
			groups[k] = append(groups[k], [2]int64{s, n})
			s += n
		}
	}
	var entries []entry
	zero := make([]byte, ss)
	for _, k := range order {
		if err := w.ctx.Err(); err != nil {
			return 0, 0, err
		}
		var raw []byte
		for _, r := range groups[k] {
			b := make([]byte, r[1]*ss)
			if err := w.src.read(b, r[0]*ss); err != nil {
				return 0, 0, err
			}
			for i := range r[1] {
				if s := b[i*ss:][:ss]; r[0]+i == 0 || !bytes.Equal(s, zero) {
					raw = le.AppendUint32(raw, uint32(r[0]+i))
					raw = append(raw, s...)
				}
			}
			w.progress(r[1] * ss)
		}
		if raw == nil {
			continue
		}
		z := deflate(w.opt.Level, nil, raw)
		entries = append(entries, entry{w.out.total, uint32(len(z)), uint64(k * sectorsInDisk)})
		if _, err := w.out.Write(z); err != nil {
			return 0, 0, err
		}
	}
	h := num(nil, 2, uint64(ss))
	h = num(h, 4, sectorsInDisk)
	h = num(h, 6, uint64(len(entries)))
	width := 16
	if d.Sectors > 1<<32 {
		h, width = tag(h, 0xc7, nil), 20
	}
	return w.addMap(h, entries, width)
}

type chunkResult struct {
	index  int64
	data   []byte // nil: в куске нет занятого
	sum    [16]byte
	stored int64 // блоков
	err    error
}

type partInfo struct {
	mapOff, mapSize int64
	md5Off, md5Size int64
	stored          int64
	counts          [5]uint64
}

func (w *writer) chunk(p used.Part, base, size, i int64, buf []byte) (c chunkResult) {
	c.index = i
	bitmap := make([]byte, perChunk/8)
	off := i * chunkSize
	n := int64(0)
	for b := range int64(perChunk) {
		if o := off + b*blockSize; o < size && p.Used(o, blockSize) {
			bitmap[b/8] |= 1 << (b % 8)
			n++
		}
	}
	if n == 0 {
		return
	}
	// Подряд идущие блоки читаются одним запросом.
	fill := int64(0)
	for b := int64(0); b < perChunk; {
		if bitmap[b/8]>>(b%8)&1 == 0 {
			b++
			continue
		}
		e := b
		for e < perChunk && bitmap[e/8]>>(e%8)&1 != 0 {
			e++
		}
		dst := buf[fill:][:(e-b)*blockSize]
		have := min(int64(len(dst)), size-off-b*blockSize)
		clear(dst[have:])
		if c.err = w.src.read(dst[:have], base+off+b*blockSize); c.err != nil {
			return
		}
		fill += int64(len(dst))
		b = e
	}
	c.stored = n
	if n == perChunk && bytes.Equal(buf, w.zeroRaw) {
		c.data, c.sum = w.zero, w.zeroMD5
		return
	}
	c.data = deflate(w.opt.Level, bitmap, buf[:fill])
	h := md5.New()
	h.Write(bitmap)
	h.Write(buf[:fill])
	h.Sum(c.sum[:0])
	return
}

func (w *writer) part(d *used.Disk, p used.Part) (info partInfo, err error) {
	base, size := p.First*d.Sector, p.Sectors*d.Sector
	count := (size + chunkSize - 1) / chunkSize
	entries := make([]entry, count)
	var sums []byte

	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	jobs := w.opt.Jobs
	// Очередь готовых кусков по порядку: диск читается почти последовательно.
	queue := make(chan chan chunkResult, jobs*2)
	type job struct {
		i   int64
		out chan chunkResult
	}
	work := make(chan job)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	for range jobs {
		wg.Go(func() {
			buf := make([]byte, chunkSize)
			for j := range work {
				j.out <- w.chunk(p, base, size, j.i, buf)
			}
		})
	}
	wg.Go(func() {
		defer close(work)
		defer close(queue)
		for i := range count {
			if !p.Used(i*chunkSize, chunkSize) {
				continue
			}
			j := job{i, make(chan chunkResult, 1)}
			select {
			case queue <- j.out:
			case <-ctx.Done():
				return
			}
			select {
			case work <- j:
			case <-ctx.Done():
				j.out <- chunkResult{err: ctx.Err()}
				return
			}
		}
	})
	for out := range queue {
		c := <-out
		if c.err != nil {
			return info, c.err
		}
		if c.data == nil {
			continue
		}
		entries[c.index] = entry{off: w.out.total, size: uint32(len(c.data))}
		if _, err := w.out.Write(c.data); err != nil {
			return info, err
		}
		sums = append(sums, c.sum[:]...)
		info.stored += c.stored
		w.progress(c.stored * blockSize)
	}
	if err := w.ctx.Err(); err != nil {
		return info, err
	}
	h := num(nil, 2, uint64(d.Sector))
	h = num(h, 3, uint64(blockSize/d.Sector))
	h = num(h, 4, perChunk)
	h = num(h, 6, uint64(count))
	h = num(h, 7, uint64(info.stored))
	if info.mapOff, info.mapSize, err = w.addMap(h, entries, 12); err != nil {
		return info, err
	}
	info.md5Off, info.md5Size = w.out.total, int64(len(sums))
	if _, err = w.out.Write(sums); err != nil {
		return info, err
	}
	// Занятое в блоках по 4, 8, 16, 32 и 64 КиБ.
	for k := range info.counts {
		for o, step := int64(0), int64(blockSize)<<k; o < size; o += step {
			if p.Used(o, step) {
				info.counts[k]++
			}
		}
	}
	return info, nil
}

// fsTags: признак файловой системы в записи раздела.
var fsTags = map[string][]uint16{
	"reiserfs": {0x0a}, "ext2": {0x0b}, "ext3": {0x0c}, "ntfs": {0x0d}, "fat12": {0x0e}, "fat16": {0x0e}, "fat32": {0x0f},
	"swap": {0x10}, "xfs": {0x82}, "jfs": {0x84}, "hfs+": {0xc1}, "exfat": {0xce}, "ext4": {0xe0}, "LVM": {0xec},
	"BitLocker": {0xf4}, "ReFS": {0xfb}, "APFS": {0x100},
}

func utf16le(s string) []byte {
	var b []byte
	for _, u := range utf16.Encode([]rune(s)) {
		b = le.AppendUint16(b, u)
	}
	return b
}

func partRecord(d *used.Disk, p used.Part, order int, i partInfo) []byte {
	b := num(nil, 0, uint64(i.mapOff))
	b = num(b, 1, uint64(i.mapSize))
	b = num(b, 2, uint64(d.Sector))
	b = num(b, 3, uint64(blockSize/d.Sector))
	fs, known := fsTags[p.FS]
	if !known {
		fs = []uint16{0x09}
	}
	for _, t := range fs {
		if t < 0x11 {
			b = tag(b, t, nil)
		}
	}
	b = num(b, 0x11, uint64(p.First))
	b = num(b, 0x12, uint64(p.Sectors))
	b = num(b, 0x13, uint64(p.Sectors))
	blocks := (p.Sectors*d.Sector + blockSize - 1) / blockSize
	b = num(b, 0x14, uint64(blocks))
	b = num(b, 0x15, uint64(blocks-i.stored))
	if p.Label != "" {
		switch p.FS {
		case "ntfs":
			b = tag(b, 0x22, utf16le(p.Label))
		case "fat12", "fat16", "fat32":
			b = tag(b, 0x22, []byte(fmt.Sprintf("%-11s", p.Label)))
		default:
			b = tag(b, 0x22, []byte(p.Label))
		}
	}
	b = num(b, 0x3c, uint64(p.Type))
	b = num(b, 0x45, uint64(order))
	b = num(b, 0x46, uint64(order))
	b = num(b, 0x47, uint64(order))
	if p.Full {
		b = tag(b, 0x5a, nil)
	}
	if i.md5Size > 0 {
		b = num(b, 0x5d, uint64(i.md5Off))
		b = num(b, 0x5e, uint64(i.md5Size))
	}
	if p.FS == "ntfs" {
		var c []byte
		for _, n := range i.counts {
			c = le.AppendUint32(c, uint32(n))
		}
		b = tag(b, 0x66, trim(c, 0))
	}
	for _, t := range fs {
		if t > 0x66 {
			b = tag(b, t, nil)
		}
	}
	return b
}

// Write снимает диск: всё занятое в разделах parts и служебные секторы вокруг.
func Write(ctx context.Context, r io.ReaderAt, d *used.Disk, opt Options) (Summary, error) {
	if opt.Level < 1 || opt.Level > 9 {
		opt.Level = 9
	}
	if opt.Jobs < 1 {
		opt.Jobs = runtime.NumCPU()
	}
	if d.Sector != 512 && d.Sector != 4096 {
		return Summary{}, fmt.Errorf("сектор %d байт не поддерживается", d.Sector)
	}
	if !strings.EqualFold(filepath.Ext(opt.Output), ".tib") {
		return Summary{}, errors.New("имя архива должно кончаться на .tib")
	}
	for _, name := range []string{opt.Output, (&output{path: opt.Output}).volumeName(1)} {
		if _, err := os.Lstat(name); err == nil {
			return Summary{}, fmt.Errorf("%s: %w", name, os.ErrExist)
		}
	}
	now := time.Now()
	seed := fmt.Appendf(nil, "%d %d %s %s", now.UnixNano(), d.Sectors, opt.Output, opt.Model)
	writers = sync.Pool{}
	w := &writer{ctx: ctx, src: &reader{r: r, sector: d.Sector}, opt: opt,
		out: &output{path: opt.Output, split: opt.Split, key: crc32.ChecksumIEEE(seed)}}
	w.zeroRaw = make([]byte, chunkSize)
	full := bytes.Repeat([]byte{0xff}, perChunk/8)
	w.zero = deflate(opt.Level, full, w.zeroRaw)
	w.zeroMD5 = md5.Sum(append(bytes.Clone(full), w.zeroRaw...))
	for _, g := range d.Gaps {
		w.total += g[1] * d.Sector
	}
	for _, p := range d.Parts {
		w.total += p.Bytes()
	}
	ok := false
	defer func() {
		if !ok {
			w.out.drop()
		}
	}()
	if err := w.out.next(); err != nil {
		return Summary{}, err
	}
	off, size, err := w.disk(d)
	if err != nil {
		return Summary{}, err
	}
	model := strings.Map(func(r rune) rune {
		if r < 32 || r > 126 {
			return '?'
		}
		return r
	}, opt.Model)
	if model == "" {
		model = "disk"
	}
	disk := num(nil, 0, uint64(off))
	disk = num(disk, 1, uint64(size))
	disk = num(disk, 2, uint64(d.Sector))
	disk = num(disk, 0x12, uint64(d.Sectors))
	disk = tag(disk, 0x48, nil)
	disk = num(disk, 0x49, 1)
	disk = num(disk, 0x4a, 63)
	disk = num(disk, 0x4b, 255)
	disk = num(disk, 0x4c, 128)
	disk = tag(disk, 0x4f, nil)
	disk = tag(disk, 0x58, []byte(model[:min(len(model), 100)]))
	records := [][]byte{num(nil, 0x60, uint64(now.Unix()))}
	if d.Table != "" { // у ФС на диске без таблицы есть только раздел с нулевого сектора
		records = append(records, disk)
	}
	for i, p := range d.Parts {
		info, err := w.part(d, p)
		if err != nil {
			return Summary{}, err
		}
		records = append(records, partRecord(d, p, i+1, info))
	}
	var dir []byte
	for _, r := range records {
		dir = append(le.AppendUint16(dir, uint16(len(r)+2)), r...)
	}
	tail := num(nil, 0, uint64(w.out.total))
	tail = num(tail, 1, uint64(len(dir)))
	tail = le.AppendUint32(tail, uint32(len(tail)))
	if _, err := w.out.Write(append(dir, append(tail, 0x2b, 0x8a, 0xe1, 0x94)...)); err != nil {
		return Summary{}, err
	}
	if err := w.out.finish(); err != nil {
		return Summary{}, err
	}
	ok = true
	return Summary{Files: w.out.files, Read: w.done, Written: w.out.total, BadSectors: w.src.bad.Load(), Bad: w.src.list}, nil
}
