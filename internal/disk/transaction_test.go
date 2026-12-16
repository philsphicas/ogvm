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
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	return slotDiskBlocks(t, dir, env, 0)
}

// slotDiskBlocks is slotDisk with a boot partition of blockSize blocks, or
// mkfs.ext4's choice for 0.
func slotDiskBlocks(t *testing.T, dir string, env map[string]string, blockSize int) (string, *x509.Certificate, Tools) {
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
	mkfs := []string{"-q", "-F", "-d", tree}
	if blockSize != 0 {
		mkfs = append(mkfs, "-b", strconv.Itoa(blockSize))
	}
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", append(mkfs, boot)...); err != nil {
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
	for _, path := range []string{boot, raw, tree} {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	return qcow, cert, tools
}

// scratch is a work directory for one look at a disk, removed when done.
func scratch(t *testing.T) (string, func()) {
	t.Helper()
	work, err := os.MkdirTemp("", "ogvm-disk-")
	if err != nil {
		t.Fatal(err)
	}
	return work, func() { _ = os.RemoveAll(work) }
}

// guestWrites changes the disk's boot partition as the guest would: it
// sets env's entries in the GRUB environment and adds the file name.
func guestWrites(t *testing.T, diskPath string, tools Tools, env map[string]string, name string) {
	t.Helper()
	ctx := context.Background()
	current := diskEnvironment(t, diskPath, tools)
	work, done := scratch(t)
	defer done()
	v, err := bootView(ctx, diskPath, work, tools)
	if err != nil {
		t.Fatal(err)
	}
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

// hasFile reports whether the disk's boot partition has the file name,
// with the guest's contents.
func hasFile(t *testing.T, diskPath string, tools Tools, name string) bool {
	t.Helper()
	work, done := scratch(t)
	defer done()
	ctx := context.Background()
	if _, err := bootView(ctx, diskPath, work, tools); err != nil {
		t.Fatal(err)
	}
	out, err := debugfs(ctx, work, "cat "+name, false, 0)
	return err == nil && string(out) == "the guest's"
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
		// A new slot's, so that a record still taken as started would end
		// its trial.
		{"started, then taken back as not started", installed, "platypus_1", "platypus_1", func(t *testing.T, s *Selection, diskPath, rundir string, tools Tools) Recovery {
			if err := s.Started(rundir); err != nil {
				t.Fatal(err)
			}
			if a := attemptOn(t, rundir); a == nil || !a.Started {
				t.Fatalf("attempt %+v", a)
			}
			if err := s.NotStarted(rundir); err != nil {
				t.Fatal(err)
			}
			if a := attemptOn(t, rundir); a == nil || a.Started {
				t.Fatalf("attempt %+v", a)
			}
			return Undone
		}, installed, ""},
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

func TestRestoreReplacesAGarbledEnvironment(t *testing.T) {
	// A runner killed in Prepare's write can leave the GRUB environment
	// unreadable; the attempt is undone all the same.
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
	work, done := scratch(t)
	defer done()
	v, err := bootView(ctx, diskPath, work, tools)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "garbled"), []byte("not an environment"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{"rm /grub/grubenv", "write garbled /grub/grubenv"} {
		if _, err := debugfs(ctx, work, request, true, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := v.write(ctx, diskPath, tools); err != nil {
		t.Fatal(err)
	}
	if _, err := MarkedGood(ctx, diskPath, rundir, s.Slot, tools); err == nil {
		t.Fatal("the environment is not garbled")
	}
	if err := s.Restore(ctx, diskPath, rundir, tools); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, booted) {
		t.Fatalf("the environment is %v, want %v", env, booted)
	}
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
	if a := attemptOn(t, rundir); a == nil {
		t.Fatal("no attempt record left")
	}
	for _, want := range []Recovery{Undone, Untouched} {
		if got, _, err := Recover(ctx, diskPath, rundir, tools); err != nil || got != want {
			t.Fatalf("Recover = %v, %v; want %v", got, err, want)
		}
		if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, booted) {
			t.Fatalf("the environment is %v, want %v", env, booted)
		}
		if a := attemptOn(t, rundir); a != nil {
			t.Fatalf("the attempt record remains: %+v", a)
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
	late, err := v.superblocks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all, err := v.changes(ctx, late...)
	if err != nil {
		t.Fatal(err)
	}
	// As writeEnvironment writes them, in any order, as a host lost
	// before a flush may leave them.
	commands := slices.DeleteFunc(all, func(c string) bool { return c == "flush" })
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

// rawPartition copies the disk's boot partition, as it is, to work/raw.
func rawPartition(t *testing.T, diskPath, work string, tools Tools) string {
	t.Helper()
	raw := filepath.Join(work, "raw")
	if _, err := tool.Run(context.Background(), nil, 0, tools.QEMUImg, "dd", "-f", "qcow2", "-O", "raw", "bs=1048576",
		fmt.Sprintf("skip=%d", model.BootStart/2048), fmt.Sprintf("count=%d", (model.BootStart+model.BootSectors)/2048),
		"if="+diskPath, "of="+raw); err != nil {
		t.Fatal(err)
	}
	return raw
}

// checkRaw runs e2fsck with mode (-n, or -p as bootView does) on a copy of
// the disk's boot partition as it is.
func checkRaw(t *testing.T, diskPath, mode string, tools Tools) error {
	t.Helper()
	work, done := scratch(t)
	defer done()
	_, err := tool.RunIn(context.Background(), work, nil, 0, "e2fsck", "-f", mode, rawPartition(t, diskPath, work, tools))
	return err
}

func TestRecoverAfterATornSuperblock(t *testing.T) {
	for _, size := range []int{1024, 2048, 4096} {
		t.Run(strconv.Itoa(size), func(t *testing.T) { tornSuperblock(t, size) })
	}
}

// tornSuperblock is TestRecoverAfterATornSuperblock with blockSize blocks.
func tornSuperblock(t *testing.T, blockSize int) {
	ctx := context.Background()
	dir := t.TempDir()
	diskPath, cert, tools := slotDiskBlocks(t, dir, booted, blockSize)
	// The guest's file, which it changes below, in the journal only.
	guestWrites(t, diskPath, tools, nil, "/guest")
	rundir := filepath.Join(dir, "run")
	if err := os.Mkdir(rundir, 0o700); err != nil {
		t.Fatal(err)
	}
	work, done := scratch(t)
	defer done()
	raw, err := os.Open(rawPartition(t, diskPath, work, tools))
	if err != nil {
		t.Fatal(err)
	}
	sector := make([]byte, 512)
	_, err = raw.ReadAt(sector, 1024)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	// s_wtime, at 0x30, as a later write would leave it.
	sector[0x30]++
	if err := os.WriteFile(filepath.Join(work, "torn"), sector, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", tools); err != nil {
		t.Fatal(err)
	}
	journaled(t, diskPath, tools, "/guest", "THE GUEST'S")
	abs, _ := filepath.Abs(diskPath)
	if _, err := tool.RunIn(ctx, work, nil, 0, tools.QEMUIO, "-f", "qcow2",
		"-c", fmt.Sprintf("write -q -s torn %d 512", model.BootStart*512+1024), abs); err != nil {
		t.Fatal(err)
	}
	if err := checkRaw(t, diskPath, "-p", tools); err == nil || !strings.Contains(err.Error(), "while trying to open") {
		t.Fatalf("the torn superblock is not damage e2fsck refuses: %v", err)
	}
	for _, want := range []Recovery{Undone, Untouched} {
		if got, _, err := Recover(ctx, diskPath, rundir, tools); err != nil || got != want {
			t.Fatalf("Recover = %v, %v; want %v", got, err, want)
		}
	}
	// The repair is on the disk, not just in a copy.
	if err := checkRaw(t, diskPath, "-n", tools); err != nil {
		t.Fatalf("the boot partition after recovery: %v", err)
	}
	if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, booted) {
		t.Fatalf("the environment is %v, want %v", env, booted)
	}
	// The journaled change was replayed, and written back.
	if out, err := debugfs(ctx, extracted(t, diskPath, tools), "cat /guest", false, 0); err != nil || string(out) != "THE GUEST'S" {
		t.Fatalf("the guest's file: %q, %v", out, err)
	}
	if next, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", tools); err != nil || next.Slot != "platypus_0" {
		t.Fatalf("the next Prepare = %+v, %v", next, err)
	}
}

// journaled changes the disk's boot partition as a guest stopped before
// its journal was checkpointed would leave it: file name's first block
// holds data in the journal only.
func journaled(t *testing.T, diskPath string, tools Tools, name, data string) {
	t.Helper()
	ctx := context.Background()
	work, done := scratch(t)
	defer done()
	if _, err := bootView(ctx, diskPath, work, tools); err != nil {
		t.Fatal(err)
	}
	out, err := debugfs(ctx, work, "bmap "+name+" 0", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	block, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	contents := make([]byte, blockSize(t, work))
	copy(contents, data)
	journalBlock(t, diskPath, tools, block, contents)
	// On the disk, only the journal has it.
	if out, err := debugfs(ctx, extracted(t, diskPath, tools), "cat "+name, false, 0); err != nil || string(out) == data {
		t.Fatalf("the change is not only in the journal: %q, %v", out, err)
	}
}

// blockSize is the block size of the boot partition copy in work.
func blockSize(t *testing.T, work string) int {
	t.Helper()
	stats, err := debugfs(context.Background(), work, "stats", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(stats), "\n") {
		if after, ok := strings.CutPrefix(line, "Block size:"); ok {
			if size, err := strconv.Atoi(strings.TrimSpace(after)); err == nil {
				return size
			}
		}
	}
	t.Fatal("no block size")
	return 0
}

// journalBlock commits contents for the boot partition's block to its
// journal, and only there.
func journalBlock(t *testing.T, diskPath string, tools Tools, block int64, contents []byte) {
	t.Helper()
	ctx := context.Background()
	work, done := scratch(t)
	defer done()
	v, err := bootView(ctx, diskPath, work, tools)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "block"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("jo\njw -b %d block\njc\n", block)
	if _, err := tool.RunIn(ctx, work, strings.NewReader(script), 0, "debugfs", "-w", "-f", "-", viewFile); err != nil {
		t.Fatal(err)
	}
	// Written as is, as the guest's kernel would leave it.
	commands, err := v.changes(ctx)
	if err != nil || len(commands) == 0 {
		t.Fatalf("changes %v, %v", commands, err)
	}
	abs, _ := filepath.Abs(diskPath)
	args := []string{"-f", "qcow2"}
	for _, c := range commands {
		args = append(args, "-c", c)
	}
	if _, err := tool.RunIn(ctx, work, nil, 0, tools.QEMUIO, append(args, abs)...); err != nil {
		t.Fatal(err)
	}
}

// extracted is a directory with the disk's boot partition, as it is, as
// viewFile.
func extracted(t *testing.T, diskPath string, tools Tools) string {
	t.Helper()
	work := t.TempDir()
	if err := os.Rename(rawPartition(t, diskPath, work, tools), filepath.Join(work, viewFile)); err != nil {
		t.Fatal(err)
	}
	return work
}

func TestRecoverAfterAPartialWriteOfAReplayedJournal(t *testing.T) {
	// The write that follows a journal's replay, in a copy, is several runs
	// of blocks, then, each after a flush, the superblocks that say the
	// journal was replayed. It may stop after any of them; before the first
	// flush, any run may be all that is missing. The guest's journaled
	// change is kept either way.
	ctx := context.Background()
	dir := t.TempDir()
	diskPath, cert, tools := slotDisk(t, dir, booted)
	guestWrites(t, diskPath, tools, nil, "/guest")
	journaled(t, diskPath, tools, "/guest", "THE GUEST'S")
	original, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	v, err := bootView(ctx, diskPath, work, tools)
	if err != nil {
		t.Fatal(err)
	}
	block, err := encodeEnvironment(booted)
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
	late, err := v.superblocks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	commands, err := v.changes(ctx, late...)
	if err != nil {
		t.Fatal(err)
	}
	flushed := slices.Index(commands, "flush")
	if flushed < 2 || len(commands) != flushed+4 {
		t.Fatalf("the write: %q", commands)
	}
	type written struct {
		name string
		runs func(i int) bool
	}
	var cases []written
	for k := 1; k < len(commands); k++ {
		cases = append(cases, written{fmt.Sprintf("the first %d of %d", k, len(commands)), func(i int) bool { return i < k }})
	}
	for missing := range flushed {
		cases = append(cases, written{fmt.Sprintf("the first %d but %d", flushed, missing), func(i int) bool { return i < flushed && i != missing }})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			diskPath := filepath.Join(t.TempDir(), "disk.qcow2")
			if err := os.WriteFile(diskPath, original, 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"-f", "qcow2"}
			for i, command := range commands {
				if c.runs(i) {
					args = append(args, "-c", command)
				}
			}
			if _, err := tool.RunIn(ctx, work, nil, 0, tools.QEMUIO, append(args, diskPath)...); err != nil {
				t.Fatal(err)
			}
			rundir := t.TempDir()
			if _, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", tools); err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			if err := checkRaw(t, diskPath, "-n", tools); err != nil {
				t.Fatalf("the boot partition after Prepare: %v", err)
			}
			if out, err := debugfs(ctx, extracted(t, diskPath, tools), "cat /guest", false, 0); err != nil || string(out) != "THE GUEST'S" {
				t.Fatalf("the guest's file: %q, %v", out, err)
			}
		})
	}
}

func TestOtherDamageIsNotRepaired(t *testing.T) {
	// Damage that e2fsck -p refuses but can open, as a corrupted inode
	// table, is not repaired blindly: the boot partition is reported
	// damaged, with a torn superblock too.
	for _, torn := range []bool{false, true} {
		t.Run(fmt.Sprintf("torn=%v", torn), func(t *testing.T) { otherDamage(t, torn) })
	}
}

func otherDamage(t *testing.T, torn bool) {
	ctx := context.Background()
	dir := t.TempDir()
	diskPath, _, tools := slotDisk(t, dir, booted)
	work, done := scratch(t)
	defer done()
	if _, err := bootView(ctx, diskPath, work, tools); err != nil {
		t.Fatal(err)
	}
	if _, err := debugfs(ctx, work, "set_inode_field /grub links_count 7", true, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := debugfs(ctx, work, "set_inode_field /grub/grubenv block[0] 1", true, 0); err != nil {
		t.Fatal(err)
	}
	raw := filepath.Join(work, "broken.raw")
	if err := sparseFile(raw, (model.BootStart+model.BootSectors)*512); err != nil {
		t.Fatal(err)
	}
	if err := writePartition(raw, model.Partition{Start: model.BootStart, Sectors: model.BootSectors}, filepath.Join(work, viewFile)); err != nil {
		t.Fatal(err)
	}
	if torn {
		// s_wtime, past its checksum, as in TestRecoverAfterATornSuperblock.
		f, err := os.OpenFile(raw, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 1)
		at := int64(model.BootStart*512 + 1024 + 0x30)
		if _, err := f.ReadAt(b, at); err != nil {
			t.Fatal(err)
		}
		b[0]++
		_, err = f.WriteAt(b, at)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(diskPath); err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(ctx, nil, 0, "qemu-img", "convert", "-f", "raw", "-O", "qcow2", raw, diskPath); err != nil {
		t.Fatal(err)
	}
	if torn {
		if err := checkRaw(t, diskPath, "-p", tools); err == nil || !strings.Contains(err.Error(), "while trying to open") {
			t.Fatalf("the torn superblock is not damage e2fsck refuses: %v", err)
		}
	}
	if _, err := bootView(ctx, diskPath, t.TempDir(), tools); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("bootView = %v", err)
	}
}

func TestAFailedPhaseOfAWriteStopsIt(t *testing.T) {
	// qemu-io goes on after a failed command: a phase of the write that
	// fails is the last one tried, so the superblocks after it are not
	// written.
	ctx := context.Background()
	dir := t.TempDir()
	diskPath, cert, tools := slotDisk(t, dir, booted)
	rundir := filepath.Join(dir, "run")
	if err := os.Mkdir(rundir, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(dir, "calls")
	wrapper := filepath.Join(dir, "qemu-io")
	if err := os.WriteFile(wrapper, []byte(fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexit 1\n", calls)), 0o700); err != nil {
		t.Fatal(err)
	}
	failing := tools
	failing.QEMUIO = wrapper
	if _, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", failing); err == nil {
		t.Fatal("Prepare succeeded")
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	primary := fmt.Sprintf(" %d %d ", model.BootStart*512+superblockSize, superblockSize)
	if got := strings.Split(strings.TrimSpace(string(data)), "\n"); len(got) != 1 || strings.Contains(got[0], primary) {
		t.Fatalf("qemu-io was run %d times: %q", len(got), got)
	}
}

func TestPrepareKilledDuringItsWrite(t *testing.T) {
	// Prepare's writes, through a qemu-io that checks the attempt is
	// recorded first, die after each of their calls but the last. The
	// guest left a journal whose metadata the edit changes: the block of
	// the GRUB environment's inode.
	if err := tool.Require("qemu-io"); err != nil {
		t.Skip(err)
	}
	ctx := context.Background()
	diskPath, cert, tools := slotDisk(t, t.TempDir(), booted)
	work, done := scratch(t)
	if _, err := bootView(ctx, diskPath, work, tools); err != nil {
		t.Fatal(err)
	}
	out, err := debugfs(ctx, work, "imap /grub/grubenv", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	var block int64
	if _, err := fmt.Sscanf(string(out[strings.Index(string(out), "located at block"):]), "located at block %d", &block); err != nil {
		t.Fatalf("imap: %q, %v", out, err)
	}
	size := int64(blockSize(t, work))
	contents := make([]byte, size)
	f, err := os.Open(filepath.Join(work, viewFile))
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.ReadAt(contents, block*size)
	f.Close()
	done()
	if err != nil {
		t.Fatal(err)
	}
	// As the guest last committed it, before the edit.
	journalBlock(t, diskPath, tools, block, contents)
	original, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	real, err := exec.LookPath("qemu-io")
	if err != nil {
		t.Fatal(err)
	}
	// run prepares a copy of the disk, Prepare's on it through a qemu-io
	// that dies after kill calls (or none), and returns the calls made.
	run := func(t *testing.T, kill int) (string, string, string) {
		dir := t.TempDir()
		diskPath := filepath.Join(dir, "disk.qcow2")
		if err := os.WriteFile(diskPath, original, 0o600); err != nil {
			t.Fatal(err)
		}
		rundir := filepath.Join(dir, "run")
		if err := os.Mkdir(rundir, 0o700); err != nil {
			t.Fatal(err)
		}
		calls := filepath.Join(dir, "calls")
		wrapper := filepath.Join(dir, "qemu-io")
		script := fmt.Sprintf(`#!/bin/sh
test -s %q || { echo "no attempt record" >&2; exit 3; }
echo "$*" >> %q
%q "$@" || exit 4
test %d -eq 0 || test "$(wc -l < %q)" -lt %d || kill -9 $$
`, filepath.Join(rundir, attemptFile), calls, real, kill, calls, kill)
		if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		killed := tools
		killed.QEMUIO = wrapper
		_, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", killed)
		if kill > 0 && (err == nil || !strings.Contains(err.Error(), "signal: killed")) {
			t.Fatalf("Prepare = %v, not the killed write", err)
		} else if kill == 0 && err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(calls)
		return diskPath, rundir, string(data)
	}
	_, _, all := run(t, 0)
	n := strings.Count(all, "\n")
	if n < 3 {
		t.Fatalf("Prepare made %d calls: %q", n, all)
	}
	for kill := 1; kill < n; kill++ {
		t.Run(fmt.Sprintf("killed after %d of %d", kill, n), func(t *testing.T) {
			diskPath, rundir, _ := run(t, kill)
			for _, want := range []Recovery{Undone, Untouched} {
				if got, _, err := Recover(ctx, diskPath, rundir, tools); err != nil || got != want {
					t.Fatalf("Recover = %v, %v; want %v", got, err, want)
				}
				if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, booted) {
					t.Fatalf("the environment is %v, want %v", env, booted)
				}
			}
			if err := checkRaw(t, diskPath, "-n", tools); err != nil {
				t.Fatalf("the boot partition after recovery: %v", err)
			}
			if next, err := Prepare(ctx, diskPath, rundir, cert, "ttyS0,115200", tools); err != nil || next.Slot != "platypus_0" {
				t.Fatalf("the next Prepare = %+v, %v", next, err)
			}
		})
	}
}
