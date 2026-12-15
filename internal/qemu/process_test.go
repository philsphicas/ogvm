package qemu

import (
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
