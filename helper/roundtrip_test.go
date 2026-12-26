package main

import (
	"bytes"
	"context"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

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
