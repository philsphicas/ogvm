package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/provision"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/usb"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

const (
	setupDir     = "first-boot"
	stick        = "setup.img"
	setupStarted = "first boot: the Opengear is running the USB setup script"
)

var (
	containerUSB  = "/usb"
	promptWarning = 5 * time.Minute
	stickWarning  = 2 * time.Minute
	stickTimeout  = 10 * time.Minute
	setupLimit    = 15 * time.Minute
)

// checkUSB runs before hello changes the container's links, then again
// with the VM directory locked, before retrying an interrupted setup.
func (r *runner) checkUSB(vm *vmdir.VM) error {
	if r.usb == nil {
		return nil
	}
	if r.settings.GoldenMake {
		return errors.New("cannot mount /usb while making a golden image; mount it on a clone instead")
	}
	if err := checkUSBDir(r.dir, "VM", r.usb); err != nil {
		return err
	}
	if !r.usb.Manifest {
		return nil
	}
	switch {
	case r.settings.ProvisioningSet():
		return errors.New("the Opengear takes only one setup stick: use /usb/manifest.og or first-boot settings (OGVM_ROOT_PASSWORD, OGVM_HOSTNAME, OGVM_NETn_ADDR, OGVM_NETn_GATEWAY or OGVM_STARTUP_CONFIG), not both")
	case vm == nil && r.settings.Golden != "":
		return errors.New("a new clone needs ogvm's setup stick for its own keys and machine ID; remove /usb/manifest.og or create a VM from a firmware bundle instead")
	case vm != nil && !vm.Provisioning.Complete:
		return errors.New("this VM did not finish ogvm's first-boot setup; remove /usb/manifest.og or use a new VM")
	}
	return nil
}

func checkUSBDir(dir, kind string, folder *usb.Folder) error {
	// If the supervisor creates /usb itself, the runner mistakes it for
	// a mounted stick. Reserve that path even when nothing is mounted.
	overlap := fmt.Errorf("use separate folders for /usb and the %s directory (%s)", kind, dir)
	if inside(containerUSB, dir) || inside(resolve(containerUSB), resolve(dir)) {
		return overlap
	}
	if folder == nil {
		return nil
	}
	if !separate(dir, containerUSB) {
		return overlap
	}
	// A bind mount can put any subdirectory of /usb at /data or /consoles.
	// Check the nearest existing directory before creating anything below it.
	for {
		info, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) && dir != filepath.Dir(dir) {
			dir = filepath.Dir(dir)
			continue
		}
		if err != nil {
			return err
		}
		if folder.HasDir(info) {
			return overlap
		}
		return nil
	}
}

// setupConfig checks the first-boot settings and returns the exact bytes
// checked for this model and, if already known, firmware version.
func (r *runner) setupConfig(m model.Model, version string) ([]byte, error) {
	if err := r.settings.CheckProvisioning(); err != nil {
		return nil, err
	}
	startup, err := r.settings.LoadStartupConfig(provision.MaxStartupConfig)
	if err != nil {
		return nil, err
	}
	return startup, config.CheckStartupConfig(startup, m.Name, version)
}

// commit finishes preparing a new VM or clone. The Opengear only runs a
// USB script while unconfigured. Once it has made even one change, the
// only safe way to repeat an interrupted setup is on the original disk.
// Without a setup, the firmware cannot finish its configuration database
// if it was stopped while making it: that too starts over on this disk.
// vm.json has SetupSchema until setup succeeds or, without one, until the
// first login prompt: an older ogvm would leave this disk, and this one
// would later go back to it.
func (r *runner) commit(ctx context.Context, work string, vm *vmdir.VM, m model.Model, startup []byte) error {
	s := r.settings
	dir := filepath.Join(r.dir, vmdir.TmpDir, setupDir)
	if vm.Golden == nil {
		vm.Schema = vmdir.SetupSchema
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
	}
	if vm.Clone == nil && !s.ProvisioningSet() {
		vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
		vm.AwaitingLogin = vm.Golden == nil
	} else {
		p := &vm.Provisioning
		p.FactoryPassword, p.Hostname, p.Addresses = s.RootPassword == "", s.Hostname, toRecorded(s.Addressing())
		if len(startup) > 0 {
			p.StartupConfig = fmt.Sprintf("%x", sha256.Sum256(startup))
		}
		image := filepath.Join(dir, stick)
		if err := provision.Make(ctx, work, image, vm.ID, m, s, startup, vm.Clone != nil); err != nil {
			return fmt.Errorf("making the setup stick: %w", err)
		}
		if err := fsutil.SyncFile(image); err != nil {
			return err
		}
	}
	if vm.Golden == nil {
		if err := r.copyInitial(vm, dir, false); err != nil {
			return fmt.Errorf("keeping a fresh disk for first boot: %w", err)
		}
		if err := fsutil.SyncDir(filepath.Dir(dir)); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("stopped during preparation: %w", ctx.Err())
	}
	return vmdir.Commit(r.dir, vm)
}

// copyInitial saves or restores the unbooted disk and, for a clone, the
// matching TPM state. A restore can itself be interrupted and repeated.
func (r *runner) copyInitial(vm *vmdir.VM, dir string, restore bool) error {
	copyFile := func(file string, limit int64) error {
		src, dst := filepath.Join(r.dir, file), filepath.Join(dir, filepath.Base(file))
		if restore {
			src, dst = dst, src
			if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if _, err := fsutil.CopyRegular(src, dst, limit, 0o600); err != nil {
			return err
		}
		if err := fsutil.SyncFile(dst); err != nil {
			return err
		}
		return fsutil.SyncDir(filepath.Dir(dst))
	}
	if err := copyFile(vmdir.DiskFile, maxGoldenFile); err != nil {
		return err
	}
	if vm.Clone != nil {
		return copyFile(filepath.Join(vmdir.TPMDir, vmdir.TPMStateFile), maxTPMState)
	}
	return nil
}

// restartSetup starts the first boot over on the fresh disk, logging why.
func (r *runner) restartSetup(vm *vmdir.VM, why string) error {
	files, settings := []string{vmdir.DiskFile}, ""
	if vm.Provisioning.Pending() {
		files, settings = append(files, stick), " and the original settings"
	}
	r.logf("first boot: %s; starting again on a fresh disk with the same instance ID%s", why, settings)
	tmp := filepath.Join(r.dir, vmdir.TmpDir)
	dir := filepath.Join(tmp, setupDir)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("the first boot needs the original files in %s; restore them or create a new VM", dir)
	}
	// Check the recovery set before replacing either half of the old one.
	if vm.Clone != nil {
		files = append(files, vmdir.TPMStateFile)
	}
	for _, name := range files {
		f, err := fsutil.OpenRegular(filepath.Join(dir, name), maxGoldenFile)
		if err != nil {
			return fmt.Errorf("cannot repeat first-boot setup: %w; restore the original files or create a new VM", err)
		}
		f.Close()
	}
	tpm := filepath.Join(r.dir, vmdir.TPMDir)
	if err := os.RemoveAll(tpm); err != nil {
		return err
	}
	if err := os.Mkdir(tpm, 0o700); err != nil {
		return err
	}
	if err := r.copyInitial(vm, dir, true); err != nil {
		return fmt.Errorf("restoring the original disk and TPM for first boot: %w", err)
	}
	if err := disk.Settled(tmp); err != nil {
		return err
	}
	vm.NeverBooted, vm.TPMInitialized = vm.Clone == nil, false
	return vm.Save(r.dir)
}

func (r *runner) setupReply(m *machine, started <-chan struct{}, res provision.Result) error {
	// The console can deliver both messages before the runner reads
	// either one, including while QEMU is shutting down.
	select {
	case <-started:
		r.logf(setupStarted)
	default:
	}
	if res.Failure != "" {
		res.Failure += setupAdvice(res.Failure)
	}
	return r.finishSetup(m, res.Factory, res.Failure)
}

// emptyError matches an error without a reason as ogcli shows it, such as
// error={}, {'error': {}} or, from a JSON config, "error": {}. The firmware's
// REST service can give one when a change takes too long on a busy host.
var emptyError = regexp.MustCompile(`error['"]?(=|: ?)\{\}`)

// setupAdvice says what to do about the setup script's failure.
func setupAdvice(failure string) string {
	if emptyError.MatchString(failure) {
		return "; an empty error can mean that it took too long on a busy host: create a new VM with CPU to spare, or correct the settings if there is another reason"
	}
	return "; correct the settings and create a new VM"
}

func (r *runner) finishSetup(m *machine, factory bool, failure string) error {
	next := *m.vm
	p := &next.Provisioning
	if failure != "" {
		p.Failure = failure
	} else {
		p.Complete = true
		p.FactoryPassword = factory
		p.IdentityRegenerated = next.Clone != nil
		p.StartupConfigApplied = p.StartupConfig != ""
	}
	if err := next.Save(r.dir); err != nil {
		return fmt.Errorf("recording first-boot setup: %w", err)
	}
	*m.vm = next
	// QEMU has the stick open until the next boot, so empty it, too.
	if err := os.Truncate(filepath.Join(m.rundir, setupDir, stick), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("emptying the setup stick: %w", err)
	}
	if err := os.RemoveAll(filepath.Join(m.rundir, setupDir)); err != nil {
		return fmt.Errorf("removing the setup stick and original disk: %w", err)
	}
	r.logf("first boot: provisioning %s", p)
	r.publish(func(s *vmdir.Status) {
		s.ProvisioningState = provisioningState(*p)
		if failure != "" {
			s.Provisioning = p.String()
		} else if p.Settings() {
			s.Provisioning = "complete"
		}
	})
	return nil
}

// setupUSB is the setup stick for QEMU's device_add.
var setupUSB = map[string]string{"driver": "usb-storage", "id": "ogvm-setup", "bus": "usb.0", "drive": "setup"}

// unplugSetup unplugs the setup stick, if it is plugged in.
func unplugSetup(call func(string, any) (json.RawMessage, error)) error {
	_, err := call("device_del", map[string]string{"id": "ogvm-setup"})
	var refused *qemu.Error
	if errors.As(err, &refused) && refused.Class == "DeviceNotFound" {
		return nil
	}
	return err
}

// missedStick reports whether the firmware may have missed the setup stick,
// as the script hasn't started. Before version 26, the firmware unmounts a
// stick again if its setup service doesn't use it within about two seconds,
// which also stops the service, before it has run anything. A busy guest is
// slower, such as a clone at its first login prompt. The next stick has no
// such limit: the stopped service still holds the mount, so the firmware
// can't make a new one that expires. In rare cases, the old service first
// blocks new ones for about six minutes.
func missedStick(version string, started <-chan struct{}) bool {
	return version < "26" && len(started) == 0
}
