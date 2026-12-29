package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/model"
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

func TestShowJSONPrintsTheStatus(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if err := showJSON(&out, dir); err == nil || !strings.Contains(err.Error(), "no ogvm has run it") {
		t.Fatalf("without a status: %v", err)
	}
	// Another program's.
	if err := os.WriteFile(filepath.Join(dir, vmdir.StatusFile), []byte(`{"provisioning_state":"complete"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := showJSON(&out, dir); err == nil || !strings.Contains(err.Error(), "not an ogvm status") || out.Len() != 0 {
		t.Fatalf("another program's status: %v, printed %q", err, out.String())
	}
	if err := os.Remove(filepath.Join(dir, vmdir.StatusFile)); err != nil {
		t.Fatal(err)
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

func TestShowReportsFailedSetupAndLegacyPartialImport(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sum := strings.Repeat("ab", 32)
	vm := &vmdir.VM{Schema: vmdir.SetupSchema, ID: "0123456789abcdef01234567", Created: time.Unix(0, 0).UTC(), CreatedBy: "ogvm test",
		Model: "OM2248-10G", Platform: "om2200",
		Firmware: vmdir.Firmware{Version: "25.11.9", BundleSHA256: sum, SignerSHA256: bundle.CertPin(cert),
			SignerCertificate: string(bundle.EncodeCertificate(cert))},
		Assets:       vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: sum, BIOSSHA256: sum},
		Resources:    &vmdir.Resources{CPUs: 4, MemoryMiB: 8192},
		Provisioning: vmdir.Provisioning{Hostname: "og1", StartupConfig: sum, Failure: "invalid username; correct the settings and create a new VM"}}
	dir := t.TempDir()
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	// Only a qcow2 header, of a 64 GiB disk.
	header := append([]byte("QFI\xfb\x00\x00\x00\x03"), make([]byte, 24)...)
	binary.BigEndian.PutUint32(header[20:], 16)
	binary.BigEndian.PutUint64(header[24:], 64<<30)
	if err := os.WriteFile(filepath.Join(dir, vmdir.DiskFile), header, 0o600); err != nil {
		t.Fatal(err)
	}
	// With no status: the record is vm.json's.
	var out bytes.Buffer
	if err := show(&out, dir); err != nil {
		t.Fatal(err)
	}
	want := "failed: invalid username; correct the settings and create a new VM"
	if !strings.Contains(out.String(), want) || !strings.Contains(out.String(), "Assets        BIOS abababababab, the VM's own; last used QEMU 9.2.4-0123456789ab\n") ||
		!strings.Contains(out.String(), "Disk          64 GiB\n") {
		t.Fatalf("show:\n%s", out.String())
	}
	vm.Provisioning = vmdir.Provisioning{Complete: true, Hostname: "og1", StartupConfigPartial: true, StartupConfig: sum}
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := show(&out, dir); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "complete: ") || !strings.Contains(out.String(), "perhaps partly applied (sha256 "+sum+")") {
		t.Fatalf("show, complete:\n%s", out.String())
	}
	for _, fresh := range []bool{true, false} {
		// The VM remembers a fall back even when the status doesn't.
		vm.FallbackToNew = fresh
		if err := vm.Save(dir); err != nil {
			t.Fatal(err)
		}
		s := &vmdir.Status{Slot: "platypus_1", Provisioning: "complete"}
		if err := vmdir.WriteStatus(dir, s); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		if err := show(&out, dir); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "original settings and root password may not apply") != fresh ||
			strings.Contains(out.String(), "hostname og1") == fresh || strings.Contains(out.String(), "root password may have changed") == fresh ||
			strings.Contains(out.String(), "provisioning complete") == fresh {
			t.Fatalf("show, fall back to new slot %t:\n%s", fresh, out.String())
		}
	}
	vm.Clone = &vmdir.Clone{Golden: "/golden", InstanceID: "fedcba987654321001234567", DiskSHA256: sum, DiskSize: 1, DiskModTime: vm.Created}
	vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := show(&out, dir); err != nil || !strings.Contains(out.String(), "the golden image's SSH keys, HTTPS certificate and machine ID") {
		t.Fatalf("show, older clone: %v\n%s", err, out.String())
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

func TestDiskSize(t *testing.T) {
	cm, _ := model.SpecFor(model.CM8100)
	om, _ := model.SpecFor(model.OM2200)
	for _, tc := range []struct {
		size int64
		spec model.Spec
		want string
	}{
		{cm.DiskBytes, cm, "29.18 GiB"},
		{8 << 30, cm, "8 GiB, from ogvm 0.4.0 or older (a new VM gets 29.18 GiB)"},
		{64 << 30, om, "64 GiB"},
	} {
		if got := diskSize(tc.size, tc.spec); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestResources(t *testing.T) {
	spec, _ := model.SpecFor(model.OM2200)
	vm := func(bios string, cpus, mem int) *vmdir.VM {
		return &vmdir.VM{Platform: "om2200", Assets: vmdir.Assets{BIOSSHA256: bios}, Resources: &vmdir.Resources{CPUs: cpus, MemoryMiB: mem}}
	}
	legacy := vm("c4c2a7a27d9186449d268d3d5e4189f5b8890d8d57007096a2a2bff953d07e4f", 2, 8192) // Legacy BIOS
	normalized := vm("99bdb7e21fbfbc18a1cec1b82def298fcb581874a9fa660671586565f39bc843", 4, 8192)
	ran := &vmdir.Status{CPUs: 2, MemoryMiB: 4096}
	for _, tc := range []struct {
		vm     *vmdir.VM
		status *vmdir.Status
		alive  bool
		want   string
	}{
		{legacy, ran, true, // Legacy BIOS
			"2 CPUs, 8192 MiB (the model has 4), fixed at creation (legacy BIOS)"},
		{normalized, nil, false, "4 CPUs, 8192 MiB at creation, set per run"},
		// A run that failed before it set them.
		{normalized, &vmdir.Status{State: vmdir.StateFailed}, false, "4 CPUs, 8192 MiB at creation, set per run"},
		{normalized, ran, false, "4 CPUs, 8192 MiB at creation, set per run; the run last observed had 2 CPUs, 4096 MiB"},
		{normalized, ran, true, "4 CPUs, 8192 MiB at creation, set per run; this run has 2 CPUs, 4096 MiB"},
	} {
		if got := resources(tc.vm, spec, tc.status, tc.alive); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}
