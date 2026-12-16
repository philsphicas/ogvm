package runner

// Compatibility with OM2200 VMs on the legacy BIOS (see
// vmdir.VM.LegacyBIOS): delete this file with it.

import (
	"fmt"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

// legacyResources returns the CPUs and memory recorded for a VM on the
// legacy BIOS, which the settings may only repeat: its disk keys are sealed
// against them.
func (r *runner) legacyResources(recorded *vmdir.Resources) (int, int, error) {
	for _, c := range []struct {
		name      string
		set, have int
		unit      string
	}{
		{config.EnvCPUs, r.settings.CPUs, recorded.CPUs, " CPUs"},
		{config.EnvMemory, r.settings.MemoryMiB, recorded.MemoryMiB, " MiB"},
	} {
		if c.set != 0 && c.set != c.have {
			return 0, 0, fmt.Errorf("%s=%d, but this VM has %d%s, set when it was created: its disk keys are sealed to its virtual hardware, so it cannot change. Unset %s",
				c.name, c.set, c.have, c.unit, c.name)
		}
	}
	return recorded.CPUs, recorded.MemoryMiB, nil
}

// legacyCloneResources refuses settings that change the CPUs and memory of
// a golden image on the legacy BIOS, which its clones keep.
func (r *runner) legacyCloneResources(golden *vmdir.VM) error {
	s := r.settings
	if s.CPUs != 0 && s.CPUs != golden.Resources.CPUs || s.MemoryMiB != 0 && s.MemoryMiB != golden.Resources.MemoryMiB {
		return fmt.Errorf("the golden image %s has %d CPUs and %d MiB, which its clones keep: it is on the legacy BIOS, so its disk keys are sealed to its virtual hardware; unset %s and %s",
			s.Golden, golden.Resources.CPUs, golden.Resources.MemoryMiB, config.EnvCPUs, config.EnvMemory)
	}
	return nil
}
