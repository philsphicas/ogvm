package qemu

import (
	"bufio"
	"context"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestStartGraceful(t *testing.T) {
	c, err := Start(exec.Command("sleep", "10"), true)
	if err != nil {
		t.Fatal(err)
	}
	Stop([]*Child{c}, func(msg string) { t.Log(msg) })
	if status := c.Cmd.ProcessState.Sys().(syscall.WaitStatus); !c.Exited() || !status.Signaled() || status.Signal() != syscall.SIGTERM {
		t.Fatalf("Stop left %v", c.Cmd.ProcessState)
	}
	// A command with a context gets SIGTERM, never SIGKILL, when it ends.
	ctx, cancel := context.WithCancel(context.Background())
	c, err = Start(exec.CommandContext(ctx, "sleep", "10"), true)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not stopped")
	}
	status := c.Cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !status.Signaled() || status.Signal() != syscall.SIGTERM {
		t.Fatalf("stopped with %v", c.Cmd.ProcessState)
	}
}

func TestCancelledGracefulChildKeepsItsExitStatus(t *testing.T) {
	// A child that exits cleanly on SIGTERM reports success.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", "trap 'exit 0' TERM; echo ready; while :; do sleep 0.05; done")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	c, err := Start(cmd, true)
	if err != nil {
		t.Fatal(err)
	}
	defer Stop([]*Child{c}, func(msg string) { t.Log(msg) })
	// Cancel only once the trap is set.
	ready := make(chan error, 1)
	go func() {
		_, err := bufio.NewReader(stdout).ReadString('\n')
		ready <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the child never became ready")
	}
	cancel()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("not stopped")
	}
	if err := c.Err(); err != nil {
		t.Fatalf("a clean exit reported %v", err)
	}
}
