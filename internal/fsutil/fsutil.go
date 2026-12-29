// Package fsutil has bounded file helpers, which never follow a symlink.
package fsutil

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open opens path, which must be a regular file (not a symlink, FIFO or
// device) of at most max bytes.
func Open(path string, max int64) (*os.File, error) {
	// Opened without blocking, as for a FIFO with no writer.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s is a symlink, not a regular file", path)
	} else if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > max {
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
	if err := replace(path, data, mode, true); err != nil {
		return err
	}
	return SyncDir(filepath.Dir(path))
}

// Replace is WriteAtomic without the syncs, so that a slow disk hardly holds
// it up. Readers still see either the old file or the new one, but after a
// crash of the host, path can be out of date or, rarely, empty.
func Replace(path string, data []byte, mode os.FileMode) error {
	return replace(path, data, mode, false)
}

func replace(path string, data []byte, mode os.FileMode, sync bool) error {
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
	if err == nil && sync {
		err = temp.Sync()
	} else if err == nil {
		// This has the disk start on the data now, also through overlayfs,
		// where sync_file_range does nothing. XFS could otherwise have the
		// new name on the disk many seconds before the data.
		_ = unix.Fadvise(int(temp.Fd()), 0, 0, unix.FADV_DONTNEED)
	}
	if err := errors.Join(err, temp.Close()); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// WriteJSON atomically replaces path with value as indented JSON.
func WriteJSON(path string, value any, mode os.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return WriteAtomic(path, append(data, '\n'), mode)
}

// SyncFile makes the regular file at path durable.
func SyncFile(path string) error {
	f, err := OpenRegular(path, math.MaxInt64)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// SyncDir makes the directory's entries durable.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
