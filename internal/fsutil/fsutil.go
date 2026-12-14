// Package fsutil has bounded, symlink-safe file helpers.
package fsutil

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// oPath is Linux's O_PATH, which syscall lacks.
const oPath = 0x200000

// Open opens path, which must be a regular file (not a symlink, FIFO or
// device) of at most max bytes.
func Open(path string, max int64) (*os.File, error) {
	// Never open a device or FIFO, which opening alone can affect: pin the
	// inode without opening it, check it, then open that same inode.
	fd, err := syscall.Open(path, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = syscall.Close(fd) }()
	var pinned syscall.Stat_t
	if err := syscall.Fstat(fd, &pinned); err != nil {
		return nil, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	if pinned.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	file, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", fd), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Dev != pinned.Dev || st.Ino != pinned.Ino ||
		!info.Mode().IsRegular() || info.Size() > max {
		file.Close()
		return nil, fmt.Errorf("%s: expected a regular file of at most %d bytes", path, max)
	}
	return file, nil
}

// OpenRegular opens path, which must be a non-empty regular file (not a
// symlink, FIFO or device) of at most max bytes.
func OpenRegular(path string, max int64) (*os.File, error) {
	file, err := Open(path, max)
	if err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err != nil || info.Size() <= 0 {
		file.Close()
		return nil, fmt.Errorf("%s: expected a non-empty regular file of at most %d bytes", path, max)
	}
	return file, nil
}

// ReadRegular reads the regular file at path, of at most max bytes.
func ReadRegular(path string, max int64) ([]byte, error) {
	file, err := OpenRegular(path, max)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || int64(len(data)) > max {
		return nil, fmt.Errorf("%s changed size while being read", path)
	}
	return data, nil
}

// HashRegular returns the SHA256 and size of the regular file at path, of at
// most max bytes.
func HashRegular(path string, max int64) (string, int64, error) {
	file, err := OpenRegular(path, max)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	h := sha256.New()
	size, err := io.Copy(h, io.LimitReader(file, max+1))
	if err != nil {
		return "", 0, err
	}
	if size <= 0 || size > max {
		return "", 0, fmt.Errorf("%s changed size while being hashed", path)
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// CopyRegular copies the regular file src, of at most max bytes, to a new
// file dst and returns the SHA256 of what it wrote.
func CopyRegular(src, dst string, max int64, mode os.FileMode) (sum string, err error) {
	input, err := OpenRegular(src, max)
	if err != nil {
		return "", err
	}
	defer input.Close()
	output, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.Remove(dst)
		}
	}()
	h := sha256.New()
	size, copyErr := io.Copy(io.MultiWriter(output, h), io.LimitReader(input, max+1))
	if err := errors.Join(copyErr, output.Close()); err != nil {
		return "", err
	}
	if size <= 0 || size > max {
		return "", fmt.Errorf("%s changed size while being copied", src)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// WriteAtomic replaces path with data: it writes a temporary file in the same
// directory, syncs it and renames it over path.
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	temp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	_, err = temp.Write(data)
	if err == nil {
		err = temp.Chmod(mode)
	}
	if err == nil {
		err = temp.Sync()
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// WriteJSON atomically replaces path with value as indented JSON.
func WriteJSON(path string, value any, mode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(path, append(data, '\n'), mode)
}

// SyncDir makes the directory's entries durable.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
