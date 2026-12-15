package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/listener"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// The container's ownership contract. ogvm run starts as root (the image's
// default user) only to prepare what an unprivileged process cannot:
//
//   - The VM directory (/data) belongs to RunnerUID:RunnerGID. An empty
//     directory owned by anyone else (such as a bind mount that the
//     container runtime created as root) is given to them; a non-empty one
//     must already be theirs.
//   - A console directory under a mounted /consoles (/consoles/NODE), or
//     OGVM_CONSOLES outside the VM directory, is created with mode 0755 and
//     given to them, unless it is already theirs, as is the lock the
//     socket listeners share there (.lock). Its sockets, console.sock and
//     the serial ports' portNN.sock, have mode 0660: anyone in RunnerGID,
//     or root, can connect. A console directory inside the VM directory is
//     the runner's to create.
//   - Ownership and modes are changed through a directory opened without
//     following symlinks, so a symlink planted by the runner user cannot
//     redirect them.
//   - The runner, and QEMU and swtpm under it, then run as RunnerUID with
//     primary group RunnerGID and, as a supplementary group, the group
//     that owns /dev/kvm (the host's kvm group), never root's group. No
//     process can gain privileges (no_new_privs).
//   - This process stays, as root, for the container's network links and
//     to pass signals on; with CAP_NET_ADMIN and /dev/net/tun, it gives
//     each of the VM's ports a TAP owned by RunnerUID:RunnerGID, which QEMU
//     attaches to, and joins the container's interfaces to them as they
//     come and go (package netwire). The runner learns of the links over a
//     socket it inherits.
//
// Started as any other user (docker run --user), ogvm run skips this and
// runs as that user.
const (
	RunnerUID = 1000
	RunnerGID = 1000
)

// Supervise prepares ownership as root, then runs args (ogvm run) as the
// runner user, forwarding SIGTERM, SIGINT and (unless ignored) SIGHUP to it, and returns
// its exit code.
func Supervise(dir string, env map[string]string, args []string) (int, error) {
	// no_new_privs and the parent-death signal are per thread: set the one
	// and start the child from the same thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 1, err
	}
	if err := own(dir, true, 0, nil); err != nil {
		return 1, err
	}
	node, err := config.NodeName(env, true, dir)
	if err != nil {
		return 1, err
	}
	// The same console directory the runner chooses; one inside the VM
	// directory is the runner's to create.
	consoles, _, err := (&runner{dir: dir, env: env, inContainer: true, node: node}).consoleDir()
	if err != nil {
		return 1, err
	}
	if !separate(dir, consoles) {
		consoles = ""
	}
	var groups []uint32
	if info, err := os.Stat("/dev/kvm"); err == nil {
		if gid := info.Sys().(*syscall.Stat_t).Gid; gid != 0 && gid != RunnerGID {
			groups = append(groups, gid)
		}
	}
	if consoles != "" {
		if err := os.MkdirAll(consoles, 0o755); err != nil {
			return 1, err
		}
		if err := own(consoles, false, 0o755, func(fd int) error { return ownLock(consoles, fd) }); err != nil {
			return 1, err
		}
		if err := reachable(filepath.Dir(consoles), groups); err != nil {
			return 1, err
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return 1, fmt.Errorf("cannot set no_new_privs: %w", err)
	}
	self, err := os.Executable()
	if err != nil {
		return 1, err
	}
	links, runnerLinks, err := netwire.Pair()
	if err != nil {
		return 1, err
	}
	defer func() { _ = links.Close() }()
	cmd := exec.Command(self, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{runnerLinks}
	cmd.Env = append(os.Environ(), "HOME=/tmp", netwire.EnvFD+"=3")
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: RunnerUID, Gid: RunnerGID, Groups: groups},
		Pdeathsig:  syscall.SIGTERM,
	}
	signals := make(chan os.Signal, 4)
	// A SIGHUP ignored when ogvm started stays ignored, here and in the
	// runner, which inherits the disposition.
	forwarded := []os.Signal{syscall.SIGTERM, syscall.SIGINT}
	if !signal.Ignored(syscall.SIGHUP) {
		forwarded = append(forwarded, syscall.SIGHUP)
	}
	signal.Notify(signals, forwarded...)
	defer signal.Stop(signals)
	err = cmd.Start()
	runnerLinks.Close()
	if err != nil {
		return 1, err
	}
	logf := func(format string, args ...any) { fmt.Fprintf(os.Stderr, "ogvm: "+format+"\n", args...) }
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		defer close(served)
		netwire.Serve(ctx, links, RunnerUID, RunnerGID, groups, expectedPorts(dir, env), logf)
	}()
	defer func() { cancel(); <-served }()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-signals:
			if err := cmd.Process.Signal(sig); err != nil {
				fmt.Fprintf(os.Stderr, "ogvm: cannot pass %v on to the runner: %v\n", sig, err)
			}
		case err := <-done:
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				// A runner killed by a signal exits like a shell reports
				// it: 128 plus the signal.
				if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					return 128 + int(status.Signal()), nil
				}
				return exit.ExitCode(), nil
			}
			if err != nil {
				return 1, err
			}
			return 0, nil
		}
	}
}

// reachable checks that the runner user, with the supplementary groups,
// can search dir and the directories above it.
func reachable(dir string, groups []uint32) error {
	// The directories that lead to it, not to a symlink to it.
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for {
		info, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if class, ok := searchable(info, groups); !ok {
			return fmt.Errorf("UID %d cannot reach the console directory through %s: allow it to search %s (for example, chmod %s+x %s)",
				RunnerUID, dir, dir, class, dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

// searchable reports whether the runner user, with the supplementary
// groups, can search a directory, by its mode as the kernel applies it:
// the owner's bits (class u), else a member group's (g), else everyone
// else's (o). It returns the class that applies.
func searchable(info os.FileInfo, groups []uint32) (string, bool) {
	st := info.Sys().(*syscall.Stat_t)
	mode := info.Mode().Perm()
	switch {
	case st.Uid == RunnerUID:
		return "u", mode&0o100 != 0
	case st.Gid == RunnerGID || slices.Contains(groups, st.Gid):
		return "g", mode&0o010 != 0
	}
	return "o", mode&0o001 != 0
}

// separate reports whether consoles is outside the VM directory dir under
// every name: by its path, with symlinks resolved, as a directory (a bind
// mount of one of dir's own directories is the same directory), and by
// where in which file system each lies.
func separate(dir, consoles string) bool {
	if inside(dir, consoles) || inside(resolve(dir), resolve(consoles)) || vmDirectory(dir, consoles) {
		return false
	}
	// Without mountinfo, where it lies cannot be told: not separate.
	mountinfo, err := readMountinfo()
	return err == nil && !insideSource(mounts(mountinfo), resolve(dir), resolve(consoles))
}

// insideSource reports whether path lies, in its file system, in dir or in
// a file system mounted below dir, which a bind mount can make look
// elsewhere. Both are absolute, with symlinks resolved. If mountinfo does
// not tell where either lies, it may: true.
func insideSource(list []mount, dir, path string) bool {
	device, src := source(list, path)
	if dirDevice, _ := source(list, dir); device == "" || dirDevice == "" {
		return true
	}
	roots := []string{dir}
	for _, m := range list {
		if visible, ok := lookup(list, m.point); ok && visible == m && inside(dir, m.point) {
			roots = append(roots, m.point)
		}
	}
	for _, root := range roots {
		if rootDevice, rootSource := source(list, root); rootDevice == device && inside(rootSource, src) {
			return true
		}
	}
	return false
}

// source returns the device of the file system that path, absolute with
// symlinks resolved, is in, and its path there; no device if mountinfo
// does not tell.
func source(list []mount, path string) (device, src string) {
	m, ok := lookup(list, path)
	if !ok {
		return "", ""
	}
	rel, err := filepath.Rel(m.point, path)
	if err != nil {
		return "", ""
	}
	return m.device, filepath.Join(m.root, rel)
}

// vmDirectory reports whether path, or any of its ancestors, is the VM
// directory dir or one of its own directories, under any name, such as a
// bind mount.
func vmDirectory(dir, path string) bool {
	var own []os.FileInfo
	for _, d := range []string{dir, filepath.Join(dir, vmdir.TmpDir), filepath.Join(dir, vmdir.TPMDir), filepath.Join(dir, vmdir.LogsDir)} {
		if info, err := os.Stat(d); err == nil {
			own = append(own, info)
		}
	}
	for p := path; ; p = filepath.Dir(p) {
		if info, err := os.Stat(p); err == nil {
			for _, o := range own {
				if os.SameFile(info, o) {
					return true
				}
			}
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

// resolve returns path with the symlinks in its longest existing prefix
// resolved.
func resolve(path string) string {
	rest := ""
	for p := path; ; p = filepath.Dir(p) {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		if p == filepath.Dir(p) {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

// inside reports whether path is dir or below it.
func inside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// ownLock gives the listeners' lock in dir, open at dirFD, if there is
// one, to the runner user: a run as another user may have left it. Only an
// empty regular file with no other links is given away, as a lock always
// is: anything else may be someone's file, moved there. Its mode stays
// 0600.
func ownLock(dir string, dirFD int) error {
	path := filepath.Join(dir, listener.LockFile)
	fd, err := unix.Openat(dirFD, listener.LockFile, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	} else if err != nil {
		return &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if st.Uid == RunnerUID && st.Gid == RunnerGID {
		return nil
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 || st.Size != 0 {
		return fmt.Errorf("%s is not a lock that ogvm made (an empty file with no other links); remove it", path)
	}
	if err := unix.Fchownat(fd, "", RunnerUID, RunnerGID, unix.AT_EMPTY_PATH); err != nil {
		return &os.PathError{Op: "chown", Path: path, Err: err}
	}
	return nil
}

// own gives dir, which must not be a symlink, to the runner user and, with
// a mode, sets its mode; without vmDir, a dir that is already theirs is
// left as it is. With vmDir, an empty dir is given to them at mode 0755,
// and any other must already be theirs: it is left as it is. Then, if set,
// it calls then with the directory, open.
func own(dir string, vmDir bool, mode os.FileMode, then func(fd int) error) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return fmt.Errorf("%s must be a directory, not a symlink: %w", dir, err)
	} else if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	defer func() { _ = unix.Close(fd) }()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if vmDir {
		// Inspect the directory that is open, not whatever the path
		// names by now. Only an empty one (lost+found aside) is taken
		// over: anything in it would stay its old owner's.
		open := fmt.Sprintf("/proc/self/fd/%d", fd)
		entries, err := os.ReadDir(open)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Name() == "lost+found" && e.IsDir() {
				// Only an empty one: recovered files are someone's.
				if found, err := os.ReadDir(filepath.Join(open, e.Name())); err == nil && len(found) == 0 {
					continue
				}
			}
			if stat.Uid != RunnerUID {
				return fmt.Errorf("%s belongs to UID %d, but ogvm runs as UID %d: give it and its contents to %d:%d, or use an empty directory",
					dir, stat.Uid, RunnerUID, RunnerUID, RunnerGID)
			}
			return nil
		}
		// Others may reach the console in DIR/consoles.
		mode = 0o755
	}
	// A console directory that is already the runner user's is theirs to
	// keep as they like; it may also be one of their private directories
	// under another name.
	if !vmDir && stat.Uid == RunnerUID {
		mode = 0
	} else if stat.Uid != RunnerUID || stat.Gid != RunnerGID {
		if err := unix.Fchown(fd, RunnerUID, RunnerGID); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
	}
	if mode != 0 && os.FileMode(stat.Mode).Perm() != mode {
		if err := unix.Fchmod(fd, uint32(mode)); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
	}
	if then != nil {
		return then(fd)
	}
	return nil
}

// expectedPorts returns the ports of the VM in dir: its model's, from
// vm.json, else from OGVM_MODEL; nil if unknown.
func expectedPorts(dir string, env map[string]string) []string {
	name := env[config.EnvModel]
	if vm, err := vmdir.Load(dir); err == nil {
		name = vm.Model
	}
	m, err := model.Lookup(name)
	if err != nil {
		return nil
	}
	ports := make([]string, len(m.Ports))
	for i, p := range m.Ports {
		ports[i] = p.Name
	}
	return ports
}
