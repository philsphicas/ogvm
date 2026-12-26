package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
// settings' model and the firmware bundle (see firmware). Without a model,
// it is the largest of the bundle's platform. It stages everything inside
// dir and writes vm.json last, so an interrupted preparation is recognised
// and redone.
func (r *runner) prepare(ctx context.Context) (*vmdir.VM, error) {
	var c *creation
	if r.settings.Model != "" {
		m, err := model.Lookup(r.settings.Model)
		if err != nil {
			return nil, err
		}
		if c, err = r.plan(m); err != nil {
			return nil, err
		}
	}
	firmware, place, err := r.firmware()
	if err != nil {
		return nil, err
	}
	if c != nil {
		r.logf("preparing %s: %s from %s", r.dir, c.model.Name, firmware)
	} else {
		r.logf("preparing %s from %s", r.dir, firmware)
	}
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
		return nil, r.firmwareError(place, err)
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
	if c == nil {
		if c, err = r.planDefault(manifest.Platform); err != nil {
			return nil, err
		}
	}
	m, startup, pinned := c.model, c.startup, c.pinned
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
	tools := disk.Tools{QEMUImg: c.qemu.Bin("qemu-img"), QEMUIO: c.qemu.Bin("qemu-io")}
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
	s := r.settings
	vm := &vmdir.VM{
		Schema: vmdir.Schema, ID: id, Created: time.Now().UTC(), CreatedBy: "ogvm " + r.version,
		Model: m.Name, Platform: string(m.Platform),
		Firmware: vmdir.Firmware{Version: manifest.Version, BundleSHA256: sum,
			SignerSHA256: bundle.CertPin(cert), SignerCertificate: string(bundle.EncodeCertificate(cert))},
		Assets:      pinned,
		Resources:   &vmdir.Resources{CPUs: c.cpus, MemoryMiB: c.mem},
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

// creation is what a new VM of model is created with, besides its bundle.
type creation struct {
	model   model.Model
	startup []byte
	// cpus and mem are the VM's CPUs and memory at creation: those of
	// later runs, unless their settings say otherwise.
	cpus, mem int
	qemu      assets.QEMU
	pinned    vmdir.Assets
}

// plan checks the settings for a new VM of model m, and what it needs, so
// that settings that would fail the run anyway fail it before the work.
func (r *runner) plan(m model.Model) (*creation, error) {
	s := r.settings
	if err := s.CheckPorts(m); err != nil {
		return nil, err
	}
	if err := s.CheckProvisioning(); err != nil {
		return nil, err
	}
	c := &creation{model: m}
	var err error
	if !s.OptOut {
		if _, err := s.GuestHostname(r.node); err != nil {
			return nil, err
		}
		if c.startup, err = s.LoadStartupConfig(provision.MaxStartupConfig); err != nil {
			return nil, err
		}
		if err := config.CheckStartupConfig(c.startup, m.Name, ""); err != nil {
			return nil, err
		}
	}
	if c.cpus, c.mem, err = r.resources(m.Spec(), nil); err != nil {
		return nil, err
	}
	pins := pinnedAssets()
	qemuPin := pins.CurrentQEMU(m.Platform)
	if c.qemu, err = r.store.QEMU(qemuPin.ID, qemuPin.ManifestSHA256); err != nil {
		return nil, err
	}
	c.pinned = vmdir.Assets{QEMU: qemuPin.ID, QEMUManifestSHA256: qemuPin.ManifestSHA256}
	if m.Platform == model.OM2200 {
		c.pinned.BIOSSHA256 = pins.CurrentBIOS().SHA256
		if _, err := r.store.BIOS(c.pinned.BIOSSHA256); err != nil {
			return nil, err
		}
	}
	if err := tool.Require(disk.HostTools...); err != nil {
		return nil, err
	}
	return c, nil
}

// planDefault plans a VM of platform's default model, without OGVM_MODEL,
// once the bundle has shown its platform. The run is then for that model,
// and hello, too late to keep the ports quiet from the start, tells the
// supervisor its ports.
func (r *runner) planDefault(platform model.Platform) (*creation, error) {
	spec, ok := model.SpecFor(platform)
	if !ok {
		return nil, fmt.Errorf("no spec for the platform %s", platform)
	}
	m, err := model.Lookup(spec.DefaultModel)
	if err != nil {
		return nil, err
	}
	r.logf("%s is not set, so the model is %s, the largest for this firmware; set %s for another",
		config.EnvModel, m.Name, config.EnvModel)
	c, err := r.plan(m)
	if err != nil {
		return nil, err
	}
	r.settings.Model = m.Name
	r.hello()
	return c, nil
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

// bakedFirmware is BakedFirmware, and mountedFirmware where a bundle may be
// mounted, a file or a folder; tests replace them.
var (
	bakedFirmware   = BakedFirmware
	mountedFirmware = []string{"/firmware.raucb", "/firmware"}
)

// firmware returns the bundle to create a VM from, and the place it is at:
// OGVM_FIRMWARE, else the image's own bundle, else the first place in
// mountedFirmware that is there (see findBundle). In a firmware image, the
// others may only hold the same bundle.
func (r *runner) firmware() (path, place string, err error) {
	var places []string
	if r.settings.Firmware != "" {
		places = append(places, r.settings.Firmware)
	}
	for _, p := range mountedFirmware {
		if _, err := os.Lstat(p); err == nil && !slices.Contains(places, p) {
			places = append(places, p)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
	}
	if _, err := os.Lstat(bakedFirmware); errors.Is(err, os.ErrNotExist) {
		if len(places) == 0 {
			return "", "", fmt.Errorf("%s is empty, and there is no firmware bundle to create a VM from: mount one at %s, such as with -v ./FILE.raucb:%s (see Firmware in ogvm's README)",
				r.dir, mountedFirmware[0], mountedFirmware[0])
		}
		path, err := findBundle(places[0])
		return path, places[0], r.firmwareError(places[0], err)
	} else if err != nil {
		return "", "", err
	}
	if len(places) == 0 {
		return bakedFirmware, bakedFirmware, nil
	}
	baked, _, err := fsutil.HashRegular(bakedFirmware, bundle.MaxBytes)
	if err != nil {
		return "", "", r.firmwareError(bakedFirmware, err)
	}
	for _, place := range places {
		sum, err := r.hashFirmware(place)
		switch {
		case err != nil:
			return "", "", err
		case sum == baked:
		case place == r.settings.Firmware:
			return "", "", fmt.Errorf("%s names another bundle than this image's own (%s): unset it, or use an image without firmware", config.EnvFirmware, bakedFirmware)
		default:
			return "", "", fmt.Errorf("%s holds another bundle than this image's own (%s): mount nothing there, or use an image without firmware", place, bakedFirmware)
		}
	}
	// The image's own, which cannot change, is the one used.
	return bakedFirmware, bakedFirmware, nil
}

// hashFirmware returns the SHA-256 of the bundle at place (see findBundle).
func (r *runner) hashFirmware(place string) (string, error) {
	path, err := findBundle(place)
	if err != nil {
		return "", r.firmwareError(place, err)
	}
	sum, _, err := fsutil.HashRegular(path, bundle.MaxBytes)
	return sum, r.firmwareError(place, err)
}

// findBundle returns the bundle at path, with symlinks resolved: path
// itself, or the one .raucb file in the folder it names, perhaps in a
// subfolder; hidden files and folders do not count. A path that is not
// there is left for opening it to report.
func findBundle(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		if _, lerr := os.Lstat(path); lerr != nil {
			return path, nil
		}
		// A dangling or looping symlink.
		return "", err
	}
	if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
		return resolved, err
	}
	var bundles, others []string
	var found string
	err = filepath.WalkDir(resolved, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == resolved {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") && d.IsDir() {
			return fs.SkipDir
		}
		if strings.HasPrefix(d.Name(), ".") || d.IsDir() {
			return nil
		}
		// name is only for messages: path, as given, may not lead to p.
		name := filepath.Join(path, strings.TrimPrefix(p, resolved+string(filepath.Separator)))
		if strings.HasSuffix(d.Name(), ".raucb") {
			bundles = append(bundles, name)
			found = p
		} else {
			others = append(others, name)
		}
		return nil
	})
	switch {
	case err != nil:
		return "", err
	case len(bundles) == 1:
		return filepath.EvalSymlinks(found)
	case len(bundles) > 1:
		return "", fmt.Errorf("%s holds %d firmware bundles (.raucb files), %s: keep only one there, or set %s to the one to use",
			path, len(bundles), strings.Join(bundles, ", "), config.EnvFirmware)
	case len(others) == 0 && strings.HasSuffix(path, ".raucb"):
		return "", fmt.Errorf("%s is an empty folder, not a firmware bundle: the path given with -v is probably wrong. "+
			"Where a path is not there, Docker mounts an empty folder instead, and where it has no /, a new volume (write ./FILE.raucb for a file in the current folder)", path)
	case len(others) == 0:
		return "", fmt.Errorf("%s holds no firmware bundle (.raucb file): it is empty", path)
	case len(others) > 5:
		others = append(others[:5], fmt.Sprintf("and %d more", len(others)-5))
	}
	return "", fmt.Errorf("%s holds no firmware bundle (.raucb file), only %s", path, strings.Join(others, ", "))
}

// firmwareError says which bundle err, from finding or reading the one at
// place, is about, where err does not name it, and what to do about a
// bundle ogvm may not read.
func (r *runner) firmwareError(place string, err error) error {
	if err == nil {
		return nil
	}
	switch place {
	case r.settings.Firmware:
		err = fmt.Errorf("%s: %w", config.EnvFirmware, err)
	case bakedFirmware:
		err = fmt.Errorf("the image's firmware bundle: %w", err)
	}
	if errors.Is(err, fs.ErrPermission) {
		err = fmt.Errorf("%w; ogvm reads the firmware as UID %d, so make it readable by that user, such as with chmod a+r (a+rx for a folder)", err, os.Getuid())
	}
	return err
}
