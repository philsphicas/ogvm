package runner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestInside(t *testing.T) {
	for _, c := range []struct {
		path string
		want bool
	}{
		{"/data", true},
		{"/data/consoles", true},
		{"/data/../consoles", false},
		{"/database", false},
		{"/consoles/node", false},
		{"/data/..consoles", true},
	} {
		if got := inside("/data", filepath.Clean(c.path)); got != c.want {
			t.Errorf("inside(/data, %s) = %v", c.path, got)
		}
	}
}

func TestOwnRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := own(link, true, 0); !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("got %v for a symlink", err)
	}
}

func TestOwnLeavesANonEmptyDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "vm.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	err := own(dir, true, 0)
	if os.Getuid() == RunnerUID {
		if err != nil {
			t.Fatal(err)
		}
	} else if err == nil {
		t.Fatal("took over another user's non-empty directory")
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("the directory changed: %v, %v", info.Mode(), err)
	}
}

func TestSearchable(t *testing.T) {
	dir := t.TempDir()
	// A setgid TMPDIR can give it a group other than ours.
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	gid := info.Sys().(*syscall.Stat_t).Gid
	for _, c := range []struct {
		mode os.FileMode
		want bool
	}{{0o700, os.Getuid() == RunnerUID}, {0o701, os.Getuid() == RunnerUID || gid != RunnerGID}, {0o755, true}} {
		if err := os.Chmod(dir, c.mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, got := searchable(info, nil); got != c.want {
			t.Errorf("mode %o: got %v", c.mode, got)
		}
		// As a member of the directory's group, the group's bits apply.
		if os.Getuid() != RunnerUID {
			want := c.mode&0o010 != 0
			if class, got := searchable(info, []uint32{gid}); class != "g" || got != want {
				t.Errorf("mode %o, in its group: got %v", c.mode, got)
			}
		}
	}
}

func TestOwnCountsAFullLostAndFound(t *testing.T) {
	if os.Getuid() == RunnerUID {
		t.Skip("the test user owns the directory")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "lost+found", "#12"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Refused for its contents, before any change of owner is tried.
	if err := own(dir, true, 0); err == nil || !strings.Contains(err.Error(), "belongs to UID") {
		t.Fatalf("got %v for a directory with recovered files", err)
	}
}
