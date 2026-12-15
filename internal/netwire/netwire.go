// Package netwire joins a container's network interfaces to the VM's ports.
// The interface named after a port (net1, net2, ...) is joined to that
// port's TAP, which QEMU attaches to, by tc mirred redirects in both
// directions: every frame passes unchanged, LLDP, STP and LACP included.
// A Wirer reconciles continuously, so links that are present at start,
// added later, or removed and added again are all wired.
package netwire

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// portPattern is what a port's name can be: net1 to net8.
var portPattern = regexp.MustCompile(`^net[1-8]$`)

// MaxPorts bounds the ports one VM has.
const MaxPorts = 8

// TAPName is the name of port's TAP in the container.
func TAPName(port string) string { return "ogvm-" + port }

// CheckPorts checks a list of port names.
func CheckPorts(ports []string) error {
	if len(ports) == 0 || len(ports) > MaxPorts {
		return fmt.Errorf("%d ports: 1-%d are supported", len(ports), MaxPorts)
	}
	for i, p := range ports {
		if !portPattern.MatchString(p) || slices.Contains(ports[:i], p) {
			return fmt.Errorf("invalid port list %q", ports)
		}
	}
	return nil
}

// State is a port's link in the container.
type State struct {
	Port string `json:"port"`
	// Present: the container has an interface named after the port.
	Present bool `json:"present,omitempty"`
	// Wired: the interface is joined to the port's TAP.
	Wired bool `json:"wired,omitempty"`
	// Carrier: the interface has carrier (its peer is up).
	Carrier bool `json:"carrier,omitempty"`
	// MTU is the interface's MTU.
	MTU int `json:"mtu,omitempty"`
	// Error is why a present interface is not wired.
	Error string `json:"error,omitempty"`
}

// Up reports whether the port should have carrier.
func (s State) Up() bool { return s.Present && s.Wired && s.Carrier }

// CreateTAPs creates a persistent TAP for each port, owned by uid and gid,
// so that QEMU, running as them, can attach to it. A TAP left from an
// earlier run is replaced; any other interface with a TAP's name is an
// error. It returns the TAPs it created, and removes them if it fails.
func CreateTAPs(ports []string, uid, gid int) (created []string, err error) {
	if err := CheckPorts(ports); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			RemoveTAPs(created)
			created = nil
		}
	}()
	for _, p := range ports {
		name := TAPName(p)
		if old, err := netlink.LinkByName(name); err == nil {
			if !isTAP(old) {
				return created, fmt.Errorf("the interface %s exists, and is not a TAP", name)
			}
			if err := netlink.LinkDel(old); err != nil {
				return created, fmt.Errorf("removing the old %s: %w", name, err)
			}
		}
		tap := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: name}, Mode: netlink.TUNTAP_MODE_TAP,
			Flags: netlink.TUNTAP_NO_PI | netlink.TUNTAP_ONE_QUEUE, Owner: uint32(uid), Group: uint32(gid)}
		if err := netlink.LinkAdd(tap); err != nil {
			return created, fmt.Errorf("creating %s: %w", name, err)
		}
		created = append(created, name)
		link, err := netlink.LinkByName(name)
		if err == nil {
			err = keepOff(link)
		}
		if err == nil {
			err = netlink.LinkSetUp(link)
		}
		if err != nil {
			return created, fmt.Errorf("bringing %s up: %w", name, err)
		}
	}
	return created, nil
}

// keepOff keeps the container's own stack off link: link has no
// addresses, and gets no IPv6 link-local one, so the container sends
// nothing of its own on it.
func keepOff(link netlink.Link) error {
	name := link.Attrs().Name
	if err := netlink.LinkSetIP6AddrGenMode(link, addrGenModeNone); err != nil &&
		!errors.Is(err, unix.EAFNOSUPPORT) && !errors.Is(err, unix.EOPNOTSUPP) {
		return fmt.Errorf("stopping IPv6 addresses on %s: %w", name, err)
	}
	return removeAddrs(link)
}

// removeAddrs removes link's addresses.
func removeAddrs(link netlink.Link) error {
	name := link.Attrs().Name
	addrs, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("listing the addresses of %s: %w", name, err)
	}
	for _, a := range addrs {
		if err := netlink.AddrDel(link, &a); err != nil && !errors.Is(err, unix.EADDRNOTAVAIL) {
			return fmt.Errorf("removing %s from %s: %w", a.IPNet, name, err)
		}
	}
	return nil
}

// isTAP reports whether link is a TAP (not a TUN, or anything else).
func isTAP(link netlink.Link) bool {
	t, ok := link.(*netlink.Tuntap)
	return ok && t.Mode == netlink.TUNTAP_MODE_TAP
}

// RemoveTAPs removes the named TAPs, and with them their filters.
func RemoveTAPs(names []string) {
	for _, name := range names {
		if link, err := netlink.LinkByName(name); err == nil && isTAP(link) {
			_ = netlink.LinkDel(link)
		}
	}
}

// Wirer reconciles the ports' links. Without privileges it only reports
// them.
type Wirer struct {
	ports      []string
	privileged bool
	logf       func(string, ...any)
	// wired maps a port to the interface and TAP it is wired with.
	wired map[string]pair
	// failed maps a port to the interface whose wiring failed, and why;
	// it is tried again when the interface changes.
	failed map[string]failure
	// noted are the interfaces already reported as not connected.
	noted map[string]bool
}

type pair struct{ link, tap int }

type failure struct {
	link int
	err  string
	at   time.Time
}

// retry is how long a port whose wiring failed waits before it is tried
// again, unless its interface changes first.
var retry = 30 * time.Second

// New returns a Wirer for ports. With privileged, it joins each port's
// interface to the port's TAP, which CreateTAPs made.
func New(ports []string, privileged bool, logf func(string, ...any)) *Wirer {
	return &Wirer{ports: ports, privileged: privileged, logf: logf,
		wired: map[string]pair{}, failed: map[string]failure{}, noted: map[string]bool{}}
}

// Reconcile wires each port whose interface is present and not yet wired,
// unwires each whose interface is gone, and returns the ports' states.
func (w *Wirer) Reconcile() ([]State, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	byName := map[string]netlink.Link{}
	for _, l := range links {
		byName[l.Attrs().Name] = l
	}
	w.noteOthers(byName)
	states := make([]State, len(w.ports))
	for i, p := range w.ports {
		states[i] = w.reconcile(p, byName[p], byName[TAPName(p)])
	}
	return states, nil
}

func (w *Wirer) reconcile(p string, link, tap netlink.Link) State {
	s := State{Port: p}
	if old, ok := w.wired[p]; ok && (link == nil || link.Attrs().Index != old.link) {
		// The interface is gone, or another has its name: an old one
		// still there (renamed) must not reach the VM any more.
		delete(w.wired, p)
		if renamed, err := netlink.LinkByIndex(old.link); err == nil {
			_ = clearIngress(renamed)
		}
		if tap != nil && tap.Attrs().Index == old.tap {
			_ = clearIngress(tap)
		}
	}
	if link == nil {
		delete(w.failed, p)
		return s
	}
	attrs := link.Attrs()
	s.Present, s.MTU = true, attrs.MTU
	s.Carrier = attrs.RawFlags&unix.IFF_LOWER_UP != 0 && attrs.Flags&net.FlagUp != 0
	if !w.privileged {
		return s
	}
	if tap == nil {
		s.Error = "its TAP " + TAPName(p) + " is missing"
		return s
	}
	current := pair{attrs.Index, tap.Attrs().Index}
	// Wired once is not enough: the redirects must still be there.
	if w.wired[p] != current || !redirects(link, tap) || !redirects(tap, link) {
		if f, ok := w.failed[p]; ok && f.link == current.link && time.Since(f.at) < retry {
			s.Error = f.err
			return s
		}
		if err := wire(link, tap); err != nil {
			// Nothing half-wired stays.
			_ = clearIngress(link)
			_ = clearIngress(tap)
			s.Error = err.Error()
			w.failed[p] = failure{current.link, s.Error, time.Now()}
			delete(w.wired, p)
			return s
		}
		delete(w.failed, p)
		w.wired[p] = current
		// wire may have brought it up.
		if fresh, err := netlink.LinkByIndex(attrs.Index); err == nil {
			attrs = fresh.Attrs()
			s.Carrier = attrs.RawFlags&unix.IFF_LOWER_UP != 0 && attrs.Flags&net.FlagUp != 0
		}
	}
	// The rest is checked, and put right, on every pass; a port is wired
	// only if it all holds.
	for _, l := range []netlink.Link{link, tap} {
		if err := removeAddrs(l); err != nil {
			s.Error = err.Error()
			return s
		}
	}
	if tap.Attrs().MTU != attrs.MTU {
		if err := netlink.LinkSetMTU(tap, attrs.MTU); err != nil {
			s.Error = fmt.Sprintf("setting the MTU of %s to %d: %v", TAPName(p), attrs.MTU, err)
			return s
		}
	}
	if tap.Attrs().Flags&net.FlagUp == 0 {
		if err := netlink.LinkSetUp(tap); err != nil {
			s.Error = fmt.Sprintf("bringing %s up: %v", TAPName(p), err)
			return s
		}
	}
	s.Wired = true
	return s
}

// noteOthers reports, once each, interfaces that are not connected to the
// VM: eth0 never is, but anything else was probably meant to be.
func (w *Wirer) noteOthers(byName map[string]netlink.Link) {
	var names []string
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == "lo" || name == "eth0" || slices.Contains(w.ports, name) || strings.HasPrefix(name, "ogvm-") || w.noted[name] {
			continue
		}
		w.noted[name] = true
		w.logf("warning: the interface %s is not connected to the VM: only interfaces named after its ports (%s) are", name, strings.Join(w.ports, ", "))
	}
	for name := range w.noted {
		if byName[name] == nil {
			// Reported again if it comes back.
			delete(w.noted, name)
		}
	}
}

// wire joins link and tap with mirred redirects both ways, keeping the
// container's own stack off link.
func wire(link, tap netlink.Link) error {
	if err := keepOff(link); err != nil {
		return err
	}
	if link.Attrs().Flags&net.FlagUp == 0 {
		if err := netlink.LinkSetUp(link); err != nil {
			return fmt.Errorf("bringing %s up: %w", link.Attrs().Name, err)
		}
	}
	if err := redirect(link, tap); err != nil {
		return err
	}
	return redirect(tap, link)
}

// redirect replaces from's ingress filters with one that redirects every
// frame to the egress of to.
func redirect(from, to netlink.Link) error {
	if err := clearIngress(from); err != nil {
		return err
	}
	name := from.Attrs().Name
	ingress := &netlink.Ingress{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: from.Attrs().Index,
		Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_INGRESS}}
	if err := netlink.QdiscAdd(ingress); err != nil {
		return fmt.Errorf("adding an ingress qdisc to %s: %w", name, err)
	}
	filter := &netlink.MatchAll{
		FilterAttrs: netlink.FilterAttrs{LinkIndex: from.Attrs().Index, Parent: netlink.MakeHandle(0xffff, 0),
			Priority: 1, Protocol: unix.ETH_P_ALL},
		Actions: []netlink.Action{netlink.NewMirredAction(to.Attrs().Index)},
	}
	if err := netlink.FilterAdd(filter); err != nil {
		return fmt.Errorf("redirecting %s to %s: %w", name, to.Attrs().Name, err)
	}
	return nil
}

// ingress is the parent of ingress filters.
var ingress = netlink.MakeHandle(0xffff, 0)

// redirects reports whether from's ingress redirects frames to to.
func redirects(from, to netlink.Link) bool {
	filters, err := netlink.FilterList(from, ingress)
	if err != nil {
		return false
	}
	for _, f := range filters {
		m, ok := f.(*netlink.MatchAll)
		if !ok {
			continue
		}
		for _, a := range m.Actions {
			// Every frame, of every protocol.
			if r, ok := a.(*netlink.MirredAction); ok && r.Ifindex == to.Attrs().Index && r.MirredAction == netlink.TCA_EGRESS_REDIR &&
				m.Protocol == unix.ETH_P_ALL {
				return true
			}
		}
	}
	return false
}

// ownIngress reports whether link's ingress filters are all redirects, as
// the wiring installs; anything else is someone else's.
func ownIngress(link netlink.Link) (bool, error) {
	filters, err := netlink.FilterList(link, ingress)
	if err != nil {
		return false, fmt.Errorf("listing the ingress filters of %s: %w", link.Attrs().Name, err)
	}
	for _, f := range filters {
		m, ok := f.(*netlink.MatchAll)
		if !ok || len(m.Actions) != 1 {
			return false, nil
		}
		if r, ok := m.Actions[0].(*netlink.MirredAction); !ok || r.MirredAction != netlink.TCA_EGRESS_REDIR {
			return false, nil
		}
	}
	return true, nil
}

// clearIngress removes link's ingress qdisc, and with it its filters, if
// they are only redirects. A clsact qdisc, which holds the ingress hook
// too, is someone else's, with egress filters of its own. Either way, what
// is not the wiring's is left alone, and makes wiring fail.
func clearIngress(link netlink.Link) error {
	qdiscs, err := netlink.QdiscList(link)
	if err != nil {
		return fmt.Errorf("listing the qdiscs of %s: %w", link.Attrs().Name, err)
	}
	for _, q := range qdiscs {
		if q.Type() == "clsact" {
			return fmt.Errorf("%s has a clsact qdisc, whose ingress hook the wiring needs", link.Attrs().Name)
		}
		if q.Type() == "ingress" {
			// Only redirects, such as the wiring's, are removed with it.
			if own, err := ownIngress(link); err != nil {
				return err
			} else if !own {
				return fmt.Errorf("%s has ingress filters of its own, which the wiring would remove", link.Attrs().Name)
			}
			if err := netlink.QdiscDel(q); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.EINVAL) {
				return fmt.Errorf("removing the ingress qdisc of %s: %w", link.Attrs().Name, err)
			}
		}
	}
	return nil
}

// addrGenModeNone is IN6_ADDR_GEN_MODE_NONE: no IPv6 link-local address.
const addrGenModeNone = 1

// unwire removes the redirects from the interfaces it wired, which outlive
// their TAPs.
func (w *Wirer) unwire() {
	for p, pair := range w.wired {
		link, err := netlink.LinkByIndex(pair.link)
		if err != nil {
			continue
		}
		if tap, err := netlink.LinkByIndex(pair.tap); err == nil && redirects(link, tap) {
			_ = clearIngress(link)
		}
		delete(w.wired, p)
	}
}

// resync is how often Run reconciles without a link event.
const resync = 5 * time.Second

// Run reconciles at once, after every link event and every few seconds,
// until ctx ends. It calls changed with the ports' states at the start and
// whenever they change.
func (w *Wirer) Run(ctx context.Context, changed func([]State)) {
	updates := make(chan netlink.LinkUpdate, 256)
	done := make(chan struct{})
	defer close(done)
	err := netlink.LinkSubscribeWithOptions(updates, done, netlink.LinkSubscribeOptions{
		ErrorCallback: func(err error) {
			// Stopping closes the subscription.
			if ctx.Err() == nil {
				w.logf("warning: watching the network interfaces: %v", err)
			}
		},
	})
	interval := resync
	if err != nil {
		w.logf("warning: cannot watch the network interfaces (%v); checking them every second", err)
		updates, interval = nil, time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	defer w.unwire()
	var last []State
	failing := false
	for {
		states, err := w.Reconcile()
		switch {
		case err != nil && !failing:
			w.logf("warning: reading the network interfaces: %v", err)
			failing = true
		case err == nil:
			failing = false
			if last == nil || !slices.Equal(states, last) {
				last = states
				changed(states)
			}
		}
		select {
		case <-ctx.Done():
			return
		case _, ok := <-updates:
			if !ok {
				w.logf("warning: watching the network interfaces stopped; checking them every second")
				updates = nil
				tick.Reset(time.Second)
				continue
			}
			// Take a burst of events, such as containerlab adding a
			// link, as one.
			settle := time.After(100 * time.Millisecond)
		drain:
			for {
				select {
				case <-updates:
				case <-settle:
					break drain
				case <-ctx.Done():
					return
				}
			}
		case <-tick.C:
		}
	}
}
