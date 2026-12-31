package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"golang.org/x/sys/unix"
)

// tscFirmware are the OM2200 firmware versions that were tested with the
// options of fastClock. Before adding one, compare a VM on it with and without
// them: which clock its kernel log names, how right that is after half an hour,
// and that the disk unlocks after a change either way. Tests replace it.
var tscFirmware = []string{"25.11.9", "26.08.2", "26.11.1"}

// hostFiles are the host's files. Tests replace them.
var hostFiles = os.DirFS("/")

// fastClock returns the kernel options, each after a space, with which the
// kernel of an OM2200 on firmware version tells the time by the CPU's time
// stamp counter (TSC). There are none for a version that was not tested with
// them. An error says why the host does not allow them.
//
// By itself, the kernel, which does not know that it runs in a VM, may find the
// TSC unreliable, or fail to measure its speed. Then it tells the time by
// QEMU's HPET, which slows down everything the Opengear does. If the VM also
// gets too little CPU, its boot can stall, or even hang for good.
//
// With tsc=reliable, the kernel trusts the TSC, and tsc_early_khz gives it the
// speed. It then no longer notices if the TSC is wrong. So the host must use the
// TSC for its own clock, too, and KVM must be able to hold it while QEMU has
// paused the guest.
func fastClock(version string) (string, error) {
	if !slices.Contains(tscFirmware, version) {
		return "", nil
	}
	clock, err := fs.ReadFile(hostFiles, "sys/devices/system/clocksource/clocksource0/current_clocksource")
	if err != nil {
		return "", fmt.Errorf("reading the name of the host's clock: %w", err)
	}
	switch clock := string(bytes.TrimSpace(clock)); clock {
	case "tsc", "hyperv_clocksource_tsc_page":
		// WSL 2 has the second if Hyper-V does not call the TSC invariant: the
		// same TSC, with a correction that the guest does not get. If such a
		// host moves to hardware whose TSC has another speed, the guest's
		// clock can run too fast or too slow until the host restarts.
	default:
		return "", fmt.Errorf("the host's clock is %s, not tsc or hyperv_clocksource_tsc_page", clock)
	}
	kHz, err := guestTSC()
	if err != nil {
		return "", fmt.Errorf("asking KVM about the time stamp counter (TSC): %w", err)
	}
	return fmt.Sprintf(" tsc=reliable tsc_early_khz=%d", kHz), nil
}

// KVM's requests and a capability, from Linux's linux/kvm.h.
const (
	kvmCreateVM          = 0xae01
	kvmCheckExtension    = 0xae03
	kvmCreateVCPU        = 0xae41
	kvmGetTSCkHz         = 0xaea3
	kvmCapVCPUAttributes = 127
)

// guestTSC returns the speed in kHz that KVM gives a new guest's TSC. It is an
// error if KVM cannot hold the TSC during a pause. Tests replace it.
var guestTSC = func() (int, error) {
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer kvm.Close()
	// QEMU asks for the same before it moves the TSC back after a pause.
	if n, err := kvmCall(int(kvm.Fd()), kvmCheckExtension, kvmCapVCPUAttributes); err != nil {
		return 0, err
	} else if n == 0 {
		return 0, errors.New("KVM cannot hold it while the Opengear is paused: that takes Linux 5.16 or later")
	}
	vm, err := kvmCall(int(kvm.Fd()), kvmCreateVM, 0)
	if err != nil {
		return 0, err
	}
	defer os.NewFile(uintptr(vm), "VM").Close()
	cpu, err := kvmCall(vm, kvmCreateVCPU, 0)
	if err != nil {
		return 0, err
	}
	defer os.NewFile(uintptr(cpu), "vCPU").Close()
	kHz, err := kvmCall(cpu, kvmGetTSCkHz, 0)
	if err == nil && kHz <= 0 {
		err = fmt.Errorf("KVM says it counts %d times a millisecond", kHz)
	}
	return kHz, err
}

// kvmCall is ioctl, repeated until no signal interrupts it: KVM_CREATE_VM gives
// up on one, and Go's runtime sends itself signals.
func kvmCall(fd int, request, arg uintptr) (n int, err error) {
	for {
		if n, err = ioctl(fd, request, arg); err != unix.EINTR {
			return n, err
		}
	}
}

// ioctl is the system call. Tests replace it.
var ioctl = func(fd int, request, arg uintptr) (int, error) {
	n, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, arg)
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}
