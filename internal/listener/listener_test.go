package listener

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.sock")
	live, err := Listen(path, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	// A live listener's socket is never taken over.
	if _, err := Listen(path, 0o660); err == nil || !strings.Contains(err.Error(), "served by another process") {
		t.Fatalf("got %v", err)
	}
	// A stale socket is replaced.
	stale := filepath.Join(t.TempDir(), "stale.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	replaced, err := Listen(stale, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(stale)
	if err != nil || info.Mode().Perm() != 0o660 {
		t.Fatalf("socket %v, %v", info, err)
	}
	if err := replaced.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("Close left the socket")
	}
	// The lock is left, for this user only; nothing else is.
	if left, _ := os.ReadDir(filepath.Dir(stale)); len(left) != 1 || left[0].Name() != LockFile {
		t.Fatalf("left %v", left)
	}
	if info, err := os.Lstat(filepath.Join(filepath.Dir(stale), LockFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("lock %v, %v", info, err)
	}
	// Anything else is refused.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(file, 0o660); err == nil {
		t.Fatal("a regular file was replaced")
	}
}

func TestSearchOnlyDirectory(t *testing.T) {
	// A directory others can only search (or this user cannot read) works.
	dir := filepath.Join(t.TempDir(), "consoles")
	if err := os.Mkdir(dir, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	path := filepath.Join(dir, "console.sock")
	for range 2 {
		l, err := Listen(path, 0o660)
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// No private directory is left behind.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != LockFile {
		t.Fatalf("left %v", left)
	}
}

func TestCloseLeavesAnotherListenersSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "port01.sock")
	first, err := Listen(path, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	// Someone removed the socket and another listener took the path.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	second, err := Listen(path, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	first.Close()
	if conn, err := net.Dial("unix", path); err != nil {
		t.Fatalf("the second listener's socket is gone: %v", err)
	} else {
		conn.Close()
	}
}

func TestLongPath(t *testing.T) {
	// A socket path at the limit works, even with a short name in a long
	// directory; nothing longer is bound.
	dir := t.TempDir()
	long := filepath.Join(dir, strings.Repeat("d", MaxPath-len(dir)-3))
	if err := os.Mkdir(long, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(long, "s")
	if len(path) != MaxPath {
		t.Fatalf("path is %d bytes", len(path))
	}
	if _, err := Listen(path+"x", 0o660); err == nil {
		t.Fatal("listened on a path clients cannot dial")
	}
	l, err := Listen(path, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// The address is the socket's path, which clients dial.
	conn, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

func TestLockFile(t *testing.T) {
	// Created only for this user, whatever the umask.
	dir := t.TempDir()
	old := syscall.Umask(0o277)
	l, err := Listen(filepath.Join(dir, "port01.sock"), 0o660)
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(dir, LockFile)); err != nil || info.Mode().Perm() != 0o600 || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		t.Fatalf("lock %v, %v", info, err)
	}
	// A lock others could open, and so hold, is refused, as is anything
	// but a file.
	if err := os.Chmod(filepath.Join(dir, LockFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(filepath.Join(dir, "port01.sock"), 0o660); err == nil || !strings.Contains(err.Error(), "mode 0600") {
		t.Fatalf("got %v", err)
	}
	other := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, LockFile), filepath.Join(other, LockFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(filepath.Join(other, "port01.sock"), 0o660); err == nil {
		t.Fatal("a symlinked lock was used")
	}
}

func TestRelativePath(t *testing.T) {
	// ./@console is a file, not the abstract address @console.
	t.Chdir(t.TempDir())
	l, err := Listen("./@console", 0o660)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := os.Lstat("@console"); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if _, err := Listen("./@console", 0o660); err == nil || !strings.Contains(err.Error(), "served by another process") {
		t.Fatalf("got %v", err)
	}
}

func TestSetgidDirectory(t *testing.T) {
	// A setgid directory's group is the socket's, as for files made there.
	groups, _ := os.Getgroups()
	gid := -1
	for _, g := range groups {
		if g != os.Getgid() {
			gid = g
		}
	}
	if gid < 0 {
		t.Skip("needs a supplementary group")
	}
	dir := filepath.Join(t.TempDir(), "consoles")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(dir, -1, gid); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	l, err := Listen(filepath.Join(dir, "console.sock"), 0o660)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	info, err := os.Lstat(filepath.Join(dir, "console.sock"))
	if err != nil {
		t.Fatal(err)
	}
	if got := int(info.Sys().(*syscall.Stat_t).Gid); got != gid {
		t.Fatalf("socket group %d, want %d", got, gid)
	}
}

func TestConcurrentListenersClaimOnce(t *testing.T) {
	// Listeners racing for one stale socket: exactly one wins.
	path := filepath.Join(t.TempDir(), "port01.sock")
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	results := make(chan *Listener, 8)
	for range cap(results) {
		go func() {
			l, _ := Listen(path, 0o660)
			results <- l
		}()
	}
	won := 0
	for range cap(results) {
		if l := <-results; l != nil {
			won++
			defer l.Close()
		}
	}
	if won != 1 {
		t.Fatalf("%d listeners claimed the socket", won)
	}
}
