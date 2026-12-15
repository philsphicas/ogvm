package config

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/model"
)

func TestParseLinks(t *testing.T) {
	s, warnings, err := Parse(map[string]string{
		"OGVM_NET1_LINK": "nat:ssh=2222,https=8443", "OGVM_NET2_LINK": "tap:og1-net2", "OGVM_NET3_LINK": "nat",
		"OGVM_NET4_LINK": "",
	}, false)
	if err != nil || len(warnings) != 0 {
		t.Fatal(err, warnings)
	}
	want := map[int]Port{
		1: {Link: Link{Kind: LinkNAT, SSH: 2222, HTTPS: 8443}}, 2: {Link: Link{Kind: LinkTAP, TAP: "og1-net2"}}, 3: {Link: Link{Kind: LinkNAT}}, 4: {},
	}
	if !reflect.DeepEqual(s.Ports, want) {
		t.Fatalf("got %+v", s.Ports)
	}
	for n, text := range map[int]string{1: "nat:ssh=2222,https=8443", 2: "tap:og1-net2", 3: "nat", 4: ""} {
		if got := s.Ports[n].Link.String(); got != text {
			t.Errorf("net%d: %q", n, got)
		}
	}
	if s, _, _ := Parse(map[string]string{"OGVM_NET1_LINK": "nat:https=8443"}, false); s.Ports[1].Link.String() != "nat:https=8443" {
		t.Error(s.Ports[1].Link)
	}
	for _, name := range []string{"lab+1", "-tap0", "a.b", "tap@x"} {
		if s, _, err := Parse(map[string]string{"OGVM_NET1_LINK": "tap:" + name}, false); err != nil || s.Ports[1].Link.TAP != name {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParseLinksRejects(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"empty TAP":          {"OGVM_NET1_LINK": "tap:"},
		"long TAP":           {"OGVM_NET1_LINK": "tap:a234567890123456"},
		"TAP with a comma":   {"OGVM_NET1_LINK": "tap:a,b"},
		"TAP with a slash":   {"OGVM_NET1_LINK": "tap:a/b"},
		"TAP with a space":   {"OGVM_NET1_LINK": "tap:a b"},
		"TAP named ..":       {"OGVM_NET1_LINK": "tap:.."},
		"bridge":             {"OGVM_NET1_LINK": "bridge:br0"},
		"port 0":             {"OGVM_NET1_LINK": "nat:ssh=0"},
		"port too high":      {"OGVM_NET1_LINK": "nat:ssh=65536"},
		"other forward":      {"OGVM_NET1_LINK": "nat:ftp=2121"},
		"forward twice":      {"OGVM_NET1_LINK": "nat:ssh=2222,ssh=2223"},
		"empty forwards":     {"OGVM_NET1_LINK": "nat:"},
		"leading zero":       {"OGVM_NET01_LINK": "nat"},
		"port zero":          {"OGVM_NET0_LINK": "nat"},
		"shared TAP":         {"OGVM_NET1_LINK": "tap:t0", "OGVM_NET2_LINK": "tap:t0"},
		"colliding forwards": {"OGVM_NET1_LINK": "nat:ssh=2222", "OGVM_NET2_LINK": "nat:https=2222"},
	} {
		if _, _, err := Parse(env, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLinksInContainer(t *testing.T) {
	s, warnings, err := Parse(map[string]string{"OGVM_NET1_LINK": "tap:ogvm0", "OGVM_NET2_LINK": "nat:ssh=2222", "OGVM_NET3_LINK": "nat"}, true)
	if err != nil || len(s.Ports) != 3 || s.Ports[1].Link.Kind != LinkNone || s.Ports[2].Link.Kind != LinkNone ||
		s.Ports[3].Link != (Link{Kind: LinkNAT}) {
		t.Fatal(err, s.Ports)
	}
	if len(warnings) != 2 || !strings.Contains(warnings[0], `OGVM_NET1_LINK="tap:ogvm0" is ignored in a container`) ||
		!strings.Contains(warnings[1], `OGVM_NET2_LINK="nat:ssh=2222" is ignored`) {
		t.Fatal(warnings)
	}
	// The port number still counts.
	m, _ := model.Lookup("OM2248-10G")
	s, _, _ = Parse(map[string]string{"OGVM_NET4_LINK": "bridge:br0"}, true)
	if s.CheckPorts(m) == nil {
		t.Fatal("net4 accepted in a container")
	}
	_, _, err = Parse(map[string]string{"OGVM_NET1_LINK": "nat", "OGVM_NET3_LINK": "nat"}, true)
	if err == nil || !strings.Contains(err.Error(), "OGVM_NET1_LINK and OGVM_NET3_LINK are nat") {
		t.Fatal(err)
	}
	if _, _, err := Parse(map[string]string{"OGVM_NET1_LINK": "nat", "OGVM_NET3_LINK": "nat"}, false); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPorts(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	s, _, _ := Parse(map[string]string{"OGVM_NET3_LINK": "nat"}, false)
	if err := s.CheckPorts(m); err != nil {
		t.Fatal(err)
	}
	s, _, _ = Parse(map[string]string{"OGVM_NET4_LINK": "nat"}, false)
	if err := s.CheckPorts(m); err == nil || !strings.Contains(err.Error(), "net1-net3") {
		t.Fatal(err)
	}
}

func TestParseAddressing(t *testing.T) {
	s, warnings, err := Parse(map[string]string{
		"OGVM_NET3_ADDR": "10.0.1.2/30", "OGVM_NET3_GATEWAY": "10.0.1.1", "OGVM_NET1_ADDR": "172.16.5.9/16",
		"OGVM_NET2_ADDR": "10.9.0.0/31",
	}, false)
	if err != nil || len(warnings) != 0 || s.CheckAddressing() != nil || s.CheckProvisioning() != nil {
		t.Fatal(err, warnings, s.CheckAddressing())
	}
	want := []Address{
		{Port: "net1", Prefix: netip.MustParsePrefix("172.16.5.9/16")},
		{Port: "net2", Prefix: netip.MustParsePrefix("10.9.0.0/31")},
		{Port: "net3", Prefix: netip.MustParsePrefix("10.0.1.2/30"), Gateway: netip.MustParseAddr("10.0.1.1")},
	}
	if got := s.Addressing(); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	for _, env := range []map[string]string{
		{"OGVM_NET1_ADDR": "10.9.0.1/31", "OGVM_NET1_GATEWAY": "10.9.0.0"},
		{"OGVM_NET1_ADDR": "10.9.0.7/32"},
		{"OGVM_NET1_ADDR": "192.168.0.1/24"},
		{"OGVM_NET1_ADDR": "169.254.1.2/30", "OGVM_NET1_GATEWAY": "169.254.1.1"},
	} {
		s, _, _ := Parse(env, false)
		if err := s.CheckAddressing(); err != nil {
			t.Errorf("%v: %v", env, err)
		}
	}
}

func TestAddressingRejects(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"no prefix length":       {"OGVM_NET1_ADDR": "10.0.0.1"},
		"IPv6":                   {"OGVM_NET1_ADDR": "2001:db8::1/64"},
		"IPv4-mapped IPv6":       {"OGVM_NET1_ADDR": "::ffff:10.0.0.1/120"},
		"zero prefix":            {"OGVM_NET1_ADDR": "10.0.0.1/0"},
		"network address":        {"OGVM_NET1_ADDR": "10.0.0.0/24"},
		"broadcast address":      {"OGVM_NET1_ADDR": "10.0.0.255/24"},
		"loopback":               {"OGVM_NET1_ADDR": "127.0.0.2/8"},
		"multicast":              {"OGVM_NET1_ADDR": "224.0.0.5/24"},
		"leading zeros":          {"OGVM_NET1_ADDR": "10.0.0.01/24"},
		"gateway without addr":   {"OGVM_NET1_GATEWAY": "10.0.0.1"},
		"gateway outside":        {"OGVM_NET1_ADDR": "10.0.1.2/30", "OGVM_NET1_GATEWAY": "10.0.1.5"},
		"gateway is the address": {"OGVM_NET1_ADDR": "10.0.1.2/30", "OGVM_NET1_GATEWAY": "10.0.1.2"},
		"gateway is broadcast":   {"OGVM_NET1_ADDR": "10.0.1.2/30", "OGVM_NET1_GATEWAY": "10.0.1.3"},
		"gateway on a /32":       {"OGVM_NET1_ADDR": "10.0.1.2/32", "OGVM_NET1_GATEWAY": "10.0.1.1"},
		"gateway not IPv4":       {"OGVM_NET1_ADDR": "10.0.1.2/30", "OGVM_NET1_GATEWAY": "fe80::1"},
		"multicast gateway":      {"OGVM_NET1_ADDR": "192.0.2.2/1", "OGVM_NET1_GATEWAY": "224.0.0.1"},
		"loopback gateway":       {"OGVM_NET1_ADDR": "100.0.0.2/1", "OGVM_NET1_GATEWAY": "127.0.0.1"},
		"two gateways": {"OGVM_NET1_ADDR": "10.0.1.2/30", "OGVM_NET1_GATEWAY": "10.0.1.1",
			"OGVM_NET2_ADDR": "10.0.2.2/30", "OGVM_NET2_GATEWAY": "10.0.2.1"},
	} {
		s, _, err := Parse(env, false)
		if err != nil {
			t.Fatalf("%s: Parse: %v", name, err)
		}
		if s.CheckAddressing() == nil || s.CheckProvisioning() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// With the opt-out, nothing is provisioned, so nothing is checked.
	s, _, _ := Parse(map[string]string{EnvRootPassword: "", "OGVM_NET1_ADDR": "bad"}, false)
	if err := s.CheckProvisioning(); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedAddressesAreLeftOut(t *testing.T) {
	s, _, _ := Parse(map[string]string{"OGVM_NET1_ADDR": "10.0.0.0/24", "OGVM_NET2_ADDR": "10.0.2.2/24"}, false)
	if got := s.Addressing(); len(got) != 1 || got[0].Port != "net2" || s.CheckAddressing() == nil {
		t.Fatal(got, s.CheckAddressing())
	}
}
