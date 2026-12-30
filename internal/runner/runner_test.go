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
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/serial"
	"github.com/philsphicas/ogvm/internal/usb"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

func testRunner(t *testing.T, env map[string]string) (*runner, *bytes.Buffer) {
	t.Helper()
	settings, _, err := config.Parse(env)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	r := &runner{dir: t.TempDir(), env: env, settings: settings, log: &log, node: "og1"}
	t.Cleanup(func() {
		// Its heartbeat must not run on into other tests.
		if r.stopHeartbeat != nil {
			r.stopHeartbeat()
		}
	})
	return r, &log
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
	vm := testVM()
	vm.Platform, vm.Assets.BIOSSHA256 = "om2200", assets.Pinned().CurrentBIOS().SHA256
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 3072}
	for _, env := range []map[string]string{{config.EnvCPUs: "17"}, {config.EnvMemory: "1024"}} {
		r, _ = testRunner(t, env)
		for _, base := range []*vmdir.VM{nil, vm} {
			if _, _, err := r.resources(spec, base); err == nil {
				t.Errorf("%v accepted", env)
			}
		}
	}
	// The settings change a VM's for the run, each unset one keeping the
	// recorded value, which stays as it was.
	for _, tc := range []struct {
		env       map[string]string
		cpus, mem int
	}{
		{map[string]string{}, 4, 3072},
		{map[string]string{config.EnvCPUs: "2"}, 2, 3072},
		{map[string]string{config.EnvMemory: "2048"}, 4, 2048},
		{map[string]string{config.EnvCPUs: "8", config.EnvMemory: "16384"}, 8, 16384},
	} {
		r, _ = testRunner(t, tc.env)
		if cpus, mem, err := r.resources(spec, vm); err != nil || cpus != tc.cpus || mem != tc.mem {
			t.Errorf("%v: got %d, %d, %v", tc.env, cpus, mem, err)
		}
	}
	if *vm.Resources != (vmdir.Resources{CPUs: 4, MemoryMiB: 3072}) {
		t.Fatalf("the recorded resources changed: %+v", vm.Resources)
	}
}

func testVM() *vmdir.VM {
	return &vmdir.VM{Model: "OM2248-10G", Firmware: vmdir.Firmware{Version: "25.11.9", BundleSHA256: strings.Repeat("0", 64)},
		Provisioning: vmdir.Provisioning{Hostname: "og1", Complete: true}}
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

func TestUSBConflicts(t *testing.T) {
	saved := containerUSB
	t.Cleanup(func() { containerUSB = saved })
	containerUSB = t.TempDir()
	failed := &vmdir.VM{Provisioning: vmdir.Provisioning{Failure: "import refused"}}
	for _, tc := range []struct {
		setting, value string
		vm             *vmdir.VM
		manifest       bool
		want           string
	}{
		{config.EnvRootPassword, "", nil, true, ""},
		{config.EnvHostname, "og1", nil, false, ""},
		{config.EnvHostname, "og1", nil, true, "first-boot settings"},
		{config.EnvRootPassword, "Example123", testVM(), true, "first-boot settings"},
		{config.EnvGolden, "/golden", nil, true, "new clone"},
		{config.EnvGolden, "/golden", &vmdir.VM{Clone: &vmdir.Clone{}, Provisioning: vmdir.Provisioning{Complete: true}}, true, ""},
		{config.EnvGoldenMake, "1", nil, false, "making a golden image"},
		{config.EnvRootPassword, "", &vmdir.VM{}, true, "did not finish"},
		{config.EnvRootPassword, "", failed, true, "did not finish"},
		{config.EnvRootPassword, "", failed, false, ""},
	} {
		r, _ := testRunner(t, map[string]string{tc.setting: tc.value})
		r.usb = &usb.Folder{Manifest: tc.manifest}
		err := r.checkUSB(tc.vm)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s, manifest %t: want %q, got %v", tc.setting, tc.manifest, tc.want, err)
		}
	}
}

func TestVMDirectoryThroughUSBAlias(t *testing.T) {
	saved := containerUSB
	t.Cleanup(func() { containerUSB = saved })
	containerUSB = t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(containerUSB, alias); err != nil {
		t.Fatal(err)
	}
	folder, err := usb.Inspect(t.Context(), containerUSB)
	if err != nil {
		t.Fatal(err)
	}
	r := runner{dir: filepath.Join(alias, "new"), usb: folder}
	if err := r.checkUSB(nil); err == nil || !strings.Contains(err.Error(), "separate folders") {
		t.Fatalf("VM directory inside /usb: %v", err)
	}
}

func TestConsoleDir(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	saved := containerConsoles
	t.Cleanup(func() { containerConsoles = saved })
	containerConsoles = filepath.Join(t.TempDir(), "consoles")
	if got, ports, err := r.consoleDir(); err != nil || got != filepath.Join(r.dir, "consoles") || ports {
		t.Fatal(got, ports, err)
	}
	if err := os.Mkdir(containerConsoles, 0o755); err != nil {
		t.Fatal(err)
	}
	if got, ports, err := r.consoleDir(); err != nil || got != filepath.Join(containerConsoles, "og1") || !ports {
		t.Fatal(got, ports, err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvConsoles: "/somewhere"})
	if got, ports, _ := r.consoleDir(); got != "/somewhere" || !ports {
		t.Fatal(got, ports)
	}
	// A relative directory is made absolute, so clients elsewhere find it.
	r, _ = testRunner(t, map[string]string{config.EnvConsoles: "consoles"})
	if got, _, _ := r.consoleDir(); !filepath.IsAbs(got) {
		t.Fatal(got)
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
	// The oldest boot's logs were rotated.
	for _, suffix := range []string{"-serial.log.1", "-qemu.log.1"} {
		if err := os.WriteFile(filepath.Join(dir, stamps[0]+suffix), nil, 0o600); err != nil {
			t.Fatal(err)
		}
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

func trustSigner(t *testing.T, cert *x509.Certificate) {
	t.Helper()
	pins := bundle.TrustedSigners
	t.Cleanup(func() { bundle.TrustedSigners = pins })
	bundle.TrustedSigners = append(pins, bundle.CertPin(cert))
}

// testCert is a self-signed certificate (PEM) trusted for this test, and its pin.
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
	trustSigner(t, cert)
	return string(bundle.EncodeCertificate(cert)), bundle.CertPin(cert)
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
	// A file is no directory.
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := makeReachable(dir, filepath.Join(dir, "file")); err == nil {
		t.Fatal("took a file for a directory")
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

// kernelStore is an asset store with an ogvm kernel of each name, and
// their SHA256s.
func kernelStore(t *testing.T, names ...string) (assets.Store, map[string]string) {
	t.Helper()
	store, sums := assets.Store{Dir: t.TempDir()}, map[string]string{}
	for _, name := range names {
		data := []byte("ogvm kernel " + name)
		sums[name] = fmt.Sprintf("%x", sha256.Sum256(data))
		writeFile(t, filepath.Join(store.Dir, "kernels", sums[name]+".zImage"), data, 0o444)
	}
	return store, sums
}

// useKernels makes this ogvm's kernels, for the test, those of sums by
// release.
func useKernels(t *testing.T, sums map[string]string) {
	t.Helper()
	useAssets(t, func(p *assets.Pins) {
		p.Kernels = nil
		for _, release := range slices.Sorted(maps.Keys(sums)) {
			p.Kernels = append(p.Kernels, assets.Kernel{Release: release, URL: "https://k", SHA256: sums[release]})
		}
	})
}

func TestStageKernel(t *testing.T) {
	r, log := testRunner(t, map[string]string{})
	var sums map[string]string
	r.store, sums = kernelStore(t, "this", "missing")
	if err := os.Remove(filepath.Join(r.store.Dir, "kernels", sums["missing"]+".zImage")); err != nil {
		t.Fatal(err)
	}
	useKernels(t, map[string]string{"6.18.33-og": sums["this"], "6.6.84-og": sums["missing"]})
	cm, err := model.Lookup("CM8148-10G")
	if err != nil {
		t.Fatal(err)
	}
	// The VM last booted another kernel for the release, which the store
	// does not have.
	vm := &vmdir.VM{Assets: vmdir.Assets{Kernels: map[string]string{"6.18.33-og": strings.Repeat("0", 64)}}}
	m := &machine{vm: vm, model: cm, rundir: t.TempDir()}
	firmware := filepath.Join(t.TempDir(), "kernel.bin")
	if err := os.WriteFile(firmware, fakeZImage(t, "6.18.33-og", newc()), 0o600); err != nil {
		t.Fatal(err)
	}
	kernel, initrd, k, err := r.stageKernel(m, firmware)
	if err != nil {
		t.Fatal(err)
	}
	if kernel != filepath.Join(r.store.Dir, "kernels", sums["this"]+".zImage") || k != (bootKernel{"6.18.33-og", sums["this"]}) {
		t.Fatal(kernel, k)
	}
	if got, err := os.ReadFile(initrd); err != nil || !bytes.Equal(got, newc()) {
		t.Fatalf("initramfs %q %v", got, err)
	}
	// A release this ogvm has no kernel for is an error.
	if err := os.WriteFile(firmware, fakeZImage(t, "5.10.0-og", newc()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := r.stageKernel(m, firmware); err == nil || !strings.Contains(err.Error(), "no ogvm kernel for the firmware's kernel 5.10.0-og (it has kernels for 6.18.33-og, 6.6.84-og)") {
		t.Fatalf("an unknown release: %v", err)
	}
	// So is this ogvm's kernel missing from its store.
	if err := os.WriteFile(firmware, fakeZImage(t, "6.6.84-og", newc()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := r.stageKernel(m, firmware); err == nil || !strings.Contains(err.Error(), "does not have the ogvm kernel") {
		t.Fatalf("a missing kernel: %v", err)
	}
	if log.Len() != 0 || len(vm.Assets.Kernels) != 1 {
		t.Fatalf("recorded %v; log: %s", vm.Assets.Kernels, log)
	}
}

// TestRecordAssets checks that a boot records in vm.json the QEMU build and
// ogvm kernel it uses, where they are not those the VM last used: another
// build, the first boot of a release, as after an upgrade, or another
// kernel for a release, as after a newer ogvm's.
func TestRecordAssets(t *testing.T) {
	r, log := testRunner(t, map[string]string{})
	cm, err := model.Lookup("CM8148-10G")
	if err != nil {
		t.Fatal(err)
	}
	vm := testVM()
	vm.Schema, vm.ID, vm.Model, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", cm.Name, string(cm.Platform)
	vm.Resources = &vmdir.Resources{CPUs: 2, MemoryMiB: 2048}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	sum := func(s string) string { return strings.Repeat(s, 64) }
	original := map[string]string{"6.18.33-og": sum("a")}
	vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: sum("0"), Kernels: original}
	build := assets.QEMUBuild{ID: "9.2.4-ffffffffffff", ManifestSHA256: sum("f")}
	m := &machine{vm: vm, model: cm, qemuBuild: build}

	// A save that fails leaves the VM as it was.
	dir := r.dir
	r.dir = filepath.Join(dir, "missing")
	if err := r.recordAssets(m, bootKernel{"6.6.84-og", sum("b")}); err == nil {
		t.Fatal("a failed save was not reported")
	}
	if m.vm.Assets.QEMU != "9.2.4-0123456789ab" || len(m.vm.Assets.Kernels) != 1 || log.Len() != 0 {
		t.Fatalf("after a failed save: %+v; log: %s", m.vm.Assets, log)
	}
	r.dir = dir

	record := func(k bootKernel, kernels map[string]string, logged ...string) {
		t.Helper()
		log.Reset()
		if err := r.recordAssets(m, k); err != nil {
			t.Fatal(err)
		}
		loaded, err := vmdir.Load(r.dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range []vmdir.Assets{m.vm.Assets, loaded.Assets} {
			if a.QEMU != build.ID || a.QEMUManifestSHA256 != build.ManifestSHA256 || !maps.Equal(a.Kernels, kernels) {
				t.Fatalf("recorded %+v, in vm.json %+v", m.vm.Assets, loaded.Assets)
			}
		}
		if strings.Count(log.String(), "\n") != len(logged) {
			t.Fatalf("log: %s", log)
		}
		for _, want := range logged {
			if !strings.Contains(log.String(), want) {
				t.Fatalf("log: %s, want %q", log, want)
			}
		}
	}
	// Another QEMU build, and a new release, in one save.
	record(bootKernel{"6.6.84-og", sum("b")}, map[string]string{"6.18.33-og": sum("a"), "6.6.84-og": sum("b")},
		"running on this ogvm's QEMU build 9.2.4-ffffffffffff; the VM last used 9.2.4-0123456789ab",
		"the firmware's kernel is now 6.6.84-og: booting the ogvm kernel "+sum("b"))
	if len(original) != 1 {
		t.Fatalf("the original record changed: %v", original)
	}
	// Another kernel for a release.
	record(bootKernel{"6.6.84-og", sum("c")}, map[string]string{"6.18.33-og": sum("a"), "6.6.84-og": sum("c")},
		"booting this ogvm's kernel "+sum("c")+" for 6.6.84-og; the VM last booted "+sum("b"))
	// Once recorded, nothing changes; nor on an OM2200, which has no kernel.
	record(bootKernel{"6.6.84-og", sum("c")}, map[string]string{"6.18.33-og": sum("a"), "6.6.84-og": sum("c")})
	record(bootKernel{}, map[string]string{"6.18.33-og": sum("a"), "6.6.84-og": sum("c")})
}

// TestEachPlatformUsesItsQEMU checks that a new VM, a golden image, a clone
// and a VM started again each ask the store, here an empty one, for the QEMU
// build of their platform, also where they last used the other platform's.
func TestEachPlatformUsesItsQEMU(t *testing.T) {
	sum := func(s string) string { return strings.Repeat(s, 64) }
	builds := map[model.Platform]assets.QEMUBuild{
		model.OM2200: {ID: "9.2.4-0123456789ab", ManifestSHA256: sum("0")},
		model.CM8100: {ID: "9.2.4-ffffffffffff", ManifestSHA256: sum("1")},
	}
	useAssets(t, func(p *assets.Pins) { p.QEMU = builds })
	for name, last := range map[string]vmdir.Assets{
		"OM2248-10G": {QEMU: builds[model.CM8100].ID, QEMUManifestSHA256: sum("1"), BIOSSHA256: sum("2")},
		"CM8148-10G": {QEMU: builds[model.OM2200].ID, QEMUManifestSHA256: sum("0"), Kernels: map[string]string{"6.18.33-og": sum("3")}},
	} {
		m, err := model.Lookup(name)
		if err != nil {
			t.Fatal(err)
		}
		saved := func(golden *vmdir.Golden) string {
			dir, vm := t.TempDir(), testVM()
			vm.Schema, vm.ID, vm.Model, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", m.Name, string(m.Platform)
			vm.Resources = &vmdir.Resources{CPUs: 2, MemoryMiB: 2048}
			vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
			vm.Assets, vm.Golden = last, golden
			vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
			if err := vm.Save(dir); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, vmdir.LockFile), nil, 0o600)
			writeFile(t, filepath.Join(dir, vmdir.TPMDir, vmdir.TPMStateFile), []byte("TPM state"), 0o600)
			return dir
		}
		made := &vmdir.Golden{State: vmdir.GoldenMade, Made: time.Unix(1, 0).UTC(), DiskSHA256: sum("4"), TPMSHA256: sum("5")}
		for what, tc := range map[string]struct {
			dir string
			env map[string]string
		}{
			"a new VM":           {t.TempDir(), map[string]string{config.EnvModel: name, config.EnvFirmware: "/missing.raucb"}},
			"a golden image":     {t.TempDir(), map[string]string{config.EnvModel: name, config.EnvFirmware: "/missing.raucb", config.EnvGoldenMake: "1"}},
			"a clone":            {t.TempDir(), map[string]string{config.EnvGolden: saved(made)}},
			"a VM started again": {saved(nil), map[string]string{}},
		} {
			tc.env[config.EnvAssets], tc.env[config.EnvRootPassword] = t.TempDir(), ""
			err := Run(context.Background(), Options{Dir: tc.dir, Env: tc.env, Log: io.Discard})
			if want := "does not have ogvm's QEMU build " + builds[m.Platform].ID; err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s, %s: got %v, want %q", name, what, err, want)
			}
		}
	}
}

func TestFirmware(t *testing.T) {
	savedBaked, savedMounted := bakedFirmware, mountedFirmware
	t.Cleanup(func() { bakedFirmware, mountedFirmware = savedBaked, savedMounted })
	others := map[string]string{}
	for _, name := range strings.Split("abcdefg", "") {
		others["firmware/"+name+".txt"] = ""
	}
	for what, tc := range map[string]struct {
		// files are made in a new folder, where baked.raucb is the image's
		// bundle and firmware.raucb and firmware are mounted. A name
		// ending in / is a folder; data starting with -> is a symlink.
		files map[string]string
		env   string // OGVM_FIRMWARE
		baked string // the image's bundle, if any
		// want is the bundle found, and place where; or err the error.
		want, place, err string
	}{
		"none":                         {err: "there is no firmware bundle to create a VM from: mount one at "},
		"OGVM_FIRMWARE first":          {files: map[string]string{"given.raucb": "a", "firmware.raucb": "b"}, env: "given.raucb", want: "given.raucb", place: "given.raucb"},
		"OGVM_FIRMWARE, not there":     {env: "gone.raucb", want: "gone.raucb", place: "gone.raucb"},
		"OGVM_FIRMWARE, a symlink":     {files: map[string]string{"given.raucb": "a", "link.raucb": "->given.raucb"}, env: "link.raucb", want: "given.raucb", place: "link.raucb"},
		"OGVM_FIRMWARE, dangling":      {files: map[string]string{"link.raucb": "->gone.raucb"}, env: "link.raucb", err: "gone.raucb: no such file"},
		"OGVM_FIRMWARE, a folder":      {files: map[string]string{"fw/nos/a.raucb": "a", "fw/readme.txt": "", "fw/.b.raucb": "b", "fw/.old/c.raucb": "c"}, env: "fw", want: "fw/nos/a.raucb", place: "fw"},
		"OGVM_FIRMWARE, .. past link":  {files: map[string]string{"real/sub/": "", "real/fw/a.raucb": "a", "fw/a.raucb": "b", "link": "->real/sub"}, env: "link/../fw", want: "real/fw/a.raucb", place: "link/../fw"},
		"/firmware.raucb first":        {files: map[string]string{"firmware.raucb": "a", "firmware/b.raucb": "b"}, want: "firmware.raucb", place: "firmware.raucb"},
		"/firmware":                    {files: map[string]string{"firmware/nos/b.raucb": "b"}, want: "firmware/nos/b.raucb", place: "firmware"},
		"a missing file given with -v": {files: map[string]string{"firmware.raucb/": ""}, err: "firmware.raucb is an empty folder, not a firmware bundle: the path given with -v is probably wrong"},
		"an image at /firmware.raucb":  {files: map[string]string{"firmware.raucb/b.raucb": "b"}, want: "firmware.raucb/b.raucb", place: "firmware.raucb"},
		"an empty folder":              {files: map[string]string{"firmware/": ""}, err: "firmware holds no firmware bundle (.raucb file): it is empty"},
		"a folder of other files":      {files: others, err: "firmware/e.txt, and 2 more"},
		"a folder of two":              {files: map[string]string{"firmware/a.raucb": "a", "firmware/b/c.raucb": "c"}, err: "firmware holds 2 firmware bundles (.raucb files), "},
		"the image's":                  {baked: "a", want: "baked.raucb", place: "baked.raucb"},
		"the image's, given again":     {files: map[string]string{"given.raucb": "a", "firmware/a.raucb": "a"}, env: "given.raucb", baked: "a", want: "baked.raucb", place: "baked.raucb"},
		"the image's, another given":   {files: map[string]string{"given.raucb": "b"}, env: "given.raucb", baked: "a", err: "OGVM_FIRMWARE names another bundle than this image's own"},
		"the image's, another mounted": {files: map[string]string{"firmware.raucb": "b"}, baked: "a", err: "firmware.raucb holds another bundle than this image's own"},
		"the image's, unreadable":      {files: map[string]string{"baked.raucb/": "", "given.raucb": "a"}, env: "given.raucb", err: "the image's firmware bundle: "},
	} {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if tc.baked != "" {
			tc.files = maps.Clone(tc.files)
			if tc.files == nil {
				tc.files = map[string]string{}
			}
			tc.files["baked.raucb"] = tc.baked
		}
		for name, data := range tc.files {
			path := filepath.Join(root, name)
			var err error
			switch {
			case strings.HasSuffix(name, "/"):
				err = os.MkdirAll(path, 0o755)
			case strings.HasPrefix(data, "->"):
				err = os.Symlink(filepath.Join(root, data[2:]), path)
			default:
				writeFile(t, path, []byte(data), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		bakedFirmware = filepath.Join(root, "baked.raucb")
		mountedFirmware = []string{filepath.Join(root, "firmware.raucb"), filepath.Join(root, "firmware")}
		env := map[string]string{}
		if tc.env != "" {
			// Not filepath.Join, which would clean a .. away.
			env[config.EnvFirmware] = root + "/" + tc.env
		}
		r, _ := testRunner(t, env)
		got, place, err := r.firmware()
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: got %v, want %q", what, err, tc.err)
			}
		} else if err != nil || got != filepath.Join(root, tc.want) || place != root+"/"+tc.place {
			t.Errorf("%s: got %s at %s, %v", what, got, place, err)
		}
	}
	// A folder ogvm may not read says so, and what to do.
	if os.Getuid() != 0 {
		dir := t.TempDir()
		bakedFirmware, mountedFirmware = filepath.Join(dir, "baked.raucb"), nil
		fw := filepath.Join(dir, "fw")
		if err := os.Mkdir(fw, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(fw, 0o755) })
		r, _ := testRunner(t, map[string]string{config.EnvFirmware: fw})
		if _, _, err := r.firmware(); err == nil || !strings.HasPrefix(err.Error(), "OGVM_FIRMWARE: ") || !strings.Contains(err.Error(), "chmod a+r") {
			t.Errorf("unreadable: %v", err)
		}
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
		m := machine{vm: testVM(), wrote: wrote}
		m.vm.Platform, m.vm.Model = "cm8100", "CM8148-10G"
		err := m.quietRestartError("platypus_0", "/data/logs", "")
		if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "restarted itself") ||
			!strings.Contains(err.Error(), "because the VM's TPM state is not what it was") {
			t.Errorf("%v: %v", wrote, err)
		}
	}
}

// The likely causes are what the disk keys are sealed against: on OM2200,
// the model and BIOS, but not the CPUs and memory.
func TestUnsealCause(t *testing.T) {
	vm := testVM()
	vm.Platform = "om2200"
	for bios, want := range map[string]string{
		assets.Pinned().CurrentBIOS().SHA256: "its model or BIOS",
	} {
		vm.Assets.BIOSSHA256 = bios
		if got := unsealCause(vm); !strings.Contains(got, want) || strings.Contains(got, "CPUs") {
			t.Errorf("BIOS %s: %q", bios, got)
		}
	}
	vm.Platform, vm.Model, vm.Assets.BIOSSHA256 = "cm8100", "CM8148-10G", ""
	if got := unsealCause(vm); got != "the VM's TPM state is" {
		t.Errorf("CM8100: %q", got)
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

func TestProvisioningState(t *testing.T) {
	for want, p := range map[string]vmdir.Provisioning{
		vmdir.ProvisioningPending:  {},
		vmdir.ProvisioningFailed:   {Failure: "no setup stick"},
		vmdir.ProvisioningComplete: {Complete: true, Hostname: "og1"},
		// As a golden image's.
		vmdir.ProvisioningOptedOut: {OptedOut: true, Complete: true},
	} {
		if got := provisioningState(p); got != want {
			t.Errorf("%+v: %s, want %s", p, got, want)
		}
	}
}

func TestSetupAdvice(t *testing.T) {
	// The forms of an empty error, which may come with a real reason.
	for failure, busy := range map[string]bool{
		"setting the hostname: error={}": true,
		"applying the startup config: ogshared.rest_exceptions.RestStatusError: {'error': {}}": true,
		`applying the startup config: {; "error": {}; }`:                                       true,
		"applying the startup config: * Push on record 1 in the supplied list failed; *   error={}; " +
			"* Push on record 2 in the supplied list failed; *   Invalid value for port": true,
		"applying the startup config: Invalid value for enabled": false,
	} {
		if got := setupAdvice(failure); strings.Contains(got, "CPU to spare") != busy || !strings.Contains(got, "correct the settings") {
			t.Errorf("%s: %s", failure, got)
		}
	}
}

func TestHeartbeatStopsBeforeTheLastStatus(t *testing.T) {
	saved := heartbeatEvery
	heartbeatEvery = 10 * time.Millisecond
	t.Cleanup(func() { heartbeatEvery = saved })
	r, _ := testRunner(t, map[string]string{})
	r.publishing = true
	r.publish(func(s *vmdir.Status) { s.State = vmdir.StateRunning })
	first, err := vmdir.ReadStatus(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	r.stopHeartbeat = r.heartbeat()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if s, err := vmdir.ReadStatus(r.dir); err == nil && s.Updated.After(first.Updated) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no heartbeat")
		}
	}
	r.publishLast(nil)
	last, err := vmdir.ReadStatus(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if s, err := vmdir.ReadStatus(r.dir); err != nil || !s.Updated.Equal(last.Updated) || s.State != vmdir.StateStopped {
		t.Fatalf("a heartbeat after the last status: %+v, %v", s, err)
	}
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

// initializedOnly makes a VM that only its record of the TPM's state shows
// to have run.
func initializedOnly(vm *vmdir.VM) {
	vm.NeverBooted, vm.TPMInitialized, vm.Provisioning = true, true, vmdir.Provisioning{OptedOut: true, Complete: true}
}

func TestInterruptedSetup(t *testing.T) {
	r, _ := testRunner(t, map[string]string{config.EnvHostname: "different"})
	savedVM(t, r, func(vm *vmdir.VM) {
		vm.Schema, vm.TPMInitialized = vmdir.SetupSchema, true
		vm.Provisioning = vmdir.Provisioning{Hostname: "og1", FactoryPassword: true}
	})
	tmp := filepath.Join(r.dir, vmdir.TmpDir)
	dir := filepath.Join(tmp, setupDir)
	writeFile(t, filepath.Join(dir, stick), []byte("stick"), 0o600)
	writeFile(t, filepath.Join(dir, vmdir.DiskFile), []byte("fresh"), 0o600)
	writeFile(t, filepath.Join(tmp, "attempt.json"), []byte("interrupted"), 0o600)
	writeFile(t, filepath.Join(r.dir, vmdir.LogsDir, "20261215T231606.441115Z-serial.log"), []byte("started"), 0o600)
	vm, err := r.open(t.Context())
	defer r.publishLast(err)
	if err != nil {
		t.Fatal(err)
	}
	if !vm.NeverBooted || vm.TPMInitialized || vm.Provisioning.Hostname != "og1" || vm.Schema != vmdir.SetupSchema {
		t.Fatalf("did not restore the unbooted VM: %+v", vm)
	}
	if data, err := os.ReadFile(filepath.Join(r.dir, vmdir.DiskFile)); err != nil || string(data) != "fresh" {
		t.Fatalf("disk %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "attempt.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old boot attempt: %v", err)
	}
	writeFile(t, filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile), []byte("state"), 0o600)
	if err := tpmInitialized(r.dir, vm); err != nil {
		t.Fatal(err)
	}
	if saved, err := vmdir.Load(r.dir); err != nil || saved.Schema != vmdir.SetupSchema {
		t.Fatalf("older runners could open the pending VM: %v", err)
	}
	qemu, err := os.Open(filepath.Join(dir, stick))
	if err != nil {
		t.Fatal(err)
	}
	defer qemu.Close()
	if err := r.finishSetup(&machine{vm: vm, rundir: tmp}, true, ""); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(qemu); err != nil || len(data) != 0 {
		t.Fatalf("QEMU can still read the setup stick: %q, %v", data, err)
	}
	saved, err := vmdir.Load(r.dir)
	if err != nil || saved.Schema != vmdir.Schema || !saved.Provisioning.Complete || saved.ID != "0123456789abcdef01234567" {
		t.Fatalf("after setup: %+v, %v", saved, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("setup files left behind: %v", err)
	}
}

// commit keeps a new VM's fresh disk for its first boot, but not a golden
// image's, which that boot makes.
func TestCommitKeepsAFreshDisk(t *testing.T) {
	m, err := model.Lookup("OM2248-10G")
	if err != nil {
		t.Fatal(err)
	}
	for _, golden := range []bool{false, true} {
		r, _ := testRunner(t, map[string]string{})
		var vm *vmdir.VM
		savedVM(t, r, func(v *vmdir.VM) {
			v.NeverBooted, v.Provisioning, vm = true, vmdir.Provisioning{OptedOut: true, Complete: true}, v
			if golden {
				v.Golden = &vmdir.Golden{State: vmdir.GoldenMaking}
			}
		})
		if err := os.Mkdir(filepath.Join(r.dir, vmdir.TmpDir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := r.commit(t.Context(), t.TempDir(), vm, m, nil); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(r.dir, vmdir.TmpDir, setupDir, vmdir.DiskFile))
		saved, loadErr := vmdir.Load(r.dir)
		if vm.AwaitingLogin == golden || errors.Is(err, os.ErrNotExist) != golden || !golden && string(data) != "disk" ||
			loadErr != nil || (saved.Schema == vmdir.SetupSchema) == golden {
			t.Fatalf("golden %t: awaiting login %t, the fresh disk %q, %v; saved %+v, %v", golden, vm.AwaitingLogin, data, err, saved, loadErr)
		}
	}
}

// A new VM without settings stopped before its first login prompt starts
// over on its fresh disk: the firmware cannot finish its configuration
// database if it was stopped while making it.
func TestStoppedBeforeTheFirstLoginPrompt(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		awaiting, kept, restored bool
	}{
		{"awaiting the prompt", true, true, true},
		{"from an ogvm that kept no fresh disk", true, false, false},
		{"after the prompt", false, true, false},
	} {
		r, log := testRunner(t, map[string]string{})
		savedVM(t, r, func(vm *vmdir.VM) {
			vm.NeverBooted, vm.TPMInitialized, vm.AwaitingLogin = true, true, tc.awaiting
			vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
		})
		kept := filepath.Join(r.dir, vmdir.TmpDir, setupDir)
		if tc.kept {
			writeFile(t, filepath.Join(kept, vmdir.DiskFile), []byte("fresh"), 0o600)
		}
		state := filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile)
		writeFile(t, state, []byte("state"), 0o600)
		writeFile(t, filepath.Join(r.dir, vmdir.LogsDir, "20261215T231606.441115Z-serial.log"), []byte("started"), 0o600)
		vm, err := r.open(t.Context())
		r.publishLast(err)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		disk, _ := os.ReadFile(filepath.Join(r.dir, vmdir.DiskFile))
		_, stateErr := os.Stat(state)
		_, keptErr := os.Stat(kept)
		// The fresh disk stays for another stop, until the prompt.
		if (string(disk) == "fresh") != tc.restored || vm.TPMInitialized == tc.restored || errors.Is(stateErr, os.ErrNotExist) != tc.restored ||
			strings.Contains(log.String(), "starting again on a fresh disk") != tc.restored || errors.Is(keptErr, os.ErrNotExist) == tc.restored {
			t.Fatalf("%s: disk %q, TPM initialized %t, its state %v, the fresh disk %v\n%s", tc.name, disk, vm.TPMInitialized, stateErr, keptErr, log)
		}
	}
}

func TestUnfinishedLegacySetup(t *testing.T) {
	r, _ := testRunner(t, nil)
	savedVM(t, r, func(vm *vmdir.VM) { vm.Provisioning = vmdir.Provisioning{} })
	_, err := r.open(t.Context())
	defer r.publishLast(err)
	if err == nil || !strings.Contains(err.Error(), "finish it with that version or create a new VM") {
		t.Fatalf("unfinished console setup: %v", err)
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
		{"a new VM opted out", func(vm *vmdir.VM) {
			vm.NeverBooted, vm.Provisioning = true, vmdir.Provisioning{OptedOut: true, Complete: true}
		}, map[string]string{vmdir.TPMDir + "/": ""}, true},
		{"initialized, complete", func(vm *vmdir.VM) { vm.NeverBooted, vm.TPMInitialized = true, true }, map[string]string{state: "state"}, true},
		{"booted, complete", func(vm *vmdir.VM) {}, map[string]string{state: "state"}, true},
		// Only the record says the TPM made its state: no boot, no
		// provisioning, an empty logs/.
		{"initialized, no tpm/", initializedOnly, nil, false},
		{"initialized, an empty tpm/", initializedOnly, map[string]string{vmdir.TPMDir + "/": ""}, false},
		{"initialized, an empty state", initializedOnly, map[string]string{state: ""}, false},
		{"initialized, a directory for a state", initializedOnly, map[string]string{state + "/": ""}, false},
		// From an ogvm that did not record the TPM's initialization: the
		// guest has run if it booted or got past provisioning's login.
		{"booted, no tpm/", func(vm *vmdir.VM) { vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true} }, nil, false},
		{"provisioned, no tpm/", func(vm *vmdir.VM) { vm.NeverBooted = true }, nil, false},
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
		vm, err := r.open(context.Background())
		if c.ok != (err == nil) || err != nil && !strings.Contains(err.Error(), "Restore the TPM state that matches the disk") {
			t.Errorf("%s: %v", c.name, err)
		}
		if c.ok {
			// Recorded by a boot, once QEMU has started: open saves nothing.
			if saved, err := vmdir.Load(r.dir); err != nil || saved.TPMInitialized != vm.TPMInitialized {
				t.Fatalf("%s: open saved vm.json: %v", c.name, err)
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

func TestLinksEndedTakesTheLastStates(t *testing.T) {
	r, log := testRunner(t, map[string]string{})
	r.publishing = true
	// As last seen: present and wired. The watcher, in this namespace, has
	// no supervisor to wire it.
	m := &machine{ports: []port{{name: "net1", link: "the container's net1, MTU 9500", linked: true, carrier: true,
		state: netwire.State{Port: "net1", Present: true, Wired: true, Carrier: true, MTU: 9500}}}}
	m.links = netwire.Watch([]string{"net1"}, "unwired", func(string, ...any) {})
	r.linksEnded(m)
	if m.linksLost {
		t.Fatal("lost while the connection is open")
	}
	for deadline := time.Now().Add(5 * time.Second); m.links.States() == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no states")
		}
	}
	m.links.Close()
	r.linksEnded(m)
	r.linksEnded(m)
	s, err := vmdir.ReadStatus(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	// The watcher's final state was applied.
	final := m.links.States()
	if !m.linksLost || s.Wiring != vmdir.WiringLost || len(s.Ports) != 1 || len(final) != 1 ||
		s.Ports[0].Present != final[0].Present || s.Ports[0].Wired || s.Ports[0].Linked {
		t.Fatalf("%+v, final %+v", s, final)
	}
	if n := strings.Count(log.String(), "no longer followed"); n != 1 {
		t.Fatalf("warned %d times: %q", n, log.String())
	}
}

func TestLostLinksArePublished(t *testing.T) {
	r, log := testRunner(t, map[string]string{})
	r.publishing = true
	m := &machine{ports: []port{{name: "net1", link: "the container's net1, MTU 9500", linked: true, carrier: true,
		state: netwire.State{Port: "net1", Present: true, Wired: true, Carrier: true, MTU: 9500}}}}
	m.links = netwire.Watch([]string{"net1"}, "unwired", func(string, ...any) {})
	m.links.Close()
	r.lostLinks(m)
	s, err := vmdir.ReadStatus(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	if !m.linksLost || s.Wiring != vmdir.WiringLost || len(s.Ports) != 1 || !strings.Contains(log.String(), "no longer followed") {
		t.Fatalf("%+v; log %q", s, log.String())
	}
}

func TestPortStatus(t *testing.T) {
	m := &machine{hold: "net3", ports: []port{
		{name: "net1", link: "the container's net1, MTU 9500", linked: true, carrier: true, state: netwire.State{Port: "net1", Present: true, Wired: true, Carrier: true, MTU: 9500}},
		{name: "net2"},
		{name: "net3", link: "the container's net3, MTU 1500", linked: true, state: netwire.State{Port: "net3", Present: true, Wired: true, Carrier: true, MTU: 1500}},
	}}
	got := m.portStatus()
	want := []vmdir.PortStatus{
		{Name: "net1", Link: "the container's net1, MTU 9500", Linked: true, Present: true, Wired: true, MTU: 9500, Carrier: true},
		{Name: "net2"},
		{Name: "net3", Link: "the container's net3, MTU 1500", Linked: true, Present: true, Wired: true, MTU: 1500, Held: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%+v\nwant %+v", got, want)
	}
}

func TestTPMStateIsRecordedOnlyForARunnableVM(t *testing.T) {
	// A clone from an ogvm that did not record its TPM, whose golden image
	// is gone: refused, with vm.json as it was.
	r, _ := testRunner(t, map[string]string{})
	savedVM(t, r, func(vm *vmdir.VM) {
		vm.Clone = &vmdir.Clone{Golden: filepath.Join(t.TempDir(), "gone"), InstanceID: "0123456789abcdef01234568",
			DiskSHA256: strings.Repeat("1", 64), DiskSize: 1, DiskModTime: time.Unix(1, 0).UTC()}
	})
	state := filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile)
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte("state"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(r.dir, vmdir.VMFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.open(context.Background()); err == nil || !strings.Contains(err.Error(), "is a clone of it") {
		t.Fatalf("open: %v", err)
	}
	if after, err := os.ReadFile(filepath.Join(r.dir, vmdir.VMFile)); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("vm.json changed: %v", err)
	}
}

func TestTPMStateIsNotRecordedByAFailedStart(t *testing.T) {
	// From an ogvm that did not record it; this ogvm lacks its QEMU. Saving
	// vm.json would take it to this ogvm's schema, which an older ogvm,
	// as the error suggests, cannot read.
	r, _ := testRunner(t, map[string]string{})
	savedVM(t, r, func(*vmdir.VM) {})
	writeFile(t, filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile), []byte("state"), 0o600)
	before, err := os.ReadFile(filepath.Join(r.dir, vmdir.VMFile))
	if err != nil {
		t.Fatal(err)
	}
	options := Options{Dir: r.dir, Env: map[string]string{config.EnvAssets: t.TempDir()}, Log: io.Discard}
	if err := Run(context.Background(), options); err == nil || !strings.Contains(err.Error(), "asset store") {
		t.Fatalf("Run: %v", err)
	}
	if after, err := os.ReadFile(filepath.Join(r.dir, vmdir.VMFile)); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("vm.json changed: %v", err)
	}
}

func TestTPMStateMustBeWritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open any file")
	}
	path := filepath.Join(t.TempDir(), vmdir.TPMStateFile)
	if err := os.WriteFile(path, []byte("state"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := tpmState(path); err == nil || !strings.Contains(err.Error(), "cannot be opened for reading and writing") {
		t.Fatalf("tpmState: %v", err)
	}
	// Writable, in a directory that is not.
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(path), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o700) })
	if err := tpmState(path); err == nil || !strings.Contains(err.Error(), "its directory is not writable") {
		t.Fatalf("tpmState, a read-only directory: %v", err)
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
	if _, _, err := r.boot(context.Background(), &machine{vm: vm, links: &netwire.Client{}}, 2); err == nil || !strings.Contains(err.Error(), "Restore the TPM state that matches the disk") {
		t.Fatalf("got %v", err)
	}
	if after := snapshot(t, r.dir); !maps.Equal(before, after) {
		t.Fatalf("boot changed the directory: %v, now %v", before, after)
	}
}

func TestSerialPortsAreReportedUnreachableUntilTheyReachQEMU(t *testing.T) {
	r, _ := testRunner(t, map[string]string{})
	r.publishing = true
	ports := &serial.Ports{}
	ports.Change = func() { r.publishSerial(ports) }
	consoles := t.TempDir()
	if err := ports.Listen(consoles, 1, 0o660); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ports.Close)
	// QEMU's side is not listening yet.
	rundir := t.TempDir()
	ports.Attach(rundir)
	client, err := net.Dial("unix", filepath.Join(consoles, serial.Socket(1)))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	published := func(connected, unreachable []int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			s, err := vmdir.ReadStatus(r.dir)
			if err == nil && slices.Equal(s.ConnectedPorts, connected) && slices.Equal(s.UnreachablePorts, unreachable) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("status %+v, %v; want connected %v, unreachable %v", s, err, connected, unreachable)
			}
		}
	}
	published([]int{1}, []int{1})
	l, err := net.Listen("unix", filepath.Join(rundir, serial.Socket(1)))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if conn, err := l.Accept(); err == nil {
			t.Cleanup(func() { conn.Close() })
		}
	}()
	published([]int{1}, nil)
}

func TestGoldenMakeNeedsAnEmptyDirectory(t *testing.T) {
	r, _ := testRunner(t, map[string]string{config.EnvGoldenMake: "1"})
	vm := testVM()
	vm.Schema, vm.ID, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", "om2200"
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), BIOSSHA256: strings.Repeat("0", 64)}
	vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
	if err := vm.Save(r.dir); err != nil {
		t.Fatal(err)
	}
	if _, err := r.open(context.Background()); err == nil || !strings.Contains(err.Error(), config.EnvGoldenMake) {
		t.Fatalf("a VM was taken for a golden image: %v", err)
	}
	// Run refuses it before it changes anything, such as the container's
	// networking or the lock.
	before := snapshot(t, r.dir)
	options := Options{Dir: r.dir, Env: map[string]string{config.EnvGoldenMake: "1", config.EnvAssets: t.TempDir()}, Log: io.Discard}
	if err := Run(context.Background(), options); err == nil || !strings.Contains(err.Error(), config.EnvGoldenMake) {
		t.Fatalf("Run: %v", err)
	}
	if after := snapshot(t, r.dir); !maps.Equal(before, after) {
		t.Fatalf("Run changed the directory: %v, now %v", before, after)
	}
}
