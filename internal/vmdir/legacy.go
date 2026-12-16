package vmdir

// Compatibility with OM2200 VMs on the legacy BIOS, seabios-vpd v0.1.0's,
// which ogvm used before its normalized SMBIOS build. It measures the
// SMBIOS tables whole, so the firmware sealed such a VM's disk keys against
// its serial number, CPUs and memory, which therefore cannot change. When
// no such VMs are left, delete this file, the branches marked "Legacy BIOS"
// that use it, and the BIOS's line in assets.txt.

import "github.com/philsphicas/ogvm/internal/model"

// legacyBIOS is the SHA256 of seabios-vpd v0.1.0's bios-vpd.bin.
const legacyBIOS = "c4c2a7a27d9186449d268d3d5e4189f5b8890d8d57007096a2a2bff953d07e4f"

// LegacyBIOS reports whether vm is an OM2200 on the legacy BIOS, whose CPUs
// and memory are fixed at creation.
func (vm *VM) LegacyBIOS() bool {
	return vm.Platform == string(model.OM2200) && vm.Assets.BIOSSHA256 == legacyBIOS
}
