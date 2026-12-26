package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/atdt/untib/internal/tibw"
	"github.com/atdt/untib/internal/used"
)

// Том с файлами снимается в .tib, архив записывается на диск с мусором, штатная
// проверка файловой системы не находит ошибок, занятое место совпадает.
func TestRoundTrip(t *testing.T) {
	tree := t.TempDir()
	rnd := rand.New(rand.NewSource(1))
	for i, n := range []int{0, 20, 5000, 300000, 7 << 20} {
		b := make([]byte, n)
		rnd.Read(b)
		if err := os.WriteFile(filepath.Join(tree, string(rune('a'+i))), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		fs   string
		size int64
		make []string // IMG и TREE заменяются
		fsck []string
		fill bool // том нарочно создан с файлами
	}{
		{"ext4", 64 << 20, []string{"mke2fs", "-qF", "-t", "ext4", "-d", "TREE", "IMG"}, []string{"e2fsck", "-fn", "IMG"}, true},
		{"ext2", 64 << 20, []string{"mke2fs", "-qF", "-t", "ext2", "-b", "1024", "-d", "TREE", "IMG"}, []string{"e2fsck", "-fn", "IMG"}, true},
		{"fat32", 80 << 20, []string{"mkfs.fat", "-F32", "IMG"}, []string{"fsck.fat", "-n", "IMG"}, false},
		{"btrfs", 256 << 20, []string{"mkfs.btrfs", "-q", "--rootdir", "TREE", "IMG"}, []string{"btrfs", "check", "--check-data-csum", "IMG"}, true},
		{"xfs", 320 << 20, []string{"mkfs.xfs", "-q", "IMG"}, []string{"xfs_repair", "-n", "IMG"}, false},
	} {
		t.Run(c.fs, func(t *testing.T) {
			dir := t.TempDir()
			img, arc, dst := filepath.Join(dir, "src.img"), filepath.Join(dir, "a.tib"), filepath.Join(dir, "dst.img")
			run := func(args []string) {
				t.Helper()
				args = fillIn(args, img, tree)
				if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
					t.Fatalf("%v: %v\n%s", args, err, out)
				}
			}
			if err := os.WriteFile(img, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(img, c.size); err != nil {
				t.Fatal(err)
			}
			run(c.make)
			junk := bytes.Repeat([]byte{0xa5}, int(c.size)+8<<20)
			if err := os.WriteFile(dst, junk, 0o644); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			s := &session{}
			if _, err := s.backup(ctx, request{Path: img, Dest: arc, Level: 1}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.open(ctx, request{Path: arc}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.verify(ctx, request{}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.restore(ctx, request{Snapshot: 1, Dest: dst}); err != nil {
				t.Fatal(err)
			}
			a, _ := os.ReadFile(img)
			b, _ := os.ReadFile(dst)
			m := used.Scan(bytes.NewReader(a), c.size)
			if m.Full || m.Bytes() >= c.size || c.fill && m.Bytes() < 7<<20 {
				t.Fatalf("занято %d из %d, целиком %v: %s", m.Bytes(), c.size, m.Full, m.Note)
			}
			for off := int64(0); off < c.size; off += 4096 {
				if m.Used(off, 4096) && !bytes.Equal(a[off:off+4096], b[off:off+4096]) {
					t.Fatalf("блок %d другой", off)
				}
			}
			img = dst
			if err := os.Truncate(dst, c.size); err != nil {
				t.Fatal(err)
			}
			run(c.fsck)
		})
	}
}

func fillIn(args []string, img, tree string) []string {
	out := []string{}
	for _, a := range args {
		switch a {
		case "IMG":
			a = img
		case "TREE":
			a = tree
		}
		out = append(out, a)
	}
	return out
}

// Побайтное спасение: сбойные места задаёт карта, ddrescue видит их как ошибки
// чтения. Остановленное спасение продолжается, чужой диск не принимается.
func TestRescue(t *testing.T) {
	dir := t.TempDir()
	disk, dest, bad := filepath.Join(dir, "disk"), filepath.Join(dir, "out.vhd"), filepath.Join(dir, "bad")
	const size = 40 << 20
	data := make([]byte, size)
	rand.New(rand.NewSource(2)).Read(data)
	if err := errors.Join(os.WriteFile(disk, data, 0o644), os.WriteFile(bad, []byte(
		"0x0 ?\n0x0 0x900000 +\n0x900000 0x1000 -\n0x901000 0x10FF000 +\n0x1A00000 0x600 -\n0x1A00600 0xDFFA00 +\n"), 0o644)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACRONIS_TEST_BAD", bad)
	ctx, s := context.Background(), &session{}
	r := request{Path: disk, Dest: dest, Retries: 1}
	check := func(wantBad int64) {
		t.Helper()
		m, err := s.rescue(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if m["bad"] != wantBad || m["good"] != size-wantBad || m["later"] != int64(0) || m["untried"] != int64(0) || m["why"] != "" {
			t.Fatalf("итог %v", m)
		}
		if n := strings.Count(m["cells"].(string), "-"); (n > 0) != (wantBad > 0) {
			t.Fatalf("на карте сбойных клеток: %d", n)
		}
		out, _ := os.ReadFile(dest)
		want := bytes.Clone(data)
		if wantBad > 0 {
			clear(want[0x900000:0x901000])
			clear(want[0x1A00000:0x1A00600])
		}
		if len(out) != size+512 || !bytes.Equal(out[:size], want) || !tibw.IsFixedVHD(bytes.NewReader(out), int64(len(out))) {
			t.Fatal("образ другой")
		}
	}
	check(0x1600)
	if _, err := s.rescue(ctx, r); !errors.Is(err, errCanResume) {
		t.Fatal(err)
	}
	r.Resume = true
	if err := os.WriteFile(bad, []byte("0x0 ?\n0x0 0x2800000 +\n"), 0o644); err != nil { // места прочитались со второго раза
		t.Fatal(err)
	}
	check(0)
	data[100] ^= 1
	if err := os.WriteFile(disk, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.rescue(ctx, r); err == nil || !strings.Contains(err.Error(), "другого диска") {
		t.Fatal(err)
	}
}

// Растущий VHD: то, что записано вразбивку, читается обратно, пустое не занимает места.
func TestVHD(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.vhd")
	const size = 100<<20 + 512
	v, err := tibw.CreateVHD(path, size)
	if err != nil {
		t.Fatal(err)
	}
	want, rnd := make([]byte, size), rand.New(rand.NewSource(3))
	var wg sync.WaitGroup
	for range 60 {
		off, n := rnd.Int63n(size/512)*512, rnd.Intn(300)*512
		if off >= 50<<20 && off < 80<<20 {
			continue
		}
		p := want[off:min(off+int64(n), size)]
		rnd.Read(p)
	}
	for off := 0; off < size; off += 512 << 10 {
		wg.Go(func() {
			if _, err := v.WriteAt(want[off:min(off+512<<10, size)], int64(off)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := v.Finish(); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, size)
	if _, err := v.ReadAt(got, 0); err != nil || !bytes.Equal(got, want) {
		t.Fatal("прочиталось другое", err)
	}
	v.Close()
	// готовый файл открывается как диск
	d, err := openDevice(path, os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	clear(got)
	if n, err := d.ReadAt(got, 0); err != nil || n != size || d.sectors*512 != size || !bytes.Equal(got, want) {
		t.Fatal("как диск прочиталось другое", err)
	}
	if n, err := d.ReadAt(got[:1024], size-512); n != 512 || err != io.EOF {
		t.Fatal("за концом диска", n, err)
	}
	d.Close()
	if _, err := openDevice(path, os.O_RDWR); err == nil {
		t.Fatal("VHD открылся для записи")
	}
	b, _ := os.ReadFile(path)
	// испорченные и чужие файлы не принимаются за побайтный образ
	refuse := func(name, want string, b []byte) {
		t.Helper()
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := openDevice(p, os.O_RDONLY); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(name, err)
		}
	}
	refuse("cut.vhd", "повреждён", b[:len(b)-4<<20])
	bad := bytes.Clone(b)
	bad[512+30] ^= 1
	refuse("head.vhd", "повреждён", bad)
	bad = bytes.Clone(b)
	bad[100], bad[len(bad)-512+100] = 1, 1
	refuse("foot.img", "повреждён", bad)
	refuse("zero.vhd", "нет заголовка", make([]byte, 1<<20))
	diff := bytes.Clone(b[:512])
	binary.BigEndian.PutUint32(diff[60:], 4)
	binary.BigEndian.PutUint32(diff[64:], binary.BigEndian.Uint32(diff[64:])-1)
	refuse("diff.vhd", "разностный", append(diff, make([]byte, 4096)...))
	refuse("a.vhdx", "VHDX", append([]byte("vhdxfile"), make([]byte, 4096)...))
	refuse("a.vdi", "VDI", append(append(make([]byte, 64), 0x7f, 0x10, 0xda, 0xbe), make([]byte, 4096)...))
	if len(b) > 75<<20 || !bytes.Equal(b[:512], b[len(b)-512:]) || binary.BigEndian.Uint32(b[512+28:]) != 51 {
		t.Fatal("заголовки", len(b))
	}
}

// newHive: пустой реестр с одним корневым ключом.
func newHive() *hive {
	h := &hive{b: make([]byte, hiveBase)}
	copy(h.b, "regf")
	le.PutUint32(h.b[24:], 5)
	sk := make([]byte, 40)
	copy(sk, "sk")
	nk := make([]byte, 80)
	copy(nk, "nk")
	le.PutUint16(nk[2:], 0x2c)
	le.PutUint16(nk[72:], 4)
	copy(nk[76:], "ROOT")
	at := h.put(sk)
	le.PutUint32(nk[44:], at)
	le.PutUint32(h.b[36:], h.put(nk))
	return h
}

// intelppm и agp440: виртуализация выключает и запоминает, запись на диск
// возвращает прежнее значение, а не просто включает.
func TestPark(t *testing.T) {
	const none = 99 // ключа нет
	type pair [2]uint32
	run := func(name string, before, want pair, change func(h *hive, set, services uint32), names string) {
		t.Helper()
		h := newHive()
		must := func(k uint32, err error) uint32 {
			t.Helper()
			if err != nil {
				t.Fatal(name, err)
			}
			return k
		}
		set := must(h.create(h.root(), "ControlSet001"))
		services := must(h.create(set, "Services"))
		must(h.create(set, "Control"))
		for i, d := range parked {
			if before[i] != none {
				must(0, h.set(must(h.create(services, d.name)), "Start", before[i]))
			}
		}
		change(h, set, services)
		got, err := unpark(h, set, services)
		if err != nil || strings.Join(got, " ") != names {
			t.Fatal(name, got, err)
		}
		if again, err := unpark(h, set, services); err != nil || len(again) > 0 {
			t.Fatal(name, "второй раз", again, err)
		}
		for i, d := range parked {
			k, ok, _ := h.key(services, d.name)
			if n, _ := h.dword(k, "Start"); ok != (want[i] != none) || ok && n != want[i] {
				t.Fatal(name, d.name, ok, n)
			}
		}
	}
	virtual := func(h *hive, set, services uint32) {
		if err := oldSet(h, set, services); err != nil {
			t.Fatal(err)
		}
		for _, d := range parked {
			if k, ok, _ := h.key(services, d.name); ok {
				if n, _ := h.dword(k, "Start"); n != disabled {
					t.Fatal("не выключен", d.name)
				}
			}
		}
	}
	twice := func(h *hive, set, services uint32) { virtual(h, set, services); virtual(h, set, services) }
	run("как было", pair{1, 0}, pair{1, 0}, virtual, "intelppm agp440")
	run("другие значения", pair{3, 1}, pair{3, 1}, virtual, "intelppm agp440")
	run("были выключены", pair{4, 0}, pair{4, 0}, virtual, "agp440")
	run("ключа нет", pair{none, 0}, pair{none, 0}, virtual, "agp440")
	run("дважды", pair{1, 4}, pair{1, 4}, twice, "intelppm")
	run("не виртуализировалась", pair{4, 4}, pair{4, 4}, func(*hive, uint32, uint32) {}, "")
	// версия 0.4: пометок нет, решает устройство в Enum
	old := func(enum bool, more ...func(h *hive, set, services uint32)) func(h *hive, set, services uint32) {
		return func(h *hive, set, services uint32) {
			if enum {
				k := h.root()
				for _, n := range []string{"ControlSet001", "Enum", "ACPI", "GenuineIntel_-_x86", "_0"} {
					var err error
					if k, err = h.create(k, n); err != nil {
						t.Fatal(err)
					}
				}
				h.set(k, "Service", "intelppm")
			}
			virtual(h, set, services)
			for _, d := range parked { // как в 0.4: прежнее значение не записано
				k, _, _ := h.key(services, d.name)
				v, _ := h.value(k, parkedName)
				copy(v[20:], "Zzzz")
			}
			for _, f := range more {
				f(h, set, services)
			}
		}
	}
	run("0.4", pair{1, 0}, pair{1, 4}, old(true), "intelppm")
	run("0.4 без устройства", pair{1, 0}, pair{4, 4}, old(false), "")
	run("0.4, потом новая", pair{1, 0}, pair{1, 4}, old(true, virtual), "intelppm")
}

// Реестр: новые ключи и значения находятся, прежние на месте.
func TestHive(t *testing.T) {
	h := newHive()
	for i := range 1300 { // больше, чем входит в один список
		k, err := h.create(h.root(), fmt.Sprintf("Key%d", i*7919%1300))
		if err == nil {
			err = errors.Join(h.set(k, "Start", uint32(i)), h.set(k, "Path", `System32\DRIVERS\atapi.sys`), h.set(k, "Start", uint32(i+1)))
		}
		if err != nil {
			t.Fatal(i, err)
		}
	}
	g, err := openHive(append(h.bytes(), make([]byte, 8192)...))
	if err != nil {
		t.Fatal(err)
	}
	subs, err := g.subkeys(g.root())
	if err != nil || len(subs) != 1300 {
		t.Fatal(len(subs), err)
	}
	last := ""
	for _, k := range subs {
		n, _ := g.keyName(k)
		if strings.ToUpper(n) <= last {
			t.Fatal("порядок ключей", last, n)
		}
		last = strings.ToUpper(n)
	}
	for i := range 1300 {
		k, ok, err := g.key(g.root(), fmt.Sprintf("KEY%d", i*7919%1300))
		if n, found := g.dword(k, "start"); err != nil || !ok || !found || n != uint32(i+1) || g.text(k, "Path") != `System32\DRIVERS\atapi.sys` {
			t.Fatal(i, ok, err, n)
		}
	}
	g.b[hiveBase+32] ^= 0x7f
	if _, err := openHive(g.b); err == nil {
		t.Fatal("повреждение не замечено")
	}
}
