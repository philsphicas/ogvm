package runner

import (
	"context"
	"errors"
	"fmt"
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
	"github.com/philsphicas/ogvm/internal/provision"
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
	var startup []byte
	if !s.OptOut {
		if _, err := s.GuestHostname(r.node); err != nil {
			return nil, err
		}
		if startup, err = s.LoadStartupConfig(provision.MaxStartupConfig); err != nil {
			return nil, err
		}
		if err := config.CheckStartupConfig(startup, m.Name, ""); err != nil {
			return nil, err
		}
	}
	firmware, err := r.firmware()
	if err != nil {
		return nil, err
	}
	// The VM's CPUs and memory at creation: those of later runs, unless
	// their settings say otherwise.
	cpus, mem, err := r.resources(m.Spec(), nil)
	if err != nil {
		return nil, err
	}
	pins := pinnedAssets()
	qemuPin := pins.CurrentQEMU(m.Platform)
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
	r.logKept()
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
		return nil, fmt.Errorf("%s: %w", firmwareSource(firmware), err)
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
	if err := config.CheckStartupConfig(startup, m.Name, manifest.Version); err != nil {
		return nil, err
	}
	r.prepared = startup
	if m.Platform == model.CM8100 {
		// The firmware's kernel needs its ogvm kernel, checked before the
		// disk is built.
		k, err := readFirmwareKernel(filepath.Join(extracted, bundle.KernelFile))
		if err != nil {
			return nil, err
		}
		sum, _, err := r.ogvmKernel(k.Release)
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
		Assets:      pinned,
		Resources:   &vmdir.Resources{CPUs: cpus, MemoryMiB: mem},
		NeverBooted: true,
	}
	if s.OptOut {
		vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
		if s.AddressingSet() {
			r.logf("note: %s", ignoredWithOptOut)
		}
	}
	if s.GoldenMake {
		vm.Golden = &vmdir.Golden{State: vmdir.GoldenMaking}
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

// logKept says where the VM being prepared is kept: in the container's own
// file system, which goes with the container, in a tmpfs, in memory, or on
// another mount, such as a volume. It says nothing if it cannot tell.
func (r *runner) logKept() {
	keep := fmt.Sprintf("To keep a VM beyond its container, create the container with a volume or folder at %s, such as -v og1-data:%s (see \"Keeping a VM\" in ogvm's README)",
		r.dir, r.dir)
	switch vmdir.Kept(r.dir) {
	case vmdir.InContainer:
		r.logf("%s is not a mount, so this VM is kept in the container: it lasts through stops and restarts, and removing the container deletes it. %s", r.dir, keep)
	case vmdir.InMemory:
		r.logf("%s is in a tmpfs, so this VM is kept in memory and goes with the tmpfs: one from --tmpfs goes when the container stops. %s", r.dir, keep)
	case vmdir.OnMount:
		r.logf("%s is on a mount, so this VM is kept outside the container: a new container with the same mount continues it", r.dir)
	}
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

// ogvmKernel returns the SHA256 and path of this ogvm's kernel for the
// firmware kernel release.
func (r *runner) ogvmKernel(release string) (string, string, error) {
	k, ok := pinnedAssets().CurrentKernel(release)
	if !ok {
		return "", "", fmt.Errorf("this ogvm has no ogvm kernel for the firmware's kernel %s (it has kernels for %s); use an ogvm that does",
			release, strings.Join(pinnedAssets().KernelReleases(), ", "))
	}
	path, err := r.store.Kernel(k.SHA256)
	if err != nil {
		return "", "", err
	}
	return k.SHA256, path, nil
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
// checked: it returns this ogvm's kernel for its release, and its SHA256,
// and the firmware's initramfs, written to the runtime directory.
func (r *runner) stageKernel(m *machine, firmware string) (kernel, initrd string, k bootKernel, err error) {
	fw, initrd, err := r.unpackKernel(firmware, m.rundir)
	if err != nil {
		return "", "", bootKernel{}, err
	}
	sum, kernel, err := r.ogvmKernel(fw.Release)
	if err != nil {
		return "", "", bootKernel{}, err
	}
	return kernel, initrd, bootKernel{Release: fw.Release, SHA256: sum}, nil
}

// bootKernel is the ogvm kernel a CM8100 boot uses.
type bootKernel struct {
	// Release is the firmware kernel's release, SHA256 the ogvm kernel's.
	Release, SHA256 string
}

// BakedFirmware is where a firmware image holds its bundle (see the
// README's Firmware section).
const BakedFirmware = "/usr/share/ogvm-firmware/firmware.raucb"

// bakedFirmware is BakedFirmware; tests replace it.
var bakedFirmware = BakedFirmware

// firmware returns the bundle to prepare a VM from: OGVM_FIRMWARE, else the
// image's own. In a firmware image, OGVM_FIRMWARE may only name the same
// bundle.
func (r *runner) firmware() (string, error) {
	set := r.settings.Firmware
	if set != "" {
		var err error
		if set, err = r.settings.FirmwareFile(); err != nil {
			return "", err
		}
	}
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
		return "", fmt.Errorf("%s: %w", firmwareSource(bakedFirmware), err)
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

// firmwareSource names where the bundle at path came from, for errors.
func firmwareSource(path string) string {
	if path == bakedFirmware {
		return "the image's firmware bundle"
	}
	return config.EnvFirmware
}
