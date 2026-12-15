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
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/disk/disktest"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// testStore is an asset store with a QEMU build of the host's qemu-img and
// qemu-io, and a BIOS, as the VM test assets pins them.
func testStore(t *testing.T) (assets.Store, vmdir.Assets) {
	t.Helper()
	store := assets.Store{Dir: t.TempDir()}
	pins := vmdir.Assets{QEMU: "9.2.4-0123456789ab"}
	build := filepath.Join(store.Dir, "qemu", pins.QEMU)
	manifest := "# Files (SHA256)\n"
	for _, name := range []string{"qemu-img", "qemu-io"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Skip(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(build, "bin", name), data, 0o555)
		manifest += fmt.Sprintf("%x  bin/%s\n", sha256.Sum256(data), name)
	}
	writeFile(t, filepath.Join(build, "share/doc/ogvm-qemu/build-manifest.txt"), []byte(manifest), 0o444)
	pins.QEMUManifestSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(manifest)))
	bios := []byte("bios")
	pins.BIOSSHA256 = fmt.Sprintf("%x", sha256.Sum256(bios))
	writeFile(t, filepath.Join(store.Dir, "bios", pins.BIOSSHA256+".bin"), bios, 0o444)
	return store, pins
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
	dir := filepath.Join(t.TempDir(), "golden")
	booted := map[string]string{"ORDER": "platypus_0 platypus_1",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	built := disktest.BootDisk(t, t.TempDir(), booted)
	m, err := model.Lookup("OM2248-10G")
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
	vm.Schema, vm.ID, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", "om2200"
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
	store, pins := testStore(t)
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
	r, _ := testRunner(t, map[string]string{config.EnvGolden: golden, config.EnvRootPassword: "Clone123"})
	r.store = store
	vm, err := r.prepareClone(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.golden.Close()
	c := vm.Clone
	if c == nil || c.Golden != golden || c.InstanceID != "0123456789abcdef01234567" || vm.ID == c.InstanceID ||
		vm.Serial() != "VM-LAB-0123456789abcdef01234567" || vm.Provisioning.Complete || vm.Resources.MemoryMiB != 2048 {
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
	if info, err := os.Stat(filepath.Join(r.dir, vmdir.DiskFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the clone's disk: %v, %v", info.Mode(), err)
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

func TestPrepareCloneRefuses(t *testing.T) {
	if err := tool.Require(disk.HostTools...); err != nil {
		t.Skip(err)
	}
	store, pins := testStore(t)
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
		"other resources": {env: map[string]string{config.EnvCPUs: "2"}, want: "which its clones keep"},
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
	_, pins := testStore(t)
	vm := testGolden(t, pins, func(vm *vmdir.VM) { vm.Golden = nil })
	r, _ := testRunner(t, map[string]string{config.EnvGolden: "/golden"})
	r.dir = vm
	if _, err := r.open(context.Background()); err == nil || !strings.Contains(err.Error(), "not a clone") {
		t.Fatalf("got %v", err)
	}
}
