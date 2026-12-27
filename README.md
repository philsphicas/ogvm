# ogvm

Run Opengear console servers as VMs from unmodified, signed firmware. One container is
one Opengear.

This repository never contains Opengear firmware; you supply your own bundle (`.raucb`).

Not affiliated with or endorsed by Opengear. Opengear is a trademark of its owner.

## Status

Work in progress. This version runs the OM2200 models (x86, under KVM) and the CM8100-10G
models (32-bit ARM, emulated; see [CM8100](#cm8100)), as listed in [Models](#models).
Use `docker run -p` for the [web GUI and SSH](#web-gui-and-ssh), or wire the Opengear's
[network ports](#network-ports) to the container's interfaces `net1`-`netN` in a lab.
The serial ports listen on Unix sockets, which a patch panel cables to other
consoles (see [Serial ports](#serial-ports)).
Their firmware upgrades itself as on hardware (see [Firmware upgrades](#firmware-upgrades)).

## Models

| Models | Serial ports | Network ports | Factory static address on |
|---|---|---|---|
| OM2216, OM2232, OM2248 | 16, 32, 48 | `net1`, `net2`: 1G copper/SFP | `net1` |
| OM2248-10G | 48 | `net1`, `net2`: 10G SFP+; `net3`: 1G copper | `net3` |
| CM8116-10G, CM8132-10G, CM8148-10G | 16, 32, 48 | `net1`, `net2`: 10G SFP+ (switch ports); `net3`, `net4`: 1G copper | `net3` |

Each also comes with the hardware's ordering suffixes: the OM2200 models with `-US`, `-L`,
`-LSP`, `-DDC`, `-DDC-L` or `-DDC-LSP` (as in `OM2248-10G-DDC-L`), the CM8100 models with
`-US`, `-C`, `-LSP`, `-DDC` or `-DDC-LSP`, and the CM8116-10G and CM8148-10G also with
`-USB` or `-USB-LSP`: 50 SKUs in all. The firmware gets the SKU in full, as on hardware, so
configuration exports name it as a real unit's do.

- `-L` (OM2200) and `-C` (CM8100): a cellular modem, which isn't emulated. The firmware
  waits five minutes for it on first boot.
- `-USB`: eight more USB console ports, which the firmware lists but which aren't emulated,
  like the two front ones that every model lists.
- `-US`, `-DDC` and `-LSP` (power cords, power supplies and an ordering code): as the model
  without them.

Not supported: the OM2224-24E (its 24-port switch isn't emulated), the CM8196-10G (96 serial
ports), and the CM8116, CM8132 and CM8148 without `-10G` (another board).

## Quick start (container)

```sh
make image                     # builds ogvm:dev
docker run -d --name og1 --hostname og1 \
  --device /dev/kvm -v og1-data:/data \
  -v /path/to/OM22xx-25.11.9-production-signed.raucb:/firmware.raucb:ro \
  ogvm:dev
docker logs -f og1             # preparation, boot and first-boot provisioning
docker exec -it og1 ogvm console   # the Opengear's console; Ctrl+] detaches
docker exec og1 ogvm show
```

ogvm finds the bundle at `/firmware.raucb` and, without `OGVM_MODEL`, creates the largest
model for it: here an OM2248-10G. For a CM8148-10G, mount a CM81xx bundle instead; it
needs no `/dev/kvm`. See [CM8100](#cm8100) for boot times and CPU requirements.

On its first start the container verifies the bundle, builds the VM's disk in `/data`
and boots it. First-boot provisioning then logs in on the console, does the firmware's
forced password change to `OGVM_ROOT_PASSWORD` (default `Opengear1`), gives ports any
static addresses (`OGVM_NETn_ADDR`), sets the hostname to the node name, applies any
startup config (`OGVM_STARTUP_CONFIG`) and logs out again. Log in as `root` with that
password, unless the startup config changes it.

Leave the host CPU to spare for the first boot. The firmware restarts when one of the
services that set up its configuration takes longer than its time limit, 2 or 10 minutes,
as on a slow host or with many VMs booting at once. ogvm starts it again, but gives up
after the third restart in a row: then give the VM more CPUs, or start fewer at the same
time.

`/data` holds the whole VM, here in the volume `og1-data`: a new container with the same
volume continues the same VM, with the same identity, without repeating provisioning.
Without `-v og1-data:/data`, the VM is kept in the container, and removing the container
deletes it (see [Keeping a VM](#keeping-a-vm)). Guest reboots happen inside the container;
powering the guest off ends the container (exit status 0); `docker stop` stops QEMU cleanly.

## Firmware

ogvm never contains firmware: you supply an Opengear firmware bundle (`.raucb`), from
Opengear's customer portal (which needs a login). One bundle serves
every model of its platform. ogvm verifies the bundle (its pinned signer, its platform and,
on CM8100, that it has the ogvm kernel for the firmware's kernel) when it creates a VM, the
only time it needs it, and fails clearly if it can't use it.

| Platform | Firmware | Kernel |
|---|---|---|
| OM2200 (`OM22xx-*.raucb`) | 22.11.0, 25.11.9, 26.08.2, 26.11.1 tested | the firmware's own |
| CM8100 (`CM81xx-*.raucb`) | 25.11.9, 26.08.2, 26.11.0, 26.11.1 | the ogvm kernel for the firmware's: `6.6.84-og`, `6.6.142-og`, `6.18.33-og`, `6.18.57-og` |

An OM2200 boots the firmware's own kernel, so other versions should work too. A CM8100
needs an ogvm kernel for the firmware kernel's release (see [CM8100](#cm8100)); ogvm names
the releases it has when a bundle's kernel isn't one of them.

The simplest way is to mount the bundle at `/firmware.raucb`:

```sh
docker run -d --name og1 --device /dev/kvm \
  -v ./OM22xx-26.11.1-production-signed.raucb:/firmware.raucb \
  ghcr.io/philsphicas/ogvm:VERSION
```

Without `OGVM_MODEL`, ogvm creates the largest model of the bundle's platform and says so
in its log: here an OM2248-10G, and from a CM81xx bundle a CM8148-10G, which needs no
`/dev/kvm`. Set `OGVM_MODEL` for another model (see [Models](#models)).

### Where ogvm looks

When it creates a VM, ogvm takes the bundle from the first of these places that is there:

1. `OGVM_FIRMWARE`, a bundle or a folder holding one
2. the image's own bundle, `/usr/share/ogvm-firmware/firmware.raucb` (see
   [An image with the bundle in it](#an-image-with-the-bundle-in-it))
3. `/firmware.raucb`
4. the folder `/firmware`

In a folder, ogvm takes the one `.raucb` file, also from a subfolder, and ignores hidden
files and folders; if there is none, or more than one, it says what is there. In an image
with its own bundle, the other places may only hold the same bundle. Once the VM exists,
ogvm no longer needs the bundle and doesn't look for it; it only checks that
`OGVM_FIRMWARE`, if set, names the bundle the VM was created from.

ogvm runs as UID 1000, so that user must be able to read the bundle, such as after
`chmod a+r` (`a+rx` for a folder). Where the file named with `-v` isn't there, Docker
creates an empty folder of that name on the host, owned by root, and mounts it: ogvm then
says that the path is probably wrong. And `-v` takes a name without a `/` for a volume:
write `./FILE.raucb` for a file in the current folder.

### An image with the bundle in it

A firmware image is an ogvm image with the bundle at
`/usr/share/ogvm-firmware/firmware.raucb`, readable by all. A container of it needs no
mount and no variables:

```sh
docker run -d --name og1 ogvm-cm8100:26.11.1-ogvmVERSION
```

creates a CM8148-10G (an OM2200 also needs `--device /dev/kvm`). A firmware image holds
proprietary firmware: never push it to a public registry.

To build one from a bundle on disk, with this repository:

```sh
make firmware-image BUNDLE=/path/to/CM81xx-26.11.1-production-signed.raucb \
  BASE=ghcr.io/philsphicas/ogvm:VERSION      # BASE defaults to ogvm:dev (make image)
```

builds `ogvm-cm8100:26.11.1-ogvmVERSION` (and `ogvm-cm8100:26.11.1`), and pushes nothing.

Elsewhere, such as in a pipeline that pushes the image to a private registry, nothing from
this repository is needed. With the bundle beside it, this Dockerfile is the whole build,
for plain `docker build`, `az acr build`, Azure Pipelines' Docker task or
`docker/build-push-action`:

```dockerfile
FROM ghcr.io/philsphicas/ogvm:VERSION
COPY --chmod=0444 CM81xx-26.11.1-production-signed.raucb /usr/share/ogvm-firmware/firmware.raucb
```

Where the bundle comes in an image that holds nothing but the bundle, copy it from there
(adjust `/*.raucb` to where that image keeps it; it must match exactly one file):

```dockerfile
FROM registry.example.com/firmware/cm81xx:26.11.1 AS firmware
FROM ghcr.io/philsphicas/ogvm:VERSION
COPY --from=firmware --chmod=0444 /*.raucb /usr/share/ogvm-firmware/firmware.raucb
```

Name the image `ogvm-PLATFORM:FIRMWARE-ogvmVERSION`, as `make firmware-image` does, with
the platform (`om2200` or `cm8100`) and the firmware's version from the bundle's manifest
(`unsquashfs -cat BUNDLE manifest.raucm`). The examples in
[`examples/pipelines/`](examples/pipelines) fetch a bundle from Azure Storage, build the
image and push it to an Azure Container Registry, from GitHub Actions or Azure Pipelines.

To use an image from a private Azure Container Registry in containerlab, which pulls with
the Docker daemon's credentials, log in first:

```sh
az acr login --name REGISTRY          # or docker login REGISTRY.azurecr.io
```

and give the node `image: REGISTRY.azurecr.io/ogvm-cm8100:26.11.1-ogvmVERSION`, without
the bundle's bind.

### Mounting an image directly

An image that holds the bundle, readable by all users, can also be mounted at `/firmware`,
without building anything. `docker run` doesn't pull such an image, so pull it first:

```sh
docker pull registry.example.com/firmware/cm81xx:26.11.1
docker run -d --name og1 \
  --mount type=image,source=registry.example.com/firmware/cm81xx:26.11.1,target=/firmware \
  ghcr.io/philsphicas/ogvm:VERSION
```

This needs a Docker Engine that can mount images (`--mount type=image`): it worked with
Docker Engine 29.10.2, and 27.5.1 refuses it (`mount type unknown`).

## Commands

The container starts with `ogvm run`. Use `docker exec` for the other commands, as in
the [quick start](#quick-start-container). Each takes the VM directory as an optional
argument, `DIR`, which defaults to `OGVM_DIR`, else `/data`.

| Command | |
|---|---|
| `ogvm run [DIR]` | Runs the VM in the foreground. An empty `DIR` is first prepared from a firmware bundle (see [Firmware](#firmware)). |
| `ogvm console [DIR]` | Attaches to the Opengear's console. Ctrl+] detaches. |
| `ogvm show [DIR]` | Shows what the VM is and its last observed state. |
| `ogvm show --json [DIR]` | Prints the runner's status snapshot, `status.json` (see [Waiting for a VM](#waiting-for-a-vm)). |

## Configuration

Configuration is environment variables only. Unknown `OGVM_*` variables are reported,
with a suggestion when one is a likely typo.

| Variable | |
|---|---|
| `OGVM_MODEL` | The model of a new VM, such as `OM2248-10G` or `CM8148-10G` (see [Models](#models)); default the largest for the bundle's platform, the OM2248-10G or the CM8148-10G. |
| `OGVM_FIRMWARE` | The firmware bundle of a new VM, or a folder holding it; default the image's own, else the one at `/firmware.raucb` or in `/firmware` (see [Where ogvm looks](#where-ogvm-looks)). Later runs check that it is the VM's bundle. |
| `OGVM_ROOT_PASSWORD` | The root password first boot sets; default `Opengear1`. Set it empty (`OGVM_ROOT_PASSWORD=`) to keep the factory state and provision nothing. |
| `OGVM_NETn_ADDR` | A static IPv4 address, with its prefix length, that first boot gives port `netn`, such as `10.0.1.2/30`; see [Static addresses](#static-addresses). |
| `OGVM_NETn_GATEWAY` | A gateway for that address, such as `10.0.1.1`. At most one port has one. |
| `OGVM_HOSTNAME` | The hostname first boot sets; default the containerlab node name, else the container's hostname. |
| `OGVM_STARTUP_CONFIG` | A startup config, in the format of `ogcli export`, that first boot applies last: the path of a file, or, if the value has a line break, the config itself; see [Startup config](#startup-config). |
| `OGVM_CPUS` | vCPUs for this run; default those the VM was created with, and at creation the model's: 4 on OM2200 (1-16), 2 on CM8100 (1-8). See below for VMs where they are fixed. |
| `OGVM_MEMORY` | Memory in MiB for this run; default that the VM was created with, and at creation the model's: 8192 on OM2200 (2048-32768), 2048 on CM8100 (1024-3072). |
| `OGVM_GOLDEN_MAKE` | `1` to make a golden image in an empty directory: a VM in its factory state, which ogvm powers off at its first login prompt and never runs again. It provisions nothing, so `OGVM_ROOT_PASSWORD` (other than empty), `OGVM_HOSTNAME`, `OGVM_NETn_ADDR`, `_GATEWAY` and `OGVM_STARTUP_CONFIG` are refused. |
| `OGVM_GOLDEN` | The absolute path of a golden image (made with `OGVM_GOLDEN_MAKE`, typically mounted read-only), to create the VM in an empty directory as its clone: its disk is an overlay on the golden image's, so the golden image must stay at that path, unchanged, for as long as the clone exists. The clone has the golden image's model and firmware (`OGVM_MODEL` and `OGVM_FIRMWARE` may only repeat them; in a firmware image, it must be of the image's bundle), starts with its CPUs and memory, and has its own instance ID, so its own MAC addresses and serial number; a clone of an OM2200 golden image on the legacy BIOS keeps its serial number, CPUs and memory, which its disk encryption keys are sealed to (see [Golden images](#golden-images)). First-boot provisioning is as for any VM, and also gives the clone its own SSH keys, HTTPS certificate and machine ID; with provisioning opted out, it keeps the golden image's. |
| `OGVM_DIR` | The VM directory. |
| `OGVM_CONSOLES` | The directory for `console.sock` and the serial ports' `port01.sock` to `port48.sock`; default `/consoles/NODE` if the container has a `/consoles` (the image has none, so it is a mount of the lab's consoles directory, or of `/consoles/NODE` itself), else `DIR/consoles`. |
| `OGVM_ASSETS` | The asset store (see [In the container](#in-the-container)); default `/usr/share/ogvm`. |

First-boot provisioning happens once. Once it is complete, changed `OGVM_ROOT_PASSWORD`,
`OGVM_NETn_ADDR`, `OGVM_NETn_GATEWAY`, `OGVM_HOSTNAME` and `OGVM_STARTUP_CONFIG` values are
ignored, with a note; the guest owns its configuration.

The guest is still busy with the rest of its first boot while ogvm provisions it. So ogvm
gives its own work there, the console's root shell and the firmware's configuration server,
about ten times the default CPU weight. It changes only the guest's running cgroups, and the
root shell changes them back as it exits.

`OGVM_CPUS` and `OGVM_MEMORY` apply to each run; a run without them uses the values the VM
was created with, which `vm.json` records. `ogvm show` gives both. Until ogvm adopted the
normalized OM2200 BIOS (see [The OM2200 BIOS](#the-om2200-bios)), every VM's were fixed at
creation, a CM8100's only for consistency, since nothing it boots measures them.

Legacy BIOS: an OM2200 VM on the legacy BIOS cannot change them. Its firmware sealed its
disk keys to the TPM against measurements that include the CPU count and memory size, so
it cannot boot with others: on later runs, leave them unset (or set them to the recorded
values); a different value is an error, and `ogvm show` says "fixed at creation (legacy
BIOS)". This goes when the legacy BIOS does.

A VM directory made by a build of ogvm before v0.1.0 is refused: recreate it. An ogvm that
predates startup configs or golden images refuses a VM directory whose `vm.json` this
version has written. v0.2.0, which reads it, required the exact QEMU build and CM8100
kernels recorded in `vm.json`: once this version has booted a VM on others, v0.2.0 refuses
it unless its asset store has them ("this VM needs an ogvm whose asset store has it").

## Web GUI and SSH

To try the Opengear, put `-p 8443:443 -p 2222:22` before the image name in `docker run`.
Watch `docker logs -f og1` for the line with the container ports and login, or run
`docker exec og1 ogvm show`. Open [https://localhost:8443](https://localhost:8443)
(expect a warning about the Opengear's own certificate) or run `ssh -p 2222 root@localhost`.
Sign in as `root`. First-boot provisioning sets the password to `Opengear1` unless
you set another password with `OGVM_ROOT_PASSWORD` or in a startup config.

ogvm waits for provisioning to finish before opening the ports. **`OGVM_ROOT_PASSWORD=`
skips provisioning and opens the ports from the start.** On a fresh VM that leaves
the factory password, `default`, in effect. Making a golden image opens neither port.

Only give people you trust access to these ports. Docker publishes them on all host
interfaces by default. To publish only on localhost, use
`-p 127.0.0.1:8443:443 -p 127.0.0.1:2222:22` instead. Other containers on the same
Docker network can still connect directly to ports 443 and 22, even without `-p`.
With `--network host`, ogvm tries to open the host's own ports 443 and 22, which must
be free and available to unprivileged processes. If ogvm can't open a port, it logs
why and the VM still runs.

ogvm connects the model's last port (`net2`, `net3` or `net4`) to a private network
and forwards HTTPS and SSH to its DHCP address. The other ports have no link. The
private network gives the Opengear no gateway, DNS or way out to the host, other
containers or the internet. Keep that port and DHCP enabled in the Opengear: turning
either off leaves only the [console](#the-console).

A static address set with `OGVM_NETn_ADDR` leaves DHCP on. ogvm picks a private network
that avoids those addresses and their gateways. If you set addresses in the Opengear
or a [startup config](#startup-config), leave that network clear (`ogvm show` lists it).

HTTPS and SSH share a limit of 64 connections, which one client can use up. The
Opengear sees everyone who connects this way as one address. **Three wrong passwords
in a minute lock everyone using these ports out for a minute.**

If the container can [wire links](#links-in-the-container), as with `--privileged`,
ogvm leaves **every** port for the lab, even before the first link arrives. It doesn't
listen on 443 or 22, so `-p` won't work. Use the Opengear's addresses on those links
instead, or omit `--privileged` and `--cap-add NET_ADMIN` to try it with `-p`.

## Network ports

Every port of the model always exists in the VM, as on the hardware. A port without a
link has no carrier. Port numbers are checked against the model.

| Models | Ports |
|---|---|
| OM2216, OM2232, OM2248 | `net1`, `net2`: 1G copper/SFP |
| OM2248-10G | `net1`, `net2`: 10G SFP+; `net3`: 1G copper |
| CM8116-10G, CM8132-10G, CM8148-10G | `net1`, `net2`: 10G SFP+ (switch ports); `net3`, `net4`: 1G copper |

The private link for the [web GUI and SSH](#web-gui-and-ssh) gets carrier once first-boot
provisioning is done. Lab links get carrier as the guest starts, except when `OGVM_NETn_ADDR`
replaces the factory static address (192.168.0.1/24 on `net3`, or `net1` on models without
`net3`). That port too waits until first-boot provisioning is done, so the factory
address never appears on its link. The firmware accepts configuration on a port without
carrier and applies its addresses once carrier comes up. A port with carrier during
provisioning may drop its connection for a few seconds as the firmware reloads its
network configuration after the address and hostname steps.

### Static addresses

In its factory configuration, the Opengear runs DHCP and IPv6 autoconfiguration on every
port, and has the static address 192.168.0.1/24 on `net3` (on models with a `net3`; else
`net1`). `OGVM_NETn_ADDR` gives port `netn` a static IPv4 address during first-boot
provisioning, after the password change and before the hostname:

- On the factory-static port, it replaces the factory's static address, in the same
  connection. On any other port, it adds a static connection.
- DHCP, IPv6 autoconfiguration, other connections and firewall zones are left as they
  are. (`net1` and `net3` are in the `wan` zone, `net2` and `net4` in `lan`.)
- `OGVM_NETn_GATEWAY` needs `OGVM_NETn_ADDR` on the same port and must be another host in
  its prefix: the other address of a /31; a /32 cannot have one. At most one port has a
  gateway.
- Each address is read back with `ogcli`, and its progress recorded in `vm.json`, so an
  interrupted first boot resumes where it stopped.

```yaml
      env:
        OGVM_NET3_ADDR: 10.0.1.2/30
        OGVM_NET3_GATEWAY: 10.0.1.1
```

Without `OGVM_NETn_ADDR` on the factory-static port, 192.168.0.1 appears on its link
as soon as it has carrier.

### Links in the container

The container's interface named after a port, such as the containerlab endpoint
`og1:net2`, is that port's link. ogvm joins it to the port's TAP with `tc` mirred
redirects both ways, so every frame passes unchanged, LLDP, STP and LACP included. It
watches the container's interfaces throughout: a link present at start, added later, or
removed and added again is wired; when the link's peer goes down, so does the port's
carrier. The TAP takes the link's MTU. The container's own network stack is kept off
both (no IPv6 addresses), and `eth0`, the container's management interface, is never
connected to the VM. Other interfaces are reported as not connected.

Wiring needs `--cap-add NET_ADMIN` and `--device /dev/net/tun`, and `ogvm run` starting as
root (the image's default): its root process stays to wire links as they come and go,
while the VM runs unprivileged. Without either, or with a non-root `--user`, ogvm uses
the last port for the [web GUI and SSH](#web-gui-and-ssh) instead. If a link appears,
ogvm tells you how to recreate the container to wire it.

In containerlab, with the node as in [In containerlab](#in-containerlab):

```yaml
  nodes:
    og1:
      # ... as in "In containerlab"
      devices: [/dev/kvm, /dev/net/tun]
      cap-add: [NET_ADMIN]
    host1:
      kind: linux
      image: alpine
  links:
    - endpoints: ["og1:net3", "host1:eth1"]
```

### How the firmware uses its ports

Observed on an OM2248-10G with firmware 25.11.9; on a CM8148-10G with firmware 26.11.0,
the default routes' metrics and the reachability below were checked, and match.

**Routing.** For each port `netn` with a gateway, the firmware installs a default route:
with metric 110000000+n for a static gateway (`OGVM_NETn_GATEWAY`), 111000000+n for one
learned by DHCP. So a static gateway wins over any DHCP default, and among DHCP defaults
the lowest-numbered port's wins. This holds at boot, across DHCP renewals and after a
reboot. When the port with the static gateway lost carrier, its address and routes were
withdrawn and the best DHCP default took over; they returned with the carrier. The firmware also keeps a routing table
per port, selected by firewall mark.

**Reachability.** SSH (22) and HTTPS (443) answer on every port, in both firewall zones,
at static and DHCP addresses alike; HTTP (80) does not.

**LLDP.** The firmware's LLDP service is off by default (`ogcli update services/lldp
enabled=true` turns it on). LLDP frames pass the container's links both ways.

**A temporary `eth0`.** When an OM2200 VM with firmware 26.11.1 boots for the first time, the
guest has one more interface, `eth0`, which leads nowhere. This firmware asks for the MAC
address of `eth0` thousands of times while it sets up its ports. If there is no such
interface, the guest's kernel starts `modprobe` twice each time, and the first boot takes
about twice as long. The firmware doesn't configure the interface. It stays until the VM is
restarted or reboots; from then on, the guest only has its own ports. VMs with other firmware
versions don't get it, and neither do clones and upgrades.

## Startup config

`OGVM_STARTUP_CONFIG` configures the Opengear on its first boot with its own format, as
containerlab's `startup-config` does for other kinds: a script of `ogcli` commands such
as `ogcli export` writes. First boot applies it with `ogcli import`, in the same root
shell, after the root password, static addresses and hostname, so that it wins.

Its value is the path of a file, bind-mounted into the container, or, if it has a line
break, the config itself, as a YAML block gives:

```yaml
      env:
        OGVM_STARTUP_CONFIG: /startup-config.cfg
      binds:
        - startup-config.cfg:/startup-config.cfg:ro
```

```yaml
      env:
        OGVM_STARTUP_CONFIG: |
          ogcli update services/lldp <<'END'
            enabled=true
          END
```

[`examples/containerlab/startup-config.cfg`](examples/containerlab/startup-config.cfg)
changes root's password, adds a user, gives `net1` a static address and turns LLDP on;
[`startup-config.clab.yml`](examples/containerlab/startup-config.clab.yml) is a lab that
uses it.

**The format** is what the firmware's `ogcli import` reads:

- Each command is `ogcli OPERATION ENTITY <<'END'`, its fields one per line, then `END`;
  `ogcli import` refuses one that gives its fields as arguments. `ogcli export` writes
  `merge` for lists, such as `users` and `conns`, and `replace` for single items, such as
  `services/lldp`; `update`, which sets only the fields given, and `create` work too.
  `ogcli help ENTITY` on the Opengear lists an entity's fields.
- A `merge` replaces the records with the same identifier (the user name for `users`,
  the name for `conns`) and adds the others; every field of a record must be given.
  The firmware names the connections it adds itself (`conn-9`), so a name only matches
  an existing connection, such as the factory's `default-conn-1` on the factory-static
  port; importing a `merge conns` that adds one twice is refused as a duplicate. Records
  not in the startup config are left as they are, so the addresses that `OGVM_NETn_ADDR`
  gave stay unless the startup config changes those connections.
- A header of `VERSION="..."` and `SKU="..."` lines, which `ogcli export` writes first,
  makes `ogcli import` refuse the config unless they name the firmware's version and the
  model. ogvm checks them as it creates the VM, before building its disk (and the SKU
  on later runs too, while provisioning is pending). Without them, `ogcli import` does
  not check the model and version.
- Lines starting with `#`, blank lines and CRLF line endings are fine.
- In a command with `--secrets=obfuscate`, as `ogcli export` writes them, secrets must
  be obfuscated, as an export has them; without it, they may be given in clear. Users'
  passwords are given as `hashed_password`, a SHA-512 crypt hash
  (`openssl passwd -6`).
- At most 1 MiB. It is copied to the guest through the console, at about 2 KB a second
  on an OM2248-10G: its whole export, about 75 KB, is copied and applied in about a
  minute.

Obfuscated secrets move between units: an OM2248-10G's export, with SNMP passwords and
communities and its HTTPS certificate's key obfuscated, applied as another VM's startup
config, gave that VM the same secrets in clear (`ogcli --secrets=cleartext get
services/snmpd`) and the same certificate. A whole export also carries the unit's
hostname (`system/admin_info`), which then replaces `OGVM_HOSTNAME`, and its root
password.

**The root password.** First boot still sets `OGVM_ROOT_PASSWORD` first: the firmware
makes root change its password before anything else. A startup config may then set
root's password, as a real unit's export does (`merge users` with root's hash). ogvm
stays logged in throughout and confirms the logout as usual.

**Errors.** If `ogcli import` refuses the config, the firmware rolls it back; ogvm logs
what `ogcli` said, logs out and leaves provisioning pending, and the console is released.
Fix it, then start ogvm again, which reads it as it starts: restart the container if
`OGVM_STARTUP_CONFIG` names a file; if the config is the variable's value, recreate the
container (`containerlab deploy` does, for a changed `env`). A new container continues
the VM with the same volume or folder mounted at `/data` (or at `OGVM_DIR`, if set), and
otherwise starts a new VM (see [Keeping a VM](#keeping-a-vm)). Provisioning then applies
the config. `ogcli import` failing in any other way counts as an interrupted import.

**Interruptions.** The firmware commits an import in several steps, and its services
take some of them up only later, so a container stopped during an import can leave part
of the config applied, perhaps not yet in effect. So before the import, ogvm saves the
guest's configuration with `ogcli export`, to `/etc/ogvm-before-startup-config` in the
guest, and records that the import started. After an interrupted import, the next boot
restores that configuration with `ogcli restore`, which undoes whatever part was applied,
then imports the startup config `OGVM_STARTUP_CONFIG` gives then, if any (normally the
same one), and removes the saved configuration. ogvm
cannot do that if root's password no longer works (the interrupted import presumably
changed it), and does not if the restore fails, or the configuration was not saved:
provisioning then ends, and ogvm warns that the guest may hold part of the startup config,
as `ogvm show` reports. Recreate the VM to apply it whole, or, as root, restore the saved
configuration, if there is one, with `ogcli restore /etc/ogvm-before-startup-config`.

**If the firmware's `ogcli` crashes** (a Python traceback, rather than a refusal) on the
import or on that restore, the next boot tries once more. An import that crashes again
is taken as a crash on that startup config: ogvm fails provisioning with the exception,
as `ogvm show` reports, restores the configuration from before it at the next boot (the
firmware refuses a restore after a crash until the guest reboots), and doesn't import
that startup config again. Fix it as for a refused one. A restore that crashes again
ends as one that fails.

**Once applied** it is not applied again: the guest owns its configuration, and a changed
`OGVM_STARTUP_CONFIG` is ignored, with a note. `ogvm show` reports the SHA256 of the
startup config applied. The opt-out (`OGVM_ROOT_PASSWORD=`) skips it with the rest of
provisioning.

## Keeping a VM

ogvm keeps the VM in `/data`, and what is there decides how long the VM lasts:

- **Nothing mounted at `/data`:** the VM is kept in the container. It lasts through
  `docker stop`, `docker start` and `docker restart`, and removing the container
  (`docker rm`, or `containerlab destroy`) deletes it. A new container starts a new VM.
- **A volume or a folder mounted at `/data`:** the VM is kept there, outside the
  container. A new container with the same mount continues the same VM, with the same
  identity, without repeating first-boot provisioning:

  ```sh
  docker run ... -v og1-data:/data ...           # a volume, which Docker creates
  docker run ... -v "$PWD/og1-data:/data" ...    # a folder
  ```

  ogvm runs the VM as UID 1000: a folder must be empty, or already belong to 1000 (see
  [In the container](#in-the-container)). For containerlab, see
  [In containerlab](#in-containerlab).

When ogvm creates a VM, it logs which of the two it is, and `ogvm show` says so after the
directory, if ogvm can tell (that needs Linux 5.8 or later on the host).

**Moving a VM to a newer ogvm.** Only a VM in a volume or folder can move, since a
container keeps the image it was created from. Remove the container, and create one from
the newer image with the same mount and settings:

```sh
docker stop og1 && docker rm og1
docker run -d --name og1 ... -v og1-data:/data ghcr.io/philsphicas/ogvm:NEWER
```

The VM keeps its identity, firmware and configuration, and runs on the newer ogvm's QEMU
and kernels (see [In the container](#in-the-container)). A clone also needs its golden
image in the new container, unchanged and at the same path, such as from the same mount
(see [Golden images](#golden-images)), and so does a clone copied out of its container
as below.

**Getting a VM out of its container.** A VM created without a mount can still be kept,
while its container exists: copy `/data` out of the stopped container into a new folder,
and continue the VM in a new container with the folder mounted. (A container created with
`--rm` goes as it stops, and its VM with it.)

```sh
docker stop og1 && mkdir og1-data && docker cp og1:/data/. og1-data && test -f og1-data/vm.json && docker rm og1
```

Each command runs only if the one before it succeeded: `mkdir` stops there if the folder
exists, so the copy can't land on another VM, and the old container goes only once the copy
holds the VM (`vm.json`). For a container created with `OGVM_DIR`, the VM is in that
directory instead: copy it instead of `/data`, and give the new container the same
`OGVM_DIR`, with the folder mounted there. If all five succeeded, continue the VM in a new
container:

```sh
sudo chown -R 1000:1000 og1-data     # unless `id -u` says 1000 and you didn't use sudo
docker run -d --name og1 ... -v "$PWD/og1-data:/data" ...
```

`docker cp` gives the files it copies to whoever runs it, and ogvm needs them to belong to
UID 1000.

## The VM directory

| Entry | |
|---|---|
| `vm.json` | The VM's identity (model, firmware, instance ID, which sets the serial number and MAC addresses), its CPUs and memory at creation, its BIOS (OM2200), the QEMU build and CM8100 kernels it last used, and first-boot provisioning progress. Written by ogvm; not configuration. |
| `disk.qcow2`, `tpm/` | The disk and the software TPM's state, which belong together: the firmware seals its disk keys to the TPM. Once the TPM has made its state (recorded in `vm.json`), ogvm refuses to run the VM without it, before touching the disk. To back up or restore a VM, stop it and copy the whole directory; for a clone, whose disk is an overlay on its golden image's, keep the golden image too, at the same path and with its disk's modification time (as `cp -a` does). |
| `logs/` | Each boot's serial console log and QEMU log (QEMU's and the software TPM's output), for the last ten boots. A log that reaches its limit (16 MiB for the serial log, 4 MiB for the QEMU log) moves to `NAME.1`, replacing the one there, so a boot keeps at most twice that, its latest; a QEMU log that was moved aside starts with a line saying so. |
| `consoles/` | The console, `console.sock`, unless consoles live elsewhere (see [Serial ports](#serial-ports)). |
| `status.json` | The runner's last published status, which `ogvm show` reads. |
| `tmp/`, `lock` | Runtime files, and the lock that one `ogvm run` holds. A CM8100's unpacked initramfs stays in `tmp/`: a boot by the same ogvm uses it again if its SHA256, and that of the signed kernel it came from, are still those recorded with it. |

ogvm prepares a VM only in an empty directory, staging its work inside it and writing
`vm.json` last. If preparation is interrupted, the next `ogvm run` cleans up its own
files and starts again; a directory holding anything else is refused. An interrupted
first-boot provisioning resumes where it stopped.

## Waiting for a VM

`status.json`, in the VM directory, is the runner's status snapshot. Tests and pipelines
can wait on it rather than on ogvm's log messages, which are for people and may change.
`ogvm show --json` prints it, as in `docker exec og1 ogvm show --json | jq -e '.state == "running" and .provisioning_state == "complete"'`;
a waiter also checks that it is the run it waits for and that the snapshot is fresh, as below.
The runner replaces it atomically whenever something in it changes. Within its
`status_version` (1), fields are only ever added, never changed or removed. Fields that
don't apply yet are left out, so test them with defaults, as with `jq`'s `//`.

| Field | |
|---|---|
| `status_version` | 1. |
| `run_id` | Identifies the `ogvm run` that wrote it. A restarted container has a new one, so wait for a different `run_id` before reading the rest. |
| `state` | `preparing`, `starting` (QEMU is being started; between boots too), `running` (the guest has been started), or, once the run is over, `stopped` or `failed` (with `error`). |
| `updated`, `heartbeat_seconds` | While the runner runs, it rewrites the snapshot at least every `heartbeat_seconds` (10). A snapshot in a non-final state that is much older than that, say three heartbeats, is stale: its runner is gone or stuck. Within the runner's PID namespace, `pid`, `pid_start`, `boot_id` and `pid_namespace` identify the runner for an exact check; `ogvm show` makes it. |
| `boots` | The QEMU launches of this run: it goes up at each guest reboot. |
| `qemu` | The QEMU build of this run. |
| `slot`, `firmware_version`, `other_slot` | The boot slot and firmware of the last boot, and the other slot as it found it. |
| `provisioning_state` | First-boot provisioning: `pending` (not done and not under way: before the guest starts, or after an interrupted attempt, which resumes at the next boot), `in_progress`, `complete`, `opted_out`, or `failed`. `failed` means this run's last attempt failed; `provisioning` says why, and whether it resumes at the next boot or needs a fix and a restart. A waiter should give up on `failed`, on a final `state`, or on a stale snapshot. |
| `startup_config_partial` | The startup config's import was interrupted, so the guest may hold only part of it. |
| `wiring` | `followed` (links are followed as they come and go) or `lost` (the links are no longer followed, so their states are as last seen). Older snapshots may say `fixed` (links set for the whole run). |
| `ports` | Each network port: `name`; `linked` (it has the private network, or the interface named after it is there, wired to the VM, and its peer is up); `present`, `wired` and `mtu` for that interface; `held` (its carrier waits for provisioning, for the private link or to replace the factory address); and `carrier`, the carrier the guest was last given. `carrier` says nothing about a service in the guest being reachable. |
| `access` | When ogvm sets up [web GUI and SSH](#web-gui-and-ssh) access: `via` (the Opengear port), `https` and `ssh` (the container port numbers, each omitted if it couldn't be opened), `user` and, only for ogvm's public default, `initial_password`. These are the listeners, not a check that the guest's services have started. |
| `console`, `serial_ports`, `connected_ports`, `unreachable_ports` | The console socket, the serial ports' directory (none for empty jacks), the serial ports that have a client, and those of them that, while a QEMU is attached, have no connection to the guest (ogvm keeps trying). |

`provisioning`, `boot_note` and each port's `link` describe the same things for people.
`ogvm show` prints them, and their wording may change.

## The console

`ogvm run` is the only reader of the VM's console. It records every boot in `logs/` and
serves one client at a time on `console.sock`; another client is told the console is
busy. A client stays attached across guest reboots. While first-boot provisioning uses
the console, a client sees the output but its input is discarded. That lasts until the
login prompt is back, up to some seconds after provisioning is complete.

`ogvm console` is a plain socket client; `socat -,raw,echo=0 UNIX-CONNECT:console.sock`
works too.

Provisioning types the root password on this console, where the guest doesn't echo it. If
the guest restarts its login prompt at that very moment, though, it takes the password for
a user name and echoes it. The password is then in that boot's serial log, and a client
attached at the time sees it. Only the VM directory's owner (in the container, UID 1000) and
root can read `logs/`. Changing root's password in the guest afterwards solves this for
that VM: ogvm doesn't need the old one once provisioning is complete.

## Serial ports

Each serial port listens on its own socket beside the console: `port01.sock` to
`port48.sock`. Connecting to one plugs a cable into that port, and the Opengear sees
carrier (DCD, with DSR and CTS) on it exactly while the connection lasts; carrier means
"cable connected", not "device healthy", as on hardware. The Opengear has no cabling
configuration of its own: to cable a port to a device's console, connect the two sockets,
with a patch panel such as [console-xconnect](https://github.com/philsphicas/console-xconnect)
or by hand with `socat UNIX-CONNECT:port01.sock UNIX-CONNECT:/path/to/device.sock`.

- A port takes one client at a time; another is disconnected at once, without a message
  (anything written would reach the device at the other end of the cable).
- `ogvm run` owns the sockets, so a cable stays plugged in across guest reboots. While the
  guest isn't running, input is discarded.
- There's no flow control: up to 1 MiB waits for a side that isn't taking data, and
  beyond that it's dropped, so one side never holds up the other.
- The ports listen with `/consoles` mounted or `OGVM_CONSOLES` set. Without either,
  they are empty jacks. Mount the lab's consoles directory, or this node's own directory in it:
  mounting only another node's leaves this node's sockets inside the container.
- If a port with a client can't reach the guest's side, for example if the connection to
  QEMU fails, it keeps trying, backing off up to five seconds, for as long as that
  client stays and that QEMU runs.
- `ogvm show` lists the ports that have a client, and, while a QEMU is attached, marks
  any that has a client but no connection to the guest. The console can be cabled too, for
  example to another Opengear's port; `ogvm console` then reports it as in use.

Every container that mounts a lab's consoles directory is trusted: each can already
connect to, or tamper with, any socket there. ogvm's sockets have mode 0660, which keeps
out other users on the host only if the directories they are in can be written by UID 1000
alone, and the socket's group (1000, or a setgid directory's) has only the lab's users in
it. ogvm creates or takes over a console directory that way, but leaves one that already
belongs to 1000 as it is.

## CM8100

The CM8100 models run on QEMU's `virt` machine under emulation (TCG), so they need no
`/dev/kvm`. On an x86-64 WSL 2 host, a CM8148-10G with firmware 26.11.1 and the default
2 vCPUs took a little under 3 minutes from an empty VM directory to the end of provisioning,
and a restart a little under 50 seconds until the login prompt. On a busy host, both take
longer. Give the container at least as many CPUs as the guest.

If the host has at least four CPUs to spare, `OGVM_CPUS=4` can make a restart faster: with
0.3.1 on the same host, the login prompt came about 8 seconds sooner. Commands in the guest
didn't get faster, and the restart used about 16% more CPU time in total.

Leave the host CPU to spare. The firmware's connection manager gives its actions a time
limit, which a guest starved of CPU (several CM8100s booting at once, say) can exceed: it
then logs `timeout for action carrier-up` and, for example, never installs a port's
static gateway. The port's carrier going down and up again (its link's peer going down and
up) makes it try again.

The firmware's own kernel supports only the hardware's SoC, which QEMU doesn't model. So
each boot checks the slot's signed kernel, as the hardware's boot loader does, takes its
release and the initramfs built into it, and boots the ogvm kernel for that release
(upstream Linux at the same version, from
[ogvm-kernels](https://github.com/philsphicas/ogvm-kernels)) with that initramfs. The
firmware's root file system and early boot are unchanged. Each boot uses this ogvm's
kernel for the release, whichever kernel the VM booted for it before (nothing it boots
measures the kernel), and `vm.json` records it; if the VM boots a release this ogvm has no
kernel for, such as after an upgrade to newer firmware, ogvm stops with an error naming
it. A device tree presents the machine as the hardware: the ports where the firmware
expects them, the serial cards' buses, the unit's model and serial number, and the
firmware's signing certificate.

The ogvm kernel has the drivers built in. ogvm prevents it from loading the firmware's
modules and from running `modprobe` on demand. Otherwise the kernel can run `modprobe`
thousands of times during first-boot configuration, enough to make it time out.

Differences from the hardware:

- A Cortex-A15 rather than a Cortex-A9.
- The switch isn't emulated: `net1` and `net2` are separate ports, and the switch's
  internal uplink (`sw0`) leads nowhere.
- The USB console ports and cellular modems aren't emulated.
- A single program has 1,776 MiB of address space rather than 3,056: the ogvm kernel gives up
  the rest to run faster.
- To boot faster, the guest runs without CPU vulnerability mitigations and without
  address space randomization of its processes' memory maps (`mitigations=off
  norandmaps`). These protect the guest's processes from each other and from exploits
  over the network, not the host; keep CM8100 VMs off untrusted networks.

## Firmware upgrades

Upgrade the Opengear as you would the hardware: from its web UI or REST API, or with
`puginstall URL` in its shell. The VM reaches only what its ports are linked to, so the
bundle's URL must be reachable through one of them. In an isolated lab, serve it from a
Linux node on one of the Opengear's ports, as in
[`examples/containerlab/upgrade.clab.yml`](examples/containerlab/upgrade.clab.yml).

ogvm takes no part in the upgrade itself. The firmware installs the bundle into its
other boot slot (`platypus_0` or `platypus_1`) and puts that slot first in its boot
order. When the guest reboots, ogvm starts QEMU again and, as the firmware's boot
loader does, boots the first slot in the boot order that can boot, after checking its
signed kernel and command line against the pinned signer. The firmware marks the new
slot booted once it is up: its `rauc-mark-good` service runs when boot completes, just
before the console shows its login prompt. On a CM8100 that can be minutes after the
guest answers SSH. If the slot's first boot ends before that, the next boot falls back
to the other slot, as on hardware.

A new VM is the exception: until one of its slots has booted, a guest reboot before the
firmware marks its slot booted (such as the firmware restarting a slow first boot after a
timeout) is no sign against the firmware, whose signature ogvm checked when it prepared
the VM. That slot keeps its trial, and the next boot tries it again, unless the firmware
marked the slot bad or changed the boot order.

`ogvm show` reports which slot and firmware the last boot used, and the other slot:

```
Boot          platypus_1, firmware 25.11.9 (boot 2 of this run): a trial: the slot had not been marked booted since it was installed
Other slot    platypus_0, firmware 22.11.0; as boot 2 found it, it has booted
```

A boot that falls back says so in `ogvm show` and the log, for example
`falling back: platypus_1 (firmware 25.11.9), first in the boot order, did not finish
its last boot`. So an Opengear back at its login prompt after an upgrade hasn't
necessarily upgraded: check the slot and firmware. `Created` still names the bundle the
VM was created from, and `OGVM_FIRMWARE`, if set, must still name that bundle.

On a CM8100, the new slot's kernel release needs an ogvm kernel in this ogvm (see
[CM8100](#cm8100)). A CM8148-10G upgraded from 25.11.9 to 26.08.2 and then to 26.11.1,
each in turn into the other slot, with ogvm booting its kernel for each new kernel release
as the new slot first booted. The firmware refuses to install the version it runs again,
unless told to ignore the version (`puginstall -I URL`). Reinstalling 26.11.0 that way on a
CM8148-10G switched slots as an upgrade does, and the new slot booted and stayed.

**Stopping the container during an upgrade.** This was tested from 22.11.0 to 25.11.9
on an OM2248-10G, starting the container again with the same `/data` each time:

| Stopped | When the container starts again |
|---|---|
| while the bundle downloads | The old slot boots. Start the upgrade again. |
| while the bundle installs, with `docker stop` or `docker kill` | The old slot boots: the firmware marks the slot it installs into bad until the install completes. Start the upgrade again. |
| during the new slot's first boot, before the firmware marks it booted | The old slot boots, as after a power cut on hardware: the firmware falls back. Upgrade again. |
| once the new slot is up | The new slot boots. |

Stopping the container during an ordinary boot doesn't make the next boot fall back:
ogvm undoes the boot attempt, and the same slot boots next time. The new slot's first boot is
the exception: it migrates the configuration from the old slot, and the firmware can't
resume a migration that was cut short. Booting that slot again lost configuration in
testing, including the firewall's services, which made SSH unreachable.

## Golden images

A golden image is a VM in its factory state, kept to start other VMs from: its first boot
ran to the login prompt, with nothing provisioned, and it was powered off cleanly. A
clone of it skips that first boot. In testing with ogvm 0.2.0, a clone of an OM2248-10G
reached its login prompt in about 30 seconds instead of about 2.5 minutes. With 0.3.0, a clone
of a CM8148-10G (emulated) reached it in about a minute, and its first setup was complete after
about 2 minutes instead of a little over 3. Making that golden image took about 3 minutes.

**Making one.** Run ogvm on an empty directory with `OGVM_GOLDEN_MAKE=1`, a firmware
bundle (see [Firmware](#firmware)), and the model, CPUs and memory its clones start with.
It boots the VM once and powers it
off at its first login prompt. By then the firmware has marked its slot booted and done its
first-boot work. ogvm then records the SHA256 of the disk and TPM state in `vm.json` and
exits 0:

```sh
docker run --rm --device /dev/kvm -v "$PWD/golden:/data" -v "$PWD/firmware.raucb:/firmware.raucb:ro" \
  -e OGVM_GOLDEN_MAKE=1 -e OGVM_MODEL=OM2248-10G -e OGVM_MEMORY=2048 ogvm:dev
```

It provisions nothing, so it refuses `OGVM_ROOT_PASSWORD` (other than empty),
`OGVM_HOSTNAME`, static addresses and `OGVM_STARTUP_CONFIG`: they are the clones'.
If it is interrupted while preparing the VM, the next run starts over, as for any VM;
once the VM has started, an interrupted or failed making leaves a directory that ogvm
refuses: remove it and make the golden image again. A golden image never runs again (`ogvm run` refuses it), and
`ogvm show` reports it. It takes about 1.8 GiB (OM2200) or 1.3 GiB (CM8100) of disk.

**Cloning it.** Mount the golden image's directory read-only and set `OGVM_GOLDEN` to it
when creating a VM. In containerlab, every clone binds the same directory:

```yaml
og1:
  kind: linux
  image: ogvm:dev
  restart-policy: "no"
  devices: [/dev/kvm, /dev/net/tun]
  cap-add: [NET_ADMIN]
  env:
    OGVM_GOLDEN: /golden
  binds:
    - golden:/golden:ro
```

The clone's disk is a qcow2 overlay whose backing file is the golden image's disk, and
its TPM state is a copy. So the golden image must stay at the same path in the container,
unchanged, for as long as its clones exist. ogvm checks the golden image's SHA256s when it
creates a clone, and its size and modification time each time a clone starts. Each running
clone holds the golden image's lock shared. A clone stores only what it writes: about
15 MiB per boot on an OM2200, a few hundred MiB on a CM8100. An upgrade writes the new slot
into the clone's own disk, too.

A clone has the golden image's model, firmware and BIOS: `OGVM_MODEL` and `OGVM_FIRMWARE`
may be unset or repeat them. It starts with the golden image's CPUs and memory, which
`OGVM_CPUS` and `OGVM_MEMORY` change, when it is created or on any run, as for any VM (see
[Configuration](#configuration)), unless it is on the legacy OM2200 BIOS, whose clones keep
them. This ogvm's asset store must have the golden image's BIOS, and this ogvm a kernel for
each CM8100 kernel release the golden image booted; a clone runs on this ogvm's QEMU and
kernels.

**In an image.** A golden image can also go into an image of its own, whose containers
then start as clones of it, with no mount and no firmware bundle (ogvm reads the golden
image as UID 1000):

```dockerfile
FROM ghcr.io/philsphicas/ogvm:VERSION
COPY --chown=1000:1000 golden /golden
ENV OGVM_GOLDEN=/golden
```

In testing, its containers reached the login prompt after 47 seconds (OM2248-10G) and 51
seconds (CM8148-10G), against 133 and 142 seconds from the bundle. A clone kept in a volume
or folder (see [Keeping a VM](#keeping-a-vm)) runs only in images that hold the same golden
image at the same path: one built again from the same `golden` folder does, since `COPY`
keeps the files' modification times. The golden image holds the installed firmware, so
never push such an image to a public registry.

**What clones share.** Each clone has its own instance ID, so its own MAC addresses and
serial number, and is provisioned on its first boot like any new VM, from its own
settings: root password, hostname, static addresses and startup config. Right after the root password changes,
provisioning also has the firmware make the clone its own SSH certificate authority and
host keys, HTTPS certificate and machine ID, the way its first boot made the golden image's.
sshd and the web server use the new keys and certificate at once; services already running
keep the golden image's machine ID until the clone next boots.
A clone with provisioning opted out (`OGVM_ROOT_PASSWORD=`) keeps the golden image's.
Clones share:

- Legacy BIOS: for an OM2200 golden image on the legacy BIOS (see
  [The OM2200 BIOS](#the-om2200-bios)), its serial number, CPUs and memory. The firmware
  sealed its disk keys against SMBIOS tables that hold them, so a clone with others could
  not unseal them. The normalized BIOS leaves them out of its measurements, and a CM8100
  has none.
- The software TPM's identity, such as its endorsement key, since its state is copied.
- Anything else the firmware made on its first boot and does not make again.

## In the container

The image runs `tini` as PID 1 and `ogvm run` under it. `ogvm run` starts as root to
give `/data` (and a console directory under a mounted `/consoles`) to UID 1000 and to find
the group that owns `/dev/kvm`; it then runs the VM, QEMU and the software TPM as
1000:1000 with that group, without capabilities or a way to gain any. The root process
stays only to pass signals on and to wire the container's network links (see
[Links in the container](#links-in-the-container)). An empty `/data`
owned by another user is given to 1000 at mode 0755; a non-empty one must already belong
to 1000 and is left as it is. A console directory outside `/data` (`/consoles/NODE`, or
`OGVM_CONSOLES`) that doesn't already belong to 1000 is given to 1000:1000 at mode 0755,
so point it at a directory used only for that; one that does is left as it is. The
sockets in it have mode 0660: root and members of group 1000 can connect, or of the
directory's group if it is setgid.

Started with `docker run --user` and a user other than root, `ogvm run` runs as that user
from the start, so nothing is done as root: that user needs a `/data` it can write (the
image's belongs to 1000) and, for an OM2200, access to `/dev/kvm`, typically with
`--group-add` and the GID that owns `/dev/kvm` on the host (`stat -c %g /dev/kvm`).

The image is based on Azure Linux 3.0, with ogvm built by Microsoft Go; both are pinned by
digest, and the `GO_IMAGE` and `BASE_IMAGE` build arguments of
[`container/Dockerfile`](container/Dockerfile) replace them.

The image holds ogvm's QEMU (from [ogvm-qemu](https://github.com/philsphicas/ogvm-qemu)),
the OM2200 BIOSes (from [seabios-vpd](https://github.com/philsphicas/seabios-vpd)) and the
CM8100 ogvm kernels (from [ogvm-kernels](https://github.com/philsphicas/ogvm-kernels)), one
for each release of the firmware's own kernel, in `/usr/share/ogvm`, a read-only asset store
that ogvm checks against the SHA256s pinned in
[`internal/assets/assets.txt`](internal/assets/assets.txt) before each run. Every VM runs
on the image's QEMU for its platform and, on a CM8100, boots the image's kernel for its
firmware kernel's release, whatever it used before: the versioned machine types (`pc-q35-8.2`,
`virt-8.2,highmem=off`) fix the hardware the guest sees, and nothing measures the kernel.
An OM2200 keeps the BIOS it was created with (see [The OM2200 BIOS](#the-om2200-bios)).
`vm.json` records the QEMU build and kernels the VM last used, which `ogvm show` names; a
boot on another QEMU build or kernel logs it.

In `assets.txt`, each platform names its QEMU build; they can be the same, and the image then
holds that build once. They may differ because only a CM8100, which is emulated, gets faster
with a QEMU that emulates faster. An OM2200 runs under KVM and gains nothing from it, so it
can stay on a build it is known to run well on.

### The OM2200 BIOS

The firmware seals its disk keys to the TPM against PCRs that include SeaBIOS's measurement
of the SMBIOS tables (PCR1). New OM2200 VMs use seabios-vpd v0.2.0's normalized SMBIOS
build, `bios-vpd-normalized-smbios.bin`, which measures the tables without the system
UUID and serial number and without the CPU and memory structures; the SKU and the BIOS's
own version are still measured. Another BIOS version or build variant can change PCR1, by
what it puts in the tables or measures of them, so a VM keeps the BIOS it was created with;
`ogvm show` names it. What QEMU puts in the tables comes from ogvm's settings and the
machine type, `pc-q35-8.2`, and SeaBIOS measures nothing else QEMU supplies into the PCRs
the disk keys are sealed against, so as far as the BIOS goes, a VM can run on another QEMU
build. The firmware itself also extends PCR15, from inputs ogvm doesn't know. So before a
VM's first boot on another build, back up its directory (see
[The VM directory](#the-vm-directory)): a boot that cannot unseal the disk keys uses up its
slot's trial. Its CPUs and memory can change on each run (see
[Configuration](#configuration)), and a clone of a golden image on it has its own serial
number (see [Golden images](#golden-images)).

**Legacy BIOS.** OM2200 VMs created before ogvm adopted the normalized build (by ogvm
v0.1.0, or a later build until then) use v0.1.0's `bios-vpd.bin`, which measures the
tables whole, and keep it: the image holds it for them. Their firmware sealed their disk
keys against their serial number, CPUs and memory, so those are fixed at creation. This is
compatibility, to be removed once no such VMs are left.

## In containerlab

An Opengear is a `linux` node. Its consoles go in the lab's `consoles` directory, shared
with the patch panel and the devices, so each lab has its own and labs with the same
node names can run side by side:

```
clab-LAB/consoles/og1/console.sock    the Opengear's console
clab-LAB/consoles/og1/port01.sock …   its serial ports
clab-LAB/consoles/ceos1/console.sock  a device's console
```

```yaml
og1:
  kind: linux
  image: ogvm:dev
  restart-policy: "no"          # kind linux would restart an Opengear powered off
  devices: [/dev/kvm, /dev/net/tun]   # /dev/kvm: OM2200 only; /dev/net/tun and NET_ADMIN: network links
  cap-add: [NET_ADMIN]
  env:
    OGVM_MODEL: OM2248-10G
  binds:
    - __clabDir__/consoles:/consoles
    - firmware.raucb:/firmware.raucb:ro
xc:
  kind: linux
  image: ghcr.io/philsphicas/console-xconnect:1.0.0
  network-mode: none
  restart-policy: "no"
  binds:
    - __clabDir__/consoles:/consoles
  env:
    XC_CABLES: |
      og1/port01 ceos1/console
```

The node name (`og1`) names its console directory and is the default hostname. Set
`OGVM_MODEL` in a lab, whose links name the model's ports anyway: without it, ogvm learns
the ports only from the bundle, a few seconds into preparing the VM, and until then the
container's own network stack may send a few packets on its links, such as IPv6 router
solicitations.
containerlab checks that bind sources exist, so create the lab's `consoles` directory, next
to the topology file, before the first deploy: `mkdir -p clab-LAB/consoles`. To recable,
edit `XC_CABLES` and deploy again: containerlab recreates the panel, which unplugs and
replugs its cables.

Each Opengear is kept in its container, so `containerlab destroy` deletes it, and the next
deploy creates and provisions a new one. To keep it, bind a folder of the node's at `/data`
(`- __clabNodeDir__/data:/data`) and create that before the first deploy too
(`mkdir -p clab-LAB/og1/data`); `containerlab destroy --cleanup` deletes it, VM and all.
See [Keeping a VM](#keeping-a-vm).

[`examples/containerlab/serial.clab.yml`](examples/containerlab/serial.clab.yml) is a
complete lab: two Opengears and a cEOS switch with a console socket from
[ceos-serial-console](https://github.com/philsphicas/ceos-serial-console). Its first lines
list what to put next to it, and the directory to create:

```sh
cd examples/containerlab
mkdir -p clab-serial/consoles/ceos1
containerlab deploy -t serial.clab.yml
```

## Development

On Linux, `make build assets` builds `build/ogvm` and installs the assets in
`~/.cache/ogvm`. For debugging, with the image's tools installed, you can run
`build/ogvm run DIR` as an ordinary user. Only the image opens ports 443 and 22.

`make test` runs `go vet` and the tests, `make lint` runs golangci-lint. The test of the
container's link plumbing (TAPs, `tc` redirects, link events) runs only as root, in a
network namespace of its own; CI runs it with `sudo`.

CI builds [small test bundles](test/firmware) from source and boots a CM8148-10G
and an OM2248-10G in the image it just built. It checks first-boot provisioning,
all 48 serial ports by loopback, a restart with the same VM and an upgrade.
On both models it checks carrier and ping as links come and go and after a
guest reboot. In containers that cannot wire links it checks forwarding through
Docker's published ports 443 and 22, using TCP echo rather than HTTPS or SSH. On the
CM8148-10G the upgrade must switch to the ogvm kernel for the new release.
On the OM2248-10G it also checks interruptions during download, install and first
boot, and fallback to the old slot. It makes a golden image, starts two clones with
their own identities and upgrades one without changing the other or the golden image.
It checks that a refused startup config can be corrected and an interrupted import
is undone and retried.

Only the `ogvm` executable is replaced, with one that trusts this run's signer
and recognizes the test platforms. The normal image must refuse the bundles and
the VMs they made. Neither the bundles nor the test executable are published.

**Before every release, run the tests below with real firmware.** The test guests
exercise ogvm, not the hardware firmware's boot, disk encryption, services or command
output. They cannot show what a change in that firmware breaks. The real-firmware tests
run only on your machine, with bundles you supply.

[`test/e2e/access.sh`](test/e2e/access.sh) mounts the bundle, lets ogvm pick the
model and publishes ports 443 and 22 on localhost. It checks that neither port
is open during provisioning and that the web GUI and SSH
answer afterwards and again after a guest reboot. It needs Docker, `jq`, `curl`,
`ssh` and `sshpass`, and `/dev/kvm` for an OM2200:

```sh
make image
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/access.sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/CM81xx-26.11.1-production-signed.raucb test/e2e/access.sh
```

[`test/e2e/network.sh`](test/e2e/network.sh) runs an OM2248-10G in containerlab with Linux
peers and checks static addresses, ping, SSH and LLDP through its links, a link added after
boot, a peer going down and up, and a link removed and added again:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/network.sh
```

[`test/e2e/cm8100.sh`](test/e2e/cm8100.sh) runs a CM8148-10G the same way, with Linux
peers on `net1`, `net2` and `net3` and serial port 1 cabled through console-xconnect to a
peer's console. It checks first-boot provisioning (including one interrupted by a killed
container), the switch ports with `ogcli`, the serial port's carrier and data both ways,
the console, a guest reboot, and a restarted and a recreated container keeping the VM's
identity:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/CM81xx-26.11.1-production-signed.raucb test/e2e/cm8100.sh
```

[`test/e2e/startup-config.sh`](test/e2e/startup-config.sh) applies
[`examples/containerlab/startup-config.cfg`](examples/containerlab/startup-config.cfg) to an
OM2248-10G (or, given a CM81xx bundle, a CM8148-10G) in containerlab. It kills the container
just as the import starts and checks that the next boot restores the configuration from
before it and applies it again, once; reads back the root password, the added user, the static address and LLDP over SSH;
checks that a restarted container, and one recreated with a changed startup config, do not
apply it again; and checks that a startup config the firmware refuses is reported, and
applied once fixed:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/startup-config.sh
```

[`test/e2e/upgrade.sh`](test/e2e/upgrade.sh) creates an OM2248-10G from an older bundle
and upgrades it with `puginstall` from a Linux node on `net3`. It checks the firmware
and slot the guest runs, and what `ogvm show` reports, after the upgrade, after another
reboot, and after the container restarts. It also stops the container during the
download, the install and the new slot's first boot, kills it during the install, and
checks that the VM boots again each time. Without both bundles it skips:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/operations_manager-22.11.0-production-signed.raucb \
  OGVM_UPGRADE=/path/to/OM22xx-25.11.9-production-signed.raucb test/e2e/upgrade.sh [SCENARIO...]
```

[`test/e2e/golden.sh`](test/e2e/golden.sh) makes a golden image and runs two clones of it,
mounted read-only, on one Ethernet segment in containerlab. It checks that each clone has
its own SSH keys, HTTPS certificate, machine ID and MAC addresses, which the firmware's
services use, and its own serial number; that a clone runs with other CPUs than the golden
image's; that the clones reach each other; and that a clone keeps its identity across a
container restart. With `OGVM_UPGRADE`, one clone also upgrades. Throughout, it checks
that the golden image is unchanged:

```sh
IMAGE=ogvm:dev OGVM_FIRMWARE=/path/to/bundle.raucb test/e2e/golden.sh
```

It tests an OM2248-10G; set `OGVM_MODEL=CM8148-10G` (with a CM8100 bundle) for a CM8100,
and `OGVM_UPGRADE=/path/to/newer.raucb` to upgrade a clone.

The tests bind-mount `OGVM_FIRMWARE`; with `IMAGE` set to a firmware image, it must be
that image's bundle.

## Releases

A release tag, `vX.Y.Z`, publishes a candidate: the image `ghcr.io/philsphicas/ogvm:X.Y.Z`
and a GitHub release, marked as a pre-release, with links to the source of the image's
assets, the image's reference by digest, the list of its OS packages as built, and
`SHA256SUMS` for both files. The image includes license notices in `/usr/share/doc/ogvm`.
`ogvm version` reports the version and the commit it was built from. `candidate` names
the newest release's image. The image is built for x86-64 only,
as its assets are. A version is published once: its release is never changed. The release notes
start with the version's section of [`CHANGELOG.md`](CHANGELOG.md); a tag `vX.Y.Z` without one
publishes nothing.

Once a candidate has passed the firmware tests, the Promote workflow, run by hand with the
candidate's image digest, moves `latest` and `X.Y` to that image and makes its release the
latest. Only a digest that a release tag published can be promoted; pre-release tags
(`vX.Y.Z-PRE`) are published but never become `candidate` or promoted. Pin images by
digest.

**Test images.** CI also publishes the image of `main`, as `main`, and that of each open pull
request from a branch of this repository (except Dependabot's), as `pr-NUMBER`, once the image
has passed its tests:

```sh
docker pull ghcr.io/philsphicas/ogvm:main        # or :pr-NUMBER
```

These images are public, as the releases are, but only for testing: the next push replaces
one, a pull request's is deleted after it is closed, and none is ever promoted. `ogvm version`
says what is in one: `main`, or the pull request and its newest commit, as in `pr-77-9856ae8`,
and the commit that was built, which for a pull request is GitHub's merge of it into its base
branch. A pull request can only use QEMU builds and kernels that are already released, since
the image build downloads them.

## License

MIT; see [LICENSE](LICENSE). The container image also contains QEMU, SeaBIOS, Linux kernels
and Azure Linux packages under their own licenses.
