package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/philsphicas/ogvm/internal/config"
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
	// linked: the port has carrier, once first-boot provisioning is done.
	linked bool
	// carrier is the carrier last set.
	carrier bool
}

// wire decides what each of the model's ports is joined to for this run:
// natively, OGVM_NETn_LINK; otherwise nothing.
func (r *runner) wire(m *machine) error {
	if err := r.settings.CheckPorts(m.model); err != nil {
		return err
	}
	m.ports = make([]port, len(m.model.Ports))
	for i, p := range m.model.Ports {
		m.ports[i].name = p.Name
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
				if err := checkForward(f.host); err != nil {
					return fmt.Errorf("%s: %w", name, err)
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

// backends returns the ports' backends, for QEMU.
func (m *machine) backends() []qemu.Backend {
	backends := make([]qemu.Backend, len(m.ports))
	for i, p := range m.ports {
		backends[i] = p.backend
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

// setCarrier sets each port's carrier with QMP set_link: on for a linked
// port, but only once first-boot provisioning is done, so that the factory
// address (192.168.0.1) never appears on a link; off otherwise.
func (r *runner) setCarrier(m *machine, call func(string, any) (json.RawMessage, error)) error {
	for i, p := range m.ports {
		up := p.linked && m.provisioned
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

// checkForward checks that QEMU can listen on 127.0.0.1:port.
func checkForward(port int) error {
	l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return fmt.Errorf("cannot forward host port %d: %w", port, err)
	}
	return l.Close()
}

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
