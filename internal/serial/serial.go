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
//   - Neither side stalls the other for long: output a client does not take
//     in time, and input the guest does not take in time, is dropped, as on
//     a serial line without flow control.
package serial

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/philsphicas/ogvm/internal/listener"
)

// Name is port n's name, port01 to port48.
func Name(n int) string { return fmt.Sprintf("port%02d", n) }

// Socket is the file name of port n's socket, in the consoles directory and,
// for QEMU's side, in the runtime directory.
func Socket(n int) string { return Name(n) + ".sock" }

// writeTimeout bounds a write to either side; the rest is dropped.
const writeTimeout = 5 * time.Second

// Ports are the serial ports' listeners. Set the callbacks before Listen.
type Ports struct {
	// Event, if set, is called (from any goroutine, never with a lock
	// held) with a message whenever a client connects or disconnects, or
	// a port cannot reach QEMU.
	Event func(msg string)
	// Change, if set, is called like Event after a client connects or
	// disconnects.
	Change func()

	ports []*port
}

type port struct {
	n     int
	ports *Ports
	l     *listener.Listener

	mu sync.Mutex
	// client is the connected client, if any.
	client net.Conn
	// guest is the connection to QEMU's side of the port, while there is
	// a client and a QEMU.
	guest net.Conn
	// qemu is the running QEMU's socket for the port, or empty.
	qemu   string
	closed bool
}

// Listen creates the sockets of ports 1 to count in dir, with mode, and
// serves them until Close. Ports listen once.
func (p *Ports) Listen(dir string, count int, mode os.FileMode) error {
	if p.ports != nil {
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
	p.ports = ports
	for _, port := range ports {
		go port.l.Serve(port.admit)
	}
	return nil
}

// Close stops serving: it removes the sockets, if they are still the
// ports', and disconnects every client.
func (p *Ports) Close() {
	for _, port := range p.ports {
		port.mu.Lock()
		port.closed = true
		port.l.Close()
		if port.client != nil {
			port.client.Close()
		}
		if port.guest != nil {
			port.guest.Close()
		}
		port.mu.Unlock()
	}
}

// Attach connects the ports to a new QEMU, whose port sockets are in rundir:
// each port with a client connects to its socket, which gives the guest
// carrier.
func (p *Ports) Attach(rundir string) {
	var events []string
	for _, port := range p.ports {
		port.mu.Lock()
		port.qemu = filepath.Join(rundir, Socket(port.n))
		if port.client != nil && port.guest == nil {
			if err := port.connect(); err != nil {
				events = append(events, err.Error())
			}
		}
		port.mu.Unlock()
	}
	p.event(events...)
}

// Detach disconnects the ports from QEMU, which has stopped. Clients stay
// connected, for the next QEMU.
func (p *Ports) Detach() {
	for _, port := range p.ports {
		port.mu.Lock()
		port.qemu = ""
		if port.guest != nil {
			port.guest.Close()
			port.guest = nil
		}
		port.mu.Unlock()
	}
}

// Connected lists the ports that have a client; none once closed.
func (p *Ports) Connected() []int {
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
		p.Event(msg)
	}
}

func (p *Ports) changed() {
	if p.Change != nil {
		p.Change()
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
	port.client = conn
	var failed error
	if port.qemu != "" {
		failed = port.connect()
	}
	port.mu.Unlock()
	port.ports.event(Name(port.n) + ": connected")
	if failed != nil {
		port.ports.event(failed.Error())
	}
	port.ports.changed()
	go port.fromClient(conn)
}

// connect connects to QEMU's side of the port, for the client. port.mu is
// held.
func (port *port) connect() error {
	guest, err := net.DialTimeout("unix", port.qemu, 3*time.Second)
	if err != nil {
		return fmt.Errorf("%s: cannot connect to QEMU, so the guest sees no carrier: %w", Name(port.n), err)
	}
	port.guest = guest
	go port.fromGuest(guest, port.client)
	return nil
}

// fromClient passes the client's input to the guest until the client
// disconnects, then unplugs the cable: carrier drops.
func (port *port) fromClient(client net.Conn) {
	buf := make([]byte, 4096)
	for {
		n, err := client.Read(buf)
		if n > 0 {
			port.mu.Lock()
			guest := port.guest
			port.mu.Unlock()
			if guest != nil {
				guest.SetWriteDeadline(time.Now().Add(writeTimeout))
				_, _ = guest.Write(buf[:n])
			}
		}
		if err != nil {
			break
		}
	}
	port.mu.Lock()
	if port.client == client {
		port.client = nil
		if port.guest != nil {
			port.guest.Close()
			port.guest = nil
		}
	}
	port.mu.Unlock()
	client.Close()
	port.ports.event(Name(port.n) + ": disconnected")
	port.ports.changed()
}

// fromGuest passes the guest's output to client until the connection to
// QEMU ends.
func (port *port) fromGuest(guest, client net.Conn) {
	buf := make([]byte, 4096)
	for {
		n, err := guest.Read(buf)
		if n > 0 {
			client.SetWriteDeadline(time.Now().Add(writeTimeout))
			if _, err := client.Write(buf[:n]); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
				// The client is gone: fromClient unplugs the cable.
				client.Close()
				break
			}
		}
		if err != nil {
			break
		}
	}
	port.mu.Lock()
	if port.guest == guest {
		port.guest = nil
	}
	port.mu.Unlock()
	guest.Close()
}
