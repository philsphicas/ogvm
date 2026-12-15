package runner

import (
	"errors"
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
	for path, want := range map[string]bool{
		filepath.Join(base, "consoles"):        true,
		filepath.Join(base, "new", "consoles"): true,
		filepath.Join(data, "consoles"):        false,
		// Through a symlink to the VM directory.
		filepath.Join(base, "alias", "tmp"): false,
		// Through a symlink in it, which the runner user could have made.
		filepath.Join(data, "link", "private"): false,
		// The same directory: a bind mount would be.
		filepath.Join(data, "tmp"): false,
	} {
		if got := separate(data, path); got != want {
			t.Errorf("%s: separate %v, want %v", path, got, want)
		}
	}
}

func TestOwnRefusesASymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := own(link, true, 0, nil); !errors.Is(err, syscall.ELOOP) && !errors.Is(err, syscall.ENOTDIR) {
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
	err := own(dir, true, 0, nil)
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
	if err := own(dir, true, 0, nil); err == nil || !strings.Contains(err.Error(), "belongs to UID") {
		t.Fatalf("got %v for a directory with recovered files", err)
	}
}

func TestOwnLock(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	owner := func(path string) uint32 {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Sys().(*syscall.Stat_t).Uid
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
	ownLockIn := func(dir string) error {
		return own(dir, false, 0o755, func(fd int) error { return ownLock(dir, fd) })
	}
	if err := ownLockIn(dir); err != nil || owner(lock) != RunnerUID {
		t.Fatalf("%v, owner %d", err, owner(lock))
	}
	// No lock is fine.
	if err := ownLockIn(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	// A file with something in it is not a lock.
	dir = t.TempDir()
	lock = filepath.Join(dir, listener.LockFile)
	if err := os.WriteFile(lock, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ownLockIn(dir); err == nil || owner(lock) != 0 {
		t.Fatalf("%v, owner %d", err, owner(lock))
	}
	// A link to another file, hard or symbolic, is left alone.
	for _, link := range []func(string, string) error{os.Link, os.Symlink} {
		dir := t.TempDir()
		other := filepath.Join(dir, "other")
		if err := os.WriteFile(other, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(other, 1234, 1234); err != nil {
			t.Fatal(err)
		}
		if err := link(other, filepath.Join(dir, listener.LockFile)); err != nil {
			t.Fatal(err)
		}
		if err := ownLockIn(dir); err == nil || owner(other) != 1234 {
			t.Fatalf("%v, owner %d", err, owner(other))
		}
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
	if err := own(dir, false, 0o755, nil); err != nil {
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
	if err := own(dir, false, 0o755, nil); err != nil {
		t.Fatal(err)
	}
	if uid, mode := stat(dir); uid != RunnerUID || mode != 0o700 {
		t.Fatalf("owner %d, mode %v", uid, mode)
	}
}

func TestInsideSource(t *testing.T) {
	list := mounts([]byte(`22 1 0:21 / / rw - overlay overlay rw
30 22 8:1 /var/lib/docker/volumes/x/_data /data rw - ext4 /dev/sda1 rw
31 22 8:1 /var/lib/docker/volumes/x/_data/consoles /consoles/og1 rw - ext4 /dev/sda1 rw
32 22 8:1 /home/me/lab/consoles /consoles/og2 rw - ext4 /dev/sda1 rw
33 22 8:2 /var/lib/docker/volumes/x/_data /other rw - ext4 /dev/sdb1 rw
34 30 8:3 / /data/tmp rw - tmpfs tmpfs rw
35 22 8:3 /private /consoles/og4 rw - tmpfs tmpfs rw
36 22 8:1 /home/me/og5 /consoles/hidden/og5 rw - ext4 /dev/sda1 rw
37 22 8:1 /var/lib/docker/volumes/x/_data/a /consoles/hidden rw - ext4 /dev/sda1 rw
41 40 8:1 /var/lib/docker/volumes/x/_data/a/b /consoles/moved/og6 rw - ext4 /dev/sda1 rw
40 22 8:4 /src /consoles/moved rw - ext4 /dev/sdd1 rw
`))
	for path, want := range map[string]bool{
		// A bind mount of a directory in the VM directory, at any depth.
		"/consoles/og1":     true,
		"/consoles/og1/sub": true,
		// Somewhere else in the same file system.
		"/consoles/og2": false,
		// The same path in another file system.
		"/other": false,
		// On the container's root file system.
		"/consoles/og3": false,
		// A bind mount of a directory in a file system mounted in the VM
		// directory.
		"/consoles/og4": true,
		// The VM directory's a/og5, visible where an older mount was
		// hidden by a later one over its parent.
		"/consoles/hidden/og5": true,
		// Listed before its parent, as after a move.
		"/consoles/moved/og6": true,
		"/consoles/moved":     false,
	} {
		if got := insideSource(list, "/data", path); got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
	// Without a root mount, where anything lies is unknown: assume the
	// worst.
	if !insideSource(mounts([]byte("30 22 8:1 /x /data rw - ext4 /dev/sda1 rw\n")), "/data", "/consoles/og1") {
		t.Error("an unknown source counted as separate")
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
	// Any directory in the VM directory, whoever owns it, mounted on its
	// own.
	deep := filepath.Join(data, "a", "b")
	other := filepath.Join(base, "other")
	for _, d := range []string{deep, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chown(deep, 1234, 1234); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(deep, other, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Unmount(other, 0) }()
	if separate(data, other) {
		t.Errorf("%s counted as separate", other)
	}
}

func TestExpectedPorts(t *testing.T) {
	dir := t.TempDir()
	if got := expectedPorts(dir, map[string]string{"OGVM_MODEL": "OM2248-10G"}); strings.Join(got, ",") != "net1,net2,net3" {
		t.Fatal(got)
	}
	if got := expectedPorts(dir, map[string]string{"OGVM_MODEL": "OM9999"}); got != nil {
		t.Fatal(got)
	}
}
