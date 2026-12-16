package runner

import (
	"bytes"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestProcessLogKeepsTheLatestWithinItsBound(t *testing.T) {
	path := t.TempDir() + "/x-qemu.log"
	p, err := startProcessLog(path, 1000, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	for i := range 50 {
		if _, err := p.w.Write([]byte(strings.Repeat(string(rune('a'+i%26)), 99) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.w.Write([]byte("the last line\n")); err != nil {
		t.Fatal(err)
	}
	p.Close(time.Second)
	<-p.written
	latest, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	older, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if len(latest) > 1000 || len(older) > 1000 {
		t.Fatalf("%d and %d bytes", len(latest), len(older))
	}
	if !bytes.HasPrefix(latest, []byte("[ogvm: this log reached its size limit and started again; the output before this was moved to x-qemu.log.1")) ||
		!bytes.HasSuffix(latest, []byte("the last line\n")) {
		t.Fatalf("latest %q", latest)
	}
}

func TestProcessLogNeverHoldsUpItsWriters(t *testing.T) {
	path := t.TempDir() + "/x-qemu.log"
	var failures atomic.Int32
	p, err := startProcessLog(path, maxProcessLog, func(error) { failures.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	// The log fails; the pipe, of 64 KiB, is still drained.
	if err := p.logFile.Close(); err != nil {
		t.Fatal(err)
	}
	for range 64 {
		if _, err := p.w.Write(make([]byte, 64*1024)); err != nil {
			t.Fatal(err)
		}
	}
	// A writer still holding the pipe does not hold up Close.
	held, err := syscall.Dup(int(p.w.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(held) }()
	start := time.Now()
	p.Close(100 * time.Millisecond)
	if time.Since(start) > time.Second {
		t.Fatalf("Close took %v", time.Since(start))
	}
	// Reported before Close returned.
	if failures.Load() != 1 {
		t.Fatalf("%d failures reported", failures.Load())
	}
}

func TestProcessLogCloseDoesNotWaitForAStuckLog(t *testing.T) {
	p, err := startProcessLog(t.TempDir()+"/x-qemu.log", maxProcessLog, func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	// The reader is stuck writing the log, as on a stalled disk.
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := p.w.Write([]byte("output\n")); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if p.Close(100 * time.Millisecond) {
		t.Fatal("a stuck log reported finished")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Close took %v", time.Since(start))
	}
}

func TestProcessLogDropsRatherThanHoldUpItsWriters(t *testing.T) {
	p, err := startProcessLog(t.TempDir()+"/x-qemu.log", maxProcessLog, func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	// The log is stuck; the children write far more than the pipe and the
	// queue hold.
	p.mu.Lock()
	wrote := make(chan error, 1)
	go func() {
		for range 256 {
			if _, err := p.w.Write(make([]byte, 32*1024)); err != nil {
				wrote <- err
				return
			}
		}
		wrote <- nil
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stuck log held up its writers")
	}
	// The last output is kept.
	if _, err := p.w.Write([]byte("the last line\n")); err != nil {
		t.Fatal(err)
	}
	p.mu.Unlock()
	if !p.Close(3 * time.Second) {
		t.Fatal("the log did not finish")
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("the last line\n[ogvm: ")) || !bytes.Contains(data, []byte("bytes of output were dropped")) {
		t.Fatalf("no last line, or no note of the dropped output, in %d bytes", len(data))
	}
}
