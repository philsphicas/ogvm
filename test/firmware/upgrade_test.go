package firmware_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// The download interruption needs both the guest's partial file and a
// request still held open by the peer.
func serveUpdate(t *testing.T, address, arch string) <-chan context.Context {
	t.Helper()
	bundle, err := os.ReadFile(filepath.Join(*fixtures, arch+"-2.0.0.raucb"))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", address+":8080")
	if err != nil {
		t.Fatal(err)
	}
	paused := make(chan context.Context, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/upgrade.raucb" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(bundle)))
		if r.URL.Query().Has("pause") {
			if _, err := w.Write(bundle[:len(bundle)/2]); err != nil {
				t.Errorf("serving the partial update: %v", err)
				return
			}
			paused <- r.Context()
			<-r.Context().Done()
			return
		}
		if _, err := w.Write(bundle); err != nil {
			t.Errorf("serving the update: %v", err)
		}
	})}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	return paused
}

func (g guest) checkBoot(t *testing.T, s *vmdir.Status, slot, version string) net.Conn {
	t.Helper()
	c := g.login(t, password)
	out := command(t, c, `echo "$slot" && cat /usr/version && uname -r && cat /proc/cmdline`)
	lines := strings.Split(out, "\n")
	show := strings.Join(strings.Fields(docker(t, "exec", g.id, "ogvm", "show")), " ")
	if s.Slot != slot || s.FirmwareVersion != version || len(lines) != 4 || lines[0] != slot || lines[1] != version ||
		!strings.Contains(" "+lines[3]+" ", " fixture.version="+version+" ") ||
		!strings.Contains(show, "Boot "+slot+", firmware "+version+" ") {
		t.Fatalf("want %s, firmware %s; status: %+v\nguest: %s\nshow: %s", slot, version, s, out, show)
	}
	release := lines[2]
	vm := g.metadata(t)
	if vm.Model == "CM8148-10G" {
		if got := command(t, c, "cat /proc/sys/kernel/randomize_va_space"); got != "1" {
			t.Fatalf("randomize_va_space = %s, want 1", got)
		}
		stack := command(t, c, `grep '\[stack\]$' /proc/self/maps | cut -d- -f1`)
		if start, err := strconv.ParseUint(stack, 16, 32); err != nil || start <= 0xb0000000 {
			t.Fatalf("stack starts at %q, want above 0xb0000000 for the 3G/1G split", stack)
		}
		features := strings.Fields(command(t, c, "grep '^Features' /proc/cpuinfo"))
		if !slices.Contains(features, "vfpv3") || !slices.Contains(features, "neon") ||
			slices.Contains(features, "vfpv4") || slices.Contains(features, "idiva") || slices.Contains(features, "idivt") {
			t.Fatalf("unexpected ARM CPU features: %v", features)
		}
		pins := assets.Pinned()
		releases := pins.KernelReleases()
		if len(releases) < 2 {
			t.Fatal("the CM upgrade needs two pinned kernel releases")
		}
		want := releases[len(releases)-2]
		if version == "2.0.0" {
			want = releases[len(releases)-1]
		}
		kernel, ok := pins.CurrentKernel(want)
		if !ok || release != want || vm.Assets.Kernels[want] != kernel.SHA256 {
			t.Fatalf("firmware %s: uname -r = %s, recorded kernels %v; want %s (%s)", version, release, vm.Assets.Kernels, want, kernel.SHA256)
		}
		t.Logf("%s, firmware %s: uname -r = %s", slot, version, release)
	} else if !strings.HasSuffix(release, "-fixture-"+version) {
		t.Fatalf("firmware %s: unexpected kernel %s", version, release)
	}
	return c
}

func (g guest) upgrade(t *testing.T, c net.Conn) net.Conn {
	t.Helper()
	command(t, c, "stage-update")
	s := g.reboot(t, c)
	if !strings.Contains(s.BootNote, "a trial") || s.OtherSlot == nil || s.OtherSlot.FirmwareVersion != "1.0.0" {
		t.Fatalf("expected the first trial of the new slot: %+v", s)
	}
	return g.checkBoot(t, s, "platypus_1", "2.0.0")
}

func TestUpgrade(t *testing.T) {
	if *fixtures == "" {
		t.Skip("use test/firmware/run.sh")
	}
	t.Parallel()
	for _, arch := range []string{"arm", "x86"} {
		refused(t, "not signed by a certificate that ogvm trusts", firmware(arch, "2.0.0")...)
	}
	for i, tc := range []struct{ arch, phase string }{
		{"arm", "upgrade"}, {"x86", "upgrade"},
		{"x86", "stop-download"}, {"x86", "stop-install"}, {"x86", "kill-install"},
		{"x86", "stop-reboot"}, {"x86", "stop-booting"},
	} {
		t.Run(tc.arch+"/"+tc.phase, func(t *testing.T) {
			t.Parallel()
			phase := tc.phase
			// Each scenario gets a new disk, a peer and its own subnet.
			peer := fmt.Sprintf("update%d", i)
			prefix := fmt.Sprintf("10.42.%d.", i)
			gateway, address := prefix+"1", prefix+"2"
			args := append(firmware(tc.arch, "1.0.0"), "--cap-add", "NET_ADMIN", "--device", "/dev/net/tun",
				"-e", "OGVM_NET3_ADDR="+address+"/30", "-e", "OGVM_NET3_GATEWAY="+gateway)
			g := start(t, t.TempDir(), args...)
			g.wire(t, "net3", peer, gateway+"/30")
			paused := serveUpdate(t, gateway, tc.arch)
			s := g.ready(t, "")
			c := g.checkBoot(t, s, "platypus_0", "1.0.0")
			switch phase {
			case "upgrade":
				c = g.upgrade(t, c)
				s = g.reboot(t, c)
				g.checkBoot(t, s, "platypus_1", "2.0.0")
			case "stop-download":
				exchange(t, c, "stage-update hold-download", "Fixture: partial download\r\n")
				select {
				case request := <-paused:
					if request.Err() != nil {
						t.Fatal("download ended before stopping the VM")
					}
				case <-time.After(10 * time.Second):
					t.Fatal("peer did not pause the download")
				}
			case "stop-install", "kill-install":
				exchange(t, c, "stage-update hold-install", "Fixture: writing the inactive slot\r\n")
			case "stop-reboot", "stop-booting":
				hold, marker := "hold-early", "Fixture: waiting before mounting the new root"
				if phase == "stop-booting" {
					hold, marker = "hold-late", "Fixture: waiting before marking the new slot good"
				}
				command(t, c, "stage-update "+hold)
				s = g.reboot(t, c)
				if s.Slot != "platypus_1" || s.FirmwareVersion != "2.0.0" {
					t.Fatalf("not trying the new slot: %+v", s)
				}
				g.waitSerial(t, "", marker)
			}
			if phase == "kill-install" {
				g.kill(t)
			} else {
				g.stop(t)
			}
			docker(t, "start", g.id)
			g.wire(t, "net3", peer, gateway+"/30")
			s = g.ready(t, s.RunID)
			if phase == "upgrade" {
				if s.BootNote != "" {
					t.Fatalf("not a normal boot: %s", s.BootNote)
				}
				g.checkBoot(t, s, "platypus_1", "2.0.0")
				return
			}
			c = g.checkBoot(t, s, "platypus_0", "1.0.0")
			other := s.OtherSlot
			if other == nil || other.Name != "platypus_1" {
				t.Fatalf("missing inactive slot: %+v", s)
			}
			switch phase {
			case "stop-download":
				if other.FirmwareVersion != "1.0.0" || s.BootNote != "" {
					t.Fatalf("download changed the boot slots: %+v", other)
				}
			case "stop-install", "kill-install":
				if other.FirmwareVersion != "" || !strings.Contains(other.State, "marked bad") {
					t.Fatalf("incomplete install not marked bad: %+v", other)
				}
			case "stop-reboot", "stop-booting":
				if other.FirmwareVersion != "2.0.0" || !strings.Contains(s.BootNote, "falling back: platypus_1") ||
					!strings.Contains(other.State, "did not finish") || !strings.Contains(docker(t, "logs", g.id), "stopped during platypus_1's first boot") {
					t.Fatalf("failed trial: %s, %+v", s.BootNote, other)
				}
			}
			g.upgrade(t, c)
		})
	}
}
