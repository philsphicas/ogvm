package vmdir

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/fsutil"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestInspect(t *testing.T) {
	for _, tc := range []struct {
		name       string
		files      []string
		want       State
		unexpected []string
	}{
		{"empty", nil, Empty, nil},
		{"lock and an empty lost+found", []string{LockFile, "lost+found/"}, Empty, nil},
		{"recovered files", []string{LockFile, "lost+found/x"}, Unrelated, []string{"lost+found"}},
		{"someone else's status.json", []string{StatusFile}, Unrelated, []string{StatusFile}},
		{"a directory named like the marker", []string{stagingMarker + "/x", "tmp/x"}, Unrelated, []string{stagingMarker, TmpDir}},
		{"staging", []string{LockFile, stagingMarker, DiskFile, "tpm/x", "logs/x"}, Staging, nil},
		{"only the marker", []string{stagingMarker}, Staging, nil},
		{"interrupted atomic writes", []string{".status.json.123", "." + stagingMarker + ".456"}, Empty, nil},
		{"a backup is not ogvm's", []string{".vm.json.backup"}, Unrelated, []string{".vm.json.backup"}},
		{"staging with an interrupted write", []string{stagingMarker, ".vm.json.789", "tmp/x"}, Staging, nil},
		{"complete", []string{VMFile, DiskFile, stagingMarker}, Complete, nil},
		{"ogvm's names but no marker", []string{DiskFile, "tmp/x"}, Unrelated, []string{DiskFile, TmpDir}},
		{"ogvm's names and a stranger", []string{DiskFile, "notes.txt"}, Unrelated, []string{DiskFile, "notes.txt"}},
		{"marker and a stranger", []string{stagingMarker, "notes.txt"}, Unrelated, []string{"notes.txt"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tc.files {
				if strings.HasSuffix(f, "/") {
					if err := os.MkdirAll(filepath.Join(dir, f), 0o700); err != nil {
						t.Fatal(err)
					}
					continue
				}
				touch(t, filepath.Join(dir, f))
			}
			got, unexpected, err := Inspect(dir)
			if err != nil || got != tc.want || !slices.Equal(unexpected, tc.unexpected) {
				t.Fatalf("got %v %v %v, want %v %v", got, unexpected, err, tc.want, tc.unexpected)
			}
		})
	}
}

func TestStagingLifecycle(t *testing.T) {
	dir := t.TempDir()
	lock, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	work, err := BeginStaging(dir)
	if err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(work, "bundle.raucb"))
	touch(t, filepath.Join(dir, DiskFile))
	if s, _, _ := Inspect(dir); s != Staging {
		t.Fatalf("state %v", s)
	}
	// Cleaning up keeps the lock, the directory and the marker, so an
	// interrupted cleanup is recognised too.
	if err := CleanStaging(dir); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if s, _, _ := Inspect(dir); s != Staging || len(entries) != 2 {
		t.Fatalf("state %v, %d entries after cleanup", s, len(entries))
	}
	if _, err := os.Lstat(filepath.Join(dir, LockFile)); err != nil {
		t.Fatal("cleanup removed the lock")
	}
	if _, err := BeginStaging(dir); err != nil {
		t.Fatal(err)
	}
	vm := testVM(t)
	if err := Commit(dir, vm); err == nil {
		t.Fatal("committed a VM without its disk")
	}
	touch(t, filepath.Join(dir, DiskFile))
	vm.Schema = 0
	if err := Commit(dir, vm); err == nil {
		t.Fatal("committed a vm.json this ogvm cannot read")
	}
	vm.Schema = Schema
	if err := Commit(dir, vm); err != nil {
		t.Fatal(err)
	}
	if s, _, _ := Inspect(dir); s != Complete {
		t.Fatalf("state %v after commit", s)
	}
	for _, name := range []string{stagingMarker, prepareDir} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("commit left %s", name)
		}
	}
	touch(t, filepath.Join(dir, ".vm.json.123"))
	if err := RemoveTemps(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".vm.json.123")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("RemoveTemps left a temporary file")
	}
}

func TestLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	first, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v", err)
	}
	first.Close()
	second, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
}

func TestLockShared(t *testing.T) {
	dir := t.TempDir()
	if _, err := LockShared(dir); err == nil {
		t.Fatal("created a lock")
	}
	exclusive, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockShared(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("shared while held: %v", err)
	}
	exclusive.Close()
	// Read-only, as a golden image typically is.
	if err := os.Chmod(filepath.Join(dir, LockFile), 0o400); err != nil {
		t.Fatal(err)
	}
	first, err := LockShared(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := LockShared(dir)
	if err != nil {
		t.Fatalf("second shared: %v", err)
	}
	defer second.Close()
	if err := os.Chmod(filepath.Join(dir, LockFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Lock(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("exclusive while shared: %v", err)
	}
	fifo := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(fifo, LockFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := LockShared(fifo); err == nil {
		f.Close()
		t.Fatal("took a FIFO")
	}
}

// testCert is a self-signed certificate and its pin.
func testCert(t *testing.T) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return string(bundle.EncodeCertificate(cert)), bundle.CertPin(cert)
}

func testVM(t *testing.T) *VM {
	t.Helper()
	sum := strings.Repeat("ab", 32)
	pem, pin := testCert(t)
	return &VM{Schema: Schema, ID: "0123456789abcdef01234567", Created: time.Unix(0, 0).UTC(), CreatedBy: "ogvm test",
		Model: "OM2248-10G", Platform: "om2200",
		Firmware:  Firmware{Version: "25.11.9", BundleSHA256: sum, SignerSHA256: pin, SignerCertificate: pem},
		Assets:    Assets{QEMU: "9.2.4-0123456789ab", QEMUManifestSHA256: sum, BIOSSHA256: sum},
		Resources: &Resources{CPUs: 4, MemoryMiB: 8192}}
}

func TestVMRoundTrip(t *testing.T) {
	dir := t.TempDir()
	vm := testVM(t)
	vm.Provisioning = Provisioning{Complete: true, FactoryPassword: true, Addresses: []Address{
		{Port: "net3", Address: "10.0.1.2/30", Gateway: "10.0.1.1"}, {Port: "net1", Address: "172.16.0.5/24"}}}
	vm.Resources.MemoryMiB = 3072
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != vm.ID || !reflect.DeepEqual(got.Provisioning, vm.Provisioning) || !reflect.DeepEqual(got.Assets, vm.Assets) || *got.Resources != *vm.Resources {
		t.Fatalf("got %+v", got)
	}
	for _, bad := range [][]Address{
		{{Port: "net1", Address: "10.0.1.2"}},
		{{Port: "eth1", Address: "10.0.1.2/30"}},
		{{Port: "net4", Address: "10.0.1.2/30"}},
		{{Port: "net1", Address: "10.0.0.0/24"}},
		{{Port: "net1", Address: "10.0.1.2/30", Gateway: "fe80::1"}},
		{{Port: "net1", Address: "10.0.1.2/30", Gateway: "10.0.2.1"}},
		{{Port: "net1", Address: "10.0.1.2/30"}, {Port: "net1", Address: "10.0.2.2/30"}},
		{{Port: "net1", Address: "10.0.1.2/30", Gateway: "10.0.1.1"}, {Port: "net2", Address: "10.0.2.2/30", Gateway: "10.0.2.1"}},
	} {
		vm.Provisioning.Addresses = bad
		if err := vm.Save(dir); err == nil {
			t.Errorf("%+v saved", bad)
		}
	}
	if vm.Serial() != "VM-LAB-0123456789abcdef01234567" || vm.MAC(2) != "52:01:23:45:67:02" {
		t.Fatal(vm.Serial(), vm.MAC(2))
	}
}

func TestCM8100RoundTrip(t *testing.T) {
	dir := t.TempDir()
	vm := testVM(t)
	vm.Model, vm.Platform = "CM8148-10G", "cm8100"
	vm.Assets.Kernels, vm.Assets.BIOSSHA256 = map[string]string{"6.18.33-og": vm.Assets.BIOSSHA256}, ""
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil || !reflect.DeepEqual(got.Assets, vm.Assets) {
		t.Fatal(got, err)
	}
}

func TestLoadRejects(t *testing.T) {
	for name, edit := range map[string]func(*VM){
		"schema":            func(vm *VM) { vm.Schema = SetupSchema + 1 },
		"schema 2":          func(vm *VM) { vm.Schema = 2 },
		"no resources":      func(vm *VM) { vm.Resources = nil },
		"ID":                func(vm *VM) { vm.ID = "../x" },
		"bundle pin":        func(vm *VM) { vm.Firmware.BundleSHA256 = "x" },
		"QEMU pin":          func(vm *VM) { vm.Assets.QEMUManifestSHA256 = "" },
		"QEMU build":        func(vm *VM) { vm.Assets.QEMU = "x" },
		"model":             func(vm *VM) { vm.Model = "OM9999" },
		"platform":          func(vm *VM) { vm.Platform = "cm8100" },
		"BIOS pin":          func(vm *VM) { vm.Assets.BIOSSHA256 = "" },
		"OM2200 kernel pin": func(vm *VM) { vm.Assets.Kernels = map[string]string{"6.18.33-og": vm.Assets.BIOSSHA256} },
		"CM8100 BIOS pin": func(vm *VM) {
			vm.Model, vm.Platform = "CM8148-10G", "cm8100"
			vm.Assets.Kernels = map[string]string{"6.18.33-og": vm.Assets.BIOSSHA256}
		},
		"CM8100 kernel pins": func(vm *VM) { vm.Model, vm.Platform, vm.Assets.BIOSSHA256 = "CM8148-10G", "cm8100", "" },
		"kernel release": func(vm *VM) {
			vm.Model, vm.Platform = "CM8148-10G", "cm8100"
			vm.Assets.Kernels, vm.Assets.BIOSSHA256 = map[string]string{"6.18.33": vm.Assets.BIOSSHA256}, ""
		},
		"signer pin":             func(vm *VM) { vm.Firmware.SignerSHA256 = strings.Repeat("0", 64) },
		"signer":                 func(vm *VM) { vm.Firmware.SignerCertificate = "PEM" },
		"resources":              func(vm *VM) { vm.Resources = &Resources{CPUs: 4} },
		"startup config":         func(vm *VM) { vm.Provisioning.StartupConfig = "x" },
		"startup config applied": func(vm *VM) { vm.Provisioning.StartupConfigApplied = true },
		"startup config opted out": func(vm *VM) {
			vm.Provisioning = Provisioning{OptedOut: true, Complete: true, StartupConfig: strings.Repeat("0", 64), StartupConfigApplied: true}
		},
		"startup config unresolved but complete": func(vm *VM) {
			vm.Provisioning.StartupConfig, vm.Provisioning.Complete = strings.Repeat("0", 64), true
		},
		"startup config applied and partial": func(vm *VM) {
			vm.Provisioning.StartupConfig = strings.Repeat("0", 64)
			vm.Provisioning.StartupConfigApplied, vm.Provisioning.StartupConfigPartial = true, true
		},
		"golden image with provisioning": func(vm *VM) { vm.Golden = madeGolden() },
		"golden image with a hostname": func(vm *VM) {
			vm.Golden, vm.Provisioning = madeGolden(), Provisioning{OptedOut: true, Complete: true, Hostname: "lab"}
		},
		"golden image in an older schema": func(vm *VM) {
			vm.Schema, vm.Golden, vm.Provisioning = StartupConfigSchema, madeGolden(), Provisioning{OptedOut: true, Complete: true}
		},
		"golden image and clone": func(vm *VM) {
			vm.Golden, vm.Clone, vm.Provisioning = madeGolden(), testClone(), Provisioning{OptedOut: true, Complete: true}
		},
		"golden image made without its sums": func(vm *VM) {
			vm.Golden, vm.Provisioning = &Golden{State: GoldenMade, Made: time.Unix(1, 0)}, Provisioning{OptedOut: true, Complete: true}
		},
		"golden image being made with sums": func(vm *VM) {
			g := madeGolden()
			g.State = GoldenMaking
			vm.Golden, vm.Provisioning = g, Provisioning{OptedOut: true, Complete: true}
		},
		"golden image state": func(vm *VM) {
			vm.Golden, vm.Provisioning = &Golden{State: "ready"}, Provisioning{OptedOut: true, Complete: true}
		},
		"identity regenerated, not a clone": func(vm *VM) { vm.Provisioning.IdentityRegenerated = true },
		"clone of a relative path":          func(vm *VM) { vm.Clone = testClone(); vm.Clone.Golden = "golden" },
		"clone of an unclean path":          func(vm *VM) { vm.Clone = testClone(); vm.Clone.Golden = "/golden/" },
		"clone without a disk sum":          func(vm *VM) { vm.Clone = testClone(); vm.Clone.DiskSHA256 = "" },
	} {
		dir := t.TempDir()
		vm := testVM(t)
		edit(vm)
		if err := os.WriteFile(filepath.Join(dir, VMFile), []byte(mustJSON(t, vm)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func madeGolden() *Golden {
	return &Golden{State: GoldenMade, Made: time.Unix(1, 0).UTC(), DiskSHA256: strings.Repeat("cd", 32), TPMSHA256: strings.Repeat("ef", 32)}
}

func testClone() *Clone {
	return &Clone{Golden: "/golden", InstanceID: "fedcba9876543210fedcba98", DiskSHA256: strings.Repeat("cd", 32),
		DiskSize: 1 << 30, DiskModTime: time.Unix(1, 0).UTC()}
}

func TestGoldenRoundTrip(t *testing.T) {
	for _, golden := range []*Golden{{State: GoldenMaking}, madeGolden()} {
		dir := t.TempDir()
		vm := testVM(t)
		vm.Golden, vm.Provisioning = golden, Provisioning{OptedOut: true, Complete: true}
		if err := vm.Save(dir); err != nil {
			t.Fatal(err)
		}
		got, err := Load(dir)
		if err != nil || !reflect.DeepEqual(got.Golden, golden) || got.Clone != nil {
			t.Fatalf("got %+v, %v", got, err)
		}
	}
}

func TestCloneSerial(t *testing.T) {
	dir := t.TempDir()
	vm := testVM(t)
	vm.Clone = testClone()
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil || !reflect.DeepEqual(got.Clone, vm.Clone) {
		t.Fatalf("got %+v, %v", got, err)
	}
	// Its serial number and MACs are its own: the normalized BIOS does not
	// measure the serial number.
	got.Assets.BIOSSHA256 = "99bdb7e21fbfbc18a1cec1b82def298fcb581874a9fa660671586565f39bc843"
	if got.Serial() != "VM-LAB-"+got.ID || got.MAC(0) != "52:01:23:45:67:00" {
		t.Fatalf("serial %s, MAC %s", got.Serial(), got.MAC(0))
	}
	// Nor does a CM8100 measure it.
	cm := testVM(t)
	cm.Model, cm.Platform, cm.Clone = "CM8148-10G", "cm8100", testClone()
	if cm.Serial() != "VM-LAB-"+cm.ID {
		t.Fatalf("CM8100 clone serial %s", cm.Serial())
	}
}

func TestStatusLiveness(t *testing.T) {
	dir := t.TempDir()
	start, err := ProcessStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 100000)
	other := &SlotStatus{Name: "platypus_1", FirmwareVersion: long, State: long}
	if err := WriteStatus(dir, &Status{PID: os.Getpid(), PIDStart: start, BootID: BootID(), PIDNamespace: PIDNamespace(), State: StateRunning,
		Error: long, BootNote: long, OtherSlot: other}); err != nil {
		t.Fatal(err)
	}
	if other.State != long {
		t.Fatal("WriteStatus changed the caller's slot")
	}
	s, err := ReadStatus(dir)
	if err != nil || !s.Alive() {
		t.Fatalf("%+v %v", s, err)
	}
	s.PIDStart++
	if s.Alive() {
		t.Fatal("a reused PID counts as alive")
	}
	s.PIDStart--
	s.BootID = "another boot"
	if s.Alive() {
		t.Fatal("a runner of another boot counts as alive")
	}
	s.BootID, s.PIDNamespace = BootID(), "pid:[1]"
	if s.Alive() {
		t.Fatal("a runner in another PID namespace counts as alive")
	}
}

// While status.json cannot be replaced, as when the disk that holds the VM
// is full, the runner's copy of its status says what it does.
func TestStatusCopy(t *testing.T) {
	saved := StatusCopyDir
	t.Cleanup(func() { StatusCopyDir = saved })
	StatusCopyDir = t.TempDir()
	dir := t.TempDir()
	start, err := ProcessStart(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	s := &Status{RunID: "this run", PID: os.Getpid(), PIDStart: start, BootID: BootID(), PIDNamespace: PIDNamespace(), State: StateRunning,
		Login: "sign in as root", Access: &Access{Via: "localhost", HTTPS: 443, User: "root"}}
	if err := WriteStatus(dir, s); err != nil {
		t.Fatal(err)
	}
	copyStatus := func(paused string) {
		t.Helper()
		s.Paused = paused
		data, err := MarshalStatus(s)
		if err == nil {
			err = WriteStatusCopy(dir, data)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	const paused = "since now: the disk is full"
	copyStatus(paused)
	if got, err := ReadStatus(dir); err != nil || got.Paused != paused || got.Login != "" || got.Access != nil {
		t.Fatalf("a newer copy, paused: %+v, %v", got, err)
	}
	if s.Login == "" || s.Access == nil {
		t.Fatal("MarshalStatus changed the caller's status")
	}
	s.Paused = ""
	if err := WriteStatus(dir, s); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadStatus(dir); err != nil || got.Paused != "" || got.Access == nil {
		t.Fatalf("a newer status.json: %+v, %v", got, err)
	}
	// A copy can outlive its runner: one of another run is not news.
	s.RunID, s.PID = "the run before", 0
	copyStatus(paused)
	if got, err := ReadStatus(dir); err != nil || got.Paused != "" || got.RunID != "this run" {
		t.Fatalf("a gone runner's copy of another run: %+v, %v", got, err)
	}
	// One of this run is the last that its runner saw.
	s.RunID = "this run"
	copyStatus(paused)
	if got, err := ReadStatus(dir); err != nil || got.Paused != paused {
		t.Fatalf("a gone runner's copy of this run: %+v, %v", got, err)
	}
	s.PID = os.Getpid()
	copyStatus(paused)
	if err := os.Remove(filepath.Join(dir, StatusFile)); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadStatus(dir); err != nil || got.Paused != paused {
		t.Fatalf("without status.json: %+v, %v", got, err)
	}
	if path, _, err := statusCopy(dir); err != nil {
		t.Fatal(err)
	} else if os.Geteuid() == 0 {
		// Anyone can write there.
		if err := os.Chown(path, 4242, 4242); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadStatus(dir); err == nil {
			t.Fatalf("another user's copy: %+v", got)
		}
		// Unless that user's runner, which need not own dir, wrote
		// status.json too.
		s.Paused = ""
		if err := WriteStatus(dir, s); err != nil {
			t.Fatal(err)
		}
		copyStatus(paused)
		for _, p := range []string{filepath.Join(dir, StatusFile), path} {
			if err := os.Chown(p, 4242, 4242); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := ReadStatus(dir); err != nil || got.Paused != paused {
			t.Fatalf("the copy of the owner of status.json: %+v, %v", got, err)
		}
		if err := os.Remove(filepath.Join(dir, StatusFile)); err != nil {
			t.Fatal(err)
		}
	}
	s.PID = 0
	copyStatus(paused)
	if got, err := ReadStatus(dir); err == nil {
		t.Fatalf("an ended runner's copy without status.json: %+v", got)
	}
	if err := RemoveStatusCopy(dir); err != nil || RemoveStatusCopy(dir) != nil {
		t.Fatalf("removing the copy: %v", err)
	}
	if entries, err := os.ReadDir(StatusCopyDir); err != nil || len(entries) != 0 {
		t.Fatalf("left in %s: %v, %v", StatusCopyDir, entries, err)
	}
}

// A runner writes its last status and then removes the copy. Whoever reads
// at that moment must not get the status from before.
func TestAStoppedRunIsNotRunningAgain(t *testing.T) {
	saved := StatusCopyDir
	t.Cleanup(func() { StatusCopyDir = saved })
	StatusCopyDir = t.TempDir()
	dir := t.TempDir()
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		publish := func(state string) error {
			data, err := MarshalStatus(&Status{State: state})
			if err == nil {
				// Without a sync, which would hide a wrong order.
				err = errors.Join(WriteStatusCopy(dir, data), fsutil.Replace(filepath.Join(dir, StatusFile), data, 0o644))
			}
			return err
		}
		if err := publish(StateRunning); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- errors.Join(publish(StateStopped), RemoveStatusCopy(dir)) }()
		for stopped, running := false, true; running; {
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				running = false
			default:
			}
			s, err := ReadStatus(dir)
			if err != nil || stopped && s.State != StateStopped {
				t.Fatalf("after the end of the run: %+v, %v", s, err)
			}
			stopped = s.State == StateStopped
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFinishedStagingRefusesASymlinkedTmp(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	touch(t, filepath.Join(outside, "prepare", "keep"))
	touch(t, filepath.Join(dir, stagingMarker))
	if err := os.Symlink(outside, filepath.Join(dir, TmpDir)); err != nil {
		t.Fatal(err)
	}
	if err := FinishedStaging(dir); err == nil {
		t.Fatal("descended into a symlinked tmp")
	}
	if _, err := os.Lstat(filepath.Join(outside, "prepare", "keep")); err != nil {
		t.Fatal("removed files outside the VM directory")
	}
}

func TestOwnStatusLeavesADirectoryEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := WriteStatus(dir, &Status{PID: os.Getpid(), State: StatePreparing}); err != nil {
		t.Fatal(err)
	}
	if s, _, err := Inspect(dir); err != nil || s != Empty {
		t.Fatalf("got %v, %v", s, err)
	}
}

func TestInspectStatusOwnership(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, StatusFile), []byte(`{"pid": 123, "state": "running"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := Inspect(dir); got != Unrelated {
		t.Fatalf("another program's status.json: got %v", got)
	}
	if err := WriteStatus(dir, &Status{PID: 123, State: StateFailed}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := Inspect(dir); got != Empty {
		t.Fatalf("ogvm's status.json: got %v", got)
	}
}

func TestBeginStagingRefusesNonDirectories(t *testing.T) {
	for _, sub := range []string{TmpDir, prepareDir} {
		for _, kind := range []string{"symlink", "file"} {
			dir := t.TempDir()
			path := filepath.Join(dir, sub)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			var err error
			if kind == "symlink" {
				err = os.Symlink(t.TempDir(), path)
			} else {
				err = os.WriteFile(path, nil, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := BeginStaging(dir); err == nil {
				t.Errorf("%s as a %s was accepted", sub, kind)
			}
		}
	}
}

func TestLockRefusesAFIFO(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, LockFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := Lock(dir); err == nil {
		f.Close()
		t.Fatal("locked a FIFO")
	}
}

func TestInspectUnreadableLostAndFound(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any directory")
	}
	// A fresh file system's lost+found is root's: the runner cannot list it.
	dir := t.TempDir()
	lost := filepath.Join(dir, "lost+found")
	if err := os.Mkdir(lost, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(lost, 0o700) }()
	if got, unexpected, err := Inspect(dir); err != nil || got != Empty {
		t.Fatalf("got %v %v %v", got, unexpected, err)
	}
}

func TestPreReleaseSchemasAreRefused(t *testing.T) {
	// Schemas 1 and 2 came only from builds before v0.1.0.
	for _, schema := range []int{1, 2} {
		dir := t.TempDir()
		vm := testVM(t)
		vm.Schema = schema
		if schema == 1 {
			vm.Resources = nil
		}
		if err := os.WriteFile(filepath.Join(dir, VMFile), []byte(mustJSON(t, vm)), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "recreate this VM") {
			t.Errorf("schema %d: %v", schema, err)
		}
	}
}

func TestSchemaUpgradesOnSave(t *testing.T) {
	dir := t.TempDir()
	vm := testVM(t)
	vm.Schema = AddressesSchema
	if err := os.WriteFile(filepath.Join(dir, VMFile), []byte(mustJSON(t, vm)), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil || got.Schema != AddressesSchema {
		t.Fatal(got, err)
	}
	if err := got.Save(dir); err != nil {
		t.Fatal(err)
	}
	if got, err = Load(dir); err != nil || got.Schema != Schema {
		t.Fatal(got, err)
	}
	// A startup config recorded under schema 4 loads, and is kept.
	vm = testVM(t)
	vm.Schema = StartupConfigSchema
	vm.Provisioning = Provisioning{StartupConfig: strings.Repeat("0", 64), StartupConfigApplied: true, Complete: true}
	if err := os.WriteFile(filepath.Join(dir, VMFile), []byte(mustJSON(t, vm)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err = Load(dir); err != nil {
		t.Fatal(err)
	}
	if err := got.Save(dir); err != nil {
		t.Fatal(err)
	}
	if got, err = Load(dir); err != nil || got.Schema != Schema || !got.Provisioning.StartupConfigApplied {
		t.Fatal(got, err)
	}
	if (Address{Port: "net3", Address: "10.0.1.2/30", Gateway: "10.0.1.1"}).String() != "net3 10.0.1.2/30 via 10.0.1.1" {
		t.Fatal("String")
	}
}

// A new VM without setup keeps the schema that older runners refuse until
// its first login prompt: they would leave the fresh disk kept until then.
func TestAwaitingLoginKeepsTheSetupSchema(t *testing.T) {
	dir := t.TempDir()
	vm := testVM(t)
	vm.Schema, vm.AwaitingLogin, vm.Provisioning = SetupSchema, true, Provisioning{OptedOut: true, Complete: true}
	if err := vm.Save(dir); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil || got.Schema != SetupSchema {
		t.Fatal(got, err)
	}
	got.AwaitingLogin = false
	if err := got.Save(dir); err != nil {
		t.Fatal(err)
	}
	if got, err = Load(dir); err != nil || got.Schema != Schema {
		t.Fatal(got, err)
	}
}

func TestRemoveRuntimeTemps(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{".initrd.cpio.123", ".initrd.json.7", ".machine.dtb.4", ".attempt.json.5", "initrd.cpio", ".other.6", ".initrd.cpio.x"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveRuntimeTemps(dir); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if strings.Join(left, " ") != ".initrd.cpio.x .other.6 initrd.cpio" {
		t.Fatal(left)
	}
}

func TestKept(t *testing.T) {
	if _, err := mountID("/"); err != nil {
		t.Skip(err)
	}
	for dir, want := range map[string]string{"/": InContainer, "/proc": OnMount, filepath.Join(t.TempDir(), "missing"): ""} {
		if got := kept(dir); got != want {
			t.Errorf("%s: %q, want %q", dir, got, want)
		}
	}
	var fs syscall.Statfs_t
	if syscall.Statfs("/dev/shm", &fs) == nil && fs.Type == 0x01021994 {
		if got := kept("/dev/shm"); got != InMemory {
			t.Errorf("/dev/shm, a tmpfs: %q", got)
		}
	}
	if _, err := os.Stat("/etc/ogvm/container"); err != nil && Kept("/") != "" {
		t.Error("Kept told where a VM is kept outside the ogvm image")
	}
}
