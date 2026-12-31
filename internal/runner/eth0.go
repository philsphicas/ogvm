package runner

import "slices"

// eth0Firmware lists the OM2200 firmware versions that ask for the MAC address
// of a network interface eth0 thousands of times during a VM's first boot. The
// VM has none, so each time, the guest's kernel runs modprobe twice, which
// makes up more than half of the time of that boot. On a slow host, it can take
// longer than the firmware allows, which then restarts and begins again. On these
// versions, a VM's first boot has a temporary network card of that name, which
// leads nowhere.
//
// They leave a network card that they do not know out of their configuration.
// A version that did not would keep it there for good. So before adding one,
// compare a new VM on it, with the card, to one without:
//   - The guest logs "Ignoring unrecognized physif eth0".
//   - The output of ogcli export and of sqlite3's .dump of
//     /etc/config/ngcs.db and /etc/config/defaults/ngcs.db is the same, but
//     for the VM's own certificate, keys and password hashes.
//   - The next start, without the card, unlocks the disk, and the guest has
//     no eth0.
//   - A golden image made with the card can be cloned.
//
// Tests replace it.
var eth0Firmware = []string{"26.08.2", "26.11.1"}

// spareMAC is the MAC address index of that network card.
const spareMAC = 14

// eth0Error means that QEMU did not start with the temporary network card.
type eth0Error struct{ error }

// eth0 is whether the boot of an OM2200 on firmware version has the temporary
// network card: only the first of a VM, or of a golden image being made, and
// the first after that version was installed, as by an upgrade.
func (m *machine) eth0(first bool, version string) bool {
	return first && !m.withoutEth0 && slices.Contains(eth0Firmware, version)
}
