package usb

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/philsphicas/ogvm/internal/tool"
)

func TestFolderStick(t *testing.T) {
	if err := tool.Require("mkfs.ext4", "debugfs"); err != nil {
		t.Skip(err)
	}
	for _, kind := range []string{"absent", "file", "directory"} {
		t.Run("lost+found "+kind, func(t *testing.T) {
			dir, work := t.TempDir(), t.TempDir()
			write := func(name, content string) {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("manifest.og", "script=start.sh\n")
			write("start.sh", "#!/bin/sh\n")
			write("sub/.hidden", "before\x00\n")
			write("sub/empty", "")
			switch kind {
			case "file":
				write("lost+found", "ordinary file")
			case "directory":
				write("lost+found/child", "ordinary child")
			}
			f, err := Inspect(t.Context(), dir)
			if err != nil || !f.Manifest {
				t.Fatalf("manifest: %v, %v", f, err)
			}
			path, err := f.Make(t.Context(), work)
			if err != nil {
				t.Fatal(err)
			}
			write("sub/.hidden", "after")
			read := func(command string) string {
				t.Helper()
				out, err := tool.Run(t.Context(), nil, 0, "debugfs", "-R", command, path)
				if err != nil {
					t.Fatal(err)
				}
				return string(out)
			}
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("image: %v, %v", info, err)
			}
			root := strings.Join(strings.Fields(read("stat /")), " ")
			if !strings.Contains(root, "Mode: 0700") || !strings.Contains(root, "User: 0 Group: 0") {
				t.Fatalf("guest root: %s", root)
			}
			if read("cat /sub/.hidden") != "before\x00\n" || !strings.Contains(read("stat /sub/empty"), "Size: 0") ||
				read("cat /manifest.og") != "script=start.sh\n" || read("cat /start.sh") != "#!/bin/sh\n" || read("stat /setup.sh") != "" {
				t.Fatal("guest did not get a private copy of just the mounted files")
			}
			switch kind {
			case "absent":
				if read("stat /lost+found") != "" {
					t.Fatal("mkfs added an extra directory")
				}
			case "file":
				if read("cat /lost+found") != "ordinary file" {
					t.Fatal("lost+found file lost")
				}
			case "directory":
				if read("cat /lost+found/child") != "ordinary child" {
					t.Fatal("lost+found directory lost")
				}
			}
		})
	}
}

func TestStickForOldFirmware(t *testing.T) {
	if err := tool.Require("mkfs.ext4", "debugfs"); err != nil {
		t.Skip(err)
	}
	// The default in the container, but not on every system.
	config := filepath.Join(t.TempDir(), "mke2fs.conf")
	if err := os.WriteFile(config, []byte("[fs_types]\next4 = {\nfeatures = has_journal,extent,orphan_file\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MKE2FS_CONFIG", config)
	path := filepath.Join(t.TempDir(), "usb.img")
	if err := Format(t.Context(), path, t.TempDir(), "8M"); err != nil {
		t.Fatal(err)
	}
	out, err := tool.Run(t.Context(), nil, 0, "debugfs", "-R", "features", path)
	if err != nil || !strings.Contains(string(out), "has_journal") || strings.Contains(string(out), "orphan_file") {
		t.Fatalf("features: %s, %v", out, err)
	}
}

func TestInspect(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	if f, err := Inspect(t.Context(), path); err != nil || f != nil {
		t.Fatalf("absent mount: %v, %v", f, err)
	}
	if f, err := Inspect(t.Context(), dir); err != nil || f == nil || f.Manifest {
		t.Fatalf("empty folder: %v, %v", f, err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), path); err == nil {
		t.Fatal("accepted a file instead of a mounted folder")
	}
	if err := os.Truncate(path, maxBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "1 GiB") {
		t.Fatalf("oversized stick: %v", err)
	}
	for _, create := range []func(string) error{
		func(p string) error { return os.Symlink(path, p) },
		func(p string) error { return syscall.Mkfifo(p, 0o600) },
	} {
		source := t.TempDir()
		if err := create(filepath.Join(source, "other")); err != nil {
			t.Fatal(err)
		}
		if _, err := Inspect(t.Context(), source); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("special file: %v", err)
		}
	}
}

func TestChangedFolder(t *testing.T) {
	dir := t.TempDir()
	f, err := Inspect(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "manifest.og")
	if err := os.WriteFile(path, []byte("script=unexpected.sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Make(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "manifest.og") {
		t.Fatalf("a manifest appeared after preflight: %v", err)
	}
	f, err = Inspect(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("manifest.og.old", path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Make(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "manifest.og") {
		t.Fatalf("followed a file replaced by a symlink: %v", err)
	}
}
