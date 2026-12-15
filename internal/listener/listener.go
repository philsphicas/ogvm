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
//     in the socket's directory, a file that only its owner can open.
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
	dir := filepath.Dir(path)
	// Work in a private directory beside path, reached through its
	// descriptor, so that the paths used there are short however long
	// path is.
	private, fd, err := privateDir(dir)
	if err != nil {
		return nil, err
	}
	defer func() {
		// Through the descriptor: dir need not be readable.
		for _, name := range []string{"s", "l"} {
			_ = unix.Unlinkat(fd, name, 0)
		}
		_ = unix.Close(fd)
		_ = os.Remove(private)
	}()
	lock, err := openLock(dir, fd)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = unix.Close(lock)
		}
	}()
	if err := unix.Flock(lock, unix.LOCK_EX); err != nil {
		return nil, &os.PathError{Op: "flock", Path: filepath.Join(dir, LockFile), Err: err}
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
	// Bind in the private directory, set the mode, then link the socket
	// into place: nobody can connect before the mode applies, and the link
	// fails if anything else has claimed path meanwhile.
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
	return &Listener{UnixListener: l, path: path, info: info, lock: lock}, nil
}

// openLock opens LockFile in dir, creating it if need be, through the
// private directory open at private. Only its owner, this user, may be
// able to open it: anyone else who could would be able to hold the lock.
func openLock(dir string, private int) (int, error) {
	path := filepath.Join(dir, LockFile)
	// A new lock is made in the private directory and published only once
	// its mode is 0600, whatever the umask.
	fd, err := unix.Openat(private, "l", unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return -1, &os.PathError{Op: "create", Path: path, Err: err}
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		_ = unix.Close(fd)
		return -1, &os.PathError{Op: "chmod", Path: path, Err: err}
	}
	// Moved, not linked, so that it never has a second link, on file
	// systems that can.
	err = unix.Renameat2(private, "l", unix.AT_FDCWD, path, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) {
		if err = unix.Linkat(private, "l", unix.AT_FDCWD, path, 0); err == nil {
			_ = unix.Unlinkat(private, "l", 0)
		}
	}
	if err == nil {
		return fd, nil
	}
	_ = unix.Close(fd)
	if !errors.Is(err, unix.EEXIST) {
		return -1, &os.PathError{Op: "rename", Path: path, Err: err}
	}
	uid := os.Geteuid()
	fd, err = unix.Open(path, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("%s: %w; it must be a file of UID %d's with mode 0600", path, err, uid)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return -1, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != uid || st.Mode&0o077 != 0 {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("%s must be a file of UID %d's with mode 0600", path, uid)
	}
	return fd, nil
}

// privateDir creates a new directory, only for this user, in dir, with a
// short name, and returns it with a descriptor for it (O_PATH), which it is
// to be used through.
func privateDir(dir string) (string, int, error) {
	for range 100 {
		path := filepath.Join(dir, fmt.Sprintf(".c%04x", rand.IntN(1<<16)))
		err := os.Mkdir(path, 0o700)
		if errors.Is(err, os.ErrExist) {
			continue
		} else if err != nil {
			return "", -1, err
		}
		fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			_ = os.Remove(path)
			return "", -1, &os.PathError{Op: "open", Path: path, Err: err}
		}
		// 0700 whatever the umask, keeping a setgid bit inherited from
		// dir, so the socket gets dir's group as it would there. Through
		// the descriptor, so a swapped path cannot redirect it.
		pinned := fmt.Sprintf("/proc/self/fd/%d", fd)
		info, err := os.Stat(pinned)
		if err == nil {
			err = os.Chmod(pinned, 0o700|info.Mode()&os.ModeSetgid)
		}
		if err != nil {
			_ = unix.Close(fd)
			_ = os.Remove(path)
			return "", -1, err
		}
		return path, fd, nil
	}
	return "", -1, fmt.Errorf("cannot create a private directory in %s", dir)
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
