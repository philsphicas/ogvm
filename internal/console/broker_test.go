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
	return qemuEnd, b.Attach(brokerEnd, log)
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

func TestSessionHoldsInput(t *testing.T) {
	b, path := listen(t)
	qemu, _ := guest(t, b, io.Discard)
	client := dial(t, path)
	waitClient(t, b)
	s, err := b.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Acquire(); err == nil {
		t.Fatal("a second session was granted")
	}
	readUntil(t, client, "provisioning is using the console")
	// The client's input is discarded; the session's reaches the guest.
	write(t, client, "client\r")
	if _, err := s.Write([]byte("session\r")); err != nil {
		t.Fatal(err)
	}
	if got := readUntil(t, qemu, "session\r"); strings.Contains(got, "client") {
		t.Fatalf("client input reached the guest: %q", got)
	}
	// Output reaches both.
	write(t, qemu, "prompt# ")
	readUntil(t, client, "prompt# ")
	if data, err := s.Read(3 * time.Second); err != nil || string(data) != "prompt# " {
		t.Fatalf("session read %q, %v", data, err)
	}
	s.Release()
	readUntil(t, client, "the console is yours")
	write(t, client, "after\r")
	readUntil(t, qemu, "after\r")
}

func TestSessionEndsWithTheGuest(t *testing.T) {
	b, _ := listen(t)
	qemu, done := guest(t, b, io.Discard)
	s, err := b.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	qemu.Close()
	<-done
	if _, err := s.Read(3 * time.Second); err != ErrGuestGone {
		t.Fatalf("got %v, want ErrGuestGone", err)
	}
	if _, err := s.Write([]byte("x")); err != ErrGuestGone {
		t.Fatalf("got %v, want ErrGuestGone", err)
	}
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

func TestListenSocketOwnership(t *testing.T) {
	_, path := listen(t)
	// A live listener's socket is never taken over.
	if err := New().Listen(path, 0o660); err == nil || !strings.Contains(err.Error(), "served by another process") {
		t.Fatalf("got %v", err)
	}
	// A stale socket is replaced.
	stale := filepath.Join(t.TempDir(), "stale.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	b := New()
	if err := b.Listen(stale, 0o660); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(stale)
	if err != nil || info.Mode().Perm() != 0o660 {
		t.Fatalf("socket %v, %v", info, err)
	}
	b.Close()
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatal("Close left the socket")
	}
	// Anything else is refused.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New().Listen(file, 0o660); err == nil {
		t.Fatal("a regular file was replaced")
	}
}

func TestSessionWriteFailsOnceReleased(t *testing.T) {
	b, _ := listen(t)
	guest(t, b, io.Discard)
	s, err := b.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	s.Release()
	if _, err := s.Write([]byte("late\r")); err == nil {
		t.Fatal("a released session wrote to the guest")
	}
}

func TestSessionKeepsOutputUntilRead(t *testing.T) {
	b, _ := listen(t)
	qemu, done := guest(t, b, io.Discard)
	s, err := b.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	// Many small reads, then the guest goes: all of it is still read.
	for range 2000 {
		write(t, qemu, "x")
	}
	write(t, qemu, "login: ")
	qemu.Close()
	<-done
	var got []byte
	for {
		data, err := s.Read(time.Second)
		if err == ErrGuestGone {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, data...)
	}
	if len(got) != 2000+len("login: ") || !strings.HasSuffix(string(got), "login: ") {
		t.Fatalf("read %d bytes", len(got))
	}
}

func TestSessionWithoutGuestSurvivesAttach(t *testing.T) {
	b, _ := listen(t)
	s, err := b.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	qemu, done := guest(t, b, io.Discard)
	qemu.Close()
	<-done
	s.Release()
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
	if _, err := b.Acquire(); err != nil {
		t.Fatal(err)
	}
	readUntil(t, client, "provisioning is using the console")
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

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestLogErrorsAreReported(t *testing.T) {
	b, _ := listen(t)
	reported := make(chan error, 1)
	b.LogError = func(err error) { reported <- err }
	qemu, _ := guest(t, b, failingWriter{})
	write(t, qemu, "boot")
	select {
	case err := <-reported:
		if !strings.Contains(err.Error(), "disk full") {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("not reported")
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
		s, err := b.Acquire()
		if err != nil {
			t.Fatal(err)
		}
		s.Release()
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
	if strings.Count(string(got), "is using the console") != 3 {
		t.Fatalf("notices lost: %q", got)
	}
}

func TestListenClaimsALongPath(t *testing.T) {
	// A socket path close to the limit works: nothing longer is bound.
	dir := t.TempDir()
	path := filepath.Join(dir, strings.Repeat("c", 107-len(dir)-1))
	b := New()
	if err := b.Listen(path+"x", 0o660); err == nil {
		t.Fatal("listened on a path clients cannot dial")
	}
	if err := b.Listen(path, 0o660); err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.Listen(filepath.Join(dir, "second.sock"), 0o660); err == nil {
		t.Fatal("listened twice")
	}
}

func TestAttachHeld(t *testing.T) {
	b, path := listen(t)
	client := dial(t, path)
	waitClient(t, b)
	qemu, brokerEnd := consolePair(t)
	_, s := b.AttachHeld(brokerEnd, io.Discard)
	readUntil(t, client, "provisioning is using the console")
	write(t, client, "client\r")
	if _, err := s.Write([]byte("session\r")); err != nil {
		t.Fatal(err)
	}
	if got := readUntil(t, qemu, "session\r"); strings.Contains(got, "client") {
		t.Fatalf("client input reached the guest: %q", got)
	}
	s.Release()
	write(t, client, "after\r")
	readUntil(t, qemu, "after\r")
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
	if _, err := b.deliver(nil, c, epoch-1, []byte("stale\r")); !errors.Is(err, errNotOwner) {
		t.Fatalf("input from an earlier epoch: %v", err)
	}
	if _, err := b.deliver(nil, &client{}, epoch, []byte("stranger\r")); !errors.Is(err, errNotOwner) {
		t.Fatalf("input from another client: %v", err)
	}
	if _, err := b.deliver(nil, c, epoch, []byte("fresh\r")); err != nil {
		t.Fatal(err)
	}
	if got := readUntil(t, qemu, "fresh\r"); got != "fresh\r" {
		t.Fatalf("the guest got %q", got)
	}
}
