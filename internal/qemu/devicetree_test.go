package qemu

import (
	"fmt"
	"testing"

	"github.com/philsphicas/ogvm/internal/fdt"
	"github.com/philsphicas/ogvm/internal/model"
)

// virtTree is the part of QEMU's virt device tree that DeviceTree edits.
func virtTree(t *testing.T) []byte {
	t.Helper()
	tree := &fdt.Tree{Root: &fdt.Node{}}
	tree.Root.SetString("model", "linux,dummy-virt")
	for _, name := range []string{"platform-bus@c000000", "pcie@10000000", "pl061@9030000", "gpio-keys/poweroff"} {
		if _, err := tree.Create("/" + name); err != nil {
			t.Fatal(err)
		}
	}
	tree.Lookup("/pl061@9030000").SetCells("phandle", 0x8007)
	for i := range 32 {
		n, err := tree.Create(virtioMMIO(i))
		if err != nil {
			t.Fatal(err)
		}
		n.SetCells("reg", 0, uint32(0xa000000+0x200*i), 0, 0x200)
		n.SetCells("interrupts", 0, uint32(0x10+i), 1)
	}
	data, err := tree.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func str(t *testing.T, tree *fdt.Tree, path, prop string) string {
	t.Helper()
	n := tree.Lookup(path)
	if n == nil {
		t.Fatalf("no node %s", path)
	}
	v, ok := n.Property(prop)
	if !ok {
		t.Fatalf("%s has no %s", path, prop)
	}
	return string(v)
}

func TestDeviceTree(t *testing.T) {
	m, err := model.Lookup("CM8148-10G")
	if err != nil {
		t.Fatal(err)
	}
	pem := "-----BEGIN CERTIFICATE-----\n-----END CERTIFICATE-----\n"
	data, err := DeviceTree(virtTree(t), Identity{Model: m, Serial: "VM-LAB-x", SignerPEM: []byte(pem)})
	if err != nil {
		t.Fatal(err)
	}
	tree, err := fdt.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, prop, want string }{
		{"/", "model", "Opengear CM8100 10G\x00"},
		{"/pcie@10000000", "ogvm,bus-id", "soc:pcie\x00"},
		// The PEM without a NUL, as on hardware.
		{"/signature/key-boot", "pem", pem},
		{"/opengear", "system-sku-number", "CM8148-10G\x00"},
		{"/opengear", "system-serial-number", "VM-LAB-x\x00"},
		{"/opengear", "system-product-name", "quokka\x00"},
		{"/soc/internal-regs", "compatible", "simple-bus\x00"},
		{"/soc/internal-regs/virtio_mmio@a000000", "ogvm,bus-id", "f1034000.ethernet\x00"},
		{"/soc/internal-regs/virtio_mmio@a000200", "ogvm,bus-id", "f1070000.ethernet\x00"},
		{"/soc/internal-regs/virtio_mmio@a000200", "ogvm,driver-name", "mvneta\x00"},
		{"/soc/internal-regs/virtio_mmio@a000200", "ogvm,copper-phy", ""},
		{"/soc/internal-regs/virtio_mmio@a000400", "ogvm,bus-id", "f1030000.ethernet\x00"},
		{"/virtio_mmio@a000600", "ogvm,phys-port-name", "p10\x00"},
		{"/virtio_mmio@a000800", "ogvm,phys-port-name", "p9\x00"},
		{"/virtio_mmio@a000a00", "ogvm,disk-name", "mmcblk0\x00"},
		{"/config-erase-button", "compatible", "gpio-keys-polled\x00"},
		{"/gpio-keys", "compatible", "gpio-keys-polled\x00"},
		{"/platform-bus@c000000/tpm_tis@0", "compatible", "tcg,tpm-tis-mmio\x00"},
	} {
		if got := str(t, tree, c.path, c.prop); got != c.want {
			t.Errorf("%s %s = %q, want %q", c.path, c.prop, got, c.want)
		}
	}
	// The uplink is a fixed link, not a copper port.
	if _, ok := tree.Lookup("/soc/internal-regs/virtio_mmio@a000000").Property("ogvm,copper-phy"); ok {
		t.Error("the uplink has a copper PHY")
	}
	if tree.Lookup("/virtio_mmio@a000200") != nil {
		t.Error("net3's transport was not moved")
	}
	// The moved transports keep their resources.
	if cells, err := tree.Lookup("/soc/internal-regs/virtio_mmio@a000200").Cells("interrupts"); err != nil || fmt.Sprint(cells) != "[0 17 1]" {
		t.Errorf("interrupts %v %v", cells, err)
	}
	if cells, err := tree.Lookup("/config-erase-button/erase-button").Cells("gpios"); err != nil || fmt.Sprint(cells) != "[32775 0 0]" {
		t.Errorf("gpios %v %v", cells, err)
	}
	om, err := model.Lookup("OM2248-10G")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DeviceTree(virtTree(t), Identity{Model: om}); err == nil {
		t.Error("built a device tree for an OM2200")
	}
	if _, err := DeviceTree([]byte("not a tree"), Identity{Model: m}); err == nil {
		t.Error("accepted a broken tree")
	}
}
