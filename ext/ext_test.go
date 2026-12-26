package ext

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// source создаёт дерево со всеми случаями, которые хранятся по-разному.
func source(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	rnd := rand.New(rand.NewSource(1))
	write := func(name string, parts map[int64]int) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for off, n := range parts {
			b := make([]byte, n)
			rnd.Read(b)
			if _, err := f.WriteAt(b, off); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(p, time.Time{}, time.Unix(1700000000, 0)); err != nil {
			t.Fatal(err)
		}
	}
	write("empty", nil)
	write("tiny", map[int64]int{0: 20})
	write("inline", map[int64]int{0: 130})
	write("medium", map[int64]int{0: 300000})
	write("привет/Файл с пробелом.txt", map[int64]int{0: 5000})
	write("bad\xff\xfename", map[int64]int{0: 77})
	write(strings.Repeat("n", 255), map[int64]int{0: 1})
	// дыры, двойная и тройная косвенность при блоке 1 КиБ
	write("sparse", map[int64]int{0: 100, 500_000: 3000, 5_000_000: 10, 70_000_000: 4096})
	fragments := map[int64]int{}
	for i := range int64(2000) { // много экстентов: дерево глубже одного уровня
		fragments[i*8192] = 100
	}
	write("fragments", fragments)
	for i := range 3000 {
		write(fmt.Sprintf("many/file-with-a-rather-long-name-%05d", i), map[int64]int{0: 3})
	}
	if err := os.Symlink("tiny", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestReadMke2fs(t *testing.T) {
	mke2fs := ""
	for _, p := range []string{"mke2fs", "/sbin/mke2fs", "/usr/sbin/mke2fs"} {
		if q, err := exec.LookPath(p); err == nil {
			mke2fs = q
			break
		}
	}
	if mke2fs == "" {
		t.Skip("no mke2fs")
	}
	src := source(t)
	for _, args := range [][]string{
		{"-t", "ext2", "-b", "1024"},
		{"-t", "ext2", "-b", "4096", "-I", "128"},
		{"-t", "ext3", "-b", "2048"},
		{"-t", "ext4", "-b", "1024"},
		{"-t", "ext4", "-b", "4096"},
		{"-t", "ext4", "-b", "4096", "-O", "inline_data"},
		{"-t", "ext4", "-b", "1024", "-O", "meta_bg,^resize_inode"},
		{"-t", "ext4", "-b", "1024", "-O", "bigalloc,inline_data", "-C", "4096"},
		{"-t", "ext4", "-b", "4096", "-O", "^64bit,^metadata_csum"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			img := filepath.Join(t.TempDir(), "fs.img")
			out, err := exec.Command(mke2fs, append(args, "-q", "-F", "-d", src, img, "200M")...).CombinedOutput()
			if err != nil {
				t.Fatalf("mke2fs: %v\n%s", err, out)
			}
			f, err := os.Open(img)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			v, err := Open(f)
			if err != nil {
				t.Fatal(err)
			}
			compare(t, v, src, ".")
		})
	}
}

func compare(t *testing.T, v *FS, src, dir string) {
	got, err := v.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadDir(filepath.Join(src, dir))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]fs.DirEntry{}
	for _, e := range got {
		names[e.Name()] = e
	}
	delete(names, "lost+found")
	if len(names) != len(want) {
		t.Fatalf("%s: %d entries, want %d", dir, len(names), len(want))
	}
	for _, w := range want {
		p := strings.TrimPrefix(dir+"/"+w.Name(), "./")
		g := names[w.Name()]
		if g == nil || g.Type() != w.Type() {
			t.Fatalf("%q: got %v, want %v", p, g, w)
		}
		if w.IsDir() {
			compare(t, v, src, p)
			continue
		}
		f, err := v.Open(p)
		if w.Type()&fs.ModeSymlink != 0 {
			if !errors.Is(err, errors.ErrUnsupported) {
				t.Errorf("%q: %v", p, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", p, err)
			continue
		}
		a, err := io.ReadAll(f.(io.Reader))
		b, err2 := os.ReadFile(filepath.Join(src, p))
		if err != nil || err2 != nil || !bytes.Equal(a, b) {
			t.Errorf("%q: contents differ: %v %v", p, err, err2)
		}
		st, _ := f.Stat()
		if !st.ModTime().Equal(time.Unix(1700000000, 0)) {
			t.Errorf("%q: time %v", p, st.ModTime())
		}
	}
}

// Испорченный том не должен вызывать паники и зависания.
func FuzzOpen(f *testing.F) {
	img := make([]byte, 64<<10)
	sb := img[1024:]
	le.PutUint32(sb[0x00:], 64)
	le.PutUint32(sb[0x04:], 64)
	le.PutUint32(sb[0x14:], 1)
	le.PutUint32(sb[0x20:], 8192)
	le.PutUint32(sb[0x28:], 64)
	le.PutUint16(sb[0x38:], 0xef53)
	le.PutUint32(img[2048+8:], 5)
	root := img[5*1024+128:]
	le.PutUint16(root, 0x41ed)
	le.PutUint32(root[4:], 1024)
	le.PutUint32(root[0x28:], 20)
	copy(img[20*1024:], "\x0c\x00\x00\x00\x00\x04\x01\x01a")
	f.Add(img)
	f.Fuzz(func(t *testing.T, b []byte) {
		v, err := Open(bytes.NewReader(b))
		if err != nil {
			return
		}
		entries, _ := v.ReadDir(".")
		for _, e := range entries {
			if h, err := v.Open(e.Name()); err == nil {
				if r, ok := h.(io.ReaderAt); ok {
					r.ReadAt(make([]byte, 4096), 0)
				}
			}
		}
	})
}
