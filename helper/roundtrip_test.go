package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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
	b, _ := os.ReadFile(path)
	if len(b) > 75<<20 || !bytes.Equal(b[:512], b[len(b)-512:]) || binary.BigEndian.Uint32(b[512+28:]) != 51 {
		t.Fatal("заголовки", len(b))
	}
}

// Реестр: новые ключи и значения находятся, прежние на месте.
func TestHive(t *testing.T) {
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
