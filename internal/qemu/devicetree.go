package qemu

import (
	"errors"
	"fmt"
	"strings"

	"github.com/philsphicas/ogvm/internal/fdt"
	"github.com/philsphicas/ogvm/internal/model"
)

// Identity is what the CM8100 firmware learns about its unit from the
// device tree.
type Identity struct {
	Model  model.Model
	Serial string
	// SignerPEM is the firmware signing certificate, the firmware's trust
	// anchor.
	SignerPEM []byte
}

// virtioMMIO is the device tree path of the virt machine's virtio-mmio
// transport n (virtio-mmio-bus.n).
func virtioMMIO(n int) string { return fmt.Sprintf("/virtio_mmio@%x", 0xa000000+n*0x200) }

// internalRegs is where the hardware has the SoC's devices. The firmware
// finds the switch uplink at the exact sysfs path
// /sys/devices/platform/soc/soc:internal-regs/f1034000.ethernet.
const internalRegs = "/soc/internal-regs"

// DeviceTree turns the device tree that QEMU dumps for a CM8100's machine
// (see DumpArgs) into the one the CM8100 boots with: it presents QEMU's
// virt machine as the hardware, as the ogvm kernel reads it, and gives the
// firmware its unit's identity.
func DeviceTree(dumped []byte, id Identity) ([]byte, error) {
	if id.Model.Platform != model.CM8100 {
		return nil, fmt.Errorf("%s has no device tree", id.Model.Name)
	}
	t, err := fdt.Parse(dumped)
	if err != nil {
		return nil, err
	}
	// The hardware's names: the firmware's udev rules name the serial
	// ports only on this model, below the host bridge soc:pcie.
	t.Root.SetString("model", "Opengear CM8100 10G")
	var host *fdt.Node
	for _, n := range t.Root.Children {
		if strings.HasPrefix(n.Name, "pcie@") {
			host = n
		}
	}
	if host == nil {
		return nil, errors.New("the device tree has no PCIe host bridge")
	}
	host.SetString("ogvm,bus-id", "soc:pcie")

	// The firmware's trust anchor, as on hardware: the signer's PEM,
	// without a terminating NUL, which its RAUC keyring reads from
	// /sys/firmware/devicetree/base/signature/key-boot/pem.
	key, err := t.Create("/signature/key-boot")
	if err != nil {
		return nil, err
	}
	key.Set("pem", append([]byte(nil), id.SignerPEM...))
	key.SetString("key-name-hint", "boot")
	unit, err := t.Create("/opengear")
	if err != nil {
		return nil, err
	}
	for _, p := range [][2]string{
		{"system-manufacturer", "Opengear"}, {"system-product-name", "quokka"},
		{"baseboard-manufacturer", "Opengear"}, {"baseboard-product-name", "quokka"},
		{"system-sku-number", id.Model.Name}, {"system-serial-number", id.Serial},
	} {
		unit.SetString(p[0], p[1])
	}

	// The SoC's internal bus maps addresses one to one.
	if _, err := t.Create(internalRegs); err != nil {
		return nil, err
	}
	for _, path := range []string{"/soc", internalRegs} {
		bus, err := t.Node(path)
		if err != nil {
			return nil, err
		}
		bus.SetString("compatible", "simple-bus")
		bus.SetCells("#address-cells", 2)
		bus.SetCells("#size-cells", 2)
		bus.Set("ranges", nil)
	}
	if id.Model.Uplink == nil {
		return nil, fmt.Errorf("%s has no switch uplink", id.Model.Name)
	}
	ports := append([]model.Port{*id.Model.Uplink}, id.Model.Ports...)
	for i, port := range ports {
		path := virtioMMIO(port.MMIO)
		if port.SwitchPort != "" {
			n, err := t.Node(path)
			if err != nil {
				return nil, err
			}
			n.SetString("ogvm,phys-port-name", port.SwitchPort)
			continue
		}
		if err := t.Move(path, internalRegs); err != nil {
			return nil, err
		}
		n, err := t.Node(internalRegs + path)
		if err != nil {
			return nil, err
		}
		// The firmware takes a port's link speeds from its driver, mvneta
		// on hardware, and net3 and net4's from their copper PHYs; the
		// uplink is a fixed link to the switch.
		n.SetString("ogvm,bus-id", port.BusID)
		n.SetString("ogvm,driver-name", "mvneta")
		if i > 0 {
			n.Set("ogvm,copper-phy", nil)
		}
	}
	disk, err := t.Node(virtioMMIO(cm8100DiskMMIO))
	if err != nil {
		return nil, err
	}
	disk.SetString("ogvm,disk-name", "mmcblk0")

	// The firmware's button daemon needs the reset button. It is wired to
	// an unconnected pin of the PL061, which reads 0: the hardware's button
	// is active-low, this one active-high, so it reads as released, never
	// as held. gpio-keys-polled names the input after its node, so the
	// node has the button's name.
	gpio, err := t.Node("/pl061@9030000")
	if err != nil {
		return nil, err
	}
	phandle, err := gpio.Cells("phandle")
	if err != nil {
		return nil, fmt.Errorf("the GPIO controller: %w", err)
	}
	if len(phandle) != 1 {
		return nil, fmt.Errorf("the GPIO controller's phandle has %d cells, not 1", len(phandle))
	}
	button, err := t.Create("/config-erase-button/erase-button")
	if err != nil {
		return nil, err
	}
	keys := t.Lookup("/config-erase-button")
	keys.SetString("compatible", "gpio-keys-polled")
	keys.SetCells("poll-interval", 100)
	button.SetString("label", "config-erase-button")
	button.SetCells("gpios", phandle[0], 0, 0)
	button.SetCells("linux,input-type", 5)
	button.SetCells("linux,code", 1)

	// QEMU's power button (QMP system_powerdown) is a 100 ms pulse on
	// another pin of the PL061, for the gpio-keys driver, which the ogvm
	// kernel does not have: it polls the button instead, often enough to
	// see the pulse. The firmware's logind powers off on it.
	power := t.Lookup("/gpio-keys")
	if power == nil || t.Lookup("/gpio-keys/poweroff") == nil {
		return nil, errors.New("the machine has no power button")
	}
	power.SetString("compatible", "gpio-keys-polled")
	power.SetCells("poll-interval", 20)

	// QEMU adds the TPM to the platform bus of the tree it generates, not
	// to one it is given: as the first dynamic device, at the bus's start.
	tpm, err := platformBus(t)
	if err != nil {
		return nil, err
	}
	tpm.SetCells("reg", 0, 0x5000)
	tpm.SetString("compatible", "tcg,tpm-tis-mmio")
	return t.Encode()
}

// platformBus returns the TPM's node on the virt machine's platform bus.
func platformBus(t *fdt.Tree) (*fdt.Node, error) {
	for _, n := range t.Root.Children {
		if strings.HasPrefix(n.Name, "platform-bus@") {
			if len(n.Children) != 0 {
				return nil, errors.New("the platform bus already has devices")
			}
			return t.Create("/" + n.Name + "/tpm_tis@0")
		}
	}
	return nil, errors.New("the device tree has no platform bus")
}
