package fdt

import (
	"bytes"
	"encoding/binary"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func sample() *Tree {
	return &Tree{
		BootCPU:  1,
		Reserved: []Reservation{{0x1000, 0x2000}},
		Root: &Node{
			Properties: []Property{{"#address-cells", []byte{0, 0, 0, 2}}, {"model", []byte("test\x00")}},
			Children: []*Node{
				{Name: "virtio_mmio@a000000", Properties: []Property{{"reg", []byte{0, 0, 0, 0, 0xa, 0, 0, 0}}, {"dma-coherent", nil}}},
				{Name: "soc", Children: []*Node{{Name: "internal-regs"}}},
			},
		},
	}
}

func TestRoundTrip(t *testing.T) {
	data, err := sample().Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	// An empty value encodes as nil.
	want := sample()
	want.Root.Children[0].Properties[1].Value = []byte{}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	again, err := got.Encode()
	if err != nil || !bytes.Equal(again, data) {
		t.Fatalf("re-encoding differs: %v", err)
	}
}

// TestDTC checks the encoding against the reference implementation, where
// it is installed.
func TestDTC(t *testing.T) {
	if _, err := exec.LookPath("dtc"); err != nil {
		t.Skip("dtc is not installed")
	}
	tree := sample()
	n, err := tree.Create("/soc/internal-regs/ethernet@70000")
	if err != nil {
		t.Fatal(err)
	}
	n.SetString("ogvm,bus-id", "f1070000.ethernet")
	n.SetCells("interrupts", 0, 16, 1)
	data, err := tree.Encode()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("dtc", "-q", "-I", "dtb", "-O", "dts", "-")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("dtc: %v", err)
	}
	for _, want := range []string{
		"/memreserve/\t0x0000000000001000 0x0000000000002000;",
		`model = "test";`,
		"dma-coherent;",
		`ogvm,bus-id = "f1070000.ethernet";`,
		"interrupts = <0x00 0x10 0x01>;",
		"ethernet@70000 {",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("dtc's output lacks %q:\n%s", want, out)
		}
	}
	// And dtc's own encoding parses.
	cmd = exec.Command("dtc", "-q", "-I", "dts", "-O", "dtb", "-")
	cmd.Stdin = bytes.NewReader(out)
	dtb, err := cmd.Output()
	if err != nil {
		t.Fatalf("dtc: %v", err)
	}
	parsed, err := Parse(dtb)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := parsed.Lookup("/soc/internal-regs/ethernet@70000").Property("ogvm,bus-id"); string(v) != "f1070000.ethernet\x00" {
		t.Fatalf("bus-id %q", v)
	}
}

func TestParseNops(t *testing.T) {
	data, err := sample().Encode()
	if err != nil {
		t.Fatal(err)
	}
	// Insert an FDT_NOP before the root node and before its end.
	be := binary.BigEndian
	structOff, structSize := be.Uint32(data[8:]), be.Uint32(data[36:])
	nop := []byte{0, 0, 0, tokenNop}
	block := data[structOff : structOff+structSize]
	end := len(block) - 8 // the root's FDT_END_NODE, then FDT_END
	edited := append(append(append(append([]byte{}, nop...), block[:end]...), nop...), block[end:]...)
	out := append(append(append([]byte{}, data[:structOff]...), edited...), data[structOff+structSize:]...)
	be.PutUint32(out[4:], uint32(len(out)))
	be.PutUint32(out[12:], be.Uint32(data[12:])+8)
	be.PutUint32(out[36:], structSize+8)
	tree, err := Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(tree.Root.Children) != 2 {
		t.Fatalf("children %d", len(tree.Root.Children))
	}
}

func TestParseVersion16(t *testing.T) {
	data, err := sample().Encode()
	if err != nil {
		t.Fatal(err)
	}
	// A version 16 header has no size_dt_struct: the field is padding.
	be := binary.BigEndian
	be.PutUint32(data[20:], 16)
	be.PutUint32(data[36:], 0)
	tree, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if tree.Lookup("/soc/internal-regs") == nil {
		t.Fatal("nodes missing")
	}
	// Blocks that overlap are refused: here the reservations start in
	// the header.
	overlapping := bytes.Clone(data)
	be.PutUint32(overlapping[16:], 8)
	if _, err := Parse(overlapping); err == nil || !strings.Contains(err.Error(), "overlap") {
		t.Fatalf("overlapping blocks: %v", err)
	}
	// A tree that only a newer reader can read is refused.
	be.PutUint32(data[20:], 18)
	be.PutUint32(data[24:], 18)
	if _, err := Parse(data); err == nil {
		t.Fatal("a version 18 tree was accepted")
	}
}

// TestPropertyNames checks that names are at most 31 bytes, as the
// Devicetree Specification has them, and that properties naming the same
// bytes of the strings block share them.
func TestPropertyNames(t *testing.T) {
	root := &Node{}
	for i := range 31 {
		root.Properties = append(root.Properties, Property{Name: strings.Repeat("n", 31-i)})
	}
	data, err := (&Tree{Root: root}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	// Point property i at offset i of the first, longest name: the
	// suffix that is its own name.
	be := binary.BigEndian
	pos := be.Uint32(data[8:]) + 8 // FDT_BEGIN_NODE and the root's empty name
	for i := range 31 {
		if be.Uint32(data[pos:]) != tokenProp {
			t.Fatal("not a property")
		}
		be.PutUint32(data[pos+8:], uint32(i))
		pos += 12
	}
	tree, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range tree.Root.Properties {
		if p.Name != strings.Repeat("n", 31-i) {
			t.Fatalf("property %d is named %q", i, p.Name)
		}
	}
	long := &Tree{Root: &Node{Properties: []Property{{Name: strings.Repeat("n", 32)}}}}
	if _, err := long.Encode(); err == nil {
		t.Error("encoded a 32-byte name")
	}
	// A 32-byte name in a tree is refused too.
	stringsOff := be.Uint32(data[12:])
	data[stringsOff+31] = 'n'
	if _, err := Parse(data); err == nil {
		t.Error("parsed a 32-byte name")
	}
}

func TestParseInvalid(t *testing.T) {
	good, err := sample().Encode()
	if err != nil {
		t.Fatal(err)
	}
	edit := func(f func(b []byte) []byte) []byte { return f(bytes.Clone(good)) }
	for name, data := range map[string][]byte{
		"short":     good[:20],
		"magic":     edit(func(b []byte) []byte { b[0] = 0; return b }),
		"truncated": good[:len(good)-4],
		"version":   edit(func(b []byte) []byte { binary.BigEndian.PutUint32(b[20:], 3); return b }),
		"strings":   edit(func(b []byte) []byte { binary.BigEndian.PutUint32(b[32:], 1<<30); return b }),
		"no end":    edit(func(b []byte) []byte { binary.BigEndian.PutUint32(b[36:], binary.BigEndian.Uint32(b[36:])-4); return b }),
	} {
		if _, err := Parse(data); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	deep := &Tree{Root: &Node{}}
	n := deep.Root
	for range maxDepth + 1 {
		c := &Node{Name: "n"}
		n.Children = []*Node{c}
		n = c
	}
	if _, err := deep.Encode(); err == nil {
		t.Error("encoded a tree nested too deeply")
	}
	for _, r := range []Reservation{{}, {0x1000, 0}} {
		if _, err := (&Tree{Root: &Node{}, Reserved: []Reservation{r, {1, 1}}}).Encode(); err == nil {
			t.Errorf("encoded a reservation %v, which ends the list", r)
		}
	}
	// An oversized tree is refused before it is written.
	big := &Node{}
	for range 2000 {
		big.Properties = append(big.Properties, Property{Name: "p", Value: make([]byte, 4000)})
	}
	if _, err := (&Tree{Root: big}).Encode(); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("an oversized tree: %v", err)
	}
}

func TestEdit(t *testing.T) {
	tree := sample()
	if err := tree.Move("/virtio_mmio@a000000", "/soc/internal-regs"); err != nil {
		t.Fatal(err)
	}
	n := tree.Lookup("/soc/internal-regs/virtio_mmio@a000000")
	if n == nil || tree.Lookup("/virtio_mmio@a000000") != nil {
		t.Fatal("not moved")
	}
	if cells, err := n.Cells("reg"); err != nil || !reflect.DeepEqual(cells, []uint32{0, 0xa000000}) {
		t.Fatalf("reg %v %v", cells, err)
	}
	// Moving a node to its own parent moves it last.
	if err := tree.Move("/virtio_mmio@a000000", "/"); err == nil {
		t.Error("moved a missing node")
	}
	if err := tree.Move("/soc/internal-regs", "/soc"); err != nil {
		t.Fatal(err)
	}
	if err := tree.Move("/soc", "/soc/internal-regs"); err == nil {
		t.Error("moved a node under itself")
	}
	if err := tree.Move("/missing", "/soc"); err == nil {
		t.Error("moved a missing node")
	}
	n.SetString("compatible", "virtio,mmio")
	n.SetString("compatible", "other")
	if v, _ := n.Property("compatible"); string(v) != "other\x00" || len(n.Properties) != 3 {
		t.Fatalf("properties %+v", n.Properties)
	}
	if _, err := tree.Create("relative"); err == nil {
		t.Error("created a relative path")
	}
	if _, err := tree.Node("/soc/missing"); err == nil {
		t.Error("found a missing node")
	}
}
