package firmware_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/qemu"
)

// TestOM2200Devices starts the image's QEMU with the arguments of each
// OM2200 model's first boot, paused, and quits it. QEMU ends at once if it
// cannot place a device. If that is the temporary network card, the runner
// boots again without it, which only makes the first boot slower; here, it
// fails the test.
func TestOM2200Devices(t *testing.T) {
	if *image == "" {
		t.Skip("use test/firmware/run.sh")
	}
	t.Parallel()
	pins := assets.Pinned()
	build := assets.QEMU{Dir: filepath.Join(assets.SystemDir, "qemu", pins.CurrentQEMU(model.OM2200).ID)}
	bios := filepath.Join(assets.SystemDir, "bios", pins.CurrentBIOS().SHA256+".bin")
	for _, name := range model.Names() {
		m, err := model.Lookup(name)
		if err != nil {
			t.Fatal(err)
		}
		if m.Platform == model.OM2200 {
			t.Run(name, func(t *testing.T) { startPaused(t, m, build, bios) })
		}
	}
}

// startPaused starts QEMU in the image with everything a first boot of m
// has: the temporary network card, the setup stick, the USB drive, a
// socket for every serial port and the access port's private network.
func startPaused(t *testing.T, m model.Model, build assets.QEMU, bios string) {
	// Not t.TempDir: the QMP socket's path must be short.
	dir, err := os.MkdirTemp("", "ogvm-qemu")
	if err != nil {
		t.Fatal(err)
	}
	container := filepath.Base(dir)
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", container).Run()
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	spec := m.Spec()
	machine := qemu.Machine{Name: "ogvm-test", Model: m, CPUs: spec.DefaultCPUs, MemoryMiB: spec.DefaultMemory,
		Disk: "/t/disk.qcow2", Setup: "/t/setup.img", USB: "/t/usb.img", RunDir: "/t/run",
		BIOS: bios, VPD: "/t/vpd.bin", Kernel: "/t/kernel", Append: "console=" + spec.Console + " net.ifnames=0",
		Serial: "VM-TEST", SpareMAC: "52:54:00:00:00:ff", SerialSockets: true}
	for i := range m.Ports {
		machine.MACs = append(machine.MACs, fmt.Sprintf("52:54:00:00:00:%02x", i))
		machine.Backends = append(machine.Backends, qemu.Backend{})
	}
	// The access port, as the runner joins it.
	machine.Backends[len(m.Ports)-1].Private = netip.MustParsePrefix("10.0.3.0/24")
	args, err := machine.Args()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "igb,netdev=spare,") }) {
		t.Fatalf("no temporary network card: %q", args)
	}
	for name, data := range map[string][]byte{
		"setup.img": make([]byte, 1<<20),
		"usb.img":   make([]byte, 1<<20),
		// QEMU loads it, but the guest never runs.
		"kernel":  make([]byte, 64<<10),
		"vpd.bin": qemu.VPD([]byte("-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n")),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// As the runner does: swtpm first, then QEMU. With umask 0, a test that
	// isn't root can connect to the sockets and remove the files. The time
	// limit is the container's own, so that it ends even if the test is killed.
	const script = `set -e
umask 0
mkdir /t/run /t/tpm
"$1" create -q -f qcow2 /t/disk.qcow2 "$2"
swtpm socket --tpm2 --tpmstate dir=/t/tpm --ctrl type=unixio,path=/t/run/swtpm.sock --flags not-need-init &
while [ ! -S /t/run/swtpm.sock ]; do sleep 0.1; done
shift 2
exec "$@"`
	cmd := exec.CommandContext(ctx, "docker", append([]string{"run", "--rm", "--name", container,
		"--network", "none", "--device", "/dev/kvm", "-v", dir + ":/t", "--entrypoint", "timeout", *image, "-k", "5", "90",
		"sh", "-c", script, "sh", build.Bin("qemu-img"), fmt.Sprint(spec.DiskBytes), build.Bin(spec.Emulator)}, args...)...)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var exit error
	go func() { exit = cmd.Wait(); close(done) }()
	// ended waits for QEMU to end, ends it after 30 seconds, and returns
	// how it ended and what it wrote.
	ended := func() string {
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			cancel()
			<-done
		}
		return fmt.Sprintf("exit: %v\n%s", exit, output.Bytes())
	}

	socket := filepath.Join(dir, "run", qemu.QMPSocket)
	var q *qemu.QMP
	for q == nil {
		// The socket is there from bind(), before listen(). QEMU listens
		// before it creates the devices, and ends if it refuses one.
		if info, err := os.Lstat(socket); err == nil && info.Mode()&os.ModeSocket != 0 {
			if q, err = qemu.OpenQMP(ctx, socket, machine.Name); err != nil && !errors.Is(err, syscall.ECONNREFUSED) {
				t.Fatalf("QMP: %v; %s", err, ended())
			}
		}
		if q != nil {
			break
		}
		select {
		case <-done:
			t.Fatalf("QEMU did not start: %s", ended())
		case <-time.After(100 * time.Millisecond):
		}
	}
	defer q.Close()
	result, err := q.Call("query-status", nil)
	if err != nil {
		t.Fatalf("%v; %s", err, ended())
	}
	var status struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(result, &status); err != nil || status.Status != "prelaunch" {
		t.Fatalf("QEMU is %s, not paused before its first start", result)
	}
	if _, err := q.Call("quit", nil); err != nil {
		t.Fatalf("%v; %s", err, ended())
	}
	if out := ended(); exit != nil {
		t.Fatalf("QEMU did not quit cleanly: %s", out)
	} else if output.Len() > 0 {
		t.Log(out)
	}
}
