// Package vmdir manages a VM directory: its lock, its preparation states,
// vm.json and the runner's status snapshot.
//
// A VM directory holds:
//
//	vm.json      identity, pins and first-boot provisioning progress
//	disk.qcow2   the disk
//	tpm/         the software TPM's state
//	logs/        serial and QEMU logs, per boot
//	tmp/         runtime files: sockets, the extracted kernel
//	consoles/    console.sock, unless consoles live elsewhere
//	status.json  the runner's last published status
//	lock         held by the runner and its children
//
// Preparation first writes the marker .ogvm-preparing, then stages its files
// inside the directory, and writes vm.json last: a directory with vm.json is
// a complete VM.
package vmdir

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"syscall"

	"github.com/philsphicas/ogvm/internal/fsutil"
)

// Entries of a VM directory.
const (
	VMFile      = "vm.json"
	DiskFile    = "disk.qcow2"
	TPMDir      = "tpm"
	LogsDir     = "logs"
	TmpDir      = "tmp"
	ConsolesDir = "consoles"
	StatusFile  = "status.json"
	LockFile    = "lock"
)

// stagingMarker marks a directory that ogvm is preparing. It is written
// before anything else and removed after everything else.
const stagingMarker = ".ogvm-preparing"

// prepareDir is preparation's work directory.
const prepareDir = "tmp/prepare"

// owned are the entries, besides vm.json and the lock, that ogvm creates.
var owned = []string{DiskFile, TPMDir, LogsDir, TmpDir, ConsolesDir}

// ignored are entries that do not make a directory non-empty: the lock, the
// status snapshot (published before preparation starts), and a file
// system's lost+found when the directory is a mount point.
var ignored = []string{LockFile, StatusFile, "lost+found"}

// State is what a VM directory holds.
type State int

const (
	// Empty: nothing yet; prepare it.
	Empty State = iota
	// Staging: ogvm's own interrupted preparation; clean it up and retry.
	Staging
	// Complete: a prepared VM; run it.
	Complete
	// Unrelated: something else; refuse it.
	Unrelated
)

func (s State) String() string {
	return [...]string{"empty", "interrupted preparation", "complete", "unrelated"}[s]
}

// Inspect reports the state of dir and, for Unrelated, the entries that
// make it so.
func Inspect(dir string) (State, []string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil, err
	}
	var names []string
	staging := false
	for _, e := range entries {
		switch name := e.Name(); {
		case name == VMFile:
			return Complete, nil, nil
		case name == stagingMarker && e.Type().IsRegular():
			staging = true
		case name == StatusFile && !ownStatus(dir):
			// Someone else's status.json is not ogvm's to replace.
			names = append(names, name)
		case name == "lost+found" && !emptyDir(filepath.Join(dir, name)):
			// Recovered files are someone's.
			names = append(names, name)
		case !slices.Contains(ignored, name) && !isTemp(e):
			names = append(names, name)
		}
	}
	if len(names) == 0 && !staging {
		return Empty, nil, nil
	}
	var unexpected []string
	for _, name := range names {
		if !slices.Contains(owned, name) {
			unexpected = append(unexpected, name)
		}
	}
	if len(unexpected) == 0 && staging {
		return Staging, nil, nil
	}
	// Without the marker, ogvm's names are not ogvm's either.
	if !staging {
		unexpected = names
	}
	sort.Strings(unexpected)
	return Unrelated, unexpected, nil
}

// tempPattern matches the temporary files of ogvm's atomic writes in the
// directory (fsutil.WriteAtomic: ".NAME." and os.CreateTemp's digits),
// which an interrupted write leaves behind.
var tempPattern = regexp.MustCompile(`^\.(vm\.json|status\.json|\.ogvm-preparing)\.[0-9]+$`)

func isTemp(e os.DirEntry) bool { return e.Type().IsRegular() && tempPattern.MatchString(e.Name()) }

// RemoveTemps removes the temporary files that interrupted atomic writes
// left in dir.
func RemoveTemps(dir string) error { return removeTemps(dir, isTemp) }

// runtimeTemp matches the temporary files of the atomic writes to the
// runtime directory (fsutil.WriteAtomic).
var runtimeTemp = regexp.MustCompile(`^\.(attempt\.json|vpd\.bin|initrd\.cpio|initrd\.json|machine\.dtb)\.[0-9]+$`)

// RemoveRuntimeTemps removes the temporary files that interrupted atomic
// writes left in the runtime directory rundir: an initramfs is tens of MiB.
func RemoveRuntimeTemps(rundir string) error {
	return removeTemps(rundir, func(e os.DirEntry) bool { return e.Type().IsRegular() && runtimeTemp.MatchString(e.Name()) })
}

// removeTemps removes the entries of dir that temp matches.
func removeTemps(dir string, temp func(os.DirEntry) bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if temp(e) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// BeginStaging marks dir, which is Empty or Staging, as being prepared and
// returns the staging work directory, tmp/prepare. The marker comes first,
// so an interruption at any later point leaves a directory that Inspect
// recognises as Staging.
func BeginStaging(dir string) (string, error) {
	if err := fsutil.WriteAtomic(filepath.Join(dir, stagingMarker), []byte("ogvm is preparing this VM directory\n"), 0o600); err != nil {
		return "", err
	}
	// Neither tmp nor tmp/prepare may lead outside the directory.
	for _, sub := range []string{TmpDir, prepareDir} {
		path := filepath.Join(dir, sub)
		if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%s is not a directory", path)
		}
	}
	return filepath.Join(dir, prepareDir), nil
}

// CleanStaging removes an interrupted preparation: only the entries ogvm
// creates, never dir itself or its lock. It keeps the marker, so an
// interrupted cleanup is still recognised.
func CleanStaging(dir string) error {
	for _, name := range owned {
		if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return fsutil.SyncDir(dir)
}

// Commit completes a preparation: it writes vm.json, the completion marker,
// and then removes the staging files.
func Commit(dir string, vm *VM) error {
	// What vm.json declares complete must exist, and be durable before it is.
	disk := filepath.Join(dir, DiskFile)
	if info, err := os.Lstat(disk); err != nil {
		return fmt.Errorf("the prepared disk: %w", err)
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("the prepared disk %s is not a regular file", disk)
	}
	if err := syncFile(disk); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(dir, TPMDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			if err := syncFile(filepath.Join(dir, TPMDir, e.Name())); err != nil {
				return err
			}
		}
	}
	for _, sub := range []string{TPMDir, LogsDir, ""} {
		if err := fsutil.SyncDir(filepath.Join(dir, sub)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := vm.Save(dir); err != nil {
		return err
	}
	return FinishedStaging(dir)
}

func syncFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// emptyDir reports whether path is an empty directory, or one this user
// cannot read: a file system's root-only lost+found, which the container's
// supervisor checked as root before handing the directory over.
func emptyDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	return err == nil && len(entries) == 0
}

// ownStatus reports whether dir's status.json is a status snapshot.
func ownStatus(dir string) bool {
	s, err := ReadStatus(dir)
	return err == nil && s.Program == statusProgram
}

// FinishedStaging removes what is left of a preparation once vm.json is
// written: the work directory, then the marker. Without the marker there is
// nothing of a preparation to remove.
func FinishedStaging(dir string) error {
	if _, err := os.Lstat(filepath.Join(dir, stagingMarker)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := CheckTmp(dir); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(dir, prepareDir)); err != nil {
		return err
	}
	// The removal must be durable before the marker's, or a crash could
	// leave the work directory without the marker that identifies it.
	if err := fsutil.SyncDir(filepath.Join(dir, TmpDir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(filepath.Join(dir, stagingMarker)); err != nil {
		return err
	}
	return fsutil.SyncDir(dir)
}

// CheckTmp makes sure dir's tmp, if any, is a directory and not a symlink,
// before anything descends into it.
func CheckTmp(dir string) error {
	info, err := os.Lstat(filepath.Join(dir, TmpDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", filepath.Join(dir, TmpDir))
	}
	return nil
}

// ErrLocked means another process holds the VM directory's lock.
var ErrLocked = errors.New("another ogvm is running this VM directory")

// Lock takes the VM directory's lock. The runner holds it until it and every
// child process that inherits it have exited.
func Lock(dir string) (*os.File, error) {
	path := filepath.Join(dir, LockFile)
	// Never open a FIFO or device named like the lock.
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the lock %s is not a regular file", path)
	}
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open the lock %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("the lock %s is not a regular file", path)
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %w", dir, ErrLocked)
		}
		return nil, fmt.Errorf("cannot take the lock %s: %w", path, err)
	}
	return f, nil
}

// maxLock bounds a lock, which is empty.
const maxLock = 1 << 20

// LockShared takes a shared hold on the lock of dir, a golden image, which
// is typically read-only: the lock must exist, and is not created. Clones
// hold it while they run, so that the golden image cannot run meanwhile
// (Lock takes it exclusively); many clones can hold it at once.
func LockShared(dir string) (*os.File, error) {
	path := filepath.Join(dir, LockFile)
	f, err := fsutil.Open(path, maxLock)
	if err != nil {
		return nil, fmt.Errorf("cannot open the lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("%s: %w", dir, ErrLocked)
		}
		return nil, fmt.Errorf("cannot take the lock %s: %w", path, err)
	}
	return f, nil
}
