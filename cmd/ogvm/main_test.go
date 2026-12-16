package main

import (
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/vmdir"
)

func TestSerialPorts(t *testing.T) {
	served := &vmdir.Status{Console: "/c/og1/console.sock", SerialPorts: "/c/og1", ConnectedPorts: []int{1, 3}}
	for _, tc := range []struct {
		status *vmdir.Status
		alive  bool
		want   string
	}{
		{nil, false, "48"},
		{&vmdir.Status{Console: "/data/consoles/console.sock"}, true, "48, empty jacks (served only with /consoles mounted)"},
		{served, true, "48, /c/og1/port01.sock-port48.sock; connected: port01, port03"},
		// A runner that is gone without clearing them, such as one killed.
		{served, false, "48, /c/og1/port01.sock-port48.sock; connected when last observed: port01, port03"},
		{&vmdir.Status{Console: "/c/og1/console.sock", SerialPorts: "/c/og1"}, true, "48, /c/og1/port01.sock-port48.sock; none connected"},
	} {
		if got := serialPorts(48, tc.status, tc.alive); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestBIOSPin(t *testing.T) {
	for sum, want := range map[string]string{
		"99bdb7e21fbfbc18a1cec1b82def298fcb581874a9fa660671586565f39bc843": "BIOS 99bdb7e21fbf (seabios-vpd-v0.2.0-normalized-smbios)",
		"c4c2a7a27d9186449d268d3d5e4189f5b8890d8d57007096a2a2bff953d07e4f": "BIOS c4c2a7a27d91 (seabios-vpd-v0.1.0)",
		strings.Repeat("ab", 32): "BIOS abababababab",
	} {
		if got := biosPin(sum); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
