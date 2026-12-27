package releasetrust

import (
	"bytes"
	"crypto/ed25519"
	"testing"
)

func TestOfficialPublicKeysReturnsExactDevelopmentKeyAndDefensiveCopies(t *testing.T) {
	want := ed25519.PublicKey{
		0x6f, 0x5b, 0xb4, 0xc7, 0x3f, 0xe0, 0xe4, 0xfe,
		0x8b, 0x9e, 0xb0, 0x98, 0xf1, 0xfc, 0x85, 0x11,
		0x3f, 0xf4, 0x71, 0x3f, 0x9e, 0x75, 0xe5, 0x3c,
		0xdd, 0xc2, 0xee, 0xe0, 0xd0, 0x35, 0x7d, 0xf9,
	}
	if developmentOfficialKeyID != "release-dev-2026-08-28" {
		t.Fatalf("development key ID = %q", developmentOfficialKeyID)
	}
	first := OfficialPublicKeys()
	got, found := first[developmentOfficialKeyID]
	if !found || len(first) != 1 || len(got) != ed25519.PublicKeySize || !bytes.Equal(got, want) {
		t.Fatalf("OfficialPublicKeys() = %#v, want one exact %q public key", first, developmentOfficialKeyID)
	}
	got[0] ^= 0xff
	first["caller-added"] = make(ed25519.PublicKey, ed25519.PublicKeySize)
	delete(first, developmentOfficialKeyID)

	second := OfficialPublicKeys()
	got, found = second[developmentOfficialKeyID]
	if !found || len(second) != 1 || len(got) != ed25519.PublicKeySize || !bytes.Equal(got, want) {
		t.Fatalf("OfficialPublicKeys() retained caller mutation: %#v", second)
	}
}
