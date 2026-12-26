// Package listener creates the Unix sockets that ogvm serves (the console
// and the serial ports), by the ownership rules every listener in a lab
// follows:
//
//   - The listener creates its socket and removes it when it stops, unless
//     the path no longer names the socket it created.
//   - At start it removes a stale socket that nothing listens on (the
//     connection is refused), never one that a live listener owns.
//   - ogvm's listeners hold a lock while they replace, create or remove a
//     socket, so two of them cannot both claim a path: a flock on LockFile
//     in the socket's directory.
//
// Admission, such as one client at a time, is the caller's job.
package listener

import (
	"errors"
	"fmt"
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
	// lock is the open LockFile, kept for Close.
	lock int
	once sync.Once
}

// Listen creates the socket at path, with mode, and listens on it.
func Listen(path string, mode os.FileMode) (_ *Listener, err error) {
	// Absolute, so that it is never taken for an abstract address (@name).
	if path, err = filepath.Abs(path); err != nil {
		return nil, err
	}
	if len(path) > MaxPath {
		return nil, fmt.Errorf("the socket path %s is longer than %d bytes", path, MaxPath)
	}
	lockPath := filepath.Join(filepath.Dir(path), LockFile)
	// For writing, which NFS's emulation of flock needs (and which a umask
	// rarely takes from the owner); without blocking, as on a FIFO.
	lock, err := unix.Open(lockPath, unix.O_WRONLY|unix.O_CREAT|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: lockPath, Err: err}
	}
	// Readable by its owner, whatever the umask; one of another user's,
	// which the container's supervisor hands over, is left as it is.
	_ = unix.Fchmod(lock, 0o600)
	defer func() {
		if err != nil {
			_ = unix.Close(lock)
		}
	}()
	if err := unix.Flock(lock, unix.LOCK_EX); err != nil {
		return nil, &os.PathError{Op: "flock", Path: lockPath, Err: err}
	}
	defer func() { _ = unix.Flock(lock, unix.LOCK_UN) }()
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
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	// Close removes the socket itself, under the lock.
	l.SetUnlinkOnClose(false)
	info, err := os.Lstat(path)
	if err != nil {
		l.Close()
		return nil, err
	}
	if err := os.Chmod(path, mode); err != nil {
		if now, statErr := os.Lstat(path); statErr == nil && os.SameFile(now, info) {
			_ = os.Remove(path)
		}
		l.Close()
		return nil, err
	}
	return &Listener{UnixListener: l, path: path, info: info, lock: lock}, nil
}

// Path is the socket's path.
func (l *Listener) Path() string { return l.path }

// Close stops listening and removes the socket, if the path still names the
// socket Listen created.
func (l *Listener) Close() error {
	var err error
	l.once.Do(func() {
		// Removed while it still listens, under the lock: no other
		// listener can claim the path meanwhile, and the socket's inode
		// cannot be reused.
		if err = unix.Flock(l.lock, unix.LOCK_EX); err == nil {
			info, statErr := os.Lstat(l.path)
			switch {
			case statErr == nil && os.SameFile(info, l.info):
				err = os.Remove(l.path)
			case statErr != nil && !errors.Is(statErr, os.ErrNotExist):
				err = statErr
			}
		} else {
			err = fmt.Errorf("removing %s: %w", l.path, err)
		}
		err = errors.Join(err, l.UnixListener.Close())
		_ = unix.Close(l.lock)
	})
	return err
}

// Serve accepts connections until the listener closes, passing each to
// admit. It retries after errors such as EMFILE, backing off.
func Serve(l net.Listener, admit func(net.Conn)) {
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
