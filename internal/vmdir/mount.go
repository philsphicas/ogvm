package vmdir

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Where a VM directory is kept, as Kept says.
const (
	// InContainer is the container's own file system: the VM lasts
	// through stops and restarts, and goes with the container.
	InContainer = "container"
	// InMemory is a tmpfs: the VM goes with the tmpfs, which for one from
	// --tmpfs is when the container stops.
	InMemory = "tmpfs"
	// OnMount is any other mount, such as a volume or a folder of the
	// host: a new container with the same mount continues the VM.
	OnMount = "mount"
)

// Kept says where the VM directory dir is kept: InContainer, InMemory or
// OnMount. It says "" if it cannot tell: outside the ogvm image, whose "/"
// is a container's, or before Linux 5.8, which doesn't give mount IDs.
func Kept(dir string) string {
	if _, err := os.Stat("/etc/ogvm/container"); err != nil {
		return ""
	}
	return kept(dir)
}

// kept is Kept, taking "/" for the container's file system.
func kept(dir string) string {
	root, err := mountID("/")
	if err != nil {
		return ""
	}
	id, err := mountID(dir)
	switch {
	case err != nil:
		return ""
	case id == root:
		return InContainer
	}
	var fs unix.Statfs_t
	switch {
	case unix.Statfs(dir, &fs) != nil:
		return ""
	case fs.Type == unix.TMPFS_MAGIC:
		return InMemory
	}
	return OnMount
}

// mountID returns the ID of the mount that holds path: the one visible
// there, not one it covers.
func mountID(path string) (uint64, error) {
	var stx unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_MNT_ID, &stx); err != nil {
		return 0, err
	}
	if stx.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errors.New("the kernel gives no mount ID")
	}
	return stx.Mnt_id, nil
}
