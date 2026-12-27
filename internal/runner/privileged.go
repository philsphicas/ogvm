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
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/listener"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/usb"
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
	// A made golden image, typically read-only, is refused before its
	// ownership or the console directory changes; the runner refuses one
	// being made, once its lock shows whether it is running.
	if vm, err := vmdir.Load(dir); err == nil && vm.Golden != nil && vm.Golden.State == vmdir.GoldenMade {
		return 1, refuseGolden(dir, vm)
	}
	// Don't create or take ownership of a directory on the user's stick.
	// The runner inspects it again with its own permissions.
	folder, err := usb.Inspect(context.Background(), containerUSB)
	if err != nil {
		return 1, err
	}
	if err := checkUSBDir(dir, "VM", folder); err != nil {
		return 1, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 1, err
	}
	if err := own(dir, true, 0); err != nil {
		return 1, err
	}
	node, err := config.NodeName(env)
	if err != nil {
		return 1, err
	}
	// The same console directory the runner chooses; one inside the VM
	// directory is the runner's to create.
	consoles, _, err := (&runner{dir: dir, env: env, node: node}).consoleDir()
	if err != nil {
		return 1, err
	}
	if err := checkUSBDir(consoles, "console", folder); err != nil {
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
		if err := own(consoles, false, 0o755); err != nil {
			return 1, err
		}
		if err := ownLock(consoles); err != nil {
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
		netwire.Serve(ctx, links, RunnerUID, RunnerGID, logf)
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

// separate reports whether consoles is outside the VM directory dir: by
// its path, with symlinks resolved, and as a directory (it is not dir or
// one of dir's own directories under another name).
func separate(dir, consoles string) bool {
	return !inside(dir, consoles) && !inside(resolve(dir), resolve(consoles)) && !vmDirectory(dir, consoles)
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

// inside reports whether path is dir or below it.
func inside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// ownLock gives the listeners' lock in dir, if there is one, to the runner
// user: a run as another user may have left it.
func ownLock(dir string) error {
	path := filepath.Join(dir, listener.LockFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if st := info.Sys().(*syscall.Stat_t); st.Uid == RunnerUID && st.Gid == RunnerGID {
		return nil
	}
	return os.Lchown(path, RunnerUID, RunnerGID)
}

// own gives dir to the runner user and, with a mode, sets its mode;
// without vmDir, a dir that is already theirs is left as it is. With
// vmDir, an empty dir is given to them at mode 0755, and any other must
// already be theirs: it is left as it is.
func own(dir string, vmDir bool, mode os.FileMode) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	stat := info.Sys().(*syscall.Stat_t)
	if vmDir {
		// Only an empty one (lost+found aside) is taken over: anything in
		// it would stay its old owner's.
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Name() == "lost+found" && e.IsDir() {
				// Only an empty one: recovered files are someone's.
				if found, err := os.ReadDir(filepath.Join(dir, e.Name())); err == nil && len(found) == 0 {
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
	// keep as they like.
	if !vmDir && stat.Uid == RunnerUID {
		mode = 0
	} else if stat.Uid != RunnerUID || stat.Gid != RunnerGID {
		if err := os.Chown(dir, RunnerUID, RunnerGID); err != nil {
			return err
		}
	}
	if mode != 0 && info.Mode().Perm() != mode {
		return os.Chmod(dir, mode)
	}
	return nil
}
