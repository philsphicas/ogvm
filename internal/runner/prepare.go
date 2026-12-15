package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/philsphicas/ogvm/internal/assets"
	"github.com/philsphicas/ogvm/internal/bundle"
	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/disk"
	"github.com/philsphicas/ogvm/internal/fsutil"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// prepare turns the empty directory dir into a complete VM, from the
// settings' model and firmware bundle. It stages everything inside dir and
// writes vm.json last, so an interrupted preparation is recognised and
// redone.
func (r *runner) prepare(ctx context.Context) (*vmdir.VM, error) {
	s := r.settings
	if s.Model == "" {
		return nil, fmt.Errorf("%s is empty: set %s to create a VM (supported: %s)", r.dir, config.EnvModel, strings.Join(model.Names(), ", "))
	}
	m, err := model.Lookup(s.Model)
	if err != nil {
		return nil, err
	}
	// Settings that would fail the run anyway fail it before the work.
	if err := s.CheckPorts(m); err != nil {
		return nil, err
	}
	if err := s.CheckProvisioning(); err != nil {
		return nil, err
	}
	if !s.OptOut {
		if _, err := s.GuestHostname(r.node); err != nil {
			return nil, err
		}
	}
	if s.Firmware == "" {
		return nil, fmt.Errorf("%s is empty: set %s to the firmware bundle (.raucb) to create a VM", r.dir, config.EnvFirmware)
	}
	// The VM's CPUs and memory are fixed now.
	cpus, mem, err := r.resources(m.Spec(), nil)
	if err != nil {
		return nil, err
	}
	pins := assets.Pinned()
	qemuPin, biosPin := pins.CurrentQEMU(), pins.CurrentBIOS()
	q, err := r.store.QEMU(qemuPin.ID, qemuPin.ManifestSHA256)
	if err != nil {
		return nil, err
	}
	if _, err := r.store.BIOS(biosPin.SHA256); err != nil {
		return nil, err
	}
	if err := tool.Require(disk.HostTools...); err != nil {
		return nil, err
	}
	r.logf("preparing %s: %s from %s", r.dir, m.Name, s.Firmware)
	r.publish(func(st *vmdir.Status) { st.State = vmdir.StatePreparing })
	start := time.Now()
	work, err := vmdir.BeginStaging(r.dir)
	if err != nil {
		return nil, err
	}
	// Work on a private copy, so the bundle checked is the bundle used.
	snapshot := filepath.Join(work, "bundle.raucb")
	sum, err := fsutil.CopyRegular(s.Firmware, snapshot, bundle.MaxBytes, 0o400)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.EnvFirmware, err)
	}
	cert, err := bundle.Verify(snapshot, time.Now())
	if err != nil {
		return nil, err
	}
	extracted := filepath.Join(work, "bundle")
	manifest, err := bundle.Extract(ctx, snapshot, extracted, cert)
	if err != nil {
		return nil, err
	}
	if manifest.Platform != m.Platform {
		return nil, fmt.Errorf("the bundle is %s firmware, but %s is a %s model", manifest.Platform, m.Name, m.Platform)
	}
	r.logf("firmware %s verified (signer %s); building the disk", manifest.Version, bundle.CertPin(cert))
	tools := disk.Tools{QEMUImg: q.Bin("qemu-img"), QEMUIO: q.Bin("qemu-io")}
	if err := disk.Build(ctx, work, extracted, filepath.Join(work, vmdir.DiskFile), m.Spec(), tools); err != nil {
		return nil, err
	}
	for _, name := range []string{vmdir.TPMDir, vmdir.LogsDir} {
		if err := os.Mkdir(filepath.Join(r.dir, name), 0o700); err != nil {
			return nil, err
		}
	}
	if err := os.Rename(filepath.Join(work, vmdir.DiskFile), filepath.Join(r.dir, vmdir.DiskFile)); err != nil {
		return nil, err
	}
	id, err := vmdir.NewID()
	if err != nil {
		return nil, err
	}
	vm := &vmdir.VM{
		Schema: vmdir.Schema, ID: id, Created: time.Now().UTC(), CreatedBy: "ogvm " + r.version,
		Model: m.Name, Platform: string(m.Platform),
		Firmware: vmdir.Firmware{Version: manifest.Version, BundleSHA256: sum,
			SignerSHA256: bundle.CertPin(cert), SignerCertificate: string(bundle.EncodeCertificate(cert))},
		Assets:    vmdir.Assets{QEMU: qemuPin.ID, QEMUManifestSHA256: qemuPin.ManifestSHA256, BIOSSHA256: biosPin.SHA256},
		Resources: &vmdir.Resources{CPUs: cpus, MemoryMiB: mem},
	}
	if s.OptOut {
		vm.Provisioning = vmdir.Provisioning{OptedOut: true, Complete: true}
		if s.AddressingSet() {
			r.logf("note: %s", ignoredWithOptOut)
		}
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("stopped during preparation: %w", ctx.Err())
	}
	if err := vmdir.Commit(r.dir, vm); err != nil {
		return nil, err
	}
	r.logf("prepared %s in %s: instance %s", r.dir, time.Since(start).Round(time.Second), vm.ID)
	return vm, nil
}
