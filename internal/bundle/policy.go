//go:build !ogvm_testfw

package bundle

import "github.com/philsphicas/ogvm/internal/model"

// TrustedSigners are the SHA256 fingerprints (of the DER) of the firmware
// signing certificates ogvm trusts. They are pinned here, independently of
// any bundle: a bundle's own certificate is never trusted by itself. If
// Opengear rotates its signing key, a new ogvm release adds the new pin.
var TrustedSigners = []string{
	// OM2200 and CM8100 firmware.
	"436d5963ef504b8c82b897b8eaec5e8472a9f87b5f2ee782f4ab620170a69a1c",
}

func platformForCompatible(compatible string) (model.Platform, bool) {
	return model.PlatformForCompatible(compatible)
}
