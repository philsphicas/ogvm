# ogvm

Run Opengear console servers as VMs from unmodified, signed firmware. One container is
one Opengear; the same binary also runs natively on Linux.

This repository never contains Opengear firmware; you supply your own bundle (`.raucb`).

Not affiliated with or endorsed by Opengear. Opengear is a trademark of its owner.

## Status

Work in progress. This version runs the **OM2248-10G** (x86, under KVM) with no network
links: every network port exists but has no carrier, and the 48 serial ports are empty
jacks. Network wiring, serial port cabling, CM8100 and the other models come later.

## Commands

A VM is a directory. Every command takes it as an optional argument, `DIR`, which
defaults to `OGVM_DIR`, else the current directory.

| Command | |
|---|---|
| `ogvm run [DIR]` | Runs the VM in the foreground. An empty `DIR` is first prepared from `OGVM_MODEL` and `OGVM_FIRMWARE`. |
| `ogvm console [DIR]` | Attaches to the Opengear's console. Ctrl+] detaches. |
| `ogvm show [DIR]` | Shows what the VM is and its last observed state. |

## Configuration

Configuration is environment variables only. Unknown `OGVM_*` variables are reported,
with a suggestion when one is a likely typo.

| Variable | |
|---|---|
| `OGVM_MODEL` | The model, needed to prepare a VM: `OM2248-10G`. |
| `OGVM_FIRMWARE` | The firmware bundle, needed to prepare a VM. Later runs check that it is the same bundle. |
| `OGVM_ROOT_PASSWORD` | The root password first boot sets; default `Opengear1`. Set it empty (`OGVM_ROOT_PASSWORD=`) to keep the factory state and provision nothing. |
| `OGVM_HOSTNAME` | The hostname first boot sets; default the node name, `DIR`'s name. |
| `OGVM_CPUS` | vCPUs; default the model's (4). |
| `OGVM_MEMORY` | Memory in MiB; default the model's (8192). |
| `OGVM_DIR` | The VM directory. |
| `OGVM_CONSOLES` | The directory for `console.sock`; default `DIR/consoles`. |
| `OGVM_ASSETS` | The asset store: ogvm's QEMU build and the OM2200 BIOS, pinned by SHA256 in [`internal/assets/assets.txt`](internal/assets/assets.txt); default `/usr/share/ogvm` if it exists, else `~/.cache/ogvm`. A VM keeps using the assets it was created with. |

First-boot provisioning happens once. Once it is complete, changed `OGVM_ROOT_PASSWORD`
and `OGVM_HOSTNAME` values are ignored, with a note; the guest owns its configuration.

## The VM directory

| Entry | |
|---|---|
| `vm.json` | The VM's identity (model, firmware, instance ID, which sets the serial number and MAC addresses), its asset pins, and first-boot provisioning progress. Written by ogvm; not configuration. |
| `disk.qcow2`, `tpm/` | The disk and the software TPM's state. |
| `logs/` | Each boot's serial console log and QEMU log. |
| `consoles/console.sock` | The console, unless consoles live elsewhere. |
| `status.json` | The runner's last published status, which `ogvm show` reads. |
| `tmp/`, `lock` | Runtime files, and the lock that one `ogvm run` holds. |

ogvm prepares a VM only in an empty directory, staging its work inside it and writing
`vm.json` last. If preparation is interrupted, the next `ogvm run` cleans up its own
files and starts again; a directory holding anything else is refused. An interrupted
first-boot provisioning resumes where it stopped.

## The console

`ogvm run` is the only reader of the VM's console. It records every boot in `logs/` and
serves one client at a time on `console.sock`; another client is told the console is
busy. A client stays attached across guest reboots. While first-boot provisioning uses
the console, a client sees the output but its input is discarded.

`ogvm console` is a plain socket client; `socat -,raw,echo=0 UNIX-CONNECT:console.sock`
works too.

## Running natively

ogvm needs Linux with KVM, `swtpm`, `e2fsprogs`, `fdisk` (`sfdisk`) and `squashfs-tools`,
and an asset store:

```sh
make build assets              # build/ogvm, and the assets in ~/.cache/ogvm
mkdir og1 && cd og1
OGVM_MODEL=OM2248-10G OGVM_FIRMWARE=/path/to/bundle.raucb ../build/ogvm run
../build/ogvm console          # from another terminal, in og1
```

## Development

`make test` runs `go vet` and the tests, `make lint` runs golangci-lint. Tests that need
firmware are not part of this repository.

## License

MIT; see [LICENSE](LICENSE).
