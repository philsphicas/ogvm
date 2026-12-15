package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/model"
)

func TestWire(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	r, _ := testRunner(t, map[string]string{"OGVM_NET3_LINK": "nat"})
	mach := &machine{model: m}
	if err := r.wire(mach); err != nil {
		t.Fatal(err)
	}
	if len(mach.ports) != 3 || mach.ports[0].linked || !mach.ports[2].linked || mach.ports[2].backend.NAT == nil ||
		mach.ports[2].backend.NAT.Subnet.String() != "10.0.4.0/24" || mach.ports[2].link != "NAT 10.0.4.0/24" {
		t.Fatalf("%+v", mach.ports)
	}
	r, _ = testRunner(t, map[string]string{"OGVM_NET4_LINK": "nat"})
	if err := r.wire(&machine{model: m}); err == nil || !strings.Contains(err.Error(), "net1-net3") {
		t.Fatal(err)
	}
	r, _ = testRunner(t, map[string]string{"OGVM_NET1_LINK": "tap:ogvm-missing0"})
	if err := r.wire(&machine{model: m}); err == nil || !strings.Contains(err.Error(), "there is no interface ogvm-missing0") {
		t.Fatal(err)
	}
	r, _ = testRunner(t, map[string]string{"OGVM_NET1_LINK": "tap:lo"})
	if err := r.wire(&machine{model: m}); err == nil || !strings.Contains(err.Error(), "lo is not a TAP") {
		t.Fatal(err)
	}
}

func TestWireForwardInUse(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = l.Close() }()
	port := l.Addr().(*net.TCPAddr).Port
	m, _ := model.Lookup("OM2248-10G")
	r, _ := testRunner(t, map[string]string{"OGVM_NET1_LINK": fmt.Sprintf("nat:ssh=%d", port)})
	if err := r.wire(&machine{model: m}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("cannot forward host port %d", port)) {
		t.Fatal(err)
	}
}

func TestTAPAccess(t *testing.T) {
	for _, tc := range []struct {
		owner, group int64
		want         bool
	}{
		{-1, -1, true},   // anyone
		{1000, -1, true}, // the owner
		{1001, -1, false},
		{-1, 50, true}, // a member of the group
		{-1, 51, false},
		{1000, 50, true}, // both must match
		{1000, 51, false},
		{1001, 50, false},
	} {
		if got := tapAccess(tc.owner, tc.group, 1000, 100, []int{50}); got != tc.want {
			t.Errorf("owner %d, group %d: %v", tc.owner, tc.group, got)
		}
	}
}

func TestSetCarrier(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	r, _ := testRunner(t, map[string]string{"OGVM_NET1_LINK": "nat", "OGVM_NET3_LINK": "nat"})
	mach := &machine{model: m, vm: testVM()}
	if err := r.wire(mach); err != nil {
		t.Fatal(err)
	}
	links := map[string]bool{}
	call := func(command string, arguments any) (json.RawMessage, error) {
		args := arguments.(map[string]any)
		if command != "set_link" {
			t.Fatalf("%s %v", command, args)
		}
		links[args["name"].(string)] = args["up"].(bool)
		return nil, nil
	}
	check := func(want map[string]bool) {
		t.Helper()
		if fmt.Sprint(links) != fmt.Sprint(want) {
			t.Fatalf("links %v, want %v", links, want)
		}
		for i, p := range mach.portStatus() {
			if p.Carrier != want[fmt.Sprintf("nic%d", i)] {
				t.Fatalf("status %+v", p)
			}
		}
	}
	// Until provisioning is done, no port has carrier.
	mach.provisioned = false
	if err := r.setCarrier(mach, call); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"nic0": false, "nic1": false, "nic2": false})
	mach.provisioned = true
	if err := r.setCarrier(mach, call); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"nic0": true, "nic1": false, "nic2": true})
	r.clearCarrier(mach)
	for _, p := range mach.portStatus() {
		if p.Carrier {
			t.Fatalf("%+v", p)
		}
	}
	failing := func(string, any) (json.RawMessage, error) { return nil, errors.New("QMP gone") }
	if err := r.setCarrier(mach, failing); err == nil || err.Error() != "QMP gone" {
		t.Fatal(err)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{"tap0": "tap0", "lab+1": "lab+1", "t;echo${IFS}X;#": `'t;echo${IFS}X;#'`, "a'b": `'a'\''b'`} {
		if got := shellQuote(in); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
}
