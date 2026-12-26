//go:build ogvm_testfw

package bundle

import "github.com/philsphicas/ogvm/internal/model"

// Only the CI build has this linker symbol. Without -X it trusts nothing.
var testSigner string

var TrustedSigners = []string{testSigner}

func platformForCompatible(compatible string) (model.Platform, bool) {
	switch compatible {
	case "ogvm-test-arm":
		return model.CM8100, true
	case "ogvm-test-x86":
		return model.OM2200, true
	}
	return model.PlatformForCompatible(compatible)
}
