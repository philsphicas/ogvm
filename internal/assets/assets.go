// Package assets finds and checks ogvm's read-only assets: its QEMU builds,
// the OM2200 BIOS and the CM8100 ogvm kernels. They are installed in an
// asset store, which ogvm never writes, and are pinned by SHA256 in
// assets.txt.
package assets

import (
	"bufio"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
)

//go:embed assets.txt
var pinnedText string

// QEMUBuild is a pinned build of ogvm's QEMU.
type QEMUBuild struct {
	// ID names the build: the QEMU version and a digest of its inputs.
	ID string
	// URL and ArchiveSHA256 are where the build's archive is published
	// and its SHA256.
	URL, ArchiveSHA256 string
	// ManifestSHA256 is the SHA256 of the build's manifest, which lists
	// the SHA256 of each of its files.
	ManifestSHA256 string
}

// BIOS is a pinned OM2200 BIOS.
type BIOS struct {
	Name, URL, SHA256 string
}

// Kernel is a pinned CM8100 ogvm kernel: upstream Linux at the version of
// the firmware's own kernel, Release, which boots the firmware's initramfs
// and root file system on QEMU's virt machine.
type Kernel struct {
	Release, URL, SHA256 string
}

// Pins are the assets this ogvm knows. Every run uses its platform's QEMU
// build and, for each firmware kernel release, the last kernel; new VMs use
// the last BIOS, which they keep.
type Pins struct {
	// QEMU is every platform's QEMU build. They can be the same.
	QEMU    map[model.Platform]QEMUBuild
	BIOS    []BIOS
	Kernels []Kernel
}

var (
	// ReleasePattern matches a CM8100 kernel release.
	ReleasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-og$`)
	buildPattern   = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+-[0-9a-f]{12}$`)
	namePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	sha256Pattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Pinned returns the assets pinned in this ogvm.
func Pinned() Pins {
	p, err := parsePins(pinnedText)
	if err != nil {
		panic(err)
	}
	return p
}

func parsePins(text string) (Pins, error) {
	var p Pins
	// named is the ID of each platform's QEMU build, and builds are those
	// that a line gives the URL and SHA256s of.
	named, builds := map[model.Platform]string{}, map[string]QEMUBuild{}
	for n, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		bad := fmt.Errorf("assets.txt line %d is invalid", n+1)
		switch {
		case fields[0] == "qemu" && (len(fields) == 3 || len(fields) == 6):
			platform, id := model.Platform(fields[1]), fields[2]
			if _, ok := model.SpecFor(platform); !ok || named[platform] != "" || !buildPattern.MatchString(id) {
				return p, bad
			}
			named[platform] = id
			if len(fields) == 3 {
				continue
			}
			b := QEMUBuild{ID: id, URL: fields[3], ArchiveSHA256: fields[4], ManifestSHA256: fields[5]}
			if _, again := builds[id]; again || !strings.HasPrefix(b.URL, "https://") ||
				!sha256Pattern.MatchString(b.ArchiveSHA256) || !sha256Pattern.MatchString(b.ManifestSHA256) {
				return p, bad
			}
			builds[id] = b
		case fields[0] == "bios" && len(fields) == 4:
			b := BIOS{Name: fields[1], URL: fields[2], SHA256: fields[3]}
			if !namePattern.MatchString(b.Name) || !strings.HasPrefix(b.URL, "https://") || !sha256Pattern.MatchString(b.SHA256) {
				return p, bad
			}
			p.BIOS = append(p.BIOS, b)
		case fields[0] == "kernel" && len(fields) == 4:
			k := Kernel{Release: fields[1], URL: fields[2], SHA256: fields[3]}
			if !ReleasePattern.MatchString(k.Release) || !strings.HasPrefix(k.URL, "https://") || !sha256Pattern.MatchString(k.SHA256) {
				return p, bad
			}
			p.Kernels = append(p.Kernels, k)
		default:
			return p, bad
		}
	}
	p.QEMU = map[model.Platform]QEMUBuild{}
	for _, platform := range model.Platforms() {
		id := named[platform]
		if id == "" {
			return p, fmt.Errorf("assets.txt names no QEMU build for %s", platform)
		}
		b, ok := builds[id]
		if !ok {
			return p, fmt.Errorf("assets.txt names the QEMU build %s for %s, but no line has its URL and SHA256s", id, platform)
		}
		p.QEMU[platform] = b
	}
	if len(p.BIOS) == 0 || len(p.Kernels) == 0 {
		return p, errors.New("assets.txt must pin a BIOS and a kernel")
	}
	return p, nil
}

// CurrentQEMU is the QEMU build every run of a VM of platform uses.
func (p Pins) CurrentQEMU(platform model.Platform) QEMUBuild { return p.QEMU[platform] }

// CurrentBIOS is the BIOS new VMs use.
func (p Pins) CurrentBIOS() BIOS { return p.BIOS[len(p.BIOS)-1] }

// BIOSBySHA256 returns the pinned BIOS with SHA256 sum, if any.
func (p Pins) BIOSBySHA256(sum string) (BIOS, bool) {
	for _, b := range p.BIOS {
		if b.SHA256 == sum {
			return b, true
		}
	}
	return BIOS{}, false
}

// CurrentKernel is the ogvm kernel that boots a firmware kernel of
// release.
func (p Pins) CurrentKernel(release string) (Kernel, bool) {
	for i := len(p.Kernels) - 1; i >= 0; i-- {
		if p.Kernels[i].Release == release {
			return p.Kernels[i], true
		}
	}
	return Kernel{}, false
}

// KernelReleases lists the releases that have an ogvm kernel.
func (p Pins) KernelReleases() []string {
	var releases []string
	for _, k := range p.Kernels {
		if !slices.Contains(releases, k.Release) {
			releases = append(releases, k.Release)
		}
	}
	return releases
}

// Store is an asset store: a directory holding qemu/BUILD/,
// bios/SHA256.bin and kernels/SHA256.zImage.
type Store struct {
	Dir string
}

// SystemDir is the asset store of the container image, or of an
// installation.
const SystemDir = "/usr/share/ogvm"

// Locate returns the asset store: explicit (OGVM_ASSETS) if set, else
// /usr/share/ogvm if it exists, else ~/.cache/ogvm.
func Locate(explicit string) (Store, error) {
	if explicit != "" {
		abs, err := filepath.Abs(explicit)
		return Store{abs}, err
	}
	if info, err := os.Stat(SystemDir); err == nil && info.IsDir() {
		return Store{SystemDir}, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return Store{}, fmt.Errorf("no asset store: set OGVM_ASSETS (%w)", err)
	}
	return Store{filepath.Join(cache, "ogvm")}, nil
}

func (s Store) missing(asset string, err error) error {
	err = fmt.Errorf("the asset store %s does not have %s: %w", s.Dir, asset, err)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w; if you use your own store, run 'sh container/fetch-assets.sh DIR' from this version's source or unset OGVM_ASSETS", err)
	}
	return err
}

// QEMU is a checked QEMU build.
type QEMU struct {
	// Dir is the build's directory.
	Dir string
}

// Bin returns the path of the build's program name.
func (q QEMU) Bin(name string) string { return filepath.Join(q.Dir, "bin", name) }

// buildManifest is where a build lists its files' SHA256s.
const buildManifest = "share/doc/ogvm-qemu/build-manifest.txt"

// QEMU returns the store's build id, after checking that its build manifest
// has SHA256 manifestSHA256 and that every file it lists matches it.
func (s Store) QEMU(id, manifestSHA256 string) (QEMU, error) {
	if !buildPattern.MatchString(id) {
		return QEMU{}, fmt.Errorf("invalid QEMU build %q", id)
	}
	dir := filepath.Join(s.Dir, "qemu", id)
	missing := func(err error) error {
		return s.missing("ogvm's QEMU build "+id, err)
	}
	if err := noSymlinks(s.Dir, filepath.Join("qemu", id, buildManifest)); err != nil {
		return QEMU{}, missing(err)
	}
	manifest := filepath.Join(dir, buildManifest)
	data, err := fsutil.ReadRegular(manifest, 1024*1024)
	if err != nil {
		return QEMU{}, missing(err)
	}
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != manifestSHA256 {
		return QEMU{}, fmt.Errorf("%s does not match its pinned SHA256", manifest)
	}
	files, err := manifestFiles(string(data))
	if err != nil {
		return QEMU{}, fmt.Errorf("%s: %w", manifest, err)
	}
	for name, want := range files {
		if err := noSymlinks(dir, name); err != nil {
			return QEMU{}, missing(err)
		}
		got, executable, err := hashFile(filepath.Join(dir, name))
		if err != nil {
			return QEMU{}, missing(err)
		}
		if got != want {
			return QEMU{}, fmt.Errorf("%s in ogvm's QEMU build %s does not match its build manifest", name, id)
		}
		if strings.HasPrefix(name, "bin/") && !executable {
			return QEMU{}, fmt.Errorf("%s in ogvm's QEMU build %s is not executable", name, id)
		}
	}
	return QEMU{Dir: dir}, nil
}

// noSymlinks checks that no component of rel below base is a symlink: the
// store's files must be its own, not links to files someone else can
// change.
func noSymlinks(base, rel string) error {
	path := base
	for _, part := range strings.Split(filepath.Dir(rel), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a directory", path)
		}
	}
	return nil
}

// maxAssetFile bounds a file of a QEMU build.
const maxAssetFile = 256 << 20

// manifestFiles reads the "# Files (SHA256)" section of a build manifest:
// lines of SHA256, two spaces and a relative path.
func manifestFiles(text string) (map[string]string, error) {
	files := map[string]string{}
	in := false
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			in = line == "# Files (SHA256)"
			continue
		}
		if !in || line == "" {
			continue
		}
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || !sha256Pattern.MatchString(sum) || name == "" || filepath.IsAbs(name) ||
			filepath.Clean(name) != name || strings.HasPrefix(name, "../") {
			return nil, fmt.Errorf("invalid file line %q", line)
		}
		files[name] = sum
	}
	if len(files) == 0 {
		return nil, errors.New("the build manifest lists no files")
	}
	return files, scanner.Err()
}

// hashFile returns the SHA256 of the regular file at path, of at most
// maxAssetFile bytes, and whether it is executable.
func hashFile(path string) (string, bool, error) {
	file, err := fsutil.Open(path, maxAssetFile)
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(file, maxAssetFile+1))
	if err != nil {
		return "", false, err
	}
	if n > maxAssetFile {
		return "", false, fmt.Errorf("%s grew past %d bytes", path, maxAssetFile)
	}
	// Executable by this user, not merely by someone.
	return hex.EncodeToString(h.Sum(nil)), syscall.Access(path, 1) == nil, nil
}

// maxBIOS bounds a BIOS image.
const maxBIOS = 1024 * 1024

// BIOS returns the path of the store's BIOS with SHA256 sum, after checking
// it.
func (s Store) BIOS(sum string) (string, error) {
	if !sha256Pattern.MatchString(sum) {
		return "", fmt.Errorf("invalid BIOS SHA256 %q", sum)
	}
	path := filepath.Join(s.Dir, "bios", sum+".bin")
	if err := noSymlinks(s.Dir, filepath.Join("bios", sum+".bin")); err != nil {
		return "", s.missing("the BIOS "+sum, err)
	}
	got, _, err := fsutil.HashRegular(path, maxBIOS)
	if err != nil {
		return "", s.missing("the BIOS "+sum, err)
	}
	if got != sum {
		return "", fmt.Errorf("%s does not match its SHA256", path)
	}
	return path, nil
}

// maxKernel bounds an ogvm kernel.
const maxKernel = 64 << 20

// Kernel returns the path of the store's ogvm kernel with SHA256 sum, after
// checking it.
func (s Store) Kernel(sum string) (string, error) {
	if !sha256Pattern.MatchString(sum) {
		return "", fmt.Errorf("invalid kernel SHA256 %q", sum)
	}
	rel := filepath.Join("kernels", sum+".zImage")
	if err := noSymlinks(s.Dir, rel); err != nil {
		return "", s.missing("the ogvm kernel "+sum, err)
	}
	path := filepath.Join(s.Dir, rel)
	got, _, err := fsutil.HashRegular(path, maxKernel)
	if err != nil {
		return "", s.missing("the ogvm kernel "+sum, err)
	}
	if got != sum {
		return "", fmt.Errorf("%s does not match its SHA256", path)
	}
	return path, nil
}
