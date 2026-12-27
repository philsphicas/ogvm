package vmdir

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
)

// Schema is the version of vm.json this ogvm writes. It also reads
// AddressesSchema, which v0.1.0 writes and which has no startup config: an
// ogvm that predates them must not take over a first boot that is
// applying one; and StartupConfigSchema, which has no golden images: an
// ogvm that predates them must not run a golden image, which would change
// it under its clones, or a clone. Older schemas, from builds before
// v0.1.0, are refused: such a VM is to be recreated.
const (
	Schema              = 5
	StartupConfigSchema = 4
	AddressesSchema     = 3
)

// readable reports whether this ogvm reads vm.json's schema.
func readable(schema int) bool {
	return schema >= AddressesSchema && schema <= Schema
}

// VM is vm.json: state that ogvm writes, never configuration. It holds the
// VM's permanent identity, hardware and assets, and its first-boot
// provisioning progress; nothing about a single run.
type VM struct {
	Schema int `json:"schema"`
	// ID is the instance ID, random at creation. It determines the SMBIOS
	// serial number and the MAC addresses.
	ID        string     `json:"instance_id"`
	Created   time.Time  `json:"created"`
	CreatedBy string     `json:"created_by"`
	Model     string     `json:"model"`
	Platform  string     `json:"platform"`
	Firmware  Firmware   `json:"firmware"`
	Assets    Assets     `json:"assets"`
	Resources *Resources `json:"resources"`
	// NeverBooted: no slot has finished a boot since the VM was created.
	// Until one has, a failed boot is not evidence against its firmware,
	// whose signature was checked: the slot keeps its trial. A vm.json
	// from an ogvm that did not record this is taken as booted.
	NeverBooted bool `json:"never_booted,omitempty"`
	// TPMInitialized: the software TPM has made its state (TPMStateFile),
	// which the guest may have sealed its disk keys to. From then on, the
	// VM cannot run without that state.
	TPMInitialized bool `json:"tpm_initialized,omitempty"`
	// Provisioning records first-boot provisioning.
	Provisioning Provisioning `json:"provisioning"`
	// Golden is set on a golden image: a VM in its factory state, which
	// clones are made from and which never runs again.
	Golden *Golden `json:"golden,omitempty"`
	// Clone is set on a VM cloned from a golden image.
	Clone *Clone `json:"clone,omitempty"`
}

// Golden image states.
const (
	// GoldenMaking: the golden image's first boot has not finished.
	GoldenMaking = "making"
	// GoldenMade: the golden image is ready to clone.
	GoldenMade = "made"
)

// Golden records a golden image.
type Golden struct {
	// State is GoldenMaking or GoldenMade.
	State string `json:"state"`
	// Made is when it was made.
	Made time.Time `json:"made,omitzero"`
	// DiskSHA256 and TPMSHA256 are the SHA256s of its disk and of its
	// software TPM's state (TPMStateFile) when it was made.
	DiskSHA256 string `json:"disk_sha256,omitempty"`
	TPMSHA256  string `json:"tpm_sha256,omitempty"`
}

// TPMStateFile is the software TPM's state in TPMDir.
const TPMStateFile = "tpm2-00.permall"

// Clone records the golden image a VM was cloned from. The clone's disk is
// an overlay on the golden image's, which must not change.
type Clone struct {
	// Golden is the golden image's directory, an absolute path: its disk is
	// the clone disk's backing file, by that path.
	Golden string `json:"golden"`
	// InstanceID is the golden image's instance ID. A clone of a golden
	// image on the legacy BIOS keeps its serial number, which its disk keys
	// are sealed against.
	InstanceID string `json:"golden_instance_id"`
	// DiskSHA256, DiskSize and DiskModTime are the golden image's disk's
	// when the clone was made; later runs check its size and time.
	DiskSHA256  string    `json:"disk_sha256"`
	DiskSize    int64     `json:"disk_size"`
	DiskModTime time.Time `json:"disk_mtime"`
}

// Firmware identifies the bundle the VM was created from.
type Firmware struct {
	Version      string `json:"version"`
	BundleSHA256 string `json:"bundle_sha256"`
	// SignerSHA256 is the pinned fingerprint of the signing certificate,
	// SignerCertificate the certificate (PEM), which the boot checks the
	// kernel with and the BIOS publishes to the guest.
	SignerSHA256      string `json:"signer_sha256"`
	SignerCertificate string `json:"signer_certificate"`
}

// Assets records the read-only assets the VM runs with. Only what the
// firmware's disk keys are sealed against is pinned: the OM2200 BIOS. The
// rest records what the VM last used, for people: each run uses this ogvm's
// own. (Through v0.2.0, ogvm pinned them all; it reads them as records.)
// A boot records them before the guest starts.
type Assets struct {
	// QEMU and QEMUManifestSHA256 are the QEMU build the VM last used: that
	// of its last boot or, before its first, of its creation (a clone's, its
	// golden image's).
	QEMU               string `json:"qemu"`
	QEMUManifestSHA256 string `json:"qemu_manifest_sha256"`
	// BIOSSHA256 is the OM2200 BIOS, which the VM keeps.
	BIOSSHA256 string `json:"bios_sha256,omitempty"`
	// Kernels are the SHA256s of the CM8100 ogvm kernels the VM last
	// booted (a new clone, its golden image's), by the release of the firmware kernel each stands in for. The
	// map is replaced, never changed, when one is recorded.
	Kernels map[string]string `json:"kernels,omitempty"`
}

// Resources are the VM's CPUs and memory at creation, which later runs
// keep unless their settings change them (but see LegacyBIOS).
type Resources struct {
	CPUs      int `json:"cpus"`
	MemoryMiB int `json:"memory_mib"`
}

// Provisioning is the progress of first-boot provisioning. Each step is
// applied once; afterwards the guest owns its result.
type Provisioning struct {
	// OptedOut: OGVM_ROOT_PASSWORD was empty, so nothing is provisioned.
	OptedOut bool `json:"opted_out,omitempty"`
	// PendingRootPassword is the password being set, recorded before the
	// guest is asked to take it, so an interrupted change can be resumed.
	PendingRootPassword string `json:"pending_root_password,omitempty"`
	// RootPassword is the password the root password step set, kept until
	// provisioning is complete.
	RootPassword string `json:"root_password,omitempty"`
	// DefaultPassword: provisioning used ogvm's public default and
	// imported no startup config that could have replaced it.
	DefaultPassword bool `json:"default_password,omitempty"`
	// Addresses are the static addresses the address step gives, recorded
	// as it starts; each records whether it was given.
	Addresses []Address `json:"addresses,omitempty"`
	// AddressesDone: the address step is done.
	AddressesDone bool `json:"addresses_done,omitempty"`
	// Hostname is the hostname the hostname step set.
	Hostname string `json:"hostname,omitempty"`
	// StartupConfig is the SHA256 of the startup config whose import
	// started, recorded as it starts.
	StartupConfig string `json:"startup_config,omitempty"`
	// StartupConfigApplied: its import succeeded.
	StartupConfigApplied bool `json:"startup_config_applied,omitempty"`
	// StartupConfigPartial: its import was interrupted and could not be
	// applied again, so the guest may hold only part of it.
	StartupConfigPartial bool `json:"startup_config_partial,omitempty"`
	// ImportCrashed is the SHA256 of a startup config that ogcli import
	// crashed on once; RestoreCrashed: ogcli restore crashed as it undid an
	// interrupted import. Each is tried once more.
	ImportCrashed  string `json:"import_crashed,omitempty"`
	RestoreCrashed bool   `json:"restore_crashed,omitempty"`
	// CrashedStartupConfig is the SHA256 of a startup config ogcli import
	// crashed on twice, which is not imported again; StartupConfigCrash is
	// the exception it crashed with.
	CrashedStartupConfig string `json:"crashed_startup_config,omitempty"`
	StartupConfigCrash   string `json:"startup_config_crash,omitempty"`
	// IdentityRegenerated: a clone made its own SSH keys, HTTPS
	// certificate and machine ID, in place of its golden image's.
	IdentityRegenerated bool `json:"identity_regenerated,omitempty"`
	// Complete: every step is done and the console was logged out.
	Complete bool `json:"complete,omitempty"`
}

// String describes the address, as in "net3 10.0.1.2/30 via 10.0.1.1".
func (a Address) String() string {
	if a.Gateway != "" {
		return a.Port + " " + a.Address + " via " + a.Gateway
	}
	return a.Port + " " + a.Address
}

// Address is a static address that provisioning gives a port.
type Address struct {
	Port string `json:"port"`
	// Address is the IPv4 address and prefix length, as in 10.0.1.2/30.
	Address string `json:"address"`
	// Gateway is the IPv4 gateway, if any.
	Gateway string `json:"gateway,omitempty"`
	// Connection is the guest's connection being updated, if any.
	Connection string `json:"connection,omitempty"`
	// Applied: the guest has it.
	Applied bool `json:"applied,omitempty"`
}

// Parse returns the address and gateway (invalid if none).
func (a Address) Parse() (netip.Prefix, netip.Addr, error) {
	p, err := netip.ParsePrefix(a.Address)
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, netip.Addr{}, fmt.Errorf("invalid address %q", a.Address)
	}
	var gw netip.Addr
	if a.Gateway != "" {
		if gw, err = netip.ParseAddr(a.Gateway); err != nil || !gw.Is4() {
			return netip.Prefix{}, netip.Addr{}, fmt.Errorf("invalid gateway %q", a.Gateway)
		}
	}
	return p, gw, nil
}

// checkAddresses checks recorded addresses as requested ones are: each on
// one of m's ports, at most one per port, a host address, and a gateway,
// on one port at most, that is another host in its prefix.
func checkAddresses(addrs []Address, m model.Model) error {
	ports := map[string]bool{}
	gateways := 0
	for _, a := range addrs {
		if !slices.ContainsFunc(m.Ports, func(p model.Port) bool { return p.Name == a.Port }) {
			return fmt.Errorf("%q is not a port of the %s", a.Port, m.Name)
		}
		if ports[a.Port] {
			return fmt.Errorf("%s has two addresses", a.Port)
		}
		ports[a.Port] = true
		if !connectionPattern.MatchString(a.Connection) {
			return fmt.Errorf("%s: invalid connection id %q", a.Port, a.Connection)
		}
		prefix, gw, err := a.Parse()
		if err == nil {
			err = config.CheckHost(prefix)
		}
		if err == nil && gw.IsValid() {
			gateways++
			err = config.CheckGateway(prefix, gw)
		}
		if err != nil {
			return fmt.Errorf("%s %s: %w", a.Port, a.Address, err)
		}
	}
	if gateways > 1 {
		return errors.New("more than one gateway")
	}
	return nil
}

// connectionPattern is what a guest connection's id can be.
var connectionPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{0,64}$`)

var (
	idPattern     = regexp.MustCompile(`^[0-9a-f]{24}$`)
	buildPattern  = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-[0-9a-f]{12}$`)
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// NewID returns a random instance ID.
func NewID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NeedsTPMState reports whether vm.json shows that the VM cannot run
// without its TPM state: its TPM was initialized or, for a VM from an ogvm
// that did not record that, provisioning got past the guest's login.
func (vm *VM) NeedsTPMState() bool {
	p := vm.Provisioning
	return vm.TPMInitialized || p.PendingRootPassword != "" || p.RootPassword != "" || p.Complete && !p.OptedOut
}

// Serial is the serial number. A clone of a golden image on the legacy
// BIOS has its golden image's: its disk keys are sealed against firmware
// measurements that include it.
func (vm *VM) Serial() string {
	if vm.Clone != nil && vm.LegacyBIOS() { // Legacy BIOS
		return "VM-LAB-" + vm.Clone.InstanceID
	}
	return "VM-LAB-" + vm.ID
}

// MAC is the MAC address of network port i (0 for net1): locally
// administered and unicast (0x52), then 32 bits of the instance ID, then
// the port.
func (vm *VM) MAC(i int) string {
	return fmt.Sprintf("52:%s:%s:%s:%s:%02x", vm.ID[0:2], vm.ID[2:4], vm.ID[4:6], vm.ID[6:8], i)
}

// Load reads dir's vm.json.
func Load(dir string) (*VM, error) {
	path := filepath.Join(dir, VMFile)
	data, err := fsutil.ReadRegular(path, maxVMFile)
	if err != nil {
		return nil, err
	}
	var vm VM
	if err := json.Unmarshal(data, &vm); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	switch {
	case vm.Schema > 0 && vm.Schema < AddressesSchema:
		return nil, fmt.Errorf("%s has schema %d, from a build of ogvm before v0.1.0, which this ogvm does not read: recreate this VM", path, vm.Schema)
	case !readable(vm.Schema):
		return nil, fmt.Errorf("%s has schema %d, which this ogvm does not read (it reads %d to %d)", path, vm.Schema, AddressesSchema, Schema)
	}
	if err := vm.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &vm, nil
}

func (vm *VM) validate() error {
	switch {
	case !readable(vm.Schema):
		return fmt.Errorf("schema %d is not %d to %d", vm.Schema, AddressesSchema, Schema)
	case vm.Resources == nil:
		return errors.New("no resources")
	case !idPattern.MatchString(vm.ID):
		return errors.New("invalid instance ID")
	case vm.Model == "" || vm.Platform == "":
		return errors.New("no model or platform")
	case vm.Firmware.Version == "" || !sha256Pattern.MatchString(vm.Firmware.BundleSHA256) ||
		!sha256Pattern.MatchString(vm.Firmware.SignerSHA256) || vm.Firmware.SignerCertificate == "":
		return errors.New("invalid firmware identity")
	case vm.Resources.CPUs <= 0 || vm.Resources.MemoryMiB <= 0:
		return errors.New("invalid resources")
	case !buildPattern.MatchString(vm.Assets.QEMU) || !sha256Pattern.MatchString(vm.Assets.QEMUManifestSHA256) ||
		vm.Assets.BIOSSHA256 != "" && !sha256Pattern.MatchString(vm.Assets.BIOSSHA256):
		return errors.New("invalid assets")
	}
	m, err := model.Lookup(vm.Model)
	if err != nil {
		return err
	}
	if err := checkAddresses(vm.Provisioning.Addresses, m); err != nil {
		return fmt.Errorf("provisioning addresses: %w", err)
	}
	if p := vm.Provisioning; p.StartupConfig != "" && (!sha256Pattern.MatchString(p.StartupConfig) || p.OptedOut || vm.Schema < StartupConfigSchema) ||
		p.StartupConfig == "" && (p.StartupConfigApplied || p.StartupConfigPartial) || p.StartupConfigApplied && p.StartupConfigPartial ||
		p.Complete && p.StartupConfig != "" && !p.StartupConfigApplied && !p.StartupConfigPartial ||
		p.CrashedStartupConfig != "" && !sha256Pattern.MatchString(p.CrashedStartupConfig) ||
		p.ImportCrashed != "" && !sha256Pattern.MatchString(p.ImportCrashed) ||
		(p.CrashedStartupConfig == "") != (p.StartupConfigCrash == "") || len(p.StartupConfigCrash) > 1024 {
		return errors.New("invalid startup config progress")
	}
	if string(m.Platform) != vm.Platform {
		return fmt.Errorf("%s is %s, not %s", vm.Model, m.Platform, vm.Platform)
	}
	if err := vm.validateGolden(); err != nil {
		return err
	}
	for release, sum := range vm.Assets.Kernels {
		if !assets.ReleasePattern.MatchString(release) || !sha256Pattern.MatchString(sum) {
			return errors.New("invalid kernel record")
		}
	}
	switch m.Platform {
	case model.OM2200:
		if vm.Assets.BIOSSHA256 == "" || len(vm.Assets.Kernels) != 0 {
			return errors.New("an OM2200 has a BIOS and no kernels")
		}
	case model.CM8100:
		if vm.Assets.BIOSSHA256 != "" || len(vm.Assets.Kernels) == 0 {
			return errors.New("a CM8100 has kernels and no BIOS")
		}
	}
	cert, err := bundle.ParseCertificate([]byte(vm.Firmware.SignerCertificate))
	if err != nil {
		return fmt.Errorf("signer certificate: %w", err)
	}
	if bundle.CertPin(cert) != vm.Firmware.SignerSHA256 {
		return errors.New("the signer certificate does not match its pin")
	}
	return nil
}

// validateGolden checks the golden image or clone records.
func (vm *VM) validateGolden() error {
	g, c := vm.Golden, vm.Clone
	switch {
	case g == nil && c == nil && !vm.Provisioning.IdentityRegenerated:
		return nil
	case vm.Schema <= StartupConfigSchema:
		return fmt.Errorf("schema %d with a golden image or clone record", vm.Schema)
	case g != nil && c != nil:
		return errors.New("both a golden image and a clone")
	case g != nil && !reflect.DeepEqual(vm.Provisioning, Provisioning{OptedOut: true, Complete: true}):
		return errors.New("a golden image with first-boot provisioning")
	case g != nil && g.State == GoldenMaking && (!g.Made.IsZero() || g.DiskSHA256 != "" || g.TPMSHA256 != ""):
		return errors.New("a golden image being made with a made time, disk_sha256 or tpm_sha256")
	case g != nil && g.State == GoldenMade && (g.Made.IsZero() || !sha256Pattern.MatchString(g.DiskSHA256) || !sha256Pattern.MatchString(g.TPMSHA256)):
		return errors.New("a made golden image without a valid made time, disk_sha256 or tpm_sha256")
	case g != nil && g.State != GoldenMaking && g.State != GoldenMade:
		return fmt.Errorf("unknown golden image state %q", g.State)
	case c == nil && vm.Provisioning.IdentityRegenerated:
		return errors.New("an identity regenerated, but not a clone")
	case c != nil && (!filepath.IsAbs(c.Golden) || filepath.Clean(c.Golden) != c.Golden || !idPattern.MatchString(c.InstanceID) ||
		!sha256Pattern.MatchString(c.DiskSHA256) || c.DiskSize <= 0 || c.DiskModTime.IsZero()):
		return errors.New("invalid clone record")
	}
	return nil
}

// Save atomically replaces dir's vm.json.
func (vm *VM) Save(dir string) error {
	// What this ogvm writes is its own schema.
	if readable(vm.Schema) {
		vm.Schema = Schema
	}
	if err := vm.validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(vm, "", "  ")
	if err != nil {
		return err
	}
	if len(data) >= maxVMFile {
		return fmt.Errorf("vm.json would be %d bytes, more than Load reads", len(data))
	}
	return fsutil.WriteAtomic(filepath.Join(dir, VMFile), append(data, '\n'), 0o600)
}

// maxVMFile bounds vm.json.
const maxVMFile = 1024 * 1024
