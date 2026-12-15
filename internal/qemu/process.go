package qemu

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Child is a running child process: QEMU or swtpm.
type Child struct {
	Cmd  *exec.Cmd
	done chan struct{}
	err  error
	// graceful children (QEMU) are sent SIGTERM, so they flush the disk,
	// and killed only if they have not exited gracefulWait later.
	graceful bool
}

// Start starts cmd in its own process group, so that a terminal's Ctrl+C
// reaches only ogvm, which then stops its children in order. The child
// inherits the files in inherit (the VM directory's lock, so that the lock
// is held until every child exits). If ogvm dies, the kernel sends the
// child SIGTERM (graceful) or SIGKILL.
func Start(cmd *exec.Cmd, graceful bool, inherit ...*os.File) (*Child, error) {
	signal := syscall.SIGKILL
	if graceful {
		signal = syscall.SIGTERM
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: signal}
	// Stop stops children, in order; a context the command was made with
	// does not. A graceful child is at most sent SIGTERM; another is left
	// alone, and so is its exit status.
	if cmd.Cancel != nil {
		cmd.Cancel = nil
		if graceful {
			// os.ErrProcessDone after a successful signal: Wait then
			// reports the child's own exit status, not the context's error.
			cmd.Cancel = func() error {
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					return err
				}
				return os.ErrProcessDone
			}
		}
	}
	cmd.WaitDelay = 0
	cmd.ExtraFiles = inherit
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &Child{Cmd: cmd, done: make(chan struct{}), graceful: graceful}
	go func() { c.err = cmd.Wait(); close(c.done) }()
	return c, nil
}

// Done closes when the child has exited.
func (c *Child) Done() <-chan struct{} { return c.done }

// Err is the child's exit status, after Done.
func (c *Child) Err() error { return c.err }

// Exited reports whether the child has exited.
func (c *Child) Exited() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// gracefulWait bounds the wait for a graceful child after SIGTERM, so that
// a stop ends within a container runtime's grace period.
const gracefulWait = 6 * time.Second

// Stop stops children, in reverse order: graceful ones first, with SIGTERM,
// killing any still running gracefulWait later, then the others, killing
// any still running 2s after SIGTERM.
func Stop(children []*Child, log func(string)) {
	for _, graceful := range []bool{true, false} {
		for i := len(children) - 1; i >= 0; i-- {
			c := children[i]
			if c == nil || c.graceful != graceful || c.Exited() {
				continue
			}
			_ = c.Cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-c.done:
				continue
			case <-time.After(2 * time.Second):
			}
			if graceful {
				log(fmt.Sprintf("waiting for %s (PID %d) to exit", c.Cmd.Path, c.Cmd.Process.Pid))
				select {
				case <-c.done:
					continue
				case <-time.After(gracefulWait - 2*time.Second):
				}
				log(fmt.Sprintf("killing %s (PID %d)", c.Cmd.Path, c.Cmd.Process.Pid))
			}
			_ = c.Cmd.Process.Kill()
			<-c.done
		}
	}
}
