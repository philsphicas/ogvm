// Package disktest makes VM disks for tests: a qcow2 disk holding only a boot
// partition, at its place on the disk, with a given GRUB environment.
package disktest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

// BootDisk makes the disk in dir, its GRUB environment env, and returns its
// path. It skips the test without the tools (QEMU's qemu-img and qemu-io,
// and e2fsprogs).
func BootDisk(t *testing.T, dir string, env map[string]string) string {
	t.Helper()
	if err := tool.Require("qemu-img", "qemu-io", "mkfs.ext4", "debugfs", "e2fsck"); err != nil {
		t.Skip(err)
	}
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "grub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "grub/grubenv"), Environment(t, env), 0o600); err != nil {
		t.Fatal(err)
	}
	boot, raw, qcow := filepath.Join(dir, "boot.ext4"), filepath.Join(dir, "disk.raw"), filepath.Join(dir, "disk.qcow2")
	ctx := context.Background()
	for _, f := range []struct {
		path string
		size int64
	}{{boot, model.BootSectors * 512}, {raw, (model.BootStart + model.BootSectors) * 512}} {
		if err := os.WriteFile(f.path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(f.path, f.size); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", "-q", "-F", "-d", tree, boot); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(boot)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(raw, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := out.Seek(model.BootStart*512, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(ctx, nil, 0, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", raw, qcow); err != nil {
		t.Fatal(err)
	}
	return qcow
}

// Environment encodes env as a GRUB environment block.
func Environment(t *testing.T, env map[string]string) []byte {
	t.Helper()
	var b strings.Builder
	b.WriteString("# GRUB Environment Block\n")
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, env[k])
	}
	if b.Len() > 1024 {
		t.Fatal("GRUB environment too large")
	}
	b.WriteString(strings.Repeat("#", 1024-b.Len()))
	return []byte(b.String())
}
