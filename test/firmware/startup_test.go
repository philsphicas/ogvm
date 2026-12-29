package firmware_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/vmdir"
)

func exampleConfig(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("examples/containerlab/startup-config.cfg")
	if err != nil {
		t.Fatal(err)
	}
	return regexp.MustCompile(`(?m)^VERSION=.*$`).ReplaceAllString(string(b), `VERSION="1.0.0"`)
}

func TestUSBManifest(t *testing.T) {
	if *fixtures == "" {
		t.Skip("use test/firmware/run.sh")
	}
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "stick")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
set -e
test ! -e setup.sh
test ! -e lost+found
ogcli --no-color import ./.config
ogcli update system/hostname 'hostname="fixture-lab"'
echo "Finished the user's USB script"
`
	for name, text := range map[string]string{"manifest.og": "script=start.sh\n", "start.sh": script, ".config": exampleConfig(t)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mount := dir + ":/usb:ro"
	refused(t, "/usb/manifest.og", "-v", mount, "-e", "OGVM_HOSTNAME=lab")
	// A bind mount can give a subdirectory of the stick another name.
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	refused(t, "separate folders", "-v", mount, "-v", nested+":/data", "-e", "OGVM_DIR=/data/new")
	refused(t, "console directory", "-v", mount, "-v", nested+":/consoles")
	refused(t, "console directory", "-v", mount, "--user", "1000:1000", "-e", "OGVM_CONSOLES=/usb/nested/ports")
	if err := os.Remove(nested); err != nil {
		t.Fatalf("VM preparation wrote into the USB folder: %v", err)
	}
	args := append(firmware("x86", "1.0.0"), "--network", "none", "-v", mount)
	g := launch(t, t.TempDir(), args...)
	// The login prompt does not mean the user's script has finished.
	g.waitSerial(t, "", "Finished the user's USB script")
	s := g.wait(t, "", "USB login advice", func(s *vmdir.Status) bool { return s.Access != nil && s.Login != "" })
	if s.Provisioning != "" || s.ProvisioningState != vmdir.ProvisioningOptedOut ||
		!s.Access.USBManifest || !strings.Contains(s.Login, "your USB stick") {
		t.Fatalf("unexpected status for a user's script: %+v", s)
	}
	c := g.login(t, "LabRoot-2026")
	if got := command(t, c, "hostname"); got != "fixture-lab" {
		t.Fatalf("hostname after USB setup: %s", got)
	}
}

func TestStartupConfig(t *testing.T) {
	if *fixtures == "" {
		t.Skip("use test/firmware/run.sh")
	}
	t.Parallel()
	good := exampleConfig(t) + "\n# fixture: interrupt\n"
	// Keep LabRoot-2026 but use explicit rounds. Operator still uses the default.
	const rootWithRounds = `users[0].hashed_password="$6$rounds=6500$ogvmLabRoot2026$sOvPUYBODpovjnZtwNzQuRtQPXdLSax8q6Xh/./V.9Ky42QnMPgV12fulH9LlBW6.5j.vmaItvJqN1DmTFmF/0"`
	good = regexp.MustCompile(`users\[0\]\.hashed_password="[^"]+"`).ReplaceAllLiteralString(good, rootWithRounds)
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(good)))
	path := filepath.Join(t.TempDir(), "startup.cfg")
	data := t.TempDir()
	launch := func(config string) guest {
		t.Helper()
		if err := os.WriteFile(path, []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
		args := append(firmware("x86", "1.0.0"), "--cap-add", "NET_ADMIN", "--device", "/dev/net/tun",
			"-v", path+":/startup.cfg:ro", "-e", "OGVM_STARTUP_CONFIG=/startup.cfg",
			"-e", "OGVM_NET3_ADDR=10.0.1.2/30", "-e", "OGVM_NET3_GATEWAY=10.0.1.1")
		return start(t, data, args...)
	}

	// A refusal must release the console without retrying a partial setup.
	g := launch(strings.Replace(good, "  enabled=true", "  enabled=maybe", 1))
	refused := func(s *vmdir.Status) bool {
		return s.ProvisioningState == vmdir.ProvisioningFailed && s.Access == nil && strings.Contains(s.Login, "console only")
	}
	refusal := g.wait(t, "", "an import refusal and console login", refused)
	vm := g.metadata(t)
	if !strings.Contains(refusal.Provisioning, "failed: applying the startup config: ") || !strings.Contains(refusal.Provisioning, "expected a boolean") ||
		vm.Provisioning.Complete || vm.Provisioning.Failure == "" || vm.Provisioning.StartupConfigApplied ||
		!strings.Contains(docker(t, "exec", g.id, "ogvm", "show"), "correct the settings and create a new VM") {
		t.Fatalf("unexpected import refusal: %s", refusal.Provisioning)
	}
	logs, err := filepath.Glob(filepath.Join(g.data, vmdir.LogsDir, "*-serial.log"))
	if err != nil || len(logs) != 1 {
		t.Fatalf("unexpected serial logs: %q, %v", logs, err)
	}
	serial, err := os.ReadFile(logs[0])
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"status": refusal.Provisioning, "log": docker(t, "logs", g.id), "serial log": string(serial)} {
		if !strings.Contains(text, "expected a boolean; line ") || strings.Contains(text, "$6$") {
			t.Errorf("the %s does not say where to look, or has a password hash:\n%s", name, text)
		}
	}
	command(t, g.login(t, password), `test ! -e /etc/net1 && test ! -e /etc/ogvm-before-startup-config`)
	g.stop(t)
	g = launch(good)
	g.wait(t, refusal.RunID, "the recorded refusal", func(s *vmdir.Status) bool {
		return refused(s) && s.Provisioning == refusal.Provisioning
	})
	g.stop(t)

	data = t.TempDir()
	g = launch(good)
	g.wire(t, "net1", "startup1", "10.1.1.1/24")
	partial := g.waitSerial(t, "", "Fixture: first address imported")
	ping(t, "startup1", "10.1.1.2")
	g.kill(t)
	vm = g.metadata(t)
	p := vm.Provisioning
	if p.StartupConfig != sum || p.StartupConfigApplied || p.Complete {
		t.Fatalf("missed the interruption: config %q, applied %t", p.StartupConfig, p.StartupConfigApplied)
	}
	docker(t, "start", g.id)
	g.wire(t, "net1", "startup1", "10.1.1.1/24")
	g.wire(t, "net2", "startup2", "")
	resumed := g.ready(t, partial.RunID)
	p = g.metadata(t).Provisioning
	if p.StartupConfig != sum || !p.StartupConfigApplied || resumed.StartupConfigPartial ||
		!strings.Contains(docker(t, "logs", g.id), "starting again on a fresh disk") {
		t.Fatal("did not restart the interrupted setup from a fresh disk")
	}
	if !strings.Contains(docker(t, "exec", g.id, "ogvm", "show"), "startup config applied (sha256 "+sum+")") {
		t.Fatal("show did not report the applied startup config")
	}
	check := func(g guest) {
		t.Helper()
		c := g.login(t, "LabRoot-2026")
		out := command(t, c, `ogcli get conns && ogcli get services/lldp && ip -4 addr show dev net1 && ip -4 addr show dev net3 && `+
			`ip -4 route show default && test ! -e /etc/ogvm-before-startup-config && test ! -e /tmp/ogvm-startup`)
		if strings.Count(out, `address="10.1.1.2"`) != 1 || !strings.Contains(out, "inet 10.1.1.2/24") || !strings.Contains(out, "enabled=true") ||
			!strings.Contains(out, "inet 10.0.1.2/30") || !strings.Contains(out, "via 10.0.1.1 dev net3") || g.metadata(t).ID != vm.ID {
			t.Fatalf("unexpected VM or startup config:\n%s", out)
		}
		exchange(t, c, "exit", "fixture-lab login: ")
		exchange(t, c, "root", "Password: ")
		if !strings.Contains(exchange(t, c, password, "fixture-lab login: "), "Login incorrect") {
			t.Fatal("the old password was not refused")
		}
		exchange(t, c, "operator", "Password: ")
		if !strings.Contains(exchange(t, c, "Operator-2026", "fixture-lab login: "), "operator authenticated") {
			t.Fatal("the imported user could not log in")
		}
	}
	check(g)
	ping(t, "startup1", "10.1.1.2")

	g.stop(t)
	log := docker(t, "logs", g.id)
	docker(t, "start", g.id)
	restarted := g.ready(t, resumed.RunID)
	check(g)
	if strings.Contains(strings.TrimPrefix(docker(t, "logs", g.id), log), "first boot:") {
		t.Fatal("restart repeated provisioning")
	}
	g.stop(t)
	g = launch(strings.Replace(good, "  enabled=true", "  enabled=false", 1))
	g.ready(t, restarted.RunID)
	check(g)
	log = docker(t, "logs", g.id)
	if !strings.Contains(log, "OGVM_STARTUP_CONFIG is ignored: first-boot provisioning was already done and applied the startup config sha256 "+sum) ||
		strings.Contains(log, "first boot:") || g.metadata(t).Provisioning.StartupConfig != sum {
		t.Fatal("a changed config was not ignored on the provisioned VM")
	}
}
