// Package usb builds ext4 images for QEMU's USB storage devices.
package usb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/philsphicas/ogvm/internal/tool"
)

// Format makes a new private image at path from a directory of staged files.
func Format(ctx context.Context, path, dir, size string) error {
	image, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := image.Close(); err != nil {
		return err
	}
	// e2fsck before version 1.47 doesn't know orphan files, which newer
	// versions of mkfs.ext4 make by default. Firmware 25.11.9 has 1.46 and
	// won't mount a writable stick with one.
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", "-q", "-F", "-O", "^orphan_file", "-E", "root_owner=0:0", "-d", dir, path, size); err != nil {
		return err
	}
	// mkfs copies the builder's UIDs. Restrict the root directory itself
	// to guest root, even if the guest has a user with the builder's UID.
	if _, err := tool.Run(ctx, nil, 0, "debugfs", "-w", "-R", "set_inode_field / mode 040700", path); err != nil {
		return err
	}
	// debugfs can exit successfully even when the requested change failed.
	out, err := tool.Run(ctx, nil, 0, "debugfs", "-R", "stat /", path)
	if err != nil {
		return err
	}
	root := strings.Join(strings.Fields(string(out)), " ")
	if !strings.Contains(root, "Mode: 0700") || !strings.Contains(root, "User: 0 Group: 0") {
		return errors.New("the USB stick's root directory is not private")
	}
	return nil
}

// Leave room on the 2 GiB stick for filesystem overhead and guest writes.
const (
	maxBytes   = 1 << 30
	maxEntries = 16384
)

// Folder is the list of files to put on a user-supplied stick. A manifest
// added after inspection must not get onto a stick checked as data only.
type Folder struct {
	Manifest bool
	dir      string
	root     os.FileInfo
	files    []entry
	size     int64
}

type entry struct {
	name string
	info os.FileInfo
}

// Inspect checks the folder before the runner prepares the VM. A missing
// folder means no stick; an empty one means a blank stick.
func Inspect(ctx context.Context, dir string) (*Folder, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("mount a folder at %s, not a file or a symlink", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	folder := &Folder{dir: dir, root: info}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." || ctx.Err() != nil {
			return ctx.Err()
		}
		if len(folder.files) == maxEntries {
			return fmt.Errorf("more than %d files and folders", maxEntries)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			if info.Size() > maxBytes-folder.size {
				return errors.New("the files total more than 1 GiB")
			}
			folder.size += info.Size()
		} else if !info.IsDir() {
			return fmt.Errorf("%q is not a regular file or folder", name)
		}
		if name == "manifest.og" {
			if info.IsDir() {
				return errors.New("manifest.og must be a file, not a directory")
			}
			folder.Manifest = true
		}
		folder.files = append(folder.files, entry{name, info})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("checking %s: %w", dir, err)
	}
	return folder, nil
}

// HasDir recognizes the folder and its subdirectories even under bind mounts.
func (f *Folder) HasDir(info os.FileInfo) bool {
	if os.SameFile(info, f.root) {
		return true
	}
	for _, e := range f.files {
		if e.info.IsDir() && os.SameFile(info, e.info) {
			return true
		}
	}
	return false
}

// Make builds a writable stick for one run in the private work directory.
// mkfs gets a copy, never a live view of the mount.
func (f *Folder) Make(ctx context.Context, work string) (string, error) {
	// The staged files and the sparse stick coexist during mkfs. Allow
	// for ext4 metadata and a partial block per entry in each copy.
	var space syscall.Statfs_t
	if err := syscall.Statfs(work, &space); err != nil {
		return "", err
	}
	need := 2*f.size + (128 << 20) + int64(len(f.files))*(8<<10)
	if space.Bavail*uint64(space.Bsize) < uint64(need) {
		return "", fmt.Errorf("not enough space in %s: need about %d MiB to copy the files and build the stick", work, (need+(1<<20)-1)>>20)
	}
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	dir := filepath.Join(work, "files")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	// mkfs creates lost+found and will populate a supplied directory by
	// that name. A regular file with that name has to go in afterwards.
	var lostDir, lostFile bool
	for _, e := range f.files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// Root.OpenFile can resolve symlinks within the root, even
		// with O_NOFOLLOW. Check the directory entry as well as the fd.
		info, err := root.Lstat(e.name)
		if err != nil {
			return "", err
		}
		if !os.SameFile(info, e.info) {
			return "", fmt.Errorf("%q changed since it was checked", e.name)
		}
		dst := filepath.Join(dir, e.name)
		if e.name == "lost+found" {
			lostDir, lostFile = e.info.IsDir(), !e.info.IsDir()
			if lostFile {
				dst = filepath.Join(work, e.name)
			}
		}
		if e.info.IsDir() {
			err = os.Mkdir(dst, 0o755)
		} else {
			err = e.copy(root, dst)
		}
		if err != nil {
			return "", fmt.Errorf("copying %q: %w", e.name, err)
		}
	}
	// Only the checked names were copied. Refuse a mount that changed
	// roles during VM preparation instead of silently ignoring a script.
	for _, d := range []string{f.dir, dir} {
		_, err := os.Lstat(filepath.Join(d, "manifest.og"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if (err == nil) != f.Manifest {
			return "", errors.New("manifest.og appeared or disappeared during preparation; restart the container")
		}
	}
	path := filepath.Join(work, "usb.img")
	if err := Format(ctx, path, dir, "2G"); err != nil {
		return "", err
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if !lostDir {
		commands := "rmdir /lost+found\n"
		if lostFile {
			commands += "write lost+found /lost+found\n"
		}
		if _, err := tool.RunIn(ctx, work, strings.NewReader(commands), 0, "debugfs", "-w", "-f", "-", path); err != nil {
			return "", err
		}
		// debugfs can exit successfully even when a command failed.
		out, err := tool.Run(ctx, nil, 0, "debugfs", "-R", "stat /lost+found", path)
		if err != nil {
			return "", err
		}
		if !lostFile && len(out) != 0 || lostFile && !strings.Contains(string(out), "Type: regular") {
			return "", errors.New("could not reproduce the folder's contents at lost+found")
		}
		if lostFile {
			if err := os.Remove(filepath.Join(work, "lost+found")); err != nil {
				return "", err
			}
		}
	}
	return path, nil
}

func (e entry) copy(root *os.Root, dst string) error {
	in, err := root.OpenFile(e.name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, e.info) || info.Size() != e.info.Size() || !info.ModTime().Equal(e.info.ModTime()) {
		return errors.New("file changed since it was checked")
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()|0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, info.Size()+1))
	if err := errors.Join(err, out.Close()); err != nil {
		return err
	}
	if n != info.Size() {
		return errors.New("file changed size while being copied")
	}
	return nil
}
