package console

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// listen starts a broker on a socket in a temporary directory.
func listen(t *testing.T) (*Broker, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "console.sock")
	b := New()
	if err := b.Listen(path, 0o660); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	return b, path
}

// guest attaches a fake QEMU console to b and returns QEMU's end.
func guest(t *testing.T, b *Broker, log io.Writer) (net.Conn, <-chan struct{}) {
	t.Helper()
	qemuEnd, brokerEnd := consolePair(t)
	return qemuEnd, b.Attach(brokerEnd, log, false)
}

func heldGuest(t *testing.T, b *Broker, log io.Writer) net.Conn {
	t.Helper()
	qemuEnd, brokerEnd := consolePair(t)
	b.Attach(brokerEnd, log, true)
	return qemuEnd
}

// consolePair returns QEMU's and the broker's ends of a fake QEMU console.
func consolePair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "socketpair")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	qemuEnd, brokerEnd := conn(fds[0]), conn(fds[1])
	t.Cleanup(func() { qemuEnd.Close() })
	return qemuEnd, brokerEnd
}

func dial(t *testing.T, path string) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// readUntil reads from conn until the output contains want.
func readUntil(t *testing.T, conn net.Conn, want string) string {
	t.Helper()
	var got []byte
	buf := make([]byte, 4096)
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for !strings.Contains(string(got), want) {
		n, err := conn.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("reading %q: got %q: %v", want, got, err)
		}
	}
	return string(got)
}

func write(t *testing.T, conn net.Conn, s string) {
	t.Helper()
	conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, s); err != nil {
		t.Fatal(err)
	}
}

// waitClient waits until the broker has admitted a client.
func waitClient(t *testing.T, b *Broker) {
	t.Helper()
	for range 300 {
		b.mu.Lock()
		ok := b.client != nil
		b.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no client admitted")
}

func TestOutputReachesLogAndClient(t *testing.T) {
	b, path := listen(t)
	var log safeBuffer
	qemu, _ := guest(t, b, &log)
	client := dial(t, path)
	waitClient(t, b)
	write(t, qemu, "login: ")
	readUntil(t, client, "login: ")
	write(t, client, "root\r")
	readUntil(t, qemu, "root\r")
	if log.String() != "login: " {
		t.Fatalf("log %q", log.String())
	}
}

func TestOneClientAtATime(t *testing.T) {
	b, path := listen(t)
	guest(t, b, io.Discard)
	dial(t, path)
	waitClient(t, b)
	second := dial(t, path)
	readUntil(t, second, "in use by another client")
	second.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadAll(second); err != nil {
		t.Fatalf("the busy client was not disconnected: %v", err)
	}
}

func TestHeldInput(t *testing.T) {
	// A client from the last boot stays.
	b, path := listen(t)
	guest(t, b, io.Discard)
	client := dial(t, path)
	waitClient(t, b)
	qemu := heldGuest(t, b, io.Discard)
	readUntil(t, client, "Waiting for USB setup")
	b.mu.Lock()
	c, epoch := b.client, b.epoch
	b.mu.Unlock()
	if _, err := b.deliver(c, epoch, []byte("client\r")); !errors.Is(err, errNotOwner) {
		t.Fatalf("input during setup: %v", err)
	}
	write(t, qemu, "prompt# ")
	readUntil(t, client, "prompt# ")
	b.Release()
	readUntil(t, client, "the console is yours")
	write(t, client, "after\r")
	readUntil(t, qemu, "after\r")
}

func TestHeldNotices(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.sock")
	b := New()
	b.HeldNotice, b.ReleasedNotice = "[held]", "[released]"
	if err := b.Listen(path, 0o660); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	client := dial(t, path)
	waitClient(t, b)
	heldGuest(t, b, io.Discard)
	if got := readUntil(t, client, "[held]"); strings.Contains(got, "USB setup") {
		t.Fatalf("got %q", got)
	}
	b.Release()
	readUntil(t, client, "[released]")
}

func TestClientSurvivesQEMURelaunch(t *testing.T) {
	b, path := listen(t)
	first, done := guest(t, b, io.Discard)
	client := dial(t, path)
	waitClient(t, b)
	first.Close()
	<-done
	second, _ := guest(t, b, io.Discard)
	write(t, second, "next boot")
	readUntil(t, client, "next boot")
	write(t, client, "kept\r")
	readUntil(t, second, "kept\r")
}

func TestNoticeIsDeliveredToABusyClient(t *testing.T) {
	b, path := listen(t)
	guest(t, b, io.Discard)
	client := dial(t, path)
	waitClient(t, b)
	// Fill the client's queue without reading from it.
	b.mu.Lock()
	for range clientBuffer {
		b.client.send([]byte("x"))
	}
	b.mu.Unlock()
	heldGuest(t, b, io.Discard)
	readUntil(t, client, "Waiting for USB setup")
}

func TestReplacedGuestDoesNotWriteTheNewLog(t *testing.T) {
	b, _ := listen(t)
	var first, second safeBuffer
	old, oldDone := guest(t, b, &first)
	_, _ = guest(t, b, &second)
	write(t, old, "late output")
	old.Close()
	<-oldDone
	if strings.Contains(second.String(), "late") {
		t.Fatalf("the old guest's output reached the new log: %q", second.String())
	}
	if !strings.Contains(first.String(), "late output") {
		t.Fatalf("the old guest's own log lost its late output: %q", first.String())
	}
}

func TestRelayShowsTheBusyNotice(t *testing.T) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	broker := os.NewFile(uintptr(fds[0]), "broker")
	defer broker.Close()
	// The broker says the console is busy and hangs up, while the user is
	// already typing.
	if _, err := broker.WriteString("[ogvm] The console is in use by another client.\r\n"); err != nil {
		t.Fatal(err)
	}
	broker.Close()
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	defer inR.Close()
	defer outR.Close()
	if _, err := inW.WriteString("typing"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := relayConsole(ctx, int(inR.Fd()), int(outW.Fd()), fds[1], false); err != nil {
		t.Fatal(err)
	}
	outW.Close()
	got, _ := io.ReadAll(outR)
	if !strings.Contains(string(got), "in use by another client") {
		t.Fatalf("got %q", got)
	}
	inW.Close()
	_ = syscall.Close(fds[1])
}

func TestNoticesAreNeverDropped(t *testing.T) {
	b, path := listen(t)
	guest(t, b, io.Discard)
	client := dial(t, path)
	waitClient(t, b)
	for range 3 {
		heldGuest(t, b, io.Discard)
		b.Release()
	}
	// The stream is read as a whole: a notice can arrive in pieces.
	var got []byte
	buf := make([]byte, 4096)
	client.SetReadDeadline(time.Now().Add(3 * time.Second))
	for strings.Count(string(got), "the console is yours") < 3 {
		n, err := client.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("got %q: %v", got, err)
		}
	}
	if strings.Count(string(got), "Waiting for USB setup") != 3 {
		t.Fatalf("notices lost: %q", got)
	}
}

func TestListensOnce(t *testing.T) {
	b, path := listen(t)
	if err := b.Listen(path+"2", 0o660); err == nil {
		t.Fatal("listened twice")
	}
}

func TestDeliverChecksOwnership(t *testing.T) {
	b, path := listen(t)
	qemu, _ := guest(t, b, io.Discard)
	conn := dial(t, path)
	waitClient(t, b)
	write(t, qemu, "ready")
	readUntil(t, conn, "ready")
	b.mu.Lock()
	c, epoch := b.client, b.epoch
	b.mu.Unlock()
	if _, err := b.deliver(c, epoch-1, []byte("stale\r")); !errors.Is(err, errNotOwner) {
		t.Fatalf("input from an earlier epoch: %v", err)
	}
	if _, err := b.deliver(&client{}, epoch, []byte("stranger\r")); !errors.Is(err, errNotOwner) {
		t.Fatalf("input from another client: %v", err)
	}
	if _, err := b.deliver(c, epoch, []byte("fresh\r")); err != nil {
		t.Fatal(err)
	}
	if got := readUntil(t, qemu, "fresh\r"); got != "fresh\r" {
		t.Fatalf("the guest got %q", got)
	}
}
