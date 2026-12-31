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
	// Setup is a read-only USB stick for the first boot only.
	Setup string
	// USB is this run's writable copy of the folder mounted at /usb.
	USB string
	// RunDir holds the sockets.
	RunDir string
	// BIOS is SeaBIOS-VPD, and VPD the file with the VPD blob that it
	// publishes (OM2200).
	BIOS, VPD string
	// DeviceTree is the machine's device tree (CM8100; see DeviceTree),
	// and Initrd the firmware's initramfs, which the ogvm kernel boots.
	DeviceTree, Initrd string
	// Kernel and Append are the kernel and its command line.
	Kernel, Append string
	// Serial is the serial number.
	Serial string
	// MACs are the network ports' MAC addresses, in port order, and
	// UplinkMAC the internal uplink's, if the model has one.
	MACs      []string
	UplinkMAC string
	// SpareMAC, if set, is the MAC address of one more network card, joined
	// to nothing, which an OM2200's kernel finds before the ports' and so
	// names eth0.
	SpareMAC string
	// SerialSockets gives each serial port a listening socket in RunDir,
	// serial.Socket(n), for the runner's port to connect to; without it,
	// every port is an empty jack.
	SerialSockets bool
	// Backends are what the network ports are joined to, in port order;
	// nil joins none of them to anything.
	Backends []Backend
}

// Backend joins a network port's NIC to a TAP, a private network, or nothing.
type Backend struct {
	TAP     string
	Private netip.Prefix
}

// Both private networks offer DHCP but no gateway, DNS or outbound access.
const restrictedNetwork = "user,id=%s,net=%s,restrict=on,ipv6=off"

// validTAP reports whether name is a valid interface name (1-15 bytes,
// not . or .., without /, : or whitespace) that QEMU's options can carry
// (without a comma).
func validTAP(name string) bool {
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
	if b.TAP != "" {
		if !validTAP(b.TAP) {
			return "", fmt.Errorf("invalid TAP name %q", b.TAP)
		}
		return fmt.Sprintf("tap,id=%s,ifname=%s,script=no,downscript=no", id, b.TAP), nil
	}
	if b.Private.IsValid() {
		// Forward adds inbound connections only after provisioning.
		return fmt.Sprintf(restrictedNetwork, id, b.Private), nil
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
	paths := []string{m.Disk, m.RunDir, m.Kernel}
	if m.Setup != "" {
		paths = append(paths, m.Setup)
	}
	if m.USB != "" {
		paths = append(paths, m.USB)
	}
	switch m.Model.Platform {
	case model.OM2200:
		paths = append(paths, m.BIOS, m.VPD)
	case model.CM8100:
		paths = append(paths, m.DeviceTree, m.Initrd)
	default:
		return nil, fmt.Errorf("unsupported platform %s", m.Model.Platform)
	}
	for _, p := range paths {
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
	if (m.Model.Uplink != nil) != (m.UplinkMAC != "") {
		return nil, errors.New("a MAC address is needed for the uplink, and only for it")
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
	}
	if m.Model.Platform == model.OM2200 {
		args = append(args,
			// ttyS1, the hardware's USB port for a local console, with nothing
			// plugged in. The firmware runs a login on it. Without the port,
			// that fails, and systemd starts it again and again.
			"-serial", "null",
			"-device", "ide-hd,drive=osdisk,bus=ide.1,bootindex=1",
			"-bios", m.BIOS,
			"-fw_cfg", "name=opt/seabios/tpm-platform-auth-handoff,string=1",
			"-fw_cfg", "name=opt/seabios/cert-vpd,file="+m.VPD,
			"-kernel", m.Kernel, "-append", m.Append,
			"-smbios", "type=1,manufacturer=Opengear,product=platypus,sku="+m.Model.Name+",serial="+m.Serial,
			"-smbios", "type=2,manufacturer=Opengear,product=platypus")
		if m.SpareMAC != "" {
			// The kernel gets to the root bus before the ports' buses.
			// QEMU places the card's eight virtual functions 16 slots
			// behind it, one in every other function: behind slot 0x3, at
			// 0x13.0 to 0x14.6, which are free on every model. It refuses
			// the card where they would not fit on the bus, as at 0x10.
			args = append(args, "-netdev", fmt.Sprintf("hubport,id=spare,hubid=%d", len(m.Model.Ports)),
				"-device", "igb,netdev=spare,id=ogvm-spare,bus=pcie.0,addr=0x3,mac="+m.SpareMAC)
		}
	} else {
		// The firmware's initramfs mounts the eMMC, mmcblk0: the ogvm
		// kernel gives the disk that name (see DeviceTree).
		args = append(args,
			"-device", fmt.Sprintf("virtio-blk-device,drive=osdisk,bus=virtio-mmio-bus.%d", cm8100DiskMMIO),
			"-dtb", m.DeviceTree, "-kernel", m.Kernel, "-initrd", m.Initrd, "-append", m.Append)
	}
	args = append(args,
		"-chardev", "socket,id=chrtpm,path="+run(TPMSocket),
		"-tpmdev", "emulator,id=tpm0,chardev=chrtpm",
		"-device", spec.TPMDevice+",tpmdev=tpm0")
	if m.Setup != "" || m.USB != "" {
		// Prepare the controller and drives, but not the USB devices:
		// discovering a stick during early boot can hang the guest.
		args = append(args, "-device", "qemu-xhci,id=usb,bus=pcie.0,addr=0x11")
	}
	if m.Setup != "" {
		// Unplugging the stick would remove a -drive, too, and the runner may
		// have to plug it in again.
		args = append(args, "-blockdev", "driver=raw,node-name=setup,read-only=on,file.driver=file,file.filename="+m.Setup)
	}
	if m.USB != "" {
		// A full host disk should fail a write, not pause the whole VM.
		args = append(args, "-drive", "file="+m.USB+",format=raw,if=none,id=stick,werror=report")
	}
	rundir := ""
	if m.SerialSockets {
		rundir = m.RunDir
	}
	args = append(args, serialArgs(m.Model.Platform, m.Model.SerialPorts, rundir)...)
	network, err := networkArgs(m.Model, m.MACs, m.UplinkMAC, m.Backends)
	if err != nil {
		return nil, err
	}
	return append(args, network...), nil
}

// uplinkSubnet is the subnet of the uplink's user-mode network.
const uplinkSubnet = "10.0.15.0/24"

// cm8100DiskMMIO is the virtio-mmio transport of the CM8100's disk.
const cm8100DiskMMIO = 5

// DumpArgs returns the arguments with which QEMU writes the device tree of
// the machine (without its devices) to path and exits.
func (m Machine) DumpArgs(path string) []string {
	spec := m.Model.Spec()
	return []string{
		"-machine", spec.Machine + ",dumpdtb=" + path, "-accel", spec.Accel, "-cpu", spec.CPU,
		"-smp", fmt.Sprint(m.CPUs), "-m", fmt.Sprint(m.MemoryMiB), "-display", "none", "-nodefaults",
	}
}

// serialArgs places the serial cards. With a runtime directory, each port's
// character device is a socket there that QEMU listens on; the port's UART
// sees carrier while it is connected. Without one, the ports have no
// character device: they are empty jacks, like an unconnected port.
//
// On OM2200, see portsPerCard. On CM8100, the ogvm kernel numbers the buses:
// root port 00:01.0, switch 01:00.0, downstream ports 02:01.0-02:03.0 and
// cards 03:00.0, 04:00.0 and 05:00.0, which on hardware has ports 1-16; 04:00.0
// has 17-32 and 03:00.0 33-48.
func serialArgs(platform model.Platform, ports int, rundir string) []string {
	slot, downstream := "0x2.1", []int{1, 2, 3}
	if platform == model.CM8100 {
		slot, downstream = "0x1.0", []int{3, 2, 1}
	}
	args := []string{
		"-device", "pcie-root-port,id=ogvm-serial-rp,bus=pcie.0,addr=" + slot + ",chassis=33",
		"-device", "x3130-upstream,id=ogvm-serial-up,bus=ogvm-serial-rp",
	}
	for d := 1; d <= 3; d++ {
		args = append(args, "-device", fmt.Sprintf("xio3130-downstream,id=ogvm-serial-dp%d,bus=ogvm-serial-up,addr=0x%d.0,chassis=%d,slot=%d", d, d, 33+d, d))
	}
	for card := range ports / portsPerCard {
		device := fmt.Sprintf("xr17v8358,id=ogvm-serial%d,bus=ogvm-serial-dp%d", card, downstream[card])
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

// networkArgs places each network port's NIC where the firmware expects
// the hardware's: on OM2200, an igb NIC behind a root port that presents
// the hardware NIC's IDs; on CM8100, a virtio NIC on the port's virtio-mmio
// transport (see model.Port). Every port has a backend, since QEMU cannot
// add one later.
func networkArgs(m model.Model, macs []string, uplinkMAC string, backends []Backend) ([]string, error) {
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
		if m.Platform == model.CM8100 {
			args = append(args, "-netdev", netdev,
				"-device", fmt.Sprintf("virtio-net-device,netdev=%s,id=%s,bus=virtio-mmio-bus.%d,mac=%s", port.Name, NIC(i), port.MMIO, macs[i]))
			continue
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
	if u := m.Uplink; u != nil {
		// The switch is not emulated, so the uplink leads nowhere. It has
		// carrier, as on hardware, and the firmware sends on it: its
		// backend must take what it sends, which QEMU's user-mode network
		// does, here restricted to the guest (a hub port alone takes
		// nothing, and stalls the NIC's transmit queue).
		args = append(args, "-netdev", fmt.Sprintf(restrictedNetwork, u.Name, uplinkSubnet),
			"-device", fmt.Sprintf("virtio-net-device,netdev=%s,id=ogvm-%s,bus=virtio-mmio-bus.%d,mac=%s", u.Name, u.Name, u.MMIO, uplinkMAC))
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
