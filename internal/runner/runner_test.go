package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

func testRunner(t *testing.T, env map[string]string) (*runner, *bytes.Buffer) {
	t.Helper()
	settings, _, err := config.Parse(env, false)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	return &runner{dir: t.TempDir(), env: env, settings: settings, log: &log, node: "og1"}, &log
}

func TestResources(t *testing.T) {
	spec, _ := model.SpecFor(model.OM2200)
	r, _ := testRunner(t, map[string]string{})
	if cpus, mem, err := r.resources(spec, nil); err != nil || cpus != 4 || mem != 8192 {
		t.Fatal(cpus, mem, err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvCPUs: "2", config.EnvMemory: "4096"})
	if cpus, mem, err := r.resources(spec, nil); err != nil || cpus != 2 || mem != 4096 {
		t.Fatal(cpus, mem, err)
	}
	for _, env := range []map[string]string{{config.EnvCPUs: "17"}, {config.EnvMemory: "1024"}} {
		r, _ = testRunner(t, env)
		if _, _, err := r.resources(spec, nil); err == nil {
			t.Errorf("%v accepted", env)
		}
	}
	// A VM's recorded resources win; the settings may only repeat them.
	recorded := &vmdir.Resources{CPUs: 4, MemoryMiB: 3072}
	for _, env := range []map[string]string{{}, {config.EnvCPUs: "4", config.EnvMemory: "3072"}} {
		r, _ = testRunner(t, env)
		if cpus, mem, err := r.resources(spec, recorded); err != nil || cpus != 4 || mem != 3072 {
			t.Errorf("%v: got %d, %d, %v", env, cpus, mem, err)
		}
	}
	for env, want := range map[string]string{config.EnvCPUs: "2", config.EnvMemory: "4096"} {
		r, _ = testRunner(t, map[string]string{env: want})
		if _, _, err := r.resources(spec, recorded); err == nil || !strings.Contains(err.Error(), "set when it was created") {
			t.Errorf("%s=%s: got %v", env, want, err)
		}
	}
}

func testVM() *vmdir.VM {
	return &vmdir.VM{Model: "OM2248-10G", Firmware: vmdir.Firmware{Version: "25.11.9", BundleSHA256: strings.Repeat("0", 64)},
		Provisioning: vmdir.Provisioning{RootPassword: "Opengear1", Hostname: "og1", Complete: true}}
}

func TestCheckIdentity(t *testing.T) {
	r, _ := testRunner(t, map[string]string{config.EnvModel: "OM2216"})
	if err := r.checkIdentity(testVM()); err == nil || !strings.Contains(err.Error(), "holds a OM2248-10G") {
		t.Fatalf("another model: %v", err)
	}
	bundle := filepath.Join(t.TempDir(), "b.raucb")
	if err := os.WriteFile(bundle, []byte("another bundle"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvFirmware: bundle})
	if err := r.checkIdentity(testVM()); err == nil || !strings.Contains(err.Error(), "different bundle") {
		t.Fatalf("another bundle: %v", err)
	}
	// Once provisioning is complete, changed values are noted and ignored.
	r, log := testRunner(t, map[string]string{config.EnvModel: "OM2248-10G", config.EnvRootPassword: "Other123", config.EnvHostname: "og9"})
	if err := r.checkIdentity(testVM()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "OGVM_ROOT_PASSWORD is ignored") || !strings.Contains(log.String(), "OGVM_HOSTNAME is ignored") {
		t.Fatalf("log %q", log.String())
	}
}

func TestConsoleDir(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	if got, _ := r.consoleDir(); got != filepath.Join(r.dir, "consoles") {
		t.Fatal(got)
	}
	r, _ = testRunner(t, map[string]string{config.EnvConsoles: "/somewhere"})
	if got, _ := r.consoleDir(); got != "/somewhere" {
		t.Fatal(got)
	}
	// A relative directory is made absolute, so clients elsewhere find it.
	r, _ = testRunner(t, map[string]string{config.EnvConsoles: "consoles"})
	if got, _ := r.consoleDir(); !filepath.IsAbs(got) {
		t.Fatal(got)
	}
}

func TestCheckPaths(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	r.store.Dir = "/usr/share/ogvm"
	if err := r.checkPaths("/c"); err != nil {
		t.Fatal(err)
	}
	if err := r.checkPaths("/" + strings.Repeat("c", 100)); err == nil || !strings.Contains(err.Error(), config.EnvConsoles) {
		t.Fatalf("long console path: %v", err)
	}
	dir := r.dir
	r.dir = "/" + strings.Repeat("d", 100)
	if err := r.checkPaths("/c"); err == nil || !strings.Contains(err.Error(), "shorter path") {
		t.Fatalf("long VM directory: %v", err)
	}
	r.dir = dir + "/my vm"
	if err := r.checkPaths("/c"); err == nil || !strings.Contains(err.Error(), "QEMU cannot take") {
		t.Fatalf("a path QEMU cannot take: %v", err)
	}
}

func TestOnlyCancellation(t *testing.T) {
	stopped := fmt.Errorf("stopped while starting: %w", context.Canceled)
	if !onlyCancellation(stopped) || !onlyCancellation(errors.Join(stopped, context.Canceled)) {
		t.Fatal("a stop is not a clean stop")
	}
	if onlyCancellation(errors.Join(stopped, errors.New("undoing the boot attempt: disk full"))) {
		t.Fatal("a failed cleanup was hidden")
	}
	if onlyCancellation(fmt.Errorf("recovering: %w", errors.Join(context.Canceled, errors.New("disk full")))) {
		t.Fatal("a failure in a wrapped join was hidden")
	}
}

func TestPruneLogsKeepsWholeBoots(t *testing.T) {
	dir := t.TempDir()
	var stamps []string
	for i := range 12 {
		stamp := fmt.Sprintf("20260101T0000%02d.000000Z", i)
		stamps = append(stamps, stamp)
		for _, suffix := range []string{"-qemu.log", "-serial.log"} {
			if err := os.WriteFile(filepath.Join(dir, stamp+suffix), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The oldest boot's serial log was rotated.
	if err := os.WriteFile(filepath.Join(dir, stamps[0]+"-serial.log.1"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Someone else's files are neither boots nor removed.
	for _, name := range []string{"zzz-notes.txt", "20250101T000000.000000Z-other.log", "20250101T000000Z-qemu.log"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneLogs(dir, 10)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 23 {
		t.Fatalf("%d logs left", len(entries))
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), stamps[0]) || strings.HasPrefix(e.Name(), stamps[1]) {
			t.Fatalf("kept %s", e.Name())
		}
	}
}

func TestProvisioningIsCheckedBeforeBoot(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	r.node = "my_vm"
	m := &machine{vm: &vmdir.VM{}}
	if err := r.planProvisioning(m); err == nil || !strings.Contains(err.Error(), config.EnvHostname) {
		t.Fatalf("an invalid default hostname was accepted: %v", err)
	}
	// Opting out needs no hostname, and is recorded.
	r, _ = testRunner(t, map[string]string{config.EnvRootPassword: ""})
	r.node = "my_vm"
	vm := testVM()
	vm.Schema, vm.ID, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", "om2200"
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), BIOSSHA256: strings.Repeat("0", 64)}
	vm.Provisioning = vmdir.Provisioning{}
	m = &machine{vm: vm}
	if err := r.planProvisioning(m); err != nil || !m.vm.Provisioning.OptedOut {
		t.Fatalf("%v, %+v", err, m.vm.Provisioning)
	}
}

// testCert is a self-signed certificate (PEM) and its pin.
func testCert(t *testing.T) (string, string) {
	t.Helper()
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
	return string(bundle.EncodeCertificate(cert)), bundle.CertPin(cert)
}

func TestProvisioningChecksOnlyPendingSteps(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	r.node = "my_vm"
	m := &machine{vm: &vmdir.VM{Provisioning: vmdir.Provisioning{RootPassword: "Opengear1", Hostname: "og1"}}}
	if err := r.planProvisioning(m); err != nil || m.plan.Hostname != "og1" {
		t.Fatalf("%v, %+v", err, m.plan)
	}
}

func TestOptOutAfterAPasswordChangeStarted(t *testing.T) {
	r, _ := testRunner(t, map[string]string{config.EnvRootPassword: ""})
	m := &machine{vm: &vmdir.VM{Provisioning: vmdir.Provisioning{PendingRootPassword: "Opengear1"}}}
	if err := r.planProvisioning(m); err != nil || m.vm.Provisioning.OptedOut || m.plan.RootPassword != "Opengear1" {
		t.Fatalf("%v, %+v, %+v", err, m.vm.Provisioning, m.plan)
	}
}

func TestMakeReachable(t *testing.T) {
	dir := t.TempDir()
	// A umask that leaves new directories unreadable to their owner.
	old := syscall.Umask(0o422)
	err := makeReachable(dir, filepath.Join(dir, "a", "b"))
	syscall.Umask(old)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"a", "a/b"} {
		if info, err := os.Stat(filepath.Join(dir, path)); err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("%s: %v %v", path, info.Mode(), err)
		}
	}
	// An existing directory keeps its mode.
	if err := os.Chmod(filepath.Join(dir, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := makeReachable(dir, filepath.Join(dir, "a", "b")); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(filepath.Join(dir, "a")); info.Mode().Perm() != 0o700 {
		t.Fatalf("an existing directory became %v", info.Mode())
	}
	// A symlinked component is not followed.
	private := t.TempDir()
	if err := os.Symlink(private, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := makeReachable(dir, filepath.Join(dir, "link", "c")); err == nil {
		t.Fatal("followed a symlink")
	}
	if _, err := os.Stat(filepath.Join(private, "c")); err == nil {
		t.Fatal("created a directory through a symlink")
	}
}

func TestLastRun(t *testing.T) {
	spec, _ := model.SpecFor(model.OM2200)
	// Neither set nor shown by the last run: no guess.
	r, _ := testRunner(t, map[string]string{config.EnvMemory: "3072"})
	if _, _, err := r.lastRun(spec, 4, 3072); err == nil || !strings.Contains(err.Error(), "did not record") {
		t.Fatalf("got %v", err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvCPUs: "4", config.EnvMemory: "3072"})
	if cpus, mem, err := r.lastRun(spec, 4, 3072); err != nil || cpus != 4 || mem != 3072 {
		t.Fatalf("both set: %d, %d, %v", cpus, mem, err)
	}
	// The last run's, unless set now.
	r, _ = testRunner(t, map[string]string{})
	r.previous = &vmdir.Status{CPUs: 2, MemoryMiB: 3072, Boots: 1}
	if cpus, mem, err := r.lastRun(spec, 4, 8192); err != nil || cpus != 2 || mem != 3072 {
		t.Fatalf("got %d, %d, %v", cpus, mem, err)
	}
	// A run that never launched the guest does not show its resources.
	r.previous.Boots = 0
	if _, _, err := r.lastRun(spec, 4, 8192); err == nil {
		t.Fatal("trusted a run that never launched the guest")
	}
	r, _ = testRunner(t, map[string]string{config.EnvMemory: "4096"})
	r.previous = &vmdir.Status{CPUs: 2, MemoryMiB: 3072, Boots: 1}
	if cpus, mem, err := r.lastRun(spec, 4, 4096); err != nil || cpus != 2 || mem != 4096 {
		t.Fatalf("got %d, %d, %v", cpus, mem, err)
	}
}

func TestBootOutput(t *testing.T) {
	for output, want := range map[string]bool{
		"": false,
		"[    2.345678] \r\nreboot: Restarting system\r\n":          false,
		"reboot: Restarting system\r\n":                             false,
		"[    2.345678] dm: error\r\nreboot: Restarting system\r\n": false,
		"\r\r\r\nom2248-10g login: ":                                true,
		"Welcome\r\n":                                               true,
		strings.Repeat("x", 300):                                    true,
		"[    3.000001] " + strings.Repeat("k", 300) + "\r\nreboot: Restarting system\r\n": false,
		"[    3.000001] " + strings.Repeat("k", 300) + "\r\nlogin: ":                       true,
	} {
		o := &bootOutput{}
		// Output arrives in pieces.
		for i := 0; i < len(output); i += 3 {
			_, _ = o.Write([]byte(output[i:min(i+3, len(output))]))
		}
		if got := o.spoke(); got != want {
			t.Errorf("%q: got %v", output, got)
		}
	}
}

// failingWriter fails every write.
type failingWriter struct{ writes int }

func (f *failingWriter) Write([]byte) (int, error) {
	f.writes++
	return 0, errors.New("disk full")
}

func TestWatchedLogSurvivesLogFailures(t *testing.T) {
	o := &bootOutput{}
	log := &failingWriter{}
	var reported []error
	w := &watchedLog{watch: o, log: log, failed: func(err error) { reported = append(reported, err) }}
	for _, s := range []string{"[ 1.0] early\r\n", "login: "} {
		if n, err := w.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("got %d, %v", n, err)
		}
	}
	if !o.spoke() || log.writes != 1 || len(reported) != 1 {
		t.Fatalf("spoke %v, %d log writes, reported %v", o.spoke(), log.writes, reported)
	}
}
