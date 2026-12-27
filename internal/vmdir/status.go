package vmdir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/philsphicas/ogvm/internal/fsutil"
)

// Runner states in the status snapshot. Stopped and failed are final: the
// run is over.
const (
	StatePreparing = "preparing"
	StateStarting  = "starting"
	StateRunning   = "running"
	StateStopped   = "stopped"
	StateFailed    = "failed"
)

// StatusVersion is the version of status.json's contract, which the README
// documents. Within a version, fields are only ever added.
const StatusVersion = 1

// Heartbeat is how often, at least, a runner rewrites its status while it
// runs: a status that has not been updated for much longer is stale.
const Heartbeat = 10 * time.Second

// First-boot provisioning states in the status snapshot.
const (
	// ProvisioningPending: not done, and not under way: the guest has not
	// started, or an attempt was interrupted; the next boot starts over.
	ProvisioningPending = "pending"
	// ProvisioningInProgress: under way in this boot.
	ProvisioningInProgress = "in_progress"
	// ProvisioningComplete: done.
	ProvisioningComplete = "complete"
	// ProvisioningOptedOut: nothing to do.
	ProvisioningOptedOut = "opted_out"
	// ProvisioningFailed: setup failed; Provisioning says why.
	ProvisioningFailed = "failed"
)

// Wiring modes of the network ports in the status snapshot.
const (
	// WiringFixed: older versions could set links for the whole run.
	WiringFixed = "fixed"
	// WiringFollowed: the ports' links are followed as they come and go.
	WiringFollowed = "followed"
	// WiringLost: the links are no longer followed: their states are as last seen.
	WiringLost = "lost"
)

// Status is the runner's status snapshot, which it publishes atomically and
// show reads without the lock. It describes the last run.
type Status struct {
	// Program is always "ogvm": it tells ogvm's status.json from another.
	Program string `json:"program"`
	// StatusVersion is StatusVersion.
	StatusVersion int `json:"status_version"`
	// RunID identifies the run (the ogvm run) that published the status.
	RunID string `json:"run_id,omitempty"`
	// HeartbeatSeconds is Heartbeat, in seconds.
	HeartbeatSeconds int `json:"heartbeat_seconds,omitempty"`
	// PID and PIDStart identify the runner process (its start time in
	// clock ticks since boot), for a liveness check.
	PID      int    `json:"pid"`
	PIDStart uint64 `json:"pid_start"`
	// BootID is the kernel's boot ID: start times restart at each boot.
	BootID string `json:"boot_id"`
	// PIDNamespace identifies the PID namespace the PID is in: a reader in
	// another one (such as the host, for a container's runner) cannot check
	// it.
	PIDNamespace string    `json:"pid_namespace"`
	State        string    `json:"state"`
	Updated      time.Time `json:"updated"`
	Error        string    `json:"error,omitempty"`
	// Console is the console socket.
	Console string `json:"console,omitempty"`
	// SerialPorts is the directory of the serial ports' sockets,
	// portNN.sock, or empty if the ports are empty jacks.
	SerialPorts string `json:"serial_ports,omitempty"`
	// ConnectedPorts lists the serial ports that have a client.
	ConnectedPorts []int `json:"connected_ports,omitempty"`
	// UnreachablePorts lists the connected serial ports that, while QEMU
	// runs, have no connection to its side: the guest sees no carrier on
	// them until the runner, which retries, reaches it.
	UnreachablePorts []int `json:"unreachable_ports,omitempty"`
	// CPUs and MemoryMiB are the effective resources.
	CPUs      int `json:"cpus,omitempty"`
	MemoryMiB int `json:"memory_mib,omitempty"`
	// QEMU is the QEMU build of this run.
	QEMU string `json:"qemu,omitempty"`
	// Boots counts the QEMU launches of this run.
	Boots int `json:"boots,omitempty"`
	// Slot and FirmwareVersion are those of the last boot.
	Slot            string `json:"slot,omitempty"`
	FirmwareVersion string `json:"firmware_version,omitempty"`
	// BootNote says how the boot order led to the last boot's slot, if
	// not as usual: a fall back, or a new slot's first boot.
	BootNote string `json:"boot_note,omitempty"`
	// OtherSlot is the other boot slot, as the last boot found it.
	OtherSlot *SlotStatus `json:"other_slot,omitempty"`
	// Provisioning describes first-boot provisioning in this run, for
	// people; ProvisioningState is its state.
	Provisioning      string `json:"provisioning,omitempty"`
	ProvisioningState string `json:"provisioning_state,omitempty"`
	// StartupConfigPartial: the guest may hold only part of the startup
	// config, whose import was interrupted.
	StartupConfigPartial bool `json:"startup_config_partial,omitempty"`
	// Wiring is how the ports' links are kept: WiringFixed,
	// WiringFollowed or WiringLost.
	Wiring string `json:"wiring,omitempty"`
	// Ports are the network ports' wiring in this run.
	Ports []PortStatus `json:"ports,omitempty"`
	// Login is how to sign in, once this boot reaches its login prompt.
	Login string `json:"login,omitempty"`
	// Access describes the container ports ogvm forwards to the guest.
	Access *Access `json:"access,omitempty"`
}

// Access is the way into the Opengear through published container ports.
type Access struct {
	Via   string `json:"via"`
	HTTPS int    `json:"https,omitempty"`
	SSH   int    `json:"ssh,omitempty"`
	User  string `json:"user"`
	// InitialPassword is only ever the factory password, never a user's.
	InitialPassword string `json:"initial_password,omitempty"`
	// A user-supplied script may still be running when the ports open.
	USBManifest bool `json:"usb_manifest,omitempty"`
}

func (a Access) Login() string {
	login := "sign in as " + a.User
	if a.USBManifest {
		login += " after any script on your USB stick finishes"
		if a.InitialPassword != "" {
			login += " (unless you or the script set a password, use " + a.InitialPassword + " and choose a new one when prompted)"
		}
	} else if a.InitialPassword != "" {
		login += " (if you haven't changed the password yet, use " + a.InitialPassword + " and choose a new one when prompted)"
	}
	return login
}

func (a Access) String() string {
	var services []string
	if a.HTTPS != 0 {
		services = append(services, fmt.Sprintf("web GUI: HTTPS on container port %d", a.HTTPS))
	}
	if a.SSH != 0 {
		services = append(services, fmt.Sprintf("SSH on container port %d", a.SSH))
	}
	if len(services) == 0 {
		return "neither HTTPS nor SSH could be forwarded; see the container log; on the console, " + a.Login()
	}
	return strings.Join(services, " and ") + " via " + a.Via + "; " + a.Login()
}

// SlotStatus is a boot slot.
type SlotStatus struct {
	Name string `json:"name"`
	// FirmwareVersion is empty if the slot's boot entry was unreadable.
	FirmwareVersion string `json:"firmware_version,omitempty"`
	// State describes the slot, as in "has booted".
	State string `json:"state,omitempty"`
}

// PortStatus is a network port's wiring.
type PortStatus struct {
	Name string `json:"name"`
	// Link describes what the port is linked to, for people; empty for
	// nothing.
	Link string `json:"link,omitempty"`
	// Linked: the port's link is up.
	Linked bool `json:"linked"`
	// Present, Wired and MTU describe the container's interface named after
	// the port: whether it is there, whether it is wired to the VM, and its MTU.
	Present bool `json:"present,omitempty"`
	Wired   bool `json:"wired,omitempty"`
	MTU     int  `json:"mtu,omitempty"`
	// Held: the port's carrier waits for first-boot provisioning.
	Held bool `json:"held,omitempty"`
	// Carrier is the carrier the guest was last given: on while QEMU runs
	// for a linked port that is not held.
	Carrier bool `json:"carrier"`
}

const statusProgram = "ogvm"

// maxStatusText bounds each free-text field, keeping status.json well
// within what ReadStatus reads even if JSON escaping makes every byte six.
const maxStatusText = 1024

// WriteStatus atomically replaces dir's status.json.
func WriteStatus(dir string, s *Status) error {
	s.Program, s.StatusVersion, s.Updated = statusProgram, StatusVersion, time.Now().UTC()
	snapshot := *s
	texts := []*string{&snapshot.Error, &snapshot.Provisioning, &snapshot.Slot, &snapshot.FirmwareVersion, &snapshot.BootNote, &snapshot.Console, &snapshot.SerialPorts}
	if s.OtherSlot != nil {
		other := *s.OtherSlot
		snapshot.OtherSlot = &other
		texts = append(texts, &other.Name, &other.FirmwareVersion, &other.State)
	}
	for _, text := range texts {
		if len(*text) > maxStatusText {
			*text = strings.ToValidUTF8((*text)[:maxStatusText], "") + "..."
		}
	}
	data, err := json.MarshalIndent(&snapshot, "", "  ")
	if err != nil {
		return err
	}
	if len(data) >= maxStatusFile {
		return fmt.Errorf("status.json would be %d bytes, more than ReadStatus reads", len(data))
	}
	return fsutil.WriteAtomic(filepath.Join(dir, StatusFile), append(data, '\n'), 0o644)
}

// maxStatusFile bounds status.json.
const maxStatusFile = 64 * 1024

// ReadStatus reads dir's status.json.
func ReadStatus(dir string) (*Status, error) {
	s, _, err := ReadStatusData(dir)
	return s, err
}

// ReadStatusData reads dir's status.json, returning it as read too.
func ReadStatusData(dir string) (*Status, []byte, error) {
	data, err := fsutil.ReadRegular(filepath.Join(dir, StatusFile), maxStatusFile)
	if err != nil {
		return nil, nil, err
	}
	var s Status
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, nil, err
	}
	if s.Program != statusProgram {
		return nil, nil, fmt.Errorf("%s is not an ogvm status", filepath.Join(dir, StatusFile))
	}
	return &s, data, nil
}

// Alive reports whether the runner that published s is still running.
func (s *Status) Alive() bool {
	if s.PID <= 0 || s.BootID == "" || s.BootID != BootID() || s.PIDNamespace == "" || s.PIDNamespace != PIDNamespace() {
		return false
	}
	start, err := ProcessStart(s.PID)
	return err == nil && start == s.PIDStart
}

// PIDNamespace identifies this process's PID namespace.
// It is empty if /proc is not that namespace's: its PIDs are not ours.
func PIDNamespace() string {
	self, err := os.Readlink("/proc/self")
	if err != nil || self != strconv.Itoa(os.Getpid()) {
		return ""
	}
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	return ns
}

// BootID returns the kernel's ID of the current boot.
func BootID() string {
	id, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(id))
}

// ProcessStart returns the start time of process pid, in clock ticks since
// boot.
func ProcessStart(pid int) (uint64, error) {
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	// The command name, in parentheses, may contain spaces.
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, os.ErrInvalid
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return 0, os.ErrProcessDone
	}
	return strconv.ParseUint(fields[19], 10, 64)
}
