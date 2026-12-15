package zimage

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func newcEntry(name string, mode int, data []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X",
		1, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0)
	b.WriteString(name + "\x00")
	for b.Len()%4 != 0 {
		b.WriteByte(0)
	}
	b.Write(data)
	for b.Len()%4 != 0 {
		b.WriteByte(0)
	}
	return b.Bytes()
}

func archive(files ...string) []byte {
	var a []byte
	for _, name := range files {
		a = append(a, newcEntry(name, 0o100755, []byte("#!/bin/sh\n"))...)
	}
	return append(a, newcEntry("TRAILER!!!", 0, nil)...)
}

// zImage returns a fake firmware kernel: a decompressor with a false gzip
// header, then the compressed image with a decoy archive header, the
// banner and the archives.
func zImage(t *testing.T, archives ...[]byte) []byte {
	t.Helper()
	image := []byte("\x00decoy 070701 Linux version 6.18.33-og (oe@host) #1\x00")
	for _, a := range archives {
		image = append(append(image, a...), "padding"...)
	}
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	if _, err := w.Write(image); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return append(append([]byte("stub\x1f\x8b\x08garbage"), compressed.Bytes()...), "trailing data"...)
}

func TestParse(t *testing.T) {
	initramfs := archive("bin", "init", "rootfs.sum")
	k, err := Parse(zImage(t, archive("not-init"), initramfs))
	if err != nil {
		t.Fatal(err)
	}
	if k.Release != "6.18.33-og" || !bytes.Equal(k.Initramfs, initramfs) {
		t.Fatalf("release %q, initramfs %d bytes", k.Release, len(k.Initramfs))
	}
	for name, z := range map[string][]byte{
		"two initramfs":  zImage(t, initramfs, initramfs),
		"truncated":      zImage(t, initramfs[:len(initramfs)-8]),
		"no initramfs":   zImage(t),
		"not compressed": []byte("Linux version 6.18.33-og (x"),
	} {
		if _, err := Parse(z); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	dir := zImage(t, append(newcEntry("init", 0o40755, nil), newcEntry("TRAILER!!!", 0, nil)...))
	if _, err := Parse(dir); err == nil {
		t.Error("an init that is a directory was accepted")
	}
	// The archive's last init counts.
	replaced := append(append(newcEntry("init", 0o100755, nil), newcEntry("./init", 0o40755, nil)...), newcEntry("TRAILER!!!", 0, nil)...)
	if _, err := Parse(zImage(t, replaced)); err == nil {
		t.Error("an init replaced by a directory was accepted")
	}
	dotted := append(newcEntry("./init", 0o100755, nil), newcEntry("TRAILER!!!", 0, nil)...)
	if k, err := Parse(zImage(t, dotted)); err != nil || !bytes.Equal(k.Initramfs, dotted) {
		t.Errorf("./init: %v", err)
	}
	// A name must end in its NUL: "initX" is not init.
	unterminated := bytes.Replace(archive("init"), []byte("init\x00"), []byte("initX"), 1)
	if _, err := Parse(zImage(t, unterminated)); err == nil {
		t.Error("an unterminated name was accepted")
	}
	// An archive inside a complete archive's file is not the initramfs.
	nested := append(newcEntry("archive.cpio", 0o100644, archive("init")), newcEntry("TRAILER!!!", 0, nil)...)
	if _, err := Parse(zImage(t, nested)); err == nil {
		t.Error("a nested archive was taken as the initramfs")
	}
	// A name may be padded with NULs.
	padded := append(newcEntry("init\x00", 0o100755, nil), newcEntry("TRAILER!!!\x00\x00", 0, nil)...)
	if k, err := Parse(zImage(t, padded)); err != nil || !bytes.Equal(k.Initramfs, padded) {
		t.Errorf("padded names: %v", err)
	}
	// An archive damaged before its init is an error, not its tail.
	damaged := append(append(newcEntry("bin", 0o40755, nil), []byte("070701garbage")...), archive("init")...)
	if _, err := Parse(zImage(t, damaged)); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("an archive damaged before its init: %v", err)
	}
	// So is one whose first member's name is cut short.
	cut := newcEntry("bin", 0o40755, nil)
	copy(cut[94:102], "00000003")
	if _, err := Parse(zImage(t, append(cut, archive("init")...))); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("an archive whose first name is cut short: %v", err)
	}
	// A name longer than a path can be is not scanned.
	long0 := newcEntry(strings.Repeat("n", 5000), 0o100644, nil)
	if _, err := Parse(zImage(t, append(long0, archive("init")...))); err == nil {
		t.Error("an overlong name was accepted")
	}
	// Archives that follow one another, NULs apart, are one initramfs to
	// Linux, so the initramfs must not be one of them.
	for name, image := range map[string][]byte{
		"before": append(append(archive("bin"), make([]byte, 8)...), initramfs...),
		"after":  append(append(initramfs, make([]byte, 4)...), archive("bin")...),
	} {
		if _, err := Parse(zImage(t, image)); err == nil || !strings.Contains(err.Error(), "several") {
			t.Errorf("an archive %s the initramfs: %v", name, err)
		}
	}
	// So is one without a trailer, which is walked once.
	var long []byte
	for range 10000 {
		long = append(long, newcEntry("file", 0o100644, nil)...)
	}
	start := time.Now()
	if _, err := Parse(zImage(t, append(long, newcEntry("init", 0o100755, nil)...))); err == nil {
		t.Error("an archive without a trailer was accepted")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("parsing an archive without a trailer took %v", d)
	}
	// Streams that are not the kernel count against one budget.
	var decoys bytes.Buffer
	for range 9 {
		w := gzip.NewWriter(&decoys)
		if _, err := w.Write(make([]byte, 64<<20)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Parse(append(decoys.Bytes(), zImage(t, initramfs)...)); err == nil || !strings.Contains(err.Error(), "too much") {
		t.Errorf("decoy streams: %v", err)
	}
	// So do what false headers read: here each claims 64 KiB of extra
	// fields, which run into the next ones.
	headers := bytes.Repeat([]byte{0x1f, 0x8b, 0x08, 0x04, 1, 1, 1, 1, 1, 1, 0xff, 0xff}, 12000)
	if _, err := Parse(append(headers, zImage(t, initramfs)...)); err == nil || !strings.Contains(err.Error(), "too much") {
		t.Errorf("false headers: %v", err)
	}
	// The gzip stream must be complete.
	z := zImage(t, initramfs)
	if _, err := Parse(z[:len(z)-len("trailing data")-4]); err == nil {
		t.Error("a truncated stream was accepted")
	}
}

// TestFirmware reads a real firmware kernel, kernel.img from a CM81xx
// bundle, named by OGVM_TEST_ZIMAGE.
func TestFirmware(t *testing.T) {
	path := os.Getenv("OGVM_TEST_ZIMAGE")
	if path == "" {
		t.Skip("OGVM_TEST_ZIMAGE is not set")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	k, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("release %s, initramfs %d bytes", k.Release, len(k.Initramfs))
}
