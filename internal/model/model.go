// Package model describes the Opengear models ogvm emulates: their platform,
// network ports, serial ports and hardware spec.
package model

import (
	"fmt"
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
	// DiskBytes is the virtual size of the disk.
	DiskBytes int64
	// Partitions is the disk's GPT layout, in table order.
	Partitions []Partition
}

// KVM reports whether the platform runs under KVM and needs /dev/kvm;
// otherwise it is emulated.
func (s Spec) KVM() bool { return s.Accel == "kvm" }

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
		Compatible: "opengear-ogpuma",
		Machine:    "pc-q35-8.2", CPU: "host", Accel: "kvm",
		Emulator: "qemu-system-x86_64", TPMDevice: "tpm-tis", Console: "ttyS0,115200",
		DefaultCPUs: 4, MinCPUs: 1, MaxCPUs: 16,
		DefaultMemory: 8192, MinMemory: 2048, MaxMemory: 32768,
		DiskBytes:  64 * gib,
		Partitions: layout(64*gib, 12505088, 3125248),
	},
	// The hardware's 1.5 GiB rootfs and 381 MiB config partitions are kept,
	// but not its 29 GiB eMMC: first boot erases nvram, and QEMU writes
	// every block the guest erases. Without highmem, a 32-bit guest has at
	// most 3 GiB.
	CM8100: {
		Compatible: "opengear-ogarmada",
		Machine:    "virt-8.2,highmem=off", CPU: "cortex-a15", Accel: "tcg,thread=multi",
		Emulator: "qemu-system-arm", TPMDevice: "tpm-tis-device", Console: "ttyAMA0,115200",
		// The ogvm kernel has every firmware module built in, and the
		// firmware's modules, built for its own kernel, must never load
		// into it. Emulation is slow: units get ten minutes to start, not
		// 90 seconds. CPU vulnerability mitigations and mmap
		// randomization, which only guard the guest against itself, cost
		// emulated boots about 40% of their time. Kernel messages carry
		// their time, as on OM2200, so that ogvm tells them apart from the
		// firmware's output.
		KernelOptions: "sysctl.kernel.modules_disabled=1 systemd.mask=systemd-modules-load.service " +
			"systemd.default_timeout_start_sec=600 mitigations=off norandmaps printk.time=1",
		DefaultCPUs: 2, MinCPUs: 1, MaxCPUs: 8,
		DefaultMemory: 2048, MinMemory: 1024, MaxMemory: 3072,
		DiskBytes:  8 * gib,
		Partitions: layout(8*gib, 3145728, 780288),
	},
}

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

var models = []Model{
	{Name: "OM2248-10G", Platform: OM2200, SerialPorts: 48, Ports: om2200TenGigPorts, FactoryStatic: "net3"},
	{Name: "CM8148-10G", Platform: CM8100, SerialPorts: 48, Ports: cm8100Ports, FactoryStatic: "net3", Uplink: cm8100Uplink},
}

// Lookup returns the named model.
func Lookup(name string) (Model, error) {
	for _, m := range models {
		if m.Name == name {
			return m, nil
		}
	}
	return Model{}, fmt.Errorf("unsupported model %q: this version of ogvm supports %s", name, strings.Join(Names(), ", "))
}

// Names lists the supported models.
func Names() []string {
	names := make([]string, len(models))
	for i, m := range models {
		names[i] = m.Name
	}
	return names
}
