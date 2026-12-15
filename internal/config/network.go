package config

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/philsphicas/ogvm/internal/model"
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
	// Link is OGVM_NETn_LINK, natively.
	Link Link
}

// tapName is what a TAP's name can be: an interface name that QEMU's
// options can carry.
var tapName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,14}$`)

// parseNetwork reads the per-port variables into s.Ports. In a container,
// links are ignored with a warning.
func (s *Settings) parseNetwork(env map[string]string, inContainer bool) ([]string, error) {
	var names []string
	for name := range env {
		if netVariable.MatchString(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var warnings []string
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
			if inContainer {
				warnings = append(warnings, fmt.Sprintf("%s is ignored in a container: link the container's interface net%d instead", name, n))
				continue
			}
			if port.Link, err = parseLink(value); err != nil {
				return warnings, fmt.Errorf("%s=%q: %w", name, value, err)
			}
		default:
			warnings = append(warnings, fmt.Sprintf("%s is ignored: this version of ogvm does not configure the guest's addresses", name))
		}
		s.Ports[n] = port
	}
	return warnings, checkLinks(s.Ports)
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
		if !tapName.MatchString(rest) {
			return Link{}, errors.New("a TAP name has 1-15 letters, digits and _.-")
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
