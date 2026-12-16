package disk

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

// The boot transaction, on a synthetic disk made with the real qemu-img: a
// boot partition with both slots' signed kernels and boot entries, as the
// firmware has it.

const testOptions = "root=PARTLABEL=rootfs quiet"

// slotDisk makes a qcow2 disk in dir with a boot partition holding env and
// both slots, their kernels and command lines signed with the key of the
// certificate it returns. It skips the test without the tools.
func slotDisk(t *testing.T, dir string, env map[string]string) (string, *x509.Certificate, Tools) {
	t.Helper()
	tools := Tools{QEMUImg: "qemu-img", QEMUIO: "qemu-io"}
	if err := tool.Require("qemu-img", "qemu-io", "mkfs.ext4", "debugfs", "e2fsck"); err != nil {
		t.Skip(err)
	}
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
	block, err := encodeEnvironment(env)
	if err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(dir, "tree")
	files := map[string][]byte{"grub/grubenv": block}
	for _, slot := range Slots {
		kernel := []byte("the kernel of " + slot)
		files[slot+".bin"], files[slot+".bin.sig"], files[slot+".bin.cmdline.sig"] = kernel, sign(kernel), sign([]byte(testOptions))
		files["loader/entries/"+slot+".conf"] = fmt.Appendf(nil, "title Opengear\nversion 1.0.%c\nlinux %s.bin\noptions %s\n",
			slot[len(slot)-1], slot, testOptions)
	}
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
	if err := sparseFile(boot, model.BootSectors*512); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", "-q", "-F", "-d", tree, boot); err != nil {
		t.Fatal(err)
	}
	if err := sparseFile(raw, (model.BootStart+model.BootSectors)*512); err != nil {
		t.Fatal(err)
	}
	if err := writePartition(raw, model.Partition{Start: model.BootStart, Sectors: model.BootSectors}, boot); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(ctx, nil, 0, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", raw, qcow); err != nil {
		t.Fatal(err)
	}
	return qcow, cert, tools
}

// guestWrites changes the disk's boot partition as the guest would: it
// sets env's entries in the GRUB environment and adds the file name.
func guestWrites(t *testing.T, diskPath string, tools Tools, env map[string]string, name string) {
	t.Helper()
	ctx := context.Background()
	work := t.TempDir()
	v, err := bootView(ctx, diskPath, work, tools)
	if err != nil {
		t.Fatal(err)
	}
	current := diskEnvironment(t, diskPath, tools)
	maps.Copy(current, env)
	block, err := encodeEnvironment(current)
	if err != nil {
		t.Fatal(err)
	}
	if name != "" {
		if err := os.WriteFile(filepath.Join(work, "guest"), []byte("the guest's"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := debugfs(ctx, work, "write guest "+name, true, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeEnvironment(ctx, diskPath, v, block, tools); err != nil {
		t.Fatal(err)
	}
}

// hasFile reports whether the disk's boot partition has the file name.
func hasFile(t *testing.T, diskPath string, tools Tools, name string) bool {
	t.Helper()
	work := t.TempDir()
	ctx := context.Background()
	if _, err := bootView(ctx, diskPath, work, tools); err != nil {
		t.Fatal(err)
	}
	out, err := debugfs(ctx, work, "stat "+name, false, 0)
	return err == nil && strings.Contains(string(out), "Type: regular")
}

// attemptOn reads rundir's attempt record; nil if there is none.
func attemptOn(t *testing.T, rundir string) *attempt {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(rundir, attemptFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var a attempt
	if err := json.Unmarshal(data, &a); err != nil {
		t.Fatal(err)
	}
	return &a
}

// A new VM's environment, as the disk is built, and one where platypus_0
// has booted.
var (
	fresh = initialEnvironment()
	// As RAUC leaves it after installing into platypus_1.
	installed = map[string]string{"ORDER": "platypus_1 platypus_0",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	booted = func() map[string]string {
		env := maps.Clone(initialEnvironment())
		env["platypus_0_BOOTED"] = "1"
		return env
	}()
)

func TestBootTransaction(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		env  map[string]string
		// slot is the slot Prepare picks, next the one the next boot does.
		slot, next string
		// run is what happens after Prepare, before the runner dies; it
		// returns the outcome Recover should report.
		run func(t *testing.T, s *Selection, diskPath, rundir string, tools Tools) Recovery
		// after is the environment Recover should leave, guest is a file
		// the guest wrote that must survive.
		after map[string]string
		guest string
	}{
		{"interrupted before the guest started", booted, "platypus_0", "platypus_0", func(*testing.T, *Selection, string, string, Tools) Recovery { return Undone }, booted, ""},
		{"interrupted while the guest ran", booted, "platypus_0", "platypus_0", func(t *testing.T, s *Selection, diskPath, rundir string, tools Tools) Recovery {
			if err := s.Started(rundir); err != nil {
				t.Fatal(err)
			}
			// It wrote to the boot partition, but did not mark the slot.
			guestWrites(t, diskPath, tools, map[string]string{"guest_var": "1"}, "/guest.txt")
			return Undone
		}, with(booted, "guest_var", "1"), "/guest.txt"},
		{"the guest marked its slot good", fresh, "platypus_0", "platypus_0", func(t *testing.T, s *Selection, diskPath, rundir string, tools Tools) Recovery {
			if err := s.Started(rundir); err != nil {
				t.Fatal(err)
			}
			guestWrites(t, diskPath, tools, map[string]string{"platypus_0_TRY": "0", "platypus_0_BOOTED": "1"}, "/guest.txt")
			if good, err := MarkedGood(ctx, diskPath, rundir, s.Slot, tools); err != nil || !good {
				t.Fatalf("MarkedGood = %v, %v", good, err)
			}
			return Untouched
		}, booted, "/guest.txt"},
		{"started, then taken back as not started", booted, "platypus_0", "platypus_0", func(t *testing.T, s *Selection, diskPath, rundir string, tools Tools) Recovery {
			if err := s.Started(rundir); err != nil {
				t.Fatal(err)
			}
			if err := s.NotStarted(rundir); err != nil {
				t.Fatal(err)
			}
			return Undone
		}, booted, ""},
		// An upgrade's first boot, stopped: as after a power cut, the
		// firmware falls back.
		{"a new slot's trial interrupted while the guest ran", installed, "platypus_1", "platypus_0", func(t *testing.T, s *Selection, diskPath, rundir string, tools Tools) Recovery {
			if err := s.Started(rundir); err != nil {
				t.Fatal(err)
			}
			return TrialEnded
		}, with(installed, "platypus_1_TRY", "1"), ""},
		{"a new slot's trial interrupted before the guest started", installed, "platypus_1", "platypus_1", func(*testing.T, *Selection, string, string, Tools) Recovery {
			return Undone
		}, installed, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			diskPath, cert, tools := slotDisk(t, dir, tc.env)
			rundir := filepath.Join(dir, "run")
			if err := os.Mkdir(rundir, 0o700); err != nil {
				t.Fatal(err)
			}
			s, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", tools)
			if err != nil {
				t.Fatal(err)
			}
			// Prepare chose the slot, checked and copied its kernel, recorded
			// the attempt, then the slot's trial in the environment.
			if s.Slot != tc.slot || !strings.HasPrefix(s.Options, testOptions+" rauc.slot="+tc.slot) {
				t.Fatalf("selection %+v", s)
			}
			if kernel, err := os.ReadFile(s.Kernel); err != nil || string(kernel) != "the kernel of "+tc.slot {
				t.Fatalf("kernel %q, %v", kernel, err)
			}
			if a := attemptOn(t, rundir); a == nil || a.Started || a.Slot != s.Slot {
				t.Fatalf("attempt %+v", a)
			}
			if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, with(tc.env, tc.slot+"_TRY", "1", tc.slot+"_BOOTED", "0")) {
				t.Fatalf("the environment after Prepare is %v", env)
			}
			want := tc.run(t, s, diskPath, rundir, tools)
			// The runner died: the next start recovers.
			got, slot, err := Recover(ctx, diskPath, rundir, tools)
			if err != nil || got != want || slot != s.Slot {
				t.Fatalf("Recover = %v, %q, %v; want %v", got, slot, err, want)
			}
			if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, tc.after) {
				t.Errorf("the environment is %v, want %v", env, tc.after)
			}
			if tc.guest != "" && !hasFile(t, diskPath, tools, tc.guest) {
				t.Errorf("the guest's %s is gone", tc.guest)
			}
			if a := attemptOn(t, rundir); a != nil {
				t.Errorf("the attempt record remains: %+v", a)
			}
			// A second recovery changes nothing.
			if got, _, err := Recover(ctx, diskPath, rundir, tools); err != nil || got != Untouched {
				t.Errorf("Recover again = %v, %v", got, err)
			}
			if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, tc.after) {
				t.Errorf("after a second recovery the environment is %v, want %v", env, tc.after)
			}
			// And the next boot picks the slot the environment says.
			next, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", tools)
			if err != nil || next.Slot != tc.next {
				t.Fatalf("the next Prepare = %+v, %v", next, err)
			}
		})
	}
}

// with is env with the changes, pairs of key and value.
func with(env map[string]string, changes ...string) map[string]string {
	env = maps.Clone(env)
	for i := 0; i < len(changes); i += 2 {
		env[changes[i]] = changes[i+1]
	}
	return env
}

func TestRecoverInterruptedDuringARecovery(t *testing.T) {
	// A runner that died while it recovered: it restored the environment
	// but did not get to remove the record.
	ctx := context.Background()
	dir := t.TempDir()
	diskPath, cert, tools := slotDisk(t, dir, booted)
	rundir := filepath.Join(dir, "run")
	if err := os.Mkdir(rundir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", tools)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Restore(ctx, diskPath, rundir, tools); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, _, err := Recover(ctx, diskPath, rundir, tools); err != nil {
			t.Fatal(err)
		}
		if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, booted) {
			t.Fatalf("the environment is %v, want %v", env, booted)
		}
	}
}

func TestRecoverAfterAPartialWrite(t *testing.T) {
	// Prepare's write to the disk is several runs of blocks, written in
	// turn: a runner killed (or a host lost) between two leaves only some
	// of them written. Each such disk is recovered to the environment
	// before the attempt.
	ctx := context.Background()
	dir := t.TempDir()
	diskPath, _, tools := slotDisk(t, dir, booted)
	original, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	// Prepare's change, run by run.
	work := t.TempDir()
	v, err := bootView(ctx, diskPath, work, tools)
	if err != nil {
		t.Fatal(err)
	}
	previous, err := encodeEnvironment(booted)
	if err != nil {
		t.Fatal(err)
	}
	block, err := encodeEnvironment(with(booted, "platypus_0_TRY", "1", "platypus_0_BOOTED", "0"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "grubenv"), block, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{"rm /grub/grubenv", "write grubenv /grub/grubenv"} {
		if _, err := debugfs(ctx, work, request, true, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := ownedByRoot(ctx, work, "/grub/grubenv"); err != nil {
		t.Fatal(err)
	}
	commands, err := v.changes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) < 2 {
		t.Skipf("the write is %d run(s): nothing partial to test", len(commands))
	}
	// Any of the runs, in any order, may have reached the disk.
	for mask := 1; mask < 1<<len(commands)-1; mask++ {
		t.Run(fmt.Sprintf("runs %b of %d", mask, len(commands)), func(t *testing.T) {
			t.Parallel()
			diskPath := filepath.Join(t.TempDir(), "disk.qcow2")
			if err := os.WriteFile(diskPath, original, 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"-f", "qcow2"}
			for i, c := range commands {
				if mask&(1<<i) != 0 {
					args = append(args, "-c", c)
				}
			}
			if _, err := tool.RunIn(ctx, work, nil, 0, tools.QEMUIO, append(args, diskPath)...); err != nil {
				t.Fatal(err)
			}
			rundir := t.TempDir()
			if err := (&Selection{Slot: "platypus_0", previous: previous}).record(rundir, false); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Recover(ctx, diskPath, rundir, tools); err != nil {
				t.Fatalf("Recover: %v", err)
			}
			if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, booted) {
				t.Fatalf("the environment is %v, want %v", env, booted)
			}
		})
	}
}
