package runner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/zimage"
)

// In the runtime directory: the initramfs of a CM8100's firmware kernel,
// unpacked for QEMU, with startupArchive behind it, and what is recorded of
// it (unpacked).
const (
	initramfsFile = "initrd.cpio"
	unpackedFile  = "initrd.json"
)

// unpacked records the initramfs in the runtime directory. Unpacking one is
// the longest step before QEMU starts, so a later boot of the same firmware
// kernel uses it again.
type unpacked struct {
	// KernelSHA256 is the firmware kernel's, and Release its release.
	KernelSHA256 string `json:"kernel_sha256"`
	Release      string `json:"release"`
	// InitramfsSHA256 is that of the initramfs, startupArchive included.
	InitramfsSHA256 string `json:"initramfs_sha256"`
	// OgvmSHA256 is that of the ogvm that unpacked it: another may do it
	// differently, or add something else.
	OgvmSHA256 string `json:"ogvm_sha256"`
	// RecordSHA256 is that of the fields above: a damaged record is not
	// used.
	RecordSHA256 string `json:"record_sha256"`
}

// sum is what RecordSHA256 is to be.
func (u unpacked) sum() string {
	return sha256Hex([]byte(strings.Join([]string{u.KernelSHA256, u.Release, u.InitramfsSHA256, u.OgvmSHA256}, "\n")))
}

// ogvmSHA256 is the SHA256 of the running ogvm, or empty if it cannot be
// read; tests replace it.
var ogvmSHA256 = sync.OnceValue(func() string {
	// The link is to the running program, even once another has its name.
	exe, err := os.Open("/proc/self/exe")
	if err != nil {
		return ""
	}
	defer exe.Close()
	h := sha256.New()
	if _, err := io.Copy(h, exe); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
})

// unpackKernel unpacks the initramfs of the firmware kernel at path, whose
// signature the caller has checked, to the runtime directory rundir, with
// startupArchive behind it, unless it is there already. It returns its
// record and its path.
func (r *runner) unpackKernel(path, rundir string) (unpacked, string, error) {
	kernel, err := fsutil.ReadRegular(path, maxFirmwareKernel)
	if err != nil {
		return unpacked{}, "", err
	}
	sum, ogvm := sha256Hex(kernel), ogvmSHA256()
	initramfs, record := filepath.Join(rundir, initramfsFile), filepath.Join(rundir, unpackedFile)
	// Whatever is wrong with either file, both are replaced.
	var u unpacked
	if data, err := fsutil.ReadRegular(record, 64*1024); err == nil && json.Unmarshal(data, &u) == nil && u.RecordSHA256 == u.sum() &&
		u.KernelSHA256 == sum && ogvm != "" && u.OgvmSHA256 == ogvm {
		if got, _, err := fsutil.HashRegular(initramfs, int64(zimage.MaxInitramfs+len(startupArchive()))); err == nil && got == u.InitramfsSHA256 {
			return u, initramfs, nil
		}
	}
	k, err := zimage.Parse(kernel)
	if err != nil {
		return unpacked{}, "", err
	}
	data := withStartup(k.Initramfs)
	if err := fsutil.WriteAtomic(initramfs, data, 0o600); err != nil {
		return unpacked{}, "", err
	}
	u = unpacked{KernelSHA256: sum, Release: k.Release, InitramfsSHA256: sha256Hex(data), OgvmSHA256: ogvm}
	u.RecordSHA256 = u.sum()
	if err := fsutil.WriteJSON(record, u, 0o600); err != nil {
		// This boot has what it needs, and the next checks what it finds.
		r.logf("warning: cannot record the unpacked initramfs, so the next boot may unpack it again: %v", err)
	}
	return u, initramfs, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
