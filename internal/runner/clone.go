package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/provision"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// maxTPMState bounds the software TPM's state, a few KiB.
const maxTPMState = 16 << 20

// openGolden takes a shared hold on the golden image in dir, for as long as
// the returned lock is open, and returns it, made.
func openGolden(dir string) (*os.File, *vmdir.VM, error) {
	lock, err := vmdir.LockShared(dir)
	if errors.Is(err, os.ErrNotExist) {
		// No lock: most likely not a golden image at all, which loadGolden
		// explains.
		if _, loadErr := loadGolden(dir); loadErr != nil {
			return nil, nil, loadErr
		}
	}
	if errors.Is(err, vmdir.ErrLocked) {
		return nil, nil, fmt.Errorf("the golden image %s is in use: it is being made, or is not a golden image but a running VM", dir)
	} else if err != nil {
		return nil, nil, fmt.Errorf("the golden image: %w", err)
	}
	vm, err := loadGolden(dir)
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	return lock, vm, nil
}

// loadGolden loads the made golden image in dir.
func loadGolden(dir string) (*vmdir.VM, error) {
	if state, _, err := vmdir.Inspect(dir); err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	} else if state != vmdir.Complete {
		return nil, fmt.Errorf("%s is not a golden image: it holds no VM", dir)
	}
	vm, err := loadVM(dir)
	if err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	}
	switch {
	case vm.Golden == nil:
		return nil, fmt.Errorf("%s is a VM, not a golden image: make one with %s=1", dir, config.EnvGoldenMake)
	case vm.Golden.State != vmdir.GoldenMade:
		return nil, fmt.Errorf("%s is a golden image whose making did not finish: make it again", dir)
	}
	return vm, nil
}

// prepareClone turns the empty directory into a clone of the golden image
// that OGVM_GOLDEN names: a VM with its own instance ID whose disk is an
// overlay on the golden image's, with a copy of its TPM state. The clone
// holds the golden image (r.golden) while it runs.
func (r *runner) prepareClone(ctx context.Context) (*vmdir.VM, error) {
	s := r.settings
	lock, golden, err := openGolden(s.Golden)
	if err != nil {
		return nil, err
	}
	r.golden = lock
	m, err := model.Lookup(golden.Model)
	if err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	}
	if string(m.Platform) != golden.Platform || golden.Resources == nil {
		return nil, fmt.Errorf("the golden image %s does not match this ogvm's %s", s.Golden, m.Name)
	}
	if err := r.cloneConflict(golden); err != nil {
		return nil, err
	}
	// The clone's CPUs and memory at creation: the golden image's, unless
	// the settings change them.
	cpus, mem, err := r.resources(m.Spec(), golden)
	if err != nil {
		return nil, err
	}
	// A firmware image's clones are of its own bundle's golden images.
	if _, err := os.Lstat(bakedFirmware); err == nil {
		sum, _, err := fsutil.HashRegular(bakedFirmware, bundle.MaxBytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", firmwareSource(bakedFirmware), err)
		}
		if sum != golden.Firmware.BundleSHA256 {
			return nil, fmt.Errorf("the golden image %s was made from another bundle (firmware %s) than this image's own (%s); use an image without firmware, or this image's own golden image",
				s.Golden, golden.Firmware.Version, bakedFirmware)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.Firmware != "" {
		path, err := s.FirmwareFile()
		if err != nil {
			return nil, err
		}
		sum, _, err := fsutil.HashRegular(path, bundle.MaxBytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", config.EnvFirmware, err)
		}
		if sum != golden.Firmware.BundleSHA256 {
			return nil, fmt.Errorf("%s names a different bundle from the one the golden image %s was made from (firmware %s); unset %s",
				config.EnvFirmware, s.Golden, golden.Firmware.Version, config.EnvFirmware)
		}
	}
	// Settings that would fail the run anyway fail it before the work.
	if err := s.CheckPorts(m); err != nil {
		return nil, err
	}
	if err := s.CheckProvisioning(); err != nil {
		return nil, err
	}
	if !s.OptOut {
		if _, err := s.GuestHostname(r.node); err != nil {
			return nil, err
		}
		// What is used is what is checked: the file may have changed
		// since cloneConflict read it.
		startup, err := s.LoadStartupConfig(provision.MaxStartupConfig)
		if err != nil {
			return nil, err
		}
		if err := config.CheckStartupConfig(startup, golden.Model, golden.Firmware.Version); err != nil {
			return nil, err
		}
		r.prepared = startup
	}
	// The clone runs on this ogvm's QEMU and kernels, but on the golden
	// image's BIOS, which its disk keys are sealed against.
	qemuPin := pinnedAssets().CurrentQEMU(m.Platform)
	q, err := r.store.QEMU(qemuPin.ID, qemuPin.ManifestSHA256)
	if err != nil {
		return nil, err
	}
	if m.Platform == model.OM2200 {
		if _, err := r.store.BIOS(golden.Assets.BIOSSHA256); err != nil {
			return nil, fmt.Errorf("%w; the golden image needs an ogvm whose asset store has it", err)
		}
	}
	for _, release := range slices.Sorted(maps.Keys(golden.Assets.Kernels)) {
		if _, _, err := r.ogvmKernel(release); err != nil {
			return nil, fmt.Errorf("the golden image: %w", err)
		}
	}
	if err := tool.Require(disk.HostTools...); err != nil {
		return nil, err
	}
	r.logf("preparing %s: a clone of the golden image %s (%s, firmware %s)", r.dir, s.Golden, golden.Model, golden.Firmware.Version)
	r.logKept()
	r.publish(func(st *vmdir.Status) { st.State = vmdir.StatePreparing })
	start := time.Now()
	work, err := vmdir.BeginStaging(r.dir)
	if err != nil {
		return nil, err
	}
	tools := disk.Tools{QEMUImg: q.Bin("qemu-img"), QEMUIO: q.Bin("qemu-io")}
	goldenDisk := filepath.Join(s.Golden, vmdir.DiskFile)
	// A regular file, before qemu-img opens it.
	if f, err := fsutil.OpenRegular(goldenDisk, maxGoldenFile); err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	} else {
		f.Close()
	}
	if err := disk.Check(ctx, goldenDisk, m.Spec(), tools, ""); err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	}
	before, err := os.Stat(goldenDisk)
	if err != nil {
		return nil, err
	}
	// The golden image is as it was made: its disk, and the copy of its
	// TPM state that the clone gets.
	r.logf("checking the golden image's disk")
	sum, _, err := fsutil.HashRegular(goldenDisk, maxGoldenFile)
	if err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	}
	if sum != golden.Golden.DiskSHA256 {
		return nil, fmt.Errorf("the golden image %s has changed since it was made: its disk is not the one it was made with", s.Golden)
	}
	tpmCopy := filepath.Join(work, vmdir.TPMStateFile)
	sum, err = fsutil.CopyRegular(filepath.Join(s.Golden, vmdir.TPMDir, vmdir.TPMStateFile), tpmCopy, maxTPMState, 0o600)
	if err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	}
	if sum != golden.Golden.TPMSHA256 {
		return nil, fmt.Errorf("the golden image %s has changed since it was made: its TPM state is not the one it was made with", s.Golden)
	}
	if after, err := os.Stat(goldenDisk); err != nil || !sameFile(before, after) {
		return nil, fmt.Errorf("the golden image %s changed while it was being cloned", s.Golden)
	}
	slot, err := disk.BootedSlot(ctx, goldenDisk, work, tools)
	if err != nil {
		return nil, fmt.Errorf("the golden image: %w", err)
	}
	overlay := filepath.Join(work, vmdir.DiskFile)
	if _, err := tool.Run(ctx, nil, 0, tools.QEMUImg, "create", "-q", "-f", "qcow2", "-b", goldenDisk, "-F", "qcow2", overlay); err != nil {
		return nil, err
	}
	if err := os.Chmod(overlay, 0o600); err != nil {
		return nil, err
	}
	if err := disk.Check(ctx, overlay, m.Spec(), tools, goldenDisk); err != nil {
		return nil, err
	}
	for _, name := range []string{vmdir.TPMDir, vmdir.LogsDir} {
		if err := os.Mkdir(filepath.Join(r.dir, name), 0o700); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(tpmCopy, filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile)); err != nil {
		return nil, err
	}
	if err := os.Rename(overlay, filepath.Join(r.dir, vmdir.DiskFile)); err != nil {
		return nil, err
	}
	id, err := vmdir.NewID()
	if err != nil {
		return nil, err
	}
	resources := vmdir.Resources{CPUs: cpus, MemoryMiB: mem}
	assets := golden.Assets
	assets.Kernels = maps.Clone(assets.Kernels)
	vm := &vmdir.VM{
		Schema: vmdir.Schema, ID: id, Created: time.Now().UTC(), CreatedBy: "ogvm " + r.version,
		Model: golden.Model, Platform: golden.Platform, Firmware: golden.Firmware, Assets: assets, Resources: &resources,
		Clone: &vmdir.Clone{Golden: s.Golden, InstanceID: golden.ID, DiskSHA256: golden.Golden.DiskSHA256,
			DiskSize: before.Size(), DiskModTime: before.ModTime().UTC()},
	}
	if s.OptOut {
		vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
		if s.AddressingSet() {
			r.logf("note: %s", ignoredWithOptOut)
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("stopped during preparation: %w", ctx.Err())
	}
	if err := vmdir.Commit(r.dir, vm); err != nil {
		return nil, err
	}
	r.logf("prepared %s in %s: instance %s, a clone of the golden image %s (instance %s, %s)",
		r.dir, time.Since(start).Round(time.Second), vm.ID, s.Golden, golden.ID, slot)
	return vm, nil
}

// cloneConflict refuses settings that contradict what the golden image
// fixed for its clones: its model may be set only to its own, as may its
// CPUs and memory on the legacy BIOS (others must be in the model's range),
// and a startup config must be for its firmware.
func (r *runner) cloneConflict(golden *vmdir.VM) error {
	s := r.settings
	if s.Model != "" && s.Model != golden.Model {
		return fmt.Errorf("%s=%s, but the golden image %s is a %s; unset %s", config.EnvModel, s.Model, s.Golden, golden.Model, config.EnvModel)
	}
	if golden.Resources == nil {
		return fmt.Errorf("the golden image %s records no CPUs and memory", s.Golden)
	}
	if golden.LegacyBIOS() { // Legacy BIOS
		if err := r.legacyCloneResources(golden); err != nil {
			return err
		}
	}
	m, err := model.Lookup(golden.Model)
	if err != nil {
		return fmt.Errorf("the golden image: %w", err)
	}
	if _, _, err := r.resources(m.Spec(), golden); err != nil {
		return err
	}
	if !s.OptOut {
		// Its VERSION line, against the firmware the clone first boots.
		startup, err := s.LoadStartupConfig(provision.MaxStartupConfig)
		if err != nil {
			return err
		}
		if err := config.CheckStartupConfig(startup, golden.Model, golden.Firmware.Version); err != nil {
			return err
		}
	}
	return nil
}

// checkClone takes a shared hold on the golden image of the clone vm
// (r.golden), and checks that it is the one the clone was made from, as it
// was.
func (r *runner) checkClone(vm *vmdir.VM) error {
	c := vm.Clone
	if r.settings.Golden != "" && r.settings.Golden != c.Golden {
		return fmt.Errorf("%s=%s, but %s is a clone of the golden image %s; unset %s or use another directory",
			config.EnvGolden, r.settings.Golden, r.dir, c.Golden, config.EnvGolden)
	}
	lock, golden, err := openGolden(c.Golden)
	if err != nil {
		return fmt.Errorf("%w (%s is a clone of it)", err, r.dir)
	}
	r.golden = lock
	if golden.ID != c.InstanceID {
		return fmt.Errorf("%s holds the golden image %s, not %s, which %s is a clone of", c.Golden, golden.ID, c.InstanceID, r.dir)
	}
	// Hashing the disk on every start would take long: its size and
	// modification time stand for it.
	info, err := os.Stat(filepath.Join(c.Golden, vmdir.DiskFile))
	if err != nil {
		return fmt.Errorf("the golden image: %w", err)
	}
	if golden.Golden.DiskSHA256 != c.DiskSHA256 || info.Size() != c.DiskSize || !info.ModTime().Equal(c.DiskModTime) {
		return fmt.Errorf("the golden image %s has changed since %s was cloned from it, so the clone's disk is no longer valid; recreate the clone", c.Golden, r.dir)
	}
	return nil
}

// sameFile reports whether the stats of a file before and after show it
// unchanged.
func sameFile(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}
