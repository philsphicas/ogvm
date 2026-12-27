package firmware_test

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/vmdir"
)

func publish(args []string) []string {
	return append(args, "--network", "bridge", "-p", "127.0.0.1::443", "-p", "127.0.0.1::22")
}

func probe(address string) (net.Conn, string, error) {
	c, err := net.DialTimeout("tcp4", address, time.Second)
	if err != nil {
		return nil, "", err
	}
	c.SetDeadline(time.Now().Add(2 * time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	return c, line, err
}

// Docker can accept a TCP connection with no listener behind it. Check
// LISTEN (0A) in the container's own IPv4 and IPv6 socket tables.
var listening = regexp.MustCompile(`(?m)^\s*\d+:\s+\S+:(01BB|0016)\s+\S+\s+0A\s`)

func (g guest) checkClosed(t *testing.T, until func(*vmdir.Status) bool, published ...string) {
	t.Helper()
	pid := docker(t, "inspect", "-f", "{{.State.Pid}}", g.id)
	tables, err := os.OpenRoot("/proc/" + pid + "/net")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := tables.Close(); err != nil {
			t.Error(err)
		}
	}()
	checked := false
	for end := time.Now().Add(guestTimeout); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		// Watch from container startup, even before the first status file.
		// Read status immediately after the sockets: the runner publishes
		// provisioning complete before opening either listener.
		tcp, err4 := tables.ReadFile("tcp")
		tcp6, err6 := tables.ReadFile("tcp6")
		s, raw, err := vmdir.ReadStatusData(g.data)
		if err != nil && (checked || until == nil || !errors.Is(err, os.ErrNotExist)) {
			t.Fatal(err)
		}
		running := s != nil && s.State == vmdir.StateRunning
		stopped := s != nil && s.State == vmdir.StateStopped
		done := until != nil && (running || stopped) && until(s)
		// A stopped golden maker can lose its /proc entries during a read,
		// but any listener or access field we did observe is still a failure.
		if (stopped || !done) && (bytes.Contains(raw, []byte(`"access":`)) || listening.Match(tcp) || listening.Match(tcp6)) {
			t.Fatalf("unexpected access or listener: %s\n%s%s", raw, tcp, tcp6)
		}
		if stopped && errors.Is(err4, os.ErrNotExist) {
			err4 = nil
		}
		if err4 != nil || (err6 != nil && !errors.Is(err6, os.ErrNotExist)) {
			t.Fatalf("reading TCP listeners: %v, %v", err4, err6)
		}
		if s != nil && (s.State == vmdir.StateFailed || s.ProvisioningState == vmdir.ProvisioningFailed || (stopped && !done)) {
			t.Fatalf("guest failed or stopped unexpectedly: %s", raw)
		}
		if until == nil {
			return
		}
		for _, address := range published {
			if done {
				break
			}
			c, line, _ := probe(address)
			if c != nil {
				c.Close()
			}
			if line != "" {
				// Setup may have finished while this probe was in flight.
				after, err := vmdir.ReadStatus(g.data)
				if err != nil || after.State != vmdir.StateRunning || !until(after) {
					t.Fatalf("unexpected reply from %s: %q (status: %+v, %v)", address, line, after, err)
				}
				done = true
			}
		}
		if done {
			if !checked {
				t.Fatal("missed the interval with both ports closed")
			}
			return
		}
		checked = checked || running
	}
	t.Fatal("timed out watching closed ports")
}

func (g guest) waitForSetup(t *testing.T, via string) {
	t.Helper()
	g.checkClosed(t, func(s *vmdir.Status) bool {
		if s.ProvisioningState == vmdir.ProvisioningComplete {
			return true
		}
		p := port(s, via)
		if s.ProvisioningState != vmdir.ProvisioningInProgress || !p.Held || p.Carrier {
			t.Fatalf("private link not held during provisioning: %+v", s)
		}
		return false
	}, docker(t, "port", g.id, "443/tcp"), docker(t, "port", g.id, "22/tcp"))
}

// Check the actual socket endpoints and DHCP options reported by the guest,
// not just the fact that Docker or ogvm accepted a connection.
func answer(t *testing.T, address, want string) net.Conn {
	t.Helper()
	var err error
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		var c net.Conn
		var line string
		c, line, err = probe(address)
		if c == nil {
			continue
		}
		if err == nil && line == want {
			return c
		}
		c.Close()
		if line != "" {
			t.Fatalf("%s: got %q, want %q", address, line, want)
		}
	}
	t.Fatalf("waiting for a guest reply on %s: %v", address, err)
	return nil
}

func roundTrip(t *testing.T, c net.Conn) {
	t.Helper()
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	data := make([]byte, 1<<20)
	rand.Read(data)
	sent := make(chan error, 1)
	go func() {
		_, err := c.Write(data)
		if err == nil {
			err = c.(*net.TCPConn).CloseWrite()
		}
		sent <- err
	}()
	got, err := io.ReadAll(io.LimitReader(c, int64(len(data)+1)))
	if writeErr := <-sent; writeErr != nil || err != nil || !bytes.Equal(got, data) {
		t.Fatalf("echo: got %d of %d bytes, write: %v, read: %v", len(got), len(data), writeErr, err)
	}
}

func (g guest) checkAccess(t *testing.T, previous, state, via, initial string) *vmdir.Status {
	t.Helper()
	g.wait(t, previous, "forwarding", func(s *vmdir.Status) bool {
		if state == vmdir.ProvisioningOptedOut && (s.ProvisioningState != state || !port(s, via).Carrier) {
			t.Fatalf("a VM without settings did not start with the private link up: %+v", s)
		}
		return s.Access != nil
	})
	s, raw, err := vmdir.ReadStatusData(g.data)
	if err != nil {
		t.Fatal(err)
	}
	want := vmdir.Access{Via: via, HTTPS: 443, SSH: 22, User: "root", InitialPassword: initial}
	p := port(s, via)
	if s.ProvisioningState != state || s.Access == nil || *s.Access != want || !p.Carrier || p.Held ||
		bytes.Contains(raw, []byte(`"initial_password":`)) != (initial != "") {
		t.Fatalf("want %s and %+v; got %s", state, want, raw)
	}
	for _, service := range []string{"443", "22"} {
		address := docker(t, "port", g.id, service+"/tcp")
		line := fmt.Sprintf("fixture 10.0.2.15:%s 10.0.2.2 %s/24 router= dns=\n", service, via)
		roundTrip(t, answer(t, address, line))
	}
	return s
}

func TestAccess(t *testing.T) {
	if *fixtures == "" {
		t.Skip("use test/firmware/run.sh")
	}
	// Keep this guest as a live peer on the same Docker bridge.
	args := append(firmware("arm", "1.0.0"), "-e", "OGVM_ROOT_PASSWORD=")
	peer := launch(t, t.TempDir(), publish(args)...)
	if s := peer.checkAccess(t, "", vmdir.ProvisioningOptedOut, "net4", "default"); s.Provisioning != "" {
		t.Fatalf("unexpected provisioning with no settings: %s", s.Provisioning)
	}
	ip := docker(t, "inspect", "-f", "{{.NetworkSettings.Networks.bridge.IPAddress}}", peer.id)

	for _, tc := range []struct{ model, arch, via string }{
		{"CM8148-10G", "arm", "net4"},
		{"OM2248-10G", "x86", "net3"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			args := append(firmware(tc.arch, "1.0.0"), "-e", "OGVM_ROOT_PASSWORD="+password, "-e", "OGVM_HOSTNAME=fixture-lab")
			g := launch(t, t.TempDir(), publish(args)...)
			g.waitForSetup(t, tc.via)
			first := g.checkAccess(t, "", vmdir.ProvisioningComplete, tc.via, "")
			c := g.login(t, password)
			if routes := command(t, c, "ip -4 route show default"); routes != "" {
				t.Fatalf("unexpected default route: %s", routes)
			}
			// The container can reach the peer, but even with a route via
			// QEMU, the guest on its restricted network must not be able to.
			line := docker(t, "exec", g.id, "bash", "-ec", `read -rt 5 line <"/dev/tcp/$1/443"; echo "$line"`, "bash", ip)
			if !strings.HasPrefix(line, "fixture 10.0.2.15:443 ") {
				t.Fatalf("bridge peer did not answer: %q", line)
			}
			command(t, c, "nc -w 2 10.0.2.15 443 </dev/null")
			command(t, c, "ip route add "+ip+"/32 via 10.0.2.2 && ! nc -w 2 "+ip+" 443 </dev/null")
			g.reboot(t, c)
			g.checkAccess(t, "", vmdir.ProvisioningComplete, tc.via, "")
			g.stop(t)
			docker(t, "start", g.id)
			g.checkAccess(t, first.RunID, vmdir.ProvisioningComplete, tc.via, "")
		})
	}
	t.Run("startup-config", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "startup.cfg")
		if err := os.WriteFile(path, []byte(exampleConfig(t)), 0o644); err != nil {
			t.Fatal(err)
		}
		args := append(firmware("x86", "1.0.0"), "-v", path+":/startup.cfg:ro", "-e", "OGVM_STARTUP_CONFIG=/startup.cfg", "-e", "OGVM_HOSTNAME=fixture-lab")
		g := launch(t, t.TempDir(), publish(args)...)
		g.waitForSetup(t, "net3")
		g.checkAccess(t, "", vmdir.ProvisioningComplete, "net3", "")
		g.login(t, "LabRoot-2026")
	})
}
