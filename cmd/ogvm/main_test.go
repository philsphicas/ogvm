package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/bundle"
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

func TestShowReportsAStartupConfigThatCrashedTheFirmware(t *testing.T) {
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
	vm := &vmdir.VM{Schema: vmdir.Schema, ID: "0123456789abcdef01234567", Created: time.Unix(0, 0).UTC(), CreatedBy: "ogvm test",
		Model: "OM2248-10G", Platform: "om2200",
		Firmware: vmdir.Firmware{Version: "25.11.9", BundleSHA256: sum, SignerSHA256: bundle.CertPin(cert),
			SignerCertificate: string(bundle.EncodeCertificate(cert))},
		Assets:    vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: sum, BIOSSHA256: sum},
		Resources: &vmdir.Resources{CPUs: 4, MemoryMiB: 8192},
		Provisioning: vmdir.Provisioning{RootPassword: "Opengear1", AddressesDone: true, Hostname: "og1",
			CrashedStartupConfig: sum, StartupConfigCrash: "UnboundLocalError: no key"}}
	dir := t.TempDir()
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	// With no status: the record is vm.json's.
	var out bytes.Buffer
	if err := show(&out, dir); err != nil {
		t.Fatal(err)
	}
	want := "ogcli import crashed twice on the startup config sha256 " + sum + " (UnboundLocalError: no key): it is not imported again"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("show:\n%s", out.String())
	}
	// Still shown once provisioning is complete: its undo failed.
	vm.Provisioning.Complete, vm.Provisioning.StartupConfigPartial, vm.Provisioning.StartupConfig = true, true, sum
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := show(&out, dir); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "complete: ") || !strings.Contains(out.String(), want+"; recreate the VM to apply a fixed one") {
		t.Fatalf("show, complete:\n%s", out.String())
	}
}
