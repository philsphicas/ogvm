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

// portPattern is what a port's name can be.
var portPattern = regexp.MustCompile(`^net[1-9][0-9]?$`)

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
// earlier run is replaced.
func CreateTAPs(ports []string, uid, gid int) error {
	if err := CheckPorts(ports); err != nil {
		return err
	}
	for _, p := range ports {
		name := TAPName(p)
		if old, err := netlink.LinkByName(name); err == nil {
			if err := netlink.LinkDel(old); err != nil {
				return fmt.Errorf("removing the old %s: %w", name, err)
			}
		}
		tap := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: name}, Mode: netlink.TUNTAP_MODE_TAP,
			Flags: netlink.TUNTAP_NO_PI | netlink.TUNTAP_ONE_QUEUE, Owner: uint32(uid), Group: uint32(gid)}
		if err := netlink.LinkAdd(tap); err != nil {
			return fmt.Errorf("creating %s: %w", name, err)
		}
		link, err := netlink.LinkByName(name)
		if err == nil {
			err = keepOff(link)
		}
		if err == nil {
			err = netlink.LinkSetUp(link)
		}
		if err != nil {
			return fmt.Errorf("bringing %s up: %w", name, err)
		}
	}
	return nil
}

// keepOff keeps the container's own stack off link: link gets no IPv6
// address, so the container sends nothing of its own on it.
func keepOff(link netlink.Link) error {
	if err := netlink.LinkSetIP6AddrGenMode(link, addrGenModeNone); err != nil &&
		!errors.Is(err, unix.EAFNOSUPPORT) && !errors.Is(err, unix.EOPNOTSUPP) {
		return fmt.Errorf("stopping IPv6 addresses on %s: %w", link.Attrs().Name, err)
	}
	if addrs, err := netlink.AddrList(link, netlink.FAMILY_V6); err == nil {
		for _, a := range addrs {
			_ = netlink.AddrDel(link, &a)
		}
	}
	return nil
}

// RemoveTAPs removes the ports' TAPs, and with them their filters.
func RemoveTAPs(ports []string) {
	for _, p := range ports {
		if link, err := netlink.LinkByName(TAPName(p)); err == nil {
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
}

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
	if link == nil {
		if old, ok := w.wired[p]; ok {
			delete(w.wired, p)
			// The TAP's redirect leads nowhere now.
			if tap != nil && tap.Attrs().Index == old.tap {
				_ = clearIngress(tap)
			}
		}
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
	if w.wired[p] != current {
		if f, ok := w.failed[p]; ok && f.link == current.link {
			s.Error = f.err
			return s
		}
		if err := wire(link, tap); err != nil {
			s.Error = err.Error()
			w.failed[p] = failure{current.link, s.Error}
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
	if tap.Attrs().MTU != attrs.MTU {
		if err := netlink.LinkSetMTU(tap, attrs.MTU); err != nil {
			w.logf("warning: setting the MTU of %s to %d: %v", TAPName(p), attrs.MTU, err)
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

// clearIngress removes link's ingress qdisc, and with it its filters.
func clearIngress(link netlink.Link) error {
	qdiscs, err := netlink.QdiscList(link)
	if err != nil {
		return fmt.Errorf("listing the qdiscs of %s: %w", link.Attrs().Name, err)
	}
	for _, q := range qdiscs {
		if q.Type() == "ingress" {
			if err := netlink.QdiscDel(q); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.EINVAL) {
				return fmt.Errorf("removing the ingress qdisc of %s: %w", link.Attrs().Name, err)
			}
		}
	}
	return nil
}

// addrGenModeNone is IN6_ADDR_GEN_MODE_NONE: no IPv6 link-local address.
const addrGenModeNone = 1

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
