package setup

import (
	"bytes"
	"testing"
)

func TestLocalAIChoiceIsStrictAndDigestBound(t *testing.T) {
	disabled, err := SealInstallationDocument(testInstallationDocument())
	if err != nil {
		t.Fatal(err)
	}
	enabled := disabled
	enabled.LocalAI = true
	enabled, err = SealInstallationDocument(enabled)
	if err != nil {
		t.Fatal(err)
	}
	if enabled.Digest == disabled.Digest || enabled.Version != 3 {
		t.Fatal("optional choice was not bound to v3 authority")
	}
	encoded, err := MarshalInstallationDocument(enabled)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseInstallationDocument(encoded)
	if err != nil || !parsed.LocalAI {
		t.Fatal("enabled choice did not round trip")
	}
	for _, replacement := range []string{`null`, `"true"`, `1`} {
		invalid := bytes.Replace(encoded, []byte(`"local_ai":true`), []byte(`"local_ai":`+replacement), 1)
		if _, err := ParseInstallationDocument(invalid); err == nil {
			t.Fatal("nonboolean choice accepted")
		}
	}
	missing := bytes.Replace(encoded, []byte(`"local_ai":true,`), nil, 1)
	if _, err := ParseInstallationDocument(missing); err == nil {
		t.Fatal("missing choice accepted")
	}
	enabled.LocalAI = false
	if _, err := MarshalInstallationDocument(enabled); err == nil {
		t.Fatal("unsealed choice mutation accepted")
	}
}
