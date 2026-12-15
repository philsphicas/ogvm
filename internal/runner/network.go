package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/provision"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/vmdir"
	"golang.org/x/sys/unix"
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

// wire decides what each of the model's ports is joined to for this run:
// in a container, the interface named after the port, if it can be wired,
// or NAT; natively, OGVM_NETn_LINK.
func (r *runner) wire(m *machine) error {
	if err := r.settings.CheckPorts(m.model); err != nil {
		return err
	}
	m.ports = make([]port, len(m.model.Ports))
	for i, p := range m.model.Ports {
		m.ports[i].name = p.Name
	}
	if r.inContainer {
		if err := r.wireContainerNAT(m); err != nil {
			return err
		}
		return r.wireContainer(m)
	}
	for i := range m.model.Ports {
		link := r.settings.Ports[i+1].Link
		name := config.EnvNet(i+1, "LINK")
		switch link.Kind {
		case config.LinkTAP:
			warning, err := checkTAP(link.TAP)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if warning != "" {
				r.logf("warning: %s: %s", name, warning)
			}
			m.ports[i].backend = qemu.Backend{TAP: link.TAP}
			m.ports[i].link = "TAP " + link.TAP
		case config.LinkNAT:
			nat := &qemu.NAT{Subnet: qemu.NATSubnet(i)}
			text := []string{"NAT " + nat.Subnet.String()}
			for _, f := range []struct {
				host, guest int
				service     string
			}{{link.SSH, 22, "SSH"}, {link.HTTPS, 443, "HTTPS"}} {
				if f.host == 0 {
					continue
				}
				if err := checkForward(loopback, f.host); err != nil {
					return fmt.Errorf("%s: cannot forward host port %d: %w", name, f.host, err)
				}
				nat.Forwards = append(nat.Forwards, qemu.Forward{Host: f.host, Guest: f.guest})
				text = append(text, fmt.Sprintf("%s on 127.0.0.1:%d", f.service, f.host))
			}
			m.ports[i].backend = qemu.Backend{NAT: nat}
			m.ports[i].link = strings.Join(text, ", ")
		default:
			continue
		}
		m.ports[i].linked = true
	}
	return nil
}

// containerForwards are the forwards of a container's NAT port: the
// container's TCP ports 22 and 443, on all its addresses, to the guest's
// SSH and HTTPS.
var containerForwards = []qemu.Forward{{Host: 22, Guest: 22}, {Host: 443, Guest: 443}}

// wireContainerNAT gives the container's NAT port, if any, QEMU's NAT,
// listening on all of the container's addresses.
func (r *runner) wireContainerNAT(m *machine) error {
	if err := r.checkContainerNAT(m.model); err != nil {
		return err
	}
	for i := range m.ports {
		if r.settings.Ports[i+1].Link.Kind != config.LinkNAT {
			continue
		}
		nat := &qemu.NAT{Subnet: qemu.NATSubnet(i), Listen: netip.IPv4Unspecified(), Forwards: containerForwards}
		addrs, _ := net.InterfaceAddrs()
		if overlap := overlapping(nat.Subnet, addrs); overlap != "" {
			r.logf("warning: %s: the NAT subnet %s overlaps the container's address %s: the guest cannot reach that network through it", m.ports[i].name, nat.Subnet, overlap)
		}
		m.ports[i].backend = qemu.Backend{NAT: nat}
		m.ports[i].link = fmt.Sprintf("NAT %s, SSH on the container's port %d, HTTPS on its port %d", nat.Subnet, nat.Forwards[0].Host, nat.Forwards[1].Host)
		m.ports[i].linked = true
	}
	return nil
}

// checkContainerNAT checks that QEMU, as this user, can listen on the
// container NAT port's forwards, if there is one.
func (r *runner) checkContainerNAT(m model.Model) error {
	if !r.inContainer {
		return nil
	}
	for i := range m.Ports {
		if r.settings.Ports[i+1].Link.Kind != config.LinkNAT {
			continue
		}
		for _, f := range containerForwards {
			if err := checkForward(netip.IPv4Unspecified(), f.Host); err != nil {
				err = fmt.Errorf("%s: QEMU, as UID %d, cannot listen on the container's TCP port %d: %w", config.EnvNet(i+1, "LINK"), os.Getuid(), f.Host, err)
				if errors.Is(err, unix.EACCES) {
					err = fmt.Errorf("%w; ports below 1024 need net.ipv4.ip_unprivileged_port_start=0 in the container (Docker's default; docker run --sysctl sets it)", err)
				}
				return err
			}
		}
	}
	return nil
}

// overlapping returns the first of addrs, such as net.InterfaceAddrs's,
// in subnet, or "" if none is.
func overlapping(subnet netip.Prefix, addrs []net.Addr) string {
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if p, err := netip.ParsePrefix(n.String()); err == nil && p.Overlaps(subnet) {
				return p.String()
			}
		}
	}
	return ""
}

// containerPorts returns the names of the ports that follow the
// container's interfaces, and the others, the NAT port's, with why its
// interface is ignored.
func (r *runner) containerPorts(m model.Model) (names []string, ignored map[string]string) {
	for i, p := range m.Ports {
		if r.settings.Ports[i+1].Link.Kind == config.LinkNAT {
			if ignored == nil {
				ignored = map[string]string{}
			}
			ignored[p.Name] = fmt.Sprintf("%s=nat", config.EnvNet(i+1, "LINK"))
			continue
		}
		names = append(names, p.Name)
	}
	return names, ignored
}

// hello tells the privileged supervisor, if any, the ports it expects the
// VM to have, from vm.json or OGVM_MODEL, before preparing it, so that it
// can keep them quiet meanwhile. Settings that will stop the run leave
// the container's interfaces alone.
func (r *runner) hello() {
	if r.links == nil {
		return
	}
	name := r.settings.Model
	var provisioning vmdir.Provisioning
	if vm, err := vmdir.Load(r.dir); err == nil {
		name, provisioning = vm.Model, vm.Provisioning
	}
	m, err := model.Lookup(name)
	if err != nil || r.settings.CheckPorts(m) != nil || r.checkContainerNAT(m) != nil {
		return
	}
	if !provisioning.Complete && !r.optingOut(provisioning) {
		if _, err := r.provisioningPlan(provisioning, m); err != nil {
			return
		}
	}
	names, _ := r.containerPorts(m)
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

// wireContainer gives each port but the NAT port the TAP that the
// privileged supervisor joins to the container's interface named after
// the port. Without the supervisor, or its privileges, the ports have no
// backend, and a link that appears is reported.
func (r *runner) wireContainer(m *machine) error {
	names, ignored := r.containerPorts(m.model)
	conn := r.links
	r.links = nil
	if conn == nil {
		m.links = netwire.Watch(names, ignored, "ogvm run started without root (docker run --user); recreate the container without --user, with "+privileges, r.logf)
		return nil
	}
	// QEMU, as this user, opens the TAPs through /dev/net/tun.
	tun, err := os.OpenFile("/dev/net/tun", os.O_RDWR, 0)
	if err != nil {
		_ = conn.Close()
		reason := fmt.Sprintf("QEMU, as UID %d, cannot open /dev/net/tun (%v); give that user read and write access to it", os.Getuid(), err)
		if errors.Is(err, os.ErrNotExist) {
			reason = "the container has no /dev/net/tun; recreate the container with " + privileges
		}
		m.links = netwire.Watch(names, ignored, reason, r.logf)
		return nil
	}
	_ = tun.Close()
	client, err := netwire.Request(conn, names, ignored)
	if err != nil {
		return err
	}
	m.links = client
	if client.TAPs == nil {
		if client.Unprivileged {
			client.Unwired = fmt.Sprintf("%s; recreate the container with %s", client.Unwired, privileges)
		}
		return nil
	}
	for i, p := range m.ports {
		if index, ok := client.TAPs[p.name]; ok {
			m.ports[i].backend = qemu.Backend{TAP: netwire.TAPName(p.name)}
			m.ports[i].tapIndex = index
		}
	}
	return nil
}

// updateLinks takes the latest states of the container's links, and
// reports what changed. It returns whether any port's link changed.
func (r *runner) updateLinks(m *machine) bool {
	if m.links == nil {
		return false
	}
	return r.applyLinks(m, m.links.States(), m.links.TAPs != nil, m.links.Unwired)
}

// applyLinks takes states; wired says whether the ports have TAPs, and
// unwired why not.
func (r *runner) applyLinks(m *machine, states []netwire.State, wired bool, unwired string) bool {
	changed := false
	for _, st := range states {
		i := slices.IndexFunc(m.ports, func(p port) bool { return p.name == st.Port })
		if i < 0 {
			continue
		}
		p := &m.ports[i]
		old := p.state
		p.state = st
		if st == old {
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
			if !old.Present {
				r.logf("warning: the container has a link %s, but it cannot be wired to the VM: %s", p.name, unwired)
			}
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
		changed = true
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
		ports[i] = vmdir.PortStatus{Name: p.name, Link: p.link, Carrier: p.carrier}
	}
	return ports
}

// carrierHold returns the port whose carrier waits for first-boot
// provisioning p, given its plan: the factory-static port, if provisioning
// is still to give it an address, replacing the factory's (192.168.0.1),
// so that the factory address never appears on a link; otherwise none.
func carrierHold(p vmdir.Provisioning, plan provision.Plan, factory string) string {
	if p.Complete || p.AddressesDone {
		return ""
	}
	if p.Addresses != nil {
		for _, a := range p.Addresses {
			if a.Port == factory && !a.Applied {
				return factory
			}
		}
		return ""
	}
	for _, a := range plan.Addresses {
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
	ports := m.portStatus()
	r.publish(func(s *vmdir.Status) { s.Ports = ports })
	return nil
}

// clearCarrier records that no port has carrier: QEMU is gone.
func (r *runner) clearCarrier(m *machine) {
	for i := range m.ports {
		m.ports[i].carrier = false
	}
	ports := m.portStatus()
	r.publish(func(s *vmdir.Status) { s.Ports = ports })
}

// checkTAP checks that name is a TAP that this user can attach QEMU to. It
// returns a warning for a TAP that will not pass traffic.
func checkTAP(name string) (string, error) {
	dir := filepath.Join("/sys/class/net", name)
	read := func(attribute string) (int64, error) {
		data, err := os.ReadFile(filepath.Join(dir, attribute))
		if err != nil {
			return 0, err
		}
		return strconv.ParseInt(strings.TrimSpace(string(data)), 0, 64)
	}
	// The commands suggested are for a shell.
	q := shellQuote(name)
	create := fmt.Sprintf("create it with: sudo ip tuntap add %s mode tap user %d && sudo ip link set %s up", q, os.Getuid(), q)
	flags, err := read("tun_flags")
	if errors.Is(err, os.ErrNotExist) {
		if _, statErr := os.Stat(dir); statErr != nil {
			return "", fmt.Errorf("there is no interface %s; %s", name, create)
		}
		return "", fmt.Errorf("%s is not a TAP; %s", name, create)
	}
	if err != nil {
		return "", err
	}
	const iffTAP = 0x0002
	if flags&iffTAP == 0 {
		return "", fmt.Errorf("%s is a TUN, not a TAP; %s", name, create)
	}
	// The kernel lets a process attach if it matches the TAP's owner, if
	// it has one, and is in the TAP's group, if it has one; or if it has
	// CAP_NET_ADMIN.
	owner, err := read("owner")
	if err != nil {
		return "", err
	}
	group, err := read("group")
	if err != nil {
		return "", err
	}
	groups, err := os.Getgroups()
	if err != nil {
		return "", err
	}
	if !tapAccess(owner, group, os.Geteuid(), os.Getegid(), groups) && !netAdmin() {
		return "", fmt.Errorf("UID %d cannot attach QEMU to %s (owner %d, group %d); give it to this user with: sudo ip tuntap del %s mode tap && sudo ip tuntap add %s mode tap user %d",
			os.Geteuid(), name, owner, group, q, q, os.Geteuid())
	}
	const iffUp = 0x1
	if ifFlags, err := read("flags"); err == nil && ifFlags&iffUp == 0 {
		return fmt.Sprintf("%s is down, so no traffic passes until it is up (sudo ip link set %s up)", name, q), nil
	}
	return "", nil
}

// shellQuote quotes s for a POSIX shell, unless it needs no quoting.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-+@%=") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// checkForward checks that QEMU, as this user, can listen on addr:port.
func checkForward(addr netip.Addr, port int) error {
	l, err := net.Listen("tcp4", netip.AddrPortFrom(addr, uint16(port)).String())
	if err != nil {
		return err
	}
	return l.Close()
}

// loopback is where native NAT forwards listen.
var loopback = netip.AddrFrom4([4]byte{127, 0, 0, 1})

// tapAccess reports whether a process can attach to a TAP without
// CAP_NET_ADMIN: it must be the TAP's owner, if the TAP has one (not -1),
// and in its group, if it has one.
func tapAccess(owner, group int64, euid, egid int, groups []int) bool {
	ownerOK := owner < 0 || owner == int64(euid)
	groupOK := group < 0 || group == int64(egid) || slices.Contains(groups, int(group))
	return ownerOK && groupOK
}

// netAdmin reports whether QEMU, started by this process, has
// CAP_NET_ADMIN: as an ordinary user's child, only if it is ambient.
func netAdmin() bool {
	set, err := unix.PrctlRetInt(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_IS_SET, unix.CAP_NET_ADMIN, 0, 0)
	return err == nil && set == 1
}
