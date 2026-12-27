package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/provision"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

func TestSetCarrier(t *testing.T) {
	r, _ := testRunner(t, nil)
	mach := &machine{ports: []port{{name: "net1", linked: true}, {name: "net2"}, {name: "net3", linked: true}}}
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

func TestApplyLinks(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	r, log := testRunner(t, map[string]string{})
	mach := &machine{model: m, vm: testVM()}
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

func TestPrivateNetwork(t *testing.T) {
	for _, tc := range []struct {
		model, via string
		making     bool
	}{
		{"OM2248", "net2", false},
		{"OM2248-10G", "net3", false},
		{"CM8148-10G", "net4", false},
		{"OM2248-10G", "", true},
	} {
		r, log := testRunner(t, nil)
		mod, err := model.Lookup(tc.model)
		if err != nil {
			t.Fatal(err)
		}
		m := &machine{model: mod, vm: &vmdir.VM{}, making: tc.making}
		if err := r.wire(m); err != nil {
			t.Fatal(err)
		}
		m.links.Close()
		m.vm.Provisioning.AddressesDone = true
		if got := m.carrierHold(); got != tc.via {
			t.Fatalf("%s during setup: held %q, want %q", tc.model, got, tc.via)
		}
		m.vm.Provisioning.Complete = true
		if got := m.carrierHold(); got != "" {
			t.Fatalf("%s after setup: still holding %q", tc.model, got)
		}
		// A container link appearing later cannot displace the private network.
		states := make([]netwire.State, len(m.ports))
		for i, p := range m.ports {
			states[i] = netwire.State{Port: p.name, Present: true, Carrier: true}
		}
		r.applyLinks(m, states, false, m.links.Unwired)
		if m.accessPort != tc.via || tc.via != "" && !strings.Contains(log.String(), "link "+tc.via+", but it cannot be wired") {
			t.Fatalf("%+v: access via %q, log %q", tc, m.accessPort, log)
		}
		for _, p := range m.ports {
			want := p.name == tc.via
			if p.backend.Private.IsValid() != want || p.linked != want || p.backend.TAP != "" {
				t.Fatalf("%+v: %+v", tc, p)
			}
		}
	}
}

func TestPrivateSubnetAvoidsStaticAddresses(t *testing.T) {
	m := &machine{vm: &vmdir.VM{}}
	m.plan.Addresses = []provision.Address{
		{Port: "net3", Prefix: netip.MustParsePrefix("10.0.2.2/24")},
		{Port: "net1", Prefix: netip.MustParsePrefix("10.0.1.5/16"), Gateway: netip.MustParseAddr("10.0.3.2")},
	}
	want := netip.MustParsePrefix("10.0.4.0/24")
	if got := m.privateSubnet(); got != want {
		t.Fatalf("first boot: %s, want %s", got, want)
	}
	m.vm.Provisioning = recorded(vmdir.Provisioning{}, provision.Progress{Complete: true, Addresses: m.plan.Addresses})
	m.plan = provision.Plan{}
	if got := m.privateSubnet(); got != want {
		t.Fatalf("restart: %s, want %s", got, want)
	}
}

func TestServeAccess(t *testing.T) {
	r, log := testRunner(t, nil)
	m := &machine{vm: testVM(), accessPort: "net3", provisioned: true}
	m.vm.Provisioning.DefaultPassword = true
	loopback := func() net.Listener {
		l, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		return l
	}
	front, guest := loopback(), loopback()
	saved := listenAccess
	t.Cleanup(func() { listenAccess = saved })
	listenAccess = func(port int) (net.Listener, error) {
		if port == 443 {
			return front, nil
		}
		return saved(port) // SSH is already in use.
	}
	call := func(command string, arguments any) (json.RawMessage, error) {
		if arguments.(map[string]string)["command-line"] == "info usernet" {
			return json.Marshal(fmt.Sprintf("TCP[HOST_FORWARD] 42 127.0.0.1 %d 10.0.2.15 443 0 0", guest.Addr().(*net.TCPAddr).Port))
		}
		return json.Marshal("")
	}
	stop := r.serveAccess(t.Context(), m, call)
	want := vmdir.Access{Via: "net3", HTTPS: 443, User: "root", InitialPassword: config.DefaultRootPassword}
	if a := r.status.Access; a == nil || *a != want || !strings.Contains(log.String(), "cannot listen on container port 22") ||
		!strings.Contains(log.String(), want.String()) {
		t.Fatalf("access %+v, log %q", a, log)
	}
	client, err := net.DialTimeout("tcp4", front.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	until := time.Now().Add(5 * time.Second)
	client.SetDeadline(until)
	_ = guest.(*net.TCPListener).SetDeadline(until)
	server, err := guest.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	server.SetDeadline(until)
	// Half-closing a request must not lose its reply.
	io.WriteString(client, "request")
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(server); err != nil || string(got) != "request" {
		t.Fatalf("request %q, %v", got, err)
	}
	io.WriteString(server, "reply")
	reply := make([]byte, 5)
	if _, err := io.ReadFull(client, reply); err != nil || string(reply) != "reply" {
		t.Fatalf("reply %q, %v", reply, err)
	}
	// Keep the remaining slots busy, then check that the next client is
	// turned away even though the listener is still open.
	for range maxAccessClients - 1 {
		c, err := net.DialTimeout("tcp4", front.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		g, err := guest.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { g.Close() })
	}
	extra, err := net.DialTimeout("tcp4", front.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer extra.Close()
	extra.SetDeadline(until)
	if _, err := extra.Read(reply); !errors.Is(err, io.EOF) {
		t.Fatalf("excess connection: %v", err)
	}
	// A reboot tears down even a connection still waiting for the guest.
	stop()
	if _, err := client.Read(reply); !errors.Is(err, io.EOF) || r.status.Access != nil {
		t.Fatalf("after stop: %v, access %+v", err, r.status.Access)
	}
}

func TestHelloOnlyForAValidStart(t *testing.T) {
	// Golden images, being made and made: hello reads only their records.
	golden := func(g *vmdir.Golden) string {
		dir := t.TempDir()
		vm := testVM()
		vm.Schema, vm.ID, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", "om2200"
		vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 2048}
		vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
		vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), BIOSSHA256: strings.Repeat("0", 64)}
		vm.Provisioning, vm.Golden = vmdir.Provisioning{OptedOut: true, Complete: true}, g
		if err := vm.Save(dir); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	making := golden(&vmdir.Golden{State: vmdir.GoldenMaking})
	made := golden(&vmdir.Golden{State: vmdir.GoldenMade, Made: time.Unix(1, 0).UTC(), DiskSHA256: strings.Repeat("1", 64), TPMSHA256: strings.Repeat("2", 64)})
	// A VM whose TPM state is missing.
	noTPM := golden(nil)
	vm, err := vmdir.Load(noTPM)
	if err != nil {
		t.Fatal(err)
	}
	vm.TPMInitialized = true
	if err := vm.Save(noTPM); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dir   string
		env   map[string]string
		hello bool
	}{
		{making, nil, false},
		{noTPM, nil, false},
		{"", map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET3_ADDR": "10.0.0.2/30"}, true},
		{"", map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET4_ADDR": "10.0.0.2/30"}, false},
		{"", map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET1_GATEWAY": "10.0.0.1"}, false},
		{"", map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_NET1_GATEWAY": "10.0.0.1", "OGVM_ROOT_PASSWORD": ""}, true},
		{"", map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_HOSTNAME": "-og1"}, false},
		{"", map[string]string{"OGVM_MODEL": "OM2248-10G", "OGVM_ROOT_PASSWORD": "a\x01b"}, false},
		{"", map[string]string{config.EnvGolden: made}, true},
		{"", map[string]string{config.EnvGolden: made, "OGVM_MODEL": "OM2216"}, false},
		{"", map[string]string{config.EnvGolden: made, "OGVM_MEMORY": "4096"}, true},
		{"", map[string]string{config.EnvGolden: made, "OGVM_CPUS": "17"}, false},
		{"", map[string]string{config.EnvGolden: "/missing", "OGVM_MODEL": "OM2248-10G"}, false},
		{"", map[string]string{config.EnvGolden: made, config.EnvStartupConfig: "VERSION=\"25.11.9\"\nSKU=\"OM2248-10G\"\n"}, true},
		{"", map[string]string{config.EnvGolden: made, config.EnvStartupConfig: "VERSION=\"22.11.0\"\nSKU=\"OM2248-10G\"\n"}, false},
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
		if tc.dir != "" {
			r.dir = tc.dir
		}
		r.links = conn.(*net.UnixConn)
		r.hello()
		_ = r.links.Close()
		buf := make([]byte, 4096)
		n, _ := supervisor.Read(buf)
		_ = supervisor.Close()
		if got := n > 0 && strings.Contains(string(buf[:n]), `"net3"`); got != tc.hello {
			t.Errorf("%v: hello %q", tc.env, buf[:n])
		}
	}
}

// Without OGVM_MODEL, the bundle's platform gives the model, its largest,
// and hello then tells the supervisor that model's ports.
func TestPlanDefault(t *testing.T) {
	if err := tool.Require(disk.HostTools...); err != nil {
		t.Skip(err)
	}
	for _, tc := range []struct {
		env   map[string]string
		hello bool
	}{
		{map[string]string{}, true},
		{map[string]string{"OGVM_NET5_ADDR": "10.0.0.2/30"}, false},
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
		r, log := testRunner(t, tc.env)
		r.store, _ = testStore(t, model.CM8100)
		r.links = conn.(*net.UnixConn)
		c, err := r.planDefault(model.CM8100)
		_ = r.links.Close()
		buf := make([]byte, 4096)
		n, _ := supervisor.Read(buf)
		_ = supervisor.Close()
		if !tc.hello {
			if err == nil || n > 0 {
				t.Errorf("%v: %v, hello %q", tc.env, err, buf[:n])
			}
			continue
		}
		if err != nil || c.model.Name != "CM8148-10G" || r.settings.Model != "CM8148-10G" {
			t.Fatalf("%+v %v", c, err)
		}
		if !strings.Contains(log.String(), "OGVM_MODEL is not set, so the model is CM8148-10G") || !strings.Contains(string(buf[:n]), `"net4"`) {
			t.Errorf("log %q, hello %q", log, buf[:n])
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
	// A clone's identity step.
	if progressOf(p).IdentityRegenerated {
		t.Fatal("an identity regenerated")
	}
	progress.IdentityRegenerated = true
	if got := recorded(p, progress); !got.IdentityRegenerated || !progressOf(got).IdentityRegenerated {
		t.Fatalf("%+v", got)
	}
	// Keep only whether the initial password is known to be the public default.
	progress.Complete = true
	if got := recorded(p, progress); !got.Complete || got.RootPassword != "" || !got.DefaultPassword || len(got.Addresses) != 2 {
		t.Fatalf("%+v", got)
	}
	progress.StartupConfig = strings.Repeat("a", 64)
	if got := recorded(p, progress); got.DefaultPassword {
		t.Fatal("a startup config could have replaced the password")
	}
	progress.StartupConfig, progress.RootPassword = "", "Another1"
	if got := recorded(p, progress); got.DefaultPassword || got.RootPassword != "" {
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
		m := &machine{vm: &vmdir.VM{Provisioning: tc.p}, model: model.Model{FactoryStatic: "net3"}, plan: tc.plan}
		if got := m.carrierHold(); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}
