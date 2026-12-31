package runner

import (
	"encoding/json"
	"fmt"
	"syscall"
	"time"
)

// When a write to the VM's disk fails because the disk that holds it is
// full, QEMU pauses the guest (its default for the disk, werror=enospc)
// and keeps the write. Every spaceCheck, ogvm checks for resumeSpace free
// there, and then lets the guest go on, at most once every contAgain:
// QEMU repeats the writes that failed. ogvm's QEMU finishes them before
// the guest runs again, so that a guest whose clock went on during the
// pause, as it can on an old host (see resumed), has no time to give up on
// them. If they fail again, QEMU pauses the guest again before it runs.
const resumeSpace = 1 << 30

// contAgain is the shortest time between two attempts to let a paused
// guest go on. Tests shorten it.
var contAgain = time.Minute

// resumed is the log line for the end of a pause of d, of a VM in dir. Under
// TCG, as on the CM8100, the guest's clock stands still while QEMU has paused
// it. Under KVM, so does QEMU's HPET, by which an OM2200's kernel may tell the
// time. If it uses the CPU's TSC, its clock stands still too, because ogvm's
// QEMU moves the TSC back; with Linux before 5.16 on the host, it goes on.
func resumed(dir string, kvm bool, d time.Duration) string {
	line := fmt.Sprintf("there is space again on the disk that holds %s: the Opengear goes on, after a pause of %s. Its clock ", dir, d.Round(time.Second))
	if kvm {
		return line + "may have stood still meanwhile; then it is behind until NTP corrects it or the container is restarted"
	}
	return line + "stood still meanwhile, so it is behind until NTP corrects it or the container is restarted"
}

// spaceCheck is how often ogvm checks the space of a paused guest's disk.
// Tests shorten it.
var spaceCheck = 5 * time.Second

// freeSpace returns the space free to non-root users, such as QEMU, on the
// filesystem that holds path. Tests replace it.
var freeSpace = func(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// pausedForSpace asks QEMU whether it has paused the guest because a write
// to its disk failed, the disk that holds it being full.
func pausedForSpace(call func(string, any) (json.RawMessage, error)) (bool, error) {
	result, err := call("query-status", nil)
	if err != nil {
		return false, err
	}
	var status struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(result, &status); err != nil {
		return false, fmt.Errorf("QMP query-status: %w", err)
	}
	return status.Status == "io-error", nil
}

// pauses are a boot's pauses for space. The boot's deadlines wait for the
// guest, which does not run meanwhile, so each pause postpones them.
type pauses struct {
	// since is when the current pause began, or zero.
	since time.Time
	// unsure is set while ogvm cannot tell whether QEMU has paused the
	// guest or let it go on, because QEMU did not answer. What waits for
	// the guest is held meanwhile too, but the pause neither begins nor
	// ends.
	unsure bool
	// total is how long the ended pauses took.
	total time.Duration
	// ends are when the deadlines from after end.
	ends map[<-chan time.Time]time.Time
}

// hold is c, or nil, which never delivers, while the guest is paused or
// may be: what c tells waits until the guest runs.
func hold[T any](p *pauses, c <-chan T) <-chan T {
	if p.active() || p.unsure {
		return nil
	}
	return c
}

// after is time.After, for a deadline that pauses postpone.
func (p *pauses) after(d time.Duration) <-chan time.Time {
	if p.ends == nil {
		p.ends = map[<-chan time.Time]time.Time{}
	}
	c := time.After(d)
	p.ends[c] = time.Now().Add(d)
	return c
}

// active reports whether the guest is paused.
func (p *pauses) active() bool {
	return !p.since.IsZero()
}

// begin begins a pause at at, when QEMU reported it.
func (p *pauses) begin(at time.Time) {
	p.since = at
}

// end ends the pause at at, when QEMU reported that the guest goes on,
// and returns how long it took.
func (p *pauses) end(at time.Time) time.Duration {
	d := max(at.Sub(p.since), 0)
	p.since, p.total = time.Time{}, p.total+d
	return d
}

// postpone returns the deadline c from after, but d later; any other
// channel, such as nil, as it is.
func (p *pauses) postpone(c <-chan time.Time, d time.Duration) <-chan time.Time {
	end, ok := p.ends[c]
	if !ok {
		return c
	}
	delete(p.ends, c)
	return p.after(time.Until(end.Add(d)))
}

// ran is how long the guest ran between began and ended, without its pauses.
func (p *pauses) ran(began, ended time.Time) time.Duration {
	d := ended.Sub(began) - p.total
	if p.active() {
		d -= ended.Sub(p.since)
	}
	return d
}
