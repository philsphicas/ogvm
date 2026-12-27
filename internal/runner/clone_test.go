package runner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/disk/disktest"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// otherBuild is this ogvm's QEMU build, in tests with a testStore, for the
// platform that the store is not for. The store does not have it.
var otherBuild = assets.QEMUBuild{ID: "9.2.4-ffffffffffff", URL: "https://q", ArchiveSHA256: strings.Repeat("0", 64), ManifestSHA256: strings.Repeat("1", 64)}

// testStore is an asset store with a QEMU build of the host's qemu-img and
// qemu-io, this ogvm's for platform, and a BIOS, as the VM test assets pins
// them.
func testStore(t *testing.T, platform model.Platform) (assets.Store, vmdir.Assets) {
	t.Helper()
	return testStoreWith(t, platform, nil)
}

// testStoreWith is testStore with the QEMU build's bin also holding bins.
func testStoreWith(t *testing.T, platform model.Platform, bins map[string][]byte) (assets.Store, vmdir.Assets) {
	t.Helper()
	store := assets.Store{Dir: t.TempDir()}
	pins := vmdir.Assets{QEMU: "9.2.4-0123456789ab"}
	build := filepath.Join(store.Dir, "qemu", pins.QEMU)
	manifest := "# Files (SHA256)\n"
	all := maps.Clone(bins)
	if all == nil {
		all = map[string][]byte{}
	}
	for _, name := range []string{"qemu-img", "qemu-io"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skip(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		all[name] = data
	}
	for _, name := range slices.Sorted(maps.Keys(all)) {
		writeFile(t, filepath.Join(build, "bin", name), all[name], 0o555)
		manifest += fmt.Sprintf("%x  bin/%s\n", sha256.Sum256(all[name]), name)
	}
	writeFile(t, filepath.Join(build, "share/doc/ogvm-qemu/build-manifest.txt"), []byte(manifest), 0o444)
	pins.QEMUManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(manifest)))
	bios := []byte("bios")
	pins.BIOSSHA256 = fmt.Sprintf("%x", sha256.Sum256(bios))
	writeFile(t, filepath.Join(store.Dir, "bios", pins.BIOSSHA256+".bin"), bios, 0o444)
	// The build is this ogvm's for platform.
	useAssets(t, func(p *assets.Pins) {
		for _, other := range model.Platforms() {
			p.QEMU[other] = otherBuild
		}
		p.QEMU[platform] = assets.QEMUBuild{ID: pins.QEMU, URL: "https://q", ArchiveSHA256: strings.Repeat("0", 64), ManifestSHA256: pins.QEMUManifestSHA256}
	})
	return store, pins
}

// useAssets makes this ogvm's assets its own changed by change, for the
// test.
func useAssets(t *testing.T, change func(*assets.Pins)) {
	t.Helper()
	saved := pinnedAssets
	t.Cleanup(func() { pinnedAssets = saved })
	p := saved()
	p.QEMU, p.BIOS, p.Kernels = maps.Clone(p.QEMU), slices.Clone(p.BIOS), slices.Clone(p.Kernels)
	change(&p)
	pinnedAssets = func() assets.Pins { return p }
}

func writeFile(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}

// testGolden makes a golden image of an OM2248-10G in a new directory,
// changed by change before it is saved, with the assets pins.
func testGolden(t *testing.T, pins vmdir.Assets, change func(vm *vmdir.VM)) string {
	t.Helper()
	return testGoldenOf(t, "OM2248-10G", pins, change)
}

// testGoldenOf is testGolden for the model name.
func testGoldenOf(t *testing.T, name string, pins vmdir.Assets, change func(vm *vmdir.VM)) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "golden")
	booted := map[string]string{"ORDER": "platypus_0 platypus_1",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	built := disktest.BootDisk(t, t.TempDir(), booted)
	m, err := model.Lookup(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(context.Background(), nil, 0, "qemu-img", "resize", "-q", built, fmt.Sprint(m.Spec().DiskBytes)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	diskPath := filepath.Join(dir, vmdir.DiskFile)
	if err := os.Rename(built, diskPath); err != nil {
		t.Fatal(err)
	}
	tpm := []byte("TPM state")
	writeFile(t, filepath.Join(dir, vmdir.TPMDir, vmdir.TPMStateFile), tpm, 0o600)
	writeFile(t, filepath.Join(dir, vmdir.LockFile), nil, 0o600)
	data, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	vm := testVM()
	vm.Schema, vm.ID, vm.Model, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", m.Name, string(m.Platform)
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 2048}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	vm.Assets = pins
	vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
	vm.Golden = &vmdir.Golden{State: vmdir.GoldenMade, Made: time.Now().UTC(),
		DiskSHA256: fmt.Sprintf("%x", sha256.Sum256(data)), TPMSHA256: fmt.Sprintf("%x", sha256.Sum256(tpm))}
	if change != nil {
		change(vm)
	}
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPrepareClone(t *testing.T) {
	if err := tool.Require(disk.HostTools...); err != nil {
		t.Skip(err)
	}
	store, pins := testStore(t, model.OM2200)
	golden := testGolden(t, pins, nil)
	// Read-only, as when it is mounted so.
	for _, path := range []string{vmdir.DiskFile, vmdir.VMFile, vmdir.LockFile, filepath.Join(vmdir.TPMDir, vmdir.TPMStateFile), vmdir.TPMDir, "."} {
		mode := os.FileMode(0o444)
		if info, err := os.Stat(filepath.Join(golden, path)); err == nil && info.IsDir() {
			mode = 0o555
		}
		if err := os.Chmod(filepath.Join(golden, path), mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = os.Chmod(golden, 0o755)
		_ = os.Chmod(filepath.Join(golden, vmdir.TPMDir), 0o755)
	})
	before := snapshot(t, golden)
	// The golden image has 4 CPUs; this clone is created with 2.
	r, _ := testRunner(t, map[string]string{config.EnvGolden: golden, config.EnvRootPassword: "Clone123", config.EnvCPUs: "2"})
	r.store = store
	vm, err := r.prepareClone(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.golden.Close()
	c := vm.Clone
	if c == nil || c.Golden != golden || c.InstanceID != "0123456789abcdef01234567" || vm.ID == c.InstanceID ||
		vm.Serial() != "VM-LAB-"+vm.ID || vm.Provisioning.Complete || *vm.Resources != (vmdir.Resources{CPUs: 2, MemoryMiB: 2048}) {
		t.Fatalf("vm %+v, clone %+v", vm, c)
	}
	m, err := model.Lookup(vm.Model)
	if err != nil {
		t.Fatal(err)
	}
	spec := m.Spec()
	tools := disk.Tools{QEMUImg: "qemu-img", QEMUIO: "qemu-io"}
	if err := disk.Check(context.Background(), filepath.Join(r.dir, vmdir.DiskFile), spec, tools, filepath.Join(golden, vmdir.DiskFile)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(r.dir, vmdir.DiskFile)); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("the clone's disk has mode %v", info.Mode())
	}
	if data, err := os.ReadFile(filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile)); err != nil || string(data) != "TPM state" {
		t.Fatalf("TPM state %q, %v", data, err)
	}
	if after := snapshot(t, golden); !maps.Equal(before, after) {
		t.Fatalf("the golden image changed: %v, now %v", before, after)
	}
	if state, _, err := vmdir.Inspect(r.dir); err != nil || state != vmdir.Complete {
		t.Fatalf("the clone is %v: %v", state, err)
	}

	// Every later run checks the golden image.
	again := func(env map[string]string) error {
		later, _ := testRunner(t, env)
		later.dir = r.dir
		err := later.checkClone(vm)
		if later.golden != nil {
			later.golden.Close()
		}
		return err
	}
	if err := again(map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if err := again(map[string]string{config.EnvGolden: golden}); err != nil {
		t.Fatal(err)
	}
	if err := again(map[string]string{config.EnvGolden: "/other"}); err == nil || !strings.Contains(err.Error(), "is a clone of the golden image") {
		t.Fatalf("another golden image: %v", err)
	}
	other := *vm
	clone := *c
	clone.InstanceID = "76543210fedcba9876543210"
	other.Clone = &clone
	if err := func() error {
		later, _ := testRunner(t, map[string]string{})
		err := later.checkClone(&other)
		if later.golden != nil {
			later.golden.Close()
		}
		return err
	}(); err == nil || !strings.Contains(err.Error(), "holds the golden image") {
		t.Fatalf("a replaced golden image: %v", err)
	}
	if err := os.Chtimes(filepath.Join(golden, vmdir.DiskFile), time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := again(map[string]string{}); err == nil || !strings.Contains(err.Error(), "has changed since") {
		t.Fatalf("a changed golden image: %v", err)
	}
}

func TestPrepareCloneRefusesUntrustedSigner(t *testing.T) {
	if err := tool.Require(disk.HostTools...); err != nil {
		t.Skip(err)
	}
	store, pins := testStore(t, model.OM2200)
	trusted := bundle.TrustedSigners
	golden := testGolden(t, pins, nil)
	// Open the valid golden image without the signer testGolden added.
	bundle.TrustedSigners = trusted
	r, _ := testRunner(t, map[string]string{config.EnvGolden: golden})
	r.store = store
	_, err := r.prepareClone(context.Background())
	if r.golden != nil {
		r.golden.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "does not trust the VM's firmware signer") {
		t.Fatalf("untrusted golden image: %v", err)
	}
	if entries, err := os.ReadDir(r.dir); err != nil || len(entries) != 0 {
		t.Fatalf("clone directory: %v, %v; want empty", entries, err)
	}
}

func TestPrepareCloneRefuses(t *testing.T) {
	if err := tool.Require(disk.HostTools...); err != nil {
		t.Skip(err)
	}
	store, pins := testStore(t, model.OM2200)
	other := strings.Repeat("1", 64)
	for name, tc := range map[string]struct {
		change func(vm *vmdir.VM)
		env    map[string]string
		// prepare changes the golden image after it is saved.
		prepare func(t *testing.T, golden string)
		want    string
	}{
		"a changed disk":  {change: func(vm *vmdir.VM) { vm.Golden.DiskSHA256 = other }, want: "its disk is not the one"},
		"a changed TPM":   {change: func(vm *vmdir.VM) { vm.Golden.TPMSHA256 = other }, want: "its TPM state is not the one"},
		"an unmade image": {change: func(vm *vmdir.VM) { vm.Golden = &vmdir.Golden{State: vmdir.GoldenMaking} }, want: "did not finish"},
		"a VM":            {change: func(vm *vmdir.VM) { vm.Golden = nil }, want: "is a VM, not a golden image"},
		"another model":   {env: map[string]string{config.EnvModel: "OM2216"}, want: "is a OM2248-10G"},
		"too many CPUs":   {env: map[string]string{config.EnvCPUs: "17"}, want: "out of range"},
		"a missing asset": {change: func(vm *vmdir.VM) { vm.Assets.BIOSSHA256 = other }, want: "needs an ogvm whose asset store has it"},
		"another firmware image": {
			prepare: func(t *testing.T, golden string) {
				baked := filepath.Join(t.TempDir(), "firmware.raucb")
				writeFile(t, baked, []byte("another bundle"), 0o444)
				saved := bakedFirmware
				bakedFirmware = baked
				t.Cleanup(func() { bakedFirmware = saved })
			},
			want: "than this image's own",
		},
		"a slot not marked booted": {
			prepare: func(t *testing.T, golden string) {
				// The disk of a new VM, as the golden image recorded it.
				fresh := disktest.BootDisk(t, t.TempDir(), map[string]string{"ORDER": "platypus_0 platypus_1",
					"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "0", "platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"})
				m, _ := model.Lookup("OM2248-10G")
				if _, err := tool.Run(context.Background(), nil, 0, "qemu-img", "resize", "-q", fresh, fmt.Sprint(m.Spec().DiskBytes)); err != nil {
					t.Fatal(err)
				}
				vm, err := vmdir.Load(golden)
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(fresh)
				if err != nil {
					t.Fatal(err)
				}
				vm.Golden.DiskSHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
				if err := os.Rename(fresh, filepath.Join(golden, vmdir.DiskFile)); err != nil {
					t.Fatal(err)
				}
				if err := vm.Save(golden); err != nil {
					t.Fatal(err)
				}
			},
			want: "has not marked platypus_0",
		},
	} {
		t.Run(name, func(t *testing.T) {
			golden := testGolden(t, pins, tc.change)
			if tc.prepare != nil {
				tc.prepare(t, golden)
			}
			env := map[string]string{config.EnvGolden: golden}
			for k, v := range tc.env {
				env[k] = v
			}
			r, _ := testRunner(t, env)
			r.store = store
			_, err := r.prepareClone(context.Background())
			if r.golden != nil {
				r.golden.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if state, _, _ := vmdir.Inspect(r.dir); state == vmdir.Complete {
				t.Fatal("made a clone")
			}
		})
	}
	// A golden image held exclusively is in use.
	golden := testGolden(t, pins, nil)
	lock, err := vmdir.Lock(golden)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	r, _ := testRunner(t, map[string]string{config.EnvGolden: golden})
	r.store = store
	if _, err := r.prepareClone(context.Background()); err == nil || !strings.Contains(err.Error(), "in use") || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a golden image in use: %v", err)
	}
}

func TestGoldenNeedsAnEmptyDirectoryOrAClone(t *testing.T) {
	_, pins := testStore(t, model.OM2200)
	vm := testGolden(t, pins, func(vm *vmdir.VM) { vm.Golden = nil })
	r, _ := testRunner(t, map[string]string{config.EnvGolden: "/golden"})
	r.dir = vm
	if _, err := r.open(context.Background()); err == nil || !strings.Contains(err.Error(), "not a clone") {
		t.Fatalf("got %v", err)
	}
}

func TestPrepareCloneSettings(t *testing.T) {
	if err := tool.Require(disk.HostTools...); err != nil {
		t.Skip(err)
	}
	store, pins := testStore(t, model.OM2200)
	bundle := filepath.Join(t.TempDir(), "firmware.raucb")
	writeFile(t, bundle, []byte("the golden image's bundle"), 0o444)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("the golden image's bundle")))
	golden := testGolden(t, pins, func(vm *vmdir.VM) { vm.Firmware.BundleSHA256 = sum })
	startup := "VERSION=\"25.11.9\"\nSKU=\"OM2248-10G\"\n"
	prepare := func(env map[string]string) (*runner, *vmdir.VM, error) {
		env[config.EnvGolden] = golden
		r, _ := testRunner(t, env)
		r.store = store
		vm, err := r.prepareClone(context.Background())
		if r.golden != nil {
			r.golden.Close()
		}
		return r, vm, err
	}
	// The golden image's own bundle, and a startup config for its firmware,
	// which first boot applies.
	_, vm, err := prepare(map[string]string{config.EnvFirmware: bundle, config.EnvStartupConfig: startup})
	if err != nil || vm.Provisioning.StartupConfig != fmt.Sprintf("%x", sha256.Sum256([]byte(startup))) || vm.Provisioning.Complete {
		t.Fatalf("%v, %+v", err, vm)
	}
	// Even without settings the clone must make its own identity.
	r, vm, err := prepare(map[string]string{config.EnvRootPassword: ""})
	if err != nil {
		t.Fatal(err)
	}
	if loaded, err := vmdir.Load(r.dir); err != nil || !loaded.Provisioning.Pending() || loaded.Provisioning.Settings() || loaded.Clone == nil {
		t.Fatalf("%+v, %v", loaded, err)
	}
	if _, err := os.Stat(filepath.Join(r.dir, vmdir.TmpDir, setupDir, stick)); err != nil {
		t.Fatal(err)
	}
	// A partial setup can have changed both the overlay and the TPM.
	diskFile := filepath.Join(r.dir, vmdir.DiskFile)
	tpm := filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile)
	before, err := os.ReadFile(diskFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{diskFile, tpm} {
		if err := os.WriteFile(path, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.restartSetup(vm, "setup was interrupted"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(tpm); err != nil || string(data) != "TPM state" {
		t.Fatalf("restored TPM state %q: %v", data, err)
	}
	if data, err := os.ReadFile(diskFile); err != nil || !slices.Equal(data, before) {
		t.Fatalf("wrong overlay after retry: %v", err)
	}
	// What contradicts the golden image.
	other := filepath.Join(t.TempDir(), "other.raucb")
	writeFile(t, other, []byte("another bundle"), 0o444)
	for name, env := range map[string]map[string]string{
		"another bundle":         {config.EnvFirmware: other},
		"another startup config": {config.EnvStartupConfig: "VERSION=\"22.11.0\"\nSKU=\"OM2248-10G\"\n"},
	} {
		if r, _, err := prepare(env); err == nil {
			t.Errorf("%s: cloned", name)
		} else if state, _, _ := vmdir.Inspect(r.dir); state == vmdir.Complete {
			t.Errorf("%s: made a clone", name)
		}
	}
}

func TestPrepareCM8100Clone(t *testing.T) {
	if err := tool.Require(disk.HostTools...); err != nil {
		t.Skip(err)
	}
	store, pins := testStore(t, model.CM8100)
	kernel := []byte("ogvm kernel")
	ksum := fmt.Sprintf("%x", sha256.Sum256(kernel))
	writeFile(t, filepath.Join(store.Dir, "kernels", ksum+".zImage"), kernel, 0o444)
	useKernels(t, map[string]string{"6.18.33-og": ksum})
	cm := func(kernels map[string]string) func(vm *vmdir.VM) {
		return func(vm *vmdir.VM) {
			vm.Firmware.Version = "26.11.0"
			vm.Assets.BIOSSHA256 = ""
			vm.Assets.Kernels = kernels
		}
	}
	golden := testGoldenOf(t, "CM8148-10G", pins, cm(map[string]string{"6.18.33-og": ksum}))
	r, _ := testRunner(t, map[string]string{config.EnvGolden: golden})
	r.store = store
	vm, err := r.prepareClone(context.Background())
	r.golden.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Its own serial number, and the golden image's kernel.
	if vm.Serial() != "VM-LAB-"+vm.ID || vm.Assets.Kernels["6.18.33-og"] != ksum {
		t.Fatalf("serial %s, kernels %v", vm.Serial(), vm.Assets.Kernels)
	}
	// Its disk keys are not sealed against its CPUs and memory, so the
	// settings may change the golden image's, within the model's range.
	r, _ = testRunner(t, map[string]string{config.EnvGolden: golden, config.EnvCPUs: "1"})
	r.dir, r.store = t.TempDir(), store
	vm, err = r.prepareClone(context.Background())
	r.golden.Close()
	if err != nil || *vm.Resources != (vmdir.Resources{CPUs: 1, MemoryMiB: 2048}) {
		t.Fatalf("got %+v, %v", vm, err)
	}
	r, _ = testRunner(t, map[string]string{config.EnvGolden: golden, config.EnvMemory: "4096"})
	r.store = store
	_, err = r.prepareClone(context.Background())
	r.golden.Close()
	if err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("too much memory: %v", err)
	}
	if entries, _ := os.ReadDir(r.dir); len(entries) != 0 {
		t.Fatalf("a refused clone left %v", entries)
	}
	// A golden image made on another QEMU build, here the other platform's,
	// which booted another kernel for the release: its clones run on this
	// ogvm's, and start with the golden image's record.
	other := map[string]string{"6.18.33-og": strings.Repeat("1", 64)}
	golden = testGoldenOf(t, "CM8148-10G", pins, func(vm *vmdir.VM) {
		cm(other)(vm)
		vm.Assets.QEMU, vm.Assets.QEMUManifestSHA256 = otherBuild.ID, otherBuild.ManifestSHA256
	})
	r, _ = testRunner(t, map[string]string{config.EnvGolden: golden})
	r.store = store
	vm, err = r.prepareClone(context.Background())
	r.golden.Close()
	if err != nil || !maps.Equal(vm.Assets.Kernels, other) || vm.Assets.QEMU != otherBuild.ID {
		t.Fatalf("another QEMU and kernel: %+v, %v", vm, err)
	}
	// A release this ogvm has no kernel for.
	golden = testGoldenOf(t, "CM8148-10G", pins, cm(map[string]string{"6.6.84-og": ksum}))
	r, _ = testRunner(t, map[string]string{config.EnvGolden: golden})
	r.store = store
	_, err = r.prepareClone(context.Background())
	if r.golden != nil {
		r.golden.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "the golden image: this ogvm has no ogvm kernel for the firmware's kernel 6.6.84-og") {
		t.Fatalf("a missing release: %v", err)
	}
}

func TestOpenGoldenExplainsAnEmptyDirectory(t *testing.T) {
	if _, _, err := openGolden(t.TempDir()); err == nil || !strings.Contains(err.Error(), "holds no VM") {
		t.Fatalf("got %v", err)
	}
}

// A golden image on the normalized BIOS does not fix its clones' CPUs and
// memory.
func TestCloneConflictNormalizedBIOS(t *testing.T) {
	golden := testVM()
	golden.Platform, golden.Resources = "om2200", &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
	golden.Assets.BIOSSHA256 = assets.Pinned().CurrentBIOS().SHA256
	r, _ := testRunner(t, map[string]string{config.EnvGolden: "/golden", config.EnvCPUs: "2", config.EnvMemory: "4096", config.EnvRootPassword: ""})
	if err := r.cloneConflict(golden); err != nil {
		t.Fatal(err)
	}
}
