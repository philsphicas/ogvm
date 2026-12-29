package model

import (
	"slices"
	"strings"
	"testing"
)

func TestModels(t *testing.T) {
	count := map[Platform]int{}
	seen := map[string]bool{}
	for _, m := range models {
		if seen[m.Name] {
			t.Errorf("%s twice", m.Name)
		}
		seen[m.Name] = true
		count[m.Platform]++
		if _, ok := SpecFor(m.Platform); !ok {
			t.Errorf("%s: no spec", m.Name)
		}
		if m.SerialPorts%16 != 0 || m.SerialPorts < 16 || m.SerialPorts > 48 {
			t.Errorf("%s: %d serial ports", m.Name, m.SerialPorts)
		}
		var names []string
		slots, transports := map[string]bool{}, map[int]bool{5: true} // the disk's
		for i, p := range m.Ports {
			names = append(names, p.Name)
			if want := "net" + string(rune('1'+i)); p.Name != want {
				t.Errorf("%s: port %d is %s", m.Name, i, p.Name)
			}
			switch m.Platform {
			case OM2200:
				if p.PCI == "" || slots[p.Slot] || p.Vendor == 0 {
					t.Errorf("%s %s: placement %+v", m.Name, p.Name, p)
				}
				slots[p.Slot] = true
			case CM8100:
				if transports[p.MMIO] || (p.BusID == "") == (p.SwitchPort == "") {
					t.Errorf("%s %s: placement %+v", m.Name, p.Name, p)
				}
				transports[p.MMIO] = true
			}
		}
		if !slices.Contains(names, m.FactoryStatic) {
			t.Errorf("%s: factory static port %s", m.Name, m.FactoryStatic)
		}
		if (m.Platform == CM8100) != (m.Uplink != nil) || m.Uplink != nil && transports[m.Uplink.MMIO] {
			t.Errorf("%s: uplink %+v", m.Name, m.Uplink)
		}
		// The firmware takes a trailing -L (OM2200) or -C (CM8100) as
		// cellular.
		suffix := map[Platform]string{OM2200: "-L", CM8100: "-C"}[m.Platform]
		if m.Cellular != strings.HasSuffix(m.Name, suffix) {
			t.Errorf("%s: cellular %v", m.Name, m.Cellular)
		}
		got, err := Lookup(m.Name)
		if err != nil || got.Name != m.Name {
			t.Errorf("%s: lookup %v", m.Name, err)
		}
	}
	if count[OM2200] != 28 || count[CM8100] != 22 {
		t.Fatalf("models per platform %v", count)
	}
	// A platform's default model is its largest: no model has more ports.
	for _, p := range Platforms() {
		def, err := Lookup(specs[p].DefaultModel)
		if err != nil || def.Platform != p {
			t.Fatalf("%s: default model %+v %v", p, def, err)
		}
		for _, m := range models {
			if m.Platform == p && (m.SerialPorts > def.SerialPorts || len(m.Ports) > len(def.Ports)) {
				t.Errorf("%s: %s is larger than the default %s", p, m.Name, def.Name)
			}
		}
	}
}

// A new CM8100 disk is a physical CM8148's eMMC, partitioned the same way.
func TestCM8100DiskIsTheHardwares(t *testing.T) {
	spec, _ := SpecFor(CM8100)
	want := []Partition{
		{"boot", 2048, 497664},
		{"rootfs-0", 499712, 3129344},
		{"config-0", 3629056, 780288},
		{"rootfs-1", 4409344, 3129344},
		{"config-1", 7538688, 780288},
		{"nvram", 8318976, 52873216},
	}
	if spec.DiskBytes != 61194240*512 || !slices.Equal(spec.Partitions, want) {
		t.Errorf("a new disk has %d bytes, partitioned %v", spec.DiskBytes, spec.Partitions)
	}
}

func TestModelExamples(t *testing.T) {
	for _, c := range []struct {
		name             string
		serial, ports    int
		static           string
		cellular, tenGig bool
	}{
		{"OM2216", 16, 2, "net1", false, false},
		{"OM2232-US", 32, 2, "net1", false, false},
		{"OM2248-DDC-L", 48, 2, "net1", true, false},
		{"OM2248-10G-L", 48, 3, "net3", true, true},
		{"OM2248-10G-DDC-LSP", 48, 3, "net3", false, true},
		{"CM8116-10G", 16, 4, "net3", false, true},
		{"CM8132-10G-C", 32, 4, "net3", true, true},
		{"CM8148-10G-USB-LSP", 48, 4, "net3", false, true},
	} {
		m, err := Lookup(c.name)
		if err != nil {
			t.Fatal(err)
		}
		if m.SerialPorts != c.serial || len(m.Ports) != c.ports || m.FactoryStatic != c.static || m.Cellular != c.cellular ||
			strings.HasPrefix(m.Ports[0].Description, "10G") != c.tenGig {
			t.Errorf("%s: %+v", c.name, m)
		}
	}
	for _, name := range []string{"CM8132-10G-USB", "OM2248-L-LSP", "OM2224-24E", "CM8148", "CM8196-10G", "om2216"} {
		if _, err := Lookup(name); err == nil {
			t.Errorf("%s was found", name)
		}
	}
	if _, err := Lookup("OM2224-24E"); err == nil || !strings.Contains(err.Error(), "CM8116-10G and CM8148-10G with -USB or -USB-LSP") {
		t.Errorf("unsupported model: %v", err)
	}
}
