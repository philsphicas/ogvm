// Package listener creates the Unix sockets that ogvm serves (the console
// and the serial ports), by the ownership rules every listener in a lab
// follows:
//
//   - The listener creates its socket and removes it when it stops, unless
//     the path no longer names the socket it created.
//   - At start it removes a stale socket that nothing listens on (the
//     connection is refused), never one that a live listener owns.
//   - Nobody can connect before the socket has its mode.
//
// Admission, such as one client at a time, is the caller's job.
package listener

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// MaxPath is the longest socket pathname Linux takes.
const MaxPath = 107

// Listener is a Unix socket listener that owns its socket file.
type Listener struct {
	*net.UnixListener
	path string
	// info identifies the socket file Listen created.
	info os.FileInfo
	once sync.Once
}

// Listen creates the socket at path, with mode, and listens on it.
func Listen(path string, mode os.FileMode) (*Listener, error) {
	if len(path) > MaxPath {
		return nil, fmt.Errorf("the socket path %s is longer than %d bytes", path, MaxPath)
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("%s is served by another process", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("%s may be served by another process: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	// Bind in a private directory beside path, set the mode, then link the
	// socket into place: nobody can connect before the mode applies, and
	// the link fails if another listener has claimed path meanwhile. The
	// staging name (DIR/.cXXXX/s) is no longer than a final name of eight
	// bytes or more, such as console.sock or port01.sock.
	private, err := privateDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(private)
	staged := filepath.Join(private, "s")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: staged, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(staged, mode); err != nil {
		l.Close()
		return nil, err
	}
	// The socket's identity is that of the inode bound here.
	info, err := os.Lstat(staged)
	if err != nil {
		l.Close()
		return nil, err
	}
	if err := os.Link(staged, path); err != nil {
		l.Close()
		return nil, err
	}
	return &Listener{UnixListener: l, path: path, info: info}, nil
}

// privateDir creates a new directory, only for this user, in dir, with a
// short name.
func privateDir(dir string) (string, error) {
	for range 100 {
		path := filepath.Join(dir, fmt.Sprintf(".c%04x", rand.IntN(1<<16)))
		err := os.Mkdir(path, 0o700)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("cannot create a private directory in %s", dir)
}

// Path is the socket's path.
func (l *Listener) Path() string { return l.path }

// Close stops listening and removes the socket, if the path still names the
// socket Listen created.
func (l *Listener) Close() error {
	var err error
	l.once.Do(func() {
		if info, statErr := os.Lstat(l.path); statErr == nil && os.SameFile(info, l.info) {
			os.Remove(l.path)
		}
		err = l.UnixListener.Close()
	})
	return err
}

// Serve accepts connections until the listener closes, passing each to
// admit. It retries after errors such as EMFILE, backing off.
func (l *Listener) Serve(admit func(net.Conn)) {
	delay := 10 * time.Millisecond
	for {
		conn, err := l.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(delay)
			delay = min(2*delay, time.Second)
			continue
		}
		delay = 10 * time.Millisecond
		admit(conn)
	}
}
