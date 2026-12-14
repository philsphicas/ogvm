// Package disk builds a VM's disk from a firmware bundle and, before each
// boot, does what the firmware's boot loader does: picks the boot slot from
// the GRUB environment, checks the slot's signed kernel and command line,
// and records the boot attempt.
package disk

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

// Tools are the programs that build and inspect disks: the QEMU build's
// qemu-img and qemu-io, by path.
type Tools struct {
	QEMUImg, QEMUIO string
}

// HostTools are the programs from the host (or image) the disk needs.
var HostTools = []string{"sfdisk", "mkfs.ext4", "debugfs", "e2fsck", "unsquashfs"}

// Slots are the firmware's boot slots.
var Slots = []string{"platypus_0", "platypus_1"}

// Build makes the qcow2 disk dst from the files that bundle.Extract
// unpacked into extracted, with spec's layout, using work for temporary
// files. Both slots get the bundle's kernel and root file system.
func Build(ctx context.Context, work, extracted, dst string, spec model.Spec, tools Tools) error {
	tree := filepath.Join(work, "boot-tree")
	for _, sub := range []string{"grub", "loader/entries"} {
		if err := os.MkdirAll(filepath.Join(tree, sub), 0o700); err != nil {
			return err
		}
	}
	if _, err := fsutil.CopyRegular(filepath.Join(extracted, bundle.GrubFile), filepath.Join(tree, "grub/grub.cfg"), bundle.MaxMetadata, 0o600); err != nil {
		return err
	}
	bls, err := fsutil.ReadRegular(filepath.Join(extracted, bundle.BLSFile), bundle.MaxBLS)
	if err != nil {
		return err
	}
	for _, slot := range Slots {
		for _, f := range []struct{ src, suffix string }{
			{bundle.KernelFile, ".bin"}, {bundle.KernelSigFile, ".bin.sig"}, {bundle.CmdlineSigFile, ".bin.cmdline.sig"},
		} {
			if _, err := fsutil.CopyRegular(filepath.Join(extracted, f.src), filepath.Join(tree, slot+f.suffix), bundle.MaxBytes, 0o600); err != nil {
				return err
			}
		}
		entry := slotEntry(bls, slot)
		// Each boot reads the entry back within the same bound.
		if len(entry) > bundle.MaxBLS {
			return fmt.Errorf("the boot entry for %s is larger than %d bytes", slot, bundle.MaxBLS)
		}
		if err := os.WriteFile(filepath.Join(tree, "loader/entries", slot+".conf"), entry, 0o600); err != nil {
			return err
		}
	}
	env, err := encodeEnvironment(initialEnvironment())
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tree, "grub/grubenv"), env, 0o600); err != nil {
		return err
	}
	boot := filepath.Join(work, "boot.ext4")
	if err := sparseFile(boot, model.BootSectors*512); err != nil {
		return err
	}
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", "-q", "-F", "-L", "boot", "-d", tree, boot); err != nil {
		return err
	}
	// mkfs.ext4 -d copies the tree's owner, ogvm's user; on the firmware's
	// boot partition, as on hardware, root owns everything.
	paths := []string{"/", "/lost+found", "/grub", "/grub/grub.cfg", "/grub/grubenv", "/loader", "/loader/entries"}
	for _, slot := range Slots {
		paths = append(paths, "/loader/entries/"+slot+".conf", "/"+slot+".bin", "/"+slot+".bin.sig", "/"+slot+".bin.cmdline.sig")
	}
	if err := ownedByRoot(ctx, work, paths...); err != nil {
		return err
	}
	raw := filepath.Join(work, "disk.raw")
	if err := sparseFile(raw, spec.DiskBytes); err != nil {
		return err
	}
	var table strings.Builder
	table.WriteString("label: gpt\nunit: sectors\n\n")
	for _, part := range spec.Partitions {
		fmt.Fprintf(&table, "start=%d, size=%d, type=linux, name=%s\n", part.Start, part.Sectors, part.Name)
	}
	if _, err := tool.Run(ctx, strings.NewReader(table.String()), 0, "sfdisk", "--no-reread", "--no-tell-kernel", raw); err != nil {
		return err
	}
	rootfs := filepath.Join(extracted, bundle.RootfsFile)
	for _, image := range []struct {
		partition int
		path      string
	}{{0, boot}, {1, rootfs}, {3, rootfs}} {
		if err := writePartition(raw, spec.Partitions[image.partition], image.path); err != nil {
			return err
		}
	}
	if _, err := tool.Run(ctx, nil, 0, tools.QEMUImg, "convert", "-f", "raw", "-O", "qcow2", raw, dst); err != nil {
		return err
	}
	if err := os.Remove(raw); err != nil {
		return err
	}
	if _, err := tool.Run(ctx, nil, 0, tools.QEMUImg, "check", "-q", dst); err != nil {
		return err
	}
	return os.Chmod(dst, 0o600)
}

// slotEntry is the bundle's boot entry for slot: its BOOTNAME placeholder
// replaced, except in the signed options, which stay byte for byte.
func slotEntry(bls []byte, slot string) []byte {
	lines := strings.SplitAfter(string(bls), "\n")
	for i, line := range lines {
		// The signed options stay as they are, whichever whitespace
		// follows the key.
		if !strings.HasPrefix(line, "options ") && !strings.HasPrefix(line, "options\t") {
			lines[i] = strings.ReplaceAll(line, "BOOTNAME", slot)
		}
	}
	return []byte(strings.Join(lines, ""))
}

// ownedByRoot makes root the owner of paths in the ext4 image boot.ext4 in
// work.
func ownedByRoot(ctx context.Context, work string, paths ...string) error {
	var requests strings.Builder
	for _, path := range paths {
		fmt.Fprintf(&requests, "set_inode_field %s uid 0\nset_inode_field %s gid 0\n", path, path)
	}
	if err := os.WriteFile(filepath.Join(work, "owners"), []byte(requests.String()), 0o600); err != nil {
		return err
	}
	if _, err := tool.RunIn(ctx, work, nil, 0, "debugfs", "-w", "-f", "owners", viewFile); err != nil {
		return err
	}
	// debugfs reports a failed request without failing: check the result.
	for _, path := range paths {
		stat, err := debugfs(ctx, work, "stat "+path, false, bundle.MaxMetadata)
		if err != nil {
			return err
		}
		if !rootOwned.Match(stat) {
			return fmt.Errorf("cannot make root the owner of %s in the boot partition", path)
		}
	}
	return nil
}

var rootOwned = regexp.MustCompile(`(?m)^User:\s+0\s+Group:\s+0\b`)

// writePartition copies the image at path into part of the raw disk.
func writePartition(raw string, part model.Partition, path string) error {
	input, err := fsutil.OpenRegular(path, part.Sectors*512)
	if err != nil {
		return fmt.Errorf("%s does not fit partition %s: %w", filepath.Base(path), part.Name, err)
	}
	defer input.Close()
	output, err := os.OpenFile(raw, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := output.Seek(part.Start*512, io.SeekStart); err != nil {
		output.Close()
		return err
	}
	_, err = io.Copy(output, input)
	if closeErr := output.Close(); err == nil {
		err = closeErr
	}
	return err
}

func sparseFile(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(size)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}
