package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestOpenRegularRejects(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"symlink": link, "directory": dir, "FIFO": fifo, "empty file": empty} {
		if f, err := OpenRegular(path, 100); err == nil {
			f.Close()
			t.Errorf("%s accepted", name)
		}
	}
	if data, err := ReadRegular(file, 4); err != nil || string(data) != "1234" {
		t.Fatalf("at the bound: %q, %v", data, err)
	}
	if _, err := ReadRegular(file, 3); err == nil {
		t.Fatal("over the bound accepted")
	}
}

func TestCopyRegular(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.WriteFile(src, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, err := CopyRegular(src, dst, 4, 0o400)
	if err != nil || sum != "3a6eb0790f39ac87c94f3856b2dd2c5d110e6811602261a9a923d3bb23adc8b7" {
		t.Fatal(sum, err)
	}
	// It never replaces a file, and leaves nothing behind when it fails.
	if _, err := CopyRegular(src, dst, 4, 0o400); err == nil {
		t.Fatal("replaced an existing file")
	}
	if _, err := CopyRegular(src, filepath.Join(dir, "small"), 3, 0o400); err == nil {
		t.Fatal("copied over the bound")
	}
	if _, err := os.Lstat(filepath.Join(dir, "small")); err == nil {
		t.Fatal("left a partial copy")
	}
}

func TestWriteAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	for i, write := range []func(string, []byte, os.FileMode) error{WriteAtomic, Replace} {
		for _, content := range []string{"one", "two"} {
			if err := write(path, []byte(content), 0o640); err != nil {
				t.Fatal(err)
			}
		}
		data, _ := os.ReadFile(path)
		info, _ := os.Stat(path)
		entries, _ := os.ReadDir(dir)
		if string(data) != "two" || info.Mode().Perm() != 0o640 || len(entries) != 1 {
			t.Fatalf("%d: %q %v %d entries", i, data, info.Mode(), len(entries))
		}
		if err := write(filepath.Join(dir, "missing", "f"), []byte("x"), 0o600); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("%d: got %v", i, err)
		}
	}
}
