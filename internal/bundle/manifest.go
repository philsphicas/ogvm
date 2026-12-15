package bundle

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

// The files ogvm uses from a bundle.
const (
	ManifestFile   = "manifest.raucm"
	KernelFile     = "kernel.img"
	KernelSigFile  = "kernel.sig.img"
	CmdlineSigFile = "cmdline.sig.img"
	RootfsFile     = "rootfs.squashfs"
	BLSFile        = "blsconf.img"
	GrubFile       = "grub.cfg"
)

// MaxMetadata bounds the manifest and other small boot files.
const MaxMetadata = 64 * 1024

// MaxBLS bounds a boot loader entry.
const MaxBLS = 8192

// Manifest is what ogvm reads from a bundle's manifest.
type Manifest struct {
	// Version is the firmware version.
	Version string
	// Platform is the platform the firmware is for.
	Platform model.Platform
}

// Extract unpacks the files ogvm uses from the bundle at path, which Verify
// has authenticated as signed by cert, into the new directory dest, and
// checks them against the signed manifest. path must be a private snapshot
// that nothing else can change between Verify and Extract, such as a copy
// in a directory only ogvm writes: the files are read again by path.
func Extract(ctx context.Context, path, dest string, cert *x509.Certificate) (Manifest, error) {
	args := []string{"-no-progress", "-no-xattrs", "-processors", "2", "-d", dest, path,
		ManifestFile, KernelFile, KernelSigFile, CmdlineSigFile, RootfsFile, BLSFile, GrubFile}
	if _, err := tool.Run(ctx, nil, 0, "unsquashfs", args...); err != nil {
		return Manifest{}, err
	}
	return inspect(dest, cert)
}

// inspect checks the extracted files against the manifest: each image's size
// and SHA256, and the kernel's and command line's signatures.
func inspect(dir string, cert *x509.Certificate) (Manifest, error) {
	var m Manifest
	data, err := fsutil.ReadRegular(filepath.Join(dir, ManifestFile), MaxMetadata)
	if err != nil {
		return m, err
	}
	ini, err := parseINI(data)
	if err != nil {
		return m, err
	}
	update := ini["update"]
	platform, ok := model.PlatformForCompatible(update["compatible"])
	if !ok {
		return m, fmt.Errorf("the bundle's compatible %q is not a platform ogvm supports", update["compatible"])
	}
	required := map[string]string{
		"image.rootfs": RootfsFile, "image.kernel": KernelFile, "image.kernelsig": KernelSigFile,
		"image.cmdlinesig": CmdlineSigFile, "image.blsconf": BLSFile,
	}
	for section, name := range required {
		entry := ini[section]
		if entry["filename"] != name {
			return m, fmt.Errorf("unexpected %s image filename", section)
		}
		size, err := strconv.ParseInt(entry["size"], 10, 64)
		if err != nil || size <= 0 || size > MaxBytes {
			return m, fmt.Errorf("invalid size in %s", section)
		}
		sum, actual, err := fsutil.HashRegular(filepath.Join(dir, name), size)
		if err != nil {
			return m, err
		}
		if actual != size || sum != entry["sha256"] {
			return m, fmt.Errorf("%s does not match the manifest's size and SHA256", name)
		}
	}
	// grub.cfg is not in the manifest, but the disk needs it.
	if _, err := fsutil.ReadRegular(filepath.Join(dir, GrubFile), MaxMetadata); err != nil {
		return m, err
	}
	if err := VerifyFile(cert, filepath.Join(dir, KernelFile), filepath.Join(dir, KernelSigFile)); err != nil {
		return m, err
	}
	bls, err := fsutil.ReadRegular(filepath.Join(dir, BLSFile), MaxBLS)
	if err != nil {
		return m, err
	}
	entry, err := ParseBLS(bls, "BOOTNAME")
	if err != nil {
		return m, err
	}
	sig, err := fsutil.ReadRegular(filepath.Join(dir, CmdlineSigFile), maxCert)
	if err != nil {
		return m, err
	}
	if err := VerifySignature(cert, []byte(entry["options"]), sig); err != nil {
		return m, fmt.Errorf("kernel command line: %w", err)
	}
	if update["version"] == "" {
		return m, errors.New("the bundle's manifest has no version")
	}
	return Manifest{Version: update["version"], Platform: platform}, nil
}

func parseINI(data []byte) (map[string]map[string]string, error) {
	result := map[string]map[string]string{}
	section := ""
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			if _, ok := result[section]; ok {
				return nil, fmt.Errorf("duplicate manifest section %s", section)
			}
			result[section] = map[string]string{}
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || section == "" {
			return nil, errors.New("unsupported manifest syntax")
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if _, exists := result[section][key]; exists {
			return nil, fmt.Errorf("duplicate manifest field %s", key)
		}
		result[section][key] = value
	}
	return result, scanner.Err()
}

// blsKey matches a Boot Loader Specification key.
var blsKey = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// ParseBLS parses a Boot Loader Specification entry for slot, whose kernel
// must be slot.bin, and returns its fields. It refuses options that replace
// init.
func ParseBLS(data []byte, slot string) (map[string]string, error) {
	if len(data) > MaxBLS {
		return nil, errors.New("boot entry too large")
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		// A key, then whitespace, then the value.
		i := strings.IndexAny(line, " \t")
		if i < 0 || !blsKey.MatchString(line[:i]) {
			return nil, errors.New("invalid boot entry")
		}
		key, value := line[:i], strings.TrimLeft(line[i:], " \t")
		if _, exists := fields[key]; exists {
			return nil, errors.New("duplicate boot entry field")
		}
		fields[key] = value
	}
	if fields["linux"] != slot+".bin" || fields["options"] == "" {
		return nil, errors.New("unexpected boot entry kernel, or no signed options")
	}
	if strings.ContainsRune(fields["options"], 0) {
		return nil, errors.New("unsafe boot entry options")
	}
	// The kernel splits its command line at the bytes its isspace()
	// accepts, 0xa0 among them (whatever UTF-8 they are part of), and
	// strips a parameter's quotes.
	for _, option := range kernelFields([]byte(fields["options"])) {
		option = bytes.TrimLeft(option, `"`)
		if bytes.HasPrefix(option, []byte("init=")) || bytes.HasPrefix(option, []byte("rdinit=")) {
			return nil, errors.New("unsafe boot entry options")
		}
	}
	return fields, nil
}

// kernelFields splits a command line at the bytes the kernel's parser
// treats as spaces.
func kernelFields(line []byte) [][]byte {
	var fields [][]byte
	start := -1
	for i, b := range line {
		switch b {
		case ' ', '\t', '\n', '\v', '\f', '\r', 0xa0:
			if start >= 0 {
				fields = append(fields, line[start:i])
				start = -1
			}
		default:
			if start < 0 {
				start = i
			}
		}
	}
	if start >= 0 {
		fields = append(fields, line[start:])
	}
	return fields
}
