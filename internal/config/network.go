package config

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/qemu"
)

// The per-port variables, OGVM_NETn_LINK, OGVM_NETn_ADDR and
// OGVM_NETn_GATEWAY, for port netN.
const (
	suffixLink    = "LINK"
	suffixAddr    = "ADDR"
	suffixGateway = "GATEWAY"
)

// EnvNet returns the name of port n's variable with suffix LINK, ADDR or
// GATEWAY.
func EnvNet(n int, suffix string) string { return fmt.Sprintf("OGVM_NET%d_%s", n, suffix) }

// netVariable matches a per-port variable; the first group is the port
// number, the second the suffix.
var netVariable = regexp.MustCompile(`^OGVM_NET([0-9]+)_([A-Z0-9_]+)$`)

var netSuffixes = []string{suffixLink, suffixAddr, suffixGateway}

// LinkKind is what a port plugs into natively.
type LinkKind int

const (
	// LinkNone is no link: the port has no carrier.
	LinkNone LinkKind = iota
	// LinkTAP is an existing host TAP.
	LinkTAP
	// LinkNAT is QEMU's user-mode router.
	LinkNAT
)

// Link is OGVM_NETn_LINK.
type Link struct {
	Kind LinkKind
	// TAP is the TAP's name, for LinkTAP.
	TAP string
	// SSH and HTTPS are the host ports forwarded to the guest's SSH and
	// HTTPS, for LinkNAT; 0 for none.
	SSH, HTTPS int
}

func (l Link) String() string {
	switch l.Kind {
	case LinkTAP:
		return "tap:" + l.TAP
	case LinkNAT:
		var forwards []string
		if l.SSH != 0 {
			forwards = append(forwards, fmt.Sprintf("ssh=%d", l.SSH))
		}
		if l.HTTPS != 0 {
			forwards = append(forwards, fmt.Sprintf("https=%d", l.HTTPS))
		}
		if len(forwards) == 0 {
			return "nat"
		}
		return "nat:" + strings.Join(forwards, ",")
	}
	return ""
}

// Port is the settings of one network port.
type Port struct {
	// Link is OGVM_NETn_LINK: natively, any; in a container, only bare
	// nat.
	Link Link
	// Addr is OGVM_NETn_ADDR, if valid.
	Addr netip.Prefix
	// Gateway is OGVM_NETn_GATEWAY, if valid.
	Gateway netip.Addr
}

// parseNetwork reads the per-port variables into s.Ports. In a container,
// a link other than bare nat is ignored with a warning, and at most one
// port has nat. Errors in the addresses are kept for CheckAddressing,
// since they matter only until provisioning is done.
func (s *Settings) parseNetwork(env map[string]string, inContainer bool) ([]string, error) {
	var names []string
	for name := range env {
		if netVariable.MatchString(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var warnings []string
	var addrErrs []error
	for _, name := range names {
		m := netVariable.FindStringSubmatch(name)
		suffix := m[2]
		if !isNetSuffix(suffix) {
			// Check reports it.
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n < 1 || strconv.Itoa(n) != m[1] {
			return warnings, fmt.Errorf("%s: ports are numbered from 1, without leading zeros, as in OGVM_NET1_%s", name, suffix)
		}
		value := env[name]
		if s.Ports == nil {
			s.Ports = map[int]Port{}
		}
		port := s.Ports[n]
		switch suffix {
		case suffixLink:
			if inContainer && value != "nat" {
				// The port number is still checked against the model.
				if value != "" {
					warnings = append(warnings, fmt.Sprintf("%s=%q is ignored in a container: link the container's interface net%d instead, "+
						"or set %s=nat for QEMU's NAT, with the container's TCP ports 22 and 443 forwarded to the guest's SSH and HTTPS", name, value, n, name))
				}
				s.Ports[n] = port
				continue
			}
			if port.Link, err = parseLink(value); err != nil {
				return warnings, fmt.Errorf("%s=%q: %w", name, value, err)
			}
		case suffixAddr:
			s.addressingSet = true
			if port.Addr, err = parseAddr(value); err != nil {
				addrErrs = append(addrErrs, fmt.Errorf("%s=%q: %w", name, value, err))
			}
		case suffixGateway:
			s.addressingSet = true
			if port.Gateway, err = parseGateway(value); err != nil {
				addrErrs = append(addrErrs, fmt.Errorf("%s=%q: %w", name, value, err))
			}
		}
		s.Ports[n] = port
	}
	if err := checkLinks(s.Ports); err != nil {
		return warnings, err
	}
	if inContainer {
		if err := checkContainerNAT(s.Ports); err != nil {
			return warnings, err
		}
	}
	addrErrs = append(addrErrs, checkGateways(env, s.Ports)...)
	s.addressing = errors.Join(addrErrs...)
	return warnings, nil
}

func isNetSuffix(suffix string) bool {
	for _, known := range netSuffixes {
		if suffix == known {
			return true
		}
	}
	return false
}

// parseLink parses OGVM_NETn_LINK: empty (no link), tap:NAME, or
// nat[:ssh=PORT,https=PORT].
func parseLink(value string) (Link, error) {
	kind, rest, hasRest := strings.Cut(value, ":")
	switch {
	case value == "":
		return Link{}, nil
	case kind == "tap" && hasRest:
		if !qemu.ValidTAP(rest) {
			return Link{}, errors.New("a TAP name has 1-15 printable characters, without / : , or spaces")
		}
		return Link{Kind: LinkTAP, TAP: rest}, nil
	case kind == "nat":
		link := Link{Kind: LinkNAT}
		if !hasRest {
			return link, nil
		}
		for _, forward := range strings.Split(rest, ",") {
			key, port, _ := strings.Cut(forward, "=")
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
				return Link{}, fmt.Errorf("%q: forward a host port, 1-65535, as in nat:ssh=2222,https=8443", forward)
			}
			var target *int
			switch key {
			case "ssh":
				target = &link.SSH
			case "https":
				target = &link.HTTPS
			default:
				return Link{}, fmt.Errorf("%q: nat forwards only ssh and https, as in nat:ssh=2222,https=8443", forward)
			}
			if *target != 0 {
				return Link{}, fmt.Errorf("%s is forwarded twice", key)
			}
			*target = n
		}
		return link, nil
	}
	return Link{}, errors.New("use tap:NAME, nat or nat:ssh=PORT,https=PORT, or leave it unset for no link")
}

// checkLinks rejects two ports on one TAP, and a host port forwarded twice.
func checkLinks(ports map[int]Port) error {
	taps := map[string]int{}
	forwards := map[int]string{}
	for _, n := range sortedPorts(ports) {
		link := ports[n].Link
		if link.Kind == LinkTAP {
			if other, ok := taps[link.TAP]; ok {
				return fmt.Errorf("%s and %s both use the TAP %s", EnvNet(other, suffixLink), EnvNet(n, suffixLink), link.TAP)
			}
			taps[link.TAP] = n
		}
		for _, port := range []int{link.SSH, link.HTTPS} {
			if port == 0 {
				continue
			}
			if other, ok := forwards[port]; ok {
				return fmt.Errorf("host port %d is forwarded by both %s and %s", port, other, EnvNet(n, suffixLink))
			}
			forwards[port] = EnvNet(n, suffixLink)
		}
	}
	return nil
}

// checkContainerNAT rejects more than one nat port in a container: each
// forwards the container's ports 22 and 443.
func checkContainerNAT(ports map[int]Port) error {
	var nat []string
	for _, n := range sortedPorts(ports) {
		if ports[n].Link.Kind == LinkNAT {
			nat = append(nat, EnvNet(n, suffixLink))
		}
	}
	if len(nat) > 1 {
		return fmt.Errorf("%s are nat: in a container, only one port can have nat, which forwards the container's TCP ports 22 and 443 to the guest", strings.Join(nat, " and "))
	}
	return nil
}

// parseAddr parses an IPv4 address with its prefix length, as in
// 10.0.1.2/30.
func parseAddr(value string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(value)
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, errors.New("give an IPv4 address and prefix length, as in 10.0.1.2/30")
	}
	// A rejected address is not kept: Addressing leaves it out.
	if err := CheckHost(p); err != nil {
		return netip.Prefix{}, err
	}
	return p, nil
}

var limitedBroadcast = netip.AddrFrom4([4]byte{255, 255, 255, 255})

// usable reports whether a is an address a host can have.
func usable(a netip.Addr) bool {
	return a.Is4() && !a.IsUnspecified() && !a.IsLoopback() && !a.IsMulticast() && a != limitedBroadcast
}

// CheckHost checks that p is a host's IPv4 address and prefix length: a
// usable address, and not its network's own or broadcast address unless
// the prefix is a /31 or /32.
func CheckHost(p netip.Prefix) error {
	a := p.Addr()
	switch {
	case !p.IsValid() || !a.Is4():
		return errors.New("not an IPv4 address with a prefix length")
	case p.Bits() == 0:
		return errors.New("the prefix length must be 1-32")
	case !usable(a):
		return errors.New("not a usable host address")
	case p.Bits() <= 30 && (a == p.Masked().Addr() || a == broadcast(p)):
		return fmt.Errorf("%s is the network or broadcast address of %s; give a host address", a, p.Masked())
	}
	return nil
}

// CheckGateway checks that gw can be the gateway of the address p: another
// host in its prefix.
func CheckGateway(p netip.Prefix, gw netip.Addr) error {
	switch {
	case !usable(gw):
		return errors.New("not a usable host address")
	case p.Bits() == 32:
		return errors.New("a /32 address has no other host in its prefix to route through")
	case !p.Masked().Contains(gw):
		return fmt.Errorf("outside %s", p.Masked())
	case gw == p.Addr():
		return errors.New("the port's own address")
	case p.Bits() <= 30 && (gw == p.Masked().Addr() || gw == broadcast(p)):
		return fmt.Errorf("not a host address in %s", p.Masked())
	}
	return nil
}

func parseGateway(value string) (netip.Addr, error) {
	a, err := netip.ParseAddr(value)
	if err != nil || !a.Is4() {
		return netip.Addr{}, errors.New("give an IPv4 address, as in 10.0.1.1")
	}
	return a, nil
}

// checkGateways checks each gateway against its port's address: it needs
// one, and must be another host in its prefix. At most one port has one.
func checkGateways(env map[string]string, ports map[int]Port) []error {
	var errs []error
	var with []string
	for _, n := range sortedPorts(ports) {
		port := ports[n]
		name := EnvNet(n, suffixGateway)
		value, set := env[name]
		if !set {
			continue
		}
		with = append(with, name)
		if !port.Gateway.IsValid() {
			continue
		}
		if !port.Addr.IsValid() {
			if _, ok := env[EnvNet(n, suffixAddr)]; !ok {
				errs = append(errs, fmt.Errorf("%s=%s needs %s, the address on the same port", name, value, EnvNet(n, suffixAddr)))
			}
			continue
		}
		if err := CheckGateway(port.Addr, port.Gateway); err != nil {
			errs = append(errs, fmt.Errorf("%s=%s is no gateway for %s=%s: %w", name, value, EnvNet(n, suffixAddr), port.Addr, err))
		}
	}
	if len(with) > 1 {
		errs = append(errs, fmt.Errorf("only one port can have a gateway: %s are all set", strings.Join(with, ", ")))
	}
	return errs
}

// broadcast returns p's broadcast address.
func broadcast(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]) | host
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

func sortedPorts(ports map[int]Port) []int {
	ns := make([]int, 0, len(ports))
	for n := range ports {
		ns = append(ns, n)
	}
	sort.Ints(ns)
	return ns
}

// CheckPorts checks that every per-port variable names one of m's ports.
func (s Settings) CheckPorts(m model.Model) error {
	for _, n := range sortedPorts(s.Ports) {
		if n > len(m.Ports) {
			return fmt.Errorf("OGVM_NET%d_* names net%d, but the %s's ports are net1-net%d", n, n, m.Name, len(m.Ports))
		}
	}
	return nil
}

// AddressingSet reports whether any OGVM_NETn_ADDR or OGVM_NETn_GATEWAY is
// set, valid or not.
func (s Settings) AddressingSet() bool { return s.addressingSet }

// CheckAddressing checks OGVM_NETn_ADDR and OGVM_NETn_GATEWAY.
func (s Settings) CheckAddressing() error { return s.addressing }

// Addressing returns the static addresses to provision, in port order.
func (s Settings) Addressing() []Address {
	var addrs []Address
	for _, n := range sortedPorts(s.Ports) {
		if p := s.Ports[n]; p.Addr.IsValid() {
			addrs = append(addrs, Address{Port: fmt.Sprintf("net%d", n), Prefix: p.Addr, Gateway: p.Gateway})
		}
	}
	return addrs
}

// Address is a static address to give a port.
type Address struct {
	Port    string
	Prefix  netip.Prefix
	Gateway netip.Addr
}

// closestNetSuffix suggests the per-port variable nearest to name, which
// has an unknown suffix.
func closestNetSuffix(n, suffix string) string {
	best, bestDistance := "", 4
	for _, known := range netSuffixes {
		if d := distance(suffix, known); d < bestDistance {
			best, bestDistance = "OGVM_NET"+n+"_"+known, d
		}
	}
	return best
}
