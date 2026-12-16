package main

import (
	"bytes"
	"os"
	"path/filepath"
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

func TestShowJSONPrintsTheStatus(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := showJSON(&out, dir); err == nil || !strings.Contains(err.Error(), "no ogvm has run it") {
		t.Fatalf("without a status: %v", err)
	}
	if err := vmdir.WriteStatus(dir, &vmdir.Status{State: vmdir.StateRunning, ProvisioningState: vmdir.ProvisioningComplete}); err != nil {
		t.Fatal(err)
	}
	if err := showJSON(&out, dir); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, vmdir.StatusFile))
	if !bytes.Equal(out.Bytes(), data) || !strings.Contains(out.String(), `"status_version": 1`) {
		t.Fatalf("printed %q", out.String())
	}
}
