// Package zimage reads the CM8100 firmware's kernel, an ARM zImage: the
// kernel's release and the initramfs linked into it. The ogvm kernel for
// that release boots the firmware's own initramfs, which runs the
// firmware's early boot, root file system check included, unchanged.
package zimage

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// Kernel is what a firmware kernel holds.
type Kernel struct {
	// Release is the kernel's release, such as 6.18.33-og.
	Release string
	// Initramfs is the uncompressed newc cpio archive linked into it.
	Initramfs []byte
}

// Bounds on what a zImage holds.
const (
	maxImage     = 256 << 20
	maxInitramfs = 128 << 20
)

var (
	gzipMagic = []byte{0x1f, 0x8b, 0x08}
	banner    = regexp.MustCompile(`Linux version ([0-9]+\.[0-9]+\.[0-9]+-og) \(`)
)

// Parse reads a firmware zImage.
func Parse(zimage []byte) (Kernel, error) {
	image, err := decompress(zimage)
	if err != nil {
		return Kernel{}, err
	}
	match := banner.FindSubmatch(image)
	if match == nil {
		return Kernel{}, errors.New("the firmware kernel has no release banner")
	}
	initramfs, err := extractInitramfs(image)
	if err != nil {
		return Kernel{}, err
	}
	return Kernel{Release: string(match[1]), Initramfs: initramfs}, nil
}

// decompress returns the kernel image inside a zImage, which embeds it as
// one gzip stream after the decompressor. The decompressor may hold bytes
// that look like a gzip header: the image is the stream that holds the
// kernel's banner.
func decompress(zimage []byte) ([]byte, error) {
	for offset := 0; ; offset++ {
		i := bytes.Index(zimage[offset:], gzipMagic)
		if i < 0 {
			return nil, errors.New("the firmware kernel holds no compressed kernel image")
		}
		offset += i
		reader, err := gzip.NewReader(bytes.NewReader(zimage[offset:]))
		if err != nil {
			continue
		}
		// The decompressor's own data follows the stream, which must be
		// complete: its checksum and size are checked at its end.
		reader.Multistream(false)
		image, err := io.ReadAll(io.LimitReader(reader, maxImage+1))
		if len(image) > maxImage {
			return nil, errors.New("the firmware kernel's image is too large")
		}
		if err == nil && banner.Match(image) {
			return image, nil
		}
	}
}

// newcArchive walks a newc ("070701") cpio archive at offset in image and
// returns its end and whether its last entry for the top-level init is a
// regular file. ok is false for anything but a complete archive ending in
// TRAILER!!!; members is then the number of complete members before what
// is not.
func newcArchive(image []byte, offset int) (end int, hasInit, ok bool, members int) {
	// newc pads headers and data to four bytes from the archive's start.
	align := func(n int) int { return offset + ((n - offset + 3) &^ 3) }
	for pos := offset; ; members++ {
		if pos+110 > len(image) || string(image[pos:pos+6]) != "070701" {
			return 0, false, false, members
		}
		field := func(i int) (int, bool) {
			v, err := strconv.ParseUint(string(image[pos+6+8*i:pos+14+8*i]), 16, 32)
			return int(v), err == nil
		}
		mode, ok1 := field(1)
		size, ok2 := field(6)
		nameSize, ok3 := field(11)
		if !ok1 || !ok2 || !ok3 || nameSize < 1 || nameSize > len(image)-pos-110 {
			return 0, false, false, members
		}
		// The name ends at its first NUL; more may pad it.
		name, _, terminated := strings.Cut(string(image[pos+110:pos+110+nameSize]), "\x00")
		if !terminated {
			return 0, false, false, members
		}
		pos = align(pos + 110 + nameSize)
		if size > len(image)-pos {
			return 0, false, false, members
		}
		pos = align(pos + size)
		if pos > len(image) {
			return 0, false, false, members
		}
		if name == "TRAILER!!!" {
			return pos, hasInit, true, members
		}
		for strings.HasPrefix(name, "./") {
			name = name[2:]
		}
		if name == "init" {
			hasInit = mode&0o170000 == 0o100000
		}
	}
}

// extractInitramfs returns the one complete newc archive in image with an
// init: the initramfs the kernel was built with. A header that is not the
// start of an archive is passed over, but an archive that breaks off after
// whole members is an error: what follows is not an archive of its own.
func extractInitramfs(image []byte) ([]byte, error) {
	var found []byte
	for offset := 0; ; offset++ {
		i := bytes.Index(image[offset:], []byte("070701"))
		if i < 0 {
			break
		}
		offset += i
		end, hasInit, ok, members := newcArchive(image, offset)
		if !ok && members > 0 {
			return nil, errors.New("the firmware kernel holds a damaged cpio archive")
		}
		if !ok {
			continue
		}
		// What a complete archive holds is not searched: it may hold
		// archives of its own.
		if hasInit {
			if found != nil {
				return nil, errors.New("the firmware kernel holds more than one initramfs")
			}
			found = image[offset:end]
		}
		offset = end - 1
	}
	if found == nil {
		return nil, errors.New("the firmware kernel holds no initramfs with an init")
	}
	if len(found) > maxInitramfs {
		return nil, fmt.Errorf("the firmware kernel's initramfs is larger than %d bytes", maxInitramfs)
	}
	return found, nil
}
