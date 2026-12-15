// Package serial serves the Opengear's serial ports on Unix sockets,
// portNN.sock, one per port, beside the console socket.
//
// Each port is a jack: a client connecting to its socket plugs a cable in.
// The runner, not QEMU, owns the sockets, so a cable stays plugged in across
// guest reboots and QEMU relaunches. Behind each one, QEMU gives the port a
// socket of its own in the runtime directory; the port's UART asserts DCD,
// DSR and CTS while that socket is connected. A port connects to QEMU only
// while it has a client, so the guest sees carrier exactly while a cable is
// plugged in, as on hardware: carrier means "cable connected", not "device
// healthy".
//
//   - One client at a time. Another is disconnected at once, without a
//     message: anything written would reach the device at the other end of
//     a cable as input.
//   - While no QEMU is running, a client's input is discarded.
//   - If a port with a client cannot reach QEMU's side (its connection
//     fails, or QEMU closes it while it runs), the port tries again, backing
//     off, while that client stays and that QEMU runs; never once QEMU is
//     detached, so never to a retired guest.
//   - Neither side stalls the other: each side's reader never waits for the
//     other side's writes. Up to 1 MiB waits for a side that is not taking
//     data; beyond that it is dropped, as on a serial line without flow
//     control.
package serial

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/philsphicas/ogvm/internal/listener"
)

// Name is port n's name, port01 to port48.
func Name(n int) string { return fmt.Sprintf("port%02d", n) }

// Socket is the file name of port n's socket, in the consoles directory and,
// for QEMU's side, in the runtime directory.
func Socket(n int) string { return Name(n) + ".sock" }

// queueChunks bounds the data waiting for either side, in reads of up to
// 4 KiB.
const queueChunks = 256

// end is one side of a port's connection: the client, or QEMU. Its writer
// takes queued data, so that the other side's reader never waits for it.
type end struct {
	conn net.Conn
	out  chan []byte
	// client is true for a client, which is closed when a write fails, so
	// that its reader sees the end. QEMU's side only stops writing: its
	// reader still reads QEMU's last output.
	client bool
	// done stops the writer, discarding what is queued; flushing makes it
	// write what is queued, then stop.
	done, flushing      chan struct{}
	stopOnce, flushOnce sync.Once
	// exited closes when the writer stops, and read when the reader of
	// this side's connection does.
	exited, read chan struct{}
}

func newEnd(conn net.Conn, client bool) *end {
	e := &end{conn: conn, out: make(chan []byte, queueChunks), client: client,
		done: make(chan struct{}), flushing: make(chan struct{}), exited: make(chan struct{}), read: make(chan struct{})}
	go e.write()
	return e
}

// send queues data, dropping it if the side is not keeping up.
func (e *end) send(data []byte) {
	select {
	case e.out <- data:
	default:
	}
}

func (e *end) write() {
	defer close(e.exited)
	for {
		select {
		case <-e.done:
			return
		default:
		}
		select {
		case data := <-e.out:
			if !e.put(data) {
				return
			}
		case <-e.flushing:
			for {
				select {
				case data := <-e.out:
					if !e.put(data) {
						return
					}
				default:
					return
				}
			}
		case <-e.done:
			return
		}
	}
}

// put writes data, and reports whether the side is still there.
func (e *end) put(data []byte) bool {
	if _, err := e.conn.Write(data); err != nil {
		if e.client {
			e.conn.Close()
		}
		return false
	}
	return true
}

// stop stops writing, discarding what is queued.
func (e *end) stop() { e.stopOnce.Do(func() { close(e.done) }) }

// close closes the connection, discarding what is queued.
func (e *end) close() {
	e.stop()
	e.conn.Close()
}

// flush writes what is queued, until deadline at the latest, then closes
// the connection.
func (e *end) flush(deadline time.Time) {
	e.conn.SetWriteDeadline(deadline)
	e.flushOnce.Do(func() { close(e.flushing) })
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-e.exited:
	case <-timer.C:
	}
	e.close()
}

// drainTimeout bounds the wait for an exited QEMU's last output, and for
// clients to take what is queued for them when the ports close.
const drainTimeout = time.Second

// Ports are the serial ports' listeners. Set the callbacks before Listen.
// They are called from one goroutine, never with a lock held, and must not
// call Listen, Attach, Detach or Close, which may wait for them.
type Ports struct {
	// Event, if set, is called with a message whenever a client connects
	// or disconnects, or a port cannot reach QEMU, in order.
	Event func(msg string)
	// Change, if set, is called after clients connect or disconnect, or a
	// port reaches QEMU's side or loses it, so that the caller can look at
	// Connected and Unreachable. One call may stand for
	// several changes, and its order relative to Event's is unspecified,
	// but none is lost.
	Change func()

	// ports is set by Listen, under lifecycle and, for Connected, which
	// does not take lifecycle, under portsMu.
	ports   []*port
	portsMu sync.RWMutex
	// lifecycle serializes Listen, Attach, Detach and Close; closed is set
	// by Close.
	lifecycle sync.Mutex
	closed    bool
	// The callbacks are called by one goroutine, the notifier, so that a
	// slow one never holds up a port. Events wait in notices; changes are
	// a flag, changes, so none is lost.
	notices  chan func()
	changes  chan struct{}
	stop     chan struct{}
	stopOnce sync.Once
	notifier sync.WaitGroup
	// readers are the clients' readers, which Close waits for.
	readers sync.WaitGroup
}

// maxNotices bounds the callbacks waiting for the notifier; beyond it,
// they are dropped.
const maxNotices = 1024

type port struct {
	n     int
	ports *Ports
	l     *listener.Listener

	mu sync.Mutex
	// client is the connected client, if any.
	client *end
	// guest is the connection to QEMU's side of the port, while there is
	// a client and a QEMU.
	guest *end
	// qemu is the running QEMU's socket for the port, or empty.
	qemu string
	// gen counts attachments and detachments of QEMU: a retry to reach
	// QEMU's side is for the gen it was planned in only.
	gen uint64
	// retry is the planned retry, if any, and backoff the wait before the
	// next one.
	retry   *time.Timer
	backoff time.Duration
	closed  bool
	// discarded counts the input discarded for want of a QEMU.
	discarded atomic.Int64
}

// Listen creates the sockets of ports 1 to count in dir, with mode, and
// serves them until Close. Ports listen once.
func (p *Ports) Listen(dir string, count int, mode os.FileMode) error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	switch {
	case p.closed:
		return errors.New("the serial ports are closed")
	case p.ports != nil:
		return errors.New("the serial ports are already listening")
	}
	ports := make([]*port, 0, count)
	for n := 1; n <= count; n++ {
		l, err := listener.Listen(filepath.Join(dir, Socket(n)), mode)
		if err != nil {
			for _, port := range ports {
				port.l.Close()
			}
			return fmt.Errorf("serial port %d: %w", n, err)
		}
		ports = append(ports, &port{n: n, ports: p, l: l})
	}
	p.portsMu.Lock()
	p.ports = ports
	p.portsMu.Unlock()
	p.notices, p.changes, p.stop = make(chan func(), maxNotices), make(chan struct{}, 1), make(chan struct{})
	p.notifier.Go(p.notify)
	for _, port := range ports {
		go port.l.Serve(port.admit)
	}
	return nil
}

// notify calls the queued callbacks until Close, then those still queued.
func (p *Ports) notify() {
	for {
		select {
		case f := <-p.notices:
			f()
		case <-p.changes:
			p.Change()
		case <-p.stop:
			for {
				select {
				case f := <-p.notices:
					f()
				case <-p.changes:
					p.Change()
				default:
					return
				}
			}
		}
	}
}

// queue queues a callback for the notifier, never waiting.
func (p *Ports) queue(f func()) {
	select {
	case p.notices <- f:
	default:
	}
}

// Close stops serving: it removes the sockets, if they are still the
// ports', detaches QEMU as Detach does, and disconnects every client once it
// has taken what is queued for it, or after drainTimeout. No callback is
// called once Close returns.
func (p *Ports) Close() {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	p.closed = true
	for _, port := range p.ports {
		port.mu.Lock()
		port.closed = true
		port.stopRetry()
		port.l.Close()
		port.mu.Unlock()
	}
	p.detach()
	var clients []*end
	for _, port := range p.ports {
		port.mu.Lock()
		if port.client != nil {
			clients = append(clients, port.client)
		}
		port.mu.Unlock()
	}
	deadline := time.Now().Add(drainTimeout)
	var wg sync.WaitGroup
	for _, client := range clients {
		wg.Go(func() { client.flush(deadline) })
	}
	wg.Wait()
	if p.stop != nil {
		p.readers.Wait()
		p.stopOnce.Do(func() { close(p.stop) })
		p.notifier.Wait()
	}
}

// Attach connects the ports to a new QEMU, whose port sockets are in rundir:
// each port with a client connects to its socket, which gives the guest
// carrier.
func (p *Ports) Attach(rundir string) {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	for _, port := range p.ports {
		port.mu.Lock()
		port.qemu = filepath.Join(rundir, Socket(port.n))
		port.gen++
		port.stopRetry()
		if port.client != nil && port.guest == nil {
			if err := port.connect(); err != nil {
				p.event(err.Error())
				port.retryLater(port.client)
			}
		}
		port.mu.Unlock()
	}
	p.changed()
}

// Detach disconnects the ports from QEMU, which has exited: input is no
// longer sent to it, and its last output is read to the end (for at most
// drainTimeout) before Detach returns, so it reaches clients before the
// next QEMU's. Clients stay connected, for the next QEMU.
func (p *Ports) Detach() {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	p.detach()
	p.changed()
}

func (p *Ports) detach() {
	var guests []*end
	for _, port := range p.ports {
		port.mu.Lock()
		port.qemu = ""
		port.gen++
		port.stopRetry()
		if port.guest != nil {
			port.guest.stop()
			guests = append(guests, port.guest)
			port.guest = nil
		}
		port.mu.Unlock()
	}
	timer := time.NewTimer(drainTimeout)
	defer timer.Stop()
	expired := false
	for _, guest := range guests {
		if !expired {
			select {
			case <-guest.read:
				continue
			case <-timer.C:
				expired = true
			}
		}
		guest.close()
		<-guest.read
	}
}

// Unreachable lists the ports that have a client but, while a QEMU is
// attached, no connection to its side: the guest sees no carrier on them,
// and they are retrying. None once closed.
func (p *Ports) Unreachable() []int {
	p.portsMu.RLock()
	defer p.portsMu.RUnlock()
	var unreachable []int
	for _, port := range p.ports {
		port.mu.Lock()
		if port.client != nil && port.qemu != "" && port.guest == nil && !port.closed {
			unreachable = append(unreachable, port.n)
		}
		port.mu.Unlock()
	}
	return unreachable
}

// Connected lists the ports that have a client; none once closed.
func (p *Ports) Connected() []int {
	p.portsMu.RLock()
	defer p.portsMu.RUnlock()
	var connected []int
	for _, port := range p.ports {
		port.mu.Lock()
		if port.client != nil && !port.closed {
			connected = append(connected, port.n)
		}
		port.mu.Unlock()
	}
	return connected
}

func (p *Ports) event(msgs ...string) {
	if p.Event == nil {
		return
	}
	for _, msg := range msgs {
		p.queue(func() { p.Event(msg) })
	}
}

func (p *Ports) changed() {
	if p.Change != nil {
		select {
		case p.changes <- struct{}{}:
		default:
		}
	}
}

// admit makes conn the port's client, or disconnects it if there is one.
func (port *port) admit(conn net.Conn) {
	port.mu.Lock()
	if port.client != nil || port.closed {
		port.mu.Unlock()
		conn.Close()
		return
	}
	client := newEnd(conn, true)
	port.client = client
	var failed error
	if port.qemu != "" {
		failed = port.connect()
	}
	// Under the lock: before Close can see the port closed and wait, and
	// in order with the previous client's notices.
	port.ports.readers.Add(1)
	port.ports.event(Name(port.n) + ": connected")
	if failed != nil {
		port.ports.event(failed.Error())
		port.retryLater(client)
	}
	port.ports.changed()
	port.mu.Unlock()
	go port.fromClient(client)
}

// connect connects to QEMU's side of the port, for the client. port.mu is
// held.
func (port *port) connect() error {
	conn, err := net.DialTimeout("unix", port.qemu, 3*time.Second)
	if err != nil {
		return fmt.Errorf("%s: cannot connect to QEMU, so the guest sees no carrier: %w", Name(port.n), err)
	}
	port.guest = newEnd(conn, false)
	go port.fromGuest(port.guest, port.client)
	return nil
}

// fromClient passes the client's input to the guest until the client
// disconnects, then unplugs the cable: carrier drops.
func (port *port) fromClient(client *end) {
	defer port.ports.readers.Done()
	defer close(client.read)
	buf := make([]byte, 4096)
	for {
		n, err := client.conn.Read(buf)
		if n > 0 {
			port.mu.Lock()
			guest := port.guest
			port.mu.Unlock()
			if guest != nil {
				guest.send(append([]byte(nil), buf[:n]...))
			} else {
				port.discarded.Add(int64(n))
			}
		}
		if err != nil {
			break
		}
	}
	client.close()
	// What the client sent before unplugging still reaches the guest, as
	// on a line, for at most drainTimeout; the port stays taken meanwhile.
	port.mu.Lock()
	guest := port.guest
	port.mu.Unlock()
	if guest != nil {
		guest.flush(time.Now().Add(drainTimeout))
	}
	port.mu.Lock()
	if port.client == client {
		port.client = nil
		port.stopRetry()
		if port.guest != nil {
			port.guest.close()
			port.guest = nil
		}
	}
	// Under the lock, before the next client's notices.
	port.ports.event(Name(port.n) + ": disconnected")
	port.ports.changed()
	port.mu.Unlock()
}

// fromGuest passes the guest's output to client until the connection to
// QEMU ends. Every QEMU's output for a client goes through its one writer,
// in order.
func (port *port) fromGuest(guest, client *end) {
	defer close(guest.read)
	buf := make([]byte, 4096)
	for {
		n, err := guest.conn.Read(buf)
		if n > 0 {
			client.send(append([]byte(nil), buf[:n]...))
		}
		if err != nil {
			break
		}
	}
	port.mu.Lock()
	if port.guest == guest {
		// QEMU closed it, or exited: try again while this client stays
		// and this QEMU is attached.
		port.guest = nil
		port.retryLater(client)
		port.ports.changed()
	}
	port.mu.Unlock()
	guest.close()
}

// Retries to reach QEMU's side wait retryFirst, then twice as long each
// time, up to retryMax.
var retryFirst, retryMax = 100 * time.Millisecond, 5 * time.Second

// retryLater plans a retry to reach QEMU's side for client, in this gen,
// unless one is planned. port.mu is held.
func (port *port) retryLater(client *end) {
	if port.retry != nil || port.closed || port.qemu == "" {
		return
	}
	wait := max(port.backoff, retryFirst)
	port.backoff = min(2*wait, retryMax)
	gen := port.gen
	port.retry = time.AfterFunc(wait, func() { port.reconnect(client, gen) })
}

// reconnect tries to reach QEMU's side for client, if it is still the
// port's client and QEMU is still the one of gen.
func (port *port) reconnect(client *end, gen uint64) {
	port.mu.Lock()
	defer port.mu.Unlock()
	if port.gen != gen || port.closed || port.client != client || port.qemu == "" || port.guest != nil {
		return
	}
	port.retry = nil
	if port.connect() != nil {
		port.retryLater(client)
		return
	}
	port.backoff = 0
	port.ports.event(Name(port.n) + ": reached QEMU, so the guest sees carrier")
	port.ports.changed()
}

// stopRetry cancels a planned retry. port.mu is held.
func (port *port) stopRetry() {
	if port.retry != nil {
		port.retry.Stop()
		port.retry = nil
	}
	port.backoff = 0
}
