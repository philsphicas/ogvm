package vmdir

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	// Paused says since when, and why, QEMU has paused the guest while it
	// runs: the disk that holds the VM is full. Login and Access are left
	// out meanwhile.
	Paused string `json:"paused,omitempty"`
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
	// FallbackToNew is vm.json's record, not just this boot's.
	FallbackToNew bool `json:"fallback_to_new,omitempty"`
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

// WriteStatus atomically replaces dir's status.json with s.
func WriteStatus(dir string, s *Status) error {
	data, err := MarshalStatus(s)
	if err != nil {
		return err
	}
	return WriteStatusData(dir, s, data)
}

// MarshalStatus stamps s and returns the snapshot of it that status.json
// holds.
func MarshalStatus(s *Status) ([]byte, error) {
	s.Program, s.StatusVersion, s.Updated = statusProgram, StatusVersion, time.Now().UTC()
	snapshot := *s
	if snapshot.Paused != "" {
		// Nobody can sign in meanwhile.
		snapshot.Login, snapshot.Access = "", nil
	}
	texts := []*string{&snapshot.Error, &snapshot.Paused, &snapshot.Provisioning, &snapshot.Slot, &snapshot.FirmwareVersion, &snapshot.BootNote, &snapshot.Console, &snapshot.SerialPorts}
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
		return nil, err
	}
	if len(data) >= maxStatusFile {
		return nil, fmt.Errorf("status.json would be %d bytes, more than ReadStatus reads", len(data))
	}
	return append(data, '\n'), nil
}

// WriteStatusData atomically replaces dir's status.json with data, from
// MarshalStatus of s. It doesn't wait until the disk has it, which on a slow
// disk would make a live runner's status stale: what must survive a crash of
// the host is in vm.json. But a crash can then leave status.json empty, so it
// does wait while there is no vm.json, as Inspect would take dir for someone
// else's, and for the last status, which no later one repairs.
func WriteStatusData(dir string, s *Status, data []byte) error {
	write := fsutil.Replace
	_, err := os.Lstat(filepath.Join(dir, VMFile))
	if err != nil || s.State == StateStopped || s.State == StateFailed {
		write = fsutil.WriteAtomic
	}
	return write(filepath.Join(dir, StatusFile), data, 0o644)
}

// StatusCopyDir is where a runner keeps a copy of its status besides
// status.json, which it cannot update while the disk that holds the VM is
// full. It is a tmpfs, so in memory, that every container has too. Tests
// change it.
var StatusCopyDir = "/dev/shm"

// statusCopy returns the path of the copy of dir's status, named after
// dir's device and inode, whatever path leads to dir, and dir's owner,
// whose copy it must be.
func statusCopy(dir string) (string, uint32, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", 0, fmt.Errorf("%s: no inode number", dir)
	}
	return filepath.Join(StatusCopyDir, fmt.Sprintf("ogvm-status-%d-%d.json", st.Dev, st.Ino)), st.Uid, nil
}

// WriteStatusCopy atomically replaces the copy of dir's status with data,
// from MarshalStatus.
func WriteStatusCopy(dir string, data []byte) error {
	path, _, err := statusCopy(dir)
	if err != nil {
		return err
	}
	return fsutil.WriteAtomic(path, data, 0o600)
}

// RemoveStatusCopy removes the copy of dir's status, if there is one.
func RemoveStatusCopy(dir string) error {
	path, _, err := statusCopy(dir)
	if err == nil {
		err = os.Remove(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// maxStatusFile bounds status.json.
const maxStatusFile = 64 * 1024

// ReadStatus reads dir's status, as ReadStatusData does.
func ReadStatus(dir string) (*Status, error) {
	s, _, err := ReadStatusData(dir)
	return s, err
}

// ReadStatusData reads dir's status, returning it as read too: status.json,
// or the runner's copy where that is newer and from the same run or a
// runner that is alive, or where status.json is unreadable and the runner
// is alive. A copy can outlive its runner, and even its container, if that
// shares the host's /dev/shm.
func ReadStatusData(dir string) (*Status, []byte, error) {
	// The copy first, and whether its runner is alive: a run that ends
	// meanwhile has written its last status.json, which this then reads, or
	// could not, and then the copy counts.
	c, copied, copyErr := readStatusCopy(dir)
	alive := copyErr == nil && c.Alive()
	s, data, err := readStatus(dir)
	if copyErr == nil && ((err == nil && c.Updated.After(s.Updated) && (c.RunID == s.RunID || alive)) || (err != nil && alive)) {
		return c, copied, nil
	}
	return s, data, err
}

// readStatus reads dir's status.json.
func readStatus(dir string) (*Status, []byte, error) {
	path := filepath.Join(dir, StatusFile)
	data, err := fsutil.ReadRegular(path, maxStatusFile)
	if err != nil {
		return nil, nil, err
	}
	s, err := parseStatus(path, data)
	return s, data, err
}

// readStatusCopy reads the copy of dir's status.
func readStatusCopy(dir string) (*Status, []byte, error) {
	path, owner, err := statusCopy(dir)
	if err != nil {
		return nil, nil, err
	}
	file, err := fsutil.OpenRegular(path, maxStatusFile)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	// Anyone can write to /dev/shm: the copy must be from the runner, which
	// owns status.json, from dir's owner, or from root.
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid != owner && st.Uid != 0 && !ownedBy(filepath.Join(dir, StatusFile), st.Uid)) {
		return nil, nil, fmt.Errorf("%s is not from the owner of %s", path, dir)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxStatusFile+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) == 0 || len(data) > maxStatusFile {
		return nil, nil, fmt.Errorf("%s changed size while being read", path)
	}
	s, err := parseStatus(path, data)
	return s, data, err
}

// ownedBy reports whether path is a regular file of uid's.
func ownedBy(path string, uid uint32) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uid
}

func parseStatus(path string, data []byte) (*Status, error) {
	var s Status
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	if s.Program != statusProgram {
		return nil, fmt.Errorf("%s is not an ogvm status", path)
	}
	return &s, nil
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
