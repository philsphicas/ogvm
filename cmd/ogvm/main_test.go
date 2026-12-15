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

func TestFirmwareInfoUsage(t *testing.T) {
	var out, errs strings.Builder
	for _, args := range [][]string{nil, {"a", "b"}, {"-unknown", "x", "a"}} {
		if code := firmwareInfo(args, &out, &errs); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	if code := firmwareInfo([]string{"-platform", "om2200", "/nonexistent.raucb"}, &out, &errs); code != 1 || out.Len() != 0 {
		t.Errorf("a missing bundle: exit %d, %q", code, out.String())
	}
}
