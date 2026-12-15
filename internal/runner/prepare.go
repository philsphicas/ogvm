package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/fdt"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/vmdir"
	"github.com/philsphicas/ogvm/internal/zimage"
)

// prepare turns the empty directory dir into a complete VM, from the
// settings' model and firmware bundle. It stages everything inside dir and
// writes vm.json last, so an interrupted preparation is recognised and
// redone.
func (r *runner) prepare(ctx context.Context) (*vmdir.VM, error) {
	s := r.settings
	if s.Model == "" {
		return nil, fmt.Errorf("%s is empty: set %s to create a VM (supported: %s)", r.dir, config.EnvModel, model.Supported())
	}
	m, err := model.Lookup(s.Model)
	if err != nil {
		return nil, err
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
	}
	firmware, err := r.firmware()
	if err != nil {
		return nil, err
	}
	// The VM's CPUs and memory are fixed now.
	cpus, mem, err := r.resources(m.Spec(), nil)
	if err != nil {
		return nil, err
	}
	pins := assets.Pinned()
	qemuPin := pins.CurrentQEMU()
	q, err := r.store.QEMU(qemuPin.ID, qemuPin.ManifestSHA256)
	if err != nil {
		return nil, err
	}
	pinned := vmdir.Assets{QEMU: qemuPin.ID, QEMUManifestSHA256: qemuPin.ManifestSHA256}
	if m.Platform == model.OM2200 {
		pinned.BIOSSHA256 = pins.CurrentBIOS().SHA256
		if _, err := r.store.BIOS(pinned.BIOSSHA256); err != nil {
			return nil, err
		}
	}
	if err := tool.Require(disk.HostTools...); err != nil {
		return nil, err
	}
	r.logf("preparing %s: %s from %s", r.dir, m.Name, firmware)
	r.publish(func(st *vmdir.Status) { st.State = vmdir.StatePreparing })
	start := time.Now()
	work, err := vmdir.BeginStaging(r.dir)
	if err != nil {
		return nil, err
	}
	// Work on a private copy, so the bundle checked is the bundle used.
	snapshot := filepath.Join(work, "bundle.raucb")
	sum, err := fsutil.CopyRegular(firmware, snapshot, bundle.MaxBytes, 0o400)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.EnvFirmware, err)
	}
	cert, err := bundle.Verify(snapshot, time.Now())
	if err != nil {
		return nil, err
	}
	extracted := filepath.Join(work, "bundle")
	manifest, err := bundle.Extract(ctx, snapshot, extracted, cert)
	if err != nil {
		return nil, err
	}
	if manifest.Platform != m.Platform {
		return nil, fmt.Errorf("the bundle is %s firmware, but %s is a %s model", manifest.Platform, m.Name, m.Platform)
	}
	if m.Platform == model.CM8100 {
		// The firmware's kernel needs its ogvm kernel, checked before the
		// disk is built.
		k, err := readFirmwareKernel(filepath.Join(extracted, bundle.KernelFile))
		if err != nil {
			return nil, err
		}
		sum, _, err := r.ogvmKernel(k.Release, nil)
		if err != nil {
			return nil, err
		}
		pinned.Kernels = map[string]string{k.Release: sum}
	}
	r.logf("firmware %s verified (signer %s); building the disk", manifest.Version, bundle.CertPin(cert))
	tools := disk.Tools{QEMUImg: q.Bin("qemu-img"), QEMUIO: q.Bin("qemu-io")}
	if err := disk.Build(ctx, work, extracted, filepath.Join(work, vmdir.DiskFile), m.Spec(), tools); err != nil {
		return nil, err
	}
	for _, name := range []string{vmdir.TPMDir, vmdir.LogsDir} {
		if err := os.Mkdir(filepath.Join(r.dir, name), 0o700); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(filepath.Join(work, vmdir.DiskFile), filepath.Join(r.dir, vmdir.DiskFile)); err != nil {
		return nil, err
	}
	id, err := vmdir.NewID()
	if err != nil {
		return nil, err
	}
	vm := &vmdir.VM{
		Schema: vmdir.Schema, ID: id, Created: time.Now().UTC(), CreatedBy: "ogvm " + r.version,
		Model: m.Name, Platform: string(m.Platform),
		Firmware: vmdir.Firmware{Version: manifest.Version, BundleSHA256: sum,
			SignerSHA256: bundle.CertPin(cert), SignerCertificate: string(bundle.EncodeCertificate(cert))},
		Assets:    pinned,
		Resources: &vmdir.Resources{CPUs: cpus, MemoryMiB: mem},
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
	r.logf("prepared %s in %s: instance %s", r.dir, time.Since(start).Round(time.Second), vm.ID)
	return vm, nil
}

// readFirmwareKernel reads the CM8100 firmware kernel at path.
func readFirmwareKernel(path string) (zimage.Kernel, error) {
	data, err := fsutil.ReadRegular(path, maxFirmwareKernel)
	if err != nil {
		return zimage.Kernel{}, err
	}
	return zimage.Parse(data)
}

// maxFirmwareKernel bounds a firmware kernel: what fits on the boot
// partition.
const maxFirmwareKernel = model.BootSectors * 512

// pinnedAssets are the assets this ogvm pins; tests replace them.
var pinnedAssets = assets.Pinned

// ogvmKernel returns the SHA256 and path of the ogvm kernel for the
// firmware kernel release: the one pins has for it, else this ogvm's.
func (r *runner) ogvmKernel(release string, pins map[string]string) (string, string, error) {
	sum, ok := pins[release]
	if !ok {
		current, ok := pinnedAssets().CurrentKernel(release)
		if !ok {
			return "", "", fmt.Errorf("this ogvm has no ogvm kernel for the firmware's kernel %s (it has kernels for %s); use an ogvm that does",
				release, strings.Join(pinnedAssets().KernelReleases(), ", "))
		}
		sum = current.SHA256
	}
	path, err := r.store.Kernel(sum)
	if err != nil {
		return "", "", fmt.Errorf("%w; this VM needs an ogvm whose asset store has it", err)
	}
	return sum, path, nil
}

// uplinkMAC is the MAC address index of the CM8100's switch uplink.
const uplinkMAC = 15

// deviceTree builds the CM8100's device tree in the runtime directory, from
// the one QEMU generates for its machine.
func (r *runner) deviceTree(ctx context.Context, m *machine) (string, error) {
	dumped := filepath.Join(m.rundir, "virt.dtb")
	if err := os.Remove(dumped); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	machine := qemu.Machine{Model: m.model, CPUs: m.cpus, MemoryMiB: m.mem}
	if _, err := tool.Run(ctx, nil, 0, m.qemu.Bin(m.spec.Emulator), machine.DumpArgs(dumped)...); err != nil {
		return "", err
	}
	data, err := fsutil.ReadRegular(dumped, fdt.MaxSize)
	if err != nil {
		return "", err
	}
	tree, err := qemu.DeviceTree(data, qemu.Identity{Model: m.model, Serial: m.vm.Serial(), SignerPEM: []byte(m.vm.Firmware.SignerCertificate)})
	if err != nil {
		return "", err
	}
	path := filepath.Join(m.rundir, "machine.dtb")
	if err := fsutil.WriteAtomic(path, tree, 0o600); err != nil {
		return "", err
	}
	return path, os.Remove(dumped)
}

// stageKernel stages the boot of the CM8100 firmware kernel at firmware,
// checked: it returns the ogvm kernel for its release, which it pins if
// the VM has not booted that release before, and the firmware's initramfs,
// written to the runtime directory.
func (r *runner) stageKernel(m *machine, firmware string) (kernel, initrd, release string, err error) {
	k, err := readFirmwareKernel(firmware)
	if err != nil {
		return "", "", "", err
	}
	sum, kernel, err := r.ogvmKernel(k.Release, m.vm.Assets.Kernels)
	if err != nil {
		return "", "", "", err
	}
	initrd = filepath.Join(m.rundir, "initrd.cpio")
	if err := fsutil.WriteAtomic(initrd, k.Initramfs, 0o600); err != nil {
		return "", "", "", err
	}
	if _, ok := m.vm.Assets.Kernels[k.Release]; !ok {
		next := *m.vm
		next.Assets.Kernels = maps.Clone(next.Assets.Kernels)
		next.Assets.Kernels[k.Release] = sum
		if err := next.Save(r.dir); err != nil {
			return "", "", "", err
		}
		*m.vm = next
		r.logf("the firmware's kernel is now %s: pinned the ogvm kernel %s for it", k.Release, sum)
	}
	return kernel, initrd, k.Release, nil
}

// BakedFirmware is where a firmware image (container/firmware.Dockerfile)
// holds its bundle.
const BakedFirmware = "/usr/share/ogvm-firmware/firmware.raucb"

// bakedFirmware is BakedFirmware; tests replace it.
var bakedFirmware = BakedFirmware

// firmware returns the bundle to prepare a VM from: OGVM_FIRMWARE, else the
// image's own. In a firmware image, OGVM_FIRMWARE may only name the same
// bundle.
func (r *runner) firmware() (string, error) {
	set := r.settings.Firmware
	if _, err := os.Lstat(bakedFirmware); errors.Is(err, os.ErrNotExist) {
		if set == "" {
			return "", fmt.Errorf("%s is empty: set %s to the firmware bundle (.raucb) to create a VM", r.dir, config.EnvFirmware)
		}
		return set, nil
	} else if err != nil {
		return "", err
	}
	if set == "" {
		return bakedFirmware, nil
	}
	baked, _, err := fsutil.HashRegular(bakedFirmware, bundle.MaxBytes)
	if err != nil {
		return "", err
	}
	other, _, err := fsutil.HashRegular(set, bundle.MaxBytes)
	if err != nil {
		return "", fmt.Errorf("%s: %w", config.EnvFirmware, err)
	}
	if other != baked {
		return "", fmt.Errorf("%s names another bundle than this image's own (%s): unset it, or use an image without firmware", config.EnvFirmware, bakedFirmware)
	}
	// The image's own, which cannot change, is the one used.
	return bakedFirmware, nil
}

// Firmware is what a bundle holds, checked as preparing a VM checks it.
type Firmware struct {
	Platform model.Platform
	// Version is the firmware's version, and SHA256 the bundle's.
	Version, SHA256 string
	// Kernel is the CM8100 firmware kernel's release.
	Kernel string
}

// CheckFirmware verifies the bundle at path, as preparing a VM does, and
// checks that the asset store has what a VM of its platform needs: the
// BIOS, or the ogvm kernel for the firmware's kernel. It works on a copy in
// a temporary directory, so the bundle checked is the bundle reported. A
// firmware image's own bundle (BakedFirmware) must also be readable by the
// VM's user.
func CheckFirmware(ctx context.Context, path string, env map[string]string) (Firmware, error) {
	var f Firmware
	store, err := assets.Locate(env[config.EnvAssets])
	if err != nil {
		return f, err
	}
	if err := tool.Require("unsquashfs"); err != nil {
		return f, err
	}
	if path == bakedFirmware {
		info, err := os.Stat(path)
		if err != nil {
			return f, err
		}
		if info.Mode().Perm()&0o444 != 0o444 {
			return f, fmt.Errorf("the image's bundle must be readable by all (COPY --chmod=0444), not mode %04o", info.Mode().Perm())
		}
	}
	work, err := os.MkdirTemp("", "ogvm-firmware-")
	if err != nil {
		return f, err
	}
	defer os.RemoveAll(work)
	snapshot := filepath.Join(work, "bundle.raucb")
	if f.SHA256, err = fsutil.CopyRegular(path, snapshot, bundle.MaxBytes, 0o400); err != nil {
		return f, err
	}
	cert, err := bundle.Verify(snapshot, time.Now())
	if err != nil {
		return f, err
	}
	extracted := filepath.Join(work, "bundle")
	manifest, err := bundle.Extract(ctx, snapshot, extracted, cert)
	if err != nil {
		return f, err
	}
	f.Platform, f.Version = manifest.Platform, manifest.Version
	switch f.Platform {
	case model.OM2200:
		if _, err := store.BIOS(assets.Pinned().CurrentBIOS().SHA256); err != nil {
			return f, err
		}
	case model.CM8100:
		k, err := readFirmwareKernel(filepath.Join(extracted, bundle.KernelFile))
		if err != nil {
			return f, err
		}
		if _, _, err := (&runner{store: store}).ogvmKernel(k.Release, nil); err != nil {
			return f, err
		}
		f.Kernel = k.Release
	}
	return f, nil
}
