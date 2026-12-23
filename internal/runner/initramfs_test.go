package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestUnpackKernel checks that a boot of the same firmware kernel uses the
// initramfs that an earlier one unpacked, and that anything else has it
// unpacked again.
func TestUnpackKernel(t *testing.T) {
	initramfs := newc()
	// Another kernel's, of the same release: its init has another mode.
	other := bytes.Replace(initramfs, []byte("000081ED"), []byte("000081A4"), 1)
	saved := ogvmSHA256
	t.Cleanup(func() { ogvmSHA256 = saved })
	for _, tc := range []struct {
		name string
		// ogvm is the running ogvm's SHA256.
		ogvm string
		// change is what happens between the two boots.
		change func(t *testing.T, kernel, initramfs, record string)
		want   []byte
		kept   bool
	}{
		{"the same kernel", "1", func(*testing.T, string, string, string) {}, initramfs, true},
		{"another kernel", "1", func(t *testing.T, kernel, _, _ string) {
			writeFile(t, kernel, fakeZImage(t, "6.18.33-og", other), 0o600)
		}, other, false},
		{"another ogvm", "1", func(*testing.T, string, string, string) { ogvmSHA256 = func() string { return "2" } }, initramfs, false},
		{"an ogvm that cannot be read", "", func(*testing.T, string, string, string) {}, initramfs, false},
		{"another initramfs in its place", "1", func(t *testing.T, _, path, _ string) { writeFile(t, path, other, 0o600) }, initramfs, false},
		{"no initramfs", "1", func(_ *testing.T, _, path, _ string) { os.Remove(path) }, initramfs, false},
		{"a damaged record", "1", func(t *testing.T, _, _, record string) {
			data, err := os.ReadFile(record)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, record, bytes.Replace(data, []byte("6.18.33-og"), []byte("6.18.57-og"), 1), 0o600)
		}, initramfs, false},
		{"a record that cannot be replaced", "1", func(t *testing.T, _, _, record string) {
			os.Remove(record)
			if err := os.Mkdir(record, 0o700); err != nil {
				t.Fatal(err)
			}
		}, initramfs, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ogvmSHA256 = func() string { return tc.ogvm }
			r, _ := testRunner(t, map[string]string{})
			kernel, rundir := filepath.Join(t.TempDir(), "kernel.bin"), t.TempDir()
			writeFile(t, kernel, fakeZImage(t, "6.18.33-og", initramfs), 0o600)
			_, path, err := r.unpackKernel(kernel, rundir)
			if err != nil {
				t.Fatal(err)
			}
			// One that is unpacked again has a new modification time.
			old := time.Unix(1, 0)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			tc.change(t, kernel, path, filepath.Join(rundir, unpackedFile))
			k, path, err := r.unpackKernel(kernel, rundir)
			if err != nil || k.Release != "6.18.33-og" {
				t.Fatalf("release %q, %v", k.Release, err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, withStartup(tc.want)) {
				t.Fatalf("initramfs %q, %v", got, err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if kept := info.ModTime().Equal(old); kept != tc.kept {
				t.Fatalf("kept %v, want %v", kept, tc.kept)
			}
		})
	}
}
