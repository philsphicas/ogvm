package assets

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPinnedParses(t *testing.T) {
	p := Pinned()
	if p.CurrentQEMU().ID == "" || p.CurrentBIOS().SHA256 == "" || len(p.KernelReleases()) == 0 {
		t.Fatalf("%+v", p)
	}
}

// The BIOSes VMs pin: new ones the normalized SMBIOS build, and those
// created before it, v0.1.0's.
func TestPinnedBIOS(t *testing.T) {
	p := Pinned()
	if c := p.CurrentBIOS(); c.SHA256 != "99bdb7e21fbfbc18a1cec1b82def298fcb581874a9fa660671586565f39bc843" {
		t.Errorf("new VMs get %+v", c)
	}
	if b, ok := p.BIOSBySHA256("c4c2a7a27d9186449d268d3d5e4189f5b8890d8d57007096a2a2bff953d07e4f"); !ok || b.Name != "seabios-vpd-v0.1.0" {
		t.Errorf("v0.1.0: %+v, %v", b, ok)
	}
	if _, ok := p.BIOSBySHA256(strings.Repeat("0", 64)); ok {
		t.Error("found an unpinned BIOS")
	}
}

func TestParsePinsRejects(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for _, text := range []string{
		"",
		"qemu 9.2.4-0123456789ab https://x " + sum + " " + sum,
		"bios b https://x " + sum,
		"qemu 9.2.4 https://x " + sum + " " + sum + "\nbios b https://x " + sum,
		"qemu 9.2.4-0123456789ab http://x " + sum + " " + sum + "\nbios b https://x " + sum,
		"other line",
	} {
		if _, err := parsePins(text); err == nil {
			t.Errorf("accepted %q", text)
		}
	}
}

func hexSum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeBuild installs a QEMU build with one file and returns the SHA256 of
// its build manifest.
func fakeBuild(t *testing.T, store, id string) string {
	t.Helper()
	dir := filepath.Join(store, "qemu", id)
	binary := []byte("#!/bin/sh\n")
	write(t, filepath.Join(dir, "bin/qemu-img"), binary)
	manifest := []byte("build_id=" + id + "\n\n# Files (SHA256)\n" + hexSum(binary) + "  bin/qemu-img\n")
	write(t, filepath.Join(dir, buildManifest), manifest)
	return hexSum(manifest)
}

func TestQEMU(t *testing.T) {
	store := Store{t.TempDir()}
	id := "9.2.4-0123456789ab"
	pin := fakeBuild(t, store.Dir, id)
	q, err := store.QEMU(id, pin)
	if err != nil {
		t.Fatal(err)
	}
	if q.Bin("qemu-img") != filepath.Join(store.Dir, "qemu", id, "bin/qemu-img") {
		t.Fatal(q.Bin("qemu-img"))
	}
	if _, err := store.QEMU(id, strings.Repeat("0", 64)); err == nil {
		t.Fatal("a manifest with another SHA256 was accepted")
	}
	if _, err := store.QEMU("9.2.4-ffffffffffff", pin); err == nil || !strings.Contains(err.Error(), "does not have") {
		t.Fatalf("missing build: %v", err)
	}
	// A symlinked directory in the build is refused.
	bin := filepath.Join(store.Dir, "qemu", id, "bin")
	if err := os.Rename(bin, bin+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin+".real", bin); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QEMU(id, pin); err == nil {
		t.Fatal("a symlinked bin directory was accepted")
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bin+".real", bin); err != nil {
		t.Fatal(err)
	}
	// So is a program that cannot run.
	if err := os.Chmod(filepath.Join(bin, "qemu-img"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QEMU(id, pin); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("a non-executable program: %v", err)
	}
	write(t, filepath.Join(store.Dir, "qemu", id, "bin/qemu-img"), []byte("changed"))
	if _, err := store.QEMU(id, pin); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("changed file: %v", err)
	}
}

func TestBIOS(t *testing.T) {
	store := Store{t.TempDir()}
	data := []byte("bios")
	sum := hexSum(data)
	write(t, filepath.Join(store.Dir, "bios", sum+".bin"), data)
	if path, err := store.BIOS(sum); err != nil || path != filepath.Join(store.Dir, "bios", sum+".bin") {
		t.Fatal(path, err)
	}
	other := hexSum([]byte("other"))
	write(t, filepath.Join(store.Dir, "bios", other+".bin"), data)
	if _, err := store.BIOS(other); err == nil {
		t.Fatal("a BIOS that does not match its name was accepted")
	}
}

func TestManifestFiles(t *testing.T) {
	sum := strings.Repeat("a", 64)
	files, err := manifestFiles("build_id=x\n\n# Other\n" + sum + "  not/a/file\n# Files (SHA256)\n" + sum + "  bin/qemu-img\n")
	if err != nil || len(files) != 1 || files["bin/qemu-img"] != sum {
		t.Fatal(files, err)
	}
	for _, line := range []string{sum + "  /abs", sum + "  ../up", sum + "  a/../b", "xyz  bin/x", sum + " bin/x"} {
		if _, err := manifestFiles("# Files (SHA256)\n" + line + "\n"); err == nil {
			t.Errorf("accepted %q", line)
		}
	}
	if _, err := manifestFiles("# Files (SHA256)\n"); err == nil {
		t.Error("accepted a manifest without files")
	}
}

func TestHashFileRejects(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "file"), []byte("x"))
	if err := os.Symlink(filepath.Join(dir, "file"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, name := range []string{"link", "fifo", "."} {
			if _, _, err := hashFile(filepath.Join(dir, name)); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("hashing a FIFO blocked")
	}
}

func TestLocate(t *testing.T) {
	if s, err := Locate("rel"); err != nil || !filepath.IsAbs(s.Dir) {
		t.Fatal(s, err)
	}
}

func TestKernel(t *testing.T) {
	store := Store{t.TempDir()}
	data := []byte("zImage")
	sum := hexSum(data)
	write(t, filepath.Join(store.Dir, "kernels", sum+".zImage"), data)
	if path, err := store.Kernel(sum); err != nil || path != filepath.Join(store.Dir, "kernels", sum+".zImage") {
		t.Fatal(path, err)
	}
	other := hexSum([]byte("other"))
	write(t, filepath.Join(store.Dir, "kernels", other+".zImage"), data)
	if _, err := store.Kernel(other); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("a kernel that does not match its name: %v", err)
	}
	if _, err := store.Kernel(hexSum([]byte("missing"))); err == nil || !strings.Contains(err.Error(), "does not have") {
		t.Fatalf("a missing kernel: %v", err)
	}
	if _, err := store.Kernel("../x"); err == nil {
		t.Fatal("an invalid SHA256 was accepted")
	}
}

func TestCurrentKernel(t *testing.T) {
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	p, err := parsePins("qemu 9.2.4-0123456789ab https://x " + a + " " + a + "\nbios b https://x " + a +
		"\nkernel 6.6.84-og https://k/1 " + a + "\nkernel 6.18.33-og https://k/2 " + b + "\nkernel 6.6.84-og https://k/3 " + c + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if k, ok := p.CurrentKernel("6.6.84-og"); !ok || k.SHA256 != c {
		t.Fatalf("%+v %v", k, ok)
	}
	if _, ok := p.CurrentKernel("6.1.0-og"); ok {
		t.Fatal("found a kernel for an unpinned release")
	}
	if got := p.KernelReleases(); strings.Join(got, " ") != "6.6.84-og 6.18.33-og" {
		t.Fatal(got)
	}
	for _, line := range []string{"kernel 6.6.84 https://k " + a, "kernel 6.6.84-og http://k " + a, "kernel 6.6.84-og https://k x"} {
		if _, err := parsePins("qemu 9.2.4-0123456789ab https://x " + a + " " + a + "\nbios b https://x " + a + "\n" + line + "\n"); err == nil {
			t.Errorf("accepted %q", line)
		}
	}
}
