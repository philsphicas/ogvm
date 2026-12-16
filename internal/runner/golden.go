package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// goldenPowerOff and goldenPowerOffEmulated bound the wait for a golden
// image being made to power off, under KVM and emulated.
var (
	goldenPowerOff         = 3 * time.Minute
	goldenPowerOffEmulated = 15 * time.Minute
	// goldenPress is how often the power button is pressed again
	// meanwhile.
	goldenPress = 20 * time.Second
)

// maxGoldenFile bounds a golden image's disk and TPM state, which are far
// smaller.
const maxGoldenFile = 1 << 40

// finishGolden makes the golden image m, which powered off at its first
// login prompt as asked, from the boot of slot: it checks that the
// firmware marked the slot booted, then records the SHA256s of the disk and
// TPM state, which are durable, and that the golden image is made.
func (r *runner) finishGolden(ctx context.Context, m *machine, slot string) error {
	good, err := disk.MarkedGood(ctx, m.disk, m.rundir, slot, m.tools)
	if err != nil {
		return fmt.Errorf("making the golden image: %w", err)
	}
	if !good {
		return fmt.Errorf("making the golden image: the firmware did not mark %s booted before powering off: remove %s and make it again", slot, r.dir)
	}
	tpm := filepath.Join(r.dir, vmdir.TPMDir, vmdir.TPMStateFile)
	var sums []string
	for _, path := range []string{m.disk, tpm} {
		if err := fsutil.SyncFile(path); err != nil {
			return fmt.Errorf("making the golden image: %w", err)
		}
		sum, _, err := fsutil.HashRegular(path, maxGoldenFile)
		if err != nil {
			return fmt.Errorf("making the golden image: %w", err)
		}
		sums = append(sums, sum)
	}
	if err := fsutil.SyncDir(filepath.Join(r.dir, vmdir.TPMDir)); err != nil {
		return fmt.Errorf("making the golden image: %w", err)
	}
	// Hashing ignores a stop, which must not make the golden image.
	if ctx.Err() != nil {
		return fmt.Errorf("stopped before the golden image was made: remove %s and make it again", r.dir)
	}
	next := *m.vm
	// Its slot booted, and it never boots again to record that itself.
	next.NeverBooted = false
	next.Golden = &vmdir.Golden{State: vmdir.GoldenMade, Made: time.Now().UTC(), DiskSHA256: sums[0], TPMSHA256: sums[1]}
	if err := next.Save(r.dir); err != nil {
		return errors.Join(errors.New("making the golden image"), err)
	}
	*m.vm = next
	r.logf("made the golden image %s (%s, firmware %s): it never runs again; clone it", r.dir, m.vm.Model, m.vm.Firmware.Version)
	return nil
}
