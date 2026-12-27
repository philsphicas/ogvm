package firmware_test

import (
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

func (g guest) joinLAN(t *testing.T, peer string) {
	t.Helper()
	g.wire(t, "net3", peer, "")
	host(t, "ip", "link", "set", peer, "master", "golden")
}

// Read the serial and MAC from the virtual hardware. Check that the
// guest's key check and reload saw the new files, not the golden ones.
func (g guest) identity(t *testing.T, c net.Conn, golden *vmdir.VM) [6]string {
	t.Helper()
	vm := g.metadata(t)
	if vm.Clone == nil || vm.Clone.InstanceID != golden.ID || !vm.Provisioning.IdentityRegenerated ||
		vm.Serial() == golden.Serial() || vm.MAC(2) == golden.MAC(2) {
		t.Fatal("clone did not get its own identity")
	}
	out := command(t, c, `cmp /etc/ssh/ssh_host_ed25519_key.pub /tmp/active.pub && `+
		`cmp /etc/config/cert/default.cert.pem /tmp/active.cert && `+
		`cat /sys/class/dmi/id/product_serial /sys/class/net/net3/address /etc/machine-id && `+
		`ssh-keygen -lf /etc/ssh/ssh_ca.pub && `+
		`ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub && `+
		`openssl x509 -noout -fingerprint -sha256 -in /etc/config/cert/default.cert.pem`)
	lines := strings.Split(out, "\n")
	if len(lines) != 6 || lines[0] != vm.Serial() || lines[1] != vm.MAC(2) || len(lines[2]) != 32 ||
		lines[3] == "" || lines[4] == "" || lines[5] == "" {
		t.Fatalf("clone identity: %q", lines)
	}
	return [6]string(lines)
}

func TestGolden(t *testing.T) {
	if *fixtures == "" {
		t.Skip("use test/firmware/run.sh")
	}
	t.Parallel()
	dir := t.TempDir()
	binary := *fixtures + "/ogvm:/usr/local/bin/ogvm:ro"
	args := append(firmware("x86", "1.0.0"), "-v", binary, "-v", dir+":/data", "-e", "OGVM_GOLDEN_MAKE=1", "-e", "OGVM_MEMORY=2048")
	maker := run(t, publish(args)...)
	guest{id: maker, data: dir}.checkClosed(t, func(s *vmdir.Status) bool {
		return s.State == vmdir.StateStopped
	})
	if exit := docker(t, "wait", maker); exit != "0" {
		t.Fatalf("making golden image: exit %s", exit)
	}
	base, err := vmdir.Load(dir)
	if err != nil || base.Golden == nil || base.Golden.State != vmdir.GoldenMade {
		t.Fatalf("golden image not made: %v", err)
	}
	show := docker(t, "run", "--rm", "--network", "none", "--entrypoint", "ogvm",
		"-v", binary, "-v", dir+":/data:ro", *image, "show", "/data")
	if !strings.Contains(strings.Join(strings.Fields(show), " "), "Golden image made ") {
		t.Fatalf("ogvm show did not report the golden image: %s", show)
	}
	sum := func(name string) string {
		t.Helper()
		hash, _, err := fsutil.HashRegular(filepath.Join(dir, name), 1<<40)
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	metadata := sum(vmdir.VMFile)
	unchanged := func() {
		t.Helper()
		if sum(vmdir.VMFile) != metadata || sum(vmdir.DiskFile) != base.Golden.DiskSHA256 ||
			sum(filepath.Join(vmdir.TPMDir, vmdir.TPMStateFile)) != base.Golden.TPMSHA256 {
			t.Fatal("golden image changed")
		}
	}
	refused(t, "is a golden image, which never runs", "-v", binary, "-v", dir+":/data:ro", "--device", "/dev/kvm")
	args = []string{"--device", "/dev/kvm", "-v", dir + ":/golden:ro", "-e", "OGVM_GOLDEN=/golden"}
	refused(t, "does not trust the VM's firmware signer", args...)
	unchanged()

	host(t, "ip", "link", "add", "golden", "type", "bridge")
	t.Cleanup(func() { host(t, "ip", "link", "del", "golden") })
	host(t, "ip", "addr", "add", "10.42.10.1/24", "dev", "golden")
	host(t, "ip", "link", "set", "golden", "up")
	serveUpdate(t, "10.42.10.1", "x86")
	args = append(args, "--cap-add", "NET_ADMIN", "--device", "/dev/net/tun", "-e", "OGVM_NET3_GATEWAY=10.42.10.1")
	c1 := start(t, t.TempDir(), append(args, "-e", "OGVM_NET3_ADDR=10.42.10.2/24")...)
	c2 := start(t, t.TempDir(), append(args, "-e", "OGVM_NET3_ADDR=10.42.10.3/24", "-e", "OGVM_CPUS=2")...)
	c1.joinLAN(t, "clone1")
	c2.joinLAN(t, "clone2")
	first, second := c1.ready(t, ""), c2.ready(t, "")
	if second.CPUs != 2 || second.CPUs == first.CPUs {
		t.Fatalf("clone CPU counts: %d, %d", first.CPUs, second.CPUs)
	}
	a := c1.checkBoot(t, first, "platypus_0", "1.0.0")
	b := c2.checkBoot(t, second, "platypus_0", "1.0.0")
	one, two := c1.identity(t, a, base), c2.identity(t, b, base)
	for i, field := range []string{"serial", "MAC", "machine ID", "SSH CA", "SSH key", "TLS certificate"} {
		if one[i] == two[i] {
			t.Fatalf("clones share a %s", field)
		}
	}
	command(t, a, "ping -c1 -W5 10.42.10.3")
	unchanged()

	c1.stop(t)
	docker(t, "start", c1.id)
	c1.joinLAN(t, "clone1")
	a = c1.checkBoot(t, c1.ready(t, first.RunID), "platypus_0", "1.0.0")
	if c1.identity(t, a, base) != one {
		t.Fatal("restart changed clone identity")
	}
	a = c1.upgrade(t, a)
	if c1.identity(t, a, base) != one || c2.identity(t, b, base) != two || command(t, b, "cat /usr/version") != "1.0.0" {
		t.Fatal("upgrade changed a clone's identity or affected the other clone")
	}
	command(t, b, "ping -c1 -W5 10.42.10.2")
	unchanged()
}
