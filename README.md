# ogvm

Run Opengear console servers as VMs from unmodified, signed firmware: OM2200 (x86, KVM)
and CM8100 (32-bit ARM, QEMU emulation). One container is one Opengear, usable as a
containerlab node; the same binary also runs natively on Linux.

This repository never contains Opengear firmware; you supply your own.

Not affiliated with or endorsed by Opengear. Opengear is a trademark of its owner.

Work in progress.

## Development

`make build` builds `build/ogvm`, `make test` runs `go vet` and the tests with the race
detector, and `make lint` runs golangci-lint. CI runs the same.
