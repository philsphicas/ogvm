package runner

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/philsphicas/ogvm/internal/listener"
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

func TestResolve(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	if err := os.MkdirAll(filepath.Join(data, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(data, alias); err != nil {
		t.Fatal(err)
	}
	resolved := resolve(data)
	// An alias of the VM directory's tmp, and a directory still to be made
	// below the alias, are inside the VM directory.
	for _, path := range []string{filepath.Join(alias, "tmp"), filepath.Join(alias, "new", "consoles")} {
		if !inside(resolved, resolve(path)) {
			t.Errorf("%s: resolved to %s", path, resolve(path))
		}
	}
	if inside(resolved, resolve(filepath.Join(base, "consoles"))) {
		t.Error("a directory beside it counted as inside")
	}
}

func TestSeparate(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	etc := filepath.Join(base, "etc")
	for _, d := range []string{filepath.Join(data, "tmp"), etc, filepath.Join(base, "consoles")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(data, filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(etc, filepath.Join(data, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(data, "tpm", "private"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(data, "tpm", "private"), filepath.Join(base, "deep")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{
		filepath.Join(base, "consoles"):        true,
		filepath.Join(base, "new", "consoles"): true,
		filepath.Join(data, "consoles"):        false,
		// Through a symlink to the VM directory.
		filepath.Join(base, "alias", "tmp"): false,
		// Through a symlink in it, which the runner user could have made.
		filepath.Join(data, "link", "private"): false,
		// Through a symlink to one of its directories deeper down.
		filepath.Join(base, "deep"): false,
		// The same directory: a bind mount would be.
		filepath.Join(data, "tmp"): false,
	} {
		if got := separate(data, path); got != want {
			t.Errorf("%s: separate %v, want %v", path, got, want)
		}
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

func TestOwnLock(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	// A lock left by another user is the runner's.
	dir := t.TempDir()
	lock := filepath.Join(dir, listener.LockFile)
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(lock, 1234, 1234); err != nil {
		t.Fatal(err)
	}
	if err := ownLock(dir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(lock); err != nil || info.Sys().(*syscall.Stat_t).Uid != RunnerUID {
		t.Fatalf("%v, %v", info, err)
	}
	// No lock is fine.
	if err := ownLock(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestOwnConsoleDirectory(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	stat := func(dir string) (uint32, os.FileMode) {
		info, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return info.Sys().(*syscall.Stat_t).Uid, info.Mode().Perm()
	}
	// Someone else's is taken over at 0755.
	dir := t.TempDir()
	if err := os.Chown(dir, 1234, 1234); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := own(dir, false, 0o755); err != nil {
		t.Fatal(err)
	}
	if uid, mode := stat(dir); uid != RunnerUID || mode != 0o755 {
		t.Fatalf("owner %d, mode %v", uid, mode)
	}
	// The runner user's own is left as it is: it may be a private
	// directory of theirs under another name.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := own(dir, false, 0o755); err != nil {
		t.Fatal(err)
	}
	if uid, mode := stat(dir); uid != RunnerUID || mode != 0o700 {
		t.Fatalf("owner %d, mode %v", uid, mode)
	}
}

func TestSeparateThroughABindMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	base := t.TempDir()
	data := filepath.Join(base, "data")
	mount := filepath.Join(base, "consoles")
	for _, d := range []string{filepath.Join(data, "tmp"), mount} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mount(data, mount, "", unix.MS_BIND, ""); err != nil {
		t.Skipf("cannot bind mount: %v", err)
	}
	defer func() { _ = unix.Unmount(mount, 0) }()
	// The VM directory, its runtime directory, and a directory still to
	// be made in it, all under the mount.
	for _, path := range []string{mount, filepath.Join(mount, "tmp"), filepath.Join(mount, "new", "consoles")} {
		if separate(data, path) {
			t.Errorf("%s counted as separate", path)
		}
	}
}
