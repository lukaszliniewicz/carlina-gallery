// Package releasetrust owns the closed release-verification key selection.
// It contains one disposable development authority; it is not a production
// signing or HSM-ceremony trust set.
package releasetrust

import "crypto/ed25519"

const developmentOfficialKeyID = "release-dev-2026-08-28"

var officialPublicKeys = map[string]ed25519.PublicKey{
	developmentOfficialKeyID: {
		0x6f, 0x5b, 0xb4, 0xc7, 0x3f, 0xe0, 0xe4, 0xfe,
		0x8b, 0x9e, 0xb0, 0x98, 0xf1, 0xfc, 0x85, 0x11,
		0x3f, 0xf4, 0x71, 0x3f, 0x9e, 0x75, 0xe5, 0x3c,
		0xdd, 0xc2, 0xee, 0xe0, 0xd0, 0x35, 0x7d, 0xf9,
	},
}

// OfficialPublicKeys returns a defensive copy of the closed trust map.
// Callers cannot add an authority that survives a subsequent lookup, nor can
// they mutate a stored key through a shared byte slice.
func OfficialPublicKeys() map[string]ed25519.PublicKey {
	keys := make(map[string]ed25519.PublicKey, len(officialPublicKeys))
	for keyID, key := range officialPublicKeys {
		keys[keyID] = append(ed25519.PublicKey(nil), key...)
	}
	return keys
}
