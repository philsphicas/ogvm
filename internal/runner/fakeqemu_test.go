package runner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/disk/disktest"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// The test binary is also a fake QEMU and a fake swtpm, as OGVM_FAKE says,
// for tests of the runner's boot loop. The fake QEMU plays one fakeBoot of
// the script OGVM_FAKE_SCRIPT names per launch, and logs what it did there.
func TestMain(m *testing.M) {
	switch os.Getenv("OGVM_FAKE") {
	case "qemu":
		// It reads the status as ogvm show does.
		vmdir.StatusCopyDir = os.Getenv("OGVM_FAKE_COPIES")
		os.Exit(fakeQEMU(os.Args[1:]))
	case "swtpm":
		os.Exit(fakeSwtpm(os.Args[1:]))
	}
	listenAccess = func(int) (net.Listener, error) { return nil, syscall.EADDRINUSE }
	copies, err := os.MkdirTemp("", "ogvm-status-copies-")
	if err == nil {
		err = os.Setenv("OGVM_FAKE_COPIES", copies)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	vmdir.StatusCopyDir = copies
	code := m.Run()
	os.RemoveAll(copies)
	os.Exit(code)
}

// fakeBoot is what the fake QEMU's guest does in one launch: it prints Say
// on the console, writes to its disk (Write), marks the slot it boots good
// as the firmware does (MarkGood), removes its TPM's state (RemoveTPM), and
// then resets, or with Poweroff powers off. Instead, QEMU
// may refuse to start the guest (RefuseCont), start it but close QMP before
// replying (ContNoReply), exit without a shutdown once it has (Crash), or
// keep it running until it is stopped (Hang) or powers off on the QMP command
// PowersOffOn, the only one of system_powerdown and send-key that it reacts to;
// or it does not start with the temporary network card (RefuseEth0). With
// FullDisk, QEMU pauses the guest after Say, as when the disk that holds the
// VM is full, until ogvm lets it go on.
type fakeBoot struct {
	Say                                  string
	Write, MarkGood, RemoveTPM, Poweroff bool
	// Other changes the firmware makes to the GRUB environment.
	Marks                                map[string]string
	RefuseCont, ContNoReply, Crash, Hang bool
	RefuseEth0, FullDisk                 bool
	// The first cont of a FullDisk guest finds the disk full again.
	FullAgain bool
	// The first query-status after each pause of a FullDisk guest fails,
	// as when QEMU does not answer in time. The next one logs what the
	// status said meanwhile.
	FailStatus bool
	// QEMU answers the first query-status after the cont that lets a
	// FullDisk guest go on only after slowAnswer, as while it repeats the
	// writes that failed.
	SlowAnswer bool
	// What the console says while a FullDisk guest is paused, as output
	// that ogvm reads only then.
	SayWhilePaused string
	PowersOffOn    string
	// Wait for ogvm to log this before ending the boot.
	WaitFor string
	// A reset can race the last bytes on the console or the unplug reply.
	AfterQMP      string
	ResetOnUnplug bool
	// The guest runs the setup script, successfully, when ogvm plugs in the
	// setup stick for the SetupOnPlug-th time. From the second time on, QEMU
	// refuses the stick RefusePlugs times.
	SetupOnPlug, RefusePlugs int
}

func fakeQEMU(args []string) int {
	var qmpPath, consolePath, tpmPath, name, options string
	for i := 0; i+1 < len(args); i++ {
		switch v := args[i+1]; {
		case args[i] == "-name":
			name = v
		case args[i] == "-append":
			options = v
		case args[i] == "-qmp":
			qmpPath = strings.TrimPrefix(strings.Split(v, ",")[0], "unix:")
		case args[i] == "-chardev" && strings.HasPrefix(v, "socket,id=serial0,"):
			for _, f := range strings.Split(v, ",") {
				if p, ok := strings.CutPrefix(f, "path="); ok {
					consolePath = p
				}
			}
		case args[i] == "-chardev" && strings.HasPrefix(v, "socket,id=chrtpm,path="):
			tpmPath = strings.TrimPrefix(v, "socket,id=chrtpm,path=")
		}
	}
	dir := filepath.Dir(filepath.Dir(qmpPath))
	script := os.Getenv("OGVM_FAKE_SCRIPT")
	logf := func(format string, args ...any) {
		f, err := os.OpenFile(script+".log", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, format+"\n", args...)
			f.Close()
		}
	}
	var boots []fakeBoot
	data, err := os.ReadFile(script)
	if err != nil || json.Unmarshal(data, &boots) != nil || len(boots) == 0 {
		logf("no script: %v", err)
		return 1
	}
	launches, _ := os.ReadFile(script + ".n")
	n, _ := strconv.Atoi(string(launches))
	if err := os.WriteFile(script+".n", []byte(strconv.Itoa(n+1)), 0o600); err != nil {
		return 1
	}
	boot := boots[min(n, len(boots)-1)]
	var logStart int64
	if boot.WaitFor != "" || boot.SayWhilePaused != "" {
		info, err := os.Stat(script + ".runner")
		if err != nil {
			logf("runner log: %v", err)
			return 1
		}
		logStart = info.Size()
	}
	// waitFor waits for ogvm to log s during this launch.
	waitFor := func(s string) {
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			data, err := os.ReadFile(script + ".runner")
			if err != nil || time.Now().After(end) {
				logf("waiting for %q: %v", s, err)
				os.Exit(1)
			}
			if bytes.Contains(data[logStart:], []byte(s)) {
				return
			}
		}
	}
	// The temporary network card needs all of these.
	all, parts := strings.Join(args, " "), 0
	for _, part := range []string{" -netdev hubport,id=spare,hubid=3 ",
		" -device igb,netdev=spare,id=ogvm-spare,bus=pcie.0,addr=0x3,mac=", " net.ifnames=0 "} {
		if strings.Contains(all, part) {
			parts++
		}
	}
	switch parts {
	case 0:
		logf("launch %d", n+1)
	case 3:
		logf("launch %d with eth0", n+1)
		if boot.RefuseEth0 {
			return 1
		}
	default:
		logf("launch %d with a part of eth0", n+1)
	}
	logf("kernel options %s", options)
	qmp, err := net.Listen("unix", qmpPath)
	if err != nil {
		logf("%v", err)
		return 1
	}
	console, err := net.Listen("unix", consolePath)
	if err != nil {
		logf("%v", err)
		return 1
	}
	consoles := make(chan net.Conn, 1)
	go func() {
		if c, err := console.Accept(); err == nil {
			consoles <- c
		}
	}()
	conn, err := qmp.Accept()
	if err != nil {
		return 1
	}
	var mu sync.Mutex
	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		data, _ := json.Marshal(v)
		_, _ = conn.Write(append(data, '\n'))
	}
	lastOutput := make(chan net.Conn, 1)
	// shutdown reports a shutdown and exits, as QEMU does with ogvm's
	// set-action.
	shutdown := func(reason string) {
		send(map[string]any{"event": "SHUTDOWN", "data": map[string]any{"guest": reason != "host-qmp-system-powerdown", "reason": reason},
			"timestamp": map[string]int64{"seconds": time.Now().Unix()}})
		logf("shutdown %s", reason)
		if boot.PowersOffOn != "" {
			// Then QEMU stops its software TPM.
			if c, err := net.Dial("unix", tpmPath); err == nil {
				_, _ = io.WriteString(c, "shutdown")
			}
		}
		conn.Close()
		if boot.AfterQMP != "" {
			_, _ = io.WriteString(<-lastOutput, boot.AfterQMP)
		}
		os.Exit(0)
	}
	send(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{}}})
	// up is closed once a guest that waits to be powered off has booted.
	up := make(chan struct{})
	// paused is set while a FullDisk guest waits for space, until resumed
	// closes. unanswered is set after a query-status failed, and slow
	// after the guest went on, while the next query-status waits.
	var paused, failStatus atomic.Bool
	var unanswered, slow bool
	resumed := make(chan struct{})
	fullAgain := boot.FullAgain
	// stamp records, for fakeStamps, when a FullDisk guest was paused, when
	// ogvm let it go on, and when QEMU answered that the guest is paused,
	// or slowly that it runs.
	stamp := func(what string) {
		if f, err := os.OpenFile(script+"."+what, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, time.Now().UnixNano())
			f.Close()
		}
	}
	plugs, plugged, setup := 0, map[string]bool{}, make(chan struct{})
	requests := bufio.NewScanner(conn)
	for requests.Scan() {
		var request struct {
			Execute   string          `json:"execute"`
			Arguments json.RawMessage `json:"arguments"`
			ID        any             `json:"id"`
		}
		if json.Unmarshal(requests.Bytes(), &request) != nil {
			continue
		}
		if request.Execute == "cont" && paused.Load() && fullAgain {
			// The repeated writes fail again, and QEMU pauses the guest
			// again before it runs and before cont returns.
			stamp("conts")
			fullAgain = false
			failStatus.Store(boot.FailStatus)
			send(map[string]any{"event": "RESUME"})
			send(map[string]any{"event": "BLOCK_IO_ERROR", "data": map[string]any{"device": "", "node-name": "disk",
				"operation": "write", "action": "stop", "nospace": true, "reason": "No space left on device"}})
			send(map[string]any{"event": "STOP"})
			send(map[string]any{"return": map[string]any{}, "id": request.ID})
			logf("full again")
			continue
		}
		if request.Execute == "cont" && paused.Load() {
			// QEMU repeats the failed writes, which succeed now.
			stamp("conts")
			send(map[string]any{"event": "RESUME"})
			send(map[string]any{"return": map[string]any{}, "id": request.ID})
			paused.Store(false)
			slow = boot.SlowAnswer
			logf("resumed")
			close(resumed)
			continue
		}
		if request.Execute == "query-status" && failStatus.CompareAndSwap(true, false) {
			send(map[string]any{"error": map[string]string{"class": "GenericError", "desc": "no answer in time"}, "id": request.ID})
			logf("query-status failed")
			unanswered = true
			continue
		}
		if request.Execute == "cont" && boot.RefuseCont {
			send(map[string]any{"error": map[string]string{"class": "GenericError", "desc": "the guest cannot start"}, "id": request.ID})
			logf("refused cont")
			continue
		}
		if request.Execute == "cont" && boot.ContNoReply {
			// The guest runs, but QEMU's reply is lost with it.
			logf("cont without a reply")
			select {
			case c := <-consoles:
				_, _ = io.WriteString(c, strings.ReplaceAll(boot.Say, "\n", "\r\n"))
			case <-time.After(5 * time.Second):
			}
			conn.Close()
			os.Exit(1)
		}
		var result any = map[string]any{}
		switch request.Execute {
		case "query-kvm":
			result = map[string]bool{"enabled": true, "present": true}
		case "query-name":
			result = map[string]string{"name": name}
		case "query-status":
			if slow {
				slow = false
				time.Sleep(slowAnswer)
				stamp("answer")
			}
			result = map[string]any{"running": true, "status": "running"}
			if paused.Load() {
				result = map[string]any{"running": false, "status": "io-error"}
				stamp("io-error")
			}
			if unanswered {
				unanswered = false
				if s, err := vmdir.ReadStatus(dir); err == nil {
					logf("meanwhile: %s", s.Paused)
				}
			}
		case "device_add", "device_del":
			when := ""
			if data, err := os.ReadFile(script + ".runner"); err == nil && bytes.Contains(data, []byte(setupStarted)) {
				when = " after the setup script started"
			}
			logf("%s on boot %d: %s%s", request.Execute, n+1, request.Arguments, when)
			if request.Execute == "device_del" && boot.ResetOnUnplug {
				shutdown("guest-reset")
			}
			var device struct{ ID string }
			_ = json.Unmarshal(request.Arguments, &device)
			add, refusal := request.Execute == "device_add", ""
			if add {
				if plugs++; plugs == boot.SetupOnPlug {
					close(setup)
				}
				if plugs > 1 && plugs <= 1+boot.RefusePlugs {
					refusal = "GenericError"
				}
			} else if !plugged[device.ID] {
				refusal = "DeviceNotFound"
			}
			if refusal != "" {
				logf("refused: %s", refusal)
				send(map[string]any{"error": map[string]string{"class": refusal, "desc": "refused"}, "id": request.ID})
				continue
			}
			plugged[device.ID] = add
		}
		if request.Execute == "cont" {
			// As the guest starts, before ogvm hears it has.
			var vm vmdir.VM
			data, _ := os.ReadFile(filepath.Join(dir, vmdir.VMFile))
			_ = json.Unmarshal(data, &vm)
			logf("cont, tpm_initialized %v, qemu %s", vm.TPMInitialized, vm.Assets.QEMU)
			send(map[string]any{"event": "RESUME"})
		}
		send(map[string]any{"return": result, "id": request.ID})
		switch request.Execute {
		case "device_add":
			if boot.AfterQMP != "" {
				shutdown("guest-reset")
			}
		case "cont":
			go func() {
				select {
				case c := <-consoles:
					_, _ = io.WriteString(c, strings.ReplaceAll(boot.Say, "\n", "\r\n"))
					if boot.AfterQMP != "" {
						lastOutput <- c
						return
					}
					if boot.FullDisk {
						// QEMU 10.0.10 and later report each failed write.
						for range 500 {
							send(map[string]any{"event": "BLOCK_IO_ERROR", "data": map[string]any{"device": "", "node-name": "disk",
								"operation": "write", "action": "stop", "nospace": true, "reason": "No space left on device"}})
						}
						paused.Store(true)
						failStatus.Store(boot.FailStatus)
						stamp("pause")
						send(map[string]any{"event": "STOP"})
						logf("paused")
						if boot.SayWhilePaused != "" {
							waitFor("so QEMU has paused the Opengear")
							_, _ = io.WriteString(c, strings.ReplaceAll(boot.SayWhilePaused, "\n", "\r\n"))
						}
						select {
						case <-resumed:
						case <-time.After(30 * time.Second):
							logf("still paused")
							os.Exit(1)
						}
					}
					if boot.SetupOnPlug > 0 {
						select {
						case <-setup:
							_, _ = io.WriteString(c, "\r\nogvm-0123456789abcdef01234567 started\r\nogvm-0123456789abcdef01234567 complete\r\n")
						case <-time.After(10 * time.Second):
							logf("not plugged in %d times", boot.SetupOnPlug)
						}
					}
					if boot.WaitFor != "" {
						waitFor(boot.WaitFor)
						// Give the broker time to read the output, and any
						// short deadline left armed at login time to fire.
						time.Sleep(200 * time.Millisecond)
					}
				case <-time.After(5 * time.Second):
					logf("no console")
				}
				if boot.MarkGood || boot.Marks != nil {
					if err := markSlot(filepath.Join(dir, vmdir.DiskFile), filepath.Join(dir, vmdir.TmpDir), boot); err != nil {
						logf("marking good: %v", err)
					}
				}
				if boot.Write {
					later := time.Now().Add(time.Minute)
					_ = os.Chtimes(filepath.Join(dir, vmdir.DiskFile), later, later)
				}
				if boot.RemoveTPM {
					_ = os.Remove(filepath.Join(dir, vmdir.TPMDir, vmdir.TPMStateFile))
				}
				switch {
				case boot.Crash:
					logf("crash")
					os.Exit(1)
				case boot.Hang:
					logf("running")
					return
				case boot.PowersOffOn != "":
					close(up)
					return
				}
				if boot.Poweroff {
					shutdown("guest-shutdown")
				}
				shutdown("guest-reset")
			}()
		case "system_powerdown", "send-key":
			var key struct {
				Keys []struct{ Type, Data string } `json:"keys"`
			}
			if request.Execute == "send-key" && (json.Unmarshal(request.Arguments, &key) != nil || len(key.Keys) != 1 ||
				key.Keys[0].Type != "qcode" || key.Keys[0].Data != "power") {
				logf("unexpected send-key %s", request.Arguments)
				continue
			}
			if request.Execute != boot.PowersOffOn {
				logf("%s ignored", request.Execute)
				continue
			}
			<-up
			shutdown("guest-shutdown")
		case "quit":
			shutdown("host-qmp-system-powerdown")
		}
	}
	return 0
}

// markSlot makes the firmware's changes to the GRUB environment of the
// disk at path. The runner's attempt record in rundir names the slot.
func markSlot(path, rundir string, boot fakeBoot) error {
	ctx := context.Background()
	data, err := os.ReadFile(filepath.Join(rundir, "attempt.json"))
	if err != nil {
		return err
	}
	var attempt struct {
		Slot string `json:"slot"`
	}
	if err := json.Unmarshal(data, &attempt); err != nil || attempt.Slot == "" {
		return fmt.Errorf("the attempt record %q: %v", data, err)
	}
	work, err := os.MkdirTemp("", "ogvm-fake-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	if _, err := tool.RunIn(ctx, work, nil, 0, "qemu-img", "dd", "-f", "qcow2", "-O", "raw", "bs=1048576",
		fmt.Sprintf("skip=%d", model.BootStart/2048), fmt.Sprintf("count=%d", (model.BootStart+model.BootSectors)/2048),
		"if="+path, "of=boot.raw"); err != nil {
		return err
	}
	out, err := tool.RunIn(ctx, work, nil, 0, "debugfs", "-R", "cat /grub/grubenv", "boot.raw")
	if err != nil {
		return err
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(k, "#") {
			env[k] = v
		}
	}
	if boot.MarkGood {
		env[attempt.Slot+"_TRY"], env[attempt.Slot+"_BOOTED"] = "0", "1"
	}
	maps.Copy(env, boot.Marks)
	block := "# GRUB Environment Block\n"
	for _, k := range slices.Sorted(maps.Keys(env)) {
		block += k + "=" + env[k] + "\n"
	}
	block += strings.Repeat("#", 1024-len(block))
	if err := os.WriteFile(filepath.Join(work, "grubenv"), []byte(block), 0o600); err != nil {
		return err
	}
	requests := "rm /grub/grubenv\nwrite grubenv /grub/grubenv\nset_inode_field /grub/grubenv uid 0\nset_inode_field /grub/grubenv gid 0\n"
	if _, err := tool.RunIn(ctx, work, strings.NewReader(requests), 0, "debugfs", "-w", "-f", "-", "boot.raw"); err != nil {
		return err
	}
	_, err = tool.RunIn(ctx, work, nil, 0, "qemu-io", "-f", "qcow2", "-c",
		fmt.Sprintf("write -q -s boot.raw %d %d", model.BootStart*512, model.BootSectors*512), path)
	return err
}

// fakeSwtpm makes the TPM's state, unless OGVM_FAKE_TPM_NO_STATE is set,
// and serves its control socket until it is stopped, or gets a request there:
// the fake QEMU's only one is to shut down.
func fakeSwtpm(args []string) int {
	var dir, ctrl string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--tpmstate":
			dir = strings.TrimPrefix(args[i+1], "dir=")
		case "--ctrl":
			for _, f := range strings.Split(args[i+1], ",") {
				if p, ok := strings.CutPrefix(f, "path="); ok {
					ctrl = p
				}
			}
		}
	}
	state := filepath.Join(dir, vmdir.TPMStateFile)
	if _, err := os.Stat(state); err != nil && os.Getenv("OGVM_FAKE_TPM_NO_STATE") == "" {
		if err := os.WriteFile(state, []byte("state"), 0o600); err != nil {
			return 1
		}
	}
	l, err := net.Listen("unix", ctrl)
	if err != nil {
		return 1
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				if n, _ := io.Copy(io.Discard, io.LimitReader(c, 1)); n > 0 {
					os.Exit(0)
				}
			}()
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	<-stop
	return 0
}

// booted is a GRUB environment in which both slots have booted, and
// platypus_0 is first.
var booted = map[string]string{"ORDER": "platypus_0 platypus_1",
	"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "1",
	"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "1"}

// kernelSays is a guest that prints only kernel messages.
const kernelSays = "[    0.000000] Linux version 6.6.0\n[    0.100000] Command line: quiet\n"

// fakeRun runs a VM, an OM2248 opted out of provisioning whose disk's GRUB
// environment is env, changed by change, with the fake QEMU playing boots
// and the fake swtpm. It returns the VM directory, ogvm's log, the fake
// QEMU's, and Run's error.
func fakeRun(t *testing.T, env map[string]string, change func(*vmdir.VM), boots ...fakeBoot) (dir, log, qemuLog string, err error) {
	t.Helper()
	if err := syscall.Access("/dev/kvm", 6); err != nil {
		t.Skipf("the OM2200 needs /dev/kvm: %v", err)
	}
	if err := tool.Require(append([]string{"qemu-img", "qemu-io"}, disk.HostTools...)...); err != nil {
		t.Skip(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OGVM_FAKE_EXE", exe)
	wrapper := func(fake string) []byte {
		return fmt.Appendf(nil, "#!/bin/sh\nOGVM_FAKE=%s exec \"$OGVM_FAKE_EXE\" \"$@\"\n", fake)
	}
	store, pins := testStoreWith(t, model.OM2200, map[string][]byte{"qemu-system-x86_64": wrapper("qemu")})
	bin := t.TempDir()
	writeFile(t, filepath.Join(bin, "swtpm"), wrapper("swtpm"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := filepath.Join(t.TempDir(), "script.json")
	data, err := json.Marshal(boots)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, script, data, 0o600)
	t.Setenv("OGVM_FAKE_SCRIPT", script)

	dir = t.TempDir()
	built, cert := disktest.SlotDisk(t, t.TempDir(), env, 0)
	trustSigner(t, cert)
	m, err := model.Lookup("OM2248-10G")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tool.Run(context.Background(), nil, 0, "qemu-img", "resize", "-q", built, fmt.Sprint(m.Spec().DiskBytes)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(built, filepath.Join(dir, vmdir.DiskFile)); err != nil {
		t.Fatal(err)
	}
	vm := &vmdir.VM{Schema: vmdir.Schema, ID: "0123456789abcdef01234567", Created: time.Unix(0, 0).UTC(), CreatedBy: "ogvm test",
		Model: "OM2248-10G", Platform: "om2200",
		Firmware: vmdir.Firmware{Version: disktest.Version, BundleSHA256: strings.Repeat("0", 64), SignerSHA256: bundle.CertPin(cert),
			SignerCertificate: string(bundle.EncodeCertificate(cert))},
		Assets: pins, Resources: &vmdir.Resources{CPUs: 2, MemoryMiB: 2048},
		Provisioning: vmdir.Provisioning{OptedOut: true, Complete: true}, TPMInitialized: true}
	if change != nil {
		change(vm)
	}
	// As commit keeps them.
	if vm.AwaitingLogin {
		vm.Schema = vmdir.SetupSchema
	}
	if vm.Schema == vmdir.SetupSchema {
		backup := filepath.Join(dir, vmdir.TmpDir, setupDir)
		if err := os.MkdirAll(backup, 0o700); err != nil {
			t.Fatal(err)
		}
		if vm.Provisioning.Pending() {
			writeFile(t, filepath.Join(backup, stick), []byte("stick"), 0o600)
		}
		if err := (&runner{dir: dir}).copyInitial(vm, backup, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	if vm.TPMInitialized {
		writeFile(t, filepath.Join(dir, vmdir.TPMDir, vmdir.TPMStateFile), []byte("state"), 0o600)
	}
	// As preparation makes it.
	if err := os.Mkdir(filepath.Join(dir, vmdir.LogsDir), 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := os.Create(script + ".runner")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	deadline, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// A guest that hangs is stopped as the host would, once it runs.
	ctx, stop := context.WithCancel(deadline)
	defer stop()
	if boots[len(boots)-1].Hang {
		go func() {
			for ctx.Err() == nil {
				if data, _ := os.ReadFile(script + ".log"); strings.Contains(string(data), "running") {
					stop()
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
	if vm.Golden == nil {
		err = Run(ctx, Options{Dir: dir, Env: map[string]string{config.EnvAssets: store.Dir}, Log: out})
	} else {
		err = makeGolden(ctx, dir, store, vm, out)
	}
	output, readErr := os.ReadFile(script + ".runner")
	if readErr != nil {
		t.Fatal(readErr)
	}
	fake, _ := os.ReadFile(script + ".log")
	if deadline.Err() != nil {
		// Run takes it for a stop.
		t.Fatalf("Run timed out: %v\nlog:\n%s\nQEMU:\n%s", err, output, fake)
	}
	return dir, string(output), string(fake), err
}

// makeGolden runs the golden image being made vm, prepared in dir, as Run
// does: Run itself makes one only from a firmware bundle.
func makeGolden(ctx context.Context, dir string, store assets.Store, vm *vmdir.VM, log io.Writer) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	lock, err := vmdir.Lock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	r := &runner{dir: dir, env: map[string]string{}, store: store, node: "og1", log: log}
	return r.run(ctx, vm, lock, filepath.Join(dir, vmdir.ConsolesDir), false)
}

// TestGoldenPowersOff checks that a golden image is made of a guest that
// powers off on its keyboard's power key alone, as OM22xx 26.11.1 does, and of
// one that does on the ACPI power button, so that QEMU may be gone before that
// key is pressed.
func TestGoldenPowersOff(t *testing.T) {
	for _, on := range []string{"send-key", "system_powerdown"} {
		t.Run(on, func(t *testing.T) {
			dir, log, qemu, err := fakeRun(t, fresh, func(vm *vmdir.VM) {
				vm.NeverBooted, vm.Golden = true, &vmdir.Golden{State: vmdir.GoldenMaking}
			}, fakeBoot{Say: "Loading...\nom2248-10g login: ", MarkGood: true, PowersOffOn: on})
			if err != nil {
				t.Fatalf("making it: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
			}
			if vm, err := vmdir.Load(dir); err != nil || vm.Golden.State != vmdir.GoldenMade {
				t.Fatalf("loading it: %+v, %v", vm, err)
			}
		})
	}
}

// The next start of a VM still awaiting its first login prompt begins on its
// fresh disk, not on the other slot.
func TestAQuietRestartWithoutDiskWritesStops(t *testing.T) {
	for _, awaiting := range []bool{false, true} {
		_, log, qemu, err := fakeRun(t, booted, func(vm *vmdir.VM) { vm.AwaitingLogin = awaiting }, fakeBoot{Say: kernelSays})
		if err == nil || !strings.Contains(err.Error(), "restarted without marking platypus_0 good, before printing anything but kernel messages or writing to its disk") ||
			!strings.Contains(err.Error(), "Stopped so as not to use up the other slot's trial too") || strings.Count(qemu, "launch") != 1 ||
			strings.Contains(err.Error(), "boots the other slot") == awaiting || strings.Contains(err.Error(), "first boot again on a fresh disk") != awaiting {
			t.Fatalf("awaiting %t: Run: %v\nlog:\n%s\nQEMU:\n%s", awaiting, err, log, qemu)
		}
	}
}

// A new VM's slot keeps its trial, so its quiet restarts are retried like
// any other: its firmware also restarts early for reasons other than keys
// it cannot unseal.
func TestAQuietRestartOfANewVMIsRetried(t *testing.T) {
	_, log, qemu, err := fakeRun(t, fresh, func(vm *vmdir.VM) { vm.NeverBooted = true }, fakeBoot{Say: kernelSays}, fakeBoot{Say: "Welcome\n", Poweroff: true})
	if err != nil || !strings.Contains(log, "platypus_0 keeps its trial; starting it again") || strings.Count(qemu, "launch") != 2 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

func TestARestartAfterDiskWritesFallsBack(t *testing.T) {
	_, log, qemu, err := fakeRun(t, booted, nil, fakeBoot{Say: kernelSays, Write: true}, fakeBoot{Say: "Welcome\n", Poweroff: true})
	if err != nil || !strings.Contains(log, "its disk changed during the boot") ||
		!strings.Contains(log, "booting platypus_1") || strings.Count(qemu, "launch") != 2 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

// fresh is the GRUB environment of a newly built VM: platypus_0 is on its
// trial.
var fresh = map[string]string{"ORDER": "platypus_0 platypus_1",
	"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "0",
	"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "0"}

var onlyFirst = with(fresh, "platypus_0_BOOTED", "1")

func TestAQuietRestartKeepsTheOnlyBootedSlot(t *testing.T) {
	dir, log, qemu, err := fakeRun(t, onlyFirst, func(vm *vmdir.VM) {
		// After a clean first poweroff the mark on disk is how ogvm
		// learns on this start that the first boot finished.
		vm.NeverBooted = true
		vm.Provisioning = vmdir.Provisioning{Complete: true, Hostname: "lab"}
	}, fakeBoot{Say: kernelSays + "reboot: Restarting system\n"})
	if err == nil || !strings.Contains(err.Error(), "before writing anything to its disk. Its firmware gave no reason") ||
		!strings.Contains(err.Error(), "the VM's TPM state, or its model or BIOS") ||
		!strings.Contains(err.Error(), "Check that the VM directory and its settings are as they were") ||
		!strings.Contains(err.Error(), "the next start tries the same system (platypus_0) again") ||
		!strings.Contains(err.Error(), "platypus_1) has never been set up") || strings.Count(qemu, "launch") != 1 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	if s, readErr := vmdir.ReadStatus(dir); readErr != nil || s.State != vmdir.StateFailed || s.Error != err.Error() || s.FallbackToNew {
		t.Fatalf("status: %+v, %v", s, readErr)
	}
	got := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
	if recorded, _ := attempted(t, dir); recorded || !maps.Equal(got, onlyFirst) {
		t.Fatalf("the GRUB environment %v, attempt recorded %t", got, recorded)
	}
}

func TestAQuietRestartLeavesOtherAttemptsAlone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		change  func(*vmdir.VM)
		marks   map[string]string
		unknown bool
	}{
		{name: "upgrade trial", env: installed},
		{name: "both booted", env: booted},
		{name: "other tried", env: with(onlyFirst, "platypus_1_TRY", "1")},
		{name: "one in the order", env: with(onlyFirst, "ORDER", "platypus_0")},
		{name: "stale booted mark", env: with(onlyFirst, "platypus_0_OK", "0")},
		{name: "not the original version", change: func(vm *vmdir.VM) { vm.Firmware.Version = "2.0.0" }},
		{name: "awaiting first login", change: func(vm *vmdir.VM) { vm.AwaitingLogin = true }},
		{name: "awaiting setup", change: pendingSetup},
		{name: "unknown disk stamp", unknown: true},
		{name: "changed order", marks: map[string]string{"ORDER": "platypus_1 platypus_0"}},
		{name: "marked bad", marks: map[string]string{"platypus_0_OK": "0"}},
		{name: "other mark changed", marks: map[string]string{"platypus_1_TRY": "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env
			if env == nil {
				env = onlyFirst
			}
			if tc.unknown || tc.marks != nil {
				// Even a change invisible in the file's size and timestamp
				// must keep ogvm from undoing the attempt.
				saved := stampDisk
				t.Cleanup(func() { stampDisk = saved })
				stampDisk = func(string) (diskStamp, error) {
					if tc.unknown {
						return diskStamp{}, syscall.EIO
					}
					return diskStamp{}, nil
				}
			}
			dir, log, qemu, err := fakeRun(t, env, tc.change, fakeBoot{Say: kernelSays, Marks: tc.marks})
			if err == nil || !strings.Contains(err.Error(), "restarted without marking platypus_0 good") ||
				strings.Contains(err.Error(), "could not tell whether") != tc.unknown || strings.Count(qemu, "launch") != 1 {
				t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
			}
			want := with(env, "platypus_0_TRY", "1", "platypus_0_BOOTED", "0")
			maps.Copy(want, tc.marks)
			got := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
			if recorded, _ := attempted(t, dir); recorded || !maps.Equal(got, want) {
				t.Fatalf("the GRUB environment %v, want %v; attempt recorded %t", got, want, recorded)
			}
		})
	}
}

func TestAFailedUndoOfAQuietRestartKeepsTheRecord(t *testing.T) {
	// After Prepare and the launch, fail either the read of the boot
	// partition or the write of the restored environment.
	for _, name := range []string{"qemu-img", "qemu-io"} {
		t.Run(name, func(t *testing.T) {
			real, err := exec.LookPath(name)
			if err != nil {
				t.Skip(err)
			}
			bin := t.TempDir()
			writeFile(t, filepath.Join(bin, name), []byte(`#!/bin/sh
if test -f "$OGVM_FAKE_SCRIPT.n"; then exit 1; fi
exec "$OGVM_REAL_TOOL" "$@"
`), 0o755)
			t.Setenv("OGVM_REAL_TOOL", real)
			path := os.Getenv("PATH")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+path)
			dir, log, qemu, err := fakeRun(t, onlyFirst, nil, fakeBoot{Say: kernelSays})
			recorded, started := attempted(t, dir)
			if err == nil || !strings.Contains(err.Error(), "undoing the boot attempt") || strings.Contains(err.Error(), "next start tries") ||
				!recorded || !started || strings.Count(qemu, "launch") != 1 {
				t.Fatalf("Run: %v, attempt %t, started %t\nlog:\n%s\nQEMU:\n%s", err, recorded, started, log, qemu)
			}
			t.Setenv("PATH", path)
			image := filepath.Join(dir, vmdir.DiskFile)
			got, _, err := disk.Recover(t.Context(), image, filepath.Join(dir, vmdir.TmpDir), disk.Tools{QEMUImg: "qemu-img", QEMUIO: "qemu-io"})
			if recorded, _ := attempted(t, dir); err != nil || got != disk.Undone || recorded || !maps.Equal(grubEnvironment(t, image), onlyFirst) {
				t.Fatalf("Recover: %v, %v; attempt recorded %t", got, err, recorded)
			}
		})
	}
}

func TestAFallbackToANewSlotOutlastsItsFirstBoot(t *testing.T) {
	for _, tc := range []struct {
		first  fakeBoot
		change func(*vmdir.VM)
	}{
		{fakeBoot{Say: kernelSays, Write: true}, nil},
		{fakeBoot{Say: "Starting services\n"}, func(vm *vmdir.VM) {
			vm.Provisioning = vmdir.Provisioning{Complete: true, Hostname: "lab"}
		}},
	} {
		dir, log, qemu, err := fakeRun(t, onlyFirst, tc.change, tc.first,
			fakeBoot{Say: "Welcome\n", MarkGood: true, WaitFor: "cannot listen on container port 22"},
			fakeBoot{Say: "Welcome\n", Poweroff: true, WaitFor: "cannot listen on container port 22"})
		boots := strings.Split(log, "booting platypus_1")
		if err != nil || len(boots) != 3 || !strings.Contains(boots[1], "use default") || !strings.Contains(boots[2], "use default") ||
			strings.Count(qemu, "launch") != 3 {
			t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
		}
		if vm, err := vmdir.Load(dir); err != nil || !vm.FallbackToNew {
			t.Fatalf("vm.json: %+v, %v", vm, err)
		}
		if s, err := vmdir.ReadStatus(dir); err != nil || !s.FallbackToNew || s.Slot != "platypus_1" {
			t.Fatalf("status: %+v, %v", s, err)
		}
	}
}

func TestAStartAfterAFallbackKeepsTheWarning(t *testing.T) {
	// A later upgrade can put the original slot first again without
	// bringing back its old settings.
	dir, log, qemu, err := fakeRun(t, installed, func(vm *vmdir.VM) {
		vm.FallbackToNew = true
	}, fakeBoot{Say: "Welcome\n", MarkGood: true, Poweroff: true})
	if err != nil {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	if s, err := vmdir.ReadStatus(dir); err != nil || !s.FallbackToNew || s.Slot != "platypus_0" {
		t.Fatalf("status: %+v, %v", s, err)
	}
}

func TestAFailureBeforeAnyBootRetriesTheSameSlot(t *testing.T) {
	_, log, qemu, err := fakeRun(t, fresh, func(vm *vmdir.VM) { vm.NeverBooted = true },
		fakeBoot{Say: "Loading...\n"}, fakeBoot{Say: "Welcome\n", Poweroff: true})
	if err != nil || !strings.Contains(log, "platypus_0 keeps its trial; starting it again") ||
		strings.Count(log, "booting platypus_0") != 2 || strings.Contains(log, "booting platypus_1") {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

// TestTheTemporaryNetworkCard checks which boots have it: those of a new VM on a
// firmware version that needs it, until that has marked its slot booted, and the
// first after an upgrade to one, but not the fall back from that. A QEMU that does
// not start with it starts without, from the same slot, but only that time.
func TestTheTemporaryNetworkCard(t *testing.T) {
	versions := eth0Firmware
	t.Cleanup(func() { eth0Firmware = versions })
	last := fakeBoot{Say: "Welcome\n", Poweroff: true}
	for _, test := range []struct {
		name, firmware string
		env            map[string]string
		boots          []fakeBoot
		want           string
		fallsBack      bool
	}{
		{"a first boot and the next", "1.0.0", fresh, []fakeBoot{{Say: "Welcome\n", MarkGood: true}, last}, "launch 1 with eth0, launch 2", false},
		{"another firmware version", "1.0.1", fresh, []fakeBoot{last}, "launch 1", false},
		{"an upgrade and the next boot", "1.0.0", installed, []fakeBoot{{Say: "Welcome\n", MarkGood: true}, last}, "launch 1 with eth0, launch 2", false},
		{"an upgrade that fails", "1.0.0", installed, []fakeBoot{{Say: "Welcome\n"}, last}, "launch 1 with eth0, launch 2", true},
		{"an upgrade to another firmware version", "1.0.1", installed, []fakeBoot{last}, "launch 1", false},
		{"a QEMU that refuses it once", "1.0.0", fresh, []fakeBoot{{RefuseEth0: true}, {Say: "Welcome\n"}, last}, "launch 1 with eth0, launch 2, launch 3 with eth0", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			eth0Firmware = []string{test.firmware}
			_, log, qemu, err := fakeRun(t, test.env, func(vm *vmdir.VM) { vm.NeverBooted = true }, test.boots...)
			var launches []string
			for line := range strings.Lines(qemu) {
				if strings.HasPrefix(line, "launch") {
					launches = append(launches, strings.TrimSpace(line))
				}
			}
			if got := strings.Join(launches, ", "); err != nil || got != test.want || strings.Contains(log, "booting platypus_1") != test.fallsBack {
				t.Errorf("%s, not %s; %v\nlog:\n%s\nQEMU:\n%s", got, test.want, err, log, qemu)
			}
		})
	}
}

func TestAPoweroffEndsTheRun(t *testing.T) {
	_, log, qemu, err := fakeRun(t, booted, nil, fakeBoot{Say: "Welcome\n", Poweroff: true})
	if err != nil || !strings.Contains(log, "the guest powered off") || strings.Count(qemu, "launch") != 1 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

// When the disk that holds the VM is full, QEMU pauses the guest, after an
// event for each write that failed. ogvm says so, also while status.json
// cannot be replaced, and lets the guest go on once there is space again,
// trying at most once every contAgain. A first try finds the disk full
// again, which does not end the pause. After each pause begins, QEMU does
// not answer the first question whether the guest is paused, which neither
// misses a pause nor ends one; the status says meanwhile that ogvm cannot
// tell before the pause has begun, and that the guest is paused after.
func TestAFullDiskPausesTheGuest(t *testing.T) {
	check, again, free, beat := spaceCheck, contAgain, freeSpace, heartbeatEvery
	t.Cleanup(func() { spaceCheck, contAgain, freeSpace, heartbeatEvery = check, again, free, beat })
	spaceCheck, contAgain, heartbeatEvery = 10*time.Millisecond, 400*time.Millisecond, 10*time.Millisecond
	const unpublished = "warning: cannot publish the status: "
	const goesOn = "there is space again on the disk that holds "
	var checks int
	var spaceAt time.Time
	var paused, unwritable *vmdir.Status
	freeSpace = func(path string) (uint64, error) {
		checks++
		dir := filepath.Dir(path)
		status := filepath.Join(dir, vmdir.StatusFile)
		switch checks {
		case 1:
			paused, _ = vmdir.ReadStatus(dir)
			// A directory in its place: status.json can no longer be
			// replaced, as on a full disk.
			for {
				if err := os.Remove(status); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Error(err)
					break
				}
				if err := os.Mkdir(status, 0o700); !errors.Is(err, os.ErrExist) {
					if err != nil {
						t.Error(err)
					}
					break
				}
			}
		case 2:
			for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				if log, _ := os.ReadFile(os.Getenv("OGVM_FAKE_SCRIPT") + ".runner"); bytes.Contains(log, []byte(unpublished)) {
					break
				}
			}
			unwritable, _ = vmdir.ReadStatus(dir)
			if err := os.Remove(status); err != nil {
				t.Error(err)
			}
		default:
			if spaceAt.IsZero() {
				spaceAt = time.Now()
			}
			return resumeSpace, nil
		}
		return 0, nil
	}
	// The guest powers off once ogvm has seen it go on.
	dir, log, qemu, err := fakeRun(t, booted, nil, fakeBoot{Say: "Welcome\n", FullDisk: true, FullAgain: true, FailStatus: true, WaitFor: goesOn, Poweroff: true})
	var played, meanwhile []string
	for line := range strings.Lines(qemu) {
		if text, ok := strings.CutPrefix(line, "meanwhile: "); ok {
			meanwhile = append(meanwhile, text)
		} else if line != "query-status failed\n" {
			played = append(played, line)
		}
	}
	if err != nil || checks < 3 || !strings.Contains(log, "the guest powered off") ||
		!strings.Contains(strings.Join(played, ""), "paused\nfull again\nresumed\n") || strings.Count(qemu, "query-status failed") != 2 ||
		len(meanwhile) != 2 || !strings.HasSuffix(meanwhile[0], ": QEMU does not answer, so ogvm cannot tell whether the Opengear is paused\n") ||
		!strings.Contains(meanwhile[1], ": the disk that holds "+dir+" is full; ") ||
		strings.Count(log, "the disk that holds "+dir+" is full, so QEMU has paused the Opengear") != 1 ||
		strings.Count(log, goesOn+dir+": the Opengear goes on, after a pause of ") != 1 ||
		strings.Count(log, unpublished) != 1 || strings.Count(log, "the status is published again") != 1 {
		t.Fatalf("Run: %v, %d checks\nlog:\n%s\nQEMU:\n%s", err, checks, log, qemu)
	}
	for _, s := range []*vmdir.Status{paused, unwritable} {
		if s == nil || s.State != vmdir.StateRunning || !strings.Contains(s.Paused, ": the disk that holds "+dir+" is full; ogvm lets the Opengear go on once 1 GiB is free there") {
			t.Fatalf("while paused: %+v", s)
		}
	}
	if s, err := vmdir.ReadStatus(dir); err != nil || s.State != vmdir.StateStopped || s.Paused != "" {
		t.Fatalf("after poweroff: %+v, %v", s, err)
	}
	conts, err := fakeStamps("conts")
	// ogvm sends the first cont once there is space, the second at least a
	// contAgain after the first, and QEMU gets each later still.
	if err != nil || len(conts) != 2 || !conts[0].After(spaceAt) || conts[1].Sub(spaceAt) < contAgain {
		t.Fatalf("let the guest go on at %v (%v), at most once every %s, and only once there was space, from %v", conts, err, contAgain, spaceAt)
	}
}

// fakeStamps returns when the fake QEMU recorded what, with stamp.
func fakeStamps(what string) ([]time.Time, error) {
	data, err := os.ReadFile(os.Getenv("OGVM_FAKE_SCRIPT") + "." + what)
	var stamps []time.Time
	for line := range strings.Lines(string(data)) {
		if n, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64); err == nil {
			stamps = append(stamps, time.Unix(0, n))
		}
	}
	return stamps, err
}

// When ogvm cannot check the space on the disk that holds the VM, it says
// so once and still lets the guest go on: first a contAgain after the
// pause began, and then at most once every contAgain.
func TestAPauseEndsWithoutTheSpaceKnown(t *testing.T) {
	check, again, free := spaceCheck, contAgain, freeSpace
	t.Cleanup(func() { spaceCheck, contAgain, freeSpace = check, again, free })
	// Well above the time that the runner takes to publish the pause.
	spaceCheck, contAgain = 10*time.Millisecond, 500*time.Millisecond
	freeSpace = func(string) (uint64, error) { return 0, syscall.EIO }
	const goesOn = "there is space again on the disk that holds "
	dir, log, qemu, err := fakeRun(t, booted, nil, fakeBoot{Say: "Welcome\n", FullDisk: true, FullAgain: true, WaitFor: goesOn, Poweroff: true})
	if err != nil || !strings.Contains(log, "the guest powered off") || !strings.Contains(qemu, "paused\nfull again\nresumed\n") ||
		strings.Count(log, "warning: cannot check the space on the disk that holds "+dir+" (") != 1 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	pause, err := fakeStamps("pause")
	conts, contErr := fakeStamps("conts")
	if err != nil || contErr != nil || len(pause) != 1 || len(conts) != 2 || conts[0].Sub(pause[0]) < contAgain || conts[1].Sub(pause[0]) < 2*contAgain {
		t.Fatalf("paused at %v (%v), let go on at %v (%v); want the first at least %s after the pause began, and the second at least twice that", pause, err, conts, contErr, contAgain)
	}
}

// slowAnswer is how long the fake QEMU takes to answer, with SlowAnswer:
// whole seconds, as ogvm logs a pause, and more than one, so that a pause
// that ended when ogvm asked would be logged shorter.
const slowAnswer = 2 * time.Second

// A pause ends when QEMU says that the guest runs, not at its RESUME: ogvm's
// QEMU reports that before it repeats the writes that failed, and the guest
// runs only after them.
func TestAPauseEndsWhenQEMUSaysTheGuestRuns(t *testing.T) {
	check, free := spaceCheck, freeSpace
	t.Cleanup(func() { spaceCheck, freeSpace = check, free })
	spaceCheck = 10 * time.Millisecond
	freeSpace = func(string) (uint64, error) { return resumeSpace, nil }
	const goesOn = ": the Opengear goes on, after a pause of "
	_, log, qemu, err := fakeRun(t, booted, nil, fakeBoot{Say: "Welcome\n", FullDisk: true, SlowAnswer: true, WaitFor: goesOn, Poweroff: true})
	_, after, _ := strings.Cut(log, goesOn)
	took, _, _ := strings.Cut(after, "\n")
	took, _, _ = strings.Cut(took, ".")
	d, perr := time.ParseDuration(took)
	// The pause lasted at least from QEMU's first answer that the guest is
	// paused to its answer that it runs.
	paused, serr := fakeStamps("io-error")
	runs, rerr := fakeStamps("answer")
	if err != nil || perr != nil || serr != nil || rerr != nil || len(paused) == 0 || len(runs) != 1 ||
		d < runs[0].Sub(paused[0]).Round(time.Second) {
		t.Fatalf("Run: %v, a pause of %q (%v), QEMU said paused at %v (%v) and runs at %v (%v)\nlog:\n%s\nQEMU:\n%s",
			err, took, perr, paused, serr, runs, rerr, log, qemu)
	}
}

// What the guest said before QEMU paused it, but ogvm reads after, waits
// for the end of the pause: here a first login prompt, after which ogvm
// opens the forwarded ports.
func TestAPauseHoldsWhatTheGuestSaid(t *testing.T) {
	check, free := spaceCheck, freeSpace
	t.Cleanup(func() { spaceCheck, freeSpace = check, free })
	spaceCheck = 10 * time.Millisecond
	checks := 0
	freeSpace = func(string) (uint64, error) {
		if checks++; checks < 50 {
			return 0, nil
		}
		return resumeSpace, nil
	}
	// TestMain makes each bind fail, so the log shows the attempt.
	const opened = "cannot listen on container port 22"
	_, log, qemu, err := fakeRun(t, booted, func(vm *vmdir.VM) { vm.NeverBooted, vm.AwaitingLogin = true, true },
		fakeBoot{Say: "Welcome\n", FullDisk: true, SayWhilePaused: "om2248-10g login: ", WaitFor: opened, Poweroff: true})
	goesOn := strings.Index(log, "there is space again on the disk that holds ")
	if err != nil || goesOn < 0 || strings.Index(log, opened) < goesOn {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

// A copy of the status that cannot be kept is said once, and so is its
// return, though the heartbeat tries again and again.
func TestAStatusCopyFailureIsSaidOnce(t *testing.T) {
	saved := vmdir.StatusCopyDir
	t.Cleanup(func() { vmdir.StatusCopyDir = saved })
	vmdir.StatusCopyDir = filepath.Join(t.TempDir(), "shm")
	var log bytes.Buffer
	r := &runner{dir: t.TempDir(), log: &log, publishing: true}
	for range 3 {
		r.publish(func(*vmdir.Status) {})
	}
	if err := os.Mkdir(vmdir.StatusCopyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r.publish(func(*vmdir.Status) {})
	}
	if out := log.String(); strings.Count(out, "warning: cannot keep a copy of the status in ") != 1 || strings.Count(out, " is kept again") != 1 {
		t.Fatalf("log:\n%s", out)
	}
}

// A pause holds a boot's deadlines, and what else waits for the guest, and
// postpones the deadlines by its length, which does not count as time the
// guest ran: the guest does not run meanwhile. While ogvm cannot tell
// whether the guest is paused, the same is held, but nothing is postponed.
func TestAPausePostponesTheDeadlines(t *testing.T) {
	const limit = 20 * time.Millisecond
	var p pauses
	began := time.Now()
	deadline := p.after(limit)
	due := p.ends[deadline]
	p.unsure = true
	if hold(&p, deadline) != nil {
		t.Fatal("the deadline is not held while ogvm cannot tell whether the guest is paused")
	}
	p.unsure = false
	p.begin(time.Now())
	if hold(&p, deadline) != nil {
		t.Fatal("the deadline is not held during the pause")
	}
	time.Sleep(5 * limit)
	d := p.end(time.Now())
	if hold(&p, deadline) != deadline || p.postpone(nil, d) != nil {
		t.Fatal("the pause has not ended")
	}
	later := p.postpone(deadline, d)
	if by := p.ends[later].Sub(due); by < d || by > d+d/2 {
		t.Fatalf("a pause of %s postponed the deadline by %s", d, by)
	}
	<-later
	if waited := time.Since(began); waited < limit+d {
		t.Fatalf("the deadline came after %s, before the %s it was postponed to", waited, limit+d)
	}
	// One that lasts until QEMU ends.
	p.begin(time.Now())
	if ran := p.ran(began, p.since.Add(time.Hour)); ran != p.since.Sub(began)-d {
		t.Fatalf("the guest ran %s of %s, with a pause of %s", ran, p.since.Sub(began), d)
	}
}

// After a pause, a CM8100's clock, which stood still meanwhile, is behind,
// and the log says so. An OM2200's may be.
func TestTheEndOfAPauseSaysWhetherTheClockIsBehind(t *testing.T) {
	for kvm, want := range map[bool]string{false: ". Its clock stood still ", true: ". Its clock may have stood still "} {
		if line := resumed("/data", kvm, time.Hour); !strings.Contains(line, want) {
			t.Errorf("KVM %t: %s", kvm, line)
		}
	}
}

func TestAccessWaitsForFirstLoginPromptOnly(t *testing.T) {
	saved := promptWarning
	t.Cleanup(func() { promptWarning = saved })
	promptWarning = 50 * time.Millisecond
	const warning = "still waiting for the Opengear's login prompt"
	const forwarding = "cannot listen on container port 22"
	for _, tc := range []struct{ first, marked, prompt bool }{
		{true, false, false}, {true, true, false}, {true, true, true}, {false, true, false},
	} {
		text := "Welcome\n"
		waitFor := forwarding
		if tc.prompt {
			text += "om2248-10g login: "
		} else if tc.first {
			waitFor = warning
		}
		env := booted
		if !tc.marked {
			env = fresh
		}
		dir, log, _, err := fakeRun(t, env, func(vm *vmdir.VM) {
			vm.NeverBooted, vm.AwaitingLogin = tc.first, tc.first
		}, fakeBoot{Say: text, WaitFor: waitFor, Poweroff: true})
		if err != nil {
			t.Fatalf("Run: %v\n%s", err, log)
		}
		// TestMain makes each bind fail, so the log shows the attempt.
		for _, port := range []string{"443", "22"} {
			if strings.Contains(log, "cannot listen on container port "+port) != (tc.prompt || !tc.first) {
				t.Fatalf("boot %+v, port %s: %s", tc, port, log)
			}
		}
		vm, err := vmdir.Load(dir)
		waiting := tc.first && !tc.prompt
		// A slow prompt can trigger the warning, but not after login.
		messages := log
		if tc.prompt {
			_, messages, _ = strings.Cut(log, forwarding)
		}
		// Older runners refuse the VM until its first login prompt.
		if err != nil || vm.AwaitingLogin != waiting || (vm.Schema == vmdir.SetupSchema) != waiting || strings.Contains(messages, warning) != waiting {
			t.Fatalf("boot %+v: want awaiting login, the setup schema and warning %t, load: %v\n%s", tc, waiting, err, log)
		}
		// Its fresh disk, restored for this run, stays until the prompt.
		_, err = os.Stat(filepath.Join(dir, vmdir.TmpDir, setupDir))
		if strings.Contains(log, "starting again on a fresh disk") != tc.first || errors.Is(err, os.ErrNotExist) == waiting {
			t.Fatalf("boot %+v: the fresh disk: %v\n%s", tc, err, log)
		}
		if s, err := vmdir.ReadStatus(dir); err != nil || s.Access != nil || s.Login != "" || s.State != vmdir.StateStopped {
			t.Fatalf("after poweroff: %+v, %v", s, err)
		}
	}
}

func TestSetupWaitsForLoginAcrossReboots(t *testing.T) {
	saved := promptWarning
	t.Cleanup(func() { promptWarning = saved })
	promptWarning = 10 * time.Millisecond
	const prompt = "om2248-10g login: \nogvm-0123456789abcdef01234567 started\n"
	dir, log, qemu, err := fakeRun(t, fresh, pendingSetup,
		fakeBoot{Say: kernelSays, WaitFor: "still waiting for the Opengear's login prompt", Write: true},
		fakeBoot{Say: prompt, WaitFor: "running the USB setup script"},
		fakeBoot{Say: prompt + "ogvm-0123456789abcdef01234567 factory\n", WaitFor: "cannot listen on container port 22", Poweroff: true})
	if err != nil || !strings.Contains(log, "still waiting for the Opengear's login prompt; check the console or ") ||
		!strings.Contains(log, "its disk changed during the boot") || strings.Count(log, "platypus_0 keeps its trial; starting it again") != 1 ||
		strings.Count(log, "running the USB setup script") != 2 || strings.Count(qemu, "device_add") != 2 || !strings.Contains(qemu, "device_add on boot 2") ||
		!strings.Contains(qemu, "device_add on boot 3") || !strings.Contains(qemu, "device_del on boot 3") ||
		strings.Count(log, "cannot listen on container port 443") != 1 || strings.Count(log, "cannot listen on container port 22") != 1 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	vm, err := vmdir.Load(dir)
	if err != nil || !vm.Provisioning.Complete || !vm.Provisioning.FactoryPassword {
		t.Fatalf("after reboot: %+v, %v", vm, err)
	}
}

func pendingSetup(vm *vmdir.VM) {
	vm.Schema, vm.NeverBooted = vmdir.SetupSchema, true
	vm.Provisioning = vmdir.Provisioning{Hostname: "lab", FactoryPassword: true}
}

func TestMountedUSBWaitsForSetup(t *testing.T) {
	saved, warning := containerUSB, promptWarning
	t.Cleanup(func() { containerUSB, promptWarning = saved, warning })
	containerUSB, promptWarning = t.TempDir(), 30*time.Millisecond
	const plugged = "plugged in the USB stick from /usb"
	// No stick during a slow first boot. Then wait for automatic setup
	// to finish. On a later boot the console may have been disabled.
	dir, log, qemu, err := fakeRun(t, fresh, pendingSetup,
		fakeBoot{Say: kernelSays, WaitFor: "still waiting for the Opengear's login prompt", Write: true},
		fakeBoot{Say: "om2248-10g login: \nogvm-0123456789abcdef01234567 complete\n", WaitFor: plugged, MarkGood: true},
		fakeBoot{Say: kernelSays, WaitFor: plugged, Poweroff: true})
	before, after, unplugged := strings.Cut(qemu, "device_del on boot 2")
	if err != nil || !unplugged || strings.Contains(before, "device_add on boot 1") || strings.Count(before, "device_add") != 1 ||
		!strings.Contains(before, `"drive":"setup"`) || strings.Count(after, `"drive":"stick"`) != 2 ||
		strings.Count(log, plugged) != 2 || strings.Count(log, "no console login prompt on this boot") != 1 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	if copies, err := filepath.Glob(filepath.Join(dir, vmdir.TmpDir, "boot-usb-*")); err != nil || len(copies) != 0 {
		t.Fatalf("left USB copies: %v, %v", copies, err)
	}

	// A failed setup can leave the slot unmarked. A later boot still
	// gets the data stick, but must not open the forwarded ports.
	_, log, qemu, err = fakeRun(t, fresh, func(vm *vmdir.VM) {
		pendingSetup(vm)
		vm.Provisioning.Failure = "import refused"
	}, fakeBoot{Say: kernelSays, WaitFor: plugged, Poweroff: true})
	if err != nil || !strings.Contains(qemu, `"drive":"stick"`) || strings.Contains(log, "cannot listen on container port") {
		t.Fatalf("after setup failure: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

func TestSetupReplyAtShutdown(t *testing.T) {
	const prompt = "om2248-10g login: \n"
	const marker = "ogvm-0123456789abcdef01234567 "
	for _, tc := range []struct {
		boot    fakeBoot
		failure string
	}{
		{fakeBoot{Say: prompt, AfterQMP: marker + "started\n" + marker + "failed bad setting\n"}, "bad setting; correct the settings and create a new VM"},
		{fakeBoot{Say: prompt + marker + "started\n" + marker + "complete\n", ResetOnUnplug: true, Hang: true}, ""},
	} {
		dir, log, qemu, err := fakeRun(t, fresh, pendingSetup, tc.boot, fakeBoot{Say: "Welcome\n", Poweroff: true})
		// Opening this pending VM restored its disk once, not again at reset.
		if err != nil || strings.Count(log, "starting again on a fresh disk") != 1 || strings.Count(qemu, "launch ") != 2 ||
			strings.Count(log, "running the USB setup script") != 1 || strings.Index(log, "running the USB setup script") > strings.Index(log, "first boot: provisioning ") {
			t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
		}
		vm, err := vmdir.Load(dir)
		if err != nil || vm.Provisioning.Failure != tc.failure || vm.Provisioning.Complete != (tc.failure == "") {
			t.Fatalf("lost setup reply: %+v, %v", vm, err)
		}
	}
}

func TestSetupTimeoutRestartsWithoutTheStick(t *testing.T) {
	warning, timeout, limit := stickWarning, stickTimeout, setupLimit
	t.Cleanup(func() { stickWarning, stickTimeout, setupLimit = warning, timeout, limit })
	stickWarning, setupLimit = 10*time.Millisecond, 100*time.Millisecond
	for _, tc := range []struct {
		output, reason string
		timeout        time.Duration
	}{
		{"", "did not run the USB setup script", 100 * time.Millisecond},
		{"\nogvm-0123456789abcdef01234567 started\n", "started but did not report its result", time.Hour},
	} {
		stickTimeout = tc.timeout
		dir, log, qemu, err := fakeRun(t, fresh, pendingSetup,
			fakeBoot{Say: "om2248-10g login: " + tc.output, Hang: true},
			fakeBoot{Say: "om2248-10g login: ", WaitFor: "console only: sign in as root", Poweroff: true})
		// The stick stays in once ogvm knows that the script has started.
		if err != nil || !strings.Contains(qemu, "device_add on boot 1") || strings.Contains(qemu, "after the setup script started") ||
			strings.Contains(qemu, "device_add on boot 2") || strings.Count(qemu, "launch ") != 2 ||
			strings.Contains(log, "cannot listen on container port") ||
			!strings.Contains(log, "create a new VM with CPU to spare") || strings.Contains(log, "correct the settings") ||
			!strings.Contains(log, "the guest powered off") {
			t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
		}
		vm, err := vmdir.Load(dir)
		if err != nil || vm.Provisioning.Pending() || !strings.Contains(vm.Provisioning.Failure, tc.reason) {
			t.Fatalf("after timeout: %+v, %v", vm, err)
		}
	}
}

// Firmware before version 26 can miss the setup stick, so it is plugged in
// again until the script starts, even after QEMU has refused it. If QEMU
// refuses it every time, there is no stick left to unplug in the end.
func TestSetupStickIsPluggedInAgain(t *testing.T) {
	warning := stickWarning
	t.Cleanup(func() { stickWarning = warning })
	stickWarning = 10 * time.Millisecond
	for _, boot := range []fakeBoot{{SetupOnPlug: 5, RefusePlugs: 1}, {SetupOnPlug: 2, RefusePlugs: 1000}} {
		boot.Say, boot.WaitFor, boot.Poweroff = "om2248-10g login: ", "cannot listen on container port 22", true
		dir, log, qemu, err := fakeRun(t, fresh, pendingSetup, boot)
		if err != nil || !strings.Contains(log, "warning: could not plug in the setup stick again") || strings.Contains(qemu, "not plugged in") {
			t.Fatalf("script on plug-in %d: Run: %v\nlog:\n%s\nQEMU:\n%s", boot.SetupOnPlug, err, log, qemu)
		}
		if vm, err := vmdir.Load(dir); err != nil || !vm.Provisioning.Complete {
			t.Fatalf("script on plug-in %d: after setup: %+v, %v", boot.SetupOnPlug, vm, err)
		}
	}
	// Later firmware is just slow.
	_, log, qemu, err := fakeRun(t, fresh, func(vm *vmdir.VM) {
		pendingSetup(vm)
		vm.Firmware.Version = "26.08.2"
	}, fakeBoot{Say: "om2248-10g login: ", WaitFor: "still waiting for the Opengear to run the USB setup script", Poweroff: true})
	if err != nil || strings.Count(qemu, "device_") != 1 {
		t.Fatalf("26.08.2: Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

func TestMissedStick(t *testing.T) {
	started := make(chan struct{}, 1)
	if !missedStick("25.11.9", started) || missedStick("26.08.2", started) {
		t.Fatal("only firmware before version 26 can miss the stick")
	}
	started <- struct{}{}
	if missedStick("25.11.9", started) {
		t.Fatal("missed the stick, though the script has just started")
	}
}

// A VM that last used another QEMU build, here the other platform's, runs on
// this ogvm's, which it records before the guest starts, once; its BIOS is
// still its own.
func TestAVMRunsOnThisOgvmsQEMU(t *testing.T) {
	var build string
	dir, log, qemu, err := fakeRun(t, booted, func(vm *vmdir.VM) {
		build = vm.Assets.QEMU
		vm.Assets.QEMU, vm.Assets.QEMUManifestSHA256 = otherBuild.ID, otherBuild.ManifestSHA256
	}, fakeBoot{Say: "Welcome\n", MarkGood: true}, fakeBoot{Say: "Welcome\n", Poweroff: true})
	want := "running on this ogvm's QEMU build " + build + "; the VM last used " + otherBuild.ID
	if err != nil || strings.Count(log, want) != 1 || strings.Count(qemu, "launch") != 2 || strings.Count(qemu, "cont, tpm_initialized true, qemu "+build) != 2 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	vm, err := vmdir.Load(dir)
	if err != nil || vm.Assets.QEMU != build || vm.Assets.QEMUManifestSHA256 != pinnedAssets().CurrentQEMU(model.OM2200).ManifestSHA256 {
		t.Fatalf("vm.json: %+v, %v", vm, err)
	}
	if status, err := vmdir.ReadStatus(dir); err != nil || status.QEMU != build {
		t.Fatalf("status: %+v, %v", status, err)
	}
	// A BIOS this ogvm's store does not have is still an error.
	_, log, qemu, err = fakeRun(t, booted, func(vm *vmdir.VM) { vm.Assets.BIOSSHA256 = strings.Repeat("1", 64) }, fakeBoot{Poweroff: true})
	if err == nil || !strings.Contains(err.Error(), "does not have the BIOS "+strings.Repeat("1", 64)+": ") ||
		!strings.Contains(err.Error(), "this VM needs an ogvm whose asset store has it") || strings.Contains(qemu, "launch") {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

func TestTheTPMIsRecordedBeforeTheGuestStarts(t *testing.T) {
	// A new VM.
	dir, log, qemu, err := fakeRun(t, fresh, func(vm *vmdir.VM) { vm.TPMInitialized, vm.NeverBooted = false, true }, fakeBoot{Say: "Welcome\n", Poweroff: true})
	if err != nil || !strings.Contains(qemu, "cont, tpm_initialized true") {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	if vm, err := vmdir.Load(dir); err != nil || !vm.TPMInitialized {
		t.Fatalf("vm.json: %v", err)
	}
	// Without a state made, the guest does not start.
	t.Setenv("OGVM_FAKE_TPM_NO_STATE", "1")
	_, log, qemu, err = fakeRun(t, fresh, func(vm *vmdir.VM) { vm.TPMInitialized, vm.NeverBooted = false, true }, fakeBoot{Poweroff: true})
	if err == nil || !strings.Contains(err.Error(), "the software TPM started, but made no state") || strings.Contains(qemu, "cont") {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
}

func TestTPMStateGoneDuringABootLeavesTheDisk(t *testing.T) {
	dir, log, qemu, err := fakeRun(t, booted, nil, fakeBoot{Say: "Welcome\n", Write: true, RemoveTPM: true})
	if err == nil || !strings.Contains(err.Error(), "Restore the TPM state that matches the disk") || strings.Count(qemu, "launch") != 1 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	// The attempt record stays, for recovery once the state is back.
	if _, err := os.Stat(filepath.Join(dir, vmdir.TmpDir, "attempt.json")); err != nil {
		t.Fatalf("no attempt record: %v", err)
	}
	// And the disk as the attempt left it: platypus_0 on trial.
	if env := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile)); env["platypus_0_TRY"] != "1" || env["platypus_0_BOOTED"] != "0" {
		t.Fatalf("the GRUB environment: %v", env)
	}
}

// grubEnvironment reads the GRUB environment of the disk at path.
func grubEnvironment(t *testing.T, path string) map[string]string {
	t.Helper()
	ctx := context.Background()
	raw := filepath.Join(t.TempDir(), "boot.raw")
	if _, err := tool.Run(ctx, nil, 0, "qemu-img", "dd", "-f", "qcow2", "-O", "raw", "bs=1048576",
		fmt.Sprintf("skip=%d", model.BootStart/2048), fmt.Sprintf("count=%d", (model.BootStart+model.BootSectors)/2048),
		"if="+path, "of="+raw); err != nil {
		t.Fatal(err)
	}
	out, err := tool.Run(ctx, nil, 0, "debugfs", "-R", "cat /grub/grubenv", raw)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(k, "#") {
			env[k] = v
		}
	}
	return env
}

// attempted reports whether the VM in dir has a boot attempt recorded, which
// the next start recovers, and whether the guest may have run in it.
func attempted(t *testing.T, dir string) (recorded, started bool) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, vmdir.TmpDir, "attempt.json"))
	if os.IsNotExist(err) {
		return false, false
	}
	var a struct {
		Started bool `json:"started"`
	}
	if err != nil || json.Unmarshal(data, &a) != nil {
		t.Fatalf("the attempt record %q: %v", data, err)
	}
	return true, a.Started
}

// installed is a GRUB environment with platypus_0 newly installed, on its
// trial, and platypus_1 booted.
var installed = map[string]string{"ORDER": "platypus_0 platypus_1",
	"platypus_0_OK": "1", "platypus_0_TRY": "0", "platypus_0_BOOTED": "0",
	"platypus_1_OK": "1", "platypus_1_TRY": "0", "platypus_1_BOOTED": "1"}

// The boot's cleanup disposes of its attempt by how the boot ended: one test
// for each way.

func TestARefusedStartRestoresTheAttempt(t *testing.T) {
	// The guest never ran: a new slot keeps its trial.
	for _, env := range []map[string]string{booted, installed} {
		dir, log, qemu, err := fakeRun(t, env, nil, fakeBoot{RefuseCont: true})
		if err == nil || !strings.Contains(err.Error(), "the guest cannot start") || strings.Count(qemu, "launch") != 1 {
			t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
		}
		got := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
		if recorded, _ := attempted(t, dir); !maps.Equal(got, env) || recorded {
			t.Fatalf("the GRUB environment %v, want %v; attempt recorded %v", got, env, recorded)
		}
	}
}

func TestACrashUnwindsTheAttempt(t *testing.T) {
	// An established slot's boot is undone; a new slot's trial is not, as
	// on hardware: the next boot falls back.
	for _, c := range []struct {
		env, want map[string]string
	}{
		{booted, booted},
		{installed, with(installed, "platypus_0_TRY", "1")},
	} {
		dir, log, qemu, err := fakeRun(t, c.env, nil, fakeBoot{Say: "Welcome\n", Crash: true})
		if err == nil || !strings.Contains(err.Error(), "QEMU exited unexpectedly") || strings.Count(qemu, "launch") != 1 {
			t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
		}
		got := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
		if recorded, _ := attempted(t, dir); !maps.Equal(got, c.want) || recorded {
			t.Fatalf("the GRUB environment %v, want %v; attempt recorded %v", got, c.want, recorded)
		}
	}
}

func TestAStartWithoutAReplyUnwindsTheAttempt(t *testing.T) {
	// The guest may have run: unwound, as after a crash. An established
	// slot's boot is undone; a new slot's trial stays used.
	for _, c := range []struct {
		env, want map[string]string
	}{
		{booted, booted},
		{installed, with(installed, "platypus_0_TRY", "1")},
	} {
		dir, log, qemu, err := fakeRun(t, c.env, nil, fakeBoot{Say: "Welcome\n", ContNoReply: true})
		if err == nil || strings.Count(qemu, "launch") != 1 || !strings.Contains(qemu, "cont without a reply") {
			t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
		}
		got := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
		if recorded, _ := attempted(t, dir); !maps.Equal(got, c.want) || recorded {
			t.Fatalf("the GRUB environment %v, want %v; attempt recorded %v", got, c.want, recorded)
		}
	}
}

func TestAHostStopLeavesTheAttemptForTheNextStart(t *testing.T) {
	dir, log, qemu, err := fakeRun(t, booted, nil, fakeBoot{Say: "Welcome\n", Hang: true})
	if err != nil || strings.Count(qemu, "launch") != 1 {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	// As started: the next start unwinds it.
	env := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
	if recorded, started := attempted(t, dir); env["platypus_0_TRY"] != "1" || !recorded || !started {
		t.Fatalf("the GRUB environment %v, attempt recorded %v, started %v", env, recorded, started)
	}
}

func TestAPoweroffSettlesTheAttempt(t *testing.T) {
	// Even a quiet poweroff without a disk write is not a restart.
	dir, log, qemu, err := fakeRun(t, onlyFirst, nil, fakeBoot{Say: kernelSays, Poweroff: true})
	if recorded, _ := attempted(t, dir); err != nil || recorded {
		t.Fatalf("Run: %v, attempt recorded %v\nlog:\n%s\nQEMU:\n%s", err, recorded, log, qemu)
	}
	// As the guest left it: it did not mark the slot.
	if env := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile)); !maps.Equal(env, with(onlyFirst, "platypus_0_TRY", "1", "platypus_0_BOOTED", "0")) {
		t.Fatalf("the GRUB environment %v", env)
	}
}

func TestTwoFailedBootsUseUpBothSlots(t *testing.T) {
	failing := fakeBoot{Say: kernelSays, Write: true}
	dir, log, qemu, err := fakeRun(t, booted, nil, failing, failing, fakeBoot{Say: "Welcome\n", Poweroff: true})
	if err == nil || !strings.Contains(err.Error(), "no bootable slot") || strings.Count(qemu, "launch") != 2 ||
		!strings.Contains(log, "booting platypus_1") {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	// Both trials used up, and settled.
	want := with(booted, "platypus_0_TRY", "1", "platypus_0_BOOTED", "0", "platypus_1_TRY", "1", "platypus_1_BOOTED", "0")
	got := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
	if recorded, _ := attempted(t, dir); !maps.Equal(got, want) || recorded {
		t.Fatalf("the GRUB environment %v, want %v; attempt recorded %v", got, want, recorded)
	}
}

func TestThreeFailedFirstBootsStop(t *testing.T) {
	// Each retries the slot, which keeps its trial; the third stops. A VM
	// awaiting its first login prompt starts over on its fresh disk once
	// first, and again on its next start.
	failing := fakeBoot{Say: "Loading...\n"}
	for _, awaiting := range []bool{false, true} {
		boots, startsOver := []fakeBoot{failing, failing, failing}, 0
		if awaiting {
			boots, startsOver = append(boots, failing, failing, failing), 1
		}
		dir, log, qemu, err := fakeRun(t, fresh, func(vm *vmdir.VM) { vm.NeverBooted, vm.AwaitingLogin = true, awaiting },
			append(boots, fakeBoot{Say: "Welcome\n", Poweroff: true})...)
		if err == nil || !strings.Contains(err.Error(), "rebooted three times without marking its boot slot good") || strings.Count(qemu, "launch") != len(boots) ||
			strings.Contains(log, "booting platypus_1") || strings.Contains(err.Error(), "starts the first boot over on a fresh disk") != awaiting ||
			strings.Count(log, "restarted three times before its first login prompt; starting again on a fresh disk") != startsOver {
			t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
		}
		// The trial kept, and settled.
		got := grubEnvironment(t, filepath.Join(dir, vmdir.DiskFile))
		if recorded, _ := attempted(t, dir); !maps.Equal(got, fresh) || recorded {
			t.Fatalf("the GRUB environment %v, want %v; attempt recorded %v", got, fresh, recorded)
		}
	}
}

// TestASlowFirstBootIsExplained checks that ogvm names the firmware's time
// limits as the likely reason when the guest restarts in the first boot of a
// VM, and only if it ran long enough for them.
func TestASlowFirstBootIsExplained(t *testing.T) {
	const reason = "setting up its configuration takes too long"
	for _, tc := range []struct {
		never, poweringOff bool
		ran                time.Duration
		want               bool
	}{
		{never: true, ran: configLimit, want: true},
		{never: true, ran: configLimit - 1},
		{ran: time.Hour},
		// A golden image, after its login prompt.
		{never: true, poweringOff: true, ran: time.Hour},
	} {
		m := &machine{vm: &vmdir.VM{NeverBooted: tc.never}, poweringOff: tc.poweringOff, ran: tc.ran}
		if got := m.slowFirstBoot(); strings.Contains(got, reason) != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
	saved := configLimit
	t.Cleanup(func() { configLimit = saved })
	configLimit = 1
	failing := fakeBoot{Say: "Loading...\n"}
	_, log, _, err := fakeRun(t, fresh, func(vm *vmdir.VM) { vm.NeverBooted = true }, failing, failing, failing)
	if err == nil || !strings.Contains(err.Error(), reason) || strings.Count(log, reason) != 2 {
		t.Fatalf("Run: %v\nlog:\n%s", err, log)
	}
}

func TestAGoodBootThenARebootStartsAgain(t *testing.T) {
	// The first boot of a VM: marked good, it is recorded as booted.
	dir, log, qemu, err := fakeRun(t, fresh, func(vm *vmdir.VM) { vm.NeverBooted = true },
		fakeBoot{Say: "Welcome\n", MarkGood: true}, fakeBoot{Say: "Welcome\n", Poweroff: true})
	if err != nil || !strings.Contains(log, "the guest rebooted; starting it again") || strings.Count(log, "booting platypus_0") != 2 ||
		strings.Contains(qemu, "marking good") {
		t.Fatalf("Run: %v\nlog:\n%s\nQEMU:\n%s", err, log, qemu)
	}
	if vm, err := vmdir.Load(dir); err != nil || vm.NeverBooted {
		t.Fatalf("vm.json: %+v, %v", vm, err)
	}
}

// with is env with the changes, pairs of a key and its value.
func with(env map[string]string, changes ...string) map[string]string {
	next := maps.Clone(env)
	for i := 0; i+1 < len(changes); i += 2 {
		next[changes[i]] = changes[i+1]
	}
	return next
}
