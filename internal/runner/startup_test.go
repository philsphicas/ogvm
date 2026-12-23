package runner

import (
	"bytes"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// unpackNewc unpacks an initramfs as Linux does: archives that begin at
// multiples of four bytes, NULs apart, one after the other, and no file in a
// directory that is not there. It takes only what ogvm's and the tests'
// archives have, regular files and directories with one link, and returns
// the files' contents by name.
func unpackNewc(t *testing.T, data []byte, dirs ...string) map[string]string {
	t.Helper()
	files := map[string]string{}
	dirs = append(dirs, ".")
	for pos := 0; pos < len(data); {
		if data[pos] == 0 {
			pos++
			continue
		}
		if pos%4 != 0 || pos+110 > len(data) || string(data[pos:pos+6]) != "070701" {
			t.Fatalf("no header at %d", pos)
		}
		field := func(i int) int {
			v, err := strconv.ParseUint(string(data[pos+6+8*i:pos+14+8*i]), 16, 32)
			if err != nil {
				t.Fatal(err)
			}
			return int(v)
		}
		mode, links, size, nameSize := field(1), field(4), field(6), field(11)
		name, terminated := strings.CutSuffix(string(data[pos+110:pos+110+nameSize]), "\x00")
		if !terminated || links != 1 {
			t.Fatalf("%q: %d links, name terminated %v", name, links, terminated)
		}
		start := (pos + 110 + nameSize + 3) &^ 3
		content := string(data[start : start+size])
		pos = (start + size + 3) &^ 3
		if name == "TRAILER!!!" {
			continue
		}
		if !slices.Contains(dirs, path.Dir(name)) {
			t.Fatalf("%s: its directory does not exist", name)
		}
		switch mode & 0o170000 {
		case 0o040000:
			dirs = append(dirs, name)
		case 0o100000:
			files[name] = content
		default:
			t.Fatalf("%s: mode %o", name, mode)
		}
	}
	return files
}

// TestWithStartup checks that Linux finds the firmware's initramfs as it was
// and ogvm's files, and that udev's rule copies all of ogvm's settings to
// where systemd reads them.
func TestWithStartup(t *testing.T) {
	// The firmware's directory for udev's rules is not ogvm's to create.
	for _, initramfs := range [][]byte{newc(), append(newc(), 0)} {
		files := unpackNewc(t, withStartup(initramfs), "etc/udev/rules.d")
		if _, ok := files["init"]; !ok || !bytes.HasPrefix(withStartup(initramfs), initramfs) {
			t.Fatal("the firmware's initramfs is not as it was")
		}
		copied := regexp.MustCompile(`RUN\+="/usr/bin/cp -r /(\S+)/\. /run/"\n$`).FindStringSubmatch(files["etc/udev/rules.d/90-ogvm.rules"])
		if copied == nil {
			t.Fatalf("no rule that copies to /run: %q", files)
		}
		delete(files, "init")
		delete(files, "etc/udev/rules.d/90-ogvm.rules")
		for _, service := range backgroundServices {
			name := path.Join(copied[1], "systemd/system", service+".service.d/50-ogvm.conf")
			if !strings.Contains(files[name], "\n[Service]\nStartupCPUShares=") {
				t.Errorf("%s: %q", name, files[name])
			}
			delete(files, name)
		}
		if len(files) != 0 {
			t.Errorf("files that nothing uses: %q", files)
		}
	}
}
