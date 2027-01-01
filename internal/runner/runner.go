// Package runner runs a VM directory: it prepares an empty one, then boots
// the VM in the foreground, relaunching QEMU when the guest reboots, with
// the console broker serving the console throughout.
package runner

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/console"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/netwire"
	"github.com/philsphicas/ogvm/internal/provision"
	"github.com/philsphicas/ogvm/internal/qemu"
	"github.com/philsphicas/ogvm/internal/serial"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/usb"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// Options configure a run.
type Options struct {
	// Dir is the VM directory.
	Dir string
	// Env is the environment.
	Env map[string]string
	// Version is ogvm's version.
	Version string
	// Log receives ogvm's messages.
	Log io.Writer
}

type runner struct {
	dir      string
	env      map[string]string
	version  string
	log      io.Writer
	settings config.Settings
	usb      *usb.Folder
	// golden is a clone's hold on its golden image (vmdir.LockShared),
	// which the clone's children inherit.
	golden *os.File
	store  assets.Store
	node   string
	// links is the connection to the privileged supervisor, if any,
	// until the ports are wired.
	links *net.UnixConn

	// logMu serializes log lines, written from several goroutines.
	logMu sync.Mutex

	mu     sync.Mutex
	status vmdir.Status
	// publishing is false until the directory is known to be ogvm's, so a
	// refused directory's files are left alone.
	publishing bool
	// publishFailed and copyFailed say whether the last update of
	// status.json, and of its copy in vmdir.StatusCopyDir, failed, so
	// that a failure is logged once, not at every heartbeat.
	publishFailed, copyFailed bool
	// stopHeartbeat stops the heartbeat, once it has started.
	stopHeartbeat func()
}

func (r *runner) logf(format string, args ...any) {
	r.logMu.Lock()
	defer r.logMu.Unlock()
	fmt.Fprintf(r.log, "ogvm: "+format+"\n", args...)
}

// publishLast publishes the final status, stopped or failed with err, and
// then nothing more: nothing late, such as a serial port's callback, may
// overwrite the next runner's status once the lock is released.
func (r *runner) publishLast(err error) {
	if r.stopHeartbeat != nil {
		r.stopHeartbeat()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publishLocked(func(s *vmdir.Status) {
		s.State, s.Paused, s.ConnectedPorts, s.UnreachablePorts = vmdir.StateStopped, "", nil, nil
		if err != nil {
			s.State, s.Error = vmdir.StateFailed, err.Error()
		}
	})
	if r.publishing && !r.publishFailed {
		// status.json says it all; otherwise, the copy tells ogvm show.
		_ = vmdir.RemoveStatusCopy(r.dir)
	}
	r.publishing = false
}

// heartbeatEvery is vmdir.Heartbeat, but for tests.
var heartbeatEvery = vmdir.Heartbeat

// heartbeat republishes the status every vmdir.Heartbeat until stopped, so
// that a reader in another PID namespace can tell a live runner's status
// from a stale one.
func (r *runner) heartbeat() (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(heartbeatEvery)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				r.publish(func(*vmdir.Status) {})
			case <-done:
				return
			}
		}
	})
	return sync.OnceFunc(func() { close(done); wg.Wait() })
}

// publishSerial publishes which of ports have a client, and which of those
// cannot reach the guest.
func (r *runner) publishSerial(ports *serial.Ports) {
	connected, unreachable := ports.Connected()
	r.publish(func(s *vmdir.Status) { s.ConnectedPorts, s.UnreachablePorts = connected, unreachable })
}

// publish updates the status snapshot.
func (r *runner) publish(update func(*vmdir.Status)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publishLocked(update)
}

// publishLocked is publish, with r.mu held. It updates a copy of the
// status in vmdir.StatusCopyDir too, which ogvm show reads while the disk
// that holds the VM is full.
func (r *runner) publishLocked(update func(*vmdir.Status)) {
	update(&r.status)
	if !r.publishing {
		return
	}
	data, err := vmdir.MarshalStatus(&r.status)
	if err == nil {
		copyErr := vmdir.WriteStatusCopy(r.dir, data)
		switch {
		case copyErr != nil && !r.copyFailed:
			r.logf("warning: cannot keep a copy of the status in %s: %v", vmdir.StatusCopyDir, copyErr)
		case copyErr == nil && r.copyFailed:
			r.logf("the copy of the status in %s is kept again", vmdir.StatusCopyDir)
		}
		r.copyFailed = copyErr != nil
		err = vmdir.WriteStatusData(r.dir, &r.status, data)
	}
	switch {
	case err != nil && !r.publishFailed:
		r.logf("warning: cannot publish the status: %v", err)
	case err == nil && r.publishFailed:
		r.logf("the status is published again")
	}
	r.publishFailed = err != nil
}

// Run runs the VM directory o.Dir until the guest powers off or ctx ends
// (on SIGTERM), which is a clean stop.
func Run(ctx context.Context, o Options) (err error) {
	// The kernel sends children their parent-death signal when the thread
	// that started them exits, so start them all from this thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r := &runner{dir: o.Dir, env: o.Env, version: o.Version, log: o.Log}
	// Before any child is started, which would inherit it.
	if r.links, err = netwire.Take(); err != nil {
		return err
	}
	defer func() {
		if r.links != nil {
			_ = r.links.Close()
		}
	}()
	var warnings []string
	r.settings, warnings, err = config.Parse(o.Env)
	for _, w := range warnings {
		r.logf("warning: %s", w)
	}
	if err != nil {
		return err
	}
	if r.store, err = assets.Locate(o.Env[config.EnvAssets]); err != nil {
		return err
	}
	if r.node, err = config.NodeName(o.Env); err != nil {
		return err
	}
	consoles, servePorts, err := r.consoleDir()
	if err != nil {
		return err
	}
	if err := r.checkPaths(consoles); err != nil {
		return err
	}
	// Refuse an unrelated directory, or a golden image (typically
	// read-only), before changing anything: the container's networking
	// (hello) or the directory (the lock). open checks again under the
	// lock.
	var existing *vmdir.VM
	if state, unexpected, err := vmdir.Inspect(r.dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	} else if err == nil && state == vmdir.Unrelated {
		return unrelated(r.dir, unexpected)
	} else if err == nil && state == vmdir.Complete {
		vm, err := loadVM(r.dir)
		if err != nil {
			return err
		}
		// One being made may be running: the lock tells, and open
		// refuses it under the lock.
		if vm.Golden != nil && vm.Golden.State == vmdir.GoldenMade {
			return refuseGolden(r.dir, vm)
		}
		if r.settings.GoldenMake && vm.Golden == nil {
			return goldenMakeOnAVM(r.dir)
		}
		existing = vm
	}
	if r.usb, err = usb.Inspect(ctx, containerUSB); err != nil {
		return err
	}
	if err := r.checkUSB(existing); err != nil {
		return err
	}
	if err := checkUSBDir(consoles, "console", r.usb); err != nil {
		return err
	}
	r.hello()
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return err
	}
	lock, err := vmdir.Lock(r.dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer func() {
		if r.golden != nil {
			r.golden.Close()
		}
	}()
	pid := os.Getpid()
	start, err := vmdir.ProcessStart(pid)
	if err != nil {
		return err
	}
	runID, err := vmdir.NewID()
	if err != nil {
		return err
	}
	r.status = vmdir.Status{RunID: runID, HeartbeatSeconds: int(vmdir.Heartbeat / time.Second),
		PID: pid, PIDStart: start, BootID: vmdir.BootID(), PIDNamespace: vmdir.PIDNamespace(), State: vmdir.StateStarting}
	defer func() {
		if err != nil && ctx.Err() != nil && onlyCancellation(err) && !r.settings.GoldenMake {
			// A stop requested while preparing or starting is a clean
			// stop; an interrupted preparation is redone next time. One
			// that leaves a golden image unmade is a failure.
			r.logf("stopped: %v", err)
			err = nil
		}
		r.publishLast(err)
	}()
	vm, err := r.open(ctx)
	if err != nil {
		return err
	}
	return r.run(ctx, vm, lock, consoles, servePorts)
}

// onlyCancellation reports whether err consists only of context
// cancellation: errors joined to it, such as a failed cleanup, count.
func onlyCancellation(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range joined.Unwrap() {
			if !onlyCancellation(e) {
				return false
			}
		}
		return true
	}
	// Look through wrappers too: one may hold a join.
	if inner := errors.Unwrap(err); inner != nil {
		return onlyCancellation(inner)
	}
	return err == context.Canceled
}

// refuseGolden refuses to run a golden image, vm in dir: running it would
// change it under its clones.
func refuseGolden(dir string, vm *vmdir.VM) error {
	switch {
	case vm.Golden == nil:
		return nil
	case vm.Golden.State == vmdir.GoldenMaking:
		return fmt.Errorf("%s is a golden image whose making did not finish: remove it and make the golden image again", dir)
	}
	return fmt.Errorf("%s is a golden image, which never runs, so that its clones stay valid", dir)
}

// goldenMakeOnAVM is the error for OGVM_GOLDEN_MAKE on dir, which holds a
// VM.
func goldenMakeOnAVM(dir string) error {
	return fmt.Errorf("%s makes a golden image in an empty directory, but %s holds a VM", config.EnvGoldenMake, dir)
}

// unrelated is the error for a directory that is not ogvm's.
func unrelated(dir string, unexpected []string) error {
	return fmt.Errorf("%s is neither empty nor an ogvm VM directory (it has %s); use an empty directory", dir, strings.Join(unexpected, ", "))
}

// loadVM checks the saved signer against this build's pins too. Otherwise
// a VM prepared by a test build could run (or be cloned) in a release,
// which no longer needs its bundle to boot it.
func loadVM(dir string) (*vmdir.VM, error) {
	vm, err := vmdir.Load(dir)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(bundle.TrustedSigners, vm.Firmware.SignerSHA256) {
		return nil, errors.New("this ogvm does not trust the VM's firmware signer")
	}
	return vm, nil
}

// open returns the VM in the directory, preparing it if it is empty. It
// changes nothing in a directory it refuses.
func (r *runner) open(ctx context.Context) (*vmdir.VM, error) {
	state, unexpected, err := vmdir.Inspect(r.dir)
	if err != nil {
		return nil, err
	}
	if state == vmdir.Unrelated {
		return nil, unrelated(r.dir, unexpected)
	}
	var vm *vmdir.VM
	if state == vmdir.Complete {
		if vm, err = loadVM(r.dir); err != nil {
			return nil, err
		}
		// Before anything in the directory changes.
		if err := refuseGolden(r.dir, vm); err != nil {
			return nil, err
		}
		if r.settings.GoldenMake {
			return nil, goldenMakeOnAVM(r.dir)
		}
		if r.settings.Golden != "" && vm.Clone == nil {
			return nil, fmt.Errorf("%s clones a golden image into an empty directory, but %s holds a VM that is not a clone; unset %s or use another directory",
				config.EnvGolden, r.dir, config.EnvGolden)
		}
	}
	if err := r.checkUSB(vm); err != nil {
		return nil, err
	}
	// The directory is ogvm's: clean up after interruptions, and publish.
	if err := vmdir.CheckTmp(r.dir); err != nil {
		return nil, err
	}
	if err := vmdir.RemoveTemps(r.dir); err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.publishing = true
	r.mu.Unlock()
	// Replace the last run's status with this run's.
	r.publish(func(s *vmdir.Status) { s.FallbackToNew = vm != nil && vm.FallbackToNew })
	r.stopHeartbeat = r.heartbeat()
	switch state {
	case vmdir.Staging:
		r.logf("cleaning up an interrupted preparation of %s", r.dir)
		if err := vmdir.CleanStaging(r.dir); err != nil {
			return nil, err
		}
		fallthrough
	case vmdir.Empty:
		if r.settings.Golden != "" {
			return r.prepareClone(ctx)
		}
		return r.prepare(ctx)
	}
	if err := vmdir.FinishedStaging(r.dir); err != nil {
		return nil, err
	}
	if err := r.checkIdentity(vm); err != nil {
		return nil, err
	}
	if vm.Clone != nil {
		if err := r.checkClone(vm); err != nil {
			return nil, err
		}
	}
	first := filepath.Join(r.dir, vmdir.TmpDir, setupDir)
	_, noFreshDisk := os.Lstat(filepath.Join(first, vmdir.DiskFile))
	switch {
	case vm.Provisioning.Pending():
		if vm.Schema != vmdir.SetupSchema {
			return nil, errors.New("first-boot provisioning by an older ogvm did not finish; finish it with that version or create a new VM")
		}
		if err := r.restartSetup(vm, "setup was interrupted"); err != nil {
			return nil, err
		}
	case vm.AwaitingLogin && noFreshDisk == nil:
		if err := r.restartSetup(vm, "the Opengear was stopped before its first login prompt"); err != nil {
			return nil, err
		}
	default:
		// An interruption just after saving the result.
		if err := os.RemoveAll(first); err != nil {
			return nil, err
		}
	}
	if err := checkTPM(r.dir, vm); err != nil {
		return nil, err
	}
	return vm, nil
}

// checkTPM refuses to run vm, in dir, without the TPM state it needs: the
// guest's disk keys are sealed to it, and a new TPM cannot unseal them.
func checkTPM(dir string, vm *vmdir.VM) error {
	// For a VM from an ogvm that did not record its TPM's initialization:
	// the guest has run if it has booted (or the ogvm did not record that
	// either), or a boot's log shows it was launched.
	// A fresh disk restored for a retry can have logs from earlier boots.
	freshSetup := vm.AwaitingLogin || vm.Schema == vmdir.SetupSchema && vm.Provisioning.Pending()
	if vm.NeverBooted && !vm.NeedsTPMState() && (freshSetup || !launched(filepath.Join(dir, vmdir.LogsDir))) {
		return nil
	}
	path := filepath.Join(dir, vmdir.TPMDir, vmdir.TPMStateFile)
	err := tpmState(path)
	if err == nil {
		return nil
	}
	return fmt.Errorf("this VM's software TPM has made its state (or, for a VM from an earlier ogvm, its guest may have run), but the TPM's state %s cannot be used: %v. "+
		"The guest's disk keys may be sealed to that TPM state, so the VM may not boot without it; ogvm has not touched its disk or boot slots for this. "+
		"Restore the TPM state that matches the disk (stop the VM and back up or restore its whole directory together), or recreate the VM",
		path, err)
}

// tpmState checks the TPM state at path: a non-empty regular file, which
// swtpm, running as ogvm does, can read and write, in a directory where it
// can make its files, such as its lock.
func tpmState(path string) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode().IsRegular() && info.Size() > 0:
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("it cannot be opened for reading and writing: %w", err)
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := syscall.Access(filepath.Dir(path), 3); err != nil {
			return fmt.Errorf("its directory is not writable: %w", err)
		}
		lock := filepath.Join(filepath.Dir(path), ".lock")
		if err := syscall.Access(lock, 6); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("swtpm's lock %s cannot be opened for reading and writing: %w", lock, err)
		}
		return nil
	case err == nil && info.Mode().IsRegular():
		return errors.New("it is empty")
	case err == nil:
		return errors.New("it is not a regular file")
	case errors.Is(err, os.ErrNotExist):
		return errors.New("it is missing")
	}
	return err
}

// launched reports whether logs (which preparation makes) show that QEMU,
// and so the software TPM, was launched: it has a boot's serial log, or it
// is missing or cannot be read.
func launched(logs string) bool {
	entries, err := os.ReadDir(logs)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return bootLog.MatchString(e.Name()) && strings.Contains(e.Name(), "-serial.log")
	})
}

// checkIdentity refuses settings that contradict the VM's identity, and
// reports settings that no longer apply.
func (r *runner) checkIdentity(vm *vmdir.VM) error {
	s := r.settings
	if s.Model != "" && s.Model != vm.Model {
		return fmt.Errorf("%s=%s, but %s holds a %s; unset %s or use another directory", config.EnvModel, s.Model, r.dir, vm.Model, config.EnvModel)
	}
	if s.Firmware != "" {
		sum, err := r.hashFirmware(s.Firmware)
		if err != nil {
			return err
		}
		if sum != vm.Firmware.BundleSHA256 {
			return fmt.Errorf("%s names a different bundle from the one %s was created from (firmware %s); unset %s or use another directory",
				config.EnvFirmware, r.dir, vm.Firmware.Version, config.EnvFirmware)
		}
	}
	p := vm.Provisioning
	if !p.Complete {
		return nil
	}
	if s.RootPassword != "" {
		r.logf("note: %s is ignored: it applies only on first boot", config.EnvRootPassword)
	}
	if s.Hostname != "" && s.Hostname != p.Hostname {
		r.logf("note: %s is ignored: it applies only on first boot", config.EnvHostname)
	}
	if s.StartupConfig != "" && (!p.StartupConfigApplied || r.startupConfigSum() != p.StartupConfig) {
		done := ""
		if text := startupConfigText(p); text != "" {
			done = " and " + text
		}
		r.logf("note: %s is ignored: first-boot provisioning was already done%s", config.EnvStartupConfig, done)
	}
	// Invalid ones count too: they no longer matter, but are not used.
	if s.AddressingSet() {
		requested := addressesText(toRecorded(s.Addressing()))
		if s.CheckAddressing() != nil || requested != addressesText(p.Addresses) {
			r.logf("note: OGVM_NETn_ADDR and _GATEWAY are ignored: first-boot provisioning already gave %s", orNone(addressesText(p.Addresses)))
		}
	}
	return nil
}

// startupConfigSum is the SHA256 of the startup config that
// OGVM_STARTUP_CONFIG gives, or empty if there is none or it cannot be read.
func (r *runner) startupConfigSum() string {
	startup, err := r.settings.LoadStartupConfig(provision.MaxStartupConfig)
	if err != nil || startup == nil {
		return ""
	}
	sum := sha256.Sum256(startup)
	return hex.EncodeToString(sum[:])
}

// startupConfigText describes the startup config that provisioning p
// applied, if any, as in "applied the startup config sha256 ...".
func startupConfigText(p vmdir.Provisioning) string {
	switch {
	case p.StartupConfigApplied:
		return "applied the startup config sha256 " + p.StartupConfig
	case p.StartupConfigPartial:
		return "may have applied part of the startup config sha256 " + p.StartupConfig + " (its import was interrupted)"
	}
	return ""
}

// toRecorded converts requested addresses for vm.json.
func toRecorded(addrs []config.Address) []vmdir.Address {
	var recorded []vmdir.Address
	for _, a := range addrs {
		v := vmdir.Address{Port: a.Port, Address: a.Prefix.String()}
		if a.Gateway.IsValid() {
			v.Gateway = a.Gateway.String()
		}
		recorded = append(recorded, v)
	}
	return recorded
}

// addressesText describes addresses, as in "net3 10.0.1.2/30 via 10.0.1.1".
func addressesText(addrs []vmdir.Address) string {
	parts := make([]string, len(addrs))
	for i, a := range addrs {
		parts[i] = a.String()
	}
	return strings.Join(parts, ", ")
}

func orNone(text string) string {
	if text == "" {
		return "no static addresses"
	}
	return text
}

// consoleDir is where the console socket goes, as an absolute path:
// OGVM_CONSOLES, else /consoles/NODE when /consoles is mounted, else
// DIR/consoles. Only the first two serve the serial ports too.
func (r *runner) consoleDir() (dir string, ports bool, err error) {
	if dir := r.env[config.EnvConsoles]; dir != "" {
		dir, err := filepath.Abs(dir)
		return dir, true, err
	}
	// The image has no /consoles: it exists only if the lab's consoles
	// directory, or a node's directory in it, is mounted there.
	info, err := os.Stat(containerConsoles)
	if err == nil && info.IsDir() {
		return filepath.Join(containerConsoles, r.node), true, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	return filepath.Join(r.dir, vmdir.ConsolesDir), false, nil
}

// containerConsoles is where a lab's consoles directory is mounted in a
// container.
var containerConsoles = "/consoles"

// checkPaths checks, before anything is prepared, that QEMU can take the
// VM directory's and the asset store's paths, and every Unix socket path
// against the kernel's limit.
func (r *runner) checkPaths(consoles string) error {
	for _, dir := range []string{r.dir, r.store.Dir} {
		if !qemu.ValidPath(dir) {
			return fmt.Errorf("QEMU cannot take the path %s: use letters, digits and ./_+@- only", dir)
		}
	}
	// Every port's socket name, portNN.sock, has the same length.
	for _, name := range []string{"console.sock", serial.Socket(1)} {
		if path := filepath.Join(consoles, name); len(path) > qemu.MaxSocketPath {
			return fmt.Errorf("the socket path %s is longer than %d bytes; set %s to a shorter directory", path, qemu.MaxSocketPath, config.EnvConsoles)
		}
	}
	for _, name := range []string{qemu.QMPSocket, qemu.SerialSocket, qemu.TPMSocket, serial.Socket(1)} {
		if path := filepath.Join(r.dir, vmdir.TmpDir, name); len(path) > qemu.MaxSocketPath {
			return fmt.Errorf("the socket path %s is longer than %d bytes; use a VM directory with a shorter path", path, qemu.MaxSocketPath)
		}
	}
	return nil
}

// checkConsoleDir refuses a console directory that is the runtime
// directory, under any name: QEMU's own sockets for the serial ports there
// have the ports' names.
func checkConsoleDir(consoles, rundir string) error {
	a, err := os.Stat(consoles)
	if err != nil {
		return err
	}
	b, err := os.Stat(rundir)
	if err != nil {
		return err
	}
	if os.SameFile(a, b) {
		return fmt.Errorf("%s=%s is the VM's runtime directory; use another directory", config.EnvConsoles, consoles)
	}
	return nil
}

// machine is what a run of the VM needs.
type machine struct {
	vm    *vmdir.VM
	model model.Model
	spec  model.Spec
	qemu  assets.QEMU
	// qemuBuild is this ogvm's QEMU build for the VM's platform, qemu.
	qemuBuild assets.QEMUBuild
	bios      string
	// deviceTree is the CM8100's device tree, in rundir.
	deviceTree string
	cert       *x509.Certificate
	tools      disk.Tools
	cpus, mem  int
	rundir     string
	disk       string
	usb        string
	broker     *console.Broker
	// serialPorts are the serial ports' sockets, or nil if they are empty
	// jacks.
	serialPorts *serial.Ports
	lock        *os.File
	// ran is how long the guest ran in the last boot, set as QEMU ends.
	ran time.Duration
	// poweringOff: the golden image being made has come to its login prompt
	// and was asked to power off.
	poweringOff bool
	// ports are the network ports' wiring.
	ports []port
	// accessPort is the port on the private network, if any.
	accessPort string
	// making: this run makes a golden image, which it powers off at its
	// first login prompt.
	making bool
	// backing is a clone's golden image's disk, which its disk is an
	// overlay on.
	backing string
	// hold is the port whose carrier waits for first-boot provisioning,
	// if any: see carrierHold.
	hold string
	// output watches the last boot's console output.
	output *bootOutput
	// wrote is whether the guest wrote to its disk in the last boot.
	wrote diskWrites
	// retried is whether the last boot's slot kept its trial: the VM had
	// never booted, and the boot ended before the firmware marked it.
	retried bool
	// withoutEth0: QEMU did not start with the temporary network card, so it
	// starts without it next.
	withoutEth0 bool
	// links follows the container's links; linksKnown: their states have
	// come; linksLost: it stopped.
	links                 *netwire.Client
	linksKnown, linksLost bool
}

func (r *runner) run(ctx context.Context, vm *vmdir.VM, lock *os.File, consoles string, servePorts bool) error {
	m := &machine{vm: vm, lock: lock, making: vm.Golden != nil}
	if m.making {
		r.logf("making a golden image: its first boot is not provisioned, and it powers off at its first login prompt")
	}
	var err error
	if m.model, err = model.Lookup(vm.Model); err != nil {
		return err
	}
	m.spec = m.model.Spec()
	if string(m.model.Platform) != vm.Platform {
		return fmt.Errorf("vm.json says %s is %s, but this ogvm has it as %s", vm.Model, vm.Platform, m.model.Platform)
	}
	if m.cpus, m.mem, err = r.resources(m.spec, vm); err != nil {
		return err
	}
	// The settings are checked before wiring, which changes the
	// container's interfaces.
	if err := r.settings.CheckPorts(m.model); err != nil {
		return err
	}
	p := m.vm.Provisioning
	r.publish(func(s *vmdir.Status) {
		s.ProvisioningState, s.StartupConfigPartial = provisioningState(p), p.StartupConfigPartial
		if p.Failure != "" {
			s.Provisioning = p.String()
		}
	})
	if p.Failure != "" {
		r.logf("first boot: provisioning %s", p)
	}
	if err := r.wire(m); err != nil {
		return err
	}
	m.hold = m.carrierHold()
	defer func() {
		// As after a guest's poweroff: the last snapshot says if
		// the links were no longer followed. A stop may end the
		// supervisor's connection too.
		if ctx.Err() == nil {
			r.linksEnded(m)
		}
		m.links.Close()
	}()
	// Use this ogvm's QEMU even for an existing VM: the previous build
	// may not support this ogvm's CPU options. The BIOS is the VM's own,
	// which the firmware's disk keys are sealed against.
	m.qemuBuild = pinnedAssets().CurrentQEMU(m.model.Platform)
	if m.qemu, err = r.store.QEMU(m.qemuBuild.ID, m.qemuBuild.ManifestSHA256); err != nil {
		return err
	}
	if m.model.Platform == model.OM2200 {
		if m.bios, err = r.store.BIOS(vm.Assets.BIOSSHA256); err != nil {
			return fmt.Errorf("%w; this VM needs an ogvm whose asset store has it", err)
		}
	}
	if m.cert, err = bundle.ParseCertificate([]byte(vm.Firmware.SignerCertificate)); err != nil {
		return fmt.Errorf("vm.json signer certificate: %w", err)
	}
	if bundle.CertPin(m.cert) != vm.Firmware.SignerSHA256 {
		return errors.New("vm.json's signer certificate does not match its pin")
	}
	m.tools = disk.Tools{QEMUImg: m.qemu.Bin("qemu-img"), QEMUIO: m.qemu.Bin("qemu-io")}
	if err := tool.Require(append([]string{"swtpm"}, disk.HostTools...)...); err != nil {
		return err
	}
	if m.spec.KVM() {
		if err := syscall.Access("/dev/kvm", 6); err != nil {
			hint := " (docker run --device /dev/kvm)"
			if info, statErr := os.Stat("/dev/kvm"); statErr == nil {
				hint = fmt.Sprintf(" (with docker run --user, also --group-add %d)", info.Sys().(*syscall.Stat_t).Gid)
			}
			return fmt.Errorf("%s needs read/write access to /dev/kvm%s: %w", m.model.Name, hint, err)
		}
	}
	m.rundir = filepath.Join(r.dir, vmdir.TmpDir)
	m.disk = filepath.Join(r.dir, vmdir.DiskFile)
	if vm.Clone != nil {
		m.backing = filepath.Join(vm.Clone.Golden, vmdir.DiskFile)
	}
	if err := os.MkdirAll(m.rundir, 0o700); err != nil {
		return err
	}
	if inside(r.dir, consoles) {
		if err := makeReachable(r.dir, consoles); err != nil {
			return err
		}
	} else if err := os.MkdirAll(consoles, 0o755); err != nil {
		return err
	}
	if err := checkConsoleDir(consoles, m.rundir); err != nil {
		return err
	}
	for _, name := range []string{vmdir.TPMDir, vmdir.LogsDir} {
		if err := os.MkdirAll(filepath.Join(r.dir, name), 0o700); err != nil {
			return err
		}
	}
	if err := disk.Check(ctx, m.disk, m.spec, m.tools, m.backing); err != nil {
		return err
	}
	// Clean up after a runner that died: its disk work directories, the
	// temporary files of its atomic writes, and its unsettled boot attempt.
	stale, _ := filepath.Glob(filepath.Join(m.rundir, "boot-*"))
	for _, dir := range stale {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if err := vmdir.RemoveRuntimeTemps(m.rundir); err != nil {
		return err
	}
	if r.usb != nil {
		// Keep this copy across guest reboots, but not container starts.
		// The boot-* cleanup above also catches a killed runner.
		work, err := os.MkdirTemp(m.rundir, "boot-usb-")
		if err != nil {
			return err
		}
		defer func() {
			if err := os.RemoveAll(work); err != nil {
				r.logf("warning: removing the copy of /usb: %v", err)
			}
		}()
		if m.usb, err = r.usb.Make(ctx, work); err != nil {
			return fmt.Errorf("making a USB stick from /usb: %w", err)
		}
	}
	if m.model.Platform == model.CM8100 {
		if m.deviceTree, err = r.deviceTree(ctx, m); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("stopped while starting: %w", ctx.Err())
			}
			return fmt.Errorf("building the device tree: %w", err)
		}
	}
	// A stop cuts recovery short, except a write to the disk; the record
	// stays for the next start.
	recovery, slot, err := disk.Recover(ctx, m.disk, m.rundir, m.tools)
	if err != nil {
		return fmt.Errorf("recovering the last boot attempt: %w", err)
	}
	switch recovery {
	case disk.Undone:
		r.logf("undid the unfinished boot attempt of the previous run")
	case disk.TrialEnded:
		r.logTrialEnded("the previous run", slot)
	}
	// Also here: a runner that was killed did not prune after its boot.
	pruneLogs(filepath.Join(r.dir, vmdir.LogsDir), 10)
	consoleSocket := filepath.Join(consoles, "console.sock")
	m.broker = console.New()
	if m.making {
		m.broker.HeldNotice = "\r\n[ogvm] Making a golden image: ogvm holds the console until it powers the guest off at its first login prompt; your input is discarded.\r\n"
		m.broker.ReleasedNotice = "\r\n[ogvm] The golden image's first boot is over; the guest has stopped.\r\n"
	}
	if err := m.broker.Listen(consoleSocket, 0o660); err != nil {
		return fmt.Errorf("console: %w", err)
	}
	defer m.broker.Close()
	portsDir, portsNote := "", "empty jacks (mount /consoles to serve them)"
	if servePorts && m.model.SerialPorts > 0 {
		// The ports call Change on a goroutine of their own, never holding
		// up a port, and never once they have closed, which they do before
		// the last status is published.
		m.serialPorts = &serial.Ports{Event: func(msg string) { r.logf("serial %s", msg) }}
		m.serialPorts.Change = func() { r.publishSerial(m.serialPorts) }
		if err := m.serialPorts.Listen(consoles, m.model.SerialPorts, 0o660); err != nil {
			return err
		}
		defer m.serialPorts.Close()
		portsDir = consoles
		portsNote = fmt.Sprintf("%s-%s", serial.Socket(1), serial.Socket(m.model.SerialPorts))
	}
	// The container's links as they are now, if they are known yet.
	r.updateLinks(m)
	ports, wiring := m.portStatus(), m.wiring()
	r.publish(func(s *vmdir.Status) {
		s.Console, s.SerialPorts, s.CPUs, s.MemoryMiB, s.State, s.Ports, s.Wiring = consoleSocket, portsDir, m.cpus, m.mem, vmdir.StateStarting, ports, wiring
		s.QEMU = m.qemuBuild.ID
	})
	r.logf("%s %s (instance %s): %d CPUs, %d MiB; console %s; serial ports %s", vm.Model, r.node, vm.ID, m.cpus, m.mem, consoleSocket, portsNote)
	if !m.making && m.links.TAPs != nil && r.env[config.EnvClabNodeName] == "" &&
		!slices.ContainsFunc(m.ports, func(p port) bool { return p.state.Present }) {
		r.logf("this container can take network links, so ogvm leaves all ports for them and does not listen on 443 or 22; to use docker run -p, omit --privileged and --cap-add NET_ADMIN")
	}
	if m.model.Cellular && vm.NeverBooted {
		r.logf("note: the %s's cellular modem is not emulated: its first boot waits five minutes for it", vm.Model)
	}
	failures, retries, startedOver := 0, 0, false
	for boot := 1; ; boot++ {
		if ctx.Err() != nil && m.making {
			return fmt.Errorf("stopped before the golden image was made: remove %s and make it again", r.dir)
		}
		if ctx.Err() != nil {
			return nil
		}
		action, slot, err := r.boot(ctx, m, boot)
		if _, ok := err.(eth0Error); ok {
			r.logf("warning: %v; starting it without the temporary network card eth0, so this first boot may take about twice as long", err)
			m.withoutEth0 = true
			continue
		}
		if err != nil {
			return err
		}
		switch {
		case action == actionStop && m.making:
			return fmt.Errorf("stopped before the golden image was made: remove %s and make it again", r.dir)
		case action == actionStop:
			return nil
		case action == actionPoweroff && m.making:
			return r.finishGolden(ctx, m, slot)
		case action == actionPoweroff:
			r.logf("the guest powered off")
			return nil
		case action == actionStopSetup:
			r.logf("first boot: restarting the Opengear without the setup stick")
			continue
		case action == actionRetrySetup:
			retries++
			if retries >= 3 {
				return errors.New("the guest rebooted three times before USB setup finished; stopping" + m.slowFirstBoot() + m.startsOver())
			}
			if err := r.restartSetup(m.vm, "setup was interrupted"); err != nil {
				return err
			}
			failures = 0
			continue
		}
		good, err := disk.MarkedGood(ctx, m.disk, m.rundir, slot, m.tools)
		if err != nil {
			return err
		}
		if !good && m.output != nil && !m.output.spoke() {
			switch {
			case !unsealFailure(m.wrote):
				r.logf("the guest restarted without printing anything but kernel messages, but its disk changed during the boot: it likely got past its disk keys")
			case !m.retried:
				// Booting on would use up the other slot's trial the same way.
				return m.quietRestartError(slot, filepath.Join(r.dir, vmdir.LogsDir), "")
			}
		}
		switch {
		case good:
			failures = 0
			if m.vm.NeverBooted {
				if err := r.booted(m); err != nil {
					return err
				}
			}
			r.logf("the guest rebooted; starting it again")
		case failures+1 >= 3 && !startedOver && m.startsOver() != "":
			// The firmware may have stopped while making its configuration
			// database, after which every boot fails the same way.
			startedOver, failures = true, 0
			if err := r.restartSetup(m.vm, "the Opengear restarted three times before its first login prompt"); err != nil {
				return err
			}
		case failures+1 >= 3:
			return errors.New("the guest rebooted three times without marking its boot slot good; stopping" + m.slowFirstBoot() + m.startsOver())
		case m.retried:
			failures++
			r.logf("the guest rebooted before the firmware marked %s booted. The VM has never booted, so this is no sign against its firmware: %s keeps its trial; starting it again%s", slot, slot, m.slowFirstBoot())
		default:
			failures++
			r.logf("the guest rebooted before the firmware marked %s booted; starting it again, from the slot its boot order now picks", slot)
		}
		r.publish(func(s *vmdir.Status) { s.State = vmdir.StateStarting })
	}
}

// configLimit is the shortest time limit of the firmware's services that set
// up its configuration: when one takes longer, the firmware restarts. Tests
// replace it.
var configLimit = 2 * time.Minute

// slowFirstBoot is what to add to the report that the guest restarted: the
// likely reason, if the VM has never booted and the guest ran long enough
// for it, or nothing. A golden image that is powering off has set up its
// configuration.
func (m *machine) slowFirstBoot() string {
	if !m.vm.NeverBooted || m.ran < configLimit || m.poweringOff {
		return ""
	}
	return ". The firmware restarts when setting up its configuration takes too long, as on a slow or busy host: " +
		"give the VM more CPUs, or start fewer at the same time"
}

// startsOver is what to add to the report that ogvm stopped a first boot:
// that the next start begins again on the fresh disk kept for it.
func (m *machine) startsOver() string {
	if !m.vm.AwaitingLogin && !m.vm.Provisioning.Pending() {
		return ""
	}
	if _, err := os.Lstat(filepath.Join(m.rundir, setupDir, vmdir.DiskFile)); err != nil {
		return ""
	}
	return ". Starting the container again starts the first boot over on a fresh disk"
}

// linksEnded takes the links' end, if the supervisor's connection has
// ended: their last states, then the loss.
func (r *runner) linksEnded(m *machine) {
	if m.linksLost {
		return
	}
	select {
	case <-m.links.Done():
		r.updateLinks(m)
		r.lostLinks(m)
	default:
	}
}

func (r *runner) lostLinks(m *machine) {
	m.linksLost = true
	r.publishPorts(m)
	r.logf("warning: the container's links are no longer followed (the supervisor's connection ended): the ports' link states are as last seen")
}

// provisioningState is the state, for the status snapshot, of first-boot
// provisioning p as vm.json records it.
func provisioningState(p vmdir.Provisioning) string {
	switch {
	case p.Failure != "":
		return vmdir.ProvisioningFailed
	case p.OptedOut:
		return vmdir.ProvisioningOptedOut
	case p.Complete:
		return vmdir.ProvisioningComplete
	}
	return vmdir.ProvisioningPending
}

// resources returns the CPUs and memory of a run: the settings', each
// unset one defaulting to what base, the VM, records, or as the VM is
// prepared (base nil), to the model's.
func (r *runner) resources(spec model.Spec, base *vmdir.VM) (int, int, error) {
	if base != nil && base.LegacyBIOS() { // Legacy BIOS
		return r.legacyResources(base.Resources)
	}
	cpus, mem := spec.DefaultCPUs, spec.DefaultMemory
	if base != nil {
		cpus, mem = base.Resources.CPUs, base.Resources.MemoryMiB
	}
	if n := r.settings.CPUs; n != 0 {
		if n < spec.MinCPUs || n > spec.MaxCPUs {
			return 0, 0, fmt.Errorf("%s=%d is out of range: use %d-%d", config.EnvCPUs, n, spec.MinCPUs, spec.MaxCPUs)
		}
		cpus = n
	}
	if n := r.settings.MemoryMiB; n != 0 {
		if n < spec.MinMemory || n > spec.MaxMemory {
			return 0, 0, fmt.Errorf("%s=%d is out of range: use %d-%d (MiB)", config.EnvMemory, n, spec.MinMemory, spec.MaxMemory)
		}
		mem = n
	}
	return cpus, mem, nil
}

type action int

const (
	actionStop action = iota
	actionPoweroff
	actionReboot
	actionStopSetup
	actionRetrySetup
)

// disposition is what a boot's cleanup does with the boot attempt, as the
// boot ended. Whatever it is, a host stop (ctx cancelled) leaves the
// attempt for the next start to recover; the cleanup otherwise settles it
// once it has done this.
type disposition int

const (
	// notStarted: the guest never ran; the attempt is restored.
	notStarted disposition = iota
	// abandoned: the guest may have run, and the boot ended without its
	// doing, as when ogvm stopped QEMU: the attempt is undone (Unwind).
	abandoned
	// retryFirst: the guest restarted before the VM's first boot finished:
	// undone, the slot keeps its trial.
	retryFirst
	// ended: the guest restarted or powered off by itself. The attempt
	// stays as the guest left it, except for UndoEarlyRestart.
	ended
)

// boot runs one QEMU launch of the guest.
func (r *runner) boot(ctx context.Context, m *machine, n int) (result action, slot string, err error) {
	// The supervisor's connection may have ended since the last boot.
	r.linksEnded(m)
	// A stop cuts the boot's preparation short, but not its write to the
	// disk; a recorded attempt is undone at the next start.
	// The TPM state may have gone since the last boot.
	if err := checkTPM(r.dir, m.vm); err != nil {
		return 0, "", err
	}
	sel, err := disk.Prepare(ctx, m.disk, m.rundir, m.cert, m.spec.Console, m.tools)
	if err != nil {
		return 0, "", err
	}
	m.retried = false
	if m.vm.NeverBooted && sel.Booted() {
		if err := r.booted(m); err != nil {
			return 0, "", err
		}
	}
	// A reboot before the VM's first boot finished gives the slot its trial
	// back (as Unwind does, if the firmware did not mark it).
	neverBooted := m.vm.NeverBooted
	setUp := !m.vm.AwaitingLogin && m.vm.Provisioning.Complete
	stamp := time.Now().UTC().Format("20060102T150405.000000Z")
	logs := filepath.Join(r.dir, vmdir.LogsDir)
	defer pruneLogs(logs, 10)

	// The cleanup runs in this order: stop QEMU and swtpm; let the broker
	// read the console to its end; then dispose of
	// the boot attempt as the boot ended (on a host stop, at the next
	// start).
	var (
		children     []*qemu.Child
		serialLog    *logFile
		processes    *processLog
		guestConsole net.Conn
		attached     <-chan struct{}
		started      <-chan struct{}
		setupResult  <-chan provision.Result
		setupTimeout string
		disp         disposition
	)
	defer func() {
		qemu.Stop(children, func(msg string) { r.logf("%s", msg) })
		if disp != notStarted {
			// Between boots, or before the run's end.
			r.publish(func(s *vmdir.Status) { s.State, s.Login, s.Paused = vmdir.StateStarting, "", "" })
		}
		// Within the container runtime's grace period, after QEMU's stop.
		if processes != nil && !processes.Close(500*time.Millisecond) {
			r.logf("warning: this boot's QEMU log %s may be incomplete: writing it did not finish", processes.path)
		}
		if m.serialPorts != nil {
			m.serialPorts.Detach()
		}
		r.clearCarrier(m)
		if guestConsole != nil {
			select {
			case <-attached:
			case <-time.After(2 * time.Second):
			}
			guestConsole.Close()
			<-attached
		}
		// A final message can arrive after QMP closed. Only retry on a
		// fresh disk if the stick went in and no result came back.
		select {
		case res := <-setupResult:
			err = errors.Join(err, r.setupReply(m, started, res))
		default:
			if setupTimeout != "" {
				err = errors.Join(err, r.finishSetup(m, false, setupTimeout))
			} else if result == actionReboot && setupResult != nil {
				result = actionRetrySetup
			}
		}
		if m.making || !m.vm.Provisioning.Pending() {
			m.broker.Release()
		}
		var kept bool
		var undo error
		// The TPM state went while the guest ran: the disk is left as it
		// is, with the attempt record, to recover once the state is back;
		// the next boot, or start, refuses to run without it.
		var tpmGone error
		if ctx.Err() == nil {
			tpmGone = checkTPM(r.dir, m.vm)
		}
		switch {
		case ctx.Err() != nil:
			// A host stop must finish within the container runtime's
			// grace period: the attempt record stays, and the next start
			// undoes the attempt (disk.Recover).
		case tpmGone != nil:
			err = errors.Join(err, tpmGone)
		case disp == notStarted:
			undo = sel.Restore(ctx, m.disk, m.rundir, m.tools)
		case disp == abandoned || disp == retryFirst:
			var recovery disk.Recovery
			if recovery, undo = sel.Unwind(ctx, m.disk, m.rundir, m.tools); recovery == disk.TrialEnded {
				r.logTrialEnded("this run", sel.Slot)
			}
			m.retried = disp == retryFirst && recovery == disk.Undone && sel.Again()
		case disp == ended && setUp && m.wrote == diskUnwritten && !m.output.spoke():
			// Only a guest reset gets a disk stamp comparison, and only
			// now has the console drained. Any error leaves the record
			// for Recover, even if the boot partition could not be read.
			var recovery disk.Recovery
			recovery, undo = sel.UndoEarlyRestart(ctx, m.disk, m.rundir, m.vm.Firmware.Version, m.tools)
			kept = recovery == disk.Undone
		}
		if undo == nil && ctx.Err() == nil && tpmGone == nil {
			undo = disk.Settled(m.rundir)
		}
		if undo != nil {
			err = errors.Join(err, fmt.Errorf("undoing the boot attempt: %w", undo))
		} else if kept {
			// The restored BOOTED mark is not a successful boot. Stop
			// before the reboot loop can take it for one.
			err = m.quietRestartError(sel.Slot, logs, sel.Other.Name)
		}
		if serialLog != nil {
			_ = serialLog.Close()
		}
	}()
	stop := func() (action, string, error) {
		r.logf("stopping: QEMU and the software TPM")
		return actionStop, sel.Slot, nil
	}
	// fail ends the boot with err, or as a stop if one cut it short.
	fail := func(err error) (action, string, error) {
		if ctx.Err() != nil {
			return stop()
		}
		return 0, "", err
	}
	if ctx.Err() != nil {
		return stop()
	}
	for _, name := range []string{qemu.QMPSocket, qemu.SerialSocket, qemu.TPMSocket} {
		if err := os.Remove(filepath.Join(m.rundir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, "", err
		}
	}
	machine := qemu.Machine{Name: "ogvm-" + m.vm.ID, Model: m.model, CPUs: m.cpus, MemoryMiB: m.mem, Disk: m.disk, RunDir: m.rundir, USB: m.usb,
		Kernel: sel.Kernel, Append: sel.Options, Serial: m.vm.Serial(), SerialSockets: m.serialPorts != nil}
	setupID := ""
	if m.vm.Provisioning.Pending() {
		setupID = m.vm.ID
		machine.Setup = filepath.Join(m.rundir, setupDir, stick)
	}
	for i := range m.model.Ports {
		machine.MACs = append(machine.MACs, m.vm.MAC(i))
	}
	version := sel.Version
	if version == "" {
		version = "unknown"
	}
	booting := fmt.Sprintf("booting %s (firmware %s)", sel.Slot, version)
	var kernel bootKernel
	switch m.model.Platform {
	case model.OM2200:
		machine.BIOS, machine.VPD = m.bios, filepath.Join(m.rundir, "vpd.bin")
		if err := fsutil.WriteAtomic(machine.VPD, qemu.VPD([]byte(m.vm.Firmware.SignerCertificate)), 0o600); err != nil {
			return 0, "", err
		}
		if m.eth0(neverBooted || sel.New, sel.Version) {
			// The firmware's own udev rules name the ports. Without
			// net.ifnames=0, udev would name this card after its slot.
			machine.SpareMAC = m.vm.MAC(spareMAC)
			machine.Append += " net.ifnames=0"
			r.logf("a temporary network card, eth0, shortens the first boot of firmware %s; later boots are without it", sel.Version)
		}
		clock, err := fastClock(sel.Version)
		if err != nil {
			r.logf("warning: the Opengear's kernel chooses its clock by itself, and is slow if it takes the HPET: %v", err)
		}
		machine.Append += clock
	case model.CM8100:
		if machine.Kernel, machine.Initrd, kernel, err = r.stageKernel(m, sel.Kernel); err != nil {
			// As after an upgrade to a firmware with a new kernel.
			return 0, "", fmt.Errorf("booting %s (firmware %s): %w", sel.Slot, version, err)
		}
		machine.DeviceTree, machine.UplinkMAC = m.deviceTree, m.vm.MAC(uplinkMAC)
		booting = fmt.Sprintf("booting %s (firmware %s, kernel %s)", sel.Slot, version, kernel.Release)
	}
	if m.spec.KernelOptions != "" {
		machine.Append += " " + m.spec.KernelOptions
	}
	if processes, err = startProcessLog(filepath.Join(logs, stamp+"-qemu.log"), maxProcessLog,
		func(err error) { r.logf("warning: %v; this boot's QEMU log is incomplete", err) }); err != nil {
		return 0, "", err
	}
	m.output, m.wrote = &bootOutput{}, diskUnknown

	launch := func(graceful bool, name string, args ...string) (*qemu.Child, error) {
		cmd := exec.Command(name, args...)
		cmd.Stdout, cmd.Stderr = processes.w, processes.w
		cmd.Env = append(os.Environ(), "TMPDIR="+m.rundir)
		inherit := []*os.File{m.lock}
		if r.golden != nil {
			inherit = append(inherit, r.golden)
		}
		c, err := qemu.Start(cmd, graceful, inherit...)
		if err == nil {
			children = append(children, c)
		}
		return c, err
	}
	tpm, err := launch(false, "swtpm", "socket", "--tpm2", "--tpmstate", "dir="+filepath.Join(r.dir, vmdir.TPMDir),
		"--ctrl", "type=unixio,path="+filepath.Join(m.rundir, qemu.TPMSocket), "--flags", "not-need-init")
	if err != nil {
		return 0, "", err
	}
	if err := awaitSocket(ctx, filepath.Join(m.rundir, qemu.TPMSocket), tpm); err != nil {
		return fail(fmt.Errorf("swtpm: %w", err))
	}
	name := machine.Name
	// The TAPs as they are now.
	r.updateLinks(m)
	machine.Backends = m.backends()
	args, err := machine.Args()
	if err != nil {
		return 0, "", err
	}
	vm, err := launch(true, m.qemu.Bin(m.spec.Emulator), args...)
	if err != nil {
		return 0, "", err
	}
	// notUp ends the boot as QEMU did not start.
	notUp := func(err error) (action, string, error) {
		if machine.SpareMAC != "" {
			err = eth0Error{err}
		}
		return fail(err)
	}
	if err := awaitSocket(ctx, filepath.Join(m.rundir, qemu.QMPSocket), vm); err != nil {
		return notUp(fmt.Errorf("QEMU: %w (see %s)", err, processes.path))
	}
	q, err := openQMP(ctx, filepath.Join(m.rundir, qemu.QMPSocket), name)
	if err != nil {
		return notUp(err)
	}
	defer q.Close()
	m.withoutEth0 = false
	// QEMU has connected to the TPM, which made its state as it started;
	// the guest has not run yet.
	if !m.vm.TPMInitialized {
		if err := tpmInitialized(r.dir, m.vm); err != nil {
			return 0, "", err
		}
	}
	if err := r.recordAssets(m, kernel); err != nil {
		return 0, "", err
	}
	// A serial log is evidence that the TPM made its state (launched), so
	// it starts only now, before the guest runs.
	if serialLog, err = newLogFile(filepath.Join(logs, stamp+"-serial.log"), maxSerialLog, ""); err != nil {
		return 0, "", err
	}
	firstLogin := m.vm.AwaitingLogin || setupID != ""
	watch := provision.Observe(setupID, m.making || firstLogin)
	consoleLog := &watchedLog{watch: io.MultiWriter(m.output, watch), log: serialLog,
		failed: func(err error) { r.logf("warning: %v; this boot's serial log is incomplete", err) }}
	// QMP calls give way to a stop.
	call := func(command string, arguments any) (json.RawMessage, error) {
		type reply struct {
			result json.RawMessage
			err    error
		}
		replies := make(chan reply, 1)
		go func() {
			result, err := q.Call(command, arguments)
			replies <- reply{result, err}
		}()
		select {
		case r := <-replies:
			return r.result, r.err
		case <-ctx.Done():
			// A reply that came too is what happened, as when QEMU
			// refused to start the guest.
			select {
			case r := <-replies:
				return r.result, r.err
			default:
				return nil, ctx.Err()
			}
		}
	}
	if m.spec.KVM() {
		result, err := call("query-kvm", nil)
		if ctx.Err() != nil {
			return stop()
		}
		if err != nil {
			return 0, "", err
		}
		var kvm struct {
			Enabled bool `json:"enabled"`
		}
		if json.Unmarshal(result, &kvm) != nil || !kvm.Enabled {
			return 0, "", errors.New("QEMU did not enable KVM")
		}
	}
	// A guest reboot ends QEMU, so the next boot reselects the slot.
	if _, err := call("set-action", map[string]string{"reboot": "shutdown", "shutdown": "poweroff", "panic": "exit-failure"}); err != nil {
		return fail(err)
	}
	m.hold = m.carrierHold()
	r.updateLinks(m)
	if err := r.setCarrier(m, call); err != nil {
		return fail(err)
	}
	// The broker reads the console from before the guest starts.
	if guestConsole, err = net.DialTimeout("unix", filepath.Join(m.rundir, qemu.SerialSocket), 3*time.Second); err != nil {
		return 0, "", fmt.Errorf("connecting to the console: %w", err)
	}
	// Cabled serial ports connect before the guest starts; QEMU asserts
	// their carrier as it accepts the connections.
	if m.serialPorts != nil {
		m.serialPorts.Attach(m.rundir)
	}
	attached = m.broker.Attach(guestConsole, consoleLog, m.making || setupID != "")
	if ctx.Err() != nil {
		return stop()
	}
	// Record a fall back before the guest can mark its slot booted:
	// after that, the disk no longer says that the slot was new.
	if sel.FallbackToNew && !m.vm.FallbackToNew {
		m.vm.FallbackToNew = true
		if err := m.vm.Save(r.dir); err != nil {
			return 0, "", fmt.Errorf("recording the fall back to %s: %w", sel.Slot, err)
		}
		r.publish(func(s *vmdir.Status) { s.FallbackToNew = m.vm.FallbackToNew })
	}
	// From here on the guest may run: should the runner die, the next one
	// unwinds the attempt rather than restoring the environment over
	// whatever the guest did.
	if err := sel.Started(m.rundir); err != nil {
		return 0, "", err
	}
	// The disk as the guest finds it, to tell whether it writes to it.
	before, stampErr := stampDisk(m.disk)
	if stampErr != nil {
		r.logf("warning: %v", stampErr)
	}
	// A stop that came meanwhile finds the guest not yet run: the next
	// start restores the environment, rather than taking a new slot's
	// trial as failed (disk.Recover).
	if ctx.Err() != nil {
		if err := sel.NotStarted(m.rundir); err != nil {
			return 0, "", err
		}
		return stop()
	}
	began := time.Now()
	if _, err := call("cont", nil); err != nil {
		var refused *qemu.Error
		if !errors.As(err, &refused) {
			// Without a reply, the guest may have run.
			disp = abandoned
		} else if notStarted := sel.NotStarted(m.rundir); notStarted != nil {
			// The guest never ran; a record of it as started would
			// take a new slot's trial as failed.
			return 0, "", errors.Join(err, notStarted)
		}
		return fail(err)
	}
	// The guest runs: unless it ends the boot itself, the cleanup stops
	// QEMU and undoes the attempt.
	disp = abandoned
	other := &vmdir.SlotStatus{Name: sel.Other.Name, FirmwareVersion: sel.Other.Version, State: sel.Other.State.Describe()}
	r.publish(func(s *vmdir.Status) {
		s.State, s.Boots, s.Slot, s.FirmwareVersion, s.Error = vmdir.StateRunning, n, sel.Slot, sel.Version, ""
		s.BootNote, s.OtherSlot = sel.Note, other
		if setupID != "" {
			s.ProvisioningState = vmdir.ProvisioningInProgress
			if m.vm.Provisioning.Settings() {
				s.Provisioning = "waiting for USB setup"
			}
		}
	})
	note := ""
	if sel.Note != "" {
		note = ": " + sel.Note
	}
	r.logf("%s%s; serial log %s", booting, note, serialLog.path)

	reason := ""
	var linksChanged, linksDone <-chan struct{}
	if !m.linksLost {
		linksChanged, linksDone = m.links.Changed(), m.links.Done()
	}
	// carrier sets the ports' carrier, and reports whether it did. Its
	// error, but for a stop, is QMP's refusal: QMP closing (as when the
	// guest resets) or stuck is ended, its end handled below either way.
	carrier := func() (bool, error) {
		err := r.setCarrier(m, call)
		var refused *qemu.Error
		if err != nil && ctx.Err() == nil && !errors.As(err, &refused) {
			endQMP(ctx, q)
			return false, nil
		}
		return err == nil, err
	}
	follow := func() error {
		if !r.updateLinks(m) {
			return nil
		}
		_, err := carrier()
		return err
	}
	tpmDone := tpm.Done()
	// tpmGone fires if the TPM exited and QEMU, which stops it as it shuts
	// down, does not report a shutdown in time.
	var tpmGone <-chan time.Time
	// pressPower asks the guest to power off: the firmware's logind does
	// that on the ACPI power button and on a keyboard's power key. An OM2200
	// gets both: OM22xx 25.11.9 reacts to the button, but 26.11.1 does not.
	// A CM8100 has no keyboard.
	pressPower := func() error {
		_, err := call("system_powerdown", nil)
		if err == nil && m.model.Platform == model.OM2200 {
			// This fails if the button was enough, and QEMU is gone.
			_, _ = call("send-key", map[string]any{"keys": []map[string]string{{"type": "qcode", "data": "power"}}})
		}
		return err
	}
	// Asked to power off (m.poweringOff), the golden image being made must
	// do so by powerOffBy, when poweredOff fires. Its power button is
	// pressed again every goldenPress meanwhile: a polled button (CM8100)
	// can miss a press.
	var powerOffBy time.Time
	var poweredOff <-chan time.Time
	var press *time.Ticker
	defer func() {
		if press != nil {
			press.Stop()
		}
	}()
	var pressAgain <-chan time.Time
	var consoleLost <-chan time.Time
	// While the disk that holds the VM is full, QEMU pauses the guest:
	// what waits for the guest below is held, and spaceFree fires to
	// check whether there is space again. stoppedAt is when QEMU last
	// reported that it paused the guest. unsureShown is set while the
	// status says that QEMU has not yet said why.
	var pause pauses
	var spaceFree <-chan time.Time
	var stoppedAt, lastCont time.Time
	spaceUnknown, unsureShown := false, false
	prompt := watch.Prompt
	limit := setupLimit
	if !m.spec.KVM() {
		limit = 45 * time.Minute
	}
	var deadline, slowUSB <-chan time.Time
	var observing <-chan struct{}
	if m.making {
		deadline = pause.after(limit)
	} else if firstLogin {
		deadline = pause.after(promptWarning)
	}
	if m.making || setupID != "" {
		observing = attached
	}
	if setupID != "" {
		r.logf("first boot: waiting for the Opengear's login prompt before plugging in the setup stick")
	}
	// A disabled console must not lock people out on later boots.
	canLogin := !m.making && !firstLogin
	var usbBy <-chan time.Time
	if m.usb != "" && canLogin {
		usbBy = pause.after(promptWarning)
	}
	pendingUSB, noPrompt := m.usb != "", false
	var access *vmdir.Access
	ready := false
	// settle asks QEMU, after it reported a pause or a resumption, whether
	// it has paused the guest for space, and begins or ends that pause. If
	// QEMU does not answer, nothing begins or ends: what waits for the
	// guest stays held, and the next space check asks again. A pause ends
	// when QEMU says that the guest runs: until then, QEMU may still be
	// repeating the writes, with the guest not yet running.
	settle := func() {
		paused, err := pausedForSpace(call)
		pause.unsure = err != nil
		switch {
		case err != nil:
			if spaceFree == nil {
				spaceFree = time.After(spaceCheck)
			}
			if !pause.active() && !unsureShown {
				unsureShown = true
				text := fmt.Sprintf("since %s: QEMU does not answer, so ogvm cannot tell whether the Opengear is paused", stoppedAt.UTC().Format(time.RFC3339))
				r.publish(func(s *vmdir.Status) { s.Paused = text })
			}
		case paused && !pause.active():
			unsureShown = false
			pause.begin(stoppedAt)
			if spaceFree == nil {
				spaceFree = time.After(spaceCheck)
			}
			r.logf("the disk that holds %s is full, so QEMU has paused the Opengear and kept the writes to its disk that failed. "+
				"Once 1 GiB is free there, ogvm lets the Opengear go on, trying at most once a minute, and QEMU repeats those writes", r.dir)
			text := fmt.Sprintf("since %s: the disk that holds %s is full; ogvm lets the Opengear go on once 1 GiB is free there",
				pause.since.UTC().Format(time.RFC3339), r.dir)
			r.publish(func(s *vmdir.Status) { s.Paused = text })
		case !paused && pause.active():
			d := pause.end(time.Now())
			spaceFree = nil
			deadline, slowUSB, usbBy, poweredOff = pause.postpone(deadline, d), pause.postpone(slowUSB, d), pause.postpone(usbBy, d), pause.postpone(poweredOff, d)
			if !powerOffBy.IsZero() {
				powerOffBy = powerOffBy.Add(d)
			}
			r.logf("%s", resumed(r.dir, m.spec.KVM(), d))
			r.publish(func(s *vmdir.Status) { s.Paused = "" })
		case !paused:
			spaceFree = nil
			if unsureShown {
				unsureShown = false
				r.publish(func(s *vmdir.Status) { s.Paused = "" })
			}
		}
	}
	// onEvent handles an event from QEMU.
	onEvent := func(e qemu.Message) {
		switch e.Event {
		case "SHUTDOWN":
			reason, _ = e.Data["reason"].(string)
		case "STOP":
			stoppedAt = time.Now()
			if !pause.active() {
				settle()
			}
		case "RESUME":
			// If the writes that QEMU repeats fail again, it pauses the
			// guest again before it runs: the pause goes on. A RESUME
			// while the guest runs, as when it starts, says nothing new.
			if pause.active() || pause.unsure {
				settle()
			}
		}
	}
	for {
		// The Opengear gets only one stick at a time. It is safe to plug
		// in a data-only stick once the setup stick has been removed.
		if pendingUSB && canLogin && (prompt == nil || noPrompt) {
			pendingUSB, usbBy = false, nil
			device := map[string]string{"driver": "usb-storage", "id": "ogvm-usb", "bus": "usb.0", "drive": "stick", "serial": "ogvm-usb"}
			if _, err := call("device_add", device); err != nil {
				var refused *qemu.Error
				if !errors.As(err, &refused) {
					endQMP(ctx, q)
					continue
				}
				r.logf("warning: could not plug in the USB stick from /usb: %v", err)
			} else if r.usb.Manifest {
				r.logf("plugged in the USB stick from /usb; the Opengear decides whether to run your script, and ogvm does not wait for it")
			} else {
				r.logf("plugged in the USB stick from /usb")
			}
		}
		if access == nil && canLogin && m.vm.Provisioning.Complete {
			access = m.access()
			access.USBManifest = r.usb != nil && r.usb.Manifest
			if access.Via != "" {
				stop := r.serveAccess(ctx, access, prompt != nil, call)
				defer stop()
			}
		}
		if !ready && canLogin && prompt == nil {
			ready = true
			login := "console only: sign in as root (setup failed; the password may have changed)"
			if access != nil {
				login = access.Login()
			} else {
				// After a failure the console is the only way in. It may
				// have closed while we were unplugging the stick.
				select {
				case <-attached:
					continue
				default:
					observing = attached
				}
			}
			r.publish(func(s *vmdir.Status) { s.Login = login })
			if access == nil {
				r.logf("%s", login)
			} else if access.Via == "" || !firstLogin {
				r.logf("the Opengear is ready: %s", login)
			}
		}
		// QEMU's events come first: a pause that it reported holds what
		// waits for the guest, which may have arrived at the same time.
		select {
		case e := <-q.Events:
			onEvent(e)
			continue
		default:
		}
		// linkErr: setting the carrier failed, which ends the boot.
		var linkErr error
		select {
		case <-hold(&pause, started):
			started, slowUSB = nil, nil
			deadline = pause.after(limit)
			r.logf(setupStarted)
			if m.vm.Provisioning.Settings() {
				r.publish(func(s *vmdir.Status) { s.Provisioning = "running USB setup" })
			}
		case res := <-hold(&pause, setupResult):
			setupResult, deadline, slowUSB = nil, nil, nil
			observing, consoleLost = nil, nil
			// The guest may reset before QEMU replies to device_del.
			if err := r.setupReply(m, started, res); err != nil {
				return 0, "", err
			}
			started = nil
			if err := unplugSetup(call); err != nil {
				var refused *qemu.Error
				if !errors.As(err, &refused) {
					endQMP(ctx, q)
					continue
				}
				return fail(fmt.Errorf("unplugging the setup stick: %w", err))
			}
			m.broker.Release()
			if res.Failure != "" {
				canLogin = true
				continue
			}
			if m.hold != "" {
				held := m.hold
				m.hold = ""
				if set, err := carrier(); !set {
					if err != nil {
						return fail(err)
					}
					continue
				}
				if slices.ContainsFunc(m.ports, func(p port) bool { return p.name == held && p.carrier }) {
					r.logf("%s: the link has carrier", held)
				}
			}
			canLogin = true
		case <-hold(&pause, usbBy):
			r.logf("no console login prompt on this boot; plugging in the USB stick from /usb anyway")
			noPrompt = true
		case <-hold(&pause, prompt):
			prompt, deadline = nil, nil
			if m.vm.AwaitingLogin {
				m.vm.AwaitingLogin = false
				if err := m.vm.Save(r.dir); err != nil {
					return 0, "", fmt.Errorf("recording the first login prompt: %w", err)
				}
				// The next start removes it otherwise.
				if err := os.RemoveAll(filepath.Join(m.rundir, setupDir)); err != nil {
					r.logf("warning: removing the fresh disk kept for the first boot: %v", err)
				}
				canLogin = true
			}
			if m.vm.Provisioning.Pending() {
				// A stick present at power-on can stall early disk
				// discovery. The console is still held at this prompt.
				if _, err := call("device_add", setupUSB); err != nil {
					var refused *qemu.Error
					if !errors.As(err, &refused) {
						// Without a reply the stick may already be in.
						started, setupResult = watch.Started, watch.Result
						endQMP(ctx, q)
						continue
					}
					observing, consoleLost = nil, nil
					if err := r.finishSetup(m, false, "could not plug in the setup stick: "+err.Error()+"; create a new VM"); err != nil {
						return fail(err)
					}
					m.broker.Release()
					canLogin = true
					continue
				}
				r.logf("first boot: plugged in the setup stick; waiting for the Opengear to run its script")
				started, setupResult = watch.Started, watch.Result
				slowUSB, deadline = pause.after(stickWarning), pause.after(stickTimeout)
				continue
			}
			if !m.making {
				continue
			}
			observing = nil
			r.logf("golden image: the first boot reached its login prompt; powering it off")
			if err := pressPower(); err != nil {
				if ctx.Err() != nil {
					return stop()
				}
				return 0, "", fmt.Errorf("making the golden image: powering it off: %w", err)
			}
			m.poweringOff = true
			wait := goldenPowerOff
			if !m.spec.KVM() {
				wait = goldenPowerOffEmulated
			}
			powerOffBy, poweredOff = time.Now().Add(wait), pause.after(wait)
			press = time.NewTicker(goldenPress)
			pressAgain = press.C
		case <-observing:
			observing = nil
			if m.vm.Provisioning.Failure != "" {
				r.publish(func(s *vmdir.Status) { s.Login = "" })
				continue
			}
			// Usually QEMU is exiting too. Allow its shutdown to arrive.
			consoleLost = time.After(time.Minute)
		case <-consoleLost:
			if m.making {
				return 0, "", errors.New("making the golden image: the console closed, but QEMU kept running")
			}
			setupTimeout = "the console closed before the Opengear reported the USB setup result; create a new VM"
			return actionStopSetup, sel.Slot, nil
		case <-hold(&pause, slowUSB):
			slowUSB = nil
			if !missedStick(m.vm.Firmware.Version, started) {
				r.logf("first boot: still waiting for the Opengear to run the USB setup script; on a busy host it can take several minutes. See %s", serialLog.path)
				continue
			}
			r.logf("first boot: the Opengear has not run the USB setup script: firmware %s can miss the stick while it is busy; plugging it in again", m.vm.Firmware.Version)
			err := unplugSetup(call)
			if err == nil {
				_, err = call("device_add", setupUSB)
			}
			var refused *qemu.Error
			if errors.As(err, &refused) {
				r.logf("warning: could not plug in the setup stick again: %v", err)
			} else if err != nil {
				endQMP(ctx, q)
				continue
			}
			slowUSB = pause.after(stickWarning)
		case <-hold(&pause, deadline):
			if m.making {
				return 0, "", fmt.Errorf("making the golden image: timed out waiting for the login prompt; see the serial log %s", serialLog.path)
			}
			if prompt != nil {
				r.logf("still waiting for the Opengear's login prompt; check the console or %s. If the boot has stalled, restart the container with CPU to spare", serialLog.path)
				deadline = nil
				continue
			}
			message := "the Opengear did not run the USB setup script after the stick was plugged in"
			if started == nil {
				message = "the USB setup script started but did not report its result"
			}
			// Unplugging alone doesn't stop a script the guest has
			// already started. Stop it before releasing the console.
			setupTimeout = message + "; create a new VM with CPU to spare"
			return actionStopSetup, sel.Slot, nil
		case <-hold(&pause, pressAgain):
			// The guest may be shutting down already: QEMU may be gone.
			_ = pressPower()
		case <-hold(&pause, poweredOff):
			select {
			case <-q.Done():
				// It shut down in time, at the last moment: handled below.
				poweredOff = nil
				continue
			default:
			}
			return 0, "", errors.New("making the golden image: the guest did not power off")
		case <-ctx.Done():
			return stop()
		case e := <-q.Events:
			onEvent(e)
		case <-spaceFree:
			spaceFree = time.After(spaceCheck)
			if pause.unsure {
				settle()
			}
			if !pause.active() || pause.unsure {
				continue
			}
			free, err := freeSpace(m.disk)
			if err != nil && !spaceUnknown {
				spaceUnknown = true
				r.logf("warning: cannot check the space on the disk that holds %s (%v), so ogvm tries once a minute to let the Opengear go on", r.dir, err)
			}
			space := err == nil && free >= resumeSpace
			if err != nil {
				// The first try, a minute after the pause began.
				space = time.Since(pause.since) >= contAgain
			}
			if !space || time.Since(lastCont) < contAgain {
				continue
			}
			lastCont = time.Now()
			// At QEMU's RESUME, settle ends the pause once QEMU says that
			// the guest runs.
			if _, err := call("cont", nil); err != nil {
				var refused *qemu.Error
				if errors.As(err, &refused) {
					r.logf("warning: QEMU did not let the Opengear go on: %v", err)
				}
			}
		case <-hold(&pause, linksDone):
			// The links are no longer followed, for the rest of the run: as
			// when the supervisor is gone. Their last states are taken
			// first.
			linksChanged, linksDone = nil, nil
			if ctx.Err() == nil {
				linkErr = follow()
				r.lostLinks(m)
			}
		case <-hold(&pause, linksChanged):
			linkErr = follow()
		case <-tpmDone:
			tpmDone = nil
			if reason == "" && !vm.Exited() {
				tpmGone = time.After(2 * time.Second)
			}
		case <-tpmGone:
			if reason == "" && !vm.Exited() {
				return 0, "", errors.New("the software TPM exited while the guest was running")
			}
		case <-q.Done():
			// When QEMU ended, whatever the wait to handle it.
			exited := q.Ended()
			m.ran = pause.ran(began, exited)
			if pause.active() && !powerOffBy.IsZero() {
				// The guest went on and powered off before ogvm heard
				// that it went on. Its pause, which lasted until QEMU
				// ended at the most, postpones its time to power off.
				powerOffBy = powerOffBy.Add(exited.Sub(pause.since))
			}
			for len(q.Events) > 0 {
				if e := <-q.Events; e.Event == "SHUTDOWN" {
					reason, _ = e.Data["reason"].(string)
				}
			}
			select {
			case <-vm.Done():
			case <-ctx.Done():
				return stop()
			case <-time.After(10 * time.Second):
				return 0, "", errors.New("QMP closed while QEMU kept running")
			}
			switch {
			case ctx.Err() != nil:
				return stop()
			case m.making && reason == "guest-shutdown" && !m.poweringOff:
				disp = ended
				return 0, "", errors.New("making the golden image: the guest powered off before its first login prompt")
			case m.making && reason == "guest-reset":
				// A golden image is what one first boot left.
				disp = ended
				return 0, "", fmt.Errorf("making the golden image: the guest restarted during its first boot (see the serial log in %s)%s",
					filepath.Join(r.dir, vmdir.LogsDir), m.slowFirstBoot())
			case m.making && reason == "guest-shutdown" && vm.Err() == nil && exited.After(powerOffBy):
				disp = ended
				return 0, "", errors.New("making the golden image: the guest did not power off in time")
			case m.making && reason == "guest-shutdown" && vm.Err() == nil:
				// QEMU stops the software TPM as it shuts down: its state
				// is what the golden image keeps, so it must have exited
				// cleanly.
				select {
				case <-tpm.Done():
					if err := tpm.Err(); err != nil {
						return 0, "", fmt.Errorf("making the golden image: the software TPM did not stop cleanly with the guest (%v); see %s", err, processes.path)
					}
				case <-ctx.Done():
					return stop()
				case <-time.After(10 * time.Second):
					return 0, "", fmt.Errorf("making the golden image: the software TPM did not stop with the guest; see %s", processes.path)
				}
				disp = ended
				return actionPoweroff, sel.Slot, nil
			case reason == "guest-shutdown" && vm.Err() == nil:
				disp = ended
				return actionPoweroff, sel.Slot, nil
			case reason == "guest-reset" && vm.Err() == nil:
				if stampErr == nil {
					after, err := stampDisk(m.disk)
					switch {
					case err != nil:
						r.logf("warning: %v", err)
					case after.changedFrom(before):
						m.wrote = diskWritten
					default:
						m.wrote = diskUnwritten
					}
				}
				disp = ended
				if neverBooted {
					disp = retryFirst
				}
				return actionReboot, sel.Slot, nil
			}
			// Not the guest's doing: abandoned.
			return 0, "", fmt.Errorf("QEMU exited unexpectedly (reason %q, %v); see %s", reason, vm.Err(), processes.path)
		}
		if linkErr != nil {
			return fail(linkErr)
		}
	}
}

// endQMP ends q after a call failed: one closing is read to its end, with
// the SHUTDOWN event of a QEMU that has just exited; one stuck, or any
// once ctx ends, is closed.
func endQMP(ctx context.Context, q *qemu.QMP) {
	select {
	case <-q.Done():
	case <-ctx.Done():
		q.Close()
	case <-time.After(5 * time.Second):
		q.Close()
	}
}

// logTrialEnded reports that what (as in "the previous run") stopped
// during slot's trial, which is left to fail (disk.TrialEnded).
func (r *runner) logTrialEnded(what, slot string) {
	r.logf("%s stopped during %s's first boot since it was installed, before the firmware marked it booted: "+
		"as after a power cut on hardware, the firmware falls back to the other slot; upgrade again to retry", what, slot)
}

// watchedLog passes console output to a watcher and to the serial log. The
// watcher sees all of it: a failed log write is reported once, and the log
// is then left alone, but the writer never fails.
type watchedLog struct {
	watch  io.Writer
	log    io.Writer
	failed func(error)
	broken bool
}

func (w *watchedLog) Write(p []byte) (int, error) {
	_, _ = w.watch.Write(p)
	if !w.broken {
		n, err := w.log.Write(p)
		if err == nil && n < len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			w.broken = true
			w.failed(fmt.Errorf("writing the serial log: %w", err))
		}
	}
	return len(p), nil
}

// bootOutput watches a boot's console output for anything but kernel
// messages and the kernel's restart notice: the guest userspace speaking.
// The firmware prints nothing else before its login prompt, and nothing at
// all when it restarts because it cannot unseal its disk keys.
type bootOutput struct {
	mu     sync.Mutex
	line   []byte
	spoken bool
	// skipping: the rest of an overlong kernel message is ignored.
	skipping bool
}

// kernelLine matches a kernel message, one of printk's own notices (such
// as "** replaying previous printk message **"), or the kernel's notice as
// it restarts or halts.
var kernelLine = regexp.MustCompile(`^(\[ *[0-9]+\.[0-9]+\]( |$)|\*\* [^*]+ \*\*$|reboot: |ACPI: PM: )`)

func (o *bootOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, b := range p {
		if o.spoken {
			break
		}
		if b != '\n' && b != '\r' {
			switch {
			case o.skipping:
			case len(o.line) < 256:
				o.line = append(o.line, b)
			default:
				// Judge an overlong line by its start.
				o.endLine()
				o.skipping = !o.spoken
			}
			continue
		}
		o.skipping = false
		o.endLine()
	}
	return len(p), nil
}

// endLine classifies the line read so far. o.mu is held.
func (o *bootOutput) endLine() {
	line := strings.TrimSpace(string(o.line))
	o.line = o.line[:0]
	if line != "" && !kernelLine.MatchString(line) {
		o.spoken = true
	}
}

// spoke reports whether the guest printed anything but kernel messages.
func (o *bootOutput) spoke() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.endLine()
	return o.spoken
}

// diskWrites is whether a boot's guest wrote to its disk.
type diskWrites int

const (
	diskUnknown diskWrites = iota
	diskUnwritten
	diskWritten
)

// diskStamp is what a write to a disk image changes, as its file system
// shows it.
type diskStamp struct {
	modified time.Time
	size     int64
}

func (s diskStamp) changedFrom(t diskStamp) bool {
	return !s.modified.Equal(t.modified) || s.size != t.size
}

// unsealFailure reports whether a quiet restart without the slot marked
// good, after which the guest had written as wrote says, looks like the
// firmware failing to unseal its disk keys. That restarts before it writes
// anything: past the keys, the firmware mounts its encrypted volumes
// read-write (on a first boot, it makes them). A quiet restart after
// writing is the firmware's own, such as a start timeout's forced reboot.
// Without evidence of a write, it is taken as a failure.
func unsealFailure(wrote diskWrites) bool { return wrote != diskWritten }

// booted records that the VM has booted: it no longer gets first-boot retries.
func (r *runner) booted(m *machine) error {
	next := *m.vm
	next.NeverBooted = false
	if err := next.Save(r.dir); err != nil {
		return err
	}
	*m.vm = next
	return nil
}

// recordAssets records in vm.json the QEMU build and, on a CM8100, the
// ogvm kernel k that boot the VM, where they are not those that last did.
func (r *runner) recordAssets(m *machine, k bootKernel) error {
	b, a := m.qemuBuild, m.vm.Assets
	qemuChanged := a.QEMU != b.ID || a.QEMUManifestSHA256 != b.ManifestSHA256
	was, known := a.Kernels[k.Release]
	kernelChanged := k.Release != "" && was != k.SHA256
	if !qemuChanged && !kernelChanged {
		return nil
	}
	next := *m.vm
	next.Assets.QEMU, next.Assets.QEMUManifestSHA256 = b.ID, b.ManifestSHA256
	if kernelChanged {
		next.Assets.Kernels = maps.Clone(next.Assets.Kernels)
		if next.Assets.Kernels == nil {
			next.Assets.Kernels = map[string]string{}
		}
		next.Assets.Kernels[k.Release] = k.SHA256
	}
	if err := next.Save(r.dir); err != nil {
		return err
	}
	*m.vm = next
	if qemuChanged {
		r.logf("running on this ogvm's QEMU build %s; the VM last used %s", b.ID, a.QEMU)
	}
	switch {
	case kernelChanged && known:
		r.logf("booting this ogvm's kernel %s for %s; the VM last booted %s for it", k.SHA256, k.Release, was)
	case kernelChanged:
		r.logf("the firmware's kernel is now %s: booting the ogvm kernel %s for it", k.Release, k.SHA256)
	}
	return nil
}

// tpmInitialized records in vm, in dir, that its TPM has made its state,
// which must be there: from now on, the VM does not run without it.
func tpmInitialized(dir string, vm *vmdir.VM) error {
	if err := tpmState(filepath.Join(dir, vmdir.TPMDir, vmdir.TPMStateFile)); err != nil {
		return fmt.Errorf("the software TPM started, but made no state: %w", err)
	}
	next := *vm
	next.TPMInitialized = true
	if err := next.Save(dir); err != nil {
		return err
	}
	*vm = next
	return nil
}

// quietRestartError explains a stop after a quiet restart. If ogvm undid
// the attempt, unused names the slot it did not fall back to.
func (m *machine) quietRestartError(slot, logs, unused string) error {
	what := fmt.Sprintf("the guest restarted without marking %s good, before printing anything but kernel messages", slot)
	stopped := "Stopped so as not to use up the other slot's trial too."
	next := "the next start boots the other slot if it is still good"
	if unused != "" {
		what = "the Opengear restarted before writing anything to its disk. Its firmware gave no reason"
		stopped = "Stopped to keep the VM's settings."
		next = fmt.Sprintf("the next start tries the same system (%s) again because the other one (%s) has never been set up", slot, unused)
	} else {
		if m.wrote == diskUnknown {
			what += " (ogvm could not tell whether it wrote to its disk)"
		} else {
			what += " or writing to its disk"
		}
		if m.startsOver() != "" {
			next = "the next start begins the first boot again on a fresh disk"
		}
	}
	return fmt.Errorf("%s; see the serial log in %s. "+
		"Likely causes: the firmware could not unseal its disk keys from the TPM, because %s not what it was when it sealed them; "+
		"or the firmware restarted itself early in its boot. %s "+
		"Check that the VM directory and its settings are as they were, then start it again: %s",
		what, logs, unsealCause(m.vm), stopped, next)
}

// unsealCause says what, changed, would keep the firmware of vm from
// unsealing its disk keys: what they are sealed against.
func unsealCause(vm *vmdir.VM) string {
	switch {
	case vm.LegacyBIOS(): // Legacy BIOS
		return "the VM's virtual hardware (such as its CPUs or memory) or its TPM state is"
	case vm.Platform == string(model.OM2200):
		// The normalized BIOS still measures the SKU and its own version.
		return "the VM's TPM state, or its model or BIOS, is"
	}
	return "the VM's TPM state is"
}

// stampDisk returns the disk image's stamp. Tests replace it.
var stampDisk = func(path string) (diskStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return diskStamp{}, fmt.Errorf("cannot tell whether the guest writes to its disk: %w", err)
	}
	return diskStamp{info.ModTime(), info.Size()}, nil
}

// awaitSocket waits for child to create the socket at path.
func awaitSocket(ctx context.Context, path string, child *qemu.Child) error {
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		select {
		case <-child.Done():
			return fmt.Errorf("exited before creating %s: %v", path, child.Err())
		case <-ctx.Done():
			return fmt.Errorf("stopped while starting: %w", ctx.Err())
		case <-deadline.C:
			return fmt.Errorf("%s did not appear", path)
		case <-tick.C:
		}
	}
}

// openQMP connects to QEMU's QMP socket, retrying while it is not yet
// listening: the socket file exists from bind(), before listen(). Its
// Events are the guest's shutdown, and its pauses and resumptions.
func openQMP(ctx context.Context, path, name string) (*qemu.QMP, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		q, err := qemu.OpenQMP(ctx, path, name, "SHUTDOWN", "STOP", "RESUME")
		if err == nil || !errors.Is(err, syscall.ECONNREFUSED) || time.Now().After(deadline) {
			return q, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// makeReachable creates the directories from dir down to path, which is
// inside it, each new one at mode 0755 whatever the umask; existing ones
// keep their mode.
func makeReachable(dir, path string) error {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return err
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "." {
			continue
		}
		dir = filepath.Join(dir, part)
		if err := os.Mkdir(dir, 0o755); errors.Is(err, os.ErrExist) {
			if info, err := os.Stat(dir); err != nil {
				return err
			} else if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
			continue
		} else if err != nil {
			return err
		}
		if err := os.Chmod(dir, 0o755); err != nil {
			return err
		}
	}
	return nil
}

// bootLog matches the name of a boot's log; its first group is the boot's
// time stamp.
var bootLog = regexp.MustCompile(`^([0-9]{8}T[0-9]{6}\.[0-9]{6}Z)-(?:qemu|serial)\.log(?:\.1)?$`)

// pruneLogs keeps the logs of the newest keep boots. A boot's logs are
// named after its start time: STAMP-qemu.log and STAMP-serial.log, each
// with a NAME.1 once it has been rotated.
func pruneLogs(dir string, keep int) {
	// Only ogvm's own logs are counted and removed.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	boots := map[string]bool{}
	for _, e := range entries {
		if m := bootLog.FindStringSubmatch(e.Name()); m != nil && e.Type().IsRegular() {
			boots[m[1]] = true
		}
	}
	stamps := make([]string, 0, len(boots))
	for stamp := range boots {
		stamps = append(stamps, stamp)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(stamps)))
	if len(stamps) <= keep {
		return
	}
	old := map[string]bool{}
	for _, stamp := range stamps[keep:] {
		old[stamp] = true
	}
	for _, e := range entries {
		if m := bootLog.FindStringSubmatch(e.Name()); m != nil && e.Type().IsRegular() && old[m[1]] {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
