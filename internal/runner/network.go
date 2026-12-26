package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"

	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/provision"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// port is a network port's wiring for this run.
type port struct {
	name    string
	backend qemu.Backend
	// link describes what the port is linked to; empty for nothing.
	link string
	// linked: the port has carrier, unless it is held (see carrierHold).
	linked bool
	// carrier is the carrier last set.
	carrier bool
	// state is the port's link in the container.
	state netwire.State
	// tapIndex is the interface index of the port's TAP in the container.
	tapIndex int
}

// hello tells the privileged supervisor, if any, the ports it expects the
// VM to have, from vm.json, OGVM_GOLDEN's or OGVM_MODEL, before preparing
// it, so that it can keep them quiet meanwhile. Without any of these,
// prepare calls it again once the bundle has given the model. Settings
// that will stop the run leave the container's interfaces alone.
func (r *runner) hello() {
	if r.links == nil {
		return
	}
	name := r.settings.Model
	var provisioning vmdir.Provisioning
	if vm, err := vmdir.Load(r.dir); err == nil {
		if vm.Golden != nil {
			// A golden image never runs; one being made that is still
			// running is refused by the lock.
			return
		}
		if checkTPM(r.dir, vm) != nil {
			return
		}
		name, provisioning = vm.Model, vm.Provisioning
	} else if r.settings.Golden != "" {
		golden, err := loadGolden(r.settings.Golden)
		if err != nil || r.cloneConflict(golden) != nil {
			return
		}
		name = golden.Model
	}
	m, err := model.Lookup(name)
	if err != nil || r.settings.CheckPorts(m) != nil {
		return
	}
	if !provisioning.Complete && !r.optingOut(provisioning) {
		if _, err := r.provisioningPlan(provisioning, m); err != nil {
			return
		}
	}
	names := make([]string, len(m.Ports))
	for i, p := range m.Ports {
		names[i] = p.Name
	}
	tun, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err == nil {
		_ = tun.Close()
	}
	if err := netwire.Hello(r.links, names, err == nil); err != nil {
		r.logf("warning: telling the supervisor the VM's ports: %v", err)
	}
}

// privileges are what a container needs for its links to be wired.
const privileges = "--cap-add NET_ADMIN and --device /dev/net/tun"

// wire gives each port the TAP that the privileged supervisor
// joins to the container's interface named after the port. Only when the
// container lacks the privileges to wire links can we use a port ourselves:
// containerlab may add any of the links later.
func (r *runner) wire(m *machine) error {
	m.ports = make([]port, len(m.model.Ports))
	names := make([]string, len(m.model.Ports))
	for i, p := range m.model.Ports {
		m.ports[i].name = p.Name
		names[i] = p.Name
	}
	links, err := r.requestLinks(names)
	if err != nil {
		return err
	}
	m.links = links
	if links.TAPs != nil {
		for i, p := range m.ports {
			m.ports[i].backend = qemu.Backend{TAP: netwire.TAPName(p.name)}
			m.ports[i].tapIndex = links.TAPs[p.name]
		}
	} else if links.Unprivileged && !m.making {
		last := &m.ports[len(m.ports)-1]
		last.backend.Private = m.privateSubnet()
		last.link = fmt.Sprintf("private network %s for HTTPS and SSH", last.backend.Private)
		last.linked = true
		m.accessPort = last.name
	}
	return nil
}

// QEMU forwards connections from .2 to the guest at .15. Start with its
// usual 10.0.2.0/24 and skip any /24 containing a static address or gateway
// set by provisioning (at most four addresses and one gateway).
func (m *machine) privateSubnet() netip.Prefix {
	addrs := append(progressOf(m.vm.Provisioning).Addresses, m.plan.Addresses...)
	for n := byte(2); ; n++ {
		subnet := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, n, 0}), 24)
		if !slices.ContainsFunc(addrs, func(a provision.Address) bool {
			return subnet.Contains(a.Prefix.Addr()) || subnet.Contains(a.Gateway)
		}) {
			return subnet
		}
	}
}

func (r *runner) requestLinks(names []string) (*netwire.Client, error) {
	conn := r.links
	r.links = nil
	if conn == nil {
		return netwire.Watch(names, "ogvm run started without root (docker run --user); recreate the container without --user, with "+privileges, r.logf), nil
	}
	// QEMU, as this user, opens the TAPs through /dev/net/tun.
	tun, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		_ = conn.Close()
		reason := fmt.Sprintf("QEMU, as UID %d, cannot open /dev/net/tun (%v); give that user read and write access to it", os.Getuid(), err)
		if errors.Is(err, os.ErrNotExist) {
			reason = "the container has no /dev/net/tun; recreate the container with " + privileges
		}
		return netwire.Watch(names, reason, r.logf), nil
	}
	_ = tun.Close()
	client, err := netwire.Request(conn, names)
	if err != nil {
		return nil, err
	}
	if client.Unprivileged {
		client.Unwired = fmt.Sprintf("%s; recreate the container with %s", client.Unwired, privileges)
	}
	return client, nil
}

// updateLinks takes the latest states of the container's links, and
// reports what changed. It returns whether any port's link changed.
func (r *runner) updateLinks(m *machine) bool {
	states := m.links.States()
	if states != nil {
		m.linksKnown = true
	}
	return r.applyLinks(m, states, m.links.TAPs != nil, m.links.Unwired)
}

// wiring is how the ports' links are kept, for the status snapshot: none
// yet until their states are known.
func (m *machine) wiring() string {
	switch {
	case m.linksLost:
		return vmdir.WiringLost
	case m.linksKnown:
		return vmdir.WiringFollowed
	}
	return ""
}

// publishPorts publishes the ports' wiring.
func (r *runner) publishPorts(m *machine) {
	ports, wiring := m.portStatus(), m.wiring()
	r.publish(func(s *vmdir.Status) { s.Ports, s.Wiring = ports, wiring })
}

// applyLinks takes states; wired says whether the ports have TAPs, and
// unwired why not.
func (r *runner) applyLinks(m *machine, states []netwire.State, wired bool, unwired string) bool {
	changed := false
	for i, st := range states {
		if i >= len(m.ports) || st.Port != m.ports[i].name {
			break
		}
		p := &m.ports[i]
		old := p.state
		p.state = st
		if st == old {
			continue
		}
		changed = true
		if !wired && st.Present && !old.Present {
			r.logf("warning: the container has a link %s, but it cannot be wired to the VM: %s", p.name, unwired)
		}
		if p.backend.Private.IsValid() {
			continue
		}
		pending := ""
		if m.carrierHeld(p.name) {
			pending = "; carrier once first-boot provisioning is done"
		}
		switch {
		case !st.Present:
			p.link = ""
			if old.Present {
				r.logf("%s: the container's %s is gone", p.name, p.name)
			}
		case !wired:
			p.link = fmt.Sprintf("the container's %s, not wired", p.name)
		case !st.Wired:
			p.link = fmt.Sprintf("the container's %s, not wired", p.name)
			if st.Error != old.Error {
				r.logf("warning: %s: cannot wire the container's %s: %s", p.name, p.name, st.Error)
			}
		default:
			p.link = fmt.Sprintf("the container's %s, MTU %d", p.name, st.MTU)
			switch {
			case !old.Wired:
				peer := ""
				if !st.Carrier {
					peer = "; its peer is down"
				}
				r.logf("%s: linked to the container's %s (MTU %d)%s%s", p.name, p.name, st.MTU, peer, pending)
			case st.Carrier != old.Carrier && st.Carrier:
				r.logf("%s: the link's peer is up", p.name)
			case st.Carrier != old.Carrier:
				r.logf("%s: the link's peer is down", p.name)
			case st.MTU != old.MTU:
				r.logf("%s: the link's MTU is now %d", p.name, st.MTU)
			}
		}
		p.linked = st.Up()
	}
	return changed
}

// backends returns the ports' backends, for QEMU. A container's TAP is
// known by its index, and QEMU opens it by its name as it is now: renamed,
// it is still the port's; gone, the port has no backend.
func (m *machine) backends() []qemu.Backend {
	backends := make([]qemu.Backend, len(m.ports))
	for i, p := range m.ports {
		backends[i] = p.backend
		if p.tapIndex > 0 {
			backends[i].TAP = ""
			if iface, err := net.InterfaceByIndex(p.tapIndex); err == nil {
				backends[i].TAP = iface.Name
			}
		}
	}
	return backends
}

// portStatus returns the ports' wiring, for the status snapshot.
func (m *machine) portStatus() []vmdir.PortStatus {
	ports := make([]vmdir.PortStatus, len(m.ports))
	for i, p := range m.ports {
		ports[i] = vmdir.PortStatus{Name: p.name, Link: p.link, Linked: p.linked, Present: p.state.Present, Wired: p.state.Wired,
			Held: m.carrierHeld(p.name), Carrier: p.carrier}
		if p.state.Present {
			ports[i].MTU = p.state.MTU
		}
	}
	return ports
}

// carrierHold returns the port whose carrier waits for first-boot
// provisioning. Leave the private link down until it's needed, so DHCP
// and network setup don't compete with provisioning. In a lab, keep the
// factory address (192.168.0.1) off the wire if it's to be replaced.
func (m *machine) carrierHold() string {
	p := m.vm.Provisioning
	if p.Complete {
		return ""
	}
	if m.accessPort != "" {
		return m.accessPort
	}
	if p.AddressesDone {
		return ""
	}
	factory := m.model.FactoryStatic
	if p.Addresses != nil {
		for _, a := range p.Addresses {
			if a.Port == factory && !a.Applied {
				return factory
			}
		}
		return ""
	}
	for _, a := range m.plan.Addresses {
		if a.Port == factory {
			return factory
		}
	}
	return ""
}

// carrierHeld reports whether port's carrier is being held for first-boot
// provisioning.
func (m *machine) carrierHeld(port string) bool {
	return port == m.hold && !m.provisioned
}

// setCarrier sets each port's carrier with QMP set_link: on for a linked
// port, unless it is held for first-boot provisioning; off otherwise.
func (r *runner) setCarrier(m *machine, call func(string, any) (json.RawMessage, error)) error {
	for i, p := range m.ports {
		up := p.linked && !m.carrierHeld(p.name)
		if _, err := call("set_link", map[string]any{"name": qemu.NIC(i), "up": up}); err != nil {
			return err
		}
		m.ports[i].carrier = up
	}
	r.publishPorts(m)
	return nil
}

// clearCarrier records that no port has carrier: QEMU is gone.
func (r *runner) clearCarrier(m *machine) {
	for i := range m.ports {
		m.ports[i].carrier = false
	}
	r.publishPorts(m)
}
