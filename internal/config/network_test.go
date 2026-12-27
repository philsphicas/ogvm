package config

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/model"
)

func TestCheckPorts(t *testing.T) {
	m, _ := model.Lookup("OM2248-10G")
	s, _, _ := Parse(map[string]string{"OGVM_NET3_ADDR": "10.0.1.2/30"})
	if err := s.CheckPorts(m); err != nil {
		t.Fatal(err)
	}
	s, _, _ = Parse(map[string]string{"OGVM_NET4_ADDR": "10.0.1.2/30"})
	if err := s.CheckPorts(m); err == nil || !strings.Contains(err.Error(), "net1-net3") {
		t.Fatal(err)
	}
}

func TestParseAddressing(t *testing.T) {
	s, warnings, err := Parse(map[string]string{
		"OGVM_NET3_ADDR": "10.0.1.2/30", "OGVM_NET3_GATEWAY": "10.0.1.1", "OGVM_NET1_ADDR": "172.16.5.9/16",
		"OGVM_NET2_ADDR": "10.9.0.0/31",
	})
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
		s, _, _ := Parse(env)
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
		s, _, err := Parse(env)
		if err != nil {
			t.Fatalf("%s: Parse: %v", name, err)
		}
		if s.CheckAddressing() == nil || s.CheckProvisioning() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Leaving the password alone does not disable address settings.
	s, _, _ := Parse(map[string]string{EnvRootPassword: "", "OGVM_NET1_ADDR": "bad"})
	if err := s.CheckProvisioning(); err == nil {
		t.Fatal("accepted a bad address")
	}
}

func TestRejectedAddressesAreLeftOut(t *testing.T) {
	s, _, _ := Parse(map[string]string{"OGVM_NET1_ADDR": "10.0.0.0/24", "OGVM_NET2_ADDR": "10.0.2.2/24"})
	if got := s.Addressing(); len(got) != 1 || got[0].Port != "net2" || s.CheckAddressing() == nil {
		t.Fatal(got, s.CheckAddressing())
	}
}
