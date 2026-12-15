package runner

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/disk/disktest"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// goldenMachine is a golden image being made, in r's directory, whose disk
// has the GRUB environment env.
func goldenMachine(t *testing.T, r *runner, env map[string]string) *machine {
	t.Helper()
	vm := testVM()
	vm.Schema, vm.ID, vm.Platform = vmdir.Schema, "0123456789abcdef01234567", "om2200"
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
	vm.Firmware.SignerCertificate, vm.Firmware.SignerSHA256 = testCert(t)
	vm.Assets = vmdir.Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: strings.Repeat("0", 64), BIOSSHA256: strings.Repeat("0", 64)}
	vm.Provisioning, vm.Golden = vmdir.Provisioning{OptedOut: true, Complete: true}, &vmdir.Golden{State: vmdir.GoldenMaking}
	vm.NeverBooted = true
	if err := vm.Save(r.dir); err != nil {
		t.Fatal(err)
	}
	m := &machine{vm: vm, making: true, disk: filepath.Join(r.dir, vmdir.DiskFile), rundir: filepath.Join(r.dir, vmdir.TmpDir),
		tools: disk.Tools{QEMUImg: "qemu-img", QEMUIO: "qemu-io"}}
	if err := os.Rename(disktest.BootDisk(t, t.TempDir(), env), m.disk); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{m.rundir, filepath.Join(r.dir, vmdir.TPMDir)} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile), []byte("tpm state"), 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestFinishGolden(t *testing.T) {
	booted := map[string]string{"ORDER": "platypus_0 platypus_1",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	r, _ := testRunner(t, map[string]string{})
	m := goldenMachine(t, r, booted)
	if err := r.finishGolden(context.Background(), m, "platypus_0"); err != nil {
		t.Fatal(err)
	}
	vm, err := vmdir.Load(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	diskSum, _, _ := fsutil.HashRegular(m.disk, math.MaxInt32)
	tpmSum, _, _ := fsutil.HashRegular(filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile), 1024)
	if g := vm.Golden; g.State != vmdir.GoldenMade || g.DiskSHA256 != diskSum || g.TPMSHA256 != tpmSum || vm.NeverBooted {
		t.Fatalf("got %+v, never booted %v", g, vm.NeverBooted)
	}

	// Not made: the slot not marked booted, or a stop.
	unmarked := map[string]string{"ORDER": "platypus_0 platypus_1",
		"platypus_0_OK": "1", "platypus_0_TRY": "1", "platypus_0_BOOTED": "0",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx context.Context
		env map[string]string
	}{"unmarked": {context.Background(), unmarked}, "stopped": {stopped, booted}} {
		r, _ := testRunner(t, map[string]string{})
		m := goldenMachine(t, r, tc.env)
		if err := r.finishGolden(tc.ctx, m, "platypus_0"); err == nil {
			t.Errorf("%s: made", name)
		}
		if vm, err := vmdir.Load(r.dir); err != nil || vm.Golden.State != vmdir.GoldenMaking {
			t.Errorf("%s: %+v, %v", name, vm, err)
		}
	}
}
