package runner

import (
	"bytes"
	"fmt"
	"path"
	"slices"
	"sync"
)

// backgroundServices are the services of the CM8100 firmware that keep the
// CPUs busy while it starts, although its login prompt, SSH and web
// interface do not need them: Docker, Salt, telemetry and SNMP traps. (Only
// the first boot after an upgrade from a firmware that did not start Salt by
// itself waits for Salt.) A firmware need not have them all: systemd ignores
// the settings of a service that does not exist.
//
// The others that nothing waits for start with the default weight. They use
// little CPU, and systemd does not know who needs them: og-session-manager
// gives each web login and each ogcli its session, those of ogvm included,
// portmanager and xinetd serve users, and fail2ban guards SSH.
var backgroundServices = []string{
	"containerd", "docker", "infod2redis", "ogtelem-redis-init", "ogtelem-snmp-agent", "ogtrapd",
	"ogtrapd-redis", "qemu-docker", "salt-master", "salt-minion", "snmptrapd",
}

const (
	// startupRule has the initramfs's udev copy startupRun to /run. The
	// firmware's init mounts /run before it starts udev, and before it
	// checks and mounts the root file system it has udev handle the disk
	// once more and waits until it is done. It hands /run on to the root
	// file system's systemd, which reads its settings from there too.
	startupRule = `# Added by ogvm: settings for systemd.
ACTION=="add", SUBSYSTEM=="block", KERNEL=="mmcblk0", RUN+="/usr/bin/cp -r /` + startupRun + `/. /run/"
`
	startupRun = "ogvm/run"

	// startupWeight gives a service a twentieth of the default CPU weight
	// while systemd starts the system. It is the setting for version 1 of
	// the cgroups, which the firmware uses: systemd 255, the firmware's,
	// does not take the newer StartupCPUWeight= back after the start.
	startupWeight = `# Added by ogvm: the login prompt, SSH and the web interface do not need this
# service, so it leaves them the CPU until systemd has started the system.
[Service]
StartupCPUShares=51
`
)

// startupArchive is the newc cpio archive that ogvm adds to the initramfs of
// a CM8100: it only adds files, to directories of its own and the
// firmware's directory for udev's rules.
var startupArchive = sync.OnceValue(func() []byte {
	var b bytes.Buffer
	pad := func() { b.Write(make([]byte, -b.Len()&3)) }
	entry := func(name string, mode int, data string) {
		// After the magic number: inode, mode, uid, gid, links, mtime,
		// size, the major and minor numbers of its device and its own, the
		// length of its name, and a checksum that this format leaves zero.
		fmt.Fprintf(&b, "070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%s\x00", 0, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0, name)
		pad()
		b.WriteString(data)
		pad()
	}
	// Linux creates no directories that an archive does not list.
	made := map[string]bool{".": true}
	var mkdir func(dir string)
	mkdir = func(dir string) {
		if !made[dir] {
			made[dir] = true
			mkdir(path.Dir(dir))
			entry(dir, 0o040755, "")
		}
	}
	entry("etc/udev/rules.d/90-ogvm.rules", 0o100644, startupRule)
	for _, service := range backgroundServices {
		dir := path.Join(startupRun, "systemd/system", service+".service.d")
		mkdir(dir)
		entry(path.Join(dir, "50-ogvm.conf"), 0o100644, startupWeight)
	}
	entry("TRAILER!!!", 0, "")
	return b.Bytes()
})

// withStartup returns a CM8100's initramfs with startupArchive behind it.
// Linux unpacks both as one.
func withStartup(initramfs []byte) []byte {
	// It looks for an archive's start only at multiples of four bytes.
	return slices.Concat(initramfs, make([]byte, -len(initramfs)&3), startupArchive())
}
