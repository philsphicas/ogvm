package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/provision"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/vmdir"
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
	// Without a hold, linked ports have carrier from the start.
	mach.provisioned = false
	if err := r.setCarrier(mach, call); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"nic0": true, "nic1": false, "nic2": true})
	// The held port has none until provisioning is done.
	mach.hold = "net3"
	if err := r.setCarrier(mach, call); err != nil {
		t.Fatal(err)
	}
	check(map[string]bool{"nic0": true, "nic1": false, "nic2": false})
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

func TestApplyLinks(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	r, log := testRunner(t, map[string]string{})
	mach := &machine{model: m, vm: testVM()}
	r.inContainer = true
	mach.ports = []port{{name: "net1"}, {name: "net2"}, {name: "net3"}}
	states := func(s ...netwire.State) []netwire.State {
		all := []netwire.State{{Port: "net1"}, {Port: "net2"}, {Port: "net3"}}
		for _, st := range s {
			all[st.Port[3]-'1'] = st
		}
		return all
	}
	step := func(wired bool, want string, s ...netwire.State) {
		t.Helper()
		log.Reset()
		r.applyLinks(mach, states(s...), wired, "that needs privileges")
		if got := strings.TrimSpace(log.String()); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	step(true, "")
	mach.hold = "net3"
	step(true, "ogvm: net2: linked to the container's net2 (MTU 9500)\nogvm: net3: linked to the container's net3 (MTU 1500); carrier once first-boot provisioning is done",
		netwire.State{Port: "net2", Present: true, Wired: true, Carrier: true, MTU: 9500},
		netwire.State{Port: "net3", Present: true, Wired: true, Carrier: true, MTU: 1500})
	if !mach.ports[1].linked || mach.ports[0].linked || mach.ports[1].link != "the container's net2, MTU 9500" {
		t.Fatalf("%+v", mach.ports)
	}
	step(true, "ogvm: net3: the container's net3 is gone",
		netwire.State{Port: "net2", Present: true, Wired: true, Carrier: true, MTU: 9500})
	mach.provisioned = true
	step(true, "ogvm: net2: the link's peer is down", netwire.State{Port: "net2", Present: true, Wired: true, MTU: 9500})
	if mach.ports[1].linked {
		t.Fatal("linked without carrier")
	}
	step(true, "ogvm: net2: the container's net2 is gone")
	if mach.ports[1].link != "" {
		t.Fatal(mach.ports[1].link)
	}
	step(true, "ogvm: warning: net3: cannot wire the container's net3: boom",
		netwire.State{Port: "net3", Present: true, Error: "boom"})
	step(false, "ogvm: warning: the container has a link net1, but it cannot be wired to the VM: that needs privileges",
		netwire.State{Port: "net1", Present: true, Carrier: true}, netwire.State{Port: "net3", Present: true, Error: "boom"})
	if mach.ports[0].linked {
		t.Fatal("an unwired link has carrier")
	}
}

func TestContainerBackendsFollowTheTAP(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip(err)
	}
	mach := &machine{links: &netwire.Client{}, ports: []port{
		{name: "net1", backend: qemu.Backend{TAP: "ogvm-net1"}},
		{name: "net2", backend: qemu.Backend{TAP: "ogvm-net2"}, tapIndex: lo.Index},
		{name: "net3", backend: qemu.Backend{TAP: "ogvm-net3"}, tapIndex: 1 << 30},
	}}
	got := mach.backends()
	// Its index unknown: the name it was made with; renamed: its name now;
	// gone: no backend.
	if got[0].TAP != "ogvm-net1" || got[1].TAP != "lo" || got[2].TAP != "" {
		t.Fatalf("%+v", got)
	}
}

func TestHelloOnlyForAValidStart(t *testing.T) {
	// Any free ports, for the NAT port's forwards.
	saved := containerForwards
	defer func() { containerForwards = saved }()
	containerForwards = []qemu.Forward{{Host: 0, Guest: 22}, {Host: 0, Guest: 443}}
	for _, tc := range []struct {
		env map[string]string
		// ports are those the hello names; empty for no hello.
		ports string
	}{
		// The NAT port's interface is left alone.
		{map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET3_LINK": "nat"}, `"ports":["net1","net2"]`},
		{map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET4_LINK": "nat"}, ""},
		{map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET1_GATEWAY": "10.0.0.1"}, ""},
		{map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET1_GATEWAY": "10.0.0.1", "OGVM_ROOT_PASSWORD": ""}, `"ports":["net1","net2","net3"]`},
		{map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_HOSTNAME": "-og1"}, ""},
		{map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_ROOT_PASSWORD": "a\x01b"}, ""},
	} {
		supervisor, theirs, err := netwire.Pair()
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.FileConn(theirs)
		_ = theirs.Close()
		if err != nil {
			t.Fatal(err)
		}
		r, _ := testRunner(t, tc.env)
		r.inContainer = true
		r.links = conn.(*net.UnixConn)
		r.hello()
		_ = r.links.Close()
		buf := make([]byte, 4096)
		n, _ := supervisor.Read(buf)
		_ = supervisor.Close()
		if got := string(buf[:max(n, 0)]); tc.ports == "" && got != "" || tc.ports != "" && !strings.Contains(got, tc.ports) {
			t.Errorf("%v: hello %q", tc.env, buf[:n])
		}
	}
}

func TestPrepareChecksPortsFirst(t *testing.T) {
	for env, want := range map[string]string{
		"OGVM_NET4_ADDR":    "net1-net3",
		"OGVM_NET1_GATEWAY": "needs OGVM_NET1_ADDR",
		config.EnvHostname:  "not a valid hostname",
	} {
		r, _ := testRunner(t, map[string]string{config.EnvModel: "OM2248-10G", env: "10.0.0.1"})
		if _, err := r.prepare(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", env, err)
		}
		if entries, _ := os.ReadDir(r.dir); len(entries) != 0 {
			t.Errorf("%s: prepared %v", env, entries)
		}
	}
	// A startup config that cannot be read, or is for another model.
	for value, want := range map[string]string{
		filepath.Join(t.TempDir(), "missing.cfg"):                   config.EnvStartupConfig,
		"SKU=\"OM2216\"\nogcli update services/lldp <<'END'\nEND\n": "this VM is a OM2248-10G",
	} {
		r, _ := testRunner(t, map[string]string{config.EnvModel: "OM2248-10G", config.EnvStartupConfig: value})
		if _, err := r.prepare(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.20q: %v", value, err)
		}
		if entries, _ := os.ReadDir(r.dir); len(entries) != 0 {
			t.Errorf("%.20q: prepared %v", value, entries)
		}
	}
	// A node name that cannot be the hostname, without OGVM_HOSTNAME.
	r, _ := testRunner(t, map[string]string{config.EnvModel: "OM2248-10G"})
	r.node = "my_vm"
	if _, err := r.prepare(context.Background()); err == nil || !strings.Contains(err.Error(), config.EnvHostname) {
		t.Fatal(err)
	}
}

func TestIgnoredAddressingNotes(t *testing.T) {
	vm := testVM()
	vm.Provisioning.Addresses = []vmdir.Address{{Port: "net3", Address: "10.0.1.2/30", Gateway: "10.0.1.1", Applied: true}}
	for _, tc := range []struct {
		env  map[string]string
		note bool
	}{
		{map[string]string{}, false},
		{map[string]string{"OGVM_NET3_ADDR": "10.0.1.2/30", "OGVM_NET3_GATEWAY": "10.0.1.1"}, false},
		{map[string]string{"OGVM_NET3_ADDR": "10.0.1.2/30"}, true},
		{map[string]string{"OGVM_NET1_ADDR": "bad"}, true},
		{map[string]string{"OGVM_NET1_GATEWAY": "10.0.0.1"}, true},
		{map[string]string{"OGVM_NET3_ADDR": "10.0.1.2/30", "OGVM_NET3_GATEWAY": "10.0.1.1", "OGVM_NET1_GATEWAY": "x"}, true},
	} {
		r, log := testRunner(t, tc.env)
		if err := r.checkIdentity(vm); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(log.String(), "OGVM_NETn_ADDR and _GATEWAY are ignored"); got != tc.note {
			t.Errorf("%v: note %v: %s", tc.env, got, log.String())
		}
	}
}

func TestPlanAddresses(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	recordedAddr := []vmdir.Address{{Port: "net3", Address: "10.0.1.2/30", Gateway: "10.0.1.1"}}
	for name, tc := range map[string]struct {
		env      map[string]string
		progress vmdir.Provisioning
		want     string // the planned addresses, or the error
	}{
		"pending, from the environment": {map[string]string{"OGVM_NET1_ADDR": "172.16.0.5/24", "OGVM_NET3_ADDR": "10.0.1.2/30", "OGVM_NET3_GATEWAY": "10.0.1.1"},
			vmdir.Provisioning{RootPassword: "Opengear1"}, "[net1 172.16.0.5/24 net3 10.0.1.2/30 via 10.0.1.1]"},
		"pending, invalid": {map[string]string{"OGVM_NET3_GATEWAY": "10.0.1.1"},
			vmdir.Provisioning{RootPassword: "Opengear1"}, "error: OGVM_NET3_GATEWAY=10.0.1.1 needs OGVM_NET3_ADDR"},
		"recorded: a changed request is ignored": {map[string]string{"OGVM_NET1_ADDR": "bad"},
			vmdir.Provisioning{RootPassword: "Opengear1", Addresses: recordedAddr}, "[]"},
		"done": {map[string]string{"OGVM_NET1_ADDR": "172.16.0.5/24"},
			vmdir.Provisioning{RootPassword: "Opengear1", AddressesDone: true}, "[]"},
	} {
		r, _ := testRunner(t, tc.env)
		mach := &machine{model: m, vm: &vmdir.VM{Provisioning: tc.progress}}
		got := ""
		if err := r.planProvisioning(mach); err != nil {
			got = "error: " + err.Error()
		} else {
			got = fmt.Sprint(mach.plan.Addresses)
			if mach.plan.FactoryStatic != "net3" {
				t.Errorf("%s: factory-static port %q", name, mach.plan.FactoryStatic)
			}
		}
		if !strings.HasPrefix(got, tc.want) {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
}

func TestProgressRecords(t *testing.T) {
	p := vmdir.Provisioning{RootPassword: "Opengear1", Addresses: []vmdir.Address{
		{Port: "net3", Address: "10.0.1.2/30", Gateway: "10.0.1.1", Applied: true}, {Port: "net1", Address: "172.16.0.5/24"}}}
	progress := progressOf(p)
	if len(progress.Addresses) != 2 || !progress.Addresses[0].Applied || progress.Addresses[0].Gateway.String() != "10.0.1.1" ||
		progress.Addresses[1].Applied || progress.Addresses[1].Gateway.IsValid() || progress.AddressesDone {
		t.Fatalf("%+v", progress)
	}
	progress.Addresses[1].Applied, progress.AddressesDone = true, true
	if got := recorded(p, progress); !got.AddressesDone || !got.Addresses[1].Applied || got.Addresses[1].Gateway != "" ||
		got.Addresses[0] != p.Addresses[0] || got.RootPassword != "Opengear1" {
		t.Fatalf("%+v", got)
	}
	// Once complete, only the password goes.
	progress.Complete = true
	if got := recorded(p, progress); !got.Complete || got.RootPassword != "" || len(got.Addresses) != 2 {
		t.Fatalf("%+v", got)
	}
}

func TestAddressingIgnoredWithOptOut(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	for _, env := range []map[string]string{{"OGVM_NET1_ADDR": "10.0.0.2/24"}, {"OGVM_NET1_ADDR": "bad"}, {"OGVM_NET1_GATEWAY": "10.0.0.1"}} {
		env[config.EnvRootPassword] = ""
		r, log := testRunner(t, env)
		// A directory that cannot be saved to: the note comes first.
		mach := &machine{model: m, vm: &vmdir.VM{}}
		_ = r.planProvisioning(mach)
		if !strings.Contains(log.String(), ignoredWithOptOut) {
			t.Errorf("%v: %s", env, log.String())
		}
	}
}

func TestPendingAddressingNotes(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	recorded := []vmdir.Address{{Port: "net3", Address: "10.0.1.2/30", Gateway: "10.0.1.1"}}
	for _, tc := range []struct {
		env  map[string]string
		note bool
	}{
		{map[string]string{"OGVM_NET3_ADDR": "10.0.1.2/30", "OGVM_NET3_GATEWAY": "10.0.1.1"}, false},
		{map[string]string{"OGVM_NET3_ADDR": "10.0.9.2/30"}, true},
		{map[string]string{"OGVM_NET1_ADDR": "bad"}, true},
		{map[string]string{}, false},
	} {
		r, log := testRunner(t, tc.env)
		mach := &machine{model: m, vm: &vmdir.VM{Provisioning: vmdir.Provisioning{RootPassword: "Opengear1", Addresses: recorded}}}
		if err := r.planProvisioning(mach); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(log.String(), "already gives net3 10.0.1.2/30 via 10.0.1.1"); got != tc.note {
			t.Errorf("%v: note %v: %s", tc.env, got, log.String())
		}
	}
	// Done, with no addresses, and the hostname or logout still to do.
	r, log := testRunner(t, map[string]string{"OGVM_NET1_GATEWAY": "10.0.0.1"})
	mach := &machine{model: m, vm: &vmdir.VM{Provisioning: vmdir.Provisioning{RootPassword: "Opengear1", AddressesDone: true}}}
	if err := r.planProvisioning(mach); err != nil || !strings.Contains(log.String(), "already gives no static addresses") {
		t.Fatal(err, log.String())
	}
}

func TestCarrierHold(t *testing.T) {
	addr := func(port string) provision.Address {
		return provision.Address{Port: port, Prefix: netip.MustParsePrefix("10.0.1.2/30")}
	}
	recorded := func(port string) []vmdir.Address { return []vmdir.Address{{Port: port, Address: "10.0.1.2/30"}} }
	for _, tc := range []struct {
		name string
		p    vmdir.Provisioning
		plan provision.Plan
		want string
	}{
		{"no addresses", vmdir.Provisioning{}, provision.Plan{}, ""},
		{"another port's", vmdir.Provisioning{}, provision.Plan{Addresses: []provision.Address{addr("net1")}}, ""},
		{"the factory port's", vmdir.Provisioning{}, provision.Plan{Addresses: []provision.Address{addr("net1"), addr("net3")}}, "net3"},
		{"recorded, over the plan", vmdir.Provisioning{Addresses: recorded("net1")}, provision.Plan{Addresses: []provision.Address{addr("net3")}}, ""},
		{"recorded for it", vmdir.Provisioning{Addresses: recorded("net3")}, provision.Plan{}, "net3"},
		{"applied to it", vmdir.Provisioning{Addresses: []vmdir.Address{{Port: "net3", Address: "10.0.1.2/30", Applied: true}, {Port: "net1", Address: "10.0.1.6/30"}}}, provision.Plan{}, ""},
		{"addresses done", vmdir.Provisioning{Addresses: recorded("net3"), AddressesDone: true}, provision.Plan{}, ""},
		{"complete", vmdir.Provisioning{Complete: true}, provision.Plan{Addresses: []provision.Address{addr("net3")}}, ""},
	} {
		if got := carrierHold(tc.p, tc.plan, "net3"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestWireContainerNAT(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	env := map[string]string{"OGVM_NET3_LINK": "nat"}
	r, _ := testRunner(t, env)
	r.inContainer = true
	var err error
	if r.settings, _, err = config.Parse(env, true); err != nil {
		t.Fatal(err)
	}
	// Taken: the error says which port.
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = l.Close() }()
	taken := l.Addr().(*net.TCPAddr).Port
	saved := containerForwards
	defer func() { containerForwards = saved }()
	containerForwards = []qemu.Forward{{Host: taken, Guest: 22}, {Host: 443, Guest: 443}}
	if err := r.wire(&machine{model: m}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("OGVM_NET3_LINK: QEMU, as UID %d, cannot listen on the container's TCP port %d", os.Getuid(), taken)) {
		t.Fatal(err)
	}
	free := func() int {
		l, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		return l.Addr().(*net.TCPAddr).Port
	}
	ssh, https := free(), free()
	containerForwards = []qemu.Forward{{Host: ssh, Guest: 22}, {Host: https, Guest: 443}}
	mach := &machine{model: m}
	if err := r.wire(mach); err != nil {
		t.Fatal(err)
	}
	defer mach.links.Close()
	nat := mach.ports[2].backend.NAT
	if nat == nil || nat.Listen != netip.IPv4Unspecified() || nat.Subnet.String() != "10.0.4.0/24" || !mach.ports[2].linked ||
		mach.ports[2].link != fmt.Sprintf("NAT 10.0.4.0/24, SSH on the container's port %d, HTTPS on its port %d", ssh, https) {
		t.Fatalf("%+v", mach.ports[2])
	}
	if mach.ports[0].backend.NAT != nil || mach.ports[0].linked {
		t.Fatalf("%+v", mach.ports[0])
	}
}

func TestNothingWhenNATCannotListen(t *testing.T) {
	l, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = l.Close() }()
	saved := containerForwards
	defer func() { containerForwards = saved }()
	containerForwards = []qemu.Forward{{Host: l.Addr().(*net.TCPAddr).Port, Guest: 22}, {Host: 443, Guest: 443}}
	supervisor, theirs, err := netwire.Pair()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = supervisor.Close() }()
	conn, err := net.FileConn(theirs)
	_ = theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	r, _ := testRunner(t, map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET3_LINK": "nat"})
	r.inContainer = true
	r.links = conn.(*net.UnixConn)
	r.hello()
	_ = r.links.Close()
	if n, _ := supervisor.Read(make([]byte, 4096)); n > 0 {
		t.Fatal("hello sent for a start that will fail")
	}
	// Nor is anything prepared.
	r.links = nil
	if _, err := r.prepare(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot listen on the container's TCP port") {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(r.dir); len(entries) != 0 {
		t.Fatalf("prepared %v", entries)
	}
}

func TestOverlapping(t *testing.T) {
	addr := func(s string) net.Addr {
		ip, n, _ := net.ParseCIDR(s)
		n.IP = ip
		return n
	}
	addrs := []net.Addr{addr("127.0.0.1/8"), addr("fe80::1/64"), addr("10.0.0.5/16")}
	if got := overlapping(netip.MustParsePrefix("10.0.4.0/24"), addrs); got != "10.0.0.5/16" {
		t.Fatal(got)
	}
	if got := overlapping(netip.MustParsePrefix("10.1.4.0/24"), addrs); got != "" {
		t.Fatal(got)
	}
}

func TestLinksBesideNAT(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	r, _ := testRunner(t, map[string]string{})
	r.inContainer = true
	nat := qemu.Backend{NAT: &qemu.NAT{Subnet: qemu.NATSubnet(0)}}
	mach := &machine{model: m, vm: testVM(), provisioned: true,
		ports: []port{{name: "net1", backend: nat, linked: true}, {name: "net2"}, {name: "net3"}}}
	// The supervisor follows only the other ports, net2 and net3.
	if !r.applyLinks(mach, []netwire.State{{Port: "net2"}, {Port: "net3", Present: true, Wired: true, Carrier: true, MTU: 1500}}, true, "") {
		t.Fatal("no change")
	}
	if !mach.ports[0].linked || mach.ports[0].backend.NAT == nil || mach.ports[1].linked || !mach.ports[2].linked {
		t.Fatalf("%+v", mach.ports)
	}
	links := map[string]bool{}
	call := func(_ string, arguments any) (json.RawMessage, error) {
		args := arguments.(map[string]any)
		links[args["name"].(string)] = args["up"].(bool)
		return nil, nil
	}
	if err := r.setCarrier(mach, call); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(links) != "map[nic0:true nic1:false nic2:true]" {
		t.Fatal(links)
	}
}
