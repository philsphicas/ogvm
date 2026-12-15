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

// checkIgnored checks the ignored ports: others than ports.
func checkIgnored(ports []string, ignored map[string]string) error {
	for p := range ignored {
		if !portPattern.MatchString(p) || slices.Contains(ports, p) {
			return fmt.Errorf("invalid ignored port %q", p)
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

// TAPs maps each port to its TAP's interface index: a TAP is known by its
// index, which stays the same whatever its name.
type TAPs map[string]int

// CreateTAPs creates a persistent TAP for each port, owned by uid and gid,
// so that QEMU, running as them, can attach to it. A TAP left from an
// earlier run is replaced; any other interface with a TAP's name is an
// error. It returns the TAPs it created, and removes them if it fails.
func CreateTAPs(ports []string, uid, gid int) (created TAPs, err error) {
	if err := CheckPorts(ports); err != nil {
		return nil, err
	}
	created = TAPs{}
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
		link, err := netlink.LinkByName(name)
		if err == nil {
			created[p] = link.Attrs().Index
		}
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

// RemoveTAPs removes the TAPs, by index, whatever their names now, and
// with them their filters.
func RemoveTAPs(taps TAPs) {
	for _, index := range taps {
		if link, err := netlink.LinkByIndex(index); err == nil && isTAP(link) {
			_ = netlink.LinkDel(link)
		}
	}
}

// Wirer reconciles the ports' links. Without privileges it only reports
// them.
type Wirer struct {
	ports []string
	// ignored maps other ports, whose interfaces are left alone, to why.
	ignored map[string]string
	// taps are the TAPs the ports are wired to; QEMU holds them, so they
	// are known by index, not by name.
	taps       TAPs
	privileged bool
	logf       func(string, ...any)
	// wired maps a port to the interface and TAP it is wired with.
	wired map[string]pair
	// failed maps a port to the interface whose wiring failed, and why;
	// it is tried again when the interface changes.
	failed map[string]failure
	// noted are the interfaces already reported as not connected.
	noted map[string]bool
	// known maps a port to the interface it last brought up, or found
	// up, for it: only another one is new, and brought up.
	known map[string]int
	// stale maps interfaces that were wired, and no longer are, to their
	// port, until their redirect is removed; meanwhile, neither that port
	// nor the interface is wired again.
	stale map[int]string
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

// New returns a Wirer for ports. With taps, from CreateTAPs, it joins each
// port's interface to the port's TAP; without, it only reports them.
func New(ports []string, ignored map[string]string, taps TAPs, logf func(string, ...any)) *Wirer {
	return &Wirer{ports: ports, ignored: ignored, taps: taps, privileged: taps != nil, logf: logf,
		wired: map[string]pair{}, failed: map[string]failure{}, noted: map[string]bool{}, stale: map[int]string{}, known: map[string]int{}}
}

// Reconcile wires each port whose interface is present and not yet wired,
// unwires each whose interface is gone, and returns the ports' states.
func (w *Wirer) Reconcile() ([]State, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, err
	}
	owned := map[int]bool{}
	for _, index := range w.taps {
		owned[index] = true
	}
	byName := map[string]netlink.Link{}
	byIndex := map[int]netlink.Link{}
	for _, l := range links {
		byIndex[l.Attrs().Index] = l
		// A TAP of the wiring's is never a port's link, whatever its
		// name.
		if !owned[l.Attrs().Index] {
			byName[l.Attrs().Name] = l
		}
	}
	w.noteOthers(byName)
	tapOf := func(p string) netlink.Link {
		if index, ok := w.taps[p]; ok {
			return byIndex[index]
		}
		return nil
	}
	// First, every port whose interface is gone, or another has its name
	// (as when net2 is renamed net1), or whose TAP is gone, is unwired:
	// an old interface still there must not reach the VM any more, nor
	// lead to a TAP that is gone. Only then is anything wired.
	for _, p := range w.ports {
		old, ok := w.wired[p]
		link, tap := byName[p], tapOf(p)
		if ok && (link == nil || link.Attrs().Index != old.link || tap == nil || tap.Attrs().Index != old.tap) {
			delete(w.wired, p)
			w.stale[old.link] = p
			// The TAP must not lead to the old interface either.
			if tap != nil && unredirect(tap) != nil {
				w.stale[tap.Attrs().Index] = p
			}
		}
	}
	w.unwireStale()
	states := make([]State, len(w.ports))
	for i, p := range w.ports {
		states[i] = w.reconcile(p, byName[p], tapOf(p))
	}
	return states, nil
}

func (w *Wirer) reconcile(p string, link, tap netlink.Link) State {
	s := State{Port: p}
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
		s.Error = "its TAP " + TAPName(p) + ", which QEMU uses, is gone"
		return s
	}
	current := pair{attrs.Index, tap.Attrs().Index}
	for index, port := range w.stale {
		if port == p || index == current.link {
			s.Error = fmt.Sprintf("an interface wired before (index %d) still has its redirect, which cannot be removed", index)
			return s
		}
	}
	// Wired once is not enough: the redirects must still be there.
	if w.wired[p] != current || !redirects(link, tap) || !redirects(tap, link) {
		if f, ok := w.failed[p]; ok && f.link == current.link && time.Since(f.at) < retry {
			s.Error = f.err
			return s
		}
		// Only an interface new to the wiring is brought up: one that is
		// being repaired, or tried again, was down by someone's choice.
		activated, err := wire(link, tap, w.known[p] != current.link)
		if activated {
			w.known[p] = current.link
		}
		if err != nil {
			// Nothing half-wired stays.
			if unredirect(link) != nil {
				w.stale[current.link] = p
			}
			if unredirect(tap) != nil {
				w.stale[current.tap] = p
			}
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
		if why, ok := w.ignored[name]; ok {
			w.logf("warning: the interface %s is not connected to the VM: %s", name, why)
			continue
		}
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
// container's own stack off link. With up, as when link is new to the
// wiring, it brings link up, and reports whether link is up; a repair
// leaves it as it is.
func wire(link, tap netlink.Link, up bool) (activated bool, err error) {
	if err := keepOff(link); err != nil {
		return false, err
	}
	if up {
		if link.Attrs().Flags&net.FlagUp == 0 {
			if err := netlink.LinkSetUp(link); err != nil {
				return false, fmt.Errorf("bringing %s up: %w", link.Attrs().Name, err)
			}
		}
		activated = true
	}
	if err := redirect(link, tap); err != nil {
		return activated, err
	}
	return activated, redirect(tap, link)
}

// The wiring's filters have this priority and handle, and are a matchall
// with one mirred redirect: nothing else is the wiring's to remove.
const (
	priority = 0x4f47
	handle   = 0x4f47
)

// isOurs reports whether f is one of the wiring's filters.
func isOurs(f netlink.Filter) bool {
	m, ok := f.(*netlink.MatchAll)
	if !ok || m.Priority != priority || m.Handle != handle || len(m.Actions) != 1 {
		return false
	}
	r, ok := m.Actions[0].(*netlink.MirredAction)
	return ok && r.MirredAction == netlink.TCA_EGRESS_REDIR
}

// ingressParent is the parent of an ingress qdisc's filters.
var ingressParent = netlink.MakeHandle(0xffff, 0)

// hook returns the parent of link's ingress filters: a clsact qdisc's or
// an ingress qdisc's. With add, it adds an ingress qdisc if there is
// neither; else it returns false.
func hook(link netlink.Link, add bool) (uint32, bool, error) {
	qdiscs, err := netlink.QdiscList(link)
	if err != nil {
		return 0, false, fmt.Errorf("listing the qdiscs of %s: %w", link.Attrs().Name, err)
	}
	for _, q := range qdiscs {
		switch q.Type() {
		case "clsact":
			return netlink.HANDLE_MIN_INGRESS, true, nil
		case "ingress":
			return ingressParent, true, nil
		}
	}
	if !add {
		return 0, false, nil
	}
	qdisc := &netlink.Ingress{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: link.Attrs().Index, Handle: ingressParent, Parent: netlink.HANDLE_INGRESS}}
	if err := netlink.QdiscAdd(qdisc); err != nil {
		return 0, false, fmt.Errorf("adding an ingress qdisc to %s: %w", link.Attrs().Name, err)
	}
	return ingressParent, true, nil
}

// ours returns the wiring's filters on link's ingress and, as conflict,
// why not every frame would reach them: someone else's filter that runs
// before them, or at their priority.
func ours(link netlink.Link) (own []netlink.Filter, conflict, err error) {
	parent, ok, err := hook(link, false)
	if err != nil || !ok {
		return nil, nil, err
	}
	filters, err := netlink.FilterList(link, parent)
	if err != nil {
		return nil, nil, fmt.Errorf("listing the ingress filters of %s: %w", link.Attrs().Name, err)
	}
	for _, f := range filters {
		switch {
		case isOurs(f):
			own = append(own, f)
		case f.Attrs().Priority <= priority && conflict == nil:
			conflict = fmt.Errorf("%s has an ingress filter of someone else's, at priority %d, which runs before the wiring's (%d)", link.Attrs().Name, f.Attrs().Priority, priority)
		}
	}
	return own, conflict, nil
}

// unredirect removes the wiring's filters from link's ingress, wherever
// they lead, and nothing else.
func unredirect(link netlink.Link) error {
	// Someone else's filters are no reason not to remove the wiring's.
	own, _, err := ours(link)
	if err != nil {
		return err
	}
	for _, f := range own {
		if err := netlink.FilterDel(f); err != nil && !errors.Is(err, unix.ENOENT) {
			return fmt.Errorf("removing a redirect from %s: %w", link.Attrs().Name, err)
		}
	}
	return nil
}

// redirect makes the wiring's filter on from's ingress redirect every frame
// to the egress of to. Other filters stay.
func redirect(from, to netlink.Link) error {
	if err := unredirect(from); err != nil {
		return err
	}
	if _, conflict, err := ours(from); err != nil || conflict != nil {
		return errors.Join(err, conflict)
	}
	parent, _, err := hook(from, true)
	if err != nil {
		return err
	}
	filter := &netlink.MatchAll{
		FilterAttrs: netlink.FilterAttrs{LinkIndex: from.Attrs().Index, Parent: parent, Priority: priority, Handle: handle, Protocol: unix.ETH_P_ALL},
		Actions:     []netlink.Action{netlink.NewMirredAction(to.Attrs().Index)},
	}
	if err := netlink.FilterAdd(filter); err != nil {
		return fmt.Errorf("redirecting %s to %s: %w", from.Attrs().Name, to.Attrs().Name, err)
	}
	return nil
}

// redirects reports whether the wiring's filter on from's ingress
// redirects every frame, of every protocol, to to.
func redirects(from, to netlink.Link) bool {
	own, conflict, err := ours(from)
	if err != nil || conflict != nil || len(own) != 1 {
		// Missing, doubled, or preempted.
		return false
	}
	m, ok := own[0].(*netlink.MatchAll)
	if !ok || m.Protocol != unix.ETH_P_ALL || len(m.Actions) != 1 {
		return false
	}
	r, ok := m.Actions[0].(*netlink.MirredAction)
	return ok && r.MirredAction == netlink.TCA_EGRESS_REDIR && r.Ifindex == to.Attrs().Index
}

// addrGenModeNone is IN6_ADDR_GEN_MODE_NONE: no IPv6 link-local address.
const addrGenModeNone = 1

// unwireStale removes the redirects of interfaces wired before, as far as
// it can; an interface is forgotten only once its redirect is gone, or it
// is.
func (w *Wirer) unwireStale() {
	for index := range w.stale {
		link, err := netlink.LinkByIndex(index)
		var gone netlink.LinkNotFoundError
		switch {
		case errors.As(err, &gone):
			delete(w.stale, index)
		case err == nil && unredirect(link) == nil:
			delete(w.stale, index)
		}
	}
}

// unwire removes the redirects from the interfaces it wired, which outlive
// their TAPs.
func (w *Wirer) unwire() {
	for p, pair := range w.wired {
		w.stale[pair.link] = p
		delete(w.wired, p)
	}
	w.unwireStale()
}

// quiesce keeps the container's own stack off the ports' interfaces until
// ctx ends.
func quiesce(ctx context.Context, ports []string) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		links, err := netlink.LinkList()
		if err == nil {
			for _, l := range links {
				if slices.Contains(ports, l.Attrs().Name) {
					_ = keepOff(l)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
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
