// Package qemu builds the QEMU command line of an emulated Opengear and
// talks to QEMU over QMP.
package qemu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/serial"
)

// Sockets in the runtime directory.
const (
	QMPSocket    = "qmp.sock"
	SerialSocket = "serial.sock"
	TPMSocket    = "swtpm.sock"
)

// Machine is one QEMU launch of a VM.
type Machine struct {
	// Name identifies the VM to QMP (query-name).
	Name  string
	Model model.Model
	// CPUs and MemoryMiB are the effective resources.
	CPUs, MemoryMiB int
	// Disk is the qcow2 disk.
	Disk string
	// RunDir holds the sockets.
	RunDir string
	// BIOS is SeaBIOS-VPD, and VPD the file with the VPD blob that it
	// publishes.
	BIOS, VPD string
	// Kernel and Append are the checked kernel and its command line.
	Kernel, Append string
	// Serial is the SMBIOS serial number.
	Serial string
	// MACs are the network ports' MAC addresses, in port order.
	MACs []string
	// SerialSockets gives each serial port a listening socket in RunDir,
	// serial.Socket(n), for the runner's port to connect to; without it,
	// every port is an empty jack.
	SerialSockets bool
	// Backends are what the network ports are joined to, in port order;
	// nil joins none of them to anything.
	Backends []Backend
}

// Backend is what a network port's NIC is joined to: a TAP, QEMU's
// user-mode router (NAT), or, with neither, nothing.
type Backend struct {
	TAP string
	NAT *NAT
}

// NAT is QEMU's user-mode router on a port: the guest gets an address in
// Subnet by DHCP, and its traffic leaves through QEMU's own sockets.
type NAT struct {
	// Subnet is the port's own network; the router is its .2, the DNS
	// server its .3, and the guest gets .15 onwards.
	Subnet netip.Prefix
	// Forwards are the TCP connections to the host's loopback address
	// that are passed on to the guest.
	Forwards []Forward
}

// Forward passes TCP connections to 127.0.0.1:Host on to the guest's
// port Guest.
type Forward struct{ Host, Guest int }

// NATSubnet is the subnet of network port i (0 for net1) on NAT: net1 has
// QEMU's default, 10.0.2.0/24, net2 10.0.3.0/24, and so on, so that the
// guest can tell its NAT ports apart.
func NATSubnet(i int) netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{10, 0, byte(2 + i), 0}), 24)
}

// host returns the address n in subnet, a /24.
func host(subnet netip.Prefix, n byte) string {
	a := subnet.Addr().As4()
	a[3] = n
	return netip.AddrFrom4(a).String()
}

// ValidTAP reports whether name is a valid interface name (1-15 bytes,
// not . or .., without /, : or whitespace) that QEMU's options can carry
// (without a comma).
func ValidTAP(name string) bool {
	if len(name) < 1 || len(name) > 15 || name == "." || name == ".." {
		return false
	}
	for _, c := range []byte(name) {
		if c <= ' ' || c >= 0x7f || c == '/' || c == ':' || c == ',' {
			return false
		}
	}
	return true
}

// netdev returns the -netdev option of port i's backend.
func (b Backend) netdev(id string, i int) (string, error) {
	switch {
	case b.TAP != "" && b.NAT != nil:
		return "", fmt.Errorf("%s has both a TAP and NAT", id)
	case b.TAP != "":
		if !ValidTAP(b.TAP) {
			return "", fmt.Errorf("invalid TAP name %q", b.TAP)
		}
		return fmt.Sprintf("tap,id=%s,ifname=%s,script=no,downscript=no", id, b.TAP), nil
	case b.NAT != nil:
		subnet := b.NAT.Subnet
		if !subnet.Addr().Is4() || subnet.Bits() != 24 || subnet.Masked() != subnet {
			return "", fmt.Errorf("invalid NAT subnet %s", subnet)
		}
		netdev := fmt.Sprintf("user,id=%s,net=%s,host=%s,dns=%s,dhcpstart=%s,ipv6=off",
			id, subnet, host(subnet, 2), host(subnet, 3), host(subnet, 15))
		for _, f := range b.NAT.Forwards {
			if f.Host < 1 || f.Host > 65535 || f.Guest < 1 || f.Guest > 65535 {
				return "", fmt.Errorf("invalid forward %d to %d", f.Host, f.Guest)
			}
			netdev += fmt.Sprintf(",hostfwd=tcp:127.0.0.1:%d-:%d", f.Host, f.Guest)
		}
		return netdev, nil
	}
	// An empty hub leads nowhere.
	return fmt.Sprintf("hubport,id=%s,hubid=%d", id, i), nil
}

// MaxSocketPath is the longest Unix socket path Linux accepts.
const MaxSocketPath = 107

// pathPattern is what QEMU options can carry unquoted.
var pathPattern = regexp.MustCompile(`^/[A-Za-z0-9_./+@-]+$`)

// ValidPath reports whether path can be passed in QEMU's options.
func ValidPath(path string) bool { return pathPattern.MatchString(path) }

// Exar XR17V8358 cards: 16 ports each, behind a PCIe switch, as on hardware.
// On OM2200, SeaBIOS numbers the buses: root port 00:02.1, switch 02:00.0,
// downstream ports 03:01.0-03:03.0 and the cards at 04:00.0 (ports 1-16),
// 05:00.0 (17-32) and 06:00.0 (33-48). The firmware's udev rules name the
// ports from these addresses. The switch is there even on models with fewer
// ports, so the NICs behind later root ports get the hardware's buses.
const portsPerCard = 16

// Args returns QEMU's arguments. The VM starts paused (-S); the runner
// resumes it with QMP cont.
func (m Machine) Args() ([]string, error) {
	spec := m.Model.Spec()
	if m.Model.Platform != model.OM2200 {
		return nil, fmt.Errorf("unsupported platform %s", m.Model.Platform)
	}
	for _, p := range []string{m.Disk, m.RunDir, m.BIOS, m.VPD, m.Kernel} {
		if !pathPattern.MatchString(p) {
			return nil, fmt.Errorf("path %q cannot be passed to QEMU: it must be absolute, with letters, digits and ./_+@- only", p)
		}
	}
	sockets := []string{QMPSocket, SerialSocket, TPMSocket}
	if m.SerialSockets {
		sockets = append(sockets, serial.Socket(m.Model.SerialPorts))
	}
	for _, name := range sockets {
		if path := filepath.Join(m.RunDir, name); len(path) > MaxSocketPath {
			return nil, fmt.Errorf("the socket path %s is longer than %d bytes", path, MaxSocketPath)
		}
	}
	if len(m.MACs) != len(m.Model.Ports) {
		return nil, errors.New("one MAC address per network port is needed")
	}
	if m.Backends != nil && len(m.Backends) != len(m.Model.Ports) {
		return nil, errors.New("one backend per network port is needed")
	}
	if m.Model.SerialPorts%portsPerCard != 0 || m.Model.SerialPorts > 3*portsPerCard {
		return nil, fmt.Errorf("unsupported serial port count %d", m.Model.SerialPorts)
	}
	run := func(name string) string { return filepath.Join(m.RunDir, name) }
	args := []string{
		"-name", m.Name,
		"-machine", spec.Machine, "-accel", spec.Accel, "-cpu", spec.CPU,
		"-smp", fmt.Sprint(m.CPUs), "-m", fmt.Sprint(m.MemoryMiB),
		"-display", "none", "-nodefaults", "-monitor", "none", "-S", "-no-reboot",
		"-qmp", "unix:" + run(QMPSocket) + ",server=on,wait=off",
		"-chardev", "socket,id=serial0,path=" + run(SerialSocket) + ",server=on,wait=off",
		"-serial", "chardev:serial0",
		"-drive", "file=" + m.Disk + ",format=qcow2,if=none,id=osdisk",
		"-device", "ide-hd,drive=osdisk,bus=ide.1,bootindex=1",
		"-bios", m.BIOS,
		"-fw_cfg", "name=opt/seabios/tpm-platform-auth-handoff,string=1",
		"-fw_cfg", "name=opt/seabios/cert-vpd,file=" + m.VPD,
		"-kernel", m.Kernel, "-append", m.Append,
		"-smbios", "type=1,manufacturer=Opengear,product=platypus,sku=" + m.Model.Name + ",serial=" + m.Serial,
		"-smbios", "type=2,manufacturer=Opengear,product=platypus",
		"-chardev", "socket,id=chrtpm,path=" + run(TPMSocket),
		"-tpmdev", "emulator,id=tpm0,chardev=chrtpm",
		"-device", spec.TPMDevice + ",tpmdev=tpm0",
	}
	rundir := ""
	if m.SerialSockets {
		rundir = m.RunDir
	}
	args = append(args, serialArgs(m.Model.SerialPorts, rundir)...)
	network, err := networkArgs(m.Model, m.MACs, m.Backends)
	if err != nil {
		return nil, err
	}
	return append(args, network...), nil
}

// serialArgs places the serial cards. With a runtime directory, each port's
// character device is a socket there that QEMU listens on; the port's UART
// sees carrier while it is connected. Without one, the ports have no
// character device: they are empty jacks, like an unconnected port.
func serialArgs(ports int, rundir string) []string {
	args := []string{
		"-device", "pcie-root-port,id=ogvm-serial-rp,bus=pcie.0,addr=0x2.1,chassis=33",
		"-device", "x3130-upstream,id=ogvm-serial-up,bus=ogvm-serial-rp",
	}
	for d := 1; d <= 3; d++ {
		args = append(args, "-device", fmt.Sprintf("xio3130-downstream,id=ogvm-serial-dp%d,bus=ogvm-serial-up,addr=0x%d.0,chassis=%d,slot=%d", d, d, 33+d, d))
	}
	for card := range ports / portsPerCard {
		device := fmt.Sprintf("xr17v8358,id=ogvm-serial%d,bus=ogvm-serial-dp%d", card, card+1)
		if rundir != "" {
			for i := 1; i <= portsPerCard; i++ {
				n := card*portsPerCard + i
				id := "ogvm-" + serial.Name(n)
				args = append(args, "-chardev", fmt.Sprintf("socket,id=%s,path=%s,server=on,wait=off", id, filepath.Join(rundir, serial.Socket(n))))
				device += fmt.Sprintf(",chardev%d=%s", i, id)
			}
		}
		args = append(args, "-device", device)
	}
	return args
}

// NIC is the QMP name of network port i's NIC, for set_link.
func NIC(i int) string { return fmt.Sprintf("nic%d", i) }

// networkArgs places each network port's igb NIC behind a root port that
// presents the hardware NIC's IDs (see model.Port). Every port has a
// backend, since QEMU cannot add one later.
func networkArgs(m model.Model, macs []string, backends []Backend) ([]string, error) {
	var args []string
	for i, port := range m.Ports {
		var backend Backend
		if backends != nil {
			backend = backends[i]
		}
		netdev, err := backend.netdev(port.Name, i)
		if err != nil {
			return nil, err
		}
		root := fmt.Sprintf("pcie-root-port,id=ogvm-%s-rp,bus=pcie.0,addr=%s,chassis=%d,x-pci-vendor-id=0x%04x,x-pci-device-id=0x%04x",
			port.Name, port.Slot, 40+i, port.Vendor, port.Device)
		if strings.HasSuffix(port.Slot, ".0") {
			root += ",multifunction=on"
		}
		args = append(args, "-device", root,
			"-netdev", netdev,
			"-device", fmt.Sprintf("igb,netdev=%s,id=%s,bus=ogvm-%s-rp,mac=%s", port.Name, NIC(i), port.Name, macs[i]))
	}
	return args, nil
}

// VPD returns the VPD blob that SeaBIOS-VPD publishes to the guest: the
// firmware's trust anchor, the signing certificate (PEM), as the read-only
// "cert" entry, as on hardware.
func VPD(certPEM []byte) []byte {
	value := len(certPEM)
	length := []byte{byte(value & 127)}
	for value >>= 7; value > 0; value >>= 7 {
		length = append([]byte{byte(value&127) | 128}, length...)
	}
	// One entry (type 1, a string: key length, key, value length as a
	// big-endian base-128 varint, value), then the end marker 0.
	ro := append([]byte{1, 4, 'c', 'e', 'r', 't'}, length...)
	ro = append(ro, certPEM...)
	ro = append(ro, 0)
	// The header, four little-endian uint32s: the magic, the format
	// version, the size of the read-only blob, and the size of the
	// read-write blob, which is empty.
	header := make([]byte, 16)
	binary.LittleEndian.PutUint32(header, 0x43524f53)
	binary.LittleEndian.PutUint32(header[4:], 1)
	binary.LittleEndian.PutUint32(header[8:], uint32(len(ro)))
	binary.LittleEndian.PutUint32(header[12:], 0)
	return append(header, ro...)
}
