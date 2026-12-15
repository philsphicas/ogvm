// Package fdt reads, edits and writes flattened device trees (DTBs), as the
// Devicetree Specification defines them.
package fdt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Tree is a device tree.
type Tree struct {
	Root *Node
	// BootCPU is the header's boot_cpuid_phys.
	BootCPU uint32
	// Reserved are the memory reservation block's entries.
	Reserved []Reservation
}

// Reservation is a reserved memory range.
type Reservation struct{ Address, Size uint64 }

// Node is a device tree node; the root's name is empty.
type Node struct {
	Name       string
	Properties []Property
	Children   []*Node
}

// Property is a node's property.
type Property struct {
	Name  string
	Value []byte
}

const (
	magic = 0xd00dfeed
	// headerSize is the size of a version 17 header, a multiple of 8, so
	// the memory reservation block can follow it directly; a version 16
	// header lacks its last field, size_dt_struct.
	headerSize   = 40
	header16Size = 36
	version      = 17
	// lastCompatible is the oldest version a version 17 tree is
	// compatible with.
	lastCompatible = 16

	tokenBeginNode = 1
	tokenEndNode   = 2
	tokenProp      = 3
	tokenNop       = 4
	tokenEnd       = 9
)

// MaxSize bounds the trees Parse reads and Encode writes.
const MaxSize = 4 << 20

// maxDepth bounds nesting, so that a hostile tree cannot exhaust the stack.
const maxDepth = 64

// maxName is the longest property name the Devicetree Specification
// allows. Bounding names also bounds the work a name shared by many
// properties can cause.
const maxName = 31

// Parse reads a flattened device tree that a version 16 or 17 reader can
// read.
func Parse(data []byte) (*Tree, error) {
	if len(data) < header16Size {
		return nil, errors.New("too short for a device tree")
	}
	be := binary.BigEndian
	field := func(i int) uint32 { return be.Uint32(data[4*i:]) }
	if field(0) != magic {
		return nil, errors.New("not a device tree")
	}
	total, structOff, stringsOff, rsvOff := field(1), field(2), field(3), field(4)
	ver, compatible, bootCPU, stringsSize := field(5), field(6), field(7), field(8)
	size := uint32(header16Size)
	if ver >= version {
		size = headerSize
	}
	if total < size || total > uint32(len(data)) || total > MaxSize {
		return nil, fmt.Errorf("invalid device tree size %d", total)
	}
	if ver < lastCompatible || compatible > version || compatible > ver {
		return nil, fmt.Errorf("device tree version %d (compatible with %d) is not 16 or 17", ver, compatible)
	}
	in := func(off, size uint32) bool { return off <= total && size <= total-off }
	// A version 16 header does not give the structure block's size: it
	// ends with its FDT_END token, within the tree.
	structSize := total - min(structOff, total)
	if ver >= version {
		structSize = field(9)
	}
	if !in(structOff, structSize) || !in(stringsOff, stringsSize) || rsvOff%8 != 0 {
		return nil, errors.New("the device tree's blocks lie outside it")
	}
	t := &Tree{BootCPU: bootCPU}
	rsvEnd := rsvOff
	for ; ; rsvEnd += 16 {
		if !in(rsvEnd, 16) {
			return nil, errors.New("unterminated memory reservation block")
		}
		// Readers stop at a reservation of nothing.
		r := Reservation{be.Uint64(data[rsvEnd:]), be.Uint64(data[rsvEnd+8:])}
		if r.Size == 0 {
			rsvEnd += 16
			break
		}
		t.Reserved = append(t.Reserved, r)
	}
	p := newParser(data[structOff:structOff+structSize], data[stringsOff:stringsOff+stringsSize])
	tok, err := p.skipNops()
	if err != nil {
		return nil, err
	}
	if tok != tokenBeginNode {
		return nil, errors.New("the structure block does not start with a node")
	}
	if t.Root, err = p.node(0); err != nil {
		return nil, err
	}
	if t.Root.Name != "" {
		return nil, errors.New("the root node has a name")
	}
	if tok, err = p.skipNops(); err != nil {
		return nil, err
	}
	if tok != tokenEnd {
		return nil, errors.New("more than one root node")
	}
	// The header and blocks must not overlap; a version 16 structure
	// block ends with its FDT_END.
	if ver < version {
		structSize = uint32(p.pos)
	}
	blocks := [][2]uint32{{0, size}, {rsvOff, rsvEnd}, {structOff, structOff + structSize}, {stringsOff, stringsOff + stringsSize}}
	for i, a := range blocks {
		for _, b := range blocks[i+1:] {
			if a[0] < a[1] && b[0] < b[1] && a[0] < b[1] && b[0] < a[1] {
				return nil, errors.New("the device tree's blocks overlap")
			}
		}
	}
	return t, nil
}

type parser struct {
	data []byte
	pos  int
	// strings is the strings block, which every property name is a
	// substring of, so a tree's size bounds what its names take, however
	// many properties name the same bytes; nuls are the offsets of its
	// NULs, which end the names.
	strings string
	nuls    []int
}

func newParser(structure, strs []byte) *parser {
	p := &parser{data: structure, strings: string(strs)}
	for i, b := range strs {
		if b == 0 {
			p.nuls = append(p.nuls, i)
		}
	}
	return p
}

// name returns the property name at offset off of the strings block.
func (p *parser) name(off uint32) (string, error) {
	i, _ := slices.BinarySearch(p.nuls, int(off))
	if int(off) >= len(p.strings) || i == len(p.nuls) || p.nuls[i]-int(off) > maxName || p.nuls[i] == int(off) {
		return "", errors.New("invalid property name")
	}
	return p.strings[off:p.nuls[i]], nil
}

func (p *parser) u32() (uint32, error) {
	if len(p.data)-p.pos < 4 {
		return 0, errors.New("truncated structure block")
	}
	v := binary.BigEndian.Uint32(p.data[p.pos:])
	p.pos += 4
	return v, nil
}

// skipNops returns the next token that is not FDT_NOP.
func (p *parser) skipNops() (uint32, error) {
	for {
		tok, err := p.u32()
		if err != nil || tok != tokenNop {
			return tok, err
		}
	}
}

// skip moves past n bytes and the padding after them.
func (p *parser) skip(n int) { p.pos = min((p.pos+n+3)&^3, len(p.data)) }

// node reads a node whose FDT_BEGIN_NODE token was just read.
func (p *parser) node(depth int) (*Node, error) {
	if depth > maxDepth {
		return nil, errors.New("device tree nested too deeply")
	}
	end := bytes.IndexByte(p.data[p.pos:], 0)
	if end < 0 {
		return nil, errors.New("unterminated node name")
	}
	n := &Node{Name: string(p.data[p.pos : p.pos+end])}
	p.skip(end + 1)
	for {
		tok, err := p.skipNops()
		if err != nil {
			return nil, err
		}
		switch tok {
		case tokenProp:
			size, err := p.u32()
			if err != nil {
				return nil, err
			}
			nameOff, err := p.u32()
			if err != nil {
				return nil, err
			}
			if uint64(size) > uint64(len(p.data)-p.pos) {
				return nil, fmt.Errorf("invalid property in node %q", n.Name)
			}
			name, err := p.name(nameOff)
			if err != nil {
				return nil, fmt.Errorf("node %q: %w", n.Name, err)
			}
			n.Properties = append(n.Properties, Property{Name: name, Value: bytes.Clone(p.data[p.pos : p.pos+int(size)])})
			p.skip(int(size))
		case tokenBeginNode:
			child, err := p.node(depth + 1)
			if err != nil {
				return nil, err
			}
			n.Children = append(n.Children, child)
		case tokenEndNode:
			return n, nil
		default:
			return nil, fmt.Errorf("unexpected token %d in node %q", tok, n.Name)
		}
	}
}

// Encode writes the tree as a version 17 flattened device tree.
func (t *Tree) Encode() ([]byte, error) {
	if t.Root == nil {
		return nil, errors.New("no root node")
	}
	for _, r := range t.Reserved {
		if r.Size == 0 {
			return nil, errors.New("a memory reservation of nothing would end the list")
		}
	}
	if size, err := t.size(); err != nil {
		return nil, err
	} else if size > MaxSize {
		return nil, fmt.Errorf("the device tree would be more than %d bytes", MaxSize)
	}
	var structure, strs bytes.Buffer
	offsets := map[string]uint32{}
	put := func(v uint32) { _ = binary.Write(&structure, binary.BigEndian, v) }
	pad := func() {
		for structure.Len()%4 != 0 {
			structure.WriteByte(0)
		}
	}
	var encode func(n *Node, depth int) error
	encode = func(n *Node, depth int) error {
		if depth > maxDepth {
			return errors.New("device tree nested too deeply")
		}
		if strings.ContainsAny(n.Name, "\x00/") || (n.Name == "") != (depth == 0) {
			return fmt.Errorf("invalid node name %q", n.Name)
		}
		put(tokenBeginNode)
		structure.WriteString(n.Name)
		structure.WriteByte(0)
		pad()
		for _, prop := range n.Properties {
			if prop.Name == "" || len(prop.Name) > maxName || strings.ContainsRune(prop.Name, 0) {
				return fmt.Errorf("invalid property name %q", prop.Name)
			}
			off, ok := offsets[prop.Name]
			if !ok {
				off = uint32(strs.Len())
				offsets[prop.Name] = off
				strs.WriteString(prop.Name)
				strs.WriteByte(0)
			}
			put(tokenProp)
			put(uint32(len(prop.Value)))
			put(off)
			structure.Write(prop.Value)
			pad()
		}
		for _, child := range n.Children {
			if err := encode(child, depth+1); err != nil {
				return err
			}
		}
		put(tokenEndNode)
		return nil
	}
	if err := encode(t.Root, 0); err != nil {
		return nil, err
	}
	put(tokenEnd)
	rsvOff := headerSize
	structOff := rsvOff + 16*(len(t.Reserved)+1)
	stringsOff := structOff + structure.Len()
	total := stringsOff + strs.Len()
	if total > MaxSize {
		return nil, fmt.Errorf("the device tree would be %d bytes", total)
	}
	out := make([]byte, total)
	be := binary.BigEndian
	for i, v := range []int{magic, total, structOff, stringsOff, rsvOff, version, lastCompatible,
		int(t.BootCPU), strs.Len(), structure.Len()} {
		be.PutUint32(out[4*i:], uint32(v))
	}
	for i, r := range t.Reserved {
		be.PutUint64(out[rsvOff+16*i:], r.Address)
		be.PutUint64(out[rsvOff+16*i+8:], r.Size)
	}
	copy(out[structOff:], structure.Bytes())
	copy(out[stringsOff:], strs.Bytes())
	return out, nil
}

// size returns what Encode would write, at least, before writing any of it;
// it stops counting past MaxSize.
func (t *Tree) size() (int, error) {
	names := map[string]bool{}
	size := headerSize + 16*(len(t.Reserved)+1) + 4
	padded := func(n int) int { return (n + 3) &^ 3 }
	var count func(n *Node, depth int) error
	count = func(n *Node, depth int) error {
		if depth > maxDepth {
			return errors.New("device tree nested too deeply")
		}
		size += 4 + padded(len(n.Name)+1) + 4
		for _, p := range n.Properties {
			size += 12 + padded(len(p.Value))
			if !names[p.Name] {
				names[p.Name] = true
				size += len(p.Name) + 1
			}
			if size > MaxSize {
				return nil
			}
		}
		for _, c := range n.Children {
			if err := count(c, depth+1); err != nil || size > MaxSize {
				return err
			}
		}
		return nil
	}
	err := count(t.Root, 0)
	return size, err
}

// split splits an absolute path into its node names.
func split(path string) ([]string, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("device tree path %q is not absolute", path)
	}
	if path == "/" {
		return nil, nil
	}
	names := strings.Split(path[1:], "/")
	for _, name := range names {
		if name == "" {
			return nil, fmt.Errorf("invalid device tree path %q", path)
		}
	}
	return names, nil
}

// Child returns n's child named name, or nil.
func (n *Node) Child(name string) *Node {
	for _, c := range n.Children {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// Lookup returns the node at path, or nil.
func (t *Tree) Lookup(path string) *Node {
	names, err := split(path)
	if err != nil {
		return nil
	}
	n := t.Root
	for _, name := range names {
		if n = n.Child(name); n == nil {
			return nil
		}
	}
	return n
}

// Node returns the node at path, or an error naming it.
func (t *Tree) Node(path string) (*Node, error) {
	if n := t.Lookup(path); n != nil {
		return n, nil
	}
	return nil, fmt.Errorf("the device tree has no node %s", path)
}

// Create returns the node at path, creating it and any missing parents.
func (t *Tree) Create(path string) (*Node, error) {
	names, err := split(path)
	if err != nil {
		return nil, err
	}
	n := t.Root
	for _, name := range names {
		next := n.Child(name)
		if next == nil {
			next = &Node{Name: name}
			n.Children = append(n.Children, next)
		}
		n = next
	}
	return n, nil
}

// Move moves the node at path, with its properties and children, to the
// end of the children of the node at parent, which must not lie under it.
func (t *Tree) Move(path, parent string) error {
	names, err := split(path)
	if err != nil || len(names) == 0 {
		return fmt.Errorf("cannot move %q", path)
	}
	if parent == path || strings.HasPrefix(parent, path+"/") {
		return fmt.Errorf("cannot move %s under itself", path)
	}
	from, err := t.Node("/" + strings.Join(names[:len(names)-1], "/"))
	if err != nil {
		return err
	}
	to, err := t.Node(parent)
	if err != nil {
		return err
	}
	name := names[len(names)-1]
	if to != from && to.Child(name) != nil {
		return fmt.Errorf("%s already has a node %s", parent, name)
	}
	for i, c := range from.Children {
		if c.Name == name {
			from.Children = append(from.Children[:i:i], from.Children[i+1:]...)
			to.Children = append(to.Children, c)
			return nil
		}
	}
	return fmt.Errorf("the device tree has no node %s", path)
}

// Property returns the value of n's property name.
func (n *Node) Property(name string) ([]byte, bool) {
	for _, p := range n.Properties {
		if p.Name == name {
			return p.Value, true
		}
	}
	return nil, false
}

// Cells returns n's property name as 32-bit cells.
func (n *Node) Cells(name string) ([]uint32, error) {
	v, ok := n.Property(name)
	if !ok {
		return nil, fmt.Errorf("node %s has no property %s", n.Name, name)
	}
	if len(v)%4 != 0 {
		return nil, fmt.Errorf("property %s of node %s is not a list of cells", name, n.Name)
	}
	cells := make([]uint32, len(v)/4)
	for i := range cells {
		cells[i] = binary.BigEndian.Uint32(v[4*i:])
	}
	return cells, nil
}

// Set sets n's property name to value, replacing any it has.
func (n *Node) Set(name string, value []byte) {
	for i, p := range n.Properties {
		if p.Name == name {
			n.Properties[i].Value = value
			return
		}
	}
	n.Properties = append(n.Properties, Property{Name: name, Value: value})
}

// SetString sets n's property name to the string value.
func (n *Node) SetString(name, value string) { n.Set(name, append([]byte(value), 0)) }

// SetCells sets n's property name to 32-bit cells.
func (n *Node) SetCells(name string, cells ...uint32) {
	value := make([]byte, 4*len(cells))
	for i, c := range cells {
		binary.BigEndian.PutUint32(value[4*i:], c)
	}
	n.Set(name, value)
}
