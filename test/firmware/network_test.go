package firmware_test

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/vmdir"
)

func port(s *vmdir.Status, name string) vmdir.PortStatus {
	for _, p := range s.Ports {
		if p.Name == name {
			return p
		}
	}
	return vmdir.PortStatus{}
}

func (g guest) firstLinks(t *testing.T) {
	t.Helper()
	g.wire(t, "net1", "peer1", "10.2.1.1/24")
	g.wire(t, "net3", "peer3", "10.2.3.1/30")
	s := g.wait(t, "", "net1 and net3 during provisioning", func(s *vmdir.Status) bool {
		return s.ProvisioningState == vmdir.ProvisioningComplete ||
			s.ProvisioningState == vmdir.ProvisioningInProgress && s.Wiring == vmdir.WiringFollowed &&
				port(s, "net1").Carrier && port(s, "net3").Linked
	})
	one, three := port(s, "net1"), port(s, "net3")
	if s.ProvisioningState != vmdir.ProvisioningInProgress || !one.Wired || one.MTU != 9500 || one.Held ||
		!three.Wired || !three.Held || three.Carrier {
		t.Fatalf("only net3 should wait for replacement of its factory address: %+v", s)
	}
}

// The guest driver's carrier change can follow QEMU's by a few seconds.
func (g guest) carrier(t *testing.T, c net.Conn, name string, present, up bool) {
	t.Helper()
	want := "0"
	if up {
		want = "1"
	}
	g.wait(t, "", fmt.Sprintf("%s present=%t carrier=%t", name, present, up), func(s *vmdir.Status) bool {
		p := port(s, name)
		return s.Wiring == vmdir.WiringFollowed && p.Name == name && !p.Held &&
			p.Present == present && p.Wired == present && (!present || p.MTU == 9500) &&
			p.Linked == up && p.Carrier == up && command(t, c, "cat /sys/class/net/"+name+"/carrier") == want
	})
}

func (g guest) checkLinks(t *testing.T) {
	c := g.login(t, password)
	g.carrier(t, c, "net1", true, true)
	g.carrier(t, c, "net3", true, true)
	out := command(t, c, "ip -4 addr show dev net3 && ip -4 route show default")
	if strings.Contains(out, "192.168.0.1/") || !strings.Contains(out, "inet 10.2.3.2/30") || !strings.Contains(out, "via 10.2.3.1 dev net3") {
		t.Fatalf("net3 after provisioning: %s", out)
	}
	ping(t, "peer1", "10.2.1.2")
	ping(t, "peer3", "10.2.3.2")
	command(t, c, "ping -c1 -W5 10.2.1.1 && ping -c1 -W5 10.2.3.1")

	g.carrier(t, c, "net2", false, false)
	g.wire(t, "net2", "peer2", "10.2.2.1/24")
	g.carrier(t, c, "net2", true, true)
	ping(t, "peer2", "10.2.2.2")
	host(t, "ip", "link", "set", "peer2", "down")
	g.carrier(t, c, "net2", true, false)
	host(t, "ip", "link", "set", "peer2", "up")
	g.carrier(t, c, "net2", true, true)
	command(t, c, "ping -c1 -W5 10.2.2.1")

	host(t, "ip", "link", "del", "peer3")
	g.carrier(t, c, "net3", false, false)
	ping(t, "peer1", "10.2.1.2")
	g.wire(t, "net3", "peer3", "10.2.3.1/30")
	g.carrier(t, c, "net3", true, true)
	ping(t, "peer3", "10.2.3.2")

	boot := g.reboot(t, c)
	c = g.login(t, password)
	for _, name := range []string{"net1", "net2", "net3"} {
		g.carrier(t, c, name, true, true)
	}
	command(t, c, "ping -c1 -W5 10.2.1.1 && ping -c1 -W5 10.2.2.1 && ping -c1 -W5 10.2.3.1")
	show := docker(t, "exec", g.id, "ogvm", "show")
	if !strings.Contains(show, "the container's net3, MTU 9500, carrier") || !strings.Contains(show, "net3 10.2.3.2/30 via 10.2.3.1") {
		t.Fatalf("net3 after reconnect and reboot: %s", show)
	}
	var s vmdir.Status
	if err := json.Unmarshal([]byte(docker(t, "exec", g.id, "ogvm", "show", "--json")), &s); err != nil {
		t.Fatal(err)
	}
	if s.RunID != boot.RunID || s.Boots != boot.Boots || s.State != vmdir.StateRunning ||
		s.Wiring != vmdir.WiringFollowed || !port(&s, "net3").Carrier {
		t.Fatalf("show --json after reboot: %+v", s)
	}
}
