package bundle

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/tool"
)

// extracted writes the files Extract unpacks, signed with key, and a
// manifest edited by edit.
func extracted(t *testing.T, key *rsa.PrivateKey, edit func(manifest string) string) string {
	t.Helper()
	dir := t.TempDir()
	sign := func(data []byte) []byte {
		sum := sha256.Sum256(data)
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	options := "root=PARTLABEL=rootfs-0 ro quiet"
	files := map[string][]byte{
		KernelFile:     []byte("kernel"),
		GrubFile:       []byte("set default=0\n"),
		RootfsFile:     []byte("rootfs"),
		BLSFile:        []byte("title Firmware\nversion 25.11.9\nlinux BOOTNAME.bin\noptions " + options + "\n"),
		CmdlineSigFile: sign([]byte(options)),
	}
	files[KernelSigFile] = sign(files[KernelFile])
	manifest := "[update]\ncompatible=opengear-ogpuma\nversion=25.11.9\n"
	for _, s := range []struct{ section, name string }{
		{"rootfs", RootfsFile}, {"kernel", KernelFile}, {"kernelsig", KernelSigFile}, {"cmdlinesig", CmdlineSigFile}, {"blsconf", BLSFile},
	} {
		sum := sha256.Sum256(files[s.name])
		manifest += fmt.Sprintf("\n[image.%s]\nfilename=%s\nsize=%d\nsha256=%s\n", s.section, s.name, len(files[s.name]), hex.EncodeToString(sum[:]))
	}
	if edit != nil {
		manifest = edit(manifest)
	}
	files[ManifestFile] = []byte(manifest)
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestInspect(t *testing.T) {
	_, cert, key := testCert(t)
	m, err := inspect(extracted(t, key, nil), cert)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "25.11.9" || m.Platform != "om2200" {
		t.Fatalf("%+v", m)
	}
}

func TestInspectRejects(t *testing.T) {
	_, cert, key := testCert(t)
	_, _, other := testCert(t)
	for name, dir := range map[string]string{
		"another platform":  extracted(t, key, func(m string) string { return strings.Replace(m, "opengear-ogpuma", "other", 1) }),
		"duplicate field":   extracted(t, key, func(m string) string { return strings.Replace(m, "version=", "version=1\nversion=", 1) }),
		"wrong image size":  extracted(t, key, func(m string) string { return strings.Replace(m, "size=6\n", "size=7\n", 1) }),
		"another signature": extracted(t, other, nil),
	} {
		if _, err := inspect(dir, cert); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// grub.cfg must be there.
	noGrub := extracted(t, key, nil)
	if err := os.Remove(filepath.Join(noGrub, GrubFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(noGrub, cert); err == nil {
		t.Error("accepted without grub.cfg")
	}
	// A changed image no longer matches the manifest.
	dir := extracted(t, key, nil)
	if err := os.WriteFile(filepath.Join(dir, RootfsFile), []byte("rootfz"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := inspect(dir, cert); err == nil {
		t.Error("a changed root file system was accepted")
	}
}

func TestParseBLS(t *testing.T) {
	good := "linux platypus_0.bin\noptions root=x ro\n"
	if fields, err := ParseBLS([]byte(good), "platypus_0"); err != nil || fields["options"] != "root=x ro" {
		t.Fatal(fields, err)
	}
	if fields, err := ParseBLS([]byte("linux\tplatypus_0.bin\noptions \t root=x\n"), "platypus_0"); err != nil || fields["options"] != "root=x" {
		t.Fatal("tabs:", fields, err)
	}
	for name, entry := range map[string]string{
		"other kernel":  "linux other.bin\noptions root=x\n",
		"no options":    "linux platypus_0.bin\n",
		"init":          "linux platypus_0.bin\noptions init=/bin/sh\n",
		"quoted init":   "linux platypus_0.bin\noptions root=x \"init=/bin/sh\"\n",
		"rdinit":        "linux platypus_0.bin\noptions root=x\xa0rdinit=/bin/sh\n",
		"UTF-8 init":    "linux platypus_0.bin\noptions root=x\u0120init=/bin/sh\n",
		"UTF-8 rdinit":  "linux platypus_0.bin\noptions root=x\u0120rdinit=/bin/sh\n",
		"duplicate":     good + "options y\n",
		"tab duplicate": good + "options\tinit=/bin/sh quiet\n",
		"no key":        " linux platypus_0.bin\noptions root=x\n",
	} {
		if _, err := ParseBLS([]byte(entry), "platypus_0"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestParseCertificateRejectsTwoBlocks(t *testing.T) {
	data, _, _ := testCert(t)
	bad := append([]byte("-----BEGIN CERTIFICATE-----\nbroken\n-----END CERTIFICATE-----\n"), data...)
	if _, err := ParseCertificate(bad); err == nil {
		t.Fatal("a second certificate block was accepted")
	}
	if _, err := ParseCertificate(data); err != nil {
		t.Fatal(err)
	}
}

func TestExtract(t *testing.T) {
	if err := tool.Require("mksquashfs", "unsquashfs"); err != nil {
		t.Skip(err)
	}
	_, cert, key := testCert(t)
	files := extracted(t, key, nil)
	image := filepath.Join(t.TempDir(), "bundle.squashfs")
	if _, err := tool.Run(context.Background(), nil, 0, "mksquashfs", files, image, "-quiet", "-no-progress"); err != nil {
		t.Fatal(err)
	}
	m, err := Extract(context.Background(), image, filepath.Join(t.TempDir(), "out"), cert)
	if err != nil || m.Version != "25.11.9" {
		t.Fatal(m, err)
	}
}
