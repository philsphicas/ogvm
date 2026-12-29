// Package firmware_test exercises the container image with disposable guests.
package firmware_test

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/vmdir"
	"golang.org/x/sys/unix"
)

var (
	image    = flag.String("image", "", "the normal ogvm image")
	fixtures = flag.String("fixtures", "", "test bundles and matching ogvm executable")
)

func host(t *testing.T, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s%s", name, strings.Join(args, " "), err, out, stderr.String())
	}
	if name == "docker" && args[0] == "logs" {
		out = append(out, stderr.Bytes()...)
	}
	return strings.TrimSpace(string(out))
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	return host(t, "docker", args...)
}

// mountIDs reports whether the kernel, which containers share, gives mount
// IDs (Linux 5.8 and later); without them, ogvm does not say where a VM is
// kept.
func mountIDs() bool {
	var st unix.Statx_t
	return unix.Statx(unix.AT_FDCWD, "/", 0, unix.STATX_MNT_ID, &st) == nil && st.Mask&unix.STATX_MNT_ID != 0
}

func run(t *testing.T, args ...string) string {
	t.Helper()
	args = append([]string{"run", "-d"}, args...)
	id := docker(t, append(args, *image)...)
	t.Cleanup(func() {
		defer docker(t, "rm", "-fv", id)
		if t.Failed() {
			t.Log(docker(t, "logs", "--tail", "30", id))
		}
	})
	return id
}

func refused(t *testing.T, reason string, args ...string) {
	t.Helper()
	id := run(t, append(args, "--network", "none")...)
	exit := docker(t, "wait", id)
	if exit == "0" || !strings.Contains(docker(t, "logs", id), reason) {
		t.Fatalf("exit %s, want refusal: %s", exit, reason)
	}
}

func firmware(arch, version string) []string {
	bundle := filepath.Join(*fixtures, arch+"-"+version+".raucb")
	args := []string{"-v", bundle + ":/fixture.raucb:ro", "-e", "OGVM_FIRMWARE=/fixture.raucb"}
	if arch == "x86" {
		return append(args, "--device", "/dev/kvm", "-e", "OGVM_MODEL=OM2248-10G")
	}
	return append(args, "-e", "OGVM_MODEL=CM8148-10G")
}

const (
	password     = "GuestDemo123"
	prompt       = "root@fixture-lab:~# "
	guestTimeout = 3 * time.Minute
)

type guest struct {
	id, data, ports string
}

// start runs a guest with data mounted at /data, or with nothing mounted
// there if data is empty, so that its VM is kept in the container.
func start(t *testing.T, data string, args ...string) guest {
	t.Helper()
	return launch(t, data, append(args, "--network", "none", "-e", "OGVM_ROOT_PASSWORD="+password, "-e", "OGVM_HOSTNAME=fixture-lab")...)
}

func launch(t *testing.T, data string, args ...string) guest {
	t.Helper()
	ports := t.TempDir()
	if data != "" {
		args = append(args, "-v", data+":/data")
	}
	args = append(args, "-v", *fixtures+"/ogvm:/usr/local/bin/ogvm:ro",
		"-v", ports+":/ports", "-e", "OGVM_CONSOLES=/ports", "-e", "OGVM_MEMORY=2048")
	return guest{run(t, args...), data, ports}
}

// dir is the guest's VM directory as the host reads it: its mount, or for a
// VM kept in its container, a copy of its vm.json and status.json, taken
// from the container now, whether it is running or not.
func (g guest) dir(t *testing.T) string {
	t.Helper()
	if g.data != "" {
		return g.data
	}
	dir := t.TempDir()
	for _, name := range []string{vmdir.VMFile, vmdir.StatusFile} {
		// The runner replaces them while it runs, and docker cp could then
		// copy only a part. Until it writes them, there's nothing to copy.
		path := "/data/" + name
		data, err := exec.Command("docker", "exec", g.id, "cat", path).Output()
		if err == nil {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		} else if docker(t, "inspect", "-f", "{{.State.Running}}", g.id) == "false" {
			_ = exec.Command("docker", "cp", g.id+":"+path, dir).Run()
		}
	}
	return dir
}

func (g guest) metadata(t *testing.T) *vmdir.VM {
	t.Helper()
	vm, err := vmdir.Load(g.dir(t))
	if err != nil {
		t.Fatal(err)
	}
	return vm
}

func (g guest) wait(t *testing.T, previous, what string, ready func(*vmdir.Status) bool) *vmdir.Status {
	t.Helper()
	var last *vmdir.Status
	for end := time.Now().Add(guestTimeout); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		s, err := vmdir.ReadStatus(g.dir(t))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		last = s
		if s.RunID == "" || s.RunID == previous {
			continue
		}
		if s.HeartbeatSeconds > 0 && time.Since(s.Updated) > 3*time.Duration(s.HeartbeatSeconds)*time.Second {
			t.Fatalf("no heartbeat since %s", s.Updated)
		}
		if s.State == vmdir.StateRunning && ready(s) {
			return s
		}
		// A refusal is recorded before the console is released, and
		// visible on subsequent starts even before the VM runs.
		if s.State == vmdir.StateFailed || s.State == vmdir.StateStopped ||
			s.State == vmdir.StateRunning && s.ProvisioningState == vmdir.ProvisioningFailed && s.Login != "" {
			t.Fatalf("waiting for %s: %s: %s; provisioning: %s", what, s.State, s.Error, s.Provisioning)
		}
	}
	t.Fatalf("timed out waiting for %s: %+v", what, last)
	return nil
}

func (g guest) ready(t *testing.T, previous string) *vmdir.Status {
	t.Helper()
	return g.wait(t, previous, "login after provisioning", func(s *vmdir.Status) bool {
		return s.ProvisioningState == vmdir.ProvisioningComplete && s.Login != ""
	})
}

// Read only this boot's log.
func (g guest) waitSerial(t *testing.T, previous, marker string) *vmdir.Status {
	t.Helper()
	return g.wait(t, previous, marker, func(*vmdir.Status) bool {
		logs, err := filepath.Glob(filepath.Join(g.data, vmdir.LogsDir, "*-serial.log"))
		if err != nil || len(logs) == 0 {
			t.Fatalf("no serial log: %v", err)
		}
		b, err := os.ReadFile(logs[len(logs)-1])
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(b, []byte(marker))
	})
}

func (g guest) stop(t *testing.T) {
	t.Helper()
	docker(t, "stop", g.id)
	if exit := docker(t, "wait", g.id); exit != "0" || strings.Contains(docker(t, "logs", g.id), "ogvm: killing ") {
		t.Fatalf("did not stop cleanly: exit %s", exit)
	}
}

func (g guest) kill(t *testing.T) {
	t.Helper()
	docker(t, "kill", g.id)
	if exit := docker(t, "wait", g.id); exit != "137" {
		t.Fatalf("expected SIGKILL, got exit %s", exit)
	}
}

// Put one end of a veth straight into the container's network namespace,
// as containerlab does. The other end is the test's private peer.
func (g guest) wire(t *testing.T, port, peer, address string) {
	t.Helper()
	pid := docker(t, "inspect", "-f", "{{.State.Pid}}", g.id)
	host(t, "ip", "link", "add", peer, "mtu", "9500", "type", "veth", "peer", "name", port, "mtu", "9500", "netns", pid)
	if address != "" {
		host(t, "ip", "addr", "add", address, "dev", peer)
	}
	host(t, "ip", "link", "set", peer, "up")
}

func ping(t *testing.T, peer, address string) {
	t.Helper()
	// Wiring is asynchronous. With a deadline, iputils counts replies
	// rather than requests, so it retries until the first reply.
	host(t, "ping", "-I", peer, "-c", "1", "-w", "30", address)
}

func socket(t *testing.T, dir, name string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("unix", filepath.Join(dir, name+".sock"), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func exchange(t *testing.T, conn net.Conn, line, prompt string) string {
	t.Helper()
	if err := conn.SetDeadline(time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, line+"\r"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	buf := make([]byte, 1024)
	for {
		n, err := conn.Read(buf)
		if err != nil || out.Len() > 64*1024 {
			t.Fatalf("waiting for %q: %v\n%s", prompt, err, out.String())
		}
		out.Write(buf[:n])
		// The runner can publish "complete" just before releasing the
		// console. If it discarded our return, redraw the login prompt.
		if line == "" && bytes.Contains(out.Bytes(), []byte("the console is yours.")) {
			out.Reset()
			if _, err := io.WriteString(conn, "\r"); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if bytes.HasSuffix(out.Bytes(), []byte(prompt)) && !bytes.Contains(out.Bytes(), []byte("Waiting for USB setup")) {
			return out.String()
		}
	}
}

// A status snapshot alone cannot show what the guest kept. Use the real
// console after provisioning releases it, without running any login service.
func (g guest) login(t *testing.T, secret string) net.Conn {
	t.Helper()
	c := socket(t, g.ports, "console")
	t.Cleanup(func() { c.Close() })
	exchange(t, c, "", "fixture-lab login: ")
	exchange(t, c, "root", "Password: ")
	exchange(t, c, secret, prompt)
	exchange(t, c, "stty -echo", prompt)
	return c
}

func command(t *testing.T, c net.Conn, line string) string {
	t.Helper()
	out := exchange(t, c, line+`; printf '\nexit=%s\n' "$?"`, prompt)
	body, ok := strings.CutSuffix(out, "\r\nexit=0\r\n"+prompt)
	if !ok {
		t.Fatalf("guest command %q failed: %s", line, out)
	}
	return strings.TrimSpace(strings.ReplaceAll(body, "\r", ""))
}

func (g guest) reboot(t *testing.T, c net.Conn) *vmdir.Status {
	t.Helper()
	before := g.ready(t, "")
	if _, err := io.WriteString(c, "sync; reboot -f\r"); err != nil {
		t.Fatal(err)
	}
	c.Close()
	return g.wait(t, "", "a guest reboot", func(s *vmdir.Status) bool {
		return s.RunID == before.RunID && s.Boots == before.Boots+1
	})
}

func echoPorts(t *testing.T, dir string) {
	t.Helper()
	for n := 1; n <= 48; n++ {
		name := fmt.Sprintf("port%02d", n)
		c := socket(t, dir, name)
		want := name + "\r\n"
		got := make([]byte, len(want))
		if err := c.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		_, err := io.WriteString(c, want)
		if err == nil {
			_, err = io.ReadFull(c, got)
		}
		c.Close()
		if err != nil || string(got) != want {
			t.Fatalf("%s: echo %q: %v", name, got, err)
		}
	}
}

func TestBoot(t *testing.T) {
	if *fixtures == "" {
		t.Skip("use test/firmware/run.sh")
	}
	t.Parallel()
	for _, board := range []struct{ model, arch string }{{"CM8148-10G", "arm"}, {"OM2248-10G", "x86"}} {
		t.Run(board.model, func(t *testing.T) {
			args := firmware(board.arch, "1.0.0")
			refused(t, "not signed by a certificate that ogvm trusts", args...)

			args = append(args, "--cap-add", "NET_ADMIN", "--device", "/dev/net/tun",
				"-e", "OGVM_NET1_ADDR=10.2.1.2/24", "-e", "OGVM_NET2_ADDR=10.2.2.2/24",
				"-e", "OGVM_NET3_ADDR=10.2.3.2/30", "-e", "OGVM_NET3_GATEWAY=10.2.3.1")
			g := start(t, t.TempDir(), args...)
			g.firstLinks(t)
			first := g.ready(t, "")
			vm := g.metadata(t)
			if vm.Model != board.model || first.Boots != 1 || first.Slot != "platypus_0" || first.FirmwareVersion != "1.0.0" || !vm.Provisioning.Complete {
				t.Fatalf("unexpected first boot: %+v", first)
			}
			echoPorts(t, g.ports)
			if !t.Run("links", g.checkLinks) {
				return
			}
			g.stop(t)
			// Saved VMs don't need their original bundle. Their signer must
			// be checked too, before the runner changes anything.
			refused(t, "does not trust the VM's firmware signer", "-v", g.data+":/data")
			log := docker(t, "logs", g.id)
			// A bind of a host folder in a tmpfs, such as /tmp on some
			// hosts, is a tmpfs too.
			if mountIDs() && !strings.Contains(log, "/data is on a mount, so this VM is kept outside the container") && !strings.Contains(log, "/data is in a tmpfs") {
				t.Fatal("ogvm did not say the VM is kept in the mount")
			}
			docker(t, "start", g.id)
			next := g.ready(t, first.RunID)
			if next.Boots != 1 || next.Slot != first.Slot || next.FirmwareVersion != first.FirmwareVersion || next.BootNote != "" {
				t.Fatalf("unexpected second boot: %+v", next)
			}
			c := g.login(t, password)
			out := command(t, c, `hostname && cat /usr/version && echo "$slot" && ip -4 addr show dev net1 && ip -4 addr show dev net3 && ip -4 route show default`)
			for _, want := range []string{"fixture-lab\n1.0.0\nplatypus_0\n", "inet 10.2.1.2/24", "inet 10.2.3.2/30", "default via 10.2.3.1 dev net3"} {
				if !strings.Contains(out, want) {
					t.Fatalf("guest lacks %q:\n%s", want, out)
				}
			}
			if vm.ID != g.metadata(t).ID || strings.Contains(strings.TrimPrefix(docker(t, "logs", g.id), log), "first boot:") {
				t.Fatal("restart changed the VM's identity or repeated provisioning")
			}
			// After a restart the container can take links but has none yet.
			g.checkClosed(t, nil)
			g.wire(t, "net2", "peer2", "10.2.2.1/24")
			g.carrier(t, c, "net2", true, true)
			g.checkClosed(t, nil)
		})
	}
}

// As in the README's quick start: the bundle mounted at /firmware.raucb, no
// model, and nothing at /data. ogvm finds the bundle, creates the largest
// model of its platform, and keeps the VM in its container: it lasts
// through a stop and a start, and removing the container deletes it.
func TestQuickStart(t *testing.T) {
	if *fixtures == "" {
		t.Skip("use test/firmware/run.sh")
	}
	t.Parallel()
	g := launch(t, "", "--network", "none", "--device", "/dev/kvm", "-v", filepath.Join(*fixtures, "x86-1.0.0.raucb")+":/firmware.raucb:ro")
	ready := func(previous string) *vmdir.Status {
		return g.wait(t, previous, "factory login", func(s *vmdir.Status) bool { return s.Access != nil && s.Login != "" })
	}
	first := ready("")
	vm := g.metadata(t)
	log := docker(t, "logs", g.id)
	if first.Provisioning != "" || first.ProvisioningState != vmdir.ProvisioningOptedOut ||
		first.Access.InitialPassword != "default" || strings.Contains(log, "first boot:") {
		t.Fatalf("a VM without settings should keep the factory login: %+v\n%s", first, log)
	}
	if vm.Model != "OM2248-10G" || !strings.Contains(log, "OGVM_MODEL is not set, so the model is OM2248-10G") {
		t.Fatalf("ogvm did not create the largest model for the bundle: %s", vm.Model)
	}
	if mountIDs() && !strings.Contains(log, "/data is not a mount, so this VM is kept in the container") {
		t.Fatal("ogvm did not say the VM is kept in the container")
	}
	if out := docker(t, "exec", g.id, "ogvm", "show"); mountIDs() && !strings.Contains(out, "/data (in the container, so removing the container deletes this VM)") {
		t.Fatalf("ogvm show does not say where the VM is kept:\n%s", out)
	}
	// Nothing at /data either, such as a volume the image declares, which
	// would outlive the container.
	if mounts := docker(t, "inspect", "-f", "{{range .Mounts}}{{.Destination}} {{end}}", g.id); strings.Contains(" "+mounts+" ", " /data ") {
		t.Fatalf("the container has a mount at /data: %s", mounts)
	}
	// The fresh disk kept for a first boot stopped before it goes with the
	// first login prompt.
	if out := docker(t, "exec", g.id, "ls", "-A", "/data/tmp"); strings.Contains(out, "first-boot") {
		t.Fatalf("the fresh disk kept for the first boot is still there: %s", out)
	}
	g.stop(t)
	docker(t, "start", g.id)
	next := ready(first.RunID)
	if g.metadata(t).ID != vm.ID || next.Boots != 1 || strings.Contains(strings.TrimPrefix(docker(t, "logs", g.id), log), "first boot:") {
		t.Fatalf("a stop and a start did not continue the VM: %+v", next)
	}
}
