package runner

import (
	"errors"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/philsphicas/ogvm/internal/disk/disktest"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// TestGuestTSC asks KVM itself, with a signal in the way of each first try.
func TestGuestTSC(t *testing.T) {
	if err := syscall.Access("/dev/kvm", 6); err != nil {
		t.Skipf("needs /dev/kvm: %v", err)
	}
	system := ioctl
	t.Cleanup(func() { ioctl = system })
	said := map[uintptr]int{}
	ioctl = func(fd int, request, arg uintptr) (int, error) {
		if _, again := said[request]; !again {
			said[request] = 0
			return 0, syscall.EINTR
		}
		n, err := system(fd, request, arg)
		said[request] = n
		return n, err
	}
	kHz, err := guestTSC()
	if said[kvmCheckExtension] == 0 { // Linux before 5.16
		if err == nil || !strings.Contains(err.Error(), "Linux 5.16") {
			t.Fatalf("%d kHz, %v, but this host cannot hold the TSC", kHz, err)
		}
		return
	}
	if _, asked := said[kvmGetTSCkHz]; asked && errors.Is(err, syscall.EIO) {
		t.Skip("KVM knows no speed for an unstable TSC, such as this host's")
	}
	if err != nil || kHz != said[kvmGetTSCkHz] || kHz <= 0 {
		t.Fatalf("%d kHz, %v; KVM said %v", kHz, err, said)
	}
	for _, failing := range []uintptr{kvmCheckExtension, kvmCreateVM, kvmCreateVCPU, kvmGetTSCkHz} {
		for _, failure := range []error{syscall.EIO, nil} {
			ioctl = func(fd int, request, arg uintptr) (int, error) {
				if request == failing {
					return 0, failure
				}
				return system(fd, request, arg)
			}
			if failure == nil && (failing == kvmCreateVM || failing == kvmCreateVCPU) {
				continue // It would close our standard input.
			}
			if _, err := guestTSC(); err == nil || !errors.Is(err, failure) && failure != nil ||
				strings.Contains(err.Error(), "Linux 5.16") != (failing == kvmCheckExtension && failure == nil) {
				t.Errorf("KVM's answer to %#x: 0, %v: %v", failing, failure, err)
			}
		}
	}
}

// TestFastClock checks whose kernel tells the time by the TSC: that of firmware
// tested with it, on a host that does so itself and whose KVM allows it. For the
// same firmware on another host, there is a reason.
func TestFastClock(t *testing.T) {
	firmware, files, tsc := tscFirmware, hostFiles, guestTSC
	t.Cleanup(func() { tscFirmware, hostFiles, guestTSC = firmware, files, tsc })
	setHost := func(clock string, kHz int) {
		host := fstest.MapFS{}
		if clock != "" {
			host["sys/devices/system/clocksource/clocksource0/current_clocksource"] = &fstest.MapFile{Data: []byte(clock + "\n")}
		}
		hostFiles = host
		guestTSC = func() (int, error) {
			if kHz == 0 {
				return 2445433, syscall.EIO
			}
			return kHz, nil
		}
	}
	for _, test := range []struct {
		firmware  string
		clock     string // in the host's file; "": no such file
		kHz       int    // from KVM; 0: an error
		want, why string
	}{
		{"22.11.0", "hpet", 0, "", ""},
		{"22.11.0", "tsc", 2445433, "", ""},
		{"25.11.9", "hpet", 2445433, "", "the host's clock is hpet, "},
		{"25.11.9", "", 2445433, "", "file does not exist"},
		{"25.11.9", "tsc", 0, "", "input/output error"},
		{"25.11.9", "tsc", 2445433, " tsc=reliable tsc_early_khz=2445433", ""},
		{"26.08.2", "tsc", 2445433, " tsc=reliable tsc_early_khz=2445433", ""},
		{"26.11.1", "tsc", 2904002, " tsc=reliable tsc_early_khz=2904002", ""},
		{"26.11.1", "hyperv_clocksource_tsc_page", 2445433, " tsc=reliable tsc_early_khz=2445433", ""},
	} {
		setHost(test.clock, test.kHz)
		got, err := fastClock(test.firmware)
		if got != test.want || (err == nil) != (test.why == "") || (err != nil && !strings.Contains(err.Error(), test.why)) {
			t.Errorf("%+v: %q, %v", test, got, err)
		}
	}
	// The version of the slot that boots counts, not that of the VM's bundle.
	// A boot has both options, or none, and then the log says why.
	tscFirmware = []string{disktest.Version}
	for clock, want := range map[string]string{"tsc": " tsc=reliable tsc_early_khz=2445433 no_timer_check\n", "acpi_pm": " no_timer_check\n"} {
		setHost(clock, 2445433)
		_, log, launches, err := fakeRun(t, booted, func(vm *vmdir.VM) { vm.Firmware.Version = "2.0.0" }, fakeBoot{Say: "Welcome\n", Poweroff: true})
		if err != nil || !strings.Contains(launches, want) || strings.Contains(launches, " tsc") != (clock == "tsc") ||
			strings.Contains(log, "the host's clock is acpi_pm") != (clock == "acpi_pm") {
			t.Errorf("Run with %s: %v\nlog:\n%s\nQEMU:\n%s", clock, err, log, launches)
		}
	}
}
