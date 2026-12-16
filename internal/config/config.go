// Package config reads ogvm's configuration, which is environment variables
// only, and resolves the VM directory and node name.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/philsphicas/ogvm/internal/fsutil"
)

// The environment variables ogvm reads.
const (
	EnvDir           = "OGVM_DIR"
	EnvConsoles      = "OGVM_CONSOLES"
	EnvAssets        = "OGVM_ASSETS"
	EnvModel         = "OGVM_MODEL"
	EnvFirmware      = "OGVM_FIRMWARE"
	EnvRootPassword  = "OGVM_ROOT_PASSWORD"
	EnvHostname      = "OGVM_HOSTNAME"
	EnvCPUs          = "OGVM_CPUS"
	EnvMemory        = "OGVM_MEMORY"
	EnvStartupConfig = "OGVM_STARTUP_CONFIG"
	EnvGoldenMake    = "OGVM_GOLDEN_MAKE"
	EnvGolden        = "OGVM_GOLDEN"
)

var known = []string{EnvDir, EnvConsoles, EnvAssets, EnvModel, EnvFirmware, EnvRootPassword, EnvHostname, EnvCPUs, EnvMemory, EnvStartupConfig,
	EnvGoldenMake, EnvGolden}

// renamed are variables of ogvm's prototypes, with what to use instead.
var renamed = map[string]string{
	"OGVM_INITIAL_ROOT_PASSWORD":      "use " + EnvRootPassword,
	"OGVM_INITIAL_ROOT_PASSWORD_FILE": "use " + EnvRootPassword + " (lab passwords are not secret, so there is no _FILE variant)",
	"OGVM_ROOT_PASSWORD_FILE":         "use " + EnvRootPassword + " (lab passwords are not secret, so there is no _FILE variant)",
	"OGVM_ROOT_PASSWORD_FD":           "use " + EnvRootPassword,
	"OGVM_BUNDLE":                     "use " + EnvFirmware,
	"OGVM_WIRE_LINKS":                 "it is not needed",
	"OGVM_LINK_WAIT":                  "it is not needed",
	"OGVM_QEMU_BUILD":                 "ogvm uses the QEMU in its asset store (" + EnvAssets + ")",
	"OGVM_QEMU_DIR":                   "ogvm uses the QEMU in its asset store (" + EnvAssets + ")",
	"OGVM_FORWARD_ADDRESS":            "it is not supported",
}

// DefaultRootPassword is the root password set on first boot unless
// OGVM_ROOT_PASSWORD says otherwise.
const DefaultRootPassword = "Opengear1"

// maxPasswordBytes bounds a password typed at the console.
const maxPasswordBytes = 128

// Settings are the values of ogvm's environment variables.
type Settings struct {
	// Model is OGVM_MODEL, or empty.
	Model string
	// Firmware is OGVM_FIRMWARE, or empty.
	Firmware string
	// RootPassword is the password first boot sets, unless OptOut.
	RootPassword string
	// OptOut is true when OGVM_ROOT_PASSWORD is set but empty: first boot
	// provisions nothing.
	OptOut bool
	// Hostname is OGVM_HOSTNAME; empty (or unset) for the node name.
	Hostname string
	// CPUs and MemoryMiB are OGVM_CPUS and OGVM_MEMORY, or 0 for the
	// model's spec.
	CPUs, MemoryMiB int
	// StartupConfig is OGVM_STARTUP_CONFIG: a startup config, if it has a
	// line break, else the path of one; empty for none.
	StartupConfig string
	// GoldenMake is OGVM_GOLDEN_MAKE=1: make a golden image, a VM in its
	// factory state, provisioned with nothing. It implies OptOut.
	GoldenMake bool
	// Golden is OGVM_GOLDEN, an absolute path: the golden image that a VM
	// is created as a clone of; empty for none.
	Golden string
	// Ports are the per-port settings, OGVM_NETn_*, by port number n.
	Ports map[int]Port
	// addressing is what is wrong with OGVM_NETn_ADDR and _GATEWAY.
	addressing error
	// addressingSet: one of them is set.
	addressingSet bool
}

// Environ turns os.Environ-style entries into a map; the first entry of a
// name wins, as with getenv.
func Environ(entries []string) map[string]string {
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, seen := env[name]; !seen {
			env[name] = value
		}
	}
	return env
}

// Parse reads the settings from env. It returns warnings for variables that
// ogvm does not use, and for links in a container, which are ignored there.
// It does not check the provisioning settings, which matter only until
// first-boot provisioning is done: see CheckProvisioning.
func Parse(env map[string]string, inContainer bool) (Settings, []string, error) {
	var s Settings
	warnings := Check(env)
	s.Model = env[EnvModel]
	s.Firmware = env[EnvFirmware]
	s.RootPassword = DefaultRootPassword
	if password, ok := env[EnvRootPassword]; ok {
		s.OptOut, s.RootPassword = password == "", password
	}
	s.Hostname = env[EnvHostname]
	s.StartupConfig = env[EnvStartupConfig]
	if value, ok := env[EnvGoldenMake]; ok {
		if value != "1" {
			return s, warnings, fmt.Errorf("%s=%q: set it to 1 to make a golden image, or unset it", EnvGoldenMake, value)
		}
		// A golden image holds nothing lab-specific: its clones provision
		// themselves.
		for _, name := range []string{EnvHostname, EnvStartupConfig} {
			if _, set := env[name]; set {
				return s, warnings, fmt.Errorf("%s makes a golden image, which is provisioned with nothing: unset %s (its clones use it)", EnvGoldenMake, name)
			}
		}
		if password, set := env[EnvRootPassword]; set && password != "" {
			return s, warnings, fmt.Errorf("%s makes a golden image, which is provisioned with nothing: unset %s (its clones use it)", EnvGoldenMake, EnvRootPassword)
		}
		s.GoldenMake, s.OptOut, s.RootPassword = true, true, ""
	}
	if value, ok := env[EnvGolden]; ok {
		switch {
		case s.GoldenMake:
			return s, warnings, fmt.Errorf("%s and %s cannot both be set: a golden image is not a clone", EnvGoldenMake, EnvGolden)
		case !filepath.IsAbs(value):
			return s, warnings, fmt.Errorf("%s=%q must be an absolute path: the clone's disk refers to the golden image's by it", EnvGolden, value)
		case slices.Contains(strings.Split(value, "/"), ".."):
			// Cleaning it away would ignore a symlink before it.
			return s, warnings, fmt.Errorf("%s=%q must not have .. in it", EnvGolden, value)
		}
		s.Golden = filepath.Clean(value)
	}
	var err error
	if s.CPUs, err = positive(env, EnvCPUs); err != nil {
		return s, warnings, err
	}
	if s.MemoryMiB, err = positive(env, EnvMemory); err != nil {
		return s, warnings, err
	}
	netWarnings, err := s.parseNetwork(env, inContainer)
	if err == nil && s.GoldenMake && s.addressingSet {
		err = fmt.Errorf("%s makes a golden image, which is provisioned with nothing: unset OGVM_NETn_ADDR and _GATEWAY (its clones use them)", EnvGoldenMake)
	}
	return s, append(warnings, netWarnings...), err
}

func positive(env map[string]string, name string) (int, error) {
	value, ok := env[name]
	if !ok {
		return 0, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 || strconv.Itoa(n) != value {
		return 0, fmt.Errorf("%s=%q must be a positive whole number", name, value)
	}
	return n, nil
}

// CheckProvisioning checks the settings that first-boot provisioning uses.
// With the opt-out, nothing is provisioned, so nothing is checked.
func (s Settings) CheckProvisioning() error {
	if s.OptOut {
		return nil
	}
	if err := validPassword(s.RootPassword); err != nil {
		return err
	}
	if s.Hostname != "" && !ValidHostname(s.Hostname) {
		return fmt.Errorf("%s=%q is not a valid hostname: use 1-63 letters, digits and hyphens, not starting or ending with a hyphen", EnvHostname, s.Hostname)
	}
	return s.addressing
}

func validPassword(password string) error {
	switch {
	case len(password) > maxPasswordBytes:
		return fmt.Errorf("%s is longer than %d bytes", EnvRootPassword, maxPasswordBytes)
	case !utf8.ValidString(password):
		return fmt.Errorf("%s is not valid UTF-8", EnvRootPassword)
	case strings.ContainsFunc(password, unicode.IsControl):
		return fmt.Errorf("%s contains a control character, which cannot be typed at a password prompt", EnvRootPassword)
	}
	return nil
}

// FirmwareFile is the bundle that OGVM_FIRMWARE names, with symlinks
// resolved. One that is not there is left for opening it to report.
func (s Settings) FirmwareFile() (string, error) {
	path, err := filepath.EvalSymlinks(s.Firmware)
	if err == nil {
		return path, nil
	}
	if _, lerr := os.Lstat(s.Firmware); lerr != nil {
		return s.Firmware, nil
	}
	// A dangling or looping symlink.
	return "", fmt.Errorf("%s: %w", EnvFirmware, err)
}

// LoadStartupConfig returns the startup config that OGVM_STARTUP_CONFIG
// gives, of at most limit bytes: the value itself if it has a line break
// (as a YAML block in a containerlab topology has), else the file it names.
// It returns nil if OGVM_STARTUP_CONFIG is unset or empty.
func (s Settings) LoadStartupConfig(limit int) ([]byte, error) {
	var config []byte
	switch {
	case s.StartupConfig == "":
		return nil, nil
	case strings.ContainsAny(s.StartupConfig, "\r\n"):
		if len(s.StartupConfig) > limit {
			return nil, fmt.Errorf("%s is %d bytes, more than %d", EnvStartupConfig, len(s.StartupConfig), limit)
		}
		config = []byte(s.StartupConfig)
	default:
		path, err := filepath.EvalSymlinks(s.StartupConfig)
		if err == nil {
			config, err = fsutil.ReadRegular(path, int64(limit))
		}
		if err != nil {
			return nil, fmt.Errorf("%s (a path, since it has no line break): %w", EnvStartupConfig, err)
		}
	}
	switch {
	case !utf8.Valid(config) || bytes.IndexByte(config, 0) >= 0:
		return nil, fmt.Errorf("%s is not text: it has a NUL or invalid UTF-8", EnvStartupConfig)
	case len(bytes.TrimSpace(config)) == 0:
		return nil, fmt.Errorf("%s is blank", EnvStartupConfig)
	}
	return config, nil
}

// startupConfigHeader is a line of an export's header, VERSION="..." or
// SKU="...".
var startupConfigHeader = regexp.MustCompile(`^(VERSION|SKU)="([^"]*)"$`)

// CheckStartupConfig checks that the header of a startup config, which
// ogcli export writes, names the firmware version and the SKU (the model)
// of the guest: ogcli import refuses it otherwise. An empty version is not
// checked.
func CheckStartupConfig(config []byte, model, version string) error {
	for _, line := range strings.Split(string(config), "\n") {
		m := startupConfigHeader.FindStringSubmatch(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(strings.TrimSpace(line), "ogcli "):
			// The header comes first.
			return nil
		case m == nil:
		case m[1] == "VERSION" && version != "" && m[2] != version:
			return fmt.Errorf("%s is for firmware %s (its VERSION line), but this VM runs %s; ogcli import would refuse it: "+
				"export it from %s, or remove that line to import it anyway", EnvStartupConfig, m[2], version, version)
		case m[1] == "SKU" && m[2] != model:
			return fmt.Errorf("%s is for a %s (its SKU line), but this VM is a %s; ogcli import would refuse it: "+
				"export it from a %s, or remove that line to import it anyway", EnvStartupConfig, m[2], model, model)
		}
	}
	return nil
}

// Check returns a warning for each OGVM_* variable in env that ogvm does not
// use, in name order.
func Check(env map[string]string) []string {
	var names []string
	for name := range env {
		if strings.HasPrefix(name, "OGVM_") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var warnings []string
	for _, name := range names {
		if isKnown(name) {
			continue
		}
		if advice, ok := renamed[name]; ok {
			warnings = append(warnings, fmt.Sprintf("%s is not used: %s", name, advice))
			continue
		}
		suggestion := closest(name)
		if m := netVariable.FindStringSubmatch(name); m != nil {
			if isNetSuffix(m[2]) {
				// Parse reports a malformed port number.
				continue
			}
			suggestion = closestNetSuffix(m[1], m[2])
		}
		warning := name + " is not an ogvm variable"
		if suggestion != "" {
			warning += "; did you mean " + suggestion + "?"
		}
		warnings = append(warnings, warning)
	}
	return warnings
}

func isKnown(name string) bool {
	for _, k := range known {
		if name == k {
			return true
		}
	}
	return false
}

// closest returns the known variable nearest to name, if it is near enough
// to be a likely typo.
func closest(name string) string {
	best, bestDistance := "", 4
	for _, k := range known {
		if d := distance(name, k); d < bestDistance {
			best, bestDistance = k, d
		}
	}
	return best
}

// distance is the Levenshtein distance between a and b.
func distance(a, b string) int {
	previous := make([]int, len(b)+1)
	current := make([]int, len(b)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(a); i++ {
		current[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			current[j] = min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
		}
		previous, current = current, previous
	}
	return previous[len(b)]
}

var hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// ValidHostname reports whether name is a single DNS label, which the
// Opengear accepts as its hostname.
func ValidHostname(name string) bool { return hostnamePattern.MatchString(name) }

// ContainerMarker exists only in ogvm's container image.
const ContainerMarker = "/etc/ogvm/container"

// InContainer reports whether ogvm runs in its container image.
func InContainer() bool {
	_, err := os.Lstat(ContainerMarker)
	return err == nil
}

// ContainerDir is the VM directory in a container.
const ContainerDir = "/data"

// Dir resolves the VM directory: arg if given, else OGVM_DIR, else /data in
// a container, else the current directory. It returns an absolute path.
func Dir(arg string, env map[string]string, inContainer bool) (string, error) {
	dir := arg
	switch {
	case dir != "":
	case env[EnvDir] != "":
		dir = env[EnvDir]
	case inContainer:
		dir = ContainerDir
	default:
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if abs == "/" {
		return "", errors.New("refusing to use / as the VM directory")
	}
	return abs, nil
}

// clabNodeName is the environment variable in which containerlab passes the
// node's name (its clab-node-name label).
const clabNodeName = "CLAB_LABEL_CLAB_NODE_NAME"

// NodeName returns the node name: containerlab's node name, or the
// container's hostname, in a container; DIR's base name natively. It names
// a directory (/consoles/NODE), so it must be a plain file name.
func NodeName(env map[string]string, inContainer bool, dir string) (string, error) {
	name := filepath.Base(dir)
	if inContainer {
		name = env[clabNodeName]
		if name == "" {
			var err error
			if name, err = os.Hostname(); err != nil {
				return "", err
			}
		}
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return "", fmt.Errorf("the node name %q cannot name a directory", name)
	}
	return name, nil
}

// GuestHostname returns the guest hostname to set: OGVM_HOSTNAME, else the node
// name, which must then be a valid hostname.
func (s Settings) GuestHostname(node string) (string, error) {
	if s.Hostname != "" {
		return s.Hostname, nil
	}
	if !ValidHostname(node) {
		return "", fmt.Errorf("the node name %q is not a valid hostname; set %s", node, EnvHostname)
	}
	return node, nil
}
