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
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// Options configure a run.
type Options struct {
	// Dir is the VM directory.
	Dir string
	// Env is the environment.
	Env map[string]string
	// InContainer is true in ogvm's container image.
	InContainer bool
	// Version is ogvm's version.
	Version string
	// Log receives ogvm's messages.
	Log io.Writer
}

type runner struct {
	dir         string
	env         map[string]string
	inContainer bool
	version     string
	log         io.Writer
	settings    config.Settings
	// golden is a clone's hold on its golden image (vmdir.LockShared),
	// which the clone's children inherit.
	golden *os.File
	store  assets.Store
	node   string
	// links is the connection to the privileged supervisor, in a
	// container, until the ports are wired.
	links *net.UnixConn
	// prepared is the startup config that prepare checked against the
	// bundle, if it prepared the VM: the one first boot applies.
	prepared []byte
	// fresh is true only when this run prepared the VM or clone.
	fresh bool

	// logMu serializes log lines, written from several goroutines.
	logMu sync.Mutex

	mu     sync.Mutex
	status vmdir.Status
	// publishing is false until the directory is known to be ogvm's, so a
	// refused directory's files are left alone.
	publishing bool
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
		s.State, s.ConnectedPorts, s.UnreachablePorts = vmdir.StateStopped, nil, nil
		if err != nil {
			s.State, s.Error = vmdir.StateFailed, err.Error()
		}
	})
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
	return func() { close(done); wg.Wait() }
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

// publishLocked is publish, with r.mu held.
func (r *runner) publishLocked(update func(*vmdir.Status)) {
	update(&r.status)
	if !r.publishing {
		return
	}
	if err := vmdir.WriteStatus(r.dir, &r.status); err != nil {
		r.logf("warning: cannot publish the status: %v", err)
	}
}

// Run runs the VM directory o.Dir until the guest powers off or ctx ends
// (on SIGTERM), which is a clean stop.
func Run(ctx context.Context, o Options) (err error) {
	// The kernel sends children their parent-death signal when the thread
	// that started them exits, so start them all from this thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r := &runner{dir: o.Dir, env: o.Env, inContainer: o.InContainer, version: o.Version, log: o.Log}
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
	r.settings, warnings, err = config.Parse(o.Env, o.InContainer)
	for _, w := range warnings {
		r.logf("warning: %s", w)
	}
	if err != nil {
		return err
	}
	if r.store, err = assets.Locate(o.Env[config.EnvAssets]); err != nil {
		return err
	}
	if r.node, err = config.NodeName(o.Env, o.InContainer, o.Dir); err != nil {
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
	r.publish(func(*vmdir.Status) {})
	r.stopHeartbeat = r.heartbeat()
	switch state {
	case vmdir.Staging:
		r.logf("cleaning up an interrupted preparation of %s", r.dir)
		if err := vmdir.CleanStaging(r.dir); err != nil {
			return nil, err
		}
		fallthrough
	case vmdir.Empty:
		r.fresh = true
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
	// Before the boot environment, the networking or QEMU are touched.
	if err := checkTPM(r.dir, vm); err != nil {
		return nil, err
	}
	if vm.Clone != nil {
		if err := r.checkClone(vm); err != nil {
			return nil, err
		}
	}
	return vm, nil
}

// checkTPM refuses to run vm, in dir, without the TPM state it needs: the
// guest's disk keys are sealed to it, and a new TPM cannot unseal them.
func checkTPM(dir string, vm *vmdir.VM) error {
	// For a VM from an ogvm that did not record its TPM's initialization:
	// the guest has run if it has booted (or the ogvm did not record that
	// either), or a boot's log shows it was launched.
	if !vm.NeedsTPMState() && vm.NeverBooted && !launched(filepath.Join(dir, vmdir.LogsDir)) {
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
		path, err := s.FirmwareFile()
		if err != nil {
			return err
		}
		sum, _, err := fsutil.HashRegular(path, bundle.MaxBytes)
		if err != nil {
			return fmt.Errorf("%s: %w", config.EnvFirmware, err)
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
	_, setPassword := r.env[config.EnvRootPassword]
	switch {
	case p.OptedOut && setPassword && !s.OptOut:
		r.logf("note: %s is ignored: this VM was created with provisioning opted out", config.EnvRootPassword)
	case !p.OptedOut && s.OptOut:
		r.logf("note: %s is ignored: first-boot provisioning was already done", config.EnvRootPassword)
	case !p.OptedOut && setPassword:
		r.logf("note: %s is ignored: first-boot provisioning already set the root password", config.EnvRootPassword)
	}
	if s.Hostname != "" && !p.OptedOut && s.Hostname != p.Hostname {
		r.logf("note: %s is ignored: first-boot provisioning already set the hostname to %s", config.EnvHostname, p.Hostname)
	}
	if s.StartupConfig != "" {
		switch {
		case p.OptedOut:
			r.logf("note: %s is ignored: this VM was created with provisioning opted out", config.EnvStartupConfig)
		case !p.StartupConfigApplied || r.startupConfigSum() != p.StartupConfig:
			done := ""
			if text := startupConfigText(p); text != "" {
				done = " and " + text
			}
			r.logf("note: %s is ignored: first-boot provisioning was already done%s", config.EnvStartupConfig, done)
		}
	}
	// Invalid ones count too: they no longer matter, but are not used.
	if s.AddressingSet() {
		requested := addressesText(toRecorded(s.Addressing()))
		switch {
		case p.OptedOut:
			r.logf("note: OGVM_NETn_ADDR and _GATEWAY are ignored: this VM was created with provisioning opted out")
		case s.CheckAddressing() != nil || requested != addressesText(p.Addresses):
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

// ignoredWithOptOut notes addressing that the opt-out leaves unapplied.
const ignoredWithOptOut = "OGVM_NETn_ADDR and _GATEWAY are ignored: provisioning is opted out"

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
// OGVM_CONSOLES, else /consoles/NODE when a container has /consoles (a
// mount), else DIR/consoles. ports reports whether the
// serial ports listen there too: everywhere but a container's
// DIR/consoles, which nothing outside the container reaches; there they
// are empty jacks.
func (r *runner) consoleDir() (dir string, ports bool, err error) {
	if dir := r.env[config.EnvConsoles]; dir != "" {
		dir, err := filepath.Abs(dir)
		return dir, true, err
	}
	if r.inContainer {
		// The image has no /consoles: it exists only if the lab's consoles
		// directory, or a node's directory in it, is mounted there.
		info, err := os.Stat(containerConsoles)
		if err == nil && info.IsDir() {
			return filepath.Join(containerConsoles, r.node), true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
	}
	return filepath.Join(r.dir, vmdir.ConsolesDir), !r.inContainer, nil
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
	// plan is what first-boot provisioning sets, while it is pending.
	plan provision.Plan
	// held is a provisioning session that may have left a root shell on
	// the console; the boot's cleanup releases it once the guest is gone.
	held *console.Session
	// ports are the network ports' wiring.
	ports []port
	// provisioned is whether first-boot provisioning is done, as the boot
	// loop knows it: the provisioning goroutine updates vm.
	provisioned bool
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
	// withoutEth0: QEMU did not start with the temporary network card.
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
	if err := r.planProvisioning(m); err != nil {
		return err
	}
	p := m.vm.Provisioning
	r.publish(func(s *vmdir.Status) {
		s.ProvisioningState, s.StartupConfigPartial = provisioningState(p), p.StartupConfigPartial
	})
	m.hold = carrierHold(m.vm.Provisioning, m.plan, m.model.FactoryStatic)
	if err := r.wire(m); err != nil {
		return err
	}
	if m.links != nil {
		defer func() {
			// As after a guest's poweroff: the last snapshot says if
			// the links were no longer followed. A stop may end the
			// supervisor's connection too.
			if ctx.Err() == nil {
				r.linksEnded(m)
			}
			m.links.Close()
		}()
	}
	// Any QEMU build runs the VM: its machine type fixes the hardware the
	// guest sees. The BIOS is the VM's own, which the firmware's disk keys
	// are sealed against.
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
			hint := ""
			if r.inContainer {
				hint = " (docker run --device /dev/kvm)"
				if info, statErr := os.Stat("/dev/kvm"); statErr == nil {
					hint = fmt.Sprintf(" (with docker run --user, also --group-add %d)", info.Sys().(*syscall.Stat_t).Gid)
				}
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
	portsDir, portsNote := "", "empty jacks"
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
	} else if r.inContainer {
		portsNote += " (mount /consoles to serve them)"
	}
	// The container's links as they are now, if they are known yet.
	r.updateLinks(m)
	ports, wiring := m.portStatus(), m.wiring()
	r.publish(func(s *vmdir.Status) {
		s.Console, s.SerialPorts, s.CPUs, s.MemoryMiB, s.State, s.Ports, s.Wiring = consoleSocket, portsDir, m.cpus, m.mem, vmdir.StateStarting, ports, wiring
		s.QEMU = m.qemuBuild.ID
	})
	r.logf("%s %s (instance %s): %d CPUs, %d MiB; console %s; serial ports %s", vm.Model, r.node, vm.ID, m.cpus, m.mem, consoleSocket, portsNote)
	if m.model.Cellular && !vm.Provisioning.Complete {
		r.logf("note: the %s's cellular modem is not emulated: its first boot waits five minutes for it", vm.Model)
	}
	// A container's links are reported as they are followed.
	for _, p := range m.ports {
		if p.linked && m.links == nil {
			r.logf("%s: %s", p.name, p.link)
			if m.carrierHeld(p.name) {
				r.logf("%s: no carrier until first-boot provisioning has replaced its factory address", p.name)
			}
		}
	}
	failures := 0
	for boot := 1; ; boot++ {
		if ctx.Err() != nil && m.making {
			return fmt.Errorf("stopped before the golden image was made: remove %s and make it again", r.dir)
		}
		if ctx.Err() != nil {
			return nil
		}
		action, slot, err := r.boot(ctx, m, boot)
		if _, ok := err.(eth0Error); ok {
			r.logf("warning: %v; starting it without the temporary network card eth0", err)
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
		}
		good, err := disk.MarkedGood(ctx, m.disk, m.rundir, slot, m.tools)
		if err != nil {
			return err
		}
		if !good && m.output != nil && !m.output.spoke() {
			if unsealFailure(m.wrote) {
				// Booting on would use up the other slot's trial the same way.
				return quietRestartError(slot, filepath.Join(r.dir, vmdir.LogsDir), m.wrote, m.retried, unsealCause(m.vm))
			}
			r.logf("the guest restarted without printing anything but kernel messages, but its disk changed during the boot: it likely got past its disk keys")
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
		case failures+1 >= 3:
			return errors.New("the guest rebooted three times without marking its boot slot good; stopping" + m.slowFirstBoot())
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

// planProvisioning settles first-boot provisioning before the guest
// starts: an opt-out is recorded at once; otherwise the password and
// hostname to set are checked now, not after the guest has booted.
func (r *runner) planProvisioning(m *machine) error {
	p := m.vm.Provisioning
	if p.Complete {
		return nil
	}
	if r.optingOut(p) {
		r.logf("first boot: %s is empty: provisioning nothing", config.EnvRootPassword)
		if r.settings.AddressingSet() {
			r.logf("note: %s", ignoredWithOptOut)
		}
		if r.settings.StartupConfig != "" {
			r.logf("note: %s is ignored: provisioning is opted out", config.EnvStartupConfig)
		}
		m.vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
		return m.vm.Save(r.dir)
	}
	// Once the addresses are recorded, or given, a changed request is not
	// used.
	if (p.AddressesDone || p.Addresses != nil) && r.settings.AddressingSet() &&
		(r.settings.CheckAddressing() != nil || addressesText(toRecorded(r.settings.Addressing())) != addressesText(p.Addresses)) {
		r.logf("note: OGVM_NETn_ADDR and _GATEWAY are ignored: first-boot provisioning already gives %s", orNone(addressesText(p.Addresses)))
	}
	if (p.StartupConfigApplied || p.StartupConfigPartial) && r.settings.StartupConfig != "" && r.startupConfigSum() != p.StartupConfig {
		r.logf("note: %s is ignored: first-boot provisioning already %s", config.EnvStartupConfig, startupConfigText(p))
	}
	plan, err := r.provisioningPlan(p, m.model)
	if err != nil {
		return err
	}
	plan.RegenerateIdentity = m.vm.Clone != nil
	plan.FactoryFirst = r.fresh && m.model.Name == "CM8148-10G"
	if len(plan.StartupConfig) > 0 && m.vm.Schema != vmdir.Schema {
		// Saved in this ogvm's schema, so that an ogvm without startup
		// configs does not take over its first boot.
		if err := m.vm.Save(r.dir); err != nil {
			return err
		}
	}
	m.plan = plan
	return nil
}

// lostLinks records that the container's links are no longer followed:
// the supervisor's connection ended.
// linksEnded takes the links' end, if the supervisor's connection has
// ended: their last states, then the loss.
func (r *runner) linksEnded(m *machine) {
	if m.links == nil || m.linksLost {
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
	case p.OptedOut:
		return vmdir.ProvisioningOptedOut
	case p.Complete:
		return vmdir.ProvisioningComplete
	}
	return vmdir.ProvisioningPending
}

// optingOut reports whether provisioning p is to be opted out of: that is
// possible only before a password change has started.
func (r *runner) optingOut(p vmdir.Provisioning) bool {
	return r.settings.OptOut && p.RootPassword == "" && p.PendingRootPassword == ""
}

// provisioningPlan returns what pending first-boot provisioning p, not
// opted out of, sets on a guest of model mod, from its records and the
// settings, which it checks. A startup config's VERSION line is checked
// only as the VM is prepared, with the bundle it first boots: an upgrade
// may change it since, which the firmware's own check then sees.
func (r *runner) provisioningPlan(p vmdir.Provisioning, mod model.Model) (provision.Plan, error) {
	// Only the steps still to do need their settings.
	plan := provision.Plan{RootPassword: p.RootPassword, Hostname: p.Hostname, FactoryStatic: mod.FactoryStatic}
	if !p.AddressesDone && p.Addresses == nil {
		if err := r.settings.CheckAddressing(); err != nil {
			return provision.Plan{}, err
		}
		for _, a := range r.settings.Addressing() {
			plan.Addresses = append(plan.Addresses, provision.Address{Port: a.Port, Prefix: a.Prefix, Gateway: a.Gateway})
		}
	}
	if plan.RootPassword == "" {
		check := r.settings
		check.Hostname = ""
		if err := check.CheckProvisioning(); err != nil {
			return provision.Plan{}, err
		}
		plan.RootPassword = r.settings.RootPassword
		if r.settings.OptOut {
			// A change already started finishes with its password.
			plan.RootPassword = p.PendingRootPassword
		}
	}
	if plan.Hostname == "" {
		hostname, err := r.settings.GuestHostname(r.node)
		if err != nil {
			return provision.Plan{}, err
		}
		if !config.ValidHostname(hostname) {
			return provision.Plan{}, fmt.Errorf("%s=%q is not a valid hostname", config.EnvHostname, hostname)
		}
		plan.Hostname = hostname
	}
	if !p.StartupConfigApplied && !p.StartupConfigPartial {
		startup, err := r.prepared, error(nil)
		if startup == nil {
			startup, err = r.settings.LoadStartupConfig(provision.MaxStartupConfig)
		}
		if err != nil {
			return provision.Plan{}, err
		}
		if err := config.CheckStartupConfig(startup, mod.Name, ""); err != nil {
			return provision.Plan{}, err
		}
		plan.StartupConfig = startup
	}
	return plan, nil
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
	// ended: the guest restarted or powered off by itself: the attempt
	// stays as the guest left it.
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
	// back (as Unwind does, if the firmware did not mark it). Read now:
	// provisioning replaces m.vm while the guest runs.
	neverBooted := m.vm.NeverBooted
	stamp := time.Now().UTC().Format("20060102T150405.000000Z")
	logs := filepath.Join(r.dir, vmdir.LogsDir)
	defer pruneLogs(logs, 10)

	// The cleanup runs in this order: stop QEMU and swtpm; let the broker
	// read the console to its end; wait for provisioning; then dispose of
	// the boot attempt as the boot ended (on a host stop, at the next
	// start).
	var (
		children     []*qemu.Child
		serialLog    *logFile
		processes    *processLog
		guestConsole net.Conn
		attached     <-chan struct{}
		provisioned  <-chan provisioning
		disp         disposition
	)
	defer func() {
		qemu.Stop(children, func(msg string) { r.logf("%s", msg) })
		if disp != notStarted {
			// Between boots, or before the run's end.
			r.publish(func(s *vmdir.Status) { s.State = vmdir.StateStarting })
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
		if provisioned != nil {
			for res := range provisioned {
				r.finishProvisioning(res, m)
			}
		}
		// The guest is gone, so a console held for a possible root shell
		// can go back to clients, before the next boot takes it again.
		if m.held != nil {
			m.held.Release()
			m.held = nil
		}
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
		}
		if undo == nil && ctx.Err() == nil && tpmGone == nil {
			undo = disk.Settled(m.rundir)
		}
		if undo != nil {
			err = errors.Join(err, fmt.Errorf("undoing the boot attempt: %w", undo))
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
	machine := qemu.Machine{Name: "ogvm-" + m.vm.ID, Model: m.model, CPUs: m.cpus, MemoryMiB: m.mem, Disk: m.disk, RunDir: m.rundir,
		Kernel: sel.Kernel, Append: sel.Options, Serial: m.vm.Serial(), SerialSockets: m.serialPorts != nil}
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
		if m.eth0(neverBooted, sel.Version) {
			// The firmware's own udev rules name the ports. Without
			// net.ifnames=0, udev would name this card after its slot.
			machine.SpareMAC = m.vm.MAC(spareMAC)
			machine.Append += " net.ifnames=0"
			r.logf("a temporary network card, eth0, shortens the first boot of firmware %s; later boots are without it", sel.Version)
		}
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
	// QEMU has connected to the TPM, which made its state as it started;
	// the guest has not run yet. Provisioning is not running either: it
	// starts below, and the last boot's has finished.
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
	consoleLog := &watchedLog{watch: m.output, log: serialLog,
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
	// No provisioning runs yet.
	m.provisioned = m.vm.Provisioning.Complete
	m.hold = carrierHold(m.vm.Provisioning, m.plan, m.model.FactoryStatic)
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
	// A pending provisioning takes the console as the guest is attached,
	// before any client input can reach it.
	var prompted chan error
	switch {
	case m.making:
		// No client may touch the console of a golden image being made:
		// it stays in its factory state. The boot's cleanup releases it.
		var session *console.Session
		attached, session = m.broker.AttachHeld(guestConsole, consoleLog)
		m.held = session
		prompted = make(chan error, 1)
		timeout := provision.DefaultTimeouts.Boot
		if !m.spec.KVM() {
			timeout = provision.EmulatedTimeouts.Boot
		}
		go func() { prompted <- provision.AwaitLoginPrompt(session, timeout) }()
	case m.vm.Provisioning.Complete:
		attached = m.broker.Attach(guestConsole, consoleLog)
	default:
		var session *console.Session
		attached, session = m.broker.AttachHeld(guestConsole, consoleLog)
		provisioned = r.startProvisioning(m, session)
	}
	if ctx.Err() != nil {
		return stop()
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
	})
	note := ""
	if sel.Note != "" {
		note = ": " + sel.Note
	}
	r.logf("%s%s; serial log %s", booting, note, serialLog.path)

	reason := ""
	var linksChanged, linksDone <-chan struct{}
	if m.links != nil && !m.linksLost {
		linksChanged, linksDone = m.links.Changed(), m.links.Done()
	}
	// follow applies the links' latest states, and their carrier. Its
	// error, but for a stop, is QMP's refusal: QMP closing or stuck is
	// closed, its end handled below either way.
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
	for {
		// linkErr: setting the carrier failed, which ends the boot.
		var linkErr error
		select {
		case err := <-prompted:
			prompted = nil
			if errors.Is(err, console.ErrGuestGone) {
				// QEMU is exiting: its end is handled below, unless it
				// lost only its console and keeps running.
				consoleLost = time.After(time.Minute)
				continue
			}
			if err != nil {
				return 0, "", fmt.Errorf("making the golden image: %w", err)
			}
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
			powerOffBy, poweredOff = time.Now().Add(wait), time.After(wait)
			press = time.NewTicker(goldenPress)
			pressAgain = press.C
		case <-consoleLost:
			return 0, "", errors.New("making the golden image: the console closed, but QEMU kept running")
		case <-pressAgain:
			// The guest may be shutting down already: QEMU may be gone.
			_ = pressPower()
		case <-poweredOff:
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
			if e.Event == "SHUTDOWN" {
				reason, _ = e.Data["reason"].(string)
			}
		case <-linksDone:
			// The links are no longer followed, for the rest of the run: as
			// when the supervisor is gone. Their last states are taken
			// first.
			linksChanged, linksDone = nil, nil
			if ctx.Err() == nil {
				linkErr = follow()
				r.lostLinks(m)
			}
		case <-linksChanged:
			linkErr = follow()
		case res, more := <-provisioned:
			if !more {
				provisioned = nil
				continue
			}
			before := m.provisioned
			r.finishProvisioning(res, m)
			// The provisioning goroutine is done with vm.
			m.provisioned = m.vm.Provisioning.Complete
			if m.provisioned && !before && slices.ContainsFunc(m.ports, func(p port) bool { return p.linked && p.name == m.hold }) {
				set, err := carrier()
				if set {
					r.logf("%s: the link has carrier", m.hold)
				}
				linkErr = err
			}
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
			m.ran = exited.Sub(began)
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

// booted records that the VM has booted: from now on, a failed boot uses up
// its slot's trial.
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

// quietRestartError explains a stop after a quiet restart, in which the
// guest, as wrote says, did not write to its disk. retried: the slot kept
// its trial, as the VM had never booted. changed is unsealCause's.
func quietRestartError(slot, logs string, wrote diskWrites, retried bool, changed string) error {
	stopped := "Stopped so as not to use up the other slot's trial too"
	next := "the next start boots the other slot if it is still good"
	if retried {
		stopped = "Stopped rather than retry at once"
		next = fmt.Sprintf("the VM has never booted, so %s kept its trial, and the next start boots it again", slot)
	}
	what := "before printing anything but kernel messages or writing to its disk"
	if wrote == diskUnknown {
		what = "before printing anything but kernel messages (ogvm could not tell whether it wrote to its disk)"
	}
	return fmt.Errorf("the guest restarted without marking %s good, %s; see the serial log in %s. "+
		"Likely causes: the firmware could not unseal its disk keys from the TPM, because %s not what it was when it sealed them; "+
		"or the firmware restarted itself early in its boot. "+
		"%s. Check that the VM directory and its settings are as they were, then start it again: %s",
		slot, what, logs, changed, stopped, next)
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

// stampDisk returns the disk image's stamp.
func stampDisk(path string) (diskStamp, error) {
	info, err := os.Stat(path)
	if err != nil {
		return diskStamp{}, fmt.Errorf("cannot tell whether the guest writes to its disk: %w", err)
	}
	return diskStamp{info.ModTime(), info.Size()}, nil
}

// provisioning is what a provisioning attempt reports: its end, which gives
// its session back, or before that, without the session, that it is
// complete.
type provisioning struct {
	err     error
	session *console.Session
}

// A guest can reboot during provisioning. Only the first attempt can
// assume a factory password, even if no progress was recorded.
func (m *machine) nextProvisioningPlan() provision.Plan {
	plan := m.plan
	m.plan.FactoryFirst = false
	return plan
}

// startProvisioning starts the pending first-boot provisioning in session,
// which holds the console from before the guest starts. The attempt's outcome
// arrives on the returned channel, which then closes.
func (r *runner) startProvisioning(m *machine, session *console.Session) <-chan provisioning {
	p := m.vm.Provisioning
	r.publish(func(s *vmdir.Status) {
		s.Provisioning, s.ProvisioningState = "in progress", vmdir.ProvisioningInProgress
	})
	results := make(chan provisioning, 2)
	// Called by the provisioning goroutine alone, in turn.
	record := func(progress provision.Progress) error {
		next := *m.vm
		next.Provisioning = recorded(next.Provisioning, progress)
		if err := next.Save(r.dir); err != nil {
			return err
		}
		*m.vm = next
		partial := next.Provisioning.StartupConfigPartial
		r.publish(func(s *vmdir.Status) { s.StartupConfigPartial = partial })
		if progress.Complete {
			// Nothing is recorded after this.
			results <- provisioning{}
		}
		return nil
	}
	progress := progressOf(p)
	plan := m.nextProvisioningPlan()
	go func() {
		defer close(results)
		timeouts := provision.DefaultTimeouts
		if !m.spec.KVM() {
			timeouts = provision.EmulatedTimeouts
		}
		err := provision.Run(session, plan, progress, timeouts, record, r.logf)
		results <- provisioning{err: err, session: session}
	}()
	return results
}

// progressOf is provisioning's progress, as vm.json records it.
func progressOf(p vmdir.Provisioning) provision.Progress {
	progress := provision.Progress{PendingRootPassword: p.PendingRootPassword, RootPassword: p.RootPassword, Hostname: p.Hostname,
		AddressesDone: p.AddressesDone, StartupConfig: p.StartupConfig, StartupConfigApplied: p.StartupConfigApplied,
		StartupConfigPartial: p.StartupConfigPartial, ImportCrashed: p.ImportCrashed, RestoreCrashed: p.RestoreCrashed,
		CrashedStartupConfig: p.CrashedStartupConfig, StartupConfigCrash: p.StartupConfigCrash, IdentityRegenerated: p.IdentityRegenerated}
	for _, a := range p.Addresses {
		// vm.json's addresses were checked when it was loaded.
		prefix, gateway, _ := a.Parse()
		progress.Addresses = append(progress.Addresses, provision.Address{Port: a.Port, Prefix: prefix, Gateway: gateway,
			Connection: a.Connection, Applied: a.Applied})
	}
	return progress
}

// recorded is p updated with progress, for vm.json.
func recorded(p vmdir.Provisioning, progress provision.Progress) vmdir.Provisioning {
	p.PendingRootPassword = progress.PendingRootPassword
	p.RootPassword = progress.RootPassword
	p.Hostname = progress.Hostname
	p.AddressesDone = progress.AddressesDone
	p.StartupConfig = progress.StartupConfig
	p.StartupConfigApplied = progress.StartupConfigApplied
	p.StartupConfigPartial = progress.StartupConfigPartial
	p.ImportCrashed, p.RestoreCrashed = progress.ImportCrashed, progress.RestoreCrashed
	p.CrashedStartupConfig, p.StartupConfigCrash = progress.CrashedStartupConfig, progress.StartupConfigCrash
	p.IdentityRegenerated = progress.IdentityRegenerated
	p.Addresses = nil
	for _, a := range progress.Addresses {
		v := vmdir.Address{Port: a.Port, Address: a.Prefix.String(), Connection: a.Connection, Applied: a.Applied}
		if a.Gateway.IsValid() {
			v.Gateway = a.Gateway.String()
		}
		p.Addresses = append(p.Addresses, v)
	}
	p.Complete = progress.Complete
	if progress.Complete {
		// The password is needed only to resume provisioning.
		p.RootPassword, p.PendingRootPassword = "", ""
	}
	return p
}

// finishProvisioning reports a provisioning attempt and returns the console
// to clients, unless it may hold a root shell while the guest runs: then
// the console stays closed to clients until this QEMU exits (the boot's
// cleanup releases it after waiting for the attempt).
func (r *runner) finishProvisioning(res provisioning, m *machine) {
	var open *provision.ShellOpenError
	var refused *provision.ConfigRefusedError
	// An attempt that is complete was reported before its end.
	reported := m.provisioned
	// The outcome is published with what it changes: the ports' carrier
	// hold, which the boot loop then releases.
	m.provisioned = m.vm.Provisioning.Complete
	publish := func(text, state string) {
		ports, wiring, partial := m.portStatus(), m.wiring(), m.vm.Provisioning.StartupConfigPartial
		r.publish(func(s *vmdir.Status) {
			s.Provisioning, s.ProvisioningState, s.StartupConfigPartial, s.Ports, s.Wiring = text, state, partial, ports, wiring
		})
	}
	switch {
	case reported && errors.As(res.err, &open) && !errors.Is(res.err, console.ErrGuestGone):
		r.logf("warning: first boot: after provisioning, %v; the console stays closed to clients until the guest reboots", open.Err)
		m.held = res.session
		return
	case reported:
	case res.err == nil:
		p := m.vm.Provisioning
		given := ""
		if text := addressesText(p.Addresses); text != "" {
			given = ", " + text
		}
		if p.IdentityRegenerated {
			given = ", SSH keys, HTTPS certificate and machine ID made anew" + given
		}
		given += ", hostname " + p.Hostname
		if text := startupConfigText(p); text != "" {
			given += ", " + text
		}
		r.logf("first boot: provisioning complete: root password set%s; console logged out", given)
		switch {
		case p.StartupConfigPartial && p.StartupConfig == p.CrashedStartupConfig:
			r.logf("warning: first boot: the guest may hold part of the startup config sha256 %s: the firmware's ogcli import crashed on it twice (%s), "+
				"and what it applied could not be undone: recreate the VM with a fixed one", p.StartupConfig, p.StartupConfigCrash)
		case p.StartupConfigPartial:
			r.logf("warning: first boot: the guest may hold only part of the startup config sha256 %s, whose import was interrupted: recreate the VM to apply it whole", p.StartupConfig)
		}
		publish("complete", vmdir.ProvisioningComplete)
	case errors.Is(res.err, console.ErrGuestGone):
		r.logf("first boot: provisioning was interrupted (QEMU stopped); it resumes at the next boot")
		publish("interrupted; it resumes at the next boot", vmdir.ProvisioningPending)
	case errors.As(res.err, &open):
		r.logf("warning: first-boot provisioning failed: %v; the console stays closed to clients until the guest reboots; provisioning resumes then", res.err)
		publish("failed; it resumes when the guest reboots: "+res.err.Error(), vmdir.ProvisioningFailed)
		// Released by the boot's cleanup, once the guest is gone.
		m.held = res.session
		return
	case errors.As(res.err, &refused):
		undone := "the firmware rolled it back"
		if refused.Crashed {
			undone = "ogvm undoes what it applied, at the next boot if it has not yet, and does not import that startup config again"
		}
		r.logf("warning: first-boot provisioning failed: %v; %s; fix %s, then start ogvm again: "+
			"restart the container if it names a file, or recreate it with the same /data if the config is its value; provisioning applies it then",
			res.err, undone, config.EnvStartupConfig)
		publish("failed; fix "+config.EnvStartupConfig+", then start ogvm again: "+res.err.Error(), vmdir.ProvisioningFailed)
	default:
		r.logf("warning: first-boot provisioning failed: %v; it resumes at the next boot", res.err)
		publish("failed; it resumes at the next boot: "+res.err.Error(), vmdir.ProvisioningFailed)
	}
	if res.session != nil {
		res.session.Release()
	}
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
// listening: the socket file exists from bind(), before listen().
func openQMP(ctx context.Context, path, name string) (*qemu.QMP, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		q, err := qemu.OpenQMP(ctx, path, name)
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
