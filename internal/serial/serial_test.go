package serial

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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

// closed checks that conn's peer closes it without sending anything. A
// peer that closes with input unread resets the connection.
func closed(t *testing.T, conn net.Conn) {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := conn.Read(make([]byte, 64))
	if n != 0 || err != io.EOF && !errors.Is(err, syscall.ECONNRESET) {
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
	if left, _ := filepath.Glob(filepath.Join(dir, "*.sock")); len(left) != 0 {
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
	if got, _ := p.Connected(); !slices.Equal(got, []int{2}) {
		t.Fatalf("connected %v", got)
	}
	// Unplugging the cable drops carrier.
	client.Close()
	closed(t, guest)
	q.noCarrier(t)
}

func TestInputSentJustBeforeUnpluggingArrives(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	client := dial(t, dir, 1)
	guest := q.carrier(t)
	write(t, client, "show version\r")
	client.Close()
	guest.SetReadDeadline(time.Now().Add(3 * time.Second))
	if got, err := io.ReadAll(guest); string(got) != "show version\r" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestClientBeforeQEMU(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	client := dial(t, dir, 1)
	// Input while no QEMU runs is discarded.
	write(t, client, "lost")
	deadline := time.Now().Add(3 * time.Second)
	for p.ports[0].discarded.Load() < int64(len("lost")) {
		if time.Now().After(deadline) {
			t.Fatal("the offline input was not discarded")
		}
		time.Sleep(time.Millisecond)
	}
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	guest := q.carrier(t)
	write(t, client, "kept")
	got := make([]byte, 64)
	guest.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := io.ReadAtLeast(guest, got, len("kept"))
	if err != nil || string(got[:n]) != "kept" {
		t.Fatalf("the guest got %q, %v", got[:n], err)
	}
	guest.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if n, _ := guest.Read(got); n != 0 {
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
	guest.Close()
	p.Detach()
	second := newQEMU(t, 1)
	p.Attach(second.rundir)
	guest = second.carrier(t)
	write(t, guest, "next boot")
	readUntil(t, client, "next boot")
}

func TestOneClientAtATime(t *testing.T) {
	events := make(chan string, 8)
	p := &Ports{Event: func(msg string) { events <- msg }}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	expect := func(want string) {
		t.Helper()
		select {
		case msg := <-events:
			if msg != want {
				t.Fatalf("got %q, want %q", msg, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no %q", want)
		}
	}
	first := dial(t, dir, 1)
	guest := q.carrier(t)
	expect("port01: connected")
	// The second is disconnected without a word, which would reach the
	// device at the other end of the first's cable.
	second := dial(t, dir, 1)
	closed(t, second)
	q.noCarrier(t)
	write(t, first, "still here")
	readUntil(t, guest, "still here")
	first.Close()
	closed(t, guest)
	expect("port01: disconnected")
	// The port is free again.
	dial(t, dir, 1)
	q.carrier(t)
	expect("port01: connected")
}

// unplugged waits until the port has no client.
func unplugged(t *testing.T, p *Ports) {
	t.Helper()
	// Unplugging may first spend up to drainTimeout flushing the guest.
	for range 300 {
		if connected, _ := p.Connected(); len(connected) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the port still has its client")
}

func TestStalledGuestNeitherBlocksNorDelaysUnplugging(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	client := dial(t, dir, 1)
	guest := q.carrier(t)
	// The guest takes no input: what does not fit is dropped, and the
	// client's writes go through.
	client.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Write(make([]byte, 8<<20)); err != nil {
		t.Fatalf("the client was held up: %v", err)
	}
	// Output still flows the other way.
	write(t, guest, "login: ")
	readUntil(t, client, "login: ")
	client.Close()
	unplugged(t, p)
	dial(t, dir, 1)
	q.carrier(t)
}

func TestStalledClientNeitherBlocksNorDelaysUnplugging(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	client := dial(t, dir, 1)
	guest := q.carrier(t)
	// The client reads nothing: the guest's output is dropped, not held.
	guest.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := guest.Write(make([]byte, 8<<20)); err != nil {
		t.Fatalf("the guest was held up: %v", err)
	}
	write(t, client, "typed")
	readUntil(t, guest, "typed")
	client.Close()
	closed(t, guest)
	unplugged(t, p)
}

func TestDetachWaitsForTheLastOutput(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	first := newQEMU(t, 1)
	p.Attach(first.rundir)
	client := dial(t, dir, 1)
	guest := first.carrier(t)
	detached := make(chan struct{})
	go func() {
		p.Detach()
		close(detached)
	}()
	// QEMU is still exiting: its output keeps coming until it closes.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-detached:
		t.Fatal("Detach returned before QEMU's output ended")
	default:
	}
	write(t, guest, "reboot: Restarting system\r\n")
	guest.Close()
	<-detached
	second := newQEMU(t, 1)
	p.Attach(second.rundir)
	write(t, second.carrier(t), "BIOS\r\n")
	readUntil(t, client, "reboot: Restarting system\r\nBIOS\r\n")
}

func TestCloseReadsQEMUsLastOutput(t *testing.T) {
	// Closed with QEMU still attached: its output is read to the end and
	// delivered.
	p := &Ports{}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	client := dial(t, dir, 1)
	guest := q.carrier(t)
	closing := make(chan struct{})
	go func() {
		p.Close()
		close(closing)
	}()
	time.Sleep(50 * time.Millisecond)
	write(t, guest, "power down\r\n")
	guest.Close()
	<-closing
	client.SetReadDeadline(time.Now().Add(3 * time.Second))
	if got, err := io.ReadAll(client); string(got) != "power down\r\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestCloseDeliversQueuedOutput(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	client := dial(t, dir, 1)
	guest := q.carrier(t)
	write(t, guest, "power down\r\n")
	guest.Close()
	p.Detach()
	p.Close()
	client.SetReadDeadline(time.Now().Add(3 * time.Second))
	if got, err := io.ReadAll(client); string(got) != "power down\r\n" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestQEMUSideKeepsReadingAfterAWriteFails(t *testing.T) {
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
		t.Cleanup(func() { c.Close() })
		return c
	}
	runner, qemu := conn(fds[0]), conn(fds[1])
	// QEMU stops taking input: the runner's write fails.
	if err := qemu.(*net.UnixConn).CloseRead(); err != nil {
		t.Fatal(err)
	}
	guest := newEnd(runner, false)
	guest.send([]byte("input"))
	<-guest.exited
	// Its last output can still be read.
	write(t, qemu, "last output")
	qemu.Close()
	runner.SetReadDeadline(time.Now().Add(3 * time.Second))
	if got, err := io.ReadAll(runner); string(got) != "last output" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestOutputStaysInOrderAcrossQEMURelaunch(t *testing.T) {
	p := &Ports{}
	dir := listen(t, p, 1)
	first := newQEMU(t, 1)
	p.Attach(first.rundir)
	client := dial(t, dir, 1)
	guest := first.carrier(t)
	write(t, guest, "shutting down\r\n")
	// QEMU exits; its last output is still delivered.
	guest.Close()
	p.Detach()
	second := newQEMU(t, 1)
	p.Attach(second.rundir)
	write(t, second.carrier(t), "booting\r\n")
	readUntil(t, client, "shutting down\r\nbooting\r\n")
}

func TestNoCallbackHoldsUpAPortOrFollowsClose(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	var events, changes atomic.Int32
	p := &Ports{
		// A log that blocks.
		Event:  func(string) { <-release; events.Add(1) },
		Change: func() { changes.Add(1) },
	}
	dir := listen(t, p, 1)
	// On failure too, before listen's cleanup closes the ports, which
	// waits for the notifier: cleanups run last first.
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	first := dial(t, dir, 1)
	guest := q.carrier(t)
	write(t, first, "typed")
	readUntil(t, guest, "typed")
	second := dial(t, dir, 1)
	closed(t, second)
	releaseOnce.Do(func() { close(release) })
	p.Close()
	e, c := events.Load(), changes.Load()
	time.Sleep(50 * time.Millisecond)
	// connected and disconnected; changes may be coalesced, never lost.
	if e != 2 || c < 1 || events.Load() != e || changes.Load() != c {
		t.Fatalf("%d events and %d changes at Close, %d and %d after", e, c, events.Load(), changes.Load())
	}
}

func TestChangesAreNeverLost(t *testing.T) {
	// The notifier is held up while more events are queued than fit; the
	// change queued after them still arrives.
	release := make(chan struct{})
	var releaseOnce sync.Once
	held := make(chan struct{}, 1)
	changed := make(chan struct{}, 1)
	p := &Ports{
		Event: func(string) {
			select {
			case held <- struct{}{}:
			default:
			}
			<-release
		},
		Change: func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		},
	}
	listen(t, p, 1)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	p.event("first")
	<-held
	for range maxNotices + 10 {
		p.event("more")
	}
	p.changed()
	releaseOnce.Do(func() { close(release) })
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the change was lost")
	}
}

func TestNoListeningAfterClose(t *testing.T) {
	p := &Ports{}
	p.Close()
	if err := p.Listen(t.TempDir(), 1, 0o660); err == nil {
		t.Fatal("listened after Close")
	}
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

// fastRetries makes retries to reach QEMU's side quick, for the test.
func fastRetries(t *testing.T) {
	first, most := retryFirst, retryMax
	retryFirst, retryMax = 10*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { retryFirst, retryMax = first, most })
}

// eventually waits for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

func TestAPortReachesQEMUThatComesLate(t *testing.T) {
	fastRetries(t)
	p := &Ports{}
	dir := listen(t, p, 1)
	// QEMU's socket is not there yet when the client connects.
	rundir := t.TempDir()
	p.Attach(rundir)
	client := dial(t, dir, 1)
	eventually(t, "not reported unreachable", func() bool { return slices.Equal(unreachable(p), []int{1}) })
	time.Sleep(50 * time.Millisecond)
	q := &fakeQEMU{rundir: rundir, conns: make(chan net.Conn, 8)}
	l, err := net.Listen("unix", filepath.Join(rundir, Socket(1)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		if conn, err := l.Accept(); err == nil {
			t.Cleanup(func() { conn.Close() })
			q.conns <- conn
		}
	}()
	// The same client reaches it, both ways, without reconnecting.
	guest := q.carrier(t)
	write(t, guest, "from the guest")
	readUntil(t, client, "from the guest")
	write(t, client, "to the guest")
	readUntil(t, guest, "to the guest")
	eventually(t, "still reported unreachable", func() bool { return len(unreachable(p)) == 0 })
}

func TestAPortReachesQEMUAgainAfterItClosesTheConnection(t *testing.T) {
	fastRetries(t)
	p := &Ports{}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	client := dial(t, dir, 1)
	guest := q.carrier(t)
	// QEMU drops the connection while it runs.
	guest.Close()
	guest = q.carrier(t)
	write(t, guest, "again")
	readUntil(t, client, "again")
}

func TestNoRetryReachesARetiredQEMU(t *testing.T) {
	fastRetries(t)
	p := &Ports{}
	dir := listen(t, p, 1)
	rundir := t.TempDir()
	p.Attach(rundir)
	dial(t, dir, 1)
	eventually(t, "not reported unreachable", func() bool { return slices.Equal(unreachable(p), []int{1}) })
	// That QEMU is gone; a socket appearing at its path is not to be
	// reached, nor reported as unreachable.
	p.Detach()
	if got := unreachable(p); len(got) != 0 {
		t.Fatalf("unreachable %v with no QEMU", got)
	}
	q := newQEMU(t)
	q.rundir = rundir
	l, err := net.Listen("unix", filepath.Join(rundir, Socket(1)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		if conn, err := l.Accept(); err == nil {
			t.Cleanup(func() { conn.Close() })
			q.conns <- conn
		}
	}()
	q.noCarrier(t)
}

func unreachable(p *Ports) []int {
	_, unreachable := p.Connected()
	return unreachable
}

func TestRetriesBackOffUpToTheirCap(t *testing.T) {
	fastRetries(t)
	retryFirst, retryMax = time.Hour, 4*time.Hour
	port := &port{n: 1, ports: &Ports{}, qemu: "/nonexistent"}
	client := &end{}
	var backoffs []time.Duration
	for range 4 {
		port.mu.Lock()
		port.retryLater(client)
		backoffs = append(backoffs, port.backoff)
		port.retry.Stop()
		port.retry = nil
		port.mu.Unlock()
	}
	if want := []time.Duration{2 * time.Hour, 4 * time.Hour, 4 * time.Hour, 4 * time.Hour}; !slices.Equal(backoffs, want) {
		t.Fatalf("backoffs %v, want %v", backoffs, want)
	}
	// A new QEMU or client starts again.
	port.mu.Lock()
	port.stopRetry()
	port.mu.Unlock()
	if port.backoff != 0 {
		t.Fatal("the backoff stayed")
	}
}

func TestABackoffStaysAcrossAShortLivedConnection(t *testing.T) {
	fastRetries(t)
	p := &Ports{}
	dir := listen(t, p, 1)
	q := newQEMU(t, 1)
	p.Attach(q.rundir)
	dial(t, dir, 1)
	q.carrier(t).Close()
	q.carrier(t)
	port := p.ports[0]
	port.mu.Lock()
	defer port.mu.Unlock()
	if port.backoff == 0 {
		t.Fatal("a reconnection reset the backoff")
	}
}

func TestARetryForARetiredQEMUNeverReachesTheNext(t *testing.T) {
	fastRetries(t)
	// The next QEMU's retry stays pending throughout.
	retryFirst, retryMax = time.Hour, time.Hour
	p := &Ports{}
	dir := listen(t, p, 1)
	rundir := t.TempDir()
	p.Attach(rundir)
	dial(t, dir, 1)
	eventually(t, "not reported unreachable", func() bool { return slices.Equal(unreachable(p), []int{1}) })
	port := p.ports[0]
	port.mu.Lock()
	client, retired := port.client, port.gen
	port.mu.Unlock()
	// The next QEMU, at the same path, which is not yet listening either.
	p.Detach()
	p.Attach(rundir)
	port.mu.Lock()
	next := port.retry
	port.mu.Unlock()
	if next == nil {
		t.Fatal("no retry for the next QEMU")
	}
	q := &fakeQEMU{rundir: rundir, conns: make(chan net.Conn, 8)}
	l, err := net.Listen("unix", filepath.Join(rundir, Socket(1)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		if conn, err := l.Accept(); err == nil {
			t.Cleanup(func() { conn.Close() })
			q.conns <- conn
		}
	}()
	// The retired QEMU's retry runs late.
	port.reconnect(client, retired)
	q.noCarrier(t)
	port.mu.Lock()
	defer port.mu.Unlock()
	if port.retry != next || port.guest != nil {
		t.Fatal("the retired QEMU's retry disturbed the next QEMU's")
	}
}

// lateQEMU starts listening on port 1's socket in rundir, as a QEMU that
// came late.
func lateQEMU(t *testing.T, rundir string) *fakeQEMU {
	t.Helper()
	q := &fakeQEMU{rundir: rundir, conns: make(chan net.Conn, 8)}
	l, err := net.Listen("unix", filepath.Join(rundir, Socket(1)))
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
	return q
}

func TestAClientFromBeforeAttachReachesQEMUThatComesLate(t *testing.T) {
	fastRetries(t)
	p := &Ports{}
	dir := listen(t, p, 1)
	// The client is there first; QEMU's socket is not, as the ports are
	// attached to it.
	client := dial(t, dir, 1)
	eventually(t, "no client", func() bool { connected, _ := p.Connected(); return len(connected) == 1 })
	rundir := t.TempDir()
	p.Attach(rundir)
	eventually(t, "not reported unreachable", func() bool { return slices.Equal(unreachable(p), []int{1}) })
	guest := lateQEMU(t, rundir).carrier(t)
	write(t, guest, "late")
	readUntil(t, client, "late")
}

func TestANewClientTakesOverAPendingRetry(t *testing.T) {
	fastRetries(t)
	p := &Ports{}
	dir := listen(t, p, 1)
	rundir := t.TempDir()
	p.Attach(rundir)
	first := dial(t, dir, 1)
	eventually(t, "not reported unreachable", func() bool { return slices.Equal(unreachable(p), []int{1}) })
	// The first client leaves with its retry pending; another plugs in.
	first.Close()
	unplugged(t, p)
	second := dial(t, dir, 1)
	eventually(t, "the second client not reported unreachable", func() bool { return slices.Equal(unreachable(p), []int{1}) })
	guest := lateQEMU(t, rundir).carrier(t)
	write(t, guest, "for the second")
	readUntil(t, second, "for the second")
}
