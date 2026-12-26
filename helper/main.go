// acronis helper: слой между окном (Python) и библиотекой untib.
//
// Окно запускает эту программу один раз на открытый архив и пишет ей в stdin
// запросы, по одному объекту JSON в строке. Ответы идут в stdout так же:
//
//	{"id":N,"ev":"..."}  промежуточные: items, progress, skip, fail, warn
//	{"id":N,"ev":"done"} запрос выполнен
//	{"id":N,"ev":"error","msg":"..."} запрос не выполнен
//
// Запросы: open, list, search, extract, image, verify, а для дисков (disks.go)
// disks, scan, backup, release, restore, clone, virtual, rescue; они выполняются по
// очереди. cancel прерывает текущий сразу. Конец stdin завершает программу.
// Пароль приходит через stdin: в списке процессов его не видно.
//
// Файл копируется при сборке в untib/cmd/acronis-helper: пакет
// internal/tib доступен только изнутри модуля untib. Сам untib не меняется.
package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/atdt/untib/internal/tib"
	"github.com/atdt/untib/internal/used"
)

type part struct {
	Partition int      `json:"part"`
	Paths     []string `json:"paths"`
}

type request struct {
	ID       int    `json:"id"`
	Op       string `json:"op"`
	Path     string `json:"path"`
	Password string `json:"password"`
	Snapshot int    `json:"snapshot"`
	Part     int    `json:"part"`
	Disk     int    `json:"disk"`
	Dir      string `json:"dir"`
	Text     string `json:"text"`
	Limit    int    `json:"limit"`
	Items    []part `json:"items"`
	Dest     string `json:"dest"`
	Parts    []int  `json:"parts"`
	Level    int    `json:"level"`
	Split    int64  `json:"split"`
	Confirm  string `json:"confirm"`
	Prepare  bool   `json:"prepare"`
	Retries  int    `json:"retries"`
	Resume   bool   `json:"resume"`
}

type msg map[string]any

var (
	outMu sync.Mutex
	out   = json.NewEncoder(os.Stdout)
)

func send(m msg) {
	outMu.Lock()
	defer outMu.Unlock()
	if out.Encode(m) != nil {
		os.Exit(1) // окно закрыто
	}
}

// Имена не в UTF-8 (бывают в копиях Linux) JSON испортил бы, поэтому такой путь
// передаётся в base64 с пометкой. "/" в начале метки в путях архива невозможен.
const rawMark = "//b64:"

func enc(p string) string {
	if utf8.ValidString(p) {
		return p
	}
	return rawMark + base64.StdEncoding.EncodeToString([]byte(p))
}

func dec(p string) string {
	if s, ok := strings.CutPrefix(p, rawMark); ok {
		if b, err := base64.StdEncoding.DecodeString(s); err == nil {
			return string(b)
		}
	}
	return p
}

type item struct {
	Path string `json:"p"`
	Name string `json:"n"`
	Kind string `json:"k"`
	Size int64  `json:"s"`
	Time string `json:"t"`
}

func toItem(li tib.ListItem) item {
	p := strings.Trim(li.Path, "/")
	t := ""
	if !li.Time.IsZero() {
		if li.TimeNoZone { // FAT хранит местное время без пояса
			t = li.Time.UTC().Format("2006-01-02 15:04:05")
		} else {
			t = li.Time.Local().Format("2006-01-02 15:04:05")
		}
	}
	return item{enc(p), strings.ToValidUTF8(path.Base(p), "\uFFFD"), li.Kind, li.Size, t}
}

type session struct {
	arch  tib.Archive
	pw    tib.PasswordFunc
	snaps map[int]tib.Snapshot
	// дерево файловой копии: каталог -> содержимое. Каталог такой копии всё
	// равно читается целиком, поэтому разбирается один раз на снимок.
	trees   map[int]map[string][]item
	curID   int
	curSnap int
	vols    mounted // тома, которые открыло ядро
}

func (s *session) warn(m string) { send(msg{"id": s.curID, "ev": "warn", "msg": m}) }

func (s *session) snapshot(ctx context.Context, n int) (tib.Snapshot, error) {
	if s.arch == nil {
		return nil, errors.New("no archive is open")
	}
	if sn, ok := s.snaps[n]; ok {
		return sn, nil
	}
	sn, err := s.arch.OpenSnapshot(ctx, tib.SnapshotOptions{Number: n, Password: s.pw, Warn: s.warn})
	if err == nil {
		s.snaps[n] = sn
	}
	return sn, err
}

// readable: ФС, файлы с которых можно показать. Остальные тома читает ядро, и
// для этого нужны права root (mount.go).
func readable(d tib.DiskDescriptor, name string) (files, root bool) {
	if _, ok := mountOptions[name]; ok || name == "LVM" || name == "mdraid" {
		if native := name == "ntfs" || name == "exfat" || strings.HasPrefix(name, "fat") || strings.HasPrefix(name, "ext"); !native {
			return true, os.Geteuid() != 0
		}
	}
	return d.SupportsFileAccess() && name == "" || name != "" && d.SupportsFileAccess() && d.FSType != "unrecognized", false
}

func descriptor(d tib.DiskDescriptor) msg {
	return msg{"kind": d.Kind, "disk": d.Disk, "part": d.Partition, "size": d.Size, "used": d.UsedSize,
		"fs": d.FSType, "drive": d.Drive, "label": d.DisplayLabel(), "files": d.SupportsFileAccess()}
}

func (s *session) open(ctx context.Context, r request) (msg, error) {
	if s.arch != nil {
		s.arch.Close()
	}
	s.vols.close()
	*s = session{curID: s.curID, snaps: map[int]tib.Snapshot{}, trees: map[int]map[string][]item{}}
	arch, err := tib.Open(r.Path)
	if err != nil {
		return nil, err
	}
	s.arch = arch
	if r.Password != "" {
		s.pw = tib.StaticPassword(r.Password)
	}
	rep, err := arch.Info(tib.InfoOptions{Password: s.pw, Warn: s.warn})
	if err != nil {
		return nil, err
	}
	if m := rep.SkippedEncryption(); m != "" {
		return msg{"need_password": m}, nil
	}
	if rep.Err != nil {
		return nil, rep.Err
	}
	volumes := []msg{}
	for _, v := range rep.Volumes {
		volumes = append(volumes, msg{"name": filepath.Base(v.Path), "size": v.Size})
	}
	snaps := []msg{}
	for _, sn := range rep.Snapshots {
		m := msg{"num": sn.Number, "type": sn.BackupType, "enc": sn.Encryption, "file": tib.IsFileSnapshot(arch, sn.Number), "time": ""}
		if !sn.Timestamp.IsZero() {
			m["time"] = sn.Timestamp.Local().Format("2006-01-02 15:04")
		}
		if sn.Err != nil {
			m["err"] = sn.Err.Error()
		}
		disks := []msg{}
		for _, d := range sn.Disks {
			if d.Kind == "disk" {
				disks = append(disks, descriptor(d))
			}
		}
		for _, d := range sn.Maps {
			if d.Kind == "disk" {
				disks = append(disks, descriptor(d.DiskDescriptor))
			}
		}
		m["disks"] = disks
		snaps = append(snaps, m)
	}
	return msg{"format": rep.Format, "enc": rep.Encryption, "volumes": volumes, "snapshots": snaps,
		"choose_disk": tib.SupportsDiskSelection(arch)}, nil
}

// tree читает каталог файловой копии и достраивает папки, которых нет в списке.
func (s *session) tree(ctx context.Context, n int, sn tib.Snapshot, fail tib.ErrorFunc) (map[string][]item, error) {
	if t, ok := s.trees[n]; ok {
		return t, nil
	}
	t := map[string][]item{}
	index := map[string]int{} // каталог -> номер у родителя
	var addDir func(p string)
	parent := func(p string) string {
		if i := strings.LastIndexByte(p, '/'); i >= 0 {
			return p[:i]
		}
		return ""
	}
	addDir = func(p string) {
		if _, ok := index[p]; ok || p == "" {
			return
		}
		up := parent(p)
		addDir(up)
		index[p] = len(t[up])
		t[up] = append(t[up], toItem(tib.ListItem{Kind: "dir", Size: -1, Path: p}))
	}
	count := 0
	for li, err := range sn.List(ctx, tib.ListOptions{OnError: fail}) {
		if err != nil {
			return nil, err
		}
		p := strings.Trim(li.Path, "/")
		if p == "" {
			continue
		}
		up := parent(p)
		addDir(up)
		if li.Kind == "dir" {
			addDir(p)
			t[up][index[p]] = toItem(li)
		} else {
			t[up] = append(t[up], toItem(li))
		}
		if count++; count%20000 == 0 {
			send(msg{"id": s.curID, "ev": "progress", "count": count})
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.trees[n] = t
	return t, nil
}

func (s *session) fail(p string, err error) {
	send(msg{"id": s.curID, "ev": "fail", "p": strings.ToValidUTF8(p, "\uFFFD"), "msg": err.Error()})
}

func (s *session) sendItems(items []item) {
	for chunk := range slices.Chunk(items, 1000) {
		send(msg{"id": s.curID, "ev": "items", "items": chunk})
	}
}

// list отдаёт содержимое одной папки, а при part = 0 на образе диска список разделов.
func (s *session) list(ctx context.Context, r request) (msg, error) {
	sn, err := s.snapshot(ctx, r.Snapshot)
	if err != nil {
		return nil, err
	}
	if ds, ok := sn.(tib.DiskSnapshot); ok && r.Part == 0 {
		parts := []msg{}
		for _, d := range ds.Partitions() {
			m := descriptor(d)
			// Том опознаётся и по содержимому: признак в архиве есть не всегда.
			if v, err := ds.OpenDisk(tib.DiskOptions{Partition: d.Partition}); err == nil {
				name := used.Name(v)
				m["files"], m["need_root"] = readable(d, name)
				if name != "" && (d.FSType == "" || d.FSType == "unrecognized") {
					m["fs"] = name
				}
			}
			parts = append(parts, m)
		}
		return msg{"parts": parts}, nil
	} else if !ok {
		t, err := s.tree(ctx, r.Snapshot, sn, s.fail)
		if err != nil {
			return nil, err
		}
		s.sendItems(t[dec(r.Dir)])
		return msg{}, nil
	}
	dir := dec(r.Dir)
	pats, err := tib.ParsePatterns([]string{"/" + dir})
	if err != nil {
		return nil, err
	}
	var items []item
	for li, err := range sn.List(ctx, tib.ListOptions{Partition: r.Part, Patterns: pats, Depth: 1, OnError: s.fail}) {
		if err != nil {
			return nil, err
		}
		// Шаблоны untib не различают регистр: лишнее убирается сравнением родителя.
		p := strings.Trim(li.Path, "/")
		up := path.Dir(p)
		if up == "." {
			up = ""
		}
		if up == dir && p != "" {
			items = append(items, toItem(li))
		}
	}
	s.sendItems(items)
	return msg{}, nil
}

// search ищет по части имени (или по маске с * и ?) во всём снимке.
func (s *session) search(ctx context.Context, r request) (msg, error) {
	sn, err := s.snapshot(ctx, r.Snapshot)
	if err != nil {
		return nil, err
	}
	pattern := strings.Trim(r.Text, "/")
	if !strings.ContainsAny(pattern, "*?") {
		pattern = "*" + pattern + "*"
	}
	pats, err := tib.ParsePatterns([]string{pattern}) // без "/" в начале: на любой глубине
	if err != nil {
		return nil, err
	}
	base, err := tib.ParsePatterns([]string{path.Base(pattern)})
	if err != nil {
		return nil, err
	}
	var batch []item
	count := 0
	last := time.Now()
	flush := func() {
		if len(batch) > 0 {
			send(msg{"id": s.curID, "ev": "items", "items": batch, "part": r.Part})
			batch = nil
		}
		last = time.Now()
	}
	for li, err := range sn.List(ctx, tib.ListOptions{Partition: r.Part, Patterns: pats, OnError: s.fail}) {
		if err != nil {
			return nil, err
		}
		// Найденная папка у untib включает всё содержимое, нужна только она сама.
		if !base.Match(path.Base(strings.Trim(li.Path, "/"))) {
			continue
		}
		batch = append(batch, toItem(li))
		if count++; r.Limit > 0 && count >= r.Limit {
			flush()
			return msg{"count": count, "more": true}, nil
		}
		if len(batch) >= 500 || time.Since(last) > 300*time.Millisecond {
			flush()
		}
	}
	flush()
	return msg{"count": count}, nil
}

func (s *session) extract(ctx context.Context, r request) (msg, error) {
	sn, err := s.snapshot(ctx, r.Snapshot)
	if err != nil {
		return nil, err
	}
	if _, err := tib.CheckDestination(r.Dest); err != nil {
		return nil, err
	}
	defer giveBack(r.Dest, time.Now())
	var sum struct{ extracted, skipped, existing, differing, failed int }
	var bytes int64
	files := 0
	last := time.Time{}
	for _, it := range r.Items {
		raw := make([]string, len(it.Paths))
		for i, p := range it.Paths {
			raw[i] = "/" + dec(p)
		}
		pats, err := tib.ParsePatterns(raw) // пустой список: всё
		if err != nil {
			return nil, err
		}
		res, err := sn.Extract(ctx, tib.ExtractOptions{
			Dest: r.Dest, Partition: it.Partition, Patterns: pats, OnError: s.fail,
			OnExtract: func(p string, size int64) {
				files++
				bytes += size
				if time.Since(last) > 200*time.Millisecond {
					last = time.Now()
					send(msg{"id": s.curID, "ev": "progress", "count": files, "bytes": bytes})
				}
			},
			OnSkip: func(p, reason string) {
				send(msg{"id": s.curID, "ev": "skip", "p": strings.ToValidUTF8(p, "\uFFFD"), "msg": reason})
			},
			OnExisting: func(p string, differs bool) {
				reason := "exists"
				if differs {
					reason = "exists-differs"
				}
				send(msg{"id": s.curID, "ev": "skip", "p": strings.ToValidUTF8(p, "\uFFFD"), "msg": reason})
			},
		})
		sum.extracted += res.Extracted
		sum.skipped += res.Skipped
		sum.existing += res.Existing
		sum.differing += res.Differing
		sum.failed += res.Failed
		if err != nil {
			return nil, err
		}
		for _, p := range pats.Unmatched() {
			s.fail(p, errors.New("not found in the archive"))
			sum.failed++
		}
	}
	return msg{"extracted": sum.extracted, "skipped": sum.skipped, "existing": sum.existing,
		"differing": sum.differing, "failed": sum.failed, "bytes": bytes}, nil
}

func (s *session) progress(done, total int, doneBytes, totalBytes int64, _ time.Duration) {
	send(msg{"id": s.curID, "ev": "progress", "done": done, "total": total})
}

func (s *session) image(ctx context.Context, r request) (msg, error) {
	sn, err := s.snapshot(ctx, r.Snapshot)
	if err != nil {
		return nil, err
	}
	ds, ok := sn.(tib.DiskSnapshot)
	if !ok {
		return nil, errors.New("not a disk image")
	}
	// Существующий файл Rebuild не заменяет, поэтому архив так не затереть.
	sum, err := ds.Rebuild(ctx, tib.RebuildOptions{Output: r.Dest, Disk: r.Disk, Partition: r.Part,
		Jobs: runtime.GOMAXPROCS(0), Progress: s.progress})
	if err != nil {
		return nil, err
	}
	return msg{"size": sum.Size, "written": sum.Written, "problems": sum.Problems}, nil
}

func (s *session) verify(ctx context.Context, r request) (msg, error) {
	if s.arch == nil {
		return nil, errors.New("no archive is open")
	}
	rep, err := s.arch.Verify(ctx, tib.VerifyOptions{Snapshot: r.Snapshot, Password: s.pw, Warn: s.warn,
		Jobs: runtime.GOMAXPROCS(0), Progress: s.progress})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && len(rep.Problems) == 0 {
		return nil, err
	}
	for _, p := range rep.Problems {
		s.fail(p.Path, p)
	}
	return msg{"problems": len(rep.Problems), "files": rep.Files, "chunks": rep.Chunks}, nil
}

func main() {
	requests := make(chan request, 64)
	var mu sync.Mutex
	stop := func() {}
	cancelled := 0 // отменены все запросы с номером не больше этого
	go func() {
		in := bufio.NewReader(os.Stdin)
		for {
			line, err := in.ReadBytes('\n')
			var r request
			if err != nil { // окно закрыто: прервать работу, недописанный архив удаляется
				mu.Lock()
				cancelled = int(^uint(0) >> 1)
				stop()
				mu.Unlock()
				close(requests)
				return
			}
			if err := json.Unmarshal(line, &r); err != nil {
				send(msg{"id": 0, "ev": "error", "msg": err.Error()})
				continue
			}
			if r.Op == "cancel" {
				mu.Lock()
				cancelled = r.ID
				stop()
				mu.Unlock()
				continue
			}
			requests <- r
		}
	}()
	s := &session{}
	tib.OpenOtherFS = func(d tib.DiskDescriptor, r io.ReaderAt, size int64) (fs.FS, error) {
		return s.vols.open(fmt.Sprintf("%d/%d", s.curSnap, d.Partition), d, r, size)
	}
	defer s.vols.close()
	ops := map[string]func(context.Context, request) (msg, error){
		"open": s.open, "list": s.list, "search": s.search, "extract": s.extract, "image": s.image, "verify": s.verify,
		"disks": s.disks, "scan": s.scan, "backup": s.backup, "release": s.release, "restore": s.restore, "clone": s.clone, "virtual": s.virtual, "rescue": s.rescue, "stores": s.stores, "mount": s.mount,
	}
	for r := range requests {
		ctx, cancel := context.WithCancel(context.Background())
		mu.Lock()
		if r.ID <= cancelled {
			cancel()
		}
		stop = cancel
		mu.Unlock()
		s.curID, s.curSnap = r.ID, r.Snapshot
		var res msg
		err := errors.New("unknown request " + r.Op)
		if op := ops[r.Op]; op != nil {
			if err = ctx.Err(); err == nil {
				res, err = op(ctx, r)
			}
		}
		switch {
		case err != nil && ctx.Err() != nil:
			send(msg{"id": r.ID, "ev": "error", "msg": "cancelled", "cancelled": true})
		case err != nil:
			m := msg{"id": r.ID, "ev": "error", "msg": err.Error()}
			var bad *tib.ErrUnsupportedPartitionFS
			if errors.As(err, &bad) {
				m["unsupported_fs"] = bad.FSType
			}
			if errors.Is(err, errNeedRoot) {
				m["need_root"] = true
			}
			if errors.Is(err, errCanResume) {
				m["can_resume"] = true
			}
			send(m)
		default:
			res["id"], res["ev"] = r.ID, "done"
			send(res)
		}
		cancel()
	}
}
