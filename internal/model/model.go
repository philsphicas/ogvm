// Package model describes the Opengear models ogvm emulates: their platform,
// network ports, serial ports and hardware spec.
package model

import (
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Platform is a family of models that share a machine and firmware.
type Platform string

// The platforms.
const (
	// OM2200 is the x86 family, run under KVM.
	OM2200 Platform = "om2200"
	// CM8100 is the 32-bit ARM family, emulated (TCG). It boots the ogvm
	// kernel for the firmware kernel's release, with the firmware's
	// initramfs and a device tree that presents QEMU's virt machine as
	// the hardware.
	CM8100 Platform = "cm8100"
)

// Spec is a platform's emulated hardware.
type Spec struct {
	// Compatible is the RAUC compatible string of the platform's firmware.
	Compatible string
	// DefaultModel is the model created without OGVM_MODEL: the
	// platform's largest.
	DefaultModel string
	// Machine, CPU and Accel are QEMU's -machine, -cpu and -accel.
	Machine, CPU, Accel string
	// Emulator is the QEMU system emulator's program name.
	Emulator string
	// TPMDevice is the QEMU device of the TPM.
	TPMDevice string
	// Console is the kernel's console= argument.
	Console string
	// KernelOptions are appended to the firmware's kernel command line.
	KernelOptions string
	// DefaultCPUs and DefaultMemory (MiB) match the hardware; the
	// minimum and maximum bound OGVM_CPUS and OGVM_MEMORY.
	DefaultCPUs, MinCPUs, MaxCPUs       int
	DefaultMemory, MinMemory, MaxMemory int
	// DiskBytes is the virtual size of a new disk.
	DiskBytes int64
	// LegacyDiskBytes, if not 0, is the size of the disks that ogvm
	// 0.4.0 and older made, which still run as they are.
	LegacyDiskBytes int64
	// Partitions is a new disk's GPT layout, in table order.
	Partitions []Partition
}

// KVM reports whether the platform runs under KVM and needs /dev/kvm;
// otherwise it is emulated.
func (s Spec) KVM() bool { return s.Accel == "kvm" }

// DiskSize reports whether a disk of bytes is one of the platform's: a new
// disk, or one that an older ogvm made.
func (s Spec) DiskSize(bytes int64) bool {
	return bytes == s.DiskBytes || s.LegacyDiskBytes != 0 && bytes == s.LegacyDiskBytes
}

// Partition is one GPT partition, in 512-byte sectors.
type Partition struct {
	Name           string
	Start, Sectors int64
}

// The boot partition is the same on every platform.
const (
	BootStart   int64 = 2048
	BootSectors int64 = 497664
)

const gib int64 = 1 << 30

// cm8100DiskBytes is the size of a CM8148's eMMC: 61194240 sectors.
const cm8100DiskBytes int64 = 61194240 * 512

// layout is the firmware's GPT layout: boot, two rootfs/config slot pairs,
// and nvram filling the rest of the disk, before the backup GPT.
func layout(diskBytes, rootfs, config int64) []Partition {
	parts := []Partition{{"boot", BootStart, BootSectors}}
	start := BootStart + BootSectors
	for i := range 2 {
		parts = append(parts, Partition{fmt.Sprintf("rootfs-%d", i), start, rootfs})
		start += rootfs
		parts = append(parts, Partition{fmt.Sprintf("config-%d", i), start, config})
		start += config
	}
	return append(parts, Partition{"nvram", start, diskBytes/512 - start - 2048})
}

var specs = map[Platform]Spec{
	OM2200: {
		Compatible: "opengear-ogpuma", DefaultModel: "OM2248-10G",
		Machine: "pc-q35-8.2", CPU: "host", Accel: "kvm",
		Emulator: "qemu-system-x86_64", TPMDevice: "tpm-tis", Console: "ttyS0,115200",
		DefaultCPUs: 4, MinCPUs: 1, MaxCPUs: 16,
		DefaultMemory: 8192, MinMemory: 2048, MaxMemory: 32768,
		DiskBytes:  64 * gib,
		Partitions: layout(64*gib, 12505088, 3125248),
		// Early in each boot, the kernel waits for a few ticks of its timer,
		// and panics if they come too late, as they can on a busy host. It
		// does so to find a timer that is wired wrongly. That of QEMU's
		// machine isn't, and Linux leaves this check out if it knows that it
		// runs under KVM.
		KernelOptions: "no_timer_check",
	},
	// The disk is a CM8148's eMMC, partitioned as on the hardware, with
	// 25 GiB of nvram. The firmware discards nvram as it formats it on first
	// boot, and QEMU writes nothing for that, so the qcow2 file grows only
	// with what the guest writes. Disks made by ogvm 0.4.0 and older have
	// 8 GiB, and rootfs partitions of 3145728 sectors; they stay as they
	// are. Once a disk is made, ogvm uses only its boot partition, which is
	// the same on both. With QEMU's highmem=off, virt fits at most 3 GiB
	// of RAM below the 4 GiB boundary.
	CM8100: {
		Compatible: "opengear-ogarmada", DefaultModel: "CM8148-10G",
		// virt cannot use the hardware's Cortex-A9. Turn off integer
		// divide and VFPv4 so programs that need them fail here too.
		Machine: "virt-8.2,highmem=off", CPU: "cortex-a15,idiv=off,vfpv4=off", Accel: "tcg,thread=multi",
		Emulator: "qemu-system-arm", TPMDevice: "tpm-tis-device", Console: "ttyAMA0,115200",
		// The ogvm kernel has every firmware module built in, and the
		// firmware's modules, built for its own kernel, must never load
		// into it. modules_disabled still lets the kernel run modprobe
		// thousands of times during first-boot configuration. Give it a
		// non-executable path: an empty sysctl on the kernel command line
		// leaves /sbin/modprobe in place.
		//
		// Emulation is slow: units get ten minutes to start, and
		// devices ten minutes to appear, not 90 seconds (on a busy host,
		// udev can still be naming the serial ports minutes after systemd
		// starts waiting for the TPM). Kernel messages carry their time,
		// as on OM2200, so that ogvm tells them apart from the firmware's
		// output.
		KernelOptions: "sysctl.kernel.modules_disabled=1 sysctl.kernel.modprobe=/dev/null " +
			"systemd.mask=systemd-modules-load.service " +
			"systemd.default_timeout_start_sec=600 systemd.default_device_timeout_sec=600 " +
			"printk.time=1",
		DefaultCPUs: 2, MinCPUs: 1, MaxCPUs: 8,
		DefaultMemory: 2048, MinMemory: 1024, MaxMemory: 3072,
		DiskBytes:       cm8100DiskBytes,
		LegacyDiskBytes: 8 * gib,
		Partitions:      layout(cm8100DiskBytes, 3129344, 780288),
	},
}

// Platforms lists the platforms.
func Platforms() []Platform { return slices.Sorted(maps.Keys(specs)) }

// SpecFor returns platform's spec.
func SpecFor(platform Platform) (Spec, bool) {
	s, ok := specs[platform]
	return s, ok
}

// PlatformForCompatible maps a RAUC manifest's compatible field to a platform.
func PlatformForCompatible(compatible string) (Platform, bool) {
	for _, field := range strings.Fields(compatible) {
		for p, s := range specs {
			if field == s.Compatible {
				return p, true
			}
		}
	}
	return "", false
}

// Port is one network port, netN, and where its NIC is placed so that the
// firmware names it as on hardware.
type Port struct {
	// Name is the firmware's name for the port, net1 to netN.
	Name string
	// Description says what the hardware port is.
	Description string

	// OM2200: an igb NIC.
	//
	// PCI is the guest PCI address of the port's NIC, which the firmware's
	// udev rules name it by.
	PCI string
	// Slot is the address on pcie.0 of the root port above the NIC.
	Slot string
	// Vendor and Device are the hardware NIC's PCI IDs, which the root
	// port presents.
	Vendor, Device uint16

	// CM8100: a virtio NIC on the virt machine's virtio-mmio transport
	// MMIO (virtio-mmio-bus.MMIO), which the ogvm kernel presents either
	// as an Armada Ethernet controller, named BusID on the SoC's
	// internal bus as on hardware, or as the switch port SwitchPort.
	MMIO       int
	BusID      string
	SwitchPort string
}

// Model is one Opengear SKU.
type Model struct {
	// Name is the SKU, which the firmware reads (as SMBIOS's SKU on
	// OM2200, from the device tree on CM8100) and reports verbatim.
	Name     string
	Platform Platform
	// SerialPorts is the number of front-panel RJ45 serial ports.
	SerialPorts int
	// Ports are the network ports, in netN order.
	Ports []Port
	// FactoryStatic is the port with the factory static address
	// 192.168.0.1/24.
	FactoryStatic string
	// Uplink is the CM8100's internal port from the SoC to its switch,
	// which has no link of its own. The firmware names net3 and net4 only
	// when it exists.
	Uplink *Port
	// Cellular: the SKU has a cellular modem, which is not emulated; the
	// firmware waits for it for five minutes on first boot.
	Cellular bool
}

// Spec returns the model's platform spec.
func (m Model) Spec() Spec { return specs[m.Platform] }

// om2200TenGigPorts places the OM2200 10G models' ports where the firmware's
// udev rules expect the hardware NICs: net1 and net2 are Aquantia AQC100S 10G
// SFP+ ports and net3 an Intel I211 1G copper port. Each is an igb NIC behind
// a root port presenting the hardware NIC's IDs. SeaBIOS numbers the buses
// in slot order: 00:02.0 gets bus 1, the serial switch at 00:02.1 buses 2-6,
// 00:02.2 bus 7 and 00:02.3 bus 8.
var om2200TenGigPorts = []Port{
	{Name: "net1", Description: "10G SFP+ (Aquantia AQC100S)", PCI: "08:00.0", Slot: "0x2.3", Vendor: 0x1d6a, Device: 0xd100},
	{Name: "net2", Description: "10G SFP+ (Aquantia AQC100S)", PCI: "01:00.0", Slot: "0x2.0", Vendor: 0x1d6a, Device: 0xd100},
	{Name: "net3", Description: "1G copper (Intel I211)", PCI: "07:00.0", Slot: "0x2.2", Vendor: 0x8086, Device: 0x1539},
}

// om2200OneGigPorts are the other OM2200 models' ports, Intel i210 1G
// copper/SFP ports, placed in the same way. The firmware's udev rules name the
// one at 07:00.0 net1 when no 10G NIC is present.
var om2200OneGigPorts = []Port{
	{Name: "net1", Description: "1G copper/SFP (Intel i210)", PCI: "07:00.0", Slot: "0x2.2", Vendor: 0x8086, Device: 0x1538},
	{Name: "net2", Description: "1G copper/SFP (Intel i210)", PCI: "01:00.0", Slot: "0x2.0", Vendor: 0x8086, Device: 0x1538},
}

// cm8100Ports are the CM8100-10G models' ports: net1 and net2 are 10G SFP+
// ports on the switch (its ports p10 and p9), and net3 and net4 1G copper
// ports on the SoC's Armada Ethernet controllers. Transport 5 is the disk.
var cm8100Ports = []Port{
	{Name: "net1", Description: "10G SFP+ (switch port p10)", MMIO: 3, SwitchPort: "p10"},
	{Name: "net2", Description: "10G SFP+ (switch port p9)", MMIO: 4, SwitchPort: "p9"},
	{Name: "net3", Description: "1G copper (Armada Ethernet)", MMIO: 1, BusID: "f1070000.ethernet"},
	{Name: "net4", Description: "1G copper (Armada Ethernet)", MMIO: 2, BusID: "f1030000.ethernet"},
}

var cm8100Uplink = &Port{Name: "sw0", Description: "switch uplink", MMIO: 0, BusID: "f1034000.ethernet"}

// family is a set of SKUs: each base with each suffix ("" is the base
// itself). Its cellular SKUs end in its cellular suffix.
type family struct {
	bases    []Model
	suffixes []string
	cellular string
}

// The models' families. Suffixes are ordering codes that the firmware
// treats as the base SKU, offered so that the SKU matches real units (whose
// configuration exports name it, and imports must match):
//   - -US: US power cords.
//   - -DDC: dual DC power supplies, right after the base, so before -L.
//   - -LSP: always last.
//   - -L (OM2200) and -C (CM8100): a cellular modem. The firmware takes a
//     trailing -L or -C as cellular, so no real SKU puts -US or -LSP after
//     it.
//   - -USB (CM8100): eight more USB console ports, which the firmware lists
//     but are not emulated, like the two front ones every model has.
//
// Not supported: the OM2224-24E (its 24-port switch is not emulated), the
// CM8196-10G (96 serial ports), and the CM8116, CM8132 and CM8148 without
// -10G (another board).
var families = []family{
	{
		bases: []Model{
			{Name: "OM2216", Platform: OM2200, SerialPorts: 16, Ports: om2200OneGigPorts, FactoryStatic: "net1"},
			{Name: "OM2232", Platform: OM2200, SerialPorts: 32, Ports: om2200OneGigPorts, FactoryStatic: "net1"},
			{Name: "OM2248", Platform: OM2200, SerialPorts: 48, Ports: om2200OneGigPorts, FactoryStatic: "net1"},
			{Name: "OM2248-10G", Platform: OM2200, SerialPorts: 48, Ports: om2200TenGigPorts, FactoryStatic: "net3"},
		},
		suffixes: []string{"", "-US", "-L", "-LSP", "-DDC", "-DDC-L", "-DDC-LSP"},
		cellular: "-L",
	},
	{
		bases: []Model{
			{Name: "CM8116-10G", Platform: CM8100, SerialPorts: 16, Ports: cm8100Ports, FactoryStatic: "net3", Uplink: cm8100Uplink},
			{Name: "CM8132-10G", Platform: CM8100, SerialPorts: 32, Ports: cm8100Ports, FactoryStatic: "net3", Uplink: cm8100Uplink},
			{Name: "CM8148-10G", Platform: CM8100, SerialPorts: 48, Ports: cm8100Ports, FactoryStatic: "net3", Uplink: cm8100Uplink},
		},
		suffixes: []string{"", "-US", "-C", "-LSP", "-DDC", "-DDC-LSP"},
		cellular: "-C",
	},
	{
		bases: []Model{
			{Name: "CM8116-10G", Platform: CM8100, SerialPorts: 16, Ports: cm8100Ports, FactoryStatic: "net3", Uplink: cm8100Uplink},
			{Name: "CM8148-10G", Platform: CM8100, SerialPorts: 48, Ports: cm8100Ports, FactoryStatic: "net3", Uplink: cm8100Uplink},
		},
		suffixes: []string{"-USB", "-USB-LSP"},
		cellular: "-C",
	},
}

var models = func() []Model {
	var all []Model
	for _, f := range families {
		for _, base := range f.bases {
			for _, suffix := range f.suffixes {
				m := base
				m.Name += suffix
				m.Cellular = strings.HasSuffix(m.Name, f.cellular)
				all = append(all, m)
			}
		}
	}
	return all
}()

// Lookup returns the named model.
func Lookup(name string) (Model, error) {
	for _, m := range models {
		if m.Name == name {
			return m, nil
		}
	}
	return Model{}, fmt.Errorf("unsupported model %q: this version of ogvm supports %s", name, Supported())
}

// Names lists the supported models.
func Names() []string {
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = m.Name
	}
	return names
}

// Supported describes the supported models in a line.
func Supported() string { return strings.Join(Families(), "; ") }

// Families describes the supported models, a family at a time: its bases
// and suffixes.
func Families() []string {
	var parts []string
	for _, f := range families {
		var bases []string
		for _, base := range f.bases {
			bases = append(bases, base.Name)
		}
		if f.suffixes[0] == "" {
			last := len(f.suffixes) - 1
			parts = append(parts, strings.Join(bases, ", ")+", each also with "+strings.Join(f.suffixes[1:last], ", ")+" or "+f.suffixes[last])
			continue
		}
		parts = append(parts, strings.Join(bases, " and ")+" with "+strings.Join(f.suffixes, " or "))
	}
	return parts
}
