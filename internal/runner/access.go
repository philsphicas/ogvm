package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/listener"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// Leave file descriptors for the console and serial ports even if clients
// keep their connections open. Each proxy holds two sockets.
const maxAccessClients = 64

// Tests must not open the host's HTTPS and SSH ports.
var listenAccess = func(port int) (net.Listener, error) {
	if _, err := os.Stat(config.ImageMarker); err != nil {
		return nil, fmt.Errorf("publishing ports requires the ogvm image: %w", err)
	}
	return net.Listen("tcp", ":"+strconv.Itoa(port))
}

func (m *machine) access() *vmdir.Access {
	a := &vmdir.Access{Via: m.accessPort, User: "root"}
	if p := m.vm.Provisioning; p.OptedOut || p.FactoryPassword || m.vm.FallbackToNew {
		a.InitialPassword = "default"
	}
	return a
}

// serveAccess listens for this boot only. If QEMU accepted the connections
// itself it would pass on the client's address, often 172.17.0.1, which is
// also the Opengear's own docker0. Coming from loopback instead, every
// connection appears to come from the private network.
func (r *runner) serveAccess(ctx context.Context, a *vmdir.Access, booting bool, call func(string, any) (json.RawMessage, error)) func() {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	clients := make(chan struct{}, maxAccessClients)
	warnFull := sync.OnceFunc(func() {
		r.logf("warning: refusing new HTTPS and SSH connections while all %d are in use", maxAccessClients)
	})
	serve := func(port int) int {
		l, err := listenAccess(port)
		if err != nil {
			r.logf("warning: cannot listen on container port %d: %v", port, err)
			return 0
		}
		addr, err := qemu.Forward(call, a.Via, port)
		if err != nil {
			l.Close()
			r.logf("warning: cannot forward container port %d: %v", port, err)
			return 0
		}
		context.AfterFunc(ctx, func() { l.Close() })
		wg.Go(func() {
			listener.Serve(l, func(c net.Conn) {
				select {
				case clients <- struct{}{}:
					wg.Go(func() {
						r.proxy(ctx, c, addr)
						<-clients
					})
				default:
					c.Close()
					warnFull()
				}
			})
		})
		return port
	}
	a.HTTPS, a.SSH = serve(443), serve(22)
	r.publish(func(s *vmdir.Status) { s.Access = a })
	if booting {
		r.logf("%s; allow time for the Opengear to boot", a)
	} else {
		r.logf("%s", a)
	}
	return func() {
		cancel()
		wg.Wait()
		r.publish(func(s *vmdir.Status) { s.Access = nil })
	}
}

func (r *runner) proxy(ctx context.Context, client net.Conn, addr string) {
	d := net.Dialer{Timeout: 3 * time.Second}
	guest, err := d.DialContext(ctx, "tcp4", addr)
	if err != nil {
		client.Close()
		if ctx.Err() == nil {
			r.logf("warning: connecting to QEMU for %s: %v", client.LocalAddr(), err)
		}
		return
	}
	closeBoth := func() { client.Close(); guest.Close() }
	defer closeBoth()
	stop := context.AfterFunc(ctx, closeBoth)
	defer stop()
	// A client that finished sending can still have a reply to read.
	relay := func(dst, src net.Conn) {
		if _, err := io.Copy(dst, src); err != nil {
			closeBoth()
			return
		}
		_ = dst.(*net.TCPConn).CloseWrite()
	}
	var wg sync.WaitGroup
	wg.Go(func() { relay(guest, client) })
	relay(client, guest)
	wg.Wait()
}
