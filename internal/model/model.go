// Package model describes the Opengear models ogvm emulates: their platform,
// network ports, serial ports and hardware spec.
package model

import (
	"fmt"
	"strings"
)

// Platform is a family of models that share a machine and firmware.
type Platform string

// OM2200 is the x86 family, run under KVM.
const OM2200 Platform = "om2200"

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
	// DefaultCPUs and DefaultMemory (MiB) match the hardware; the
	// minimum and maximum bound OGVM_CPUS and OGVM_MEMORY.
	DefaultCPUs, MinCPUs, MaxCPUs       int
	DefaultMemory, MinMemory, MaxMemory int
	// DiskBytes is the virtual size of the disk.
	DiskBytes int64
	// Partitions is the disk's GPT layout, in table order.
	Partitions []Partition
}

// KVM reports whether the platform needs /dev/kvm.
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

// Port is one network port, netN.
type Port struct {
	// Name is the firmware's name for the port, net1 to netN.
	Name string
	// Description says what the hardware port is.
	Description string
	// PCI is the guest PCI address of the port's NIC, which the firmware's
	// udev rules name it by.
	PCI string
	// Slot is the address on pcie.0 of the root port above the NIC.
	Slot string
	// Vendor and Device are the hardware NIC's PCI IDs, which the root
	// port presents.
	Vendor, Device uint16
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
	{"net1", "10G SFP+ (Aquantia AQC100S)", "08:00.0", "0x2.3", 0x1d6a, 0xd100},
	{"net2", "10G SFP+ (Aquantia AQC100S)", "01:00.0", "0x2.0", 0x1d6a, 0xd100},
	{"net3", "1G copper (Intel I211)", "07:00.0", "0x2.2", 0x8086, 0x1539},
}

var models = []Model{
	{Name: "OM2248-10G", Platform: OM2200, SerialPorts: 48, Ports: om2200TenGigPorts, FactoryStatic: "net3"},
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
