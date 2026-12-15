package serial

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeQEMU listens on a port's socket in a runtime directory, like QEMU's
// chardev for the port, and hands over each connection: the guest sees
// carrier while one is open.
type fakeQEMU struct {
	rundir string
	conns  chan net.Conn
}

func newQEMU(t *testing.T, ports ...int) *fakeQEMU {
	t.Helper()
	q := &fakeQEMU{rundir: t.TempDir(), conns: make(chan net.Conn, 8)}
	for _, n := range ports {
		l, err := net.Listen("unix", filepath.Join(q.rundir, Socket(n)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { conn.Close() })
				q.conns <- conn
			}
		}()
	}
	return q
}

// carrier waits for the port to connect to QEMU.
func (q *fakeQEMU) carrier(t *testing.T) net.Conn {
	t.Helper()
	select {
	case conn := <-q.conns:
		return conn
	case <-time.After(3 * time.Second):
		t.Fatal("no carrier")
		return nil
	}
}

// noCarrier checks that the port does not connect to QEMU.
func (q *fakeQEMU) noCarrier(t *testing.T) {
	t.Helper()
	select {
	case <-q.conns:
		t.Fatal("carrier without a client")
	case <-time.After(100 * time.Millisecond):
	}
}

func listen(t *testing.T, p *Ports, count int) string {
	t.Helper()
	dir := t.TempDir()
	if err := p.Listen(dir, count, 0o660); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return dir
}

func dial(t *testing.T, dir string, n int) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", filepath.Join(dir, Socket(n)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func readUntil(t *testing.T, conn net.Conn, want string) {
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
}

func write(t *testing.T, conn net.Conn, s string) {
	t.Helper()
	conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, s); err != nil {
		t.Fatal(err)
	}
}

// closed checks that conn's peer closes it without sending anything.
func closed(t *testing.T, conn net.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := conn.Read(make([]byte, 64))
	if n != 0 || err != io.EOF {
		t.Fatalf("read %d bytes, %v; want EOF", n, err)
	}
}

func TestSockets(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 16)
	for n := 1; n <= 16; n++ {
		info, err := os.Lstat(filepath.Join(dir, Socket(n)))
		if err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0o660 {
			t.Fatalf("port %d: %v, %v", n, info, err)
		}
	}
	if Socket(1) != "port01.sock" {
		t.Fatal(Socket(1))
	}
	p.Close()
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 0 {
		t.Fatalf("Close left %v", left)
	}
}

func TestListenFailureClosesEarlierPorts(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, Socket(2)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&Ports{}).Listen(dir, 2, 0o660); err == nil || !strings.Contains(err.Error(), "serial port 2") {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, Socket(1))); !os.IsNotExist(err) {
		t.Fatal("port 1's socket was left behind")
	}
}

func TestCarrierFollowsTheClient(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 2)
	q := newQEMU(t, 1, 2)
	p.Attach(q.rundir)
	// No cable, no carrier.
	q.noCarrier(t)
	client := dial(t, dir, 2)
	guest := q.carrier(t)
	write(t, guest, "login: ")
	readUntil(t, client, "login: ")
	write(t, client, "root\r")
	readUntil(t, guest, "root\r")
	if got := p.Connected(); !slices.Equal(got, []int{2}) {
		t.Fatalf("connected %v", got)
	}
	// Unplugging the cable drops carrier.
	client.Close()
	closed(t, guest)
	q.noCarrier(t)
}

func TestClientBeforeQEMU(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	client := dial(t, dir, 1)
	// Input while no QEMU runs is discarded.
	write(t, client, "lost")
	time.Sleep(50 * time.Millisecond)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	guest := q.carrier(t)
	write(t, client, "kept")
	readUntil(t, guest, "kept")
	guest.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if n, _ := guest.Read(make([]byte, 64)); n != 0 {
		t.Fatal("more input than expected")
	}
}

func TestCableStaysAcrossQEMURelaunch(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	first := newQEMU(t, 1)
	p.Attach(first.rundir)
	client := dial(t, dir, 1)
	guest := first.carrier(t)
	p.Detach()
	closed(t, guest)
	second := newQEMU(t, 1)
	p.Attach(second.rundir)
	guest = second.carrier(t)
	write(t, guest, "next boot")
	readUntil(t, client, "next boot")
}

func TestOneClientAtATime(t *testing.T) {
	var mu sync.Mutex
	var events []string
	p := &Ports{Event: func(msg string) {
		mu.Lock()
		events = append(events, msg)
		mu.Unlock()
	}}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	first := dial(t, dir, 1)
	guest := q.carrier(t)
	// The second is disconnected without a word, which would reach the
	// device at the other end of the first's cable.
	second := dial(t, dir, 1)
	closed(t, second)
	q.noCarrier(t)
	write(t, first, "still here")
	readUntil(t, guest, "still here")
	first.Close()
	closed(t, guest)
	// The port is free again.
	third := dial(t, dir, 1)
	q.carrier(t)
	third.Close()
	want := []string{"port01: connected", "port01: disconnected", "port01: connected", "port01: disconnected"}
	for range 300 {
		mu.Lock()
		got := slices.Clone(events)
		mu.Unlock()
		if len(got) >= len(want) {
			if !slices.Equal(got, want) {
				t.Fatalf("events %q", got)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("events missing")
}

func TestUnreachableQEMUIsReported(t *testing.T) {
	events := make(chan string, 4)
	p := &Ports{Event: func(msg string) { events <- msg }}
	dir := listen(t, p, 1)
	p.Attach(t.TempDir())
	dial(t, dir, 1)
	for _, want := range []string{"port01: connected", "port01: cannot connect to QEMU"} {
		select {
		case msg := <-events:
			if !strings.HasPrefix(msg, want) {
				t.Fatalf("got %q, want %q", msg, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no %q", want)
		}
	}
}
