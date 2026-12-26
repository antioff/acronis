package main

// Спасение плохо читаемого диска: GNU ddrescue делает побайтный образ и карту
// прочитанного. Диск только читается. Порядок работы ddrescue не меняется:
// сначала несколько проходов вперёд и назад забирают всё, что читается легко,
// перепрыгивая сбойные места, потом уточняются их границы, потом они читаются
// по секторам и напоследок повторяются столько раз, сколько попросили.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/atdt/untib/internal/tibw"
)

// rescueMap: файл карты ddrescue.
type rescueMap []struct {
	pos, size int64
	status    byte
}

func readMap(path string) (rescueMap, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m rescueMap
	head := true // первая строка без # это текущее место и состояние
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		if head {
			head = false
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 {
			return nil, fmt.Errorf("%s: это не карта ddrescue", path)
		}
		pos, e1 := strconv.ParseInt(f[0], 0, 64)
		size, e2 := strconv.ParseInt(f[1], 0, 64)
		if e1 != nil || e2 != nil || !strings.Contains("?*/-+", f[2]) {
			return nil, fmt.Errorf("%s: это не карта ddrescue", path)
		}
		m = append(m, struct {
			pos, size int64
			status    byte
		}{pos, size, f[2][0]})
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("%s: карта пуста", path)
	}
	return m, nil
}

// total считает байты: прочитано, не читается, отложено (сбойные места, до
// которых очередь ещё не дошла), не пробовали.
func (m rescueMap) total() (good, bad, later, untried int64) {
	for _, a := range m {
		switch a.status {
		case '+':
			good += a.size
		case '-':
			bad += a.size
		case '?':
			untried += a.size
		default:
			later += a.size
		}
	}
	return
}

const mapCells = 1500

// cells сжимает карту до mapCells клеток. В клетке видно худшее, что в ней
// есть: - не читается, / отложено, ~ прочитана часть, ? не пробовали, + всё прочитано.
func (m rescueMap) cells(size int64) string {
	n := min(mapCells, max(size/512, 1))
	seen := make([]uint8, n)
	bit := map[byte]uint8{'+': 1, '?': 2, '*': 4, '/': 4, '-': 8}
	for _, a := range m {
		if a.size <= 0 || a.pos >= size {
			continue
		}
		// через деление с остатком: произведение на больших дисках помещается в int64
		for i, last := a.pos*n/size, min((a.pos+a.size-1)*n/size, n-1); i <= last; i++ {
			seen[i] |= bit[a.status]
		}
	}
	out := make([]byte, n)
	for i, s := range seen {
		switch {
		case s&8 != 0:
			out[i] = '-'
		case s&4 != 0:
			out[i] = '/'
		case s == 3:
			out[i] = '~'
		case s == 1:
			out[i] = '+'
		default:
			out[i] = '?'
		}
	}
	return string(out)
}

var (
	reField = regexp.MustCompile(`(ipos|non-trimmed|non-scraped|bad-sector|errsize|rescued|current rate): +([0-9]+) ([kMGTPE]?)B`)
	rePhase = regexp.MustCompile(`(Copying|Trimming|Scraping|Retrying).*?(?:(?:Pass|Retry) (\d+))?(?: \((forwards|backwards)\))?\s*$`)
)

// rescue: path диск, dest файл образа (.vhd или .img), retries сколько раз
// повторить чтение сбойных мест, resume продолжить по карте dest.map.
func (s *session) rescue(ctx context.Context, r request) (msg, error) {
	if _, err := exec.LookPath("ddrescue"); err != nil {
		return nil, errors.New("не установлена программа ddrescue")
	}
	d, err := openDevice(r.Path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	size := d.sector * d.sectors
	if size <= 0 {
		return nil, errors.New("диск не отвечает: система не видит его размера")
	}
	if d.block {
		if lies(r.Dest, append(partNames(d.name), d.name)) {
			return nil, errors.New("образ нельзя писать на тот же диск")
		}
		for _, p := range append(partNames(d.name), d.name) {
			m, busy := uses(p, d.name, p)
			for _, x := range m {
				if !x.RO {
					busy = append(busy, x.Dir)
				}
			}
			if len(busy) > 0 {
				return nil, fmt.Errorf("диск используется: %s", strings.Join(busy, ", "))
			}
		}
	}
	vhd := strings.EqualFold(filepath.Ext(r.Dest), ".vhd")
	if vhd && size > tibw.MaxVHD {
		return nil, errors.New("диск больше 2040 ГБ, в формат VHD он не помещается: выберите файл .img")
	}
	if vhd && d.sector != 512 {
		return nil, fmt.Errorf("у диска сектор %d байт, а в VHD бывает только 512: выберите файл .img", d.sector)
	}
	mapFile := r.Dest + ".map"
	have := int64(0)
	if st, err := os.Stat(r.Dest); err == nil {
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: это не файл", r.Dest)
		}
		m, err := readMap(mapFile)
		if err != nil {
			return nil, fmt.Errorf("файл %s уже есть, а карты для продолжения рядом нет", r.Dest)
		}
		if err := sameDisk(d, r.Dest, m, size); err != nil {
			return nil, err
		}
		if !r.Resume {
			return nil, errCanResume
		}
		have = st.Sys().(*syscall.Stat_t).Blocks * 512
	} else if exists(mapFile) {
		return nil, fmt.Errorf("есть карта %s, а образа рядом нет", mapFile)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(filepath.Dir(r.Dest), &st); err != nil {
		return nil, err
	}
	if st.Type == 0x4d44 && size >= 4<<30-1024 {
		return nil, errors.New("образ займёт больше 4 ГБ, на FAT32 такой файл не поместится: выберите диск с NTFS, exFAT или системой Linux")
	}
	if free := int64(st.Bavail) * int64(st.Bsize); free < size-have {
		return nil, fmt.Errorf("мало места: побайтному образу нужно %d ГБ, свободно %d ГБ", (size-have)>>30+1, free>>30)
	}
	args := []string{"-b", fmt.Sprint(d.sector), "-s", fmt.Sprint(size), "-r", fmt.Sprint(r.Retries), "-S"}
	if d.block {
		args = append(args, "-d") // мимо кэша: ядро не читает лишнего вокруг сбойного места
	}
	if bad := os.Getenv("ACRONIS_TEST_BAD"); bad != "" { // проверка: сбойные места из файла
		args = append(args, "-H", bad)
	}
	if out, _ := exec.Command("ddrescue", "--help").Output(); bytes.Contains(out, []byte("--mapfile-interval")) {
		args = append(args, "--mapfile-interval=2,20")
	}
	cmd := exec.CommandContext(ctx, "ddrescue", append(args, r.Path, r.Dest, mapFile)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Cancel = func() error { return cmd.Process.Signal(unix.SIGINT) } // успевает записать карту
	cmd.WaitDelay = 2 * time.Minute                                      // зависший диск может держать чтение долго
	var problems bytes.Buffer
	cmd.Stderr = &problems
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	s.follow(bufio.NewScanner(pipe), mapFile, size)
	runErr := cmd.Wait()
	stopped := ctx.Err() != nil
	m, err := readMap(mapFile)
	if err != nil {
		return nil, fmt.Errorf("ddrescue не начал работу: %s", strings.TrimSpace(problems.String()))
	}
	good, bad, later, untried := m.total()
	f, err := os.OpenFile(r.Dest, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if vhd {
		err = tibw.MakeFixedVHD(f, size)
	} else {
		err = errors.Join(f.Truncate(size), f.Sync())
	}
	if err != nil {
		return nil, err
	}
	if uid := caller(); uid > 0 {
		for _, p := range []string{r.Dest, mapFile, mapFile + ".bak"} {
			os.Lchown(p, uid, -1)
		}
	}
	why := ""
	if runErr != nil && !stopped {
		why = strings.TrimSpace(problems.String())
		if why == "" {
			why = runErr.Error()
		}
	}
	return msg{"size": size, "good": good, "bad": bad, "later": later, "untried": untried, "stopped": stopped, "why": why,
		"cells": m.cells(size), "map": mapFile}, nil
}

var errCanResume = errors.New("спасение этого диска в этот файл уже начато")

// sameDisk сверяет несколько прочитанных мест образа с диском: продолжить можно
// только тот же самый диск.
func sameDisk(d *device, image string, m rescueMap, size int64) error {
	other := errors.New("этот образ начат с другого диска, продолжить его нельзя")
	if last := m[len(m)-1]; last.pos+last.size != size {
		return other
	}
	f, err := os.Open(image)
	if err != nil {
		return err
	}
	defer f.Close()
	checked := 0
	for _, a := range m {
		if a.status != '+' || a.size < 4096 {
			continue
		}
		x, y := make([]byte, 4096), make([]byte, 4096)
		if _, err := d.ReadAt(x, a.pos); err != nil { // место испортилось: не доказательство
			continue
		}
		if _, err := f.ReadAt(y, a.pos); err != nil || !bytes.Equal(x, y) {
			return other
		}
		if checked++; checked == 4 {
			break
		}
	}
	return nil
}

// follow читает экран ddrescue и рассказывает о ходе окну.
func (s *session) follow(in *bufio.Scanner, mapFile string, size int64) {
	in.Split(func(b []byte, eof bool) (int, []byte, error) {
		if i := bytes.IndexAny(b, "\r\n"); i >= 0 {
			return i + 1, b[:i], nil
		}
		if eof && len(b) > 0 {
			return len(b), b, nil
		}
		return 0, nil, nil
	})
	state := msg{"id": s.curID, "ev": "rescue", "size": size, "phase": "", "pass": 0, "back": false}
	units := map[string]int64{"": 1, "k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15, "E": 1e18}
	keys := map[string]string{"ipos": "pos", "non-trimmed": "trim", "non-scraped": "scrape", "bad-sector": "bad", "errsize": "bad",
		"rescued": "good", "current rate": "rate"}
	var sent, mapTime time.Time
	for in.Scan() {
		line := in.Text()
		for _, f := range reField.FindAllStringSubmatch(line, -1) {
			n, _ := strconv.ParseInt(f[2], 10, 64)
			state[keys[f[1]]] = n * units[f[3]]
		}
		if p := rePhase.FindStringSubmatch(line); p != nil {
			state["phase"], state["back"] = strings.ToLower(p[1]), p[3] == "backwards"
			state["pass"], _ = strconv.Atoi(p[2])
			sent = time.Time{}
		}
		if time.Since(sent) < 500*time.Millisecond {
			continue
		}
		sent = time.Now()
		if st, err := os.Stat(mapFile); err == nil && !st.ModTime().Equal(mapTime) {
			if m, err := readMap(mapFile); err == nil { // файл как раз пишется: возьмём в следующий раз
				mapTime = st.ModTime()
				state["cells"] = m.cells(size)
			}
		}
		send(state)
	}
}
