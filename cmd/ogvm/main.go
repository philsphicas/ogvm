// Command ogvm runs an Opengear console server as a VM from its unmodified,
// signed firmware. A VM is a directory.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/sys/unix"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/console"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/runner"
	"github.com/philsphicas/ogvm/internal/serial"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// version and commit, the commit built, are set at build time.
var (
	version = "dev"
	commit  = ""
)

const usage = `ogvm runs an Opengear console server as a VM from its unmodified, signed
firmware. A VM is a directory.

Usage:
  ogvm run [DIR]       Run the VM in DIR in the foreground. An empty DIR is
                       first prepared from a firmware bundle (see below).
  ogvm console [DIR]   Attach to the Opengear's console. Ctrl+] detaches.
  ogvm show [DIR]      Show what the VM is and its last observed state.
  ogvm show --json [DIR]
                       Print the runner's status snapshot, status.json.
  ogvm version         Print ogvm's version.

DIR is OGVM_DIR if set, else /data.

Environment:
  OGVM_MODEL          The model of a new VM (see Models); default the
                      largest for the firmware's platform.
  OGVM_FIRMWARE       The firmware bundle (.raucb) of a new VM, or a folder
                      holding it; default the image's own, else the one
                      mounted at /firmware.raucb or in /firmware.
  OGVM_ROOT_PASSWORD  The root password first boot sets (default Opengear1).
                      Set it empty to keep the factory state and provision
                      nothing.
  OGVM_HOSTNAME       The hostname first boot sets (default: the node name).
  OGVM_CPUS           vCPUs for this run, instead of those the VM was
                      created with (at creation, the model's); ogvm show
                      says if they are fixed.
  OGVM_MEMORY         Memory in MiB, likewise.
  OGVM_NETn_ADDR      A static IPv4 address first boot gives port netn,
                      such as 10.0.1.2/30.
  OGVM_NETn_GATEWAY   A gateway for it, such as 10.0.1.1; one port at most.
  OGVM_DIR            The VM directory.
  OGVM_CONSOLES       The directory for console.sock and the serial ports'
                      sockets, port01.sock to portNN.sock.
  OGVM_ASSETS         The asset store (QEMU, the OM2200 BIOS and the CM8100
                      kernels).

Models:
%s
Not affiliated with Opengear.
`

// modelList lists the models' families for the usage, wrapped.
func modelList() string {
	var b strings.Builder
	for _, family := range model.Families() {
		line := " "
		for _, word := range strings.Fields(family) {
			if len(line)+1+len(word) > 78 {
				b.WriteString(line + "\n")
				line = "   "
			}
			line += " " + word
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, usage, modelList())
		return 2
	}
	command, rest := args[0], args[1:]
	switch command {
	case "help", "-h", "--help":
		fmt.Printf(usage, modelList())
		return 0
	case "version", "--version":
		fmt.Println("ogvm", version)
		if commit != "" {
			fmt.Println("commit", commit)
		}
		return 0
	case "run", "console", "show":
	default:
		fmt.Fprintf(os.Stderr, "ogvm: unknown command %q; see ogvm help\n", command)
		return 2
	}
	asJSON := command == "show" && len(rest) > 0 && rest[0] == "--json"
	if asJSON {
		rest = rest[1:]
	}
	if len(rest) > 1 || len(rest) == 1 && strings.HasPrefix(rest[0], "-") {
		if command == "show" {
			fmt.Fprintln(os.Stderr, "usage: ogvm show [--json] [DIR]")
		} else {
			fmt.Fprintf(os.Stderr, "usage: ogvm %s [DIR]\n", command)
		}
		return 2
	}
	arg := ""
	if len(rest) == 1 {
		arg = rest[0]
	}
	env := config.Environ(os.Environ())
	dir, err := config.Dir(arg, env)
	if err == nil {
		switch command {
		case "run":
			return runVM(dir, env, args)
		case "console":
			err = attach(dir)
		case "show":
			if asJSON {
				err = showJSON(os.Stdout, dir)
			} else {
				err = show(os.Stdout, dir)
			}
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "ogvm: %v\n", err)
		return 1
	}
	return 0
}

func runVM(dir string, env map[string]string, args []string) int {
	if os.Geteuid() == 0 {
		// Don't take ownership of directories or wire a developer's host interfaces.
		if _, err := os.Stat("/etc/ogvm/container"); err != nil {
			fmt.Fprintf(os.Stderr, "ogvm: run as root only in the ogvm image: %v\n", err)
			return 1
		}
		code, err := runner.Supervise(dir, env, args)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ogvm: %v\n", err)
		}
		return code
	}
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	defer stop()
	err := runner.Run(ctx, runner.Options{Dir: dir, Env: env, Version: version, Log: os.Stderr})
	if err != nil {
		fmt.Fprintf(os.Stderr, "ogvm: %v\n", err)
		return 1
	}
	return 0
}

// attach connects the terminal to the VM's console.
func attach(dir string) error {
	status, err := vmdir.ReadStatus(dir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s has no running VM (start it with ogvm run)", dir)
	}
	if err != nil {
		return err
	}
	if !status.Alive() {
		if !checkable(status) {
			return fmt.Errorf("the VM in %s was run in another PID namespace (a container?): attach from there, for example with docker exec -it CONTAINER ogvm console", dir)
		}
		return fmt.Errorf("the VM in %s is not running (last observed %s)", dir, status.State)
	}
	if status.Console == "" {
		return fmt.Errorf("the VM in %s has no console yet", dir)
	}
	conn, err := net.DialTimeout("unix", status.Console, 3*time.Second)
	if err != nil {
		return fmt.Errorf("cannot attach to %s: %w", status.Console, err)
	}
	file, err := conn.(*net.UnixConn).File()
	conn.Close()
	if err != nil {
		return err
	}
	defer file.Close()
	// The socket must be served by this VM's runner, not by whatever now
	// listens at the recorded path.
	peer, err := unix.GetsockoptUcred(int(file.Fd()), unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return err
	}
	if int(peer.Pid) != status.PID {
		return fmt.Errorf("%s is not served by the runner of %s", status.Console, dir)
	}
	fmt.Fprintf(os.Stderr, "Attached to %s. Ctrl+] detaches.\r\n", status.Console)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	err = console.Attach(ctx, file, int(os.Stdin.Fd()), int(os.Stdout.Fd()))
	fmt.Fprintf(os.Stderr, "\r\nDetached.\r\n")
	return err
}

// show describes the VM and its last observed state.
// showJSON prints dir's status snapshot, status.json, as it is.
func showJSON(out io.Writer, dir string) error {
	_, data, err := vmdir.ReadStatusData(dir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s has no status: no ogvm has run it", dir)
	} else if err != nil {
		return err
	}
	_, err = out.Write(data)
	return err
}

func show(out io.Writer, dir string) error {
	vm, err := vmdir.Load(dir)
	if errors.Is(err, os.ErrNotExist) {
		if status, statusErr := vmdir.ReadStatus(dir); statusErr == nil && status.Alive() {
			fmt.Fprintf(out, "Directory  %s%s\nState      %s since %s (runner PID %d)\n", dir, kept(dir), status.State, status.Updated.Local().Format(time.RFC3339), status.PID)
			return nil
		}
		state, _, inspectErr := vmdir.Inspect(dir)
		if inspectErr != nil {
			return inspectErr
		}
		return fmt.Errorf("%s holds no VM (%s)", dir, state)
	}
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer func() { _ = w.Flush() }()
	row := func(key, format string, args ...any) {
		fmt.Fprintf(w, "%s\t"+format+"\n", append([]any{key}, args...)...)
	}
	row("Directory", "%s%s", dir, kept(dir))
	row("Model", "%s (%s)", vm.Model, vm.Platform)
	serial := vm.Serial()
	if vm.Serial() != "VM-LAB-"+vm.ID {
		serial += ", its golden image's"
	}
	row("Instance", "%s (serial number %s)", vm.ID, serial)
	row("Created", "%s by %s, from firmware %s (bundle SHA256 %s)", vm.Created.Format(time.RFC3339), vm.CreatedBy, vm.Firmware.Version, vm.Firmware.BundleSHA256)
	switch g, c := vm.Golden, vm.Clone; {
	case g != nil && g.State == vmdir.GoldenMade:
		row("Golden image", "made %s (disk SHA256 %s); it never runs", g.Made.Format(time.RFC3339), g.DiskSHA256)
	case g != nil:
		row("Golden image", "being made, or its making did not finish")
	case c != nil:
		row("Clone", "of the golden image %s (instance %s, disk SHA256 %s)", c.Golden, c.InstanceID, c.DiskSHA256)
	}
	// The BIOS is the VM's own; the rest is what it last used.
	ran := []string{"QEMU " + vm.Assets.QEMU}
	for _, release := range slices.Sorted(maps.Keys(vm.Assets.Kernels)) {
		ran = append(ran, fmt.Sprintf("kernel %s for %s", short(vm.Assets.Kernels[release]), release))
	}
	used := "last used " + strings.Join(ran, ", ")
	if sum := vm.Assets.BIOSSHA256; sum != "" {
		used = biosPin(sum) + ", the VM's own; " + used
	}
	row("Assets", "%s", used)
	status, err := vmdir.ReadStatus(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m, modelErr := model.Lookup(vm.Model)
	if modelErr == nil {
		wiring := map[string]vmdir.PortStatus{}
		if status != nil {
			for _, p := range status.Ports {
				wiring[p.Name] = p
			}
		}
		for i, port := range m.Ports {
			text := fmt.Sprintf("%s, MAC %s", port.Description, vm.MAC(i))
			if p, ok := wiring[port.Name]; ok {
				link, carrier := p.Link, "no carrier"
				if link == "" {
					link = "no link"
				}
				if p.Carrier {
					carrier = "carrier"
				}
				text += fmt.Sprintf("; %s, %s", link, carrier)
			}
			row(port.Name, "%s", text)
		}
		if status != nil && status.Wiring == vmdir.WiringLost {
			row("Links", "no longer followed: the ports' links are as last seen")
		}
		row("Serial ports", "%s", serialPorts(m.SerialPorts, status, status != nil && status.Alive()))
	}
	p := vm.Provisioning
	switch {
	case p.OptedOut && vm.Clone != nil:
		row("Provisioning", "opted out (factory root password; the golden image's SSH keys, HTTPS certificate and machine ID)")
	case p.OptedOut:
		row("Provisioning", "opted out (factory root password)")
	case p.Complete:
		given := ""
		for _, a := range p.Addresses {
			given += ", " + a.String()
		}
		startup := ""
		switch {
		case p.StartupConfigApplied:
			startup = ", startup config applied (sha256 " + p.StartupConfig + ")"
		case p.StartupConfigPartial:
			startup = ", startup config interrupted, perhaps partly applied (sha256 " + p.StartupConfig + ")"
		}
		identity := ""
		if p.IdentityRegenerated {
			identity = ", SSH keys, HTTPS certificate and machine ID made anew"
		}
		row("Provisioning", "complete: root password set%s%s, hostname %s%s%s", identity, given, p.Hostname, startup, crashNote(p, true))
	default:
		var done []string
		if p.RootPassword != "" {
			done = append(done, "root password set")
		}
		if p.IdentityRegenerated {
			done = append(done, "SSH keys, HTTPS certificate and machine ID made anew")
		}
		for _, a := range p.Addresses {
			if a.Applied {
				done = append(done, a.String())
			}
		}
		if p.Hostname != "" {
			done = append(done, "hostname "+p.Hostname)
		}
		switch {
		case p.StartupConfigApplied:
			done = append(done, "startup config applied (sha256 "+p.StartupConfig+")")
		case p.StartupConfigPartial:
			done = append(done, "startup config import interrupted, perhaps partly applied (sha256 "+p.StartupConfig+")")
		case p.StartupConfig != "":
			done = append(done, "startup config import started, outcome pending (sha256 "+p.StartupConfig+")")
		}
		if note := crashNote(p, false); note != "" {
			done = append(done, note)
		}
		if len(done) == 0 {
			done = append(done, "nothing done yet")
		}
		row("Provisioning", "pending: %s", strings.Join(done, ", "))
	}
	if modelErr == nil {
		row("Resources", "%s", resources(vm, m.Spec(), status, status != nil && status.Alive()))
	}
	if status == nil {
		row("State", "never run")
		return nil
	}
	label := "last observed "
	if status.Alive() {
		label = ""
	}
	state := status.State
	if label != "" && (state == vmdir.StateRunning || state == vmdir.StateStarting || state == vmdir.StatePreparing) {
		if checkable(status) {
			state += " (the runner is gone)"
		} else {
			state += " (its runner is in another PID namespace: run ogvm show there to check it)"
		}
	}
	row("State", "%s%s at %s", label, state, status.Updated.Local().Format(time.RFC3339))
	if status.Error != "" {
		row("Error", "%s", status.Error)
	}
	if status.Slot != "" {
		note := ""
		if status.BootNote != "" {
			note = ": " + status.BootNote
		}
		version := status.FirmwareVersion
		if version == "" {
			version = "unknown"
		}
		row("Boot", "%s, firmware %s (boot %d of this run)%s", status.Slot, version, status.Boots, note)
	}
	if o := status.OtherSlot; o != nil && o.Name != "" {
		version := o.FirmwareVersion
		if version == "" {
			version = "unknown"
		}
		// As the boot found it: the firmware may have changed it since.
		row("Other slot", "%s, firmware %s; as boot %d found it, it %s", o.Name, version, status.Boots, o.State)
	}
	if status.Provisioning != "" {
		row("This run", "provisioning %s", status.Provisioning)
	}
	if status.Access != nil {
		row("Access", "%s%s", label, status.Access)
	}
	if status.Console != "" {
		row("Console", "%s", status.Console)
	}
	return nil
}

// kept says whether the VM in dir goes with the container, goes with a
// tmpfs, or is on another mount, such as a volume.
func kept(dir string) string {
	switch vmdir.Kept(dir) {
	case vmdir.InContainer:
		return " (in the container, so removing the container deletes this VM)"
	case vmdir.InMemory:
		return " (in a tmpfs, so this VM is in memory and goes with the tmpfs)"
	case vmdir.OnMount:
		return " (on a mount, so a new container with the same mount continues this VM)"
	}
	return ""
}

// serialPorts describes the serial ports as the last run served them;
// alive reports whether that run's runner is still running.
func serialPorts(count int, status *vmdir.Status, alive bool) string {
	switch {
	case count == 0:
		return "none"
	case status == nil || status.Console == "":
		return fmt.Sprint(count)
	case status.SerialPorts == "":
		return fmt.Sprintf("%d, empty jacks (served only with /consoles mounted)", count)
	}
	ports := fmt.Sprintf("%d, %s/port01.sock-%s", count, status.SerialPorts, serial.Socket(count))
	switch {
	case len(status.ConnectedPorts) == 0 && alive:
		return ports + "; none connected"
	case len(status.ConnectedPorts) == 0:
		return ports
	}
	names := make([]string, len(status.ConnectedPorts))
	for i, n := range status.ConnectedPorts {
		names[i] = serial.Name(n)
		switch {
		case !slices.Contains(status.UnreachablePorts, n):
		case alive:
			names[i] += " (client attached, but not connected to the guest: retrying)"
		default:
			// As last observed, as is the list.
			names[i] += " (client attached, but not connected to the guest)"
		}
	}
	label := "connected"
	if !alive {
		// Such as after the runner was killed.
		label = "connected when last observed"
	}
	return ports + "; " + label + ": " + strings.Join(names, ", ")
}

// biosPin describes the BIOS with SHA256 sum, by name if this ogvm pins it.
func biosPin(sum string) string {
	if b, ok := assets.Pinned().BIOSBySHA256(sum); ok {
		return "BIOS " + short(sum) + " (" + b.Name + ")"
	}
	return "BIOS " + short(sum)
}

// resources describes the VM's CPUs and memory: those it was created with,
// and, if they can change, those of the run status describes, if it got
// that far. alive: that run is this one, its runner checked alive; without
// that, it is only the run last observed, as when its runner is in another
// PID namespace.
func resources(vm *vmdir.VM, spec model.Spec, status *vmdir.Status, alive bool) string {
	cpus, mem := vm.Resources.CPUs, vm.Resources.MemoryMiB
	text := fmt.Sprintf("%d CPUs, %d MiB", cpus, mem)
	var overrides []string
	if cpus != spec.DefaultCPUs {
		overrides = append(overrides, fmt.Sprintf("the model has %d", spec.DefaultCPUs))
	}
	if mem != spec.DefaultMemory {
		overrides = append(overrides, fmt.Sprintf("the model has %d MiB", spec.DefaultMemory))
	}
	if len(overrides) > 0 {
		text += " (" + strings.Join(overrides, "; ") + ")"
	}
	if vm.LegacyBIOS() { // Legacy BIOS
		return text + ", fixed at creation (legacy BIOS)"
	}
	text += " at creation, set per run"
	if status != nil && status.CPUs > 0 && status.MemoryMiB > 0 {
		run := "the run last observed had"
		if alive {
			run = "this run has"
		}
		text += fmt.Sprintf("; %s %d CPUs, %d MiB", run, status.CPUs, status.MemoryMiB)
	}
	return text
}

func short(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

// checkable reports whether this process can tell whether the runner that
// published status still runs: it ran since this boot, in this PID
// namespace. A runner from an earlier boot is gone.
func checkable(status *vmdir.Status) bool {
	return status.BootID != vmdir.BootID() || status.PIDNamespace == vmdir.PIDNamespace()
}

// stopSignals are the signals that stop ogvm run: SIGHUP only if it was not
// ignored when ogvm started (as with nohup).
func stopSignals() []os.Signal {
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGINT}
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	return signals
}

// crashNote is vm.json's record of a startup config the firmware's ogcli
// import crashed on twice, if any; with complete, provisioning is done,
// and a fixed config is applied only to a recreated VM.
func crashNote(p vmdir.Provisioning, complete bool) string {
	if p.CrashedStartupConfig == "" {
		return ""
	}
	note := "the firmware's ogcli import crashed twice on the startup config sha256 " + p.CrashedStartupConfig +
		" (" + p.StartupConfigCrash + "): it is not imported again; "
	if complete {
		return ", " + note + "recreate the VM to apply a fixed one"
	}
	return note + "fix " + config.EnvStartupConfig
}
