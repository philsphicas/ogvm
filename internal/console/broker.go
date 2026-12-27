// Package console is the console broker, the single continuous reader of the
// VM's console, and the client that attaches to it.
//
// The broker's ownership and hand-off rules:
//
//   - The runner's broker is the only reader of QEMU's console. It connects
//     to each QEMU it starts while the guest is still paused, so it sees
//     every byte of every boot.
//   - It writes everything it reads to the current boot's serial log.
//   - While making a golden image or waiting for USB setup, a client
//     sees the output but its input is discarded.
//   - It serves one external client at a time on the console socket. Another
//     client is told the console is busy and is disconnected at once.
//   - A client stays attached across guest reboots and QEMU relaunches;
//     while no QEMU is running, its input is discarded.
//   - Input typed while held or before a reboot is never delivered later.
//   - A slow client never stalls the console: output it cannot take in time
//     is dropped. Notices about ownership are always delivered.
//   - The broker creates the console socket, by the rules of package
//     listener.
package console

import (
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/philsphicas/ogvm/internal/listener"
)

// Broker is the console broker.
type Broker struct {
	// HeldNotice and ReleasedNotice, if set before the broker is used,
	// replace the notices about first-boot setup.
	HeldNotice, ReleasedNotice string

	mu       sync.Mutex
	guest    net.Conn
	client   *client
	held     bool
	listener *listener.Listener
	// listening is set by the first Listen: a broker listens once.
	listening bool
	// closed is set by Close: a listener set up meanwhile is closed.
	closed bool
	// epoch changes whenever the console changes hands or guests; input
	// is delivered only within the epoch it was read in.
	epoch uint64
	// writeMu serializes writes to the guest with changes of owner.
	writeMu sync.Mutex
}

// New returns a broker that is not yet attached to a guest or listening.
func New() *Broker { return &Broker{} }

// clientBuffer bounds the output queued for a client, in reads.
const clientBuffer = 256

type client struct {
	conn net.Conn
	out  chan []byte
	// notices are ownership notices, which are never dropped: signal
	// tells the writer there are some.
	mu      sync.Mutex
	notices []string
	signal  chan struct{}
	done    chan struct{}
	once    sync.Once
}

// send queues output, dropping it if the client is not keeping up.
func (c *client) send(data []byte) {
	select {
	case c.out <- data:
	default:
	}
}

// notify queues a notice; it never blocks and never drops one.
func (c *client) notify(notice string) {
	c.mu.Lock()
	c.notices = append(c.notices, notice)
	c.mu.Unlock()
	select {
	case c.signal <- struct{}{}:
	default:
	}
}

// takeNotices returns the queued notices.
func (c *client) takeNotices() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	notices := strings.Join(c.notices, "")
	c.notices = nil
	return notices
}

func (c *client) close() {
	c.once.Do(func() {
		close(c.done)
		c.conn.Close()
	})
}

// Listen creates the console socket at path, with mode, and serves clients
// on it until Close. A broker listens once.
func (b *Broker) Listen(path string, mode os.FileMode) (err error) {
	b.mu.Lock()
	if b.listening {
		b.mu.Unlock()
		return errors.New("the console broker is already listening")
	}
	b.listening = true
	b.mu.Unlock()
	defer func() {
		if err != nil {
			b.mu.Lock()
			b.listening = false
			b.mu.Unlock()
		}
	}()
	l, err := listener.Listen(path, mode)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		l.Close()
		return errors.New("the console broker is closed")
	}
	b.listener = l
	go listener.Serve(l, func(conn net.Conn) { b.admit(l, conn) })
	return nil
}

// Close stops serving: it removes the console socket, if it is still the
// broker's, and disconnects the client.
func (b *Broker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.listener != nil {
		b.listener.Close()
		b.listener = nil
	}
	if b.client != nil {
		b.client.close()
		b.client = nil
	}
}

// admit makes conn, accepted by listener, the client, or turns it away if
// there is one or the broker has stopped serving.
func (b *Broker) admit(l *listener.Listener, conn net.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listener != l {
		conn.Close()
		return
	}
	if b.client != nil {
		conn.SetWriteDeadline(time.Now().Add(time.Second))
		io.WriteString(conn, "\r\n[ogvm] The console is in use by another client.\r\n")
		conn.Close()
		return
	}
	c := &client{conn: conn, out: make(chan []byte, clientBuffer), signal: make(chan struct{}, 1), done: make(chan struct{})}
	b.client = c
	if b.held {
		c.notify(b.heldNotice())
	}
	go b.write(c)
	go b.read(c)
}

const (
	provisioningNotice = "\r\n[ogvm] Waiting for USB setup; your input is discarded until it finishes.\r\n"
	releasedNotice     = "\r\n[ogvm] USB setup has ended; the console is yours. Press Enter for a login prompt.\r\n"
)

// write passes notices and output to client c. Output a client does not
// take in time is dropped; the client stays attached.
func (b *Broker) write(c *client) {
	for {
		if notices := c.takeNotices(); notices != "" {
			// A notice is written in full, however long it waits.
			for data := []byte(notices); len(data) > 0; {
				c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				n, err := c.conn.Write(data)
				data = data[n:]
				if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
					b.drop(c)
					return
				}
				select {
				case <-c.done:
					return
				default:
				}
			}
			continue
		}
		var data []byte
		select {
		case <-c.signal:
			continue
		case data = <-c.out:
		case <-c.done:
			return
		}
		c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.conn.Write(data); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			b.drop(c)
			return
		}
	}
}

// read passes client c's input to the guest.
func (b *Broker) read(c *client) {
	buf := make([]byte, 4096)
	for {
		n, err := c.conn.Read(buf)
		if n > 0 {
			b.mu.Lock()
			epoch := b.epoch
			b.mu.Unlock()
			// Input the guest does not take in time, or that is no
			// longer the client's to give, is dropped.
			_, _ = b.deliver(c, epoch, buf[:n])
		}
		if err != nil {
			b.drop(c)
			return
		}
	}
}

// drop disconnects client c. Its slot is free only once a write of its
// input to the guest has finished.
func (b *Broker) drop(c *client) {
	b.writeMu.Lock()
	b.mu.Lock()
	if b.client == c {
		b.client = nil
	}
	b.mu.Unlock()
	b.writeMu.Unlock()
	c.close()
}

// guestWriteTimeout bounds a write to the guest; QEMU stops reading when the
// guest's UART does not take input.
const guestWriteTimeout = 5 * time.Second

// errNotOwner means the input's owner no longer holds the console.
var errNotOwner = errors.New("the console has changed hands")

// deliver writes client input only if nothing changed since epoch.
func (b *Broker) deliver(c *client, epoch uint64, data []byte) (int, error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.mu.Lock()
	guest, held, attached, now := b.guest, b.held, b.client, b.epoch
	b.mu.Unlock()
	if held || guest == nil || attached != c || now != epoch {
		return 0, errNotOwner
	}
	guest.SetWriteDeadline(time.Now().Add(guestWriteTimeout))
	return guest.Write(data)
}

// Attach makes conn, a new QEMU's console, the guest console, and log the
// serial log, until conn ends. It returns a channel that closes then.
// With hold set, clients can only watch until Release.
func (b *Broker) Attach(conn net.Conn, log io.Writer, hold bool) <-chan struct{} {
	b.writeMu.Lock()
	b.mu.Lock()
	b.guest = conn
	b.epoch++
	b.held = hold
	if hold && b.client != nil {
		b.client.notify(b.heldNotice())
	}
	b.mu.Unlock()
	b.writeMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				data := append([]byte(nil), buf[:n]...)
				// This guest's output goes to its own log, even after a
				// replacement, and is logged outside the broker's lock.
				if log != nil {
					_, _ = log.Write(data)
				}
				b.mu.Lock()
				if b.guest == conn && b.client != nil {
					b.client.send(data)
				}
				b.mu.Unlock()
			}
			if err != nil {
				break
			}
		}
		b.writeMu.Lock()
		b.mu.Lock()
		if b.guest == conn {
			b.guest = nil
			b.epoch++
		}
		b.mu.Unlock()
		b.writeMu.Unlock()
		conn.Close()
	}()
	return done
}

func (b *Broker) heldNotice() string {
	if b.HeldNotice != "" {
		return b.HeldNotice
	}
	return provisioningNotice
}

// Release returns the console to clients.
func (b *Broker) Release() {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.held {
		return
	}
	b.held = false
	b.epoch++
	if b.client != nil {
		notice := releasedNotice
		if b.ReleasedNotice != "" {
			notice = b.ReleasedNotice
		}
		b.client.notify(notice)
	}
}
