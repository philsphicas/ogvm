// Package provision makes a private USB stick for the Opengear's first boot.
package provision

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

// MaxStartupConfig bounds the startup config on the stick.
const MaxStartupConfig = 1 << 20

//go:embed setup.sh
var script string

// Make builds a read-only stick at path. Only validated hostnames, addresses
// and the VM's own ID go into the script. The two imports are data files.
func Make(ctx context.Context, work, path, id string, m model.Model, s config.Settings, startup []byte, clone bool) error {
	dir := filepath.Join(work, "usb")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	write := func(name, text string) error {
		return os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600)
	}
	if err := write("manifest.og", "script=setup.sh\n"); err != nil {
		return err
	}
	var sh strings.Builder
	sh.WriteString(strings.ReplaceAll(script, "\r\n", "\n"))
	fmt.Fprintf(&sh, "\nbegin ogvm-%s\n", id)
	if clone {
		sh.WriteString("identity\n")
	}
	if s.RootPassword != "" {
		hash, err := tool.Run(ctx, strings.NewReader(s.RootPassword+"\n"), 256, "openssl", "passwd", "-6", "-stdin")
		if err != nil {
			return fmt.Errorf("hashing the root password: %w", err)
		}
		if err := write("root.cfg", fmt.Sprintf(rootConfig, strings.TrimSpace(string(hash)))); err != nil {
			return err
		}
		sh.WriteString("run 'setting the root password' ogcli --no-color import ./root.cfg\n")
	}
	for _, a := range s.Addressing() {
		gateway := ""
		if a.Gateway.IsValid() {
			gateway = a.Gateway.String()
		}
		mask := net.IP(net.CIDRMask(a.Prefix.Bits(), 32))
		fmt.Fprintf(&sh, "address %s %s %s '%s' %t\n", a.Port, a.Prefix.Addr(), mask, gateway, a.Port == m.FactoryStatic)
	}
	if s.Hostname != "" {
		fmt.Fprintf(&sh, "run 'setting the hostname' ogcli update system/hostname 'hostname=\"%s\"'\n", s.Hostname)
	}
	if len(startup) > 0 {
		if err := write("startup-config.cfg", string(startup)); err != nil {
			return err
		}
		sh.WriteString("run 'the firmware refused the startup config' ogcli --no-color import ./startup-config.cfg\n")
	}
	sh.WriteString("finish\n")
	if err := write("setup.sh", sh.String()); err != nil {
		return err
	}
	// mkfs copies the builder's UIDs. Restrict the root directory itself
	// to guest root, even if the guest has a user with the builder's UID.
	image, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := image.Close(); err != nil {
		return err
	}
	if _, err := tool.Run(ctx, nil, 0, "mkfs.ext4", "-q", "-F", "-E", "root_owner=0:0", "-d", dir, path, "8M"); err != nil {
		return err
	}
	if _, err := tool.Run(ctx, nil, 0, "debugfs", "-w", "-R", "set_inode_field / mode 040700", path); err != nil {
		return err
	}
	// debugfs can exit successfully even when the requested change failed.
	out, err := tool.Run(ctx, nil, 0, "debugfs", "-R", "stat /", path)
	if err != nil {
		return err
	}
	if !strings.Contains(strings.Join(strings.Fields(string(out)), " "), "Mode: 0700") {
		return errors.New("the setup stick's root directory is not private")
	}
	return nil
}

const rootConfig = `ogcli merge users <<'END'
  users[0].description="System wide SuperUser account"
  users[0].enabled=true
  users[0].groups[0]="admin"
  users[0].hashed_password="%s"
  users[0].no_password=false
  users[0].ssh_password_enabled=true
  users[0].username="root"
END
`
