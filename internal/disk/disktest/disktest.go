// Package disktest makes VM disks for tests: a qcow2 disk holding only a boot
// partition, at its place on the disk, with a given GRUB environment and, for
// SlotDisk, each slot's signed kernel and loader entry.
package disktest

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

// Options is the kernel command line of SlotDisk's loader entries, as
// signed.
const Options = "root=PARTLABEL=rootfs quiet"

// Version is the firmware of both slots, as on a newly built disk.
const Version = "1.0.0"

// Slots are the firmware's boot slots.
var Slots = []string{"platypus_0", "platypus_1"}

// BootDisk makes the disk in dir, its GRUB environment env, and returns its
// path. It skips the test without the tools (QEMU's qemu-img and qemu-io,
// and e2fsprogs).
func BootDisk(t *testing.T, dir string, env map[string]string) string {
	t.Helper()
	return build(t, dir, map[string][]byte{"grub/grubenv": Environment(t, env)}, 0)
}

// SlotDisk is BootDisk with each slot's kernel and loader entry, signed as
// the firmware's are, with the returned certificate's key. Its boot
// partition has blockSize blocks, or mkfs.ext4's choice for 0.
func SlotDisk(t *testing.T, dir string, env map[string]string, blockSize int) (string, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "unit test only"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(data []byte) []byte {
		sum := sha256.Sum256(data)
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	files := map[string][]byte{"grub/grubenv": Environment(t, env)}
	for _, slot := range Slots {
		kernel := []byte("the kernel of " + slot)
		files[slot+".bin"], files[slot+".bin.sig"], files[slot+".bin.cmdline.sig"] = kernel, sign(kernel), sign([]byte(Options))
		files["loader/entries/"+slot+".conf"] = fmt.Appendf(nil, "title Opengear\nversion %s\nlinux %s.bin\noptions %s\n",
			Version, slot, Options)
	}
	return build(t, dir, files, blockSize), cert
}

// build makes the disk in dir, its boot partition of blockSize blocks (or
// mkfs.ext4's choice, for 0) holding files, and returns its path.
func build(t *testing.T, dir string, files map[string][]byte, blockSize int) string {
	t.Helper()
	if err := tool.Require("qemu-img", "qemu-io", "mkfs.ext4", "debugfs", "e2fsck"); err != nil {
		t.Skip(err)
	}
	tree := filepath.Join(dir, "tree")
	for name, data := range files {
		path := filepath.Join(tree, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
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
	mkfs := []string{"-q", "-F", "-d", tree}
	if blockSize != 0 {
		mkfs = append(mkfs, "-b", strconv.Itoa(blockSize))
	}
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", append(mkfs, boot)...); err != nil {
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
	for _, path := range []string{boot, raw, tree} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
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
