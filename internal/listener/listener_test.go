package listener

import (
	"net"
	"os"
	"path/filepath"
	"strings"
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
	replaced.Close()
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("Close left the socket")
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
	// A socket path at the limit works; nothing longer is bound.
	dir := t.TempDir()
	path := filepath.Join(dir, strings.Repeat("c", MaxPath-len(dir)-1))
	if _, err := Listen(path+"x", 0o660); err == nil {
		t.Fatal("listened on a path clients cannot dial")
	}
	l, err := Listen(path, 0o660)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}
