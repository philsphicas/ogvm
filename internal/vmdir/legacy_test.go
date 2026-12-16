package vmdir

// Tests of the legacy BIOS compatibility: delete with legacy.go.

import (
	"testing"

	"github.com/philsphicas/ogvm/internal/assets"
)

func TestLegacyBIOS(t *testing.T) {
	if b, ok := assets.Pinned().BIOSBySHA256(legacyBIOS); !ok || b.Name != "seabios-vpd-v0.1.0" {
		t.Fatalf("the legacy BIOS is not pinned: %+v, %v", b, ok)
	}
	for _, tc := range []struct {
		platform, bios string
		want           bool
	}{
		{"om2200", legacyBIOS, true},
		{"om2200", assets.Pinned().CurrentBIOS().SHA256, false},
		{"cm8100", legacyBIOS, false},
	} {
		vm := testVM(t)
		vm.Platform, vm.Assets.BIOSSHA256 = tc.platform, tc.bios
		if got := vm.LegacyBIOS(); got != tc.want {
			t.Errorf("%s with BIOS %q: got %v", tc.platform, tc.bios, got)
		}
	}
}
