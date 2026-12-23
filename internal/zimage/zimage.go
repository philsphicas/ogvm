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

// Bounds on what a zImage holds; maxName is Linux's PATH_MAX.
const (
	maxName  = 4096
	maxImage = 256 << 20
	// MaxInitramfs bounds the initramfs.
	MaxInitramfs = 128 << 20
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
// kernel's banner. What each candidate reads and writes counts against one
// budget, so false ones cannot multiply the work, and what a complete
// stream spans is not searched again.
func decompress(zimage []byte) ([]byte, error) {
	budget := int64(2 * maxImage)
	for offset := 0; ; offset++ {
		i := bytes.Index(zimage[offset:], gzipMagic)
		if i < 0 {
			return nil, errors.New("the firmware kernel holds no compressed kernel image")
		}
		offset += i
		// A bytes.Reader is an io.ByteReader, so gzip reads no further
		// than the stream's end.
		input := bytes.NewReader(zimage[offset:])
		read := func() int64 { return int64(len(zimage[offset:]) - input.Len()) }
		reader, err := gzip.NewReader(input)
		if err != nil {
			if budget -= read(); budget < 0 {
				return nil, errors.New("the firmware kernel holds too much that looks compressed")
			}
			continue
		}
		// The decompressor's own data follows the stream, which must be
		// complete: its checksum and size are checked at its end.
		reader.Multistream(false)
		image, err := io.ReadAll(io.LimitReader(reader, min(maxImage, budget)+1))
		budget -= int64(len(image)) + read()
		switch {
		case len(image) > maxImage:
			return nil, errors.New("the firmware kernel's image is too large")
		case budget < 0:
			return nil, errors.New("the firmware kernel holds too much that looks compressed")
		case err == nil && banner.Match(image):
			return image, nil
		case err == nil:
			offset += len(zimage[offset:]) - input.Len() - 1
		}
	}
}

// newcArchive walks a newc ("070701") cpio archive at offset in image and
// returns its end and whether its last entry for the top-level init is a
// regular file. ok is false for anything but a complete archive ending in
// TRAILER!!!; recognised is then whether it began with a header.
func newcArchive(image []byte, offset int) (end int, hasInit, ok, recognised bool) {
	// newc pads headers and data to four bytes from the archive's start.
	align := func(n int) int { return offset + ((n - offset + 3) &^ 3) }
	for pos := offset; ; {
		if pos+110 > len(image) || string(image[pos:pos+6]) != "070701" {
			return 0, false, false, recognised
		}
		field := func(i int) (int, bool) {
			v, err := strconv.ParseUint(string(image[pos+6+8*i:pos+14+8*i]), 16, 32)
			return int(v), err == nil
		}
		for i := range 13 {
			if _, ok := field(i); !ok {
				return 0, false, false, recognised
			}
		}
		// A header whose fields all parse begins an archive: what does
		// not follow on from it is damage, not chance.
		recognised = true
		mode, _ := field(1)
		size, _ := field(6)
		nameSize, _ := field(11)
		if nameSize < 1 || nameSize > maxName || nameSize > len(image)-pos-110 {
			return 0, false, false, recognised
		}
		// The name ends at its first NUL; more may pad it.
		name, _, terminated := strings.Cut(string(image[pos+110:pos+110+nameSize]), "\x00")
		if !terminated {
			return 0, false, false, recognised
		}
		pos = align(pos + 110 + nameSize)
		if size > len(image)-pos {
			return 0, false, false, recognised
		}
		pos = align(pos + size)
		if pos > len(image) {
			return 0, false, false, recognised
		}
		if name == "TRAILER!!!" {
			return pos, hasInit, true, true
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
// init: the initramfs the kernel was built with. A "070701" that does not
// begin a header is passed over, but an archive that breaks off is an
// error: what follows is not an archive of its own.
func extractInitramfs(image []byte) ([]byte, error) {
	var found []byte
	// Linux unpacks archives that follow one another, NULs apart, as one:
	// the initramfs must not be one of several.
	lastEnd, lastInit := -1, false
	adjacent := func(offset int) bool {
		return lastEnd >= 0 && len(bytes.Trim(image[lastEnd:offset], "\x00")) == 0
	}
	for offset := 0; ; offset++ {
		i := bytes.Index(image[offset:], []byte("070701"))
		if i < 0 {
			break
		}
		offset += i
		end, hasInit, ok, recognised := newcArchive(image, offset)
		if !ok && recognised {
			return nil, errors.New("the firmware kernel holds a damaged cpio archive")
		}
		if !ok {
			continue
		}
		if adjacent(offset) && (hasInit || lastInit) {
			return nil, errors.New("the firmware kernel's initramfs is one of several archives")
		}
		lastEnd, lastInit = end, hasInit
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
	if len(found) > MaxInitramfs {
		return nil, fmt.Errorf("the firmware kernel's initramfs is larger than %d bytes", MaxInitramfs)
	}
	return found, nil
}
