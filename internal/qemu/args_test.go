package qemu

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/model"
)

func testMachine(t *testing.T) Machine {
	t.Helper()
	m, err := model.Lookup("OM2248-10G")
	if err != nil {
		t.Fatal(err)
	}
	return Machine{Name: "ogvm-x", Model: m, CPUs: 4, MemoryMiB: 8192, Disk: "/data/disk.qcow2", RunDir: "/data/tmp",
		BIOS: "/usr/share/ogvm/bios/x.bin", VPD: "/data/tmp/vpd.bin", Kernel: "/data/tmp/kernel.bin",
		Append: "root=x console=ttyS0,115200", Serial: "VM-LAB-x",
		MACs: []string{"52:54:00:00:00:00", "52:54:00:00:00:01", "52:54:00:00:00:02"}}
}

// option returns the values of every option name in args.
func option(args []string, name string) []string {
	var values []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			values = append(values, args[i+1])
		}
	}
	return values
}

func TestArgs(t *testing.T) {
	args, err := testMachine(t).Args()
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-S", "-no-reboot", "-accel kvm", "-machine pc-q35-8.2", "-smp 4", "-m 8192",
		"-append root=x console=ttyS0,115200",
		"-smbios type=1,manufacturer=Opengear,product=platypus,sku=OM2248-10G,serial=VM-LAB-x",
		"-device tpm-tis,tpmdev=tpm0",
		// The hardware's IDs and buses for net1 (08:00.0), net2 (01:00.0) and net3 (07:00.0).
		"-device pcie-root-port,id=ogvm-net1-rp,bus=pcie.0,addr=0x2.3,chassis=40,x-pci-vendor-id=0x1d6a,x-pci-device-id=0xd100",
		"-device pcie-root-port,id=ogvm-net2-rp,bus=pcie.0,addr=0x2.0,chassis=41,x-pci-vendor-id=0x1d6a,x-pci-device-id=0xd100,multifunction=on",
		"-device pcie-root-port,id=ogvm-net3-rp,bus=pcie.0,addr=0x2.2,chassis=42,x-pci-vendor-id=0x8086,x-pci-device-id=0x1539",
		"-device igb,netdev=net3,id=nic2,bus=ogvm-net3-rp,mac=52:54:00:00:00:02",
		"-netdev hubport,id=net1,hubid=0",
		// The serial cards' PCIe switch, at the hardware's buses: cards
		// 04:00.0, 05:00.0 and 06:00.0 behind 03:01.0-03:03.0.
		"-device pcie-root-port,id=ogvm-serial-rp,bus=pcie.0,addr=0x2.1,chassis=33",
		"-device x3130-upstream,id=ogvm-serial-up,bus=ogvm-serial-rp",
		"-device xio3130-downstream,id=ogvm-serial-dp1,bus=ogvm-serial-up,addr=0x1.0,chassis=34,slot=1",
		"-device xio3130-downstream,id=ogvm-serial-dp2,bus=ogvm-serial-up,addr=0x2.0,chassis=35,slot=2",
		"-device xio3130-downstream,id=ogvm-serial-dp3,bus=ogvm-serial-up,addr=0x3.0,chassis=36,slot=3",
		"-device xr17v8358,id=ogvm-serial0,bus=ogvm-serial-dp1",
		"-device xr17v8358,id=ogvm-serial1,bus=ogvm-serial-dp2",
		"-device xr17v8358,id=ogvm-serial2,bus=ogvm-serial-dp3",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q", want)
		}
	}
	// Three serial cards, with no character devices: empty jacks.
	var cards []string
	for _, d := range option(args, "-device") {
		if strings.HasPrefix(d, "xr17v8358,") {
			cards = append(cards, d)
		}
	}
	if len(cards) != 3 || strings.Contains(strings.Join(cards, " "), "chardev") {
		t.Fatalf("serial cards %v", cards)
	}
	// Each network port has a backend.
	if len(option(args, "-netdev")) != 3 {
		t.Fatalf("netdevs %v", option(args, "-netdev"))
	}
}

func TestArgsSerialSockets(t *testing.T) {
	m := testMachine(t)
	m.SerialSockets = true
	args, err := m.Args()
	if err != nil {
		t.Fatal(err)
	}
	chardevs := option(args, "-chardev")
	for _, want := range []string{
		"socket,id=ogvm-port01,path=/data/tmp/port01.sock,server=on,wait=off",
		"socket,id=ogvm-port48,path=/data/tmp/port48.sock,server=on,wait=off",
	} {
		if !slices.Contains(chardevs, want) {
			t.Errorf("missing -chardev %s", want)
		}
	}
	// The console, the TPM and 48 ports.
	if len(chardevs) != 50 {
		t.Fatalf("%d chardevs", len(chardevs))
	}
	var cards []string
	for _, d := range option(args, "-device") {
		if strings.HasPrefix(d, "xr17v8358,") {
			cards = append(cards, d)
		}
	}
	// Ports 1-16 on the first card (04:00.0), 33-48 on the third.
	if len(cards) != 3 || !strings.HasSuffix(cards[0], ",chardev1=ogvm-port01,chardev2=ogvm-port02,chardev3=ogvm-port03,chardev4=ogvm-port04,chardev5=ogvm-port05,chardev6=ogvm-port06,chardev7=ogvm-port07,chardev8=ogvm-port08,chardev9=ogvm-port09,chardev10=ogvm-port10,chardev11=ogvm-port11,chardev12=ogvm-port12,chardev13=ogvm-port13,chardev14=ogvm-port14,chardev15=ogvm-port15,chardev16=ogvm-port16") ||
		!strings.Contains(cards[2], "bus=ogvm-serial-dp3,chardev1=ogvm-port33,") || !strings.HasSuffix(cards[2], ",chardev16=ogvm-port48") {
		t.Fatalf("serial cards %v", cards)
	}
}

func TestArgsRejectsUnsafePaths(t *testing.T) {
	m := testMachine(t)
	m.Disk = "/data/disk.qcow2,readonly=on"
	if _, err := m.Args(); err == nil {
		t.Fatal("a path with a comma was accepted")
	}
	m = testMachine(t)
	m.RunDir = "/" + strings.Repeat("r", 100)
	if _, err := m.Args(); err == nil {
		t.Fatal("an overlong socket path was accepted")
	}
	m = testMachine(t)
	m.MACs = m.MACs[:1]
	if _, err := m.Args(); err == nil {
		t.Fatal("too few MACs were accepted")
	}
}

func TestVPD(t *testing.T) {
	cert := bytes.Repeat([]byte("c"), 300)
	blob := VPD(cert)
	if binary.LittleEndian.Uint32(blob) != 0x43524f53 || binary.LittleEndian.Uint32(blob[4:]) != 1 {
		t.Fatal("bad header")
	}
	ro := blob[16:]
	if int(binary.LittleEndian.Uint32(blob[8:])) != len(ro) {
		t.Fatal("bad length")
	}
	// Type 1, key "cert", then the value's length (300) as a big-endian
	// base-128 number with continuation bits, the value and a terminator.
	want := append([]byte{1, 4, 'c', 'e', 'r', 't', 0x82, 0x2c}, cert...)
	if !bytes.Equal(ro, append(want, 0)) {
		t.Fatalf("entry %x", ro[:10])
	}
}

func TestArgsBackends(t *testing.T) {
	m := testMachine(t)
	m.Backends = []Backend{
		{NAT: &NAT{Subnet: NATSubnet(0), Forwards: []Forward{{2222, 22}, {8443, 443}}}},
		{},
		{TAP: "og1-net3"},
	}
	args, err := m.Args()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"user,id=net1,net=10.0.2.0/24,host=10.0.2.2,dns=10.0.2.3,dhcpstart=10.0.2.15,ipv6=off,hostfwd=tcp:127.0.0.1:2222-:22,hostfwd=tcp:127.0.0.1:8443-:443",
		"hubport,id=net2,hubid=1",
		"tap,id=net3,ifname=og1-net3,script=no,downscript=no",
	}
	if got := option(args, "-netdev"); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("netdevs\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if NATSubnet(2).String() != "10.0.4.0/24" {
		t.Fatal(NATSubnet(2))
	}
	for _, bad := range [][]Backend{
		{{TAP: "a,b"}, {}, {}},
		{{TAP: "t0", NAT: &NAT{Subnet: NATSubnet(0)}}, {}, {}},
		{{NAT: &NAT{Subnet: NATSubnet(0), Forwards: []Forward{{0, 22}}}}, {}, {}},
		{{}, {}},
	} {
		m.Backends = bad
		if _, err := m.Args(); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}
