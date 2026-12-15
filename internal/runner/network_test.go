package runner

import (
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
