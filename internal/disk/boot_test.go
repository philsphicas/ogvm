package disk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"github.com/philsphicas/ogvm/internal/disk/disktest"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

func TestEnvironmentRoundTrip(t *testing.T) {
	block, err := encodeEnvironment(initialEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	if len(block) != envSize || !bytes.HasPrefix(block, []byte("# GRUB Environment Block\n")) {
		t.Fatalf("block %q", block)
	}
	env, err := parseEnvironment(block)
	if err != nil {
		t.Fatal(err)
	}
	if env["ORDER"] != "platypus_0 platypus_1" || env["platypus_1_OK"] != "1" {
		t.Fatalf("%v", env)
	}
}

func TestParseEnvironmentRejects(t *testing.T) {
	encode := func(env map[string]string) []byte {
		b, err := encodeEnvironment(env)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, block := range map[string][]byte{
		"short":          []byte("# GRUB Environment Block\nORDER=platypus_0\n"),
		"no slot order":  encode(map[string]string{"x": "1"}),
		"unknown slot":   encode(map[string]string{"ORDER": "other_0"}),
		"duplicate slot": encode(map[string]string{"ORDER": "platypus_0 platypus_0"}),
		"bad key":        encode(map[string]string{"ORDER": "platypus_0", "../x": "1"}),
	} {
		if _, err := parseEnvironment(block); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSelectSlot(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{initialEnvironment(), "platypus_0"},
		// An upgrade puts the new slot first, on trial: it boots until it
		// is marked booted or the trial fails.
		{map[string]string{"ORDER": "platypus_1 platypus_0", "platypus_1_OK": "1", "platypus_1_TRY": "1", "platypus_1_BOOTED": "1",
			"platypus_0_OK": "1", "platypus_0_TRY": "0"}, "platypus_1"},
		// A failed trial falls back.
		{map[string]string{"ORDER": "platypus_1 platypus_0", "platypus_1_OK": "1", "platypus_1_TRY": "1", "platypus_1_BOOTED": "0",
			"platypus_0_OK": "1", "platypus_0_TRY": "0"}, "platypus_0"},
		{map[string]string{"ORDER": "platypus_0", "platypus_0_OK": "0"}, ""},
	} {
		got, err := selectSlot(tc.env)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("selectSlot(%v) = %q, %v; want %q", tc.env, got, err, tc.want)
		}
	}
}

func TestBootNote(t *testing.T) {
	// As RAUC leaves the environment after installing into platypus_1 from
	// a booted platypus_0.
	installed := map[string]string{"ORDER": "platypus_1 platypus_0",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	with := func(changes ...string) map[string]string {
		env := maps.Clone(installed)
		for i := 0; i < len(changes); i += 2 {
			env[changes[i]] = changes[i+1]
		}
		return env
	}
	for _, tc := range []struct {
		name  string
		env   map[string]string
		state SlotState
		slot  string
		note  string
	}{
		{"a new VM", initialEnvironment(), SlotNew, "platypus_0", "a trial: the slot had not been marked booted since it was installed"},
		{"the first boot of an installed slot", installed, SlotNew, "platypus_1", "a trial: the slot had not been marked booted since it was installed"},
		{"an installed slot that booted", with("platypus_1_BOOTED", "1"), SlotBooted, "platypus_1", ""},
		{"a failed trial", with("platypus_1_TRY", "1"), SlotFailed, "platypus_0",
			"falling back: platypus_1 (firmware 2.0), first in the boot order, did not finish its last boot"},
		{"an install under way", with("ORDER", "platypus_0 platypus_1", "platypus_1_OK", "0"), SlotBad, "platypus_0", ""},
		{"a slot marked bad", with("platypus_1_OK", "0"), SlotBad, "platypus_0",
			"falling back: platypus_1 (firmware 2.0), first in the boot order, is marked bad, as while an install into it is incomplete"},
		// RAUC marks a slot bad as it installs into it, before the
		// firmware clears its BOOTED.
		{"an install into a slot that booted", with("ORDER", "platypus_0 platypus_1", "platypus_1_OK", "0", "platypus_1_BOOTED", "1"), SlotBad, "platypus_0", ""},
	} {
		slot, err := selectSlot(tc.env)
		if err != nil || slot != tc.slot {
			t.Errorf("%s: selected %q, %v; want %s", tc.name, slot, err, tc.slot)
			continue
		}
		slots := map[string]Slot{}
		for i, name := range Slots {
			slots[name] = Slot{Name: name, Version: fmt.Sprintf("%d.0", i+1), State: slotState(tc.env, name)}
		}
		if got := slots["platypus_1"].State; got != tc.state {
			t.Errorf("%s: platypus_1 is %s, want %s", tc.name, got, tc.state)
		}
		if got := bootNote(tc.env, slot, slots); got != tc.note {
			t.Errorf("%s: note %q, want %q", tc.name, got, tc.note)
		}
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("25.11.9\x1b]0;x\x07\xff ü"); got != "25.11.9?]0;x?? ü" {
		t.Fatalf("got %q", got)
	}
}

func TestTrial(t *testing.T) {
	installed := map[string]string{"ORDER": "platypus_1 platypus_0",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	with := func(env map[string]string, changes ...string) map[string]string {
		env = maps.Clone(env)
		for i := 0; i < len(changes); i += 2 {
			env[changes[i]] = changes[i+1]
		}
		return env
	}
	for _, tc := range []struct {
		name     string
		previous map[string]string
		slot     string
		want     bool
	}{
		{"a new slot's first boot", installed, "platypus_1", true},
		// A new VM's first boot has no slot that booted to fall back to.
		{"a new VM", initialEnvironment(), "platypus_0", false},
		{"a slot that booted", with(installed, "platypus_1_BOOTED", "1"), "platypus_1", false},
		{"an old slot's boot", with(installed, "ORDER", "platypus_0 platypus_1"), "platypus_0", false},
		// The boot order would not fall back to the slot that booted.
		{"no fall back in the order", with(installed, "ORDER", "platypus_1"), "platypus_1", false},
		{"a fall back marked bad", with(installed, "platypus_0_OK", "0", "platypus_0_BOOTED", "0"), "platypus_1", false},
		// RAUC marks a slot bad before its stale BOOTED is cleared.
		{"a fall back marked bad that booted", with(installed, "platypus_0_OK", "0"), "platypus_1", false},
	} {
		// As the attempt leaves the environment.
		env := with(tc.previous, tc.slot+"_TRY", "1", tc.slot+"_BOOTED", "0")
		if got := trial(tc.previous, env, tc.slot); got != tc.want {
			t.Errorf("%s: trial = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// bootDisk makes a qcow2 disk in dir holding only a boot partition, at its
// place on the disk, whose GRUB environment is env. It skips the test
// without the tools.
func bootDisk(t *testing.T, dir string, env map[string]string) (string, Tools) {
	t.Helper()
	return disktest.BootDisk(t, dir, env), Tools{QEMUImg: "qemu-img", QEMUIO: "qemu-io"}
}

// diskEnvironment reads the GRUB environment of a disk from bootDisk.
func diskEnvironment(t *testing.T, diskPath string, tools Tools) map[string]string {
	t.Helper()
	work, done := scratch(t)
	defer done()
	ctx := context.Background()
	if _, err := bootView(ctx, diskPath, work, tools); err != nil {
		t.Fatal(err)
	}
	data, err := debugfs(ctx, work, "cat /grub/grubenv", false, envSize)
	if err != nil {
		t.Fatal(err)
	}
	env, err := parseEnvironment(data)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestRecover(t *testing.T) {
	// As RAUC leaves the environment after installing into platypus_1
	// from a booted platypus_0.
	installed := map[string]string{"ORDER": "platypus_1 platypus_0",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	with := func(env map[string]string, changes ...string) map[string]string {
		env = maps.Clone(env)
		for i := 0; i < len(changes); i += 2 {
			env[changes[i]] = changes[i+1]
		}
		return env
	}
	booted := with(installed, "platypus_1_BOOTED", "1")
	attempted := func(env map[string]string) map[string]string {
		return with(env, "platypus_1_TRY", "1", "platypus_1_BOOTED", "0")
	}
	for _, tc := range []struct {
		name     string
		previous map[string]string
		started  bool
		disk     map[string]string
		want     Recovery
		after    map[string]string
	}{
		// The new slot's trial fails, and the firmware falls back.
		{"a new slot's trial", installed, true, attempted(installed), TrialEnded, attempted(installed)},
		{"a new slot's attempt that never started", installed, false, attempted(installed), Undone, installed},
		{"an ordinary boot", booted, true, attempted(booted), Undone, booted},
		{"a boot the firmware marked", booted, true, booted, Untouched, booted},
		{"a new VM's first boot", initialEnvironment(), true, with(initialEnvironment(), "platypus_0_TRY", "1"), Undone, initialEnvironment()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			diskPath, tools := bootDisk(t, dir, tc.disk)
			rundir := filepath.Join(dir, "run")
			if err := os.Mkdir(rundir, 0o700); err != nil {
				t.Fatal(err)
			}
			slot, err := selectSlot(tc.previous)
			if err != nil {
				t.Fatal(err)
			}
			previous, err := encodeEnvironment(tc.previous)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&Selection{Slot: slot, previous: previous}).record(rundir, tc.started); err != nil {
				t.Fatal(err)
			}
			got, gotSlot, err := Recover(context.Background(), diskPath, rundir, tools)
			if err != nil || got != tc.want || gotSlot != slot {
				t.Fatalf("Recover = %v, %q, %v; want %v, %q", got, gotSlot, err, tc.want, slot)
			}
			if env := diskEnvironment(t, diskPath, tools); !maps.Equal(env, tc.after) {
				t.Errorf("the environment is %v, want %v", env, tc.after)
			}
			if _, err := os.Stat(filepath.Join(rundir, attemptFile)); !os.IsNotExist(err) {
				t.Errorf("the attempt record remains: %v", err)
			}
			// Settled: nothing more to do.
			if got, _, err := Recover(context.Background(), diskPath, rundir, tools); err != nil || got != Untouched {
				t.Errorf("Recover again = %v, %v", got, err)
			}
		})
	}
}

func TestLayoutFitsTheDisk(t *testing.T) {
	spec, _ := model.SpecFor(model.OM2200)
	end := int64(0)
	for _, p := range spec.Partitions {
		if p.Start < end || p.Sectors <= 0 {
			t.Fatalf("partition %s overlaps or is empty", p.Name)
		}
		end = p.Start + p.Sectors
	}
	if end > spec.DiskBytes/512-33 {
		t.Fatal("the partitions overlap the backup GPT")
	}
}

func TestSlotEntryKeepsTheSignedOptions(t *testing.T) {
	for _, sep := range []string{" ", "\t"} {
		bls := []byte("title BOOTNAME\nlinux BOOTNAME.bin\noptions" + sep + "root=x label=BOOTNAME\n")
		got := string(slotEntry(bls, "platypus_1"))
		want := "title platypus_1\nlinux platypus_1.bin\noptions" + sep + "root=x label=BOOTNAME\n"
		if got != want {
			t.Fatalf("got %q", got)
		}
	}
}

func TestOwnedByRoot(t *testing.T) {
	if err := tool.Require("mkfs.ext4", "debugfs"); err != nil {
		t.Skip(err)
	}
	work := t.TempDir()
	tree := filepath.Join(work, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "grub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "grub/grubenv"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sparseFile(filepath.Join(work, viewFile), 8<<20); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", "-q", "-F", "-d", tree, filepath.Join(work, viewFile)); err != nil {
		t.Fatal(err)
	}
	// Whoever runs the test, the files start out someone else's.
	for _, path := range []string{"/", "/grub", "/grub/grubenv"} {
		for _, field := range []string{"uid", "gid"} {
			if _, err := debugfs(ctx, work, "set_inode_field "+path+" "+field+" 4321", true, 0); err != nil {
				t.Fatal(err)
			}
		}
		if stat, err := debugfs(ctx, work, "stat "+path, false, 0); err != nil || !regexp.MustCompile(`User:\s+4321\s+Group:\s+4321\b`).Match(stat) {
			t.Fatalf("seeding %s: %s %v", path, stat, err)
		}
	}
	if err := ownedByRoot(ctx, work, "/", "/grub", "/grub/grubenv"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/", "/grub", "/grub/grubenv"} {
		stat, err := debugfs(ctx, work, "stat "+path, false, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`User:\s+0\s+Group:\s+0\b`).Match(stat) {
			t.Fatalf("%s is not root's:\n%s", path, stat)
		}
	}
}

func TestViewChanges(t *testing.T) {
	work := t.TempDir()
	path := filepath.Join(work, viewFile)
	data := bytes.Repeat([]byte{0}, 5*viewBlock)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	v := &view{work: work}
	if err := eachBlock(context.Background(), path, func(_ int, b []byte) error {
		v.sums = append(v.sums, sha256.Sum256(b))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if commands, err := v.changes(context.Background()); err != nil || len(commands) != 0 {
		t.Fatalf("unchanged: got %q, %v", commands, err)
	}
	// Blocks 1-2 and the last one change.
	data[viewBlock] = 1
	data[3*viewBlock-1] = 2
	data[5*viewBlock-1] = 3
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	commands, err := v.changes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	base := model.BootStart * 512
	want := []string{
		fmt.Sprintf("write -q -s run-0 %d %d", base+viewBlock, 2*viewBlock),
		fmt.Sprintf("write -q -s run-1 %d %d", base+4*viewBlock, viewBlock),
	}
	if !slices.Equal(commands, want) {
		t.Fatalf("got %q, want %q", commands, want)
	}
	run, err := os.ReadFile(filepath.Join(work, "run-0"))
	if err != nil || !bytes.Equal(run, data[viewBlock:3*viewBlock]) {
		t.Fatalf("run-0 holds the wrong data: %v", err)
	}
	// Late ranges, in changed blocks or not, are cut out and written last,
	// in their order, each after a flush.
	late := []int64{2*viewBlock + superblockSize, superblockSize, 3 * viewBlock}
	if commands, err = v.changes(context.Background(), late...); err != nil {
		t.Fatal(err)
	}
	want = []string{
		fmt.Sprintf("write -q -s run-0 %d %d", base+viewBlock, viewBlock+superblockSize),
		fmt.Sprintf("write -q -s run-2 %d %d", base+2*viewBlock+2*superblockSize, viewBlock-2*superblockSize),
		fmt.Sprintf("write -q -s run-3 %d %d", base+4*viewBlock, viewBlock),
		"flush",
		fmt.Sprintf("write -q -s run-1 %d %d", base+2*viewBlock+superblockSize, superblockSize),
	}
	if !slices.Equal(commands, want) {
		t.Fatalf("got %q, want %q", commands, want)
	}
}

func TestSelectionBooted(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(map[string]string)
		want bool
	}{
		"a new VM":                 {func(map[string]string) {}, false},
		"a slot that booted":       {func(env map[string]string) { env["platypus_1_BOOTED"] = "1" }, true},
		"a slot that failed":       {func(env map[string]string) { env["platypus_0_TRY"] = "1" }, false},
		"a booted slot marked bad": {func(env map[string]string) { env["platypus_0_BOOTED"], env["platypus_0_OK"] = "1", "0" }, true},
	} {
		env := initialEnvironment()
		c.edit(env)
		block, err := encodeEnvironment(env)
		if err != nil {
			t.Fatal(err)
		}
		if got := (&Selection{previous: block}).Booted(); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestCheckBacking(t *testing.T) {
	dir := t.TempDir()
	golden, tools := bootDisk(t, dir, initialEnvironment())
	spec := model.Spec{DiskBytes: (model.BootStart + model.BootSectors) * 512}
	ctx := context.Background()
	overlay := func(name, backing, format string) string {
		path := filepath.Join(dir, name)
		// Of the right size, whatever the backing file reads as.
		if _, err := tool.Run(ctx, nil, 0, "qemu-img", "create", "-q", "-f", "qcow2", "-b", backing, "-F", format, path, fmt.Sprint(spec.DiskBytes)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	clone := overlay("clone.qcow2", golden, "qcow2")
	for _, tc := range []struct {
		name, disk, backing string
		ok                  bool
	}{
		{"a standalone disk", golden, "", true},
		{"a clone", clone, golden, true},
		{"a clone taken for a standalone disk", clone, "", false},
		{"a standalone disk taken for a clone", golden, golden, false},
		{"a clone of another disk", clone, filepath.Join(dir, "other.qcow2"), false},
		{"a clone of a clone", overlay("chain.qcow2", clone, "qcow2"), clone, false},
		{"a clone of a raw disk", overlay("raw.qcow2", golden, "raw"), golden, false},
	} {
		if err := Check(ctx, tc.disk, spec, tools, tc.backing); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// A CM8100 disk can have either size, a new one's or one's from ogvm 0.4.0
// and older, and a clone has its golden image's.
func TestCheckSizes(t *testing.T) {
	if err := tool.Require("qemu-img"); err != nil {
		t.Skip(err)
	}
	cm, _ := model.SpecFor(model.CM8100)
	om, _ := model.SpecFor(model.OM2200)
	const legacy = 8 << 30
	dir := t.TempDir()
	ctx := context.Background()
	sizes := map[string]int64{}
	image := func(name string, size int64, backing string) string {
		path := filepath.Join(dir, name)
		args := []string{"create", "-q", "-f", "qcow2"}
		if backing != "" {
			args = append(args, "-b", backing, "-F", "qcow2")
		}
		if _, err := tool.Run(ctx, nil, 0, "qemu-img", append(args, path, fmt.Sprint(size))...); err != nil {
			t.Fatal(err)
		}
		sizes[path] = size
		return path
	}
	newDisk, oldDisk := image("new.qcow2", cm.DiskBytes, ""), image("old.qcow2", legacy, "")
	tools := Tools{QEMUImg: "qemu-img"}
	for _, tc := range []struct {
		name          string
		spec          model.Spec
		disk, backing string
		ok            bool
	}{
		{"a new disk", cm, newDisk, "", true},
		{"a disk from ogvm 0.4.0", cm, oldDisk, "", true},
		{"a clone of a new golden image", cm, image("new-clone.qcow2", cm.DiskBytes, newDisk), newDisk, true},
		{"a clone of an old golden image", cm, image("old-clone.qcow2", legacy, oldDisk), oldDisk, true},
		{"a larger clone of an old golden image", cm, image("larger.qcow2", cm.DiskBytes, oldDisk), oldDisk, false},
		{"a smaller clone of a new golden image", cm, image("smaller.qcow2", legacy, newDisk), newDisk, false},
		{"a sector more", cm, image("more.qcow2", cm.DiskBytes+512, ""), "", false},
		{"a sector less", cm, image("less.qcow2", legacy-512, ""), "", false},
		{"an OM2200 disk", om, image("om.qcow2", om.DiskBytes, ""), "", true},
		{"a CM8100 disk from ogvm 0.4.0 on an OM2200", om, oldDisk, "", false},
		{"an empty disk on an OM2200", om, image("empty.qcow2", 0, ""), "", false},
	} {
		if err := Check(ctx, tc.disk, tc.spec, tools, tc.backing); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
		if size, err := Size(tc.disk); err != nil || size != sizes[tc.disk] {
			t.Errorf("%s: Size = %d, %v", tc.name, size, err)
		}
	}
	raw := filepath.Join(dir, "raw")
	if _, err := Size(raw); err == nil {
		t.Error("Size read a missing disk")
	}
	if err := os.WriteFile(raw, make([]byte, 512), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Size(raw); err == nil {
		t.Error("Size read a raw disk")
	}
}

func TestUnwindAgain(t *testing.T) {
	attempted := maps.Clone(initialEnvironment())
	attempted["platypus_0_TRY"] = "1"
	for name, c := range map[string]struct {
		changes []string
		want    bool
	}{
		"a new VM's first boot":      {nil, true},
		"the firmware marked it bad": {[]string{"platypus_0_OK", "0"}, false},
		"the firmware changed ORDER": {[]string{"ORDER", "platypus_1 platypus_0"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := maps.Clone(attempted)
			for i := 0; i < len(c.changes); i += 2 {
				env[c.changes[i]] = c.changes[i+1]
			}
			dir := t.TempDir()
			diskPath, tools := bootDisk(t, dir, env)
			previous, err := encodeEnvironment(initialEnvironment())
			if err != nil {
				t.Fatal(err)
			}
			s := &Selection{Slot: "platypus_0", previous: previous}
			got, err := s.Unwind(context.Background(), diskPath, dir, tools)
			if err != nil || got != Undone || s.Again() != c.want {
				t.Fatalf("Unwind = %v, %v; Again = %v, want %v", got, err, s.Again(), c.want)
			}
		})
	}
}

func TestBootedSlot(t *testing.T) {
	installed := map[string]string{"ORDER": "platypus_1 platypus_0",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
	booted := maps.Clone(installed)
	booted["platypus_1_BOOTED"] = "1"
	trying := maps.Clone(booted)
	trying["platypus_1_TRY"] = "1"
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"booted", booted, "platypus_1"},
		{"a new VM", initialEnvironment(), ""},
		{"a new slot", installed, ""},
		{"an unsettled attempt", trying, ""},
	} {
		dir := t.TempDir()
		diskPath, tools := bootDisk(t, dir, tc.env)
		before := diskEnvironment(t, diskPath, tools)
		got, err := BootedSlot(context.Background(), diskPath, t.TempDir(), tools)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %q, %v", tc.name, got, err)
		}
		if after := diskEnvironment(t, diskPath, tools); !maps.Equal(before, after) {
			t.Errorf("%s: the environment changed", tc.name)
		}
	}
}
