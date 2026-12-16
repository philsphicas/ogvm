package runner

// Tests of the legacy BIOS compatibility: delete with legacy.go.

import (
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/vmdir"
)

const legacyBIOS = "c4c2a7a27d9186449d268d3d5e4189f5b8890d8d57007096a2a2bff953d07e4f"

// A legacy VM's recorded resources win; the settings may only repeat them.
func TestLegacyResources(t *testing.T) {
	spec, _ := model.SpecFor(model.OM2200)
	vm := testVM()
	vm.Platform, vm.Assets.BIOSSHA256 = "om2200", legacyBIOS
	vm.Resources = &vmdir.Resources{CPUs: 4, MemoryMiB: 3072}
	for _, env := range []map[string]string{{}, {config.EnvCPUs: "4", config.EnvMemory: "3072"}} {
		r, _ := testRunner(t, env)
		if cpus, mem, err := r.resources(spec, vm); err != nil || cpus != 4 || mem != 3072 {
			t.Errorf("%v: got %d, %d, %v", env, cpus, mem, err)
		}
	}
	for env, want := range map[string]string{config.EnvCPUs: "2", config.EnvMemory: "4096"} {
		r, _ := testRunner(t, map[string]string{env: want})
		if _, _, err := r.resources(spec, vm); err == nil || !strings.Contains(err.Error(), "set when it was created") {
			t.Errorf("%s=%s: got %v", env, want, err)
		}
	}
}

// A legacy VM's disk keys are sealed against its CPUs and memory too.
func TestLegacyUnsealCause(t *testing.T) {
	vm := testVM()
	vm.Platform, vm.Assets.BIOSSHA256 = "om2200", legacyBIOS
	if got := unsealCause(vm); !strings.Contains(got, "CPUs or memory") {
		t.Error(got)
	}
}

// A golden image on the legacy BIOS fixes its clones' CPUs and memory.
func TestLegacyCloneConflict(t *testing.T) {
	golden := testVM()
	golden.Platform, golden.Resources = "om2200", &vmdir.Resources{CPUs: 4, MemoryMiB: 8192}
	golden.Assets.BIOSSHA256 = legacyBIOS
	for cpus, ok := range map[string]bool{"": true, "4": true, "2": false} {
		env := map[string]string{config.EnvGolden: "/golden", config.EnvRootPassword: ""}
		if cpus != "" {
			env[config.EnvCPUs] = cpus
		}
		r, _ := testRunner(t, env)
		if err := r.cloneConflict(golden); (err == nil) != ok || err != nil && !strings.Contains(err.Error(), "which its clones keep") {
			t.Errorf("%s=%q: %v", config.EnvCPUs, cpus, err)
		}
	}
}
