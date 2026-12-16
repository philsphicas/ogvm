// Package tool runs the external programs ogvm uses to build and inspect
// disks, with bounded output.
package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// MaxOutput bounds a program's standard output.
const MaxOutput = 1024 * 1024

const maxError = 64 * 1024

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
	cancel   context.CancelFunc
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if remaining := b.limit - b.buf.Len(); len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.exceeded = true
		b.cancel()
		return remaining, fmt.Errorf("output exceeds %d bytes", b.limit)
	}
	return b.buf.Write(p)
}

// Run runs name with args and stdin and returns its standard output, of at
// most limit bytes. The program runs in its own process group, which is
// killed when ctx ends. If ogvm dies, the kernel kills the program itself
// (not any processes it started); the programs ogvm runs do their work in
// one process.
func Run(ctx context.Context, stdin io.Reader, limit int, name string, args ...string) ([]byte, error) {
	return RunIn(ctx, "", stdin, limit, name, args...)
}

// RunIn is Run with the working directory dir.
func RunIn(ctx context.Context, dir string, stdin io.Reader, limit int, name string, args ...string) ([]byte, error) {
	if limit <= 0 || limit > MaxOutput {
		limit = MaxOutput
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	cmd.Dir = dir
	// Untranslated, as callers match some of it.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = stdin
	stdout := &limitedBuffer{limit: limit, cancel: cancel}
	stderr := &limitedBuffer{limit: maxError, cancel: cancel}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	switch {
	case stdout.exceeded:
		return nil, fmt.Errorf("%s: output exceeded %d bytes", name, limit)
	case stderr.exceeded:
		return nil, fmt.Errorf("%s: error output exceeded %d bytes", name, maxError)
	case ctx.Err() != nil && err != nil:
		// ctx.Err, not a cause that may not wrap it.
		return nil, fmt.Errorf("%s: %w", name, ctx.Err())
	case err != nil:
		// Some programs, such as e2fsck, explain a failure on stdout.
		detail := strings.TrimSpace(stderr.buf.String())
		if detail == "" {
			out := stdout.buf.Bytes()
			detail = strings.TrimSpace(string(out[max(0, len(out)-maxError):]))
		}
		if detail == "" {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		return nil, fmt.Errorf("%s: %w: %s", name, err, detail)
	}
	return stdout.buf.Bytes(), nil
}

// Require checks that the named programs are on PATH.
func Require(names ...string) error {
	var missing []string
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return errors.New("required programs are missing from PATH: " + strings.Join(missing, ", "))
	}
	return nil
}
