package main

import (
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
		{&vmdir.Status{Console: "/c/og1/console.sock", SerialPorts: "/c/og1", ConnectedPorts: []int{1, 3}, UnreachablePorts: []int{3}}, true,
			"48, /c/og1/port01.sock-port48.sock; connected: port01, port03 (client attached, but not connected to the guest: retrying)"},
		// No runner is known to retry: as when it is gone, or seen from
		// another PID namespace.
		{&vmdir.Status{Console: "/c/og1/console.sock", SerialPorts: "/c/og1", ConnectedPorts: []int{1, 3}, UnreachablePorts: []int{3}}, false,
			"48, /c/og1/port01.sock-port48.sock; connected when last observed: port01, port03 (client attached, but not connected to the guest)"},
	} {
		if got := serialPorts(48, tc.status, tc.alive); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
