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
)

var (
	image    = flag.String("image", "", "the normal ogvm image")
	fixtures = flag.String("fixtures", "", "test bundles and matching ogvm executable")
)

func docker(t *testing.T, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s%s", strings.Join(args, " "), err, out, stderr.String())
	}
	if args[0] == "logs" {
		out = append(out, stderr.Bytes()...)
	}
	return strings.TrimSpace(string(out))
}

func run(t *testing.T, args ...string) string {
	t.Helper()
	args = append([]string{"run", "-d", "--network", "none"}, args...)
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
	id := run(t, args...)
	exit := docker(t, "wait", id)
	if exit == "0" || !strings.Contains(docker(t, "logs", id), reason) {
		t.Fatalf("normal image: exit %s, want refusal: %s", exit, reason)
	}
}

func waitBoot(t *testing.T, dir, previous string) *vmdir.Status {
	t.Helper()
	for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		s, err := vmdir.ReadStatus(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if s.RunID == "" || s.RunID == previous {
			continue
		}
		if s.State == vmdir.StateFailed || s.State == vmdir.StateStopped || s.ProvisioningState == vmdir.ProvisioningFailed {
			t.Fatalf("%s: %s; provisioning: %s", s.State, s.Error, s.Provisioning)
		}
		if s.HeartbeatSeconds > 0 && time.Since(s.Updated) > 3*time.Duration(s.HeartbeatSeconds)*time.Second {
			t.Fatalf("no heartbeat since %s", s.Updated)
		}
		if s.State == vmdir.StateRunning && s.ProvisioningState == vmdir.ProvisioningComplete {
			return s
		}
	}
	t.Fatal("timed out waiting for a provisioned VM")
	return nil
}

func socket(t *testing.T, dir, name string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("unix", filepath.Join(dir, name+".sock"), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// The first boot's console belongs to provisioning. After the restart, log
// in ourselves: a status snapshot alone cannot show what the guest kept.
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
	for !bytes.HasSuffix(out.Bytes(), []byte(prompt)) {
		n, err := conn.Read(buf)
		if err != nil || out.Len() > 64*1024 {
			t.Fatalf("waiting for %q: %v\n%s", prompt, err, out.String())
		}
		out.Write(buf[:n])
	}
	return out.String()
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
	for _, board := range []struct{ model, arch string }{{"CM8148-10G", "arm"}, {"OM2248-10G", "x86"}} {
		t.Run(board.model, func(t *testing.T) {
			bundle := filepath.Join(*fixtures, board.arch+"-1.0.0.raucb")
			args := []string{"-v", bundle + ":/fixture.raucb:ro", "-e", "OGVM_FIRMWARE=/fixture.raucb", "-e", "OGVM_MODEL=" + board.model}
			if board.arch == "x86" {
				args = append(args, "--device", "/dev/kvm")
			}
			refused(t, "not signed by a certificate that ogvm trusts", args...)

			data, ports := t.TempDir(), t.TempDir()
			args = append(args, "-v", *fixtures+"/ogvm:/usr/local/bin/ogvm:ro", "-v", data+":/data",
				"-v", ports+":/ports", "-e", "OGVM_CONSOLES=/ports", "-e", "OGVM_MEMORY=2048",
				"-e", "OGVM_HOSTNAME=fixture-lab", "-e", "OGVM_ROOT_PASSWORD=GuestDemo123",
				"-e", "OGVM_NET1_ADDR=10.1.1.2/24", "-e", "OGVM_NET3_ADDR=10.0.1.2/30", "-e", "OGVM_NET3_GATEWAY=10.0.1.1")
			id := run(t, args...)
			first := waitBoot(t, data, "")
			vm, err := vmdir.Load(data)
			if err != nil {
				t.Fatal(err)
			}
			if first.Boots != 1 || first.Slot != "platypus_0" || first.FirmwareVersion != "1.0.0" || !vm.Provisioning.Complete {
				t.Fatalf("unexpected first boot: %+v", first)
			}
			echoPorts(t, ports)
			docker(t, "stop", id)
			if exit := docker(t, "wait", id); exit != "0" {
				t.Fatalf("stop: exit %s", exit)
			}
			// Saved VMs don't need their original bundle. Their signer must
			// be checked too, before the runner changes anything.
			refused(t, "does not trust the VM's firmware signer", "-v", data+":/data")
			log := docker(t, "logs", id)
			docker(t, "start", id)
			next := waitBoot(t, data, first.RunID)
			if next.Boots != 1 || next.Slot != first.Slot || next.FirmwareVersion != first.FirmwareVersion || next.BootNote != "" {
				t.Fatalf("unexpected second boot: %+v", next)
			}
			c := socket(t, ports, "console")
			defer c.Close()
			exchange(t, c, "", "fixture-lab login: ")
			exchange(t, c, "root", "Password: ")
			exchange(t, c, "GuestDemo123", "root@fixture-lab:~# ")
			out := exchange(t, c, `hostname; cat /usr/version; echo "$slot"; ip -4 addr show dev net1; ip -4 addr show dev net3; ip -4 route show default`, "~# ")
			for _, want := range []string{"\nfixture-lab\r\n1.0.0\r\nplatypus_0\r\n", "inet 10.1.1.2/24", "inet 10.0.1.2/30", "default via 10.0.1.1 dev net3"} {
				if !strings.Contains(out, want) {
					t.Fatalf("guest lacks %q:\n%s", want, out)
				}
			}
			saved, err := vmdir.Load(data)
			if err != nil {
				t.Fatal(err)
			}
			if vm.ID != saved.ID || strings.Contains(strings.TrimPrefix(docker(t, "logs", id), log), "first boot:") {
				t.Fatal("restart changed the VM's identity or repeated provisioning")
			}
		})
	}
}
