// Package listener creates the Unix sockets that ogvm serves (the console
// and the serial ports), by the ownership rules every listener in a lab
// follows:
//
//   - The listener creates its socket and removes it when it stops, unless
//     the path no longer names the socket it created.
//   - At start it removes a stale socket that nothing listens on (the
//     connection is refused), never one that a live listener owns.
//   - Nobody can connect before the socket has its mode.
//   - ogvm's listeners hold a lock while they replace, publish or remove a
//     socket, so two of them cannot both claim a path: a flock on LockFile
//     in the socket's directory, which only its owner can open.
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

	"golang.org/x/sys/unix"
)

// MaxPath is the longest socket pathname Linux takes.
const MaxPath = 107

// LockFile is the lock that ogvm's listeners share, in the directory of
// their sockets.
const LockFile = ".lock"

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
	dir := filepath.Dir(path)
	unlock, err := lockDir(dir)
	if err != nil {
		return nil, err
	}
	defer unlock()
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
	// the link fails if anything else has claimed path meanwhile. The
	// private directory is reached through its descriptor, so the staging
	// path is short however long path is.
	private, err := privateDir(dir)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(private)
	fd, err := unix.Open(private, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: private, Err: err}
	}
	defer func() { _ = unix.Close(fd) }()
	staged := fmt.Sprintf("/proc/self/fd/%d/s", fd)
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

// lockDir takes the lock that ogvm's listeners share in dir, creating its
// file only for this user; the returned function releases it.
func lockDir(dir string) (func(), error) {
	path := filepath.Join(dir, LockFile)
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		_ = unix.Close(fd)
		return nil, &os.PathError{Op: "flock", Path: path, Err: err}
	}
	return func() { _ = unix.Close(fd) }, nil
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

// Addr is the socket's address: its path, not the staging path it was bound
// at.
func (l *Listener) Addr() net.Addr { return &net.UnixAddr{Name: l.path, Net: "unix"} }

// Close stops listening and removes the socket, if the path still names the
// socket Listen created.
func (l *Listener) Close() error {
	var err error
	l.once.Do(func() {
		// Closing first frees a descriptor for the lock.
		err = l.UnixListener.Close()
		unlock, lockErr := lockDir(filepath.Dir(l.path))
		if lockErr != nil {
			err = errors.Join(err, fmt.Errorf("removing %s: %w", l.path, lockErr))
			return
		}
		defer unlock()
		if info, statErr := os.Lstat(l.path); statErr == nil && os.SameFile(info, l.info) {
			if removeErr := os.Remove(l.path); removeErr != nil {
				err = errors.Join(err, removeErr)
			}
		}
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
