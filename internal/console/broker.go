// Package console is the console broker, the single continuous reader of the
// VM's console, and the client that attaches to it.
//
// The broker's ownership and hand-off rules:
//
//   - The runner's broker is the only reader of QEMU's console. It connects
//     to each QEMU it starts while the guest is still paused, so it sees
//     every byte of every boot.
//   - It writes everything it reads to the current boot's serial log.
//   - First-boot provisioning takes the console exclusively (Acquire). While
//     it holds it, a client sees the output but its input is discarded.
//   - It serves one external client at a time on the console socket. Another
//     client is told the console is busy and is disconnected at once.
//   - A client stays attached across guest reboots and QEMU relaunches;
//     while no QEMU is running, its input is discarded.
//   - Input is delivered only to the owner it was typed for: input that a
//     client typed before provisioning took the console, or before a reboot,
//     is discarded, never delivered afterwards.
//   - A slow client never stalls the console: output it cannot take in time
//     is dropped. Notices about ownership are always delivered.
//   - The broker creates the console socket. At start it removes a stale
//     socket that nothing listens on (the connection is refused), never one
//     that a live listener owns.
package console

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Broker is the console broker.
type Broker struct {
	// LogError, if set, is called once per attachment when writing the
	// serial log fails.
	LogError func(error)

	mu       sync.Mutex
	guest    net.Conn
	client   *client
	session  *Session
	listener *net.UnixListener
	socket   os.FileInfo
	path     string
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

// maxSocketPath is the longest socket pathname Linux takes.
const maxSocketPath = 107

// Listen creates the console socket at path, with mode, and serves clients
// on it until Close. A broker listens once.
func (b *Broker) Listen(path string, mode os.FileMode) (err error) {
	if len(path) > maxSocketPath {
		return fmt.Errorf("the socket path %s is longer than %d bytes", path, maxSocketPath)
	}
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
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("%s exists and is not a socket", path)
		}
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			conn.Close()
			return fmt.Errorf("%s is served by another process", path)
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return fmt.Errorf("%s may be served by another process: %w", path, err)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	// Bind in a private directory beside path, set the mode, then link the
	// socket into place: nobody can connect before the mode applies, and
	// the link fails if another listener has claimed path meanwhile. The
	// staging name (DIR/.cXXXX/s) is no longer than a final name of eight
	// bytes or more, such as console.sock.
	private, err := privateDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer os.RemoveAll(private)
	staged := filepath.Join(private, "s")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: staged, Net: "unix"})
	if err != nil {
		return err
	}
	listener.SetUnlinkOnClose(false)
	if err := os.Chmod(staged, mode); err != nil {
		listener.Close()
		return err
	}
	// The socket's identity is that of the inode bound here.
	info, err := os.Lstat(staged)
	if err != nil {
		listener.Close()
		return err
	}
	if err := os.Link(staged, path); err != nil {
		listener.Close()
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		if current, err := os.Lstat(path); err == nil && os.SameFile(current, info) {
			os.Remove(path)
		}
		listener.Close()
		return errors.New("the console broker is closed")
	}
	b.listener, b.socket, b.path = listener, info, path
	go b.serve(listener)
	return nil
}

// privateDir creates a new directory, only for this user, in dir, with a
// short name.
func privateDir(dir string) (string, error) {
	for range 100 {
		path := filepath.Join(dir, fmt.Sprintf(".c%04x", rand.IntN(1<<16)))
		err := os.Mkdir(path, 0o700)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("cannot create a private directory in %s", dir)
}

// Close stops serving: it removes the console socket, if it is still the
// broker's, and disconnects the client.
func (b *Broker) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	if b.listener != nil {
		if info, err := os.Lstat(b.path); err == nil && os.SameFile(info, b.socket) {
			os.Remove(b.path)
		}
		b.listener.Close()
		b.listener = nil
	}
	if b.client != nil {
		b.client.close()
		b.client = nil
	}
}

func (b *Broker) serve(listener *net.UnixListener) {
	delay := 10 * time.Millisecond
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Such as EMFILE: try again later.
			time.Sleep(delay)
			delay = min(2*delay, time.Second)
			continue
		}
		delay = 10 * time.Millisecond
		b.admit(listener, conn)
	}
}

// admit makes conn, accepted by listener, the client, or turns it away if
// there is one or the broker has stopped serving.
func (b *Broker) admit(listener *net.UnixListener, conn net.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listener != listener {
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
	if b.session != nil {
		c.notify(provisioningNotice)
	}
	go b.write(c)
	go b.read(c)
}

const (
	provisioningNotice = "\r\n[ogvm] First-boot provisioning is using the console; your input is discarded until it finishes.\r\n"
	releasedNotice     = "\r\n[ogvm] First-boot provisioning finished; the console is yours.\r\n"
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
			_, _ = b.deliver(nil, c, epoch, buf[:n])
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

// deliver writes data to the guest if its owner still holds the console:
// session owner, or (with a nil owner) client c, if nothing changed since
// epoch.
func (b *Broker) deliver(owner *Session, c *client, epoch uint64, data []byte) (int, error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.mu.Lock()
	guest, current, attached, now := b.guest, b.session, b.client, b.epoch
	b.mu.Unlock()
	switch {
	case owner != nil && owner.isGone():
		return 0, ErrGuestGone
	case owner != nil && current != owner:
		return 0, errNotOwner
	case owner == nil && (current != nil || attached != c || now != epoch):
		return 0, errNotOwner
	case guest == nil:
		return 0, ErrGuestGone
	}
	guest.SetWriteDeadline(time.Now().Add(guestWriteTimeout))
	return guest.Write(data)
}

// Attach makes conn, a new QEMU's console, the guest console, and log the
// serial log, until conn ends. It returns a channel that closes then.
func (b *Broker) Attach(conn net.Conn, log io.Writer) <-chan struct{} {
	done, _ := b.attach(conn, log, false)
	return done
}

// AttachHeld is Attach and Acquire at once: no client input reaches the new
// guest before the session does.
func (b *Broker) AttachHeld(conn net.Conn, log io.Writer) (<-chan struct{}, *Session) {
	return b.attach(conn, log, true)
}

func (b *Broker) attach(conn net.Conn, log io.Writer, hold bool) (<-chan struct{}, *Session) {
	b.writeMu.Lock()
	b.mu.Lock()
	b.guest = conn
	b.epoch++
	// A session belongs to the guest it was taken for.
	if b.session != nil {
		b.session.detach()
	}
	var held *Session
	if hold {
		held = b.newSession()
	}
	b.mu.Unlock()
	b.writeMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		logFailed := false
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				data := append([]byte(nil), buf[:n]...)
				// This guest's output goes to its own log, even after a
				// replacement, and is logged outside the broker's lock.
				if log != nil && !logFailed {
					if written, err := log.Write(data); err != nil || written < len(data) {
						if err == nil {
							err = io.ErrShortWrite
						}
						logFailed = true
						if b.LogError != nil {
							b.LogError(fmt.Errorf("writing the serial log: %w", err))
						}
					}
				}
				b.mu.Lock()
				if b.guest == conn {
					if b.session != nil && !b.session.isGone() {
						b.session.feed(data)
					}
					if b.client != nil {
						b.client.send(data)
					}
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
			if b.session != nil {
				b.session.detach()
			}
		}
		b.mu.Unlock()
		b.writeMu.Unlock()
		conn.Close()
	}()
	return done, held
}

// Acquire gives the caller exclusive use of the console until it releases
// it. Only one session can exist at a time. Once Acquire returns, no client
// input reaches the guest.
func (b *Broker) Acquire() (*Session, error) {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session != nil {
		return nil, errors.New("the console is already held")
	}
	return b.newSession(), nil
}

// newSession makes a new session the console's owner. b.writeMu and b.mu
// are held.
func (b *Broker) newSession() *Session {
	s := &Session{b: b, gone: make(chan struct{}), signal: make(chan struct{}, 1)}
	if b.guest == nil {
		s.detach()
	}
	b.session = s
	b.epoch++
	if b.client != nil {
		b.client.notify(provisioningNotice)
	}
	return s
}

// ErrGuestGone means the guest's console closed: QEMU exited.
var ErrGuestGone = errors.New("the guest console closed")

// sessionBuffer bounds the output a session keeps unread; beyond it, the
// oldest half is dropped. A session looks for prompts at the end of the
// output, so only the newest output matters.
const sessionBuffer = 1 << 20

// Session is exclusive use of the console.
type Session struct {
	b        *Broker
	mu       sync.Mutex
	buf      []byte
	signal   chan struct{}
	gone     chan struct{}
	goneOnce sync.Once
}

// feed queues guest output.
func (s *Session) feed(data []byte) {
	s.mu.Lock()
	s.buf = append(s.buf, data...)
	if len(s.buf) > sessionBuffer {
		s.buf = append([]byte(nil), s.buf[len(s.buf)-sessionBuffer/2:]...)
	}
	s.mu.Unlock()
	select {
	case s.signal <- struct{}{}:
	default:
	}
}

func (s *Session) detach() { s.goneOnce.Do(func() { close(s.gone) }) }

func (s *Session) isGone() bool {
	select {
	case <-s.gone:
		return true
	default:
		return false
	}
}

func (s *Session) take() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	data := s.buf
	s.buf = nil
	return data
}

// Read returns the guest output received since the last Read, waiting at
// most timeout for some. It returns os.ErrDeadlineExceeded if there is
// none, and ErrGuestGone once the guest is gone and all output is read.
func (s *Session) Read(timeout time.Duration) ([]byte, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if data := s.take(); len(data) > 0 {
			return data, nil
		}
		select {
		case <-s.signal:
		case <-s.gone:
			if data := s.take(); len(data) > 0 {
				return data, nil
			}
			return nil, ErrGuestGone
		case <-timer.C:
			return nil, os.ErrDeadlineExceeded
		}
	}
}

// Write sends input to the guest. It fails once the session is released or
// the guest is gone, and returns how much was written.
func (s *Session) Write(data []byte) (int, error) {
	select {
	case <-s.gone:
		return 0, ErrGuestGone
	default:
	}
	return s.b.deliver(s, nil, 0, data)
}

// Release returns the console to clients.
func (s *Session) Release() {
	b := s.b
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session != s {
		return
	}
	b.session = nil
	b.epoch++
	if b.client != nil {
		b.client.notify(releasedNotice)
	}
}
