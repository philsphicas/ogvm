package netwire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestCheckPorts(t *testing.T) {
	if err := CheckPorts([]string{"net1", "net2", "net3"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{nil, {"eth1"}, {"net0"}, {"net9"}, {"net10"}, {"net1", "net1"}, {"net1;"}, make([]string, 9)} {
		if CheckPorts(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// netnsMarker is set in the test's own network namespace.
const netnsMarker = "OGVM_NETWIRE_TEST_NETNS"

// inNetns runs the test in a network namespace of its own: it reports
// whether this is that run. It needs root; with OGVM_TEST_PRIVILEGED=1, as
// in CI, it fails rather than skips without.
func inNetns(t *testing.T) bool {
	t.Helper()
	if os.Getenv(netnsMarker) != "" {
		return true
	}
	skip := t.Skipf
	if os.Getenv("OGVM_TEST_PRIVILEGED") == "1" {
		skip = t.Fatalf
	}
	if os.Geteuid() != 0 {
		skip("needs root, for a network namespace of its own")
	}
	if out, err := exec.Command("unshare", "--net", "--", "true").CombinedOutput(); err != nil {
		skip("cannot make a network namespace: %v: %s", err, out)
	}
	cmd := exec.Command("unshare", "--net", "--", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), netnsMarker+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
	return false
}

// TestWiring wires veth pairs to TAPs in a network namespace of its own:
// it needs root, and skips without it.
func TestWiring(t *testing.T) {
	if !inNetns(t) {
		return
	}
	retry = time.Second
	// An interface that is not a TAP, a TUN included, is never taken for
	// one.
	if err := netlink.LinkAdd(&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: TAPName("net3")}, Mode: netlink.TUNTAP_MODE_TUN}); err != nil {
		t.Fatal(err)
	}
	if created, err := CreateTAPs([]string{"net2", "net3"}, 0, 0); err == nil || created != nil {
		t.Fatalf("created %v: %v", created, err)
	}
	if _, err := netlink.LinkByName(TAPName("net3")); err != nil {
		t.Fatal("the other interface was removed")
	}
	if _, err := netlink.LinkByName(TAPName("net2")); err == nil {
		t.Fatal("a TAP of a failed request was left")
	}
	ports := []string{"net1", "net2"}
	taps, err := CreateTAPs(ports, 0, 0)
	if err != nil || len(taps) != 2 {
		t.Fatal(taps, err)
	}
	states := make(chan []State, 64)
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	defer func() { cancel(); <-ran }()
	go func() {
		defer close(ran)
		New(ports, nil, taps, t.Logf).Run(ctx, func(s []State) {
			select {
			case states <- s:
			case <-ctx.Done():
			}
		})
	}()
	await := func(what string, ok func([]State) bool) {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case s := <-states:
				if ok(s) {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	await("the first states", func(s []State) bool { return len(s) == 2 && !s[0].Present && !s[1].Present })

	// QEMU's side of net1's TAP.
	tap1 := openTAP(t, TAPName("net1"))
	defer tap1.Close()
	addVeth(t, "net1", "peer1", 9500)
	await("net1 wired", func(s []State) bool { return s[0].Up() && s[0].MTU == 9500 })
	if link, err := netlink.LinkByName(TAPName("net1")); err != nil || link.Attrs().MTU != 9500 {
		t.Fatalf("the TAP's MTU: %v", err)
	}
	// The container's own stack stays off both.
	for _, name := range []string{"net1", TAPName("net1")} {
		if addrs, _ := netlink.AddrList(mustLink(t, name), netlink.FAMILY_ALL); len(addrs) != 0 {
			t.Errorf("%s has addresses: %v", name, addrs)
		}
	}
	checkFrames(t, "peer1", tap1)

	// The peer going down takes the carrier away.
	if err := netlink.LinkSetDown(mustLink(t, "peer1")); err != nil {
		t.Fatal(err)
	}
	await("net1's carrier off", func(s []State) bool { return s[0].Present && s[0].Wired && !s[0].Carrier })
	if err := netlink.LinkSetUp(mustLink(t, "peer1")); err != nil {
		t.Fatal(err)
	}
	await("net1's carrier on", func(s []State) bool { return s[0].Up() })

	// A redirect that goes, or passes only IPv4, is restored, and so is a
	// TAP taken down.
	tapLink := mustLink(t, TAPName("net1"))
	if err := unredirect(tapLink); err != nil {
		t.Fatal(err)
	}
	ipv4 := &netlink.MatchAll{FilterAttrs: netlink.FilterAttrs{LinkIndex: tapLink.Attrs().Index, Parent: ingressParent, Priority: priority, Handle: handle, Protocol: unix.ETH_P_IP},
		Actions: []netlink.Action{netlink.NewMirredAction(mustLink(t, "net1").Attrs().Index)}}
	if err := netlink.FilterAdd(ipv4); err != nil {
		t.Fatal(err)
	}
	if redirects(tapLink, mustLink(t, "net1")) {
		t.Fatal("an IPv4 redirect counts")
	}
	if err := netlink.LinkSetDown(tapLink); err != nil {
		t.Fatal(err)
	}
	time.Sleep(resync + time.Second)
	checkFrames(t, "peer1", tap1)

	// The TAP is known by its index: renamed, it stays wired, and another
	// TAP with its name is not taken for it.
	if err := netlink.LinkSetDown(tapLink); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(tapLink, "renamedtap"); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkAdd(&netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: TAPName("net1")}, Mode: netlink.TUNTAP_MODE_TAP}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(resync + time.Second)
	if !redirects(mustLink(t, "net1"), mustLink(t, "renamedtap")) {
		t.Fatal("net1 does not lead to its renamed TAP")
	}
	checkFrames(t, "peer1", tap1)
	if err := netlink.LinkDel(mustLink(t, TAPName("net1"))); err != nil {
		t.Fatal(err)
	}

	// A repair leaves an interface taken down as it is.
	if err := netlink.LinkSetDown(mustLink(t, "net1")); err != nil {
		t.Fatal(err)
	}
	await("net1 down", func(s []State) bool { return s[0].Present && !s[0].Carrier })
	if err := unredirect(mustLink(t, "renamedtap")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(resync + time.Second)
	if mustLink(t, "net1").Attrs().Flags&net.FlagUp != 0 || !redirects(mustLink(t, "renamedtap"), mustLink(t, "net1")) {
		t.Fatal("the repair brought net1 up, or did not restore its redirect")
	}
	if err := netlink.LinkSetUp(mustLink(t, "net1")); err != nil {
		t.Fatal(err)
	}
	await("net1 up again", func(s []State) bool { return s[0].Up() })

	// Renamed: it no longer reaches the VM.
	if err := netlink.LinkSetDown(mustLink(t, "net1")); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(mustLink(t, "net1"), "old1"); err != nil {
		t.Fatal(err)
	}
	await("net1 renamed", func(s []State) bool { return !s[0].Present })
	if own, _, _ := ours(mustLink(t, "old1")); len(own) != 0 {
		t.Fatalf("the renamed interface keeps %v", own)
	}
	if err := netlink.LinkDel(mustLink(t, "old1")); err != nil {
		t.Fatal(err)
	}
	addVeth(t, "net1", "peer1", 9500)
	await("net1 wired after the rename", func(s []State) bool { return s[0].Up() })

	// Removed, then added again.
	if err := netlink.LinkDel(mustLink(t, "net1")); err != nil {
		t.Fatal(err)
	}
	await("net1 gone", func(s []State) bool { return !s[0].Present })
	addVeth(t, "net1", "peer1", 1500)
	await("net1 wired again", func(s []State) bool { return s[0].Up() && s[0].MTU == 1500 })
	checkFrames(t, "peer1", tap1)

	// A link added later, whose clsact qdisc and filters are someone
	// else's: they stay; one that runs before the wiring's would keep
	// frames from it, so the link is wired only once that goes, alongside
	// one that runs after.
	tap2 := openTAP(t, TAPName("net2"))
	defer tap2.Close()
	addVeth(t, "tmp2", "peer2", 9500)
	tmp2 := mustLink(t, "tmp2")
	clsact := &netlink.Clsact{QdiscAttrs: netlink.QdiscAttrs{LinkIndex: tmp2.Attrs().Index, Handle: ingressParent, Parent: netlink.HANDLE_CLSACT}}
	if err := netlink.QdiscAdd(clsact); err != nil {
		t.Fatal(err)
	}
	drop := &netlink.MatchAll{FilterAttrs: netlink.FilterAttrs{LinkIndex: tmp2.Attrs().Index, Parent: netlink.HANDLE_MIN_INGRESS, Priority: 1, Protocol: unix.ETH_P_IP},
		Actions: []netlink.Action{&netlink.GenericAction{ActionAttrs: netlink.ActionAttrs{Action: netlink.TC_ACT_SHOT}}}}
	if err := netlink.FilterAdd(drop); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetDown(tmp2); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(tmp2, "net2"); err != nil {
		t.Fatal(err)
	}
	await("net2 refused", func(s []State) bool {
		return s[1].Present && !s[1].Wired && strings.Contains(s[1].Error, "runs before")
	})
	if filters, _ := netlink.FilterList(mustLink(t, "net2"), netlink.HANDLE_MIN_INGRESS); len(filters) != 1 {
		t.Fatalf("net2's filters: %v", filters)
	}
	if err := netlink.FilterDel(drop); err != nil {
		t.Fatal(err)
	}
	later := &netlink.MatchAll{FilterAttrs: netlink.FilterAttrs{LinkIndex: drop.LinkIndex, Parent: netlink.HANDLE_MIN_INGRESS, Priority: 0xc000, Protocol: unix.ETH_P_IP},
		Actions: []netlink.Action{&netlink.GenericAction{ActionAttrs: netlink.ActionAttrs{Action: netlink.TC_ACT_SHOT}}}}
	if err := netlink.FilterAdd(later); err != nil {
		t.Fatal(err)
	}
	await("net2 wired", func(s []State) bool { return s[0].Up() && s[1].Up() })
	checkFrames(t, "peer2", tap2)
	if filters, _ := netlink.FilterList(mustLink(t, "net2"), netlink.HANDLE_MIN_INGRESS); len(filters) != 2 {
		t.Fatalf("net2's filters: %v", filters)
	}

	// Its TAP gone, a port's interface no longer leads to it.
	if err := netlink.LinkDel(mustLink(t, TAPName("net2"))); err != nil {
		t.Fatal(err)
	}
	await("net2 without its TAP", func(s []State) bool { return s[1].Present && !s[1].Wired && strings.Contains(s[1].Error, "is gone") })
	if own, _, _ := ours(mustLink(t, "net2")); len(own) != 0 {
		t.Fatalf("net2 keeps %v", own)
	}

	// A wired net2 renamed net1, while net1 is absent, is unwired from
	// net2's TAP before it is wired to net1's.
	if err := netlink.LinkDel(mustLink(t, "net1")); err != nil {
		t.Fatal(err)
	}
	await("net1 gone again", func(s []State) bool { return !s[0].Present })
	if err := netlink.LinkSetDown(mustLink(t, "net2")); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(mustLink(t, "net2"), "net1"); err != nil {
		t.Fatal(err)
	}
	await("net2, now net1, wired", func(s []State) bool { return s[0].Up() && !s[1].Present })
	time.Sleep(resync + time.Second)
	checkFrames(t, "peer2", tap1)

	// Stopping removes the redirects, which would outlive the TAPs.
	cancel()
	<-ran
	if own, _, _ := ours(mustLink(t, "net1")); len(own) != 0 {
		t.Errorf("net1 keeps %v", own)
	}
}

func mustLink(t *testing.T, name string) netlink.Link {
	t.Helper()
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func addVeth(t *testing.T, name, peer string, mtu int) {
	t.Helper()
	veth := &netlink.Veth{LinkAttrs: netlink.LinkAttrs{Name: name, MTU: mtu}, PeerName: peer}
	if err := netlink.LinkAdd(veth); err != nil {
		t.Fatal(err)
	}
	// An address that the wiring removes.
	if err := netlink.AddrAdd(mustLink(t, name), &netlink.Addr{IPNet: &net.IPNet{IP: net.IPv4(192, 0, 2, 1), Mask: net.CIDRMask(24, 32)}}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{name, peer} {
		if err := netlink.LinkSetUp(mustLink(t, n)); err != nil {
			t.Fatal(err)
		}
	}
}

// openTAP attaches to a TAP, as QEMU does.
func openTAP(t *testing.T, name string) *os.File {
	t.Helper()
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		t.Fatal(err)
	}
	ifr.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
		t.Fatal(err)
	}
	return os.NewFile(uintptr(fd), name)
}

// checkFrames passes an LLDP frame from the peer to the TAP, and a frame
// back.
func checkFrames(t *testing.T, peer string, tap *os.File) {
	t.Helper()
	link := mustLink(t, peer)
	sock, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, int(htons(unix.ETH_P_ALL)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(sock) }()
	if err := unix.Bind(sock, &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ALL), Ifindex: link.Attrs().Index}); err != nil {
		t.Fatal(err)
	}
	src := link.Attrs().HardwareAddr
	// LLDP, to the nearest-bridge address, which a bridge would not pass.
	lldp := frame(net.HardwareAddr{0x01, 0x80, 0xc2, 0x00, 0x00, 0x0e}, src, 0x88cc, "lldp from "+peer)
	if err := unix.Sendto(sock, lldp, 0, &unix.SockaddrLinklayer{Ifindex: link.Attrs().Index, Halen: 6}); err != nil {
		t.Fatal(err)
	}
	if err := receive(func(b []byte) (int, error) { return tap.Read(b) }, tap.SetReadDeadline, lldp); err != nil {
		t.Fatalf("%s to its TAP: %v", peer, err)
	}
	back := frame(src, net.HardwareAddr{0x52, 0, 0, 0, 0, 1}, 0x88b5, "back to "+peer)
	if _, err := tap.Write(back); err != nil {
		t.Fatal(err)
	}
	tv := unix.NsecToTimeval(int64(200 * time.Millisecond))
	if err := unix.SetsockoptTimeval(sock, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		t.Fatal(err)
	}
	err = receive(func(b []byte) (int, error) {
		n, _, err := unix.Recvfrom(sock, b, 0)
		if errors.Is(err, unix.EAGAIN) {
			err = os.ErrDeadlineExceeded
		}
		return n, err
	}, func(time.Time) error { return nil }, back)
	if err != nil {
		t.Fatalf("the TAP to %s: %v", peer, err)
	}
}

func receive(read func([]byte) (int, error), deadline func(time.Time) error, want []byte) error {
	end := time.Now().Add(5 * time.Second)
	buf := make([]byte, 65536)
	for time.Now().Before(end) {
		_ = deadline(time.Now().Add(200 * time.Millisecond))
		n, err := read(buf)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		if err != nil {
			return err
		}
		if n >= len(want) && bytes.Equal(buf[:len(want)], want) {
			return nil
		}
	}
	return fmt.Errorf("the frame did not arrive")
}

func frame(dst, src net.HardwareAddr, ethertype uint16, payload string) []byte {
	f := append(slices.Clone([]byte(dst)), src...)
	f = binary.BigEndian.AppendUint16(f, ethertype)
	f = append(f, payload...)
	for len(f) < 60 {
		f = append(f, 0)
	}
	return f
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// TestProtocol runs the supervisor's service without the privileges to
// create TAPs: the runner learns why, and still gets the ports' states.
func TestProtocol(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root, the service would create TAPs in this network namespace")
	}
	ours, theirs, err := Pair()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.FileConn(theirs)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(context.Background(), ours, 1000, 1000, t.Logf)
	}()
	c, err := Request(conn.(*net.UnixConn), []string{"net1", "net2"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.TAPs != nil || c.Unwired == "" || !c.Unprivileged {
		t.Fatalf("TAPs %v, unwired %q, unprivileged %v", c.TAPs, c.Unwired, c.Unprivileged)
	}
	select {
	case <-c.Changed():
	case <-time.After(10 * time.Second):
		t.Fatal("no states")
	}
	if s := c.States(); len(s) != 2 || s[0].Port != "net1" || s[1].Port != "net2" {
		t.Fatalf("%+v", s)
	}
	// The runner going ends the service.
	c.Close()
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not end")
	}
}

func TestServeRejectsInvalidRequest(t *testing.T) {
	// As root, the service would quiet this namespace's interfaces.
	if os.Geteuid() == 0 && !inNetns(t) {
		return
	}
	ours, theirs, err := Pair()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.FileConn(theirs)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var logged []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		Serve(context.Background(), ours, 1000, 1000, func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) })
	}()
	if _, err := conn.Write([]byte(`{"ports":["eth0"]}`)); err != nil {
		t.Fatal(err)
	}
	<-done
	if len(logged) != 1 || !strings.Contains(logged[0], "invalid link request") {
		t.Fatal(logged)
	}
}

func TestOneSupervisorPerNamespace(t *testing.T) {
	first, err := lockNamespace()
	if err != nil {
		t.Skipf("the namespace's lock is taken: %v", err)
	}
	if _, err := lockNamespace(); err == nil || !strings.Contains(err.Error(), "another ogvm run") {
		t.Fatalf("a second lock: %v", err)
	}
	_ = first.Close()
	again, err := lockNamespace()
	if err != nil {
		t.Fatal("not released:", err)
	}
	_ = again.Close()
}

// TestRenameBetweenPorts renames a wired net2 to net1, with both TAPs in
// place: one pass unwires it from net2's TAP before wiring it to net1's.
func TestRenameBetweenPorts(t *testing.T) {
	if !inNetns(t) {
		return
	}
	ports := []string{"net1", "net2"}
	taps, err := CreateTAPs(ports, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	w := New(ports, nil, taps, t.Logf)
	addVeth(t, "net2", "peer2", 1500)
	if s, err := w.Reconcile(); err != nil || !s[1].Wired {
		t.Fatal(s, err)
	}
	link := mustLink(t, "net2")
	if err := netlink.LinkSetDown(link); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(link, "net1"); err != nil {
		t.Fatal(err)
	}
	s, err := w.Reconcile()
	if err != nil || !s[0].Wired || s[1].Present {
		t.Fatal(s, err)
	}
	tap1, tap2 := mustLink(t, TAPName("net1")), mustLink(t, TAPName("net2"))
	link = mustLink(t, "net1")
	if !redirects(link, tap1) || !redirects(tap1, link) {
		t.Fatal("net1 is not wired to its TAP")
	}
	if own, _, _ := ours(tap2); len(own) != 0 {
		t.Fatalf("net2's TAP still leads somewhere: %v", own)
	}

	// A TAP renamed after a port is still no port's link.
	if err := netlink.LinkSetDown(tap2); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetName(tap2, "net2"); err != nil {
		t.Fatal(err)
	}
	s, err = w.Reconcile()
	if err != nil || s[1].Present || !s[0].Wired {
		t.Fatal(s, err)
	}
	if own, _, _ := ours(tap2); len(own) != 0 {
		t.Fatalf("the renamed TAP was wired: %v", own)
	}
}

// TestQuiesce keeps the container's stack off interfaces that may be
// ports, before the runner says which are.
func TestQuiesce(t *testing.T) {
	if !inNetns(t) {
		return
	}
	addVeth(t, "net3", "peer3", 1500)
	addVeth(t, "eth5", "peer5", 1500)
	addVeth(t, "net4", "peer4", 1500)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		quiesce(ctx, []string{"net1", "net2", "net3"})
	}()
	time.Sleep(time.Second)
	cancel()
	<-done
	if addrs, _ := netlink.AddrList(mustLink(t, "net3"), netlink.FAMILY_ALL); len(addrs) != 0 {
		t.Fatalf("net3 keeps %v", addrs)
	}
	for _, name := range []string{"eth5", "net4"} {
		if addrs, _ := netlink.AddrList(mustLink(t, name), netlink.FAMILY_V4); len(addrs) != 1 {
			t.Fatalf("%s, not a port, has %v", name, addrs)
		}
	}
}

func TestLockTakenOnRequest(t *testing.T) {
	if os.Geteuid() == 0 && !inNetns(t) {
		return
	}
	other, err := lockNamespace()
	if err != nil {
		t.Skipf("the namespace's lock is taken: %v", err)
	}
	ours, theirs, err := Pair()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.FileConn(theirs)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(context.Background(), ours, 1000, 1000, t.Logf)
	}()
	time.Sleep(200 * time.Millisecond)
	_ = other.Close()
	c, err := Request(conn.(*net.UnixConn), []string{"net1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Without privileges, TAPs fail, but not for the lock.
	if strings.Contains(c.Unwired, "another ogvm run") {
		t.Fatal(c.Unwired)
	}
	c.Close()
	<-served
}

// TestQuietOnceLocked has the runner say hello while another holds the
// namespace's lock: the expected ports are quieted once the lock is free,
// before the runner asks for TAPs.
func TestQuietOnceLocked(t *testing.T) {
	if !inNetns(t) {
		return
	}
	addVeth(t, "net1", "peer1", 1500)
	other, err := lockNamespace()
	if err != nil {
		t.Fatal(err)
	}
	ours, theirs, err := Pair()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.FileConn(theirs)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		Serve(context.Background(), ours, 0, 0, t.Logf)
	}()
	if err := Hello(conn.(*net.UnixConn), []string{"net1"}, true); err != nil {
		t.Fatal(err)
	}
	addrs := func() int {
		list, _ := netlink.AddrList(mustLink(t, "net1"), netlink.FAMILY_V4)
		return len(list)
	}
	time.Sleep(500 * time.Millisecond)
	if addrs() != 1 {
		t.Fatal("quieted without the lock")
	}
	_ = other.Close()
	for end := time.Now().Add(5 * time.Second); addrs() != 0; {
		if time.Now().After(end) {
			t.Fatal("not quieted once the lock was free")
		}
		time.Sleep(100 * time.Millisecond)
	}
	c, err := Request(conn.(*net.UnixConn), []string{"net1"}, nil)
	if err != nil || c.TAPs == nil {
		t.Fatal(c, err)
	}
	c.Close()
	<-served
}

func TestNoteIgnored(t *testing.T) {
	var logged []string
	w := New([]string{"net1", "net2"}, map[string]string{"net3": "OGVM_NET3_LINK=nat"}, nil, func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	})
	link := func(name string) netlink.Link { return &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: name}} }
	both := map[string]netlink.Link{"net1": link("net1"), "net3": link("net3"), "eth1": link("eth1")}
	w.noteOthers(both)
	w.noteOthers(both)
	want := []string{
		"warning: the interface eth1 is not connected to the VM: only interfaces named after its ports (net1, net2) are",
		"warning: the interface net3 is not connected to the VM: OGVM_NET3_LINK=nat",
	}
	if strings.Join(logged, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", logged)
	}
	if checkIgnored([]string{"net1"}, map[string]string{"net1": "x"}) == nil || checkIgnored([]string{"net1"}, map[string]string{"eth0": "x"}) == nil {
		t.Fatal("invalid ignored ports accepted")
	}
}
