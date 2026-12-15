package netwire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// EnvFD names the environment variable through which the privileged
// supervisor hands the runner its end of their connection.
const EnvFD = "_OGVM_LINKS_FD"

// request is the runner's one request: the VM's ports.
type request struct {
	Ports []string `json:"ports"`
	// Ignored maps other ports, whose interfaces are left alone, to why.
	Ignored map[string]string `json:"ignored,omitempty"`
	// Hello: the ports are only those the runner expects, sent before its
	// preparation; TUN says whether it, and so QEMU, can open
	// /dev/net/tun. The request proper follows.
	Hello bool `json:"hello,omitempty"`
	TUN   bool `json:"tun,omitempty"`
}

// message is what the supervisor sends: first the TAPs (or why there are
// none), then the ports' states whenever they change.
type message struct {
	// TAPs maps each port to its TAP's interface index.
	TAPs    TAPs   `json:"taps,omitempty"`
	Unwired string `json:"unwired,omitempty"`
	// Unprivileged: Unwired is for want of CAP_NET_ADMIN or /dev/net/tun.
	Unprivileged bool    `json:"unprivileged,omitempty"`
	States       []State `json:"states,omitempty"`
}

// maxMessage bounds a message.
const maxMessage = 64 * 1024

// Pair returns a connected pair of sockets: the supervisor's, and the
// runner's as a file for it to inherit.
func Pair() (*net.UnixConn, *os.File, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	ours := os.NewFile(uintptr(fds[0]), "links")
	defer ours.Close()
	conn, err := net.FileConn(ours)
	if err != nil {
		_ = unix.Close(fds[1])
		return nil, nil, err
	}
	return conn.(*net.UnixConn), os.NewFile(uintptr(fds[1]), "links"), nil
}

// Serve answers the runner on conn until ctx ends or the runner goes: it
// creates the requested ports' TAPs, owned by uid and gid, and wires them
// to the container's interfaces as they come and go. Without the
// privileges to create TAPs, it reports the interfaces only.
//
// It holds the network namespace's lock throughout, taking it as soon as it
// is free. After the runner's hello, while it prepares, the ports it
// expects are kept quiet already, once the lock is held, if they can be
// wired.
func Serve(ctx context.Context, conn *net.UnixConn, uid, gid int, logf func(string, ...any)) {
	defer func() { _ = conn.Close() }()
	var lockMu sync.Mutex
	var lock net.Listener
	gotLock := make(chan struct{})
	acquiring, stopAcquiring := context.WithCancel(ctx)
	acquired := make(chan struct{})
	go func() {
		defer close(acquired)
		for {
			if l, err := lockNamespace(); err == nil {
				lockMu.Lock()
				lock = l
				lockMu.Unlock()
				close(gotLock)
				return
			}
			select {
			case <-acquiring.Done():
				return
			case <-time.After(250 * time.Millisecond):
			}
		}
	}()
	// Released after the TAPs are removed.
	defer func() {
		stopAcquiring()
		<-acquired
		lockMu.Lock()
		defer lockMu.Unlock()
		if lock != nil {
			_ = lock.Close()
		}
	}()
	stopQuiet := func() {}
	defer func() { stopQuiet() }()
	buf := make([]byte, maxMessage)
	var req request
	for {
		n, err := conn.Read(buf)
		if err != nil {
			return
		}
		req = request{}
		if err := json.Unmarshal(buf[:n], &req); err != nil || CheckPorts(req.Ports) != nil || checkIgnored(req.Ports, req.Ignored) != nil {
			logf("warning: the runner sent an invalid link request")
			return
		}
		if !req.Hello {
			break
		}
		if req.TUN && !unprivileged() {
			stopQuiet()
			quiet, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			ports := req.Ports
			go func() {
				defer close(done)
				select {
				case <-gotLock:
					quiesce(quiet, ports)
				case <-quiet.Done():
				}
			}()
			stopQuiet = func() { cancel(); <-done }
		}
	}
	stopQuiet()
	// The runner asks once it holds its VM directory's lock. Another
	// supervisor that holds the namespace's, as for a second start of the
	// same directory that has since lost, may be about to go: wait a
	// little for it.
	select {
	case <-gotLock:
	case <-time.After(lockWait):
	case <-ctx.Done():
		return
	}
	stopAcquiring()
	<-acquired
	lockMu.Lock()
	locked := lock != nil
	lockMu.Unlock()
	var reply message
	var taps TAPs
	if !locked {
		reply = message{Unwired: "another ogvm run already wires this network namespace's links"}
	} else if created, err := CreateTAPs(req.Ports, uid, gid); err != nil {
		reply = message{Unwired: err.Error(), Unprivileged: unprivileged()}
	} else {
		taps = created
		defer RemoveTAPs(created)
		reply.TAPs = created
	}
	var mu sync.Mutex
	send := func(m message) error {
		data, err := json.Marshal(m)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		_, err = conn.Write(data)
		return err
	}
	if send(reply) != nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// The runner closing its end ends the service.
	go func() {
		for {
			if _, err := conn.Read(buf); err != nil {
				cancel()
				return
			}
		}
	}()
	New(req.Ports, req.Ignored, taps, logf).Run(ctx, func(states []State) {
		if send(message{States: states}) != nil {
			cancel()
		}
	})
}

// unprivileged reports whether this process lacks what creating TAPs
// takes: CAP_NET_ADMIN, and /dev/net/tun.
func unprivileged() bool {
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		return true
	}
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return true
	}
	return data[0].Effective&(1<<unix.CAP_NET_ADMIN) == 0
}

// lockWait is how long a supervisor whose runner asks for TAPs waits for
// the namespace's lock.
var lockWait = 5 * time.Second

// namespaceLock names the abstract socket that one supervisor in a network
// namespace holds: abstract sockets belong to their network namespace, and
// go when their holder does.
const namespaceLock = "@ogvm-netwire"

// lockNamespace takes the network namespace's wiring, which one supervisor
// at a time holds: another would replace its TAPs.
func lockNamespace() (net.Listener, error) {
	l, err := net.Listen("unix", namespaceLock)
	if errors.Is(err, unix.EADDRINUSE) {
		return nil, errors.New("another ogvm run already wires this network namespace's links")
	}
	return l, err
}

// Client is the runner's side: the TAPs, and the latest states.
type Client struct {
	// TAPs maps each port to its TAP's interface index, which QEMU opens
	// it by the name of; nil if there are none, and Unwired
	// says why: for want of privileges, if Unprivileged.
	TAPs         TAPs
	Unwired      string
	Unprivileged bool

	conn    *net.UnixConn
	stop    func()
	mu      sync.Mutex
	states  []State
	changed chan struct{}
	done    chan struct{}
}

// Take takes the connection the supervisor handed down, if any, so that
// no child inherits it. It returns nil, nil without a supervisor.
func Take() (*net.UnixConn, error) {
	value, ok := os.LookupEnv(EnvFD)
	if !ok {
		return nil, nil
	}
	_ = os.Unsetenv(EnvFD)
	fd, err := strconv.Atoi(value)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("invalid %s %q", EnvFD, value)
	}
	file := os.NewFile(uintptr(fd), "links")
	conn, err := net.FileConn(file)
	file.Close()
	if err != nil {
		return nil, fmt.Errorf("the supervisor's connection: %w", err)
	}
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("the supervisor's connection is not a Unix socket")
	}
	return uc, nil
}

// Hello tells the supervisor on conn, from Take, which ports the runner
// expects, before it prepares the VM, and whether it can open
// /dev/net/tun; the supervisor can then keep them quiet meanwhile.
func Hello(conn *net.UnixConn, ports []string, tun bool) error {
	data, err := json.Marshal(request{Ports: ports, Hello: true, TUN: tun})
	if err != nil {
		return err
	}
	_, err = conn.Write(data)
	return err
}

// Request asks the supervisor on conn, from Take, for ports' TAPs, and
// returns the client that follows their links. The interfaces named after
// the ignored ports are left alone, with a warning saying why. It takes
// over conn.
func Request(conn *net.UnixConn, ports []string, ignored map[string]string) (*Client, error) {
	return newClient(conn, ports, ignored)
}

func newClient(conn *net.UnixConn, ports []string, ignored map[string]string) (*Client, error) {
	data, err := json.Marshal(request{Ports: ports, Ignored: ignored})
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(data); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("asking the supervisor for TAPs: %w", err)
	}
	buf := make([]byte, maxMessage)
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	n, err := conn.Read(buf)
	_ = conn.SetReadDeadline(time.Time{})
	var reply message
	if err == nil {
		err = json.Unmarshal(buf[:n], &reply)
	}
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("the supervisor's TAPs: %w", err)
	}
	c := &Client{Unwired: reply.Unwired, Unprivileged: reply.Unprivileged, conn: conn, changed: make(chan struct{}, 1), done: make(chan struct{})}
	if reply.Unwired == "" {
		c.TAPs = reply.TAPs
		for _, p := range ports {
			if c.TAPs[p] <= 0 {
				_ = conn.Close()
				return nil, fmt.Errorf("the supervisor has no TAP for %s", p)
			}
		}
	}
	c.stop = func() { _ = conn.Close() }
	go c.read(buf)
	return c, nil
}

// Watch reports ports' interfaces without wiring them, for a runner
// without a supervisor; unwired says why they cannot be wired. Interfaces
// named after the ignored ports are reported as such.
func Watch(ports []string, ignored map[string]string, unwired string, logf func(string, ...any)) *Client {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{Unwired: unwired, stop: cancel, changed: make(chan struct{}, 1), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		New(ports, ignored, nil, logf).Run(ctx, c.update)
	}()
	return c
}

func (c *Client) update(states []State) {
	c.mu.Lock()
	c.states = states
	c.mu.Unlock()
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

func (c *Client) read(buf []byte) {
	defer close(c.done)
	for {
		n, err := c.conn.Read(buf)
		if err != nil {
			return
		}
		var m message
		if json.Unmarshal(buf[:n], &m) != nil || m.States == nil {
			continue
		}
		c.update(m.States)
	}
}

// States returns the latest states; nil before the first.
func (c *Client) States() []State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.states
}

// Changed signals new states.
func (c *Client) Changed() <-chan struct{} { return c.changed }

// Done closes when the states stop: the supervisor's connection ended.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close ends the connection, which ends the supervisor's service.
func (c *Client) Close() { c.stop(); <-c.done }
