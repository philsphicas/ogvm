package disk

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

// maxKernel bounds a kernel image: what fits on the boot partition.
const maxKernel = model.BootSectors * 512

const envSize = 1024

var envKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,47}$`)

func initialEnvironment() map[string]string {
	return map[string]string{"ORDER": "platypus_0 platypus_1",
		"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "0",
		"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}
}

// parseEnvironment parses a fixed-size GRUB environment block.
func parseEnvironment(data []byte) (map[string]string, error) {
	if len(data) != envSize || !bytes.HasPrefix(data, []byte("# GRUB Environment Block\n")) {
		return nil, errors.New("invalid GRUB environment block")
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || !envKey.MatchString(key) || strings.ContainsRune(value, 0) {
			return nil, errors.New("malformed GRUB environment entry")
		}
		if _, exists := env[key]; exists {
			return nil, errors.New("duplicate GRUB environment entry")
		}
		env[key] = value
	}
	order := strings.Fields(env["ORDER"])
	if len(order) < 1 || len(order) > 2 {
		return nil, errors.New("invalid GRUB slot order")
	}
	seen := map[string]bool{}
	for _, slot := range order {
		if !slices.Contains(Slots, slot) || seen[slot] {
			return nil, errors.New("unknown or duplicate boot slot")
		}
		seen[slot] = true
	}
	return env, nil
}

func encodeEnvironment(env map[string]string) ([]byte, error) {
	var b strings.Builder
	b.WriteString("# GRUB Environment Block\n")
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Fprintf(&b, "%s=%s\n", key, env[key])
	}
	if b.Len() > envSize {
		return nil, errors.New("GRUB environment exceeds its block")
	}
	b.WriteString(strings.Repeat("#", envSize-b.Len()))
	return []byte(b.String()), nil
}

// selectSlot picks the slot the firmware's GRUB configuration boots: the
// first in ORDER that booted last time, or that is good and not on trial.
func selectSlot(env map[string]string) (string, error) {
	for _, slot := range strings.Fields(env["ORDER"]) {
		if env[slot+"_BOOTED"] == "1" || (env[slot+"_OK"] == "1" && env[slot+"_TRY"] == "0") {
			return slot, nil
		}
	}
	return "", errors.New("no bootable slot")
}

// SlotState is a boot slot's state in the GRUB environment, as the
// firmware's RAUC and boot loader leave it.
type SlotState string

const (
	// SlotBooted: the slot booted and the firmware marked it so.
	SlotBooted SlotState = "booted"
	// SlotNew: the slot was installed and has not booted since.
	SlotNew SlotState = "new"
	// SlotFailed: the slot's last boot ended before the firmware marked
	// it booted.
	SlotFailed SlotState = "failed"
	// SlotBad: RAUC marked the slot bad, as while it installs into it.
	SlotBad SlotState = "bad"
)

// slotState is slot's state in env. A slot marked bad is reported so even
// with a stale BOOTED.
func slotState(env map[string]string, slot string) SlotState {
	switch {
	case env[slot+"_OK"] != "1":
		return SlotBad
	case env[slot+"_BOOTED"] == "1":
		return SlotBooted
	case env[slot+"_TRY"] != "0":
		return SlotFailed
	}
	return SlotNew
}

// Describe says what the state is, as a predicate: "the slot ...".
func (s SlotState) Describe() string {
	switch s {
	case SlotNew:
		return "has not booted since it was installed"
	case SlotFailed:
		return "did not finish its last boot"
	case SlotBad:
		return "is marked bad, as while an install into it is incomplete"
	}
	return "has booted"
}

// Slot is a boot slot as a boot found it.
type Slot struct {
	Name string
	// Version is the slot's firmware version, from its boot entry; empty
	// if the entry cannot be read.
	Version string
	State   SlotState
}

// String names the slot and its firmware, as in "platypus_1 (firmware
// 25.11.9)".
func (s Slot) String() string {
	version := s.Version
	if version == "" {
		version = "unknown"
	}
	return fmt.Sprintf("%s (firmware %s)", s.Name, version)
}

// bootNote says how the boot order led to booting slot: past the first slot
// in ORDER, saying why that one did not boot, or to a slot's first boot
// since it was installed. It is empty for an ordinary boot. slots holds
// every slot.
func bootNote(env map[string]string, slot string, slots map[string]Slot) string {
	if order := strings.Fields(env["ORDER"]); len(order) > 0 && order[0] != slot {
		first := slots[order[0]]
		return fmt.Sprintf("falling back: %s, first in the boot order, %s", first, first.State.Describe())
	}
	if slots[slot].State == SlotNew {
		return "a trial: the slot had not been marked booted since it was installed"
	}
	return ""
}

// printable replaces what is not printable in text from the guest's disk,
// such as a terminal's escape sequences, so it can be reported.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '?'
	}, strings.ToValidUTF8(text, "?"))
}

// viewFile is the copy of the boot partition in a work directory. The
// programs that read and write it run in the work directory and name their
// files relative to it, so no host path is ever parsed out of a command.
const viewFile = "boot.ext4"

// debugfs runs a debugfs request on the boot partition copy in work.
func debugfs(ctx context.Context, work, request string, write bool, limit int) ([]byte, error) {
	args := []string{}
	if write {
		args = append(args, "-w")
	}
	args = append(args, "-R", request, viewFile)
	return tool.RunIn(ctx, work, nil, limit, "debugfs", args...)
}

var (
	inodeRegular = regexp.MustCompile(`(?m)^Inode:\s+[0-9]+\s+Type:\s+regular\s+Mode:`)
	inodeSize    = regexp.MustCompile(`(?m)^User:[^\r\n]*\bSize:\s*([0-9]+)\s*$`)
)

// dumpFile copies the regular file source, of at most limit bytes, from the
// boot partition copy in work to work/name.
func dumpFile(ctx context.Context, work, source, name string, limit int64) error {
	stat, err := debugfs(ctx, work, "stat "+source, false, bundle.MaxMetadata)
	if err != nil {
		return err
	}
	sizes := inodeSize.FindAllSubmatch(stat, -1)
	if len(inodeRegular.FindAll(stat, -1)) != 1 || len(sizes) != 1 {
		return fmt.Errorf("boot file %s is not a regular file", source)
	}
	size, err := strconv.ParseInt(string(sizes[0][1]), 10, 64)
	if err != nil || size <= 0 || size > limit {
		return fmt.Errorf("boot file %s is too large", source)
	}
	if _, err := debugfs(ctx, work, "dump "+source+" "+name, false, 0); err != nil {
		return err
	}
	file, err := fsutil.OpenRegular(filepath.Join(work, name), limit)
	if err != nil {
		return err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || info.Size() != size {
		return fmt.Errorf("boot file %s changed size while being copied", source)
	}
	return nil
}

// view is a copy of the disk's boot partition, work/boot.ext4, and once
// read with environment, its GRUB environment as read (raw) and parsed
// (env).
type view struct {
	work string
	raw  []byte
	env  map[string]string
	// sums are the SHA-256s of the partition's blocks as read from the
	// disk: only blocks that changed since are written back. next are the
	// copy's, as changes last saw it: the disk's once that is written.
	sums, next [][sha256.Size]byte
}

// viewBlock is the unit in which a view is compared and written back.
const viewBlock = 4096

// openView makes a view of the disk's boot partition in a new directory in
// dir, which close removes.
func openView(ctx context.Context, diskPath, dir string, tools Tools) (*view, error) {
	work, err := os.MkdirTemp(dir, "boot-")
	if err != nil {
		return nil, err
	}
	v, err := bootView(ctx, diskPath, work, tools)
	if err != nil {
		_ = os.RemoveAll(work)
		return nil, err
	}
	return v, nil
}

// environment reads the view's GRUB environment.
func (v *view) environment(ctx context.Context) error {
	raw, err := debugfs(ctx, v.work, "cat /grub/grubenv", false, envSize)
	if err != nil {
		return err
	}
	if v.env, err = parseEnvironment(raw); err != nil {
		return err
	}
	v.raw = raw
	return nil
}

// close removes the view's work directory.
func (v *view) close() { _ = os.RemoveAll(v.work) }

// bootView copies the disk's boot partition to work/boot.ext4 and recovers
// its journal: after a guest crash or a forced stop, committed changes to
// the boot entries or GRUB environment may be only in the journal.
func bootView(ctx context.Context, diskPath, work string, tools Tools) (*view, error) {
	copied := filepath.Join(work, viewFile)
	// qemu-img dd's count is the end of the input, skipped blocks included.
	if _, err := tool.Run(ctx, nil, 0, tools.QEMUImg, "dd", "-f", "qcow2", "-O", "raw", "bs=1048576",
		fmt.Sprintf("skip=%d", model.BootStart/2048), fmt.Sprintf("count=%d", (model.BootStart+model.BootSectors)/2048),
		"if="+diskPath, "of="+copied); err != nil {
		return nil, err
	}
	info, err := os.Stat(copied)
	if err != nil {
		return nil, err
	}
	if info.Size() != model.BootSectors*512 {
		return nil, errors.New("the boot partition has an unexpected size")
	}
	v := &view{work: work}
	if err := eachBlock(ctx, copied, func(_ int, data []byte) error {
		v.sums = append(v.sums, blockSum(data))
		return nil
	}); err != nil {
		return nil, err
	}
	// e2fsck -p replays the journal and fixes what is safe to fix. It
	// cannot open a file system whose superblock is damaged, as when a torn
	// write broke its checksum, which would stop every start: the copy is
	// then checked the same way from a backup superblock, at the first
	// block of the second group for each block size, which it also writes
	// back as the primary. Only a write of the environment writes the
	// repairs back.
	// These are where e2fsck itself looks for a backup, given none.
	unopened := func(err error) bool {
		return err != nil && !repaired(err) && strings.Contains(err.Error(), "while trying to open")
	}
	_, err = tool.RunIn(ctx, work, nil, 0, "e2fsck", "-f", "-p", viewFile)
	if primary := err; unopened(err) {
		for _, backup := range [][2]string{{"32768", "4096"}, {"8193", "1024"}, {"16384", "2048"}} {
			if _, err = tool.RunIn(ctx, work, nil, 0, "e2fsck", "-f", "-p", "-b", backup[0], "-B", backup[1], viewFile); !unopened(err) {
				break
			}
		}
		if unopened(err) {
			// No backup either: the primary's error says why.
			err = primary
		}
	}
	if err != nil && !repaired(err) {
		return nil, fmt.Errorf("the boot partition is damaged: %w", err)
	}
	return v, nil
}

// repaired reports whether e2fsck's err is its exit status 1, it corrected
// the file system, or 2, it did and a mounted system would need a reboot:
// both leave a usable copy.
func repaired(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && (exit.ExitCode() == 1 || exit.ExitCode() == 2)
}

// eachBlock calls f with each viewBlock-sized block of the file at path,
// until ctx ends.
func eachBlock(ctx context.Context, path string, f func(n int, data []byte) error) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 1<<20)
	data := make([]byte, viewBlock)
	for n := 0; ; n++ {
		if n%256 == 0 && ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := io.ReadFull(reader, data); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if err := f(n, data); err != nil {
			return err
		}
	}
}

// blockSum is the SHA-256 of data, a block of a view. A boot sums the whole
// boot partition three times, and most of it is empty: the sum of an empty
// block is known.
func blockSum(data []byte) [sha256.Size]byte {
	if bytes.Equal(data, emptyBlock) {
		return emptySum
	}
	return sha256.Sum256(data)
}

var (
	emptyBlock = make([]byte, viewBlock)
	emptySum   = sha256.Sum256(emptyBlock)
)

// superblockSize is the size of an ext4 superblock, and of a journal's.
const superblockSize = 1024

// changes writes each run of blocks of the view that differ from the disk
// to a file in work and returns the qemu-io write commands for them. The
// superblockSize bytes at each of late's offsets, in the view, are cut out
// of them, to be written after the rest, in late's order, each after a
// flush of what came before.
func (v *view) changes(ctx context.Context, late ...int64) ([]string, error) {
	var commands []string
	deferred := make([]string, len(late))
	var run []byte
	// at is the run's offset in the view.
	var at int64
	files := 0
	write := func(offset int64, data []byte) (string, error) {
		name := fmt.Sprintf("run-%d", files)
		files++
		if err := os.WriteFile(filepath.Join(v.work, name), data, 0o600); err != nil {
			return "", err
		}
		return fmt.Sprintf("write -q -s %s %d %d", name, model.BootStart*512+offset, len(data)), nil
	}
	flush := func() error {
		if len(run) == 0 {
			return nil
		}
		command, err := write(at, run)
		if err != nil {
			return err
		}
		commands, run = append(commands, command), nil
		return nil
	}
	order := make([]int, len(late))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(late[a], late[b]) })
	n := 0
	v.next = v.next[:0]
	err := eachBlock(ctx, filepath.Join(v.work, viewFile), func(i int, data []byte) error {
		n++
		sum := blockSum(data)
		v.next = append(v.next, sum)
		if i < len(v.sums) && sum == v.sums[i] {
			return flush()
		}
		start := int64(i) * viewBlock
		if len(run) == 0 {
			at = start
		}
		from := 0
		for _, j := range order {
			k := int(late[j] - start)
			if k < from || k+superblockSize > viewBlock {
				continue
			}
			run = append(run, data[from:k]...)
			if err := flush(); err != nil {
				return err
			}
			command, err := write(late[j], data[k:k+superblockSize])
			if err != nil {
				return err
			}
			deferred[j], from, at = command, k+superblockSize, late[j]+superblockSize
		}
		run = append(run, data[from:]...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if n != len(v.sums) {
		return nil, errors.New("the boot partition copy changed size")
	}
	if err := flush(); err != nil {
		return nil, err
	}
	for _, command := range deferred {
		if command != "" {
			commands = append(commands, "flush", command)
		}
	}
	return commands, nil
}

// superblocks are the offsets, in the view, of the journal's superblock,
// if it has one, and of the primary superblock: what says that a journal
// is to be replayed. Written last, a write cut short at any point leaves
// the replay to do again, its blocks not lost.
func (v *view) superblocks(ctx context.Context) ([]int64, error) {
	stats, err := debugfs(ctx, v.work, "stats", false, 0)
	if err != nil {
		return nil, err
	}
	size, journal := 0, false
	for _, line := range strings.Split(string(stats), "\n") {
		if after, ok := strings.CutPrefix(line, "Block size:"); ok {
			size, _ = strconv.Atoi(strings.TrimSpace(after))
		}
		if after, ok := strings.CutPrefix(line, "Journal inode:"); ok && strings.TrimSpace(after) == "8" {
			journal = true
		}
	}
	if size < superblockSize {
		return nil, errors.New("the boot partition's block size is unknown")
	}
	if !journal {
		return []int64{superblockSize}, nil
	}
	out, err := debugfs(ctx, v.work, "bmap <8> 0", false, 0)
	if err != nil {
		return nil, err
	}
	block, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || block <= 0 {
		return nil, fmt.Errorf("the journal's first block: %q", out)
	}
	return []int64{block * int64(size), superblockSize}, nil
}

// Selection is a boot slot, chosen and checked.
type Selection struct {
	Slot string
	// Kernel is the checked kernel, copied out of the disk.
	Kernel string
	// Options is the kernel command line.
	Options string
	// Version is the slot's firmware version, from its boot entry; empty
	// for a slot marked bad.
	Version string
	// Note says how the boot order led to this slot, if not as usual: a
	// fall back past a slot that did not boot, or a new slot's first boot.
	Note string
	// New: the slot has not booted since it was installed.
	New bool
	// FallbackToNew: the slot picked in a fall back has not booted
	// since it was installed.
	FallbackToNew bool
	// Other is the other slot, as this boot found it.
	Other Slot
	// The GRUB environment before and as written by Prepare.
	previous, prepared []byte
	// again: Unwind left the boot order picking Slot again.
	again bool
}

// Again reports whether Unwind undid the attempt and left the boot order
// picking the same slot: not if, during the attempt, the firmware marked
// the slot bad or changed the boot order.
func (s *Selection) Again() bool { return s.again }

// Booted reports whether, before this attempt, a slot was marked booted,
// even one since marked bad.
func (s *Selection) Booted() bool {
	env, err := parseEnvironment(s.previous)
	if err != nil {
		return false
	}
	for _, slot := range Slots {
		if env[slot+"_BOOTED"] == "1" {
			return true
		}
	}
	return false
}

// attemptFile records the boot attempt in the runtime directory from before
// Prepare changes the GRUB environment until the attempt is settled, so a
// runner that dies meanwhile can be recovered from (Recover).
const attemptFile = "attempt.json"

type attempt struct {
	Slot     string `json:"slot"`
	Previous []byte `json:"previous"`
	// Started: the guest may have run.
	Started bool `json:"started"`
}

func (s *Selection) record(rundir string, started bool) error {
	return fsutil.WriteJSON(filepath.Join(rundir, attemptFile), attempt{s.Slot, s.previous, started}, 0o600)
}

// Started records that the guest may run from now on.
func (s *Selection) Started(rundir string) error { return s.record(rundir, true) }

// NotStarted takes back Started, for a guest that never ran.
func (s *Selection) NotStarted(rundir string) error { return s.record(rundir, false) }

// Settled records that the attempt needs no more undoing.
func Settled(rundir string) error {
	err := os.Remove(filepath.Join(rundir, attemptFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// A record that came back after a crash would undo a settled attempt;
	// this also makes an earlier removal whose sync failed durable.
	return fsutil.SyncDir(rundir)
}

// Recovery is what Recover did.
type Recovery int

const (
	// Untouched: there was no attempt to undo, or the firmware had marked
	// its slot booted.
	Untouched Recovery = iota
	// Undone: the attempt was undone.
	Undone
	// TrialEnded: the attempt was a slot's trial, which is left to fail.
	TrialEnded
)

// Recover settles an attempt that a runner which died left behind: one
// whose guest never started is undone; one whose guest may have run is
// unwound as a host stop (see Unwind). It also returns the attempt's slot.
func Recover(ctx context.Context, diskPath, rundir string, tools Tools) (Recovery, string, error) {
	data, err := fsutil.ReadRegular(filepath.Join(rundir, attemptFile), 64*1024)
	if errors.Is(err, os.ErrNotExist) {
		// Settled may have removed it without making that durable.
		return Untouched, "", Settled(rundir)
	}
	if err != nil {
		return 0, "", err
	}
	var a attempt
	if err := json.Unmarshal(data, &a); err != nil {
		return 0, "", err
	}
	if _, err := parseEnvironment(a.Previous); err != nil || !slices.Contains(Slots, a.Slot) {
		return 0, "", fmt.Errorf("invalid boot attempt record %s", attemptFile)
	}
	s := &Selection{Slot: a.Slot, previous: a.Previous}
	result := Undone
	if a.Started {
		result, err = s.Unwind(ctx, diskPath, rundir, tools)
	} else {
		err = s.Restore(ctx, diskPath, rundir, tools)
	}
	if err != nil {
		return 0, "", err
	}
	return result, a.Slot, Settled(rundir)
}

// Prepare does what the firmware's boot loader does before a boot: it picks
// the slot, checks its kernel and command line against cert, copies the
// kernel to rundir/kernel.bin and records the attempt in the GRUB
// environment (slot_TRY=1, slot_BOOTED=0), which the firmware clears once it
// has booted. console is the kernel's console= argument. Cancelling ctx
// cuts the work short, except the write to the disk.
func Prepare(ctx context.Context, diskPath, rundir string, cert *x509.Certificate, console string, tools Tools) (*Selection, error) {
	v, err := openView(ctx, diskPath, rundir, tools)
	if err != nil {
		return nil, err
	}
	defer v.close()
	if err := v.environment(ctx); err != nil {
		return nil, err
	}
	work, current, env := v.work, v.raw, v.env
	slot, err := selectSlot(env)
	if err != nil {
		return nil, err
	}
	entry, err := debugfs(ctx, work, "cat /loader/entries/"+slot+".conf", false, bundle.MaxBLS)
	if err != nil {
		return nil, err
	}
	fields, err := bundle.ParseBLS(entry, slot)
	if err != nil {
		return nil, err
	}
	// A slot marked bad gets no version: an install into it may not have
	// replaced its entry yet.
	slots := map[string]Slot{}
	for _, name := range Slots {
		state, version := slotState(env, name), ""
		switch {
		case state == SlotBad:
		case name == slot:
			version = fields["version"]
		default:
			// Only reported: an unreadable entry is not an error.
			if entry, err := debugfs(ctx, work, "cat /loader/entries/"+name+".conf", false, bundle.MaxBLS); err == nil {
				if other, err := bundle.ParseBLS(entry, name); err == nil {
					version = other["version"]
				}
			}
		}
		slots[name] = Slot{Name: name, Version: printable(version), State: state}
	}
	for _, suffix := range []string{".bin", ".bin.sig", ".bin.cmdline.sig"} {
		limit := int64(16384)
		if suffix == ".bin" {
			limit = maxKernel
		}
		if err := dumpFile(ctx, work, "/"+slot+suffix, slot+suffix, limit); err != nil {
			return nil, err
		}
	}
	if err := bundle.VerifyFile(cert, filepath.Join(work, slot+".bin"), filepath.Join(work, slot+".bin.sig")); err != nil {
		return nil, err
	}
	signature, err := fsutil.ReadRegular(filepath.Join(work, slot+".bin.cmdline.sig"), 16384)
	if err != nil {
		return nil, err
	}
	if err := bundle.VerifySignature(cert, []byte(fields["options"]), signature); err != nil {
		return nil, fmt.Errorf("%s kernel command line: %w", slot, err)
	}
	kernel := filepath.Join(rundir, "kernel.bin")
	if err := os.Remove(kernel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.Rename(filepath.Join(work, slot+".bin"), kernel); err != nil {
		return nil, err
	}
	// A slot selected without a BOOTED mark must be good and untried.
	// Require an explicit zero: a missing mark tells us nothing.
	fallbackToNew := strings.Fields(env["ORDER"])[0] != slot && env[slot+"_BOOTED"] == "0"
	env[slot+"_TRY"], env[slot+"_BOOTED"] = "1", "0"
	block, err := encodeEnvironment(env)
	if err != nil {
		return nil, err
	}
	sel := &Selection{
		Slot: slot, Kernel: kernel, Version: slots[slot].Version, previous: current, prepared: block,
		Options: fields["options"] + " rauc.slot=" + slot + " console=" + console,
		Note:    bootNote(env, slot, slots), New: slots[slot].State == SlotNew, FallbackToNew: fallbackToNew,
	}
	for _, name := range Slots {
		if name != slot {
			sel.Other = slots[name]
		}
	}
	if err := sel.record(rundir, false); err != nil {
		return nil, err
	}
	if err := writeEnvironment(ctx, diskPath, v, block, tools); err != nil {
		return nil, err
	}
	return sel, nil
}

// writeEnvironment replaces the GRUB environment in the boot partition copy
// v and writes the blocks that changed back to the disk.
func writeEnvironment(ctx context.Context, diskPath string, v *view, block []byte, tools Tools) error {
	work := v.work
	// GRUB never sees an invalid environment.
	if _, err := parseEnvironment(block); err != nil {
		return err
	}
	// What bootView replayed or repaired is written first, on its own: a
	// write of the edit cut short then leaves no journal to replay over it.
	if err := v.write(ctx, diskPath, tools); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(work, "grubenv"), block, 0o600); err != nil {
		return err
	}
	if _, err := debugfs(ctx, work, "rm /grub/grubenv", true, 0); err != nil {
		return err
	}
	if _, err := debugfs(ctx, work, "write grubenv /grub/grubenv", true, 0); err != nil {
		return err
	}
	if err := ownedByRoot(ctx, work, "/grub/grubenv"); err != nil {
		return err
	}
	check, err := debugfs(ctx, work, "cat /grub/grubenv", false, envSize)
	if err != nil {
		return err
	}
	if !bytes.Equal(check, block) {
		return errors.New("failed to record the boot attempt")
	}
	if _, err := tool.RunIn(ctx, work, nil, 0, "e2fsck", "-f", "-n", viewFile); err != nil {
		return err
	}
	return v.write(ctx, diskPath, tools)
}

// write writes the copy's changes to the disk, in the order changes gives
// and with the superblocks last, after which the copy is the disk's.
func (v *view) write(ctx context.Context, diskPath string, tools Tools) error {
	// qemu-io runs in work: name the disk and the program absolutely.
	diskPath, err := filepath.Abs(diskPath)
	if err != nil {
		return err
	}
	qemuIO := tools.QEMUIO
	if strings.ContainsRune(qemuIO, filepath.Separator) {
		if qemuIO, err = filepath.Abs(qemuIO); err != nil {
			return err
		}
	}
	late, err := v.superblocks(ctx)
	if err != nil {
		return err
	}
	commands, err := v.changes(ctx, late...)
	if err != nil || len(commands) == 0 {
		return err
	}
	// Everything before the write works on the copy in work; once started,
	// the write is never cut short. Each phase, up to a flush, is one
	// qemu-io, which goes on to its next command after a failed one: a
	// phase starts only once the one before it is done.
	if err := ctx.Err(); err != nil {
		return err
	}
	var phase []string
	for _, c := range append(commands, "flush") {
		if c != "flush" {
			phase = append(phase, "-c", c)
			continue
		}
		if len(phase) == 0 {
			continue
		}
		args := append(append([]string{"-f", "qcow2"}, phase...), "-c", "flush", diskPath)
		if _, err := tool.RunIn(context.WithoutCancel(ctx), v.work, nil, 0, qemuIO, args...); err != nil {
			return err
		}
		phase = nil
	}
	v.sums = slices.Clone(v.next)
	return nil
}

// Restore undoes the boot attempt that Prepare recorded, for a guest that
// never ran.
func (s *Selection) Restore(ctx context.Context, diskPath, rundir string, tools Tools) error {
	v, err := openView(ctx, diskPath, rundir, tools)
	if err != nil {
		return err
	}
	defer v.close()
	return writeEnvironment(ctx, diskPath, v, s.previous, tools)
}

// UndoEarlyRestart is for a quiet guest restart before any disk write.
// Keep the only slot that has booted, but only with the original firmware
// in both slots and the original order and marks except for that one boot.
// Unlike Unwind, do nothing if the guest changed even one other entry.
// version is the VM's original firmware version, required by vm.json.
// On any error keep the attempt record for Recover.
func (s *Selection) UndoEarlyRestart(ctx context.Context, diskPath, rundir, version string, tools Tools) (Recovery, error) {
	if s.Version != version || s.Other.Version != version {
		return Untouched, nil
	}
	previous, err := parseEnvironment(s.previous)
	if err != nil {
		return Untouched, err
	}
	want := initialEnvironment()
	want[Slots[0]+"_BOOTED"] = "1"
	if !maps.Equal(previous, want) {
		return Untouched, nil
	}
	v, err := openView(ctx, diskPath, rundir, tools)
	if err != nil {
		return Untouched, err
	}
	defer v.close()
	if err := v.environment(ctx); err != nil {
		return Untouched, err
	}
	if !bytes.Equal(v.raw, s.prepared) {
		return Untouched, nil
	}
	return Undone, writeEnvironment(ctx, diskPath, v, s.previous, tools)
}

// Unwind undoes the boot attempt that Prepare recorded if the guest ran but
// was stopped by the host before the firmware marked the slot booted: a
// stopped lab VM should not make the next boot fall back to the other slot.
// It changes only the slot's TRY and BOOTED entries, and only while they are
// still as Prepare set them.
//
// The exception is a newly installed slot's first boot, its trial, when the
// boot order then falls back to a slot that has booted: that boot is left
// to fail, as a power cut would leave it on hardware. The trial migrates the
// configuration from the old slot, and booting the new slot again would run
// the rest of the migration on what the stopped boot left, which the
// firmware does not expect: it has lost settings such as the firewall's
// services that way.
func (s *Selection) Unwind(ctx context.Context, diskPath, rundir string, tools Tools) (Recovery, error) {
	previous, err := parseEnvironment(s.previous)
	if err != nil {
		return 0, err
	}
	v, err := openView(ctx, diskPath, rundir, tools)
	if err != nil {
		return 0, err
	}
	defer v.close()
	if err := v.environment(ctx); err != nil {
		return 0, err
	}
	env := v.env
	try, booted := s.Slot+"_TRY", s.Slot+"_BOOTED"
	if env[try] != "1" || env[booted] != "0" {
		return Untouched, nil
	}
	if trial(previous, env, s.Slot) {
		return TrialEnded, nil
	}
	env[try], env[booted] = previous[try], previous[booted]
	block, err := encodeEnvironment(env)
	if err != nil {
		return 0, err
	}
	if err := writeEnvironment(ctx, diskPath, v, block, tools); err != nil {
		return Undone, err
	}
	next, err := selectSlot(env)
	s.again = err == nil && next == s.Slot
	return Undone, nil
}

// trial reports whether booting slot, with the GRUB environment previous
// before the attempt, was a newly installed slot's trial that the firmware
// falls back from: whether, with the environment env the attempt left
// (slot on trial and not booted), the boot order picks another slot, one
// that has booted and is not marked bad.
func trial(previous, env map[string]string, slot string) bool {
	if previous[slot+"_BOOTED"] == "1" {
		return false
	}
	next, err := selectSlot(env)
	return err == nil && next != slot && slotState(env, next) == SlotBooted
}

// MarkedGood reports whether the firmware marked the slot as booted.
func MarkedGood(ctx context.Context, diskPath, rundir, slot string, tools Tools) (bool, error) {
	v, err := openView(ctx, diskPath, rundir, tools)
	if err != nil {
		return false, err
	}
	defer v.close()
	if err := v.environment(ctx); err != nil {
		return false, err
	}
	return v.env[slot+"_BOOTED"] == "1" && v.env[slot+"_TRY"] == "0", nil
}

// Check makes sure the disk is the VM's qcow2 image, of one of spec's
// sizes: a standalone one, or, for a clone (backing is the absolute path of
// its golden image's disk), an overlay on exactly that image, itself
// standalone and of the overlay's size.
func Check(ctx context.Context, diskPath string, spec model.Spec, tools Tools, backing string) error {
	out, err := tool.Run(ctx, nil, 0, tools.QEMUImg, "info", "--output=json", diskPath)
	if err != nil {
		return err
	}
	var info struct {
		Format        string `json:"format"`
		Size          int64  `json:"virtual-size"`
		Backing       string `json:"backing-filename"`
		BackingFormat string `json:"backing-filename-format"`
		Encrypted     bool   `json:"encrypted"`
		Specific      struct {
			Data struct {
				DataFile string `json:"data-file"`
			} `json:"data"`
		} `json:"format-specific"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return err
	}
	sizes := fmt.Sprint(spec.DiskBytes)
	if spec.LegacyDiskBytes != 0 {
		sizes += fmt.Sprintf(" or %d", spec.LegacyDiskBytes)
	}
	if info.Format != "qcow2" || !spec.DiskSize(info.Size) || info.Encrypted || info.Specific.Data.DataFile != "" {
		return fmt.Errorf("%s is not the VM's qcow2 disk of %s bytes", diskPath, sizes)
	}
	if backing == "" {
		if info.Backing != "" {
			return fmt.Errorf("%s is not the VM's standalone qcow2 disk: it has the backing file %s", diskPath, info.Backing)
		}
		return nil
	}
	if info.Backing != backing || info.BackingFormat != "qcow2" {
		return fmt.Errorf("%s is not an overlay on the golden image's disk %s (its backing file is %q, format %q)", diskPath, backing, info.Backing, info.BackingFormat)
	}
	// Whichever size the golden image has, its clones have it too.
	spec.DiskBytes, spec.LegacyDiskBytes = info.Size, 0
	return Check(ctx, backing, spec, tools, "")
}

// Size returns the virtual size of the qcow2 disk at diskPath, from its
// header, without QEMU's tools.
func Size(diskPath string) (int64, error) {
	file, err := fsutil.Open(diskPath, math.MaxInt64)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	var header struct {
		Magic [4]byte
		_     [20]byte // version, backing file and cluster size
		Size  uint64
	}
	if err := binary.Read(file, binary.BigEndian, &header); err != nil || header.Magic != [4]byte{'Q', 'F', 'I', 0xfb} || header.Size > math.MaxInt64 {
		return 0, fmt.Errorf("%s is not a qcow2 disk", diskPath)
	}
	return int64(header.Size), nil
}

// BootedSlot returns the slot that the boot order of the disk at diskPath
// picks, which the firmware must have marked booted. It only reads the
// disk, working in a new directory in work.
func BootedSlot(ctx context.Context, diskPath, work string, tools Tools) (string, error) {
	v, err := openView(ctx, diskPath, work, tools)
	if err != nil {
		return "", err
	}
	defer v.close()
	if err := v.environment(ctx); err != nil {
		return "", err
	}
	env := v.env
	slot, err := selectSlot(env)
	if err != nil {
		return "", err
	}
	if slotState(env, slot) != SlotBooted || env[slot+"_TRY"] != "0" {
		return "", fmt.Errorf("the firmware has not marked %s, which its boot order picks, booted", slot)
	}
	return slot, nil
}
