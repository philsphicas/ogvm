package disk

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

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
}
