package runner

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/provision"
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
	if got, ports, _ := r.consoleDir(); got != filepath.Join(r.dir, "consoles") || !ports {
		t.Fatal(got, ports)
	}
	// In a container, /consoles/NODE if /consoles or /consoles/NODE is a
	// mount; else DIR/consoles, where the serial ports are empty jacks:
	// nothing outside could reach them.
	r.inContainer = true
	t.Cleanup(func() { readMountinfo = func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") } })
	root := "22 1 0:21 / / rw - overlay overlay rw\n"
	for extra, want := range map[string]string{
		"": filepath.Join(r.dir, "consoles"),
		"30 22 8:1 /lab/consoles /consoles rw - ext4 /dev/sda1 rw\n":         "/consoles/og1",
		"30 22 8:1 /lab/consoles/og1 /consoles/og1 rw - ext4 /dev/sda1 rw\n": "/consoles/og1",
		// Another node's directory is no mount of this one's.
		"30 22 8:1 /lab/consoles/og2 /consoles/og2 rw - ext4 /dev/sda1 rw\n": filepath.Join(r.dir, "consoles"),
	} {
		readMountinfo = func() ([]byte, error) { return []byte(root + extra), nil }
		got, ports, err := r.consoleDir()
		if err != nil || got != want || ports != (want == "/consoles/og1") {
			t.Errorf("%q: %s, ports %v, %v", extra, got, ports, err)
		}
	}
	r, _ = testRunner(t, map[string]string{config.EnvConsoles: "/somewhere"})
	r.inContainer = true
	if got, ports, _ := r.consoleDir(); got != "/somewhere" || !ports {
		t.Fatal(got, ports)
	}
	// A relative directory is made absolute, so clients elsewhere find it.
	r, _ = testRunner(t, map[string]string{config.EnvConsoles: "consoles"})
	if got, _, _ := r.consoleDir(); !filepath.IsAbs(got) {
		t.Fatal(got)
	}
}

func TestUnusedConsoles(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	saved := containerConsoles
	t.Cleanup(func() {
		containerConsoles = saved
		readMountinfo = func() ([]byte, error) { return os.ReadFile("/proc/self/mountinfo") }
	})
	containerConsoles = filepath.Join(t.TempDir(), "consoles")
	readMountinfo = func() ([]byte, error) { return []byte("22 1 0:21 / / rw - overlay overlay rw\n"), nil }
	r.inContainer = true
	// No /consoles: nothing to say.
	if got := r.unusedConsoles(false); got != "" {
		t.Fatal(got)
	}
	if err := os.Mkdir(containerConsoles, 0o755); err != nil {
		t.Fatal(err)
	}
	// A /consoles that is not a mount, or cannot be checked, is reported.
	if got := r.unusedConsoles(false); !strings.Contains(got, "is not a mount point") || !strings.Contains(got, "empty jacks") {
		t.Fatal(got)
	}
	readMountinfo = func() ([]byte, error) { return nil, os.ErrPermission }
	if got := r.unusedConsoles(false); !strings.Contains(got, "cannot be checked") {
		t.Fatal(got)
	}
	// Used, or natively: nothing to say.
	if r.unusedConsoles(true) != "" {
		t.Fatal("warned about consoles in use")
	}
	r.inContainer = false
	if r.unusedConsoles(false) != "" {
		t.Fatal("warned natively")
	}
}

func TestMounted(t *testing.T) {
	mountinfo := []byte(`22 1 0:21 / / rw,relatime - overlay overlay rw
36 22 8:1 /home/me/lab/clab-x/consoles /consoles rw,relatime - ext4 /dev/sda1 rw
37 22 8:1 /home/me/my\040lab /my\040lab rw,relatime - ext4 /dev/sda1 rw
` +
		// mountinfo escapes only ASCII whitespace.
		"38 36 8:1 /home/me/my\u00a0lab/consoles /consoles/og2 rw,relatime - ext4 /dev/sda1 rw\n")
	if !mounted(mountinfo, "/consoles", "/consoles/og1") || !mounted(mountinfo, "/my lab") || !mounted(mountinfo, "/consoles/og2") {
		t.Fatal("a mount was missed")
	}
	if mounted(mountinfo, "/data", "/consoles/og1") {
		t.Fatal("a directory counted as a mount")
	}
}

func TestCheckConsoleDir(t *testing.T) {
	dir := t.TempDir()
	rundir := filepath.Join(dir, "tmp")
	consoles := filepath.Join(dir, "consoles")
	alias := filepath.Join(dir, "alias")
	for _, d := range []string{rundir, consoles} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(rundir, alias); err != nil {
		t.Fatal(err)
	}
	if err := checkConsoleDir(consoles, rundir); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{rundir, alias} {
		if err := checkConsoleDir(d, rundir); err == nil || !strings.Contains(err.Error(), "runtime directory") {
			t.Fatalf("%s: %v", d, err)
		}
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

func TestStartupConfigIsCheckedBeforeBoot(t *testing.T) {
	startup := "VERSION=\"25.11.9\"\nSKU=\"OM2248-10G\"\nogcli update services/lldp <<'END'\n  enabled=true\nEND\n"
	om, err := model.Lookup("OM2248-10G")
	if err != nil {
		t.Fatal(err)
	}
	machineFor := func(p vmdir.Provisioning) *machine {
		return &machine{model: om, vm: &vmdir.VM{Schema: vmdir.Schema, Firmware: vmdir.Firmware{Version: "25.11.9"}, Provisioning: p}}
	}
	r, _ := testRunner(t, map[string]string{config.EnvStartupConfig: startup})
	m := machineFor(vmdir.Provisioning{})
	if err := r.planProvisioning(m); err != nil || string(m.plan.StartupConfig) != startup {
		t.Fatalf("%v, %q", err, m.plan.StartupConfig)
	}
	// The startup config prepare checked is the one applied, even if the
	// file has changed since.
	r.prepared = []byte(startup + "# checked\n")
	m = machineFor(vmdir.Provisioning{})
	if err := r.planProvisioning(m); err != nil || string(m.plan.StartupConfig) != string(r.prepared) {
		t.Fatalf("%v, %q", err, m.plan.StartupConfig)
	}
	r.prepared = nil
	// A vm.json of an earlier schema is saved in this one first.
	vm := testVM()
	vm.Schema, vm.ID, vm.Platform = vmdir.AddressesSchema, "0123456789abcdef01234567", "om2200"
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), BIOSSHA256: strings.Repeat("0", 64)}
	vm.Provisioning = vmdir.Provisioning{RootPassword: "Opengear1", AddressesDone: true, Hostname: "og1"}
	if err := r.planProvisioning(&machine{model: om, vm: vm}); err != nil {
		t.Fatal(err)
	}
	if saved, err := vmdir.Load(r.dir); err != nil || saved.Schema != vmdir.Schema {
		t.Fatalf("saved %+v, %v", saved, err)
	}
	// One for another model, or missing, stops the run before the guest
	// boots.
	r, _ = testRunner(t, map[string]string{config.EnvStartupConfig: strings.Replace(startup, "OM2248-10G", "OM2216", 1)})
	if err := r.planProvisioning(machineFor(vmdir.Provisioning{})); err == nil || !strings.Contains(err.Error(), "SKU") {
		t.Fatalf("another model: %v", err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvStartupConfig: filepath.Join(t.TempDir(), "missing.cfg")})
	if err := r.planProvisioning(machineFor(vmdir.Provisioning{})); err == nil || !strings.Contains(err.Error(), config.EnvStartupConfig) {
		t.Fatalf("missing: %v", err)
	}
	// Once applied, it is not read again.
	sum := strings.Repeat("0", 64)
	m = machineFor(vmdir.Provisioning{RootPassword: "Opengear1", AddressesDone: true, Hostname: "og1", StartupConfig: sum, StartupConfigApplied: true})
	if err := r.planProvisioning(m); err != nil || m.plan.StartupConfig != nil {
		t.Fatalf("%v, %q", err, m.plan.StartupConfig)
	}
	// Applied, with the logout still to confirm, a changed one is noted.
	r, log := testRunner(t, map[string]string{config.EnvStartupConfig: startup})
	if err := r.planProvisioning(m); err != nil || !strings.Contains(log.String(), "OGVM_STARTUP_CONFIG is ignored: first-boot provisioning already applied the startup config sha256 "+sum) {
		t.Fatalf("%v, log %q", err, log.String())
	}
	// With the opt-out, it is ignored, with a note.
	r, log = testRunner(t, map[string]string{config.EnvRootPassword: "", config.EnvStartupConfig: startup})
	m = &machine{vm: testVM()}
	m.vm.Provisioning = vmdir.Provisioning{}
	_ = r.planProvisioning(m)
	if !strings.Contains(log.String(), "OGVM_STARTUP_CONFIG is ignored: provisioning is opted out") {
		t.Fatalf("log %q", log.String())
	}
}

func TestStartupConfigIgnoredOnceProvisioned(t *testing.T) {
	startup := "ogcli update services/lldp <<'END'\n  enabled=true\nEND\n"
	sum := sha256.Sum256([]byte(startup))
	vm := testVM()
	vm.Provisioning.StartupConfig, vm.Provisioning.StartupConfigApplied = hex.EncodeToString(sum[:]), true
	r, log := testRunner(t, map[string]string{config.EnvStartupConfig: startup})
	if err := r.checkIdentity(vm); err != nil || log.Len() != 0 {
		t.Fatalf("the startup config applied: %v, log %q", err, log.String())
	}
	r, log = testRunner(t, map[string]string{config.EnvStartupConfig: startup + "# changed\n"})
	if err := r.checkIdentity(vm); err != nil || !strings.Contains(log.String(), "OGVM_STARTUP_CONFIG is ignored: first-boot provisioning was already done and applied the startup config sha256 "+vm.Provisioning.StartupConfig) {
		t.Fatalf("another: %v, log %q", err, log.String())
	}
	r, log = testRunner(t, map[string]string{config.EnvStartupConfig: startup})
	if err := r.checkIdentity(testVM()); err != nil || !strings.Contains(log.String(), "OGVM_STARTUP_CONFIG is ignored: first-boot provisioning was already done\n") {
		t.Fatalf("none applied: %v, log %q", err, log.String())
	}
}

func TestRefusedStartupConfigWithAShellOpenKeepsTheConsole(t *testing.T) {
	// The startup config was refused, then the logout was not confirmed:
	// the console is held until the guest is gone, not released (which a
	// nil session would make panic).
	r, log := testRunner(t, map[string]string{})
	m := &machine{vm: testVM()}
	err := &provision.ShellOpenError{Err: &provision.ConfigRefusedError{Reason: "no"}}
	r.finishProvisioning(provisioning{err: err}, m)
	if !strings.Contains(log.String(), "the console stays closed to clients") {
		t.Fatalf("log %q", log.String())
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

func TestPublisher(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	var published atomic.Int32
	p := startPublisher(func() {
		started <- struct{}{}
		<-release
		published.Add(1)
	})
	p.Signal()
	<-started
	// While one publish is in progress, signals coalesce into one more.
	for range 5 {
		p.Signal()
	}
	release <- struct{}{}
	<-started
	stopped := make(chan struct{})
	go func() {
		p.Stop()
		close(stopped)
	}()
	// Stop waits for the publish in progress.
	select {
	case <-stopped:
		t.Fatal("Stop did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-stopped
	p.Signal()
	time.Sleep(50 * time.Millisecond)
	if got := published.Load(); got != 2 {
		t.Fatalf("%d publishes", got)
	}
}

func TestPublishLastIsLast(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	r.publishing = true
	r.publish(func(s *vmdir.Status) { s.State, s.ConnectedPorts = vmdir.StateRunning, []int{1} })
	r.publishLast(nil)
	// A late change, such as a serial port's, after the runner let go.
	r.publish(func(s *vmdir.Status) { s.State, s.ConnectedPorts = vmdir.StateRunning, []int{2} })
	status, err := vmdir.ReadStatus(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	if status.State != vmdir.StateStopped || len(status.ConnectedPorts) != 0 {
		t.Fatalf("status %s, connected %v", status.State, status.ConnectedPorts)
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
		"** replaying previous printk message **\r\n\r\nreboot: Restarting system\r\n":     false,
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

// fakeZImage is a firmware kernel of release with the initramfs archive.
func fakeZImage(t *testing.T, release string, archive []byte) []byte {
	t.Helper()
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	if _, err := w.Write(append([]byte("Linux version "+release+" (builder) #1\x00"), archive...)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return append([]byte("decompressor"), compressed.Bytes()...)
}

// newc is a newc cpio archive with a regular file init.
func newc() []byte {
	var b bytes.Buffer
	for _, e := range []struct {
		name string
		mode int
	}{{"init", 0o100755}, {"TRAILER!!!", 0}} {
		fmt.Fprintf(&b, "070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X", 1, e.mode, 0, 0, 1, 0, 0, 0, 0, 0, 0, len(e.name)+1, 0)
		b.WriteString(e.name + "\x00")
		for b.Len()%4 != 0 {
			b.WriteByte(0)
		}
	}
	return b.Bytes()
}

func TestStageKernel(t *testing.T) {
	r, log := testRunner(t, map[string]string{})
	r.store = assets.Store{Dir: t.TempDir()}
	ogvmKernel := []byte("ogvm kernel")
	sum := fmt.Sprintf("%x", sha256.Sum256(ogvmKernel))
	if err := os.MkdirAll(filepath.Join(r.store.Dir, "kernels"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.store.Dir, "kernels", sum+".zImage"), ogvmKernel, 0o444); err != nil {
		t.Fatal(err)
	}
	cm, err := model.Lookup("CM8148-10G")
	if err != nil {
		t.Fatal(err)
	}
	vm := &vmdir.VM{Assets: vmdir.Assets{Kernels: map[string]string{"6.18.33-og": sum}}}
	m := &machine{vm: vm, model: cm, rundir: t.TempDir()}
	firmware := filepath.Join(t.TempDir(), "kernel.bin")
	if err := os.WriteFile(firmware, fakeZImage(t, "6.18.33-og", newc()), 0o600); err != nil {
		t.Fatal(err)
	}
	kernel, initrd, release, err := r.stageKernel(m, firmware)
	if err != nil {
		t.Fatal(err)
	}
	if kernel != filepath.Join(r.store.Dir, "kernels", sum+".zImage") || release != "6.18.33-og" {
		t.Fatal(kernel, release)
	}
	if got, err := os.ReadFile(initrd); err != nil || !bytes.Equal(got, newc()) {
		t.Fatalf("initramfs %q %v", got, err)
	}
	if log.Len() != 0 {
		t.Fatalf("a pinned kernel was pinned again: %s", log)
	}
	// A release this ogvm has no kernel for is an error, which pins nothing.
	if err := os.WriteFile(firmware, fakeZImage(t, "5.10.0-og", newc()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := r.stageKernel(m, firmware); err == nil || !strings.Contains(err.Error(), "no ogvm kernel for the firmware's kernel 5.10.0-og") {
		t.Fatalf("an unknown release: %v", err)
	}
	if len(vm.Assets.Kernels) != 1 {
		t.Fatalf("pins %v", vm.Assets.Kernels)
	}
	// A pinned kernel missing from the store is an error.
	vm.Assets.Kernels = map[string]string{"6.18.33-og": strings.Repeat("0", 64)}
	if err := os.WriteFile(firmware, fakeZImage(t, "6.18.33-og", newc()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := r.stageKernel(m, firmware); err == nil || !strings.Contains(err.Error(), "does not have the ogvm kernel") {
		t.Fatalf("a missing kernel: %v", err)
	}
}

// TestStageKernelPinsANewRelease checks that the first boot of another
// firmware kernel release, as after an upgrade, pins this ogvm's kernel for
// it in vm.json, and that later boots keep that pin.
func TestStageKernelPinsANewRelease(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	r.store = assets.Store{Dir: t.TempDir()}
	sums := map[string]string{}
	for _, name := range []string{"old", "new", "newer"} {
		data := []byte("ogvm kernel " + name)
		sums[name] = fmt.Sprintf("%x", sha256.Sum256(data))
		if err := os.MkdirAll(filepath.Join(r.store.Dir, "kernels"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.store.Dir, "kernels", sums[name]+".zImage"), data, 0o444); err != nil {
			t.Fatal(err)
		}
	}
	pins := func(sum string) func() assets.Pins {
		return func() assets.Pins {
			return assets.Pins{Kernels: []assets.Kernel{{Release: "6.6.84-og", URL: "https://k", SHA256: sum}}}
		}
	}
	saved := pinnedAssets
	t.Cleanup(func() { pinnedAssets = saved })
	pinnedAssets = pins(sums["new"])

	cm, err := model.Lookup("CM8148-10G")
	if err != nil {
		t.Fatal(err)
	}
	vm := testVM()
	vm.Schema, vm.ID, vm.Model, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", cm.Name, string(cm.Platform)
	vm.Resources = &vmdir.Resources{CPUs: 2, MemoryMiB: 2048}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	original := map[string]string{"6.18.33-og": sums["old"]}
	vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), Kernels: original}
	firmware := filepath.Join(t.TempDir(), "kernel.bin")
	if err := os.WriteFile(firmware, fakeZImage(t, "6.6.84-og", newc()), 0o600); err != nil {
		t.Fatal(err)
	}

	// A save that fails leaves the VM as it was.
	m := &machine{vm: vm, model: cm, rundir: t.TempDir()}
	dir := r.dir
	r.dir = filepath.Join(dir, "missing")
	if _, _, _, err := r.stageKernel(m, firmware); err == nil {
		t.Fatal("a failed save was not reported")
	}
	if len(m.vm.Assets.Kernels) != 1 {
		t.Fatalf("pins after a failed save: %v", m.vm.Assets.Kernels)
	}
	r.dir = dir

	kernel, _, _, err := r.stageKernel(m, firmware)
	if err != nil {
		t.Fatal(err)
	}
	if kernel != filepath.Join(r.store.Dir, "kernels", sums["new"]+".zImage") {
		t.Fatal(kernel)
	}
	loaded, err := vmdir.Load(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"6.18.33-og": sums["old"], "6.6.84-og": sums["new"]}
	if !maps.Equal(loaded.Assets.Kernels, want) || !maps.Equal(m.vm.Assets.Kernels, want) {
		t.Fatalf("pins %v, in vm.json %v", m.vm.Assets.Kernels, loaded.Assets.Kernels)
	}
	if len(original) != 1 {
		t.Fatalf("the original pins changed: %v", original)
	}
	// A newer ogvm's kernel for the release does not replace the pin.
	pinnedAssets = pins(sums["newer"])
	if kernel, _, _, err := r.stageKernel(m, firmware); err != nil || kernel != filepath.Join(r.store.Dir, "kernels", sums["new"]+".zImage") {
		t.Fatal(kernel, err)
	}
}

func TestRemoveRuntimeTemps(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".initrd.cpio.123", ".machine.dtb.4", ".attempt.json.5", "initrd.cpio", ".other.6", ".initrd.cpio.x"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeRuntimeTemps(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if strings.Join(left, " ") != ".initrd.cpio.x .other.6 initrd.cpio" {
		t.Fatal(left)
	}
}

func TestFirmware(t *testing.T) {
	dir := t.TempDir()
	write := func(name, data string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	saved := bakedFirmware
	t.Cleanup(func() { bakedFirmware = saved })
	bakedFirmware = filepath.Join(dir, "missing")
	given := write("given.raucb", "bundle")
	// Without a bundle in the image, OGVM_FIRMWARE is needed.
	r, _ := testRunner(t, map[string]string{})
	if _, err := r.firmware(); err == nil || !strings.Contains(err.Error(), config.EnvFirmware) {
		t.Fatalf("no bundle: %v", err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvFirmware: given})
	if got, err := r.firmware(); err != nil || got != given {
		t.Fatal(got, err)
	}
	// With one, it is the default, and OGVM_FIRMWARE may name only it.
	bakedFirmware = write("baked.raucb", "bundle")
	r, _ = testRunner(t, map[string]string{})
	if got, err := r.firmware(); err != nil || got != bakedFirmware {
		t.Fatal(got, err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvFirmware: given})
	if got, err := r.firmware(); err != nil || got != bakedFirmware {
		t.Fatalf("the same bundle: %v %v", got, err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvFirmware: write("other.raucb", "other")})
	if _, err := r.firmware(); err == nil || !strings.Contains(err.Error(), "another bundle") {
		t.Fatalf("another bundle: %v", err)
	}
	// An unreadable bundle in the image is named as the image's.
	bakedFirmware = dir
	if _, err := r.firmware(); err == nil || !strings.HasPrefix(err.Error(), "the image's firmware bundle: ") {
		t.Fatalf("unreadable image bundle: %v", err)
	}
}

func TestUnsealFailure(t *testing.T) {
	for wrote, want := range map[diskWrites]bool{diskUnknown: true, diskUnwritten: true, diskWritten: false} {
		if got := unsealFailure(wrote); got != want {
			t.Errorf("%v: got %v", wrote, got)
		}
	}
}

func TestStampDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk.qcow2")
	if err := os.WriteFile(path, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := stampDisk(path)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := stampDisk(path); err != nil || again.changedFrom(before) {
		t.Fatalf("an untouched image changed: %v", err)
	}
	// An overwrite in place, which leaves the size as it was.
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := f.WriteAt([]byte("x"), 100); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if after, err := stampDisk(path); err != nil || !after.changedFrom(before) {
		t.Fatalf("a write went unseen: %v", err)
	}
	if _, err := stampDisk(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("stamped a missing image")
	}
}

func TestQuietRestartError(t *testing.T) {
	for wrote, want := range map[diskWrites]string{
		diskUnwritten: "or writing to its disk;",
		diskUnknown:   "could not tell whether it wrote",
	} {
		err := quietRestartError("platypus_0", "/data/logs", wrote, false)
		if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "restarted itself") {
			t.Errorf("%v: %v", wrote, err)
		}
	}
}

func TestQuietRestartErrorAfterARetry(t *testing.T) {
	err := quietRestartError("platypus_0", "/data/logs", diskUnwritten, true)
	if !strings.Contains(err.Error(), "never booted, so platypus_0 kept its trial") || strings.Contains(err.Error(), "other slot") {
		t.Fatal(err)
	}
}

func TestGoldenImagesNeverRun(t *testing.T) {
	for _, golden := range []*vmdir.Golden{
		{State: vmdir.GoldenMaking},
		{State: vmdir.GoldenMade, Made: time.Unix(1, 0).UTC(), DiskSHA256: strings.Repeat("1", 64), TPMSHA256: strings.Repeat("2", 64)},
	} {
		r, _ := testRunner(t, map[string]string{})
		vm := testVM()
		vm.Schema, vm.ID, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", "om2200"
		vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
		vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
		vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), BIOSSHA256: strings.Repeat("0", 64)}
		vm.Provisioning, vm.Golden = vmdir.Provisioning{OptedOut: true, Complete: true}, golden
		if err := vm.Save(r.dir); err != nil {
			t.Fatal(err)
		}
		for name, data := range map[string]string{vmdir.DiskFile: "disk", filepath.Join(vmdir.TPMDir, vmdir.TPMStateFile): "TPM state"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(r.dir, name)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(r.dir, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		before := snapshot(t, r.dir)
		if _, err := r.open(context.Background()); err == nil || !strings.Contains(err.Error(), "golden image") {
			t.Fatalf("%s: %v", golden.State, err)
		}
		if after := snapshot(t, r.dir); !maps.Equal(before, after) {
			t.Fatalf("%s: open changed the directory: %v, now %v", golden.State, before, after)
		}
		options := Options{Dir: r.dir, Env: map[string]string{config.EnvAssets: t.TempDir()}, Log: io.Discard}
		if golden.State == vmdir.GoldenMaking {
			// One being made may still be running: Run says so, rather
			// than that its making did not finish.
			lock, err := vmdir.Lock(r.dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := Run(context.Background(), options); !errors.Is(err, vmdir.ErrLocked) {
				t.Fatalf("a running making: %v", err)
			}
			lock.Close()
			if err := Run(context.Background(), options); err == nil || !strings.Contains(err.Error(), "did not finish") {
				t.Fatalf("an interrupted making: %v", err)
			}
			continue
		}
		// So does the container's root supervisor, before it owns the
		// directory or makes the console directory.
		consoles := filepath.Join(t.TempDir(), "consoles")
		if _, err := Supervise(r.dir, map[string]string{config.EnvConsoles: consoles}, nil); err == nil || !strings.Contains(err.Error(), "golden image") {
			t.Fatalf("Supervise: %v", err)
		}
		if _, err := os.Lstat(consoles); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Supervise made the console directory: %v", err)
		}
		if after := snapshot(t, r.dir); !maps.Equal(before, after) {
			t.Fatalf("Supervise changed the directory: %v, now %v", before, after)
		}
		// Run refuses a made one before taking the lock, which it would
		// create in a directory that is typically read-only: with no lock,
		// and with one.
		for range 2 {
			if err := Run(context.Background(), options); err == nil || !strings.Contains(err.Error(), "golden image") {
				t.Fatalf("Run: %v", err)
			}
			if after := snapshot(t, r.dir); !maps.Equal(before, after) {
				t.Fatalf("Run changed the directory: %v, now %v", before, after)
			}
			if err := os.WriteFile(filepath.Join(r.dir, vmdir.LockFile), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			before = snapshot(t, r.dir)
		}
	}
}

// snapshot describes every file and directory in dir: its mode,
// modification time and contents.
func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files[path] = fmt.Sprint(info.Mode(), info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[path] += fmt.Sprintf(" %x", sha256.Sum256(data))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// savedVM saves an OM2200's vm.json, made by change, and a disk in r.dir.
func savedVM(t *testing.T, r *runner, change func(*vmdir.VM)) {
	t.Helper()
	vm := testVM()
	vm.Schema, vm.ID, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", "om2200"
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), BIOSSHA256: strings.Repeat("0", 64)}
	change(vm)
	if err := vm.Save(r.dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, vmdir.DiskFile), []byte("disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	// As preparation makes it.
	if err := os.Mkdir(filepath.Join(r.dir, vmdir.LogsDir), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestTPMStateIsRequiredOnceInitialized(t *testing.T) {
	state := filepath.Join(vmdir.TPMDir, vmdir.TPMStateFile)
	for _, c := range []struct {
		name  string
		vm    func(*vmdir.VM)
		files map[string]string
		ok    bool
	}{
		{"a new VM", func(vm *vmdir.VM) { vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{} }, nil, true},
		{"a new VM opted out", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{OptedOut: true, Complete: true}
		}, map[string]string{vmdir.TPMDir + "/": ""}, true},
		{"initialized, complete", func(vm *vmdir.VM) { vm.NeverBooted, vm.TPMInitialized = true, true }, map[string]string{state: "state"}, true},
		{"booted, complete", func(vm *vmdir.VM) {}, map[string]string{state: "state"}, true},
		{"initialized, no tpm/", func(vm *vmdir.VM) { vm.NeverBooted, vm.TPMInitialized = true, true }, nil, false},
		{"initialized, an empty tpm/", func(vm *vmdir.VM) { vm.TPMInitialized = true }, map[string]string{vmdir.TPMDir + "/": ""}, false},
		{"initialized, an empty state", func(vm *vmdir.VM) { vm.TPMInitialized = true }, map[string]string{state: ""}, false},
		{"initialized, a directory for a state", func(vm *vmdir.VM) { vm.TPMInitialized = true }, map[string]string{state + "/": ""}, false},
		// From an ogvm that did not record the TPM's initialization: the
		// guest has run if it booted or got past provisioning's login.
		{"booted, no tpm/", func(vm *vmdir.VM) { vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true} }, nil, false},
		{"provisioned, no tpm/", func(vm *vmdir.VM) { vm.NeverBooted = true }, nil, false},
		{"a password change started, no tpm/", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{PendingRootPassword: "Opengear2"}
		}, nil, false},
		{"booted, opted out, an empty tpm/", func(vm *vmdir.VM) { vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true} },
			map[string]string{vmdir.TPMDir + "/": ""}, false},
		{"opted out, an empty logs/", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{OptedOut: true, Complete: true}
		}, map[string]string{vmdir.LogsDir + "/": ""}, true},
		{"opted out, no logs/", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{OptedOut: true, Complete: true}
		}, map[string]string{"-" + vmdir.LogsDir: ""}, false},
		{"opted out, a serial log that is not a file", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{OptedOut: true, Complete: true}
		}, map[string]string{vmdir.LogsDir + "/20261215T231606.441115Z-serial.log/": ""}, false},
		{"booted, tpm/ with only swtpm's lock", func(vm *vmdir.VM) { vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true} },
			map[string]string{vmdir.TPMDir + "/.lock": ""}, false},
		{"provisioned, an empty tpm/", func(vm *vmdir.VM) { vm.NeverBooted = true }, map[string]string{vmdir.TPMDir + "/": ""}, false},
		// An opt-out VM that ran but never got to record its boot: a boot's
		// log, even an empty one, shows it was launched.
		{"opted out, its guest spoke, an empty tpm/", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{OptedOut: true, Complete: true}
		}, map[string]string{vmdir.TPMDir + "/": "", vmdir.LogsDir + "/20261215T231606.441115Z-serial.log": "SeaBIOS"}, false},
		{"opted out, a silent boot, an empty tpm/", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{OptedOut: true, Complete: true}
		}, map[string]string{vmdir.TPMDir + "/": "", vmdir.LogsDir + "/20261215T231606.441115Z-serial.log": ""}, false},
	} {
		r, _ := testRunner(t, map[string]string{})
		savedVM(t, r, c.vm)
		for name, data := range c.files {
			if gone, ok := strings.CutPrefix(name, "-"); ok {
				if err := os.RemoveAll(filepath.Join(r.dir, gone)); err != nil {
					t.Fatal(err)
				}
				continue
			}
			path := filepath.Join(r.dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(name, "/") {
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		before := snapshot(t, r.dir)
		_, err := r.open(context.Background())
		if c.ok != (err == nil) || err != nil && !strings.Contains(err.Error(), "Restore the TPM state that matches the disk") {
			t.Errorf("%s: %v", c.name, err)
		}
		if c.ok {
			// The state is recorded once it is there, whatever it was
			// inferred from.
			_, state := c.files[filepath.Join(vmdir.TPMDir, vmdir.TPMStateFile)]
			vm, err := vmdir.Load(r.dir)
			if err != nil {
				t.Fatal(err)
			}
			if vm.TPMInitialized != state {
				t.Errorf("%s: tpm_initialized %v", c.name, vm.TPMInitialized)
			}
			continue
		}
		// Refused: nothing but the status changed.
		after := snapshot(t, r.dir)
		delete(after, filepath.Join(r.dir, vmdir.StatusFile))
		delete(before, r.dir)
		delete(after, r.dir)
		if !maps.Equal(before, after) {
			t.Errorf("%s: open changed the directory: %v, now %v", c.name, before, after)
		}
	}
}

func TestTPMInitializedIsRecordedOrTheBootFails(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	savedVM(t, r, func(vm *vmdir.VM) { vm.NeverBooted = true })
	vm, err := vmdir.Load(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{vm: vm}
	if err := os.Mkdir(filepath.Join(r.dir, vmdir.TPMDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := tpmInitialized(r.dir, m.vm); err == nil || m.vm.TPMInitialized {
		t.Fatalf("without a state: %v, %v", m.vm.TPMInitialized, err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile), []byte("state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tpmInitialized(r.dir, m.vm); err != nil || !m.vm.TPMInitialized {
		t.Fatalf("with a state: %v, %v", m.vm.TPMInitialized, err)
	}
	if saved, err := vmdir.Load(r.dir); err != nil || !saved.TPMInitialized {
		t.Fatalf("vm.json: %v", err)
	}
}

func TestBootRefusesLostTPMStateBeforeTouchingTheDisk(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	savedVM(t, r, func(vm *vmdir.VM) { vm.TPMInitialized = true })
	vm, err := vmdir.Load(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, r.dir)
	// The state went between boots: no disk, tools or QEMU are needed to
	// refuse it.
	if _, _, err := r.boot(context.Background(), &machine{vm: vm}, 2); err == nil || !strings.Contains(err.Error(), "Restore the TPM state that matches the disk") {
		t.Fatalf("got %v", err)
	}
	if after := snapshot(t, r.dir); !maps.Equal(before, after) {
		t.Fatalf("boot changed the directory: %v, now %v", before, after)
	}
}
