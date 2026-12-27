package identity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestCredentialKeyringUsesActiveAndPreviousKeys(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := NewCredentialCipher("previous-2025", bytes.Repeat([]byte{0x50}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active, previous)
	if err != nil {
		t.Fatal(err)
	}
	if !keyring.ContainsKey(active.KeyID()) || !keyring.ContainsKey(previous.KeyID()) || keyring.ContainsKey("removed-2024") {
		t.Fatal("ContainsKey() did not reflect active-plus-previous membership")
	}
	previousIDs := keyring.PreviousKeyIDs()
	if len(previousIDs) != 1 || previousIDs[0] != previous.KeyID() {
		t.Fatalf("PreviousKeyIDs() = %q, want %q", previousIDs, previous.KeyID())
	}
	previousIDs[0] = "mutated"
	if keyring.PreviousKeyIDs()[0] != previous.KeyID() {
		t.Fatal("PreviousKeyIDs() returned mutable keyring state")
	}
	envelope, err := keyring.Seal("runtime-secret:slot:material:2", []byte("current secret"))
	if err != nil {
		t.Fatal(err)
	}
	if envelope.KeyID != "active-2026" {
		t.Fatalf("Seal() key ID = %q, want active key", envelope.KeyID)
	}
	encoded, err := json.Marshal(envelope)
	if err != nil || string(encoded) != "{}" {
		t.Fatalf("CredentialEnvelope JSON = %s, %v; envelope fields must never be API data", encoded, err)
	}
	for _, rendered := range []string{
		fmt.Sprint(envelope), fmt.Sprintf("%+v", envelope), fmt.Sprintf("%#v", envelope),
	} {
		for _, forbidden := range []string{"active-2026", "current secret"} {
			if strings.Contains(rendered, forbidden) {
				t.Fatalf("CredentialEnvelope formatting disclosed %q: %s", forbidden, rendered)
			}
		}
	}
	oldNonce, oldCiphertext, err := previous.Seal("runtime-secret:slot:material:1", []byte("previous secret"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := keyring.Open("runtime-secret:slot:material:1", previous.KeyID(), oldNonce, oldCiphertext)
	if err != nil || string(plaintext) != "previous secret" {
		t.Fatalf("Open(previous) = %q, %v", plaintext, err)
	}
	wipeSecretBytes(plaintext)
}

func TestCredentialKeyringSealsWithExactKeyID(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := NewCredentialCipher("previous-2025", bytes.Repeat([]byte{0x50}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active, previous)
	if err != nil {
		t.Fatal(err)
	}
	purpose := "runtime-secret:slot:material:2"

	for _, testCase := range []struct {
		name  string
		keyID string
	}{
		{name: "active", keyID: active.KeyID()},
		{name: "previous", keyID: previous.KeyID()},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			envelope, sealErr := keyring.SealWithKeyID(testCase.keyID, purpose, []byte("generation attestation"))
			if sealErr != nil {
				t.Fatal(sealErr)
			}
			if envelope.KeyID != testCase.keyID {
				t.Fatalf("SealWithKeyID() key ID = %q, want %q", envelope.KeyID, testCase.keyID)
			}
			plaintext, openErr := keyring.Open(purpose, envelope.KeyID, envelope.Nonce, envelope.Ciphertext)
			if openErr != nil {
				t.Fatal(openErr)
			}
			if string(plaintext) != "generation attestation" {
				t.Fatalf("Open(SealWithKeyID()) = %q, want generation attestation", plaintext)
			}
			wipeSecretBytes(plaintext)
		})
	}

	sealedByDefault, err := keyring.Seal(purpose, []byte("ordinary write"))
	if err != nil {
		t.Fatal(err)
	}
	if sealedByDefault.KeyID != active.KeyID() {
		t.Fatalf("Seal() key ID = %q, want active key %q", sealedByDefault.KeyID, active.KeyID())
	}
}

func TestCredentialKeyringSealWithKeyIDRejectsUnavailableKeys(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := NewCredentialCipher("previous-2025", bytes.Repeat([]byte{0x50}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active, previous)
	if err != nil {
		t.Fatal(err)
	}

	for _, keyID := range []string{"Bad Key", "removed-2024"} {
		envelope, sealErr := keyring.SealWithKeyID(keyID, "runtime-secret:slot:material:2", []byte("secret"))
		if sealErr == nil {
			t.Fatalf("SealWithKeyID(%q) succeeded", keyID)
		}
		if envelope.KeyID != "" || envelope.Nonce != nil || envelope.Ciphertext != nil {
			t.Fatalf("SealWithKeyID(%q) returned envelope on error: %#v", keyID, envelope)
		}
		for _, forbidden := range []string{keyID, active.KeyID(), previous.KeyID()} {
			if strings.Contains(sealErr.Error(), forbidden) {
				t.Fatalf("SealWithKeyID(%q) disclosed key ID in error: %v", keyID, sealErr)
			}
		}
	}
}

func TestCredentialKeyringSealWithKeyIDUsesSealValidation(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active)
	if err != nil {
		t.Fatal(err)
	}

	for _, testCase := range []struct {
		name      string
		purpose   string
		plaintext []byte
	}{
		{name: "empty purpose", plaintext: []byte("secret")},
		{name: "untrimmed purpose", purpose: " runtime-secret:slot:material:2", plaintext: []byte("secret")},
		{name: "empty plaintext", purpose: "runtime-secret:slot:material:2"},
		{name: "oversize plaintext", purpose: "runtime-secret:slot:material:2", plaintext: bytes.Repeat([]byte{'x'}, 16369)},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, wantErr := keyring.Seal(testCase.purpose, testCase.plaintext)
			_, gotErr := keyring.SealWithKeyID(active.KeyID(), testCase.purpose, testCase.plaintext)
			if wantErr == nil || gotErr == nil {
				t.Fatalf("Seal() error = %v, SealWithKeyID() error = %v; both must reject invalid input", wantErr, gotErr)
			}
			if gotErr.Error() != wantErr.Error() {
				t.Fatalf("SealWithKeyID() error = %q, want Seal() error %q", gotErr, wantErr)
			}
		})
	}
}

func TestCredentialKeyringRewrapsAndVerifiesPreviousEnvelope(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := NewCredentialCipher("previous-2025", bytes.Repeat([]byte{0x50}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active, previous)
	if err != nil {
		t.Fatal(err)
	}
	purpose := "runtime-secret:slot:material:2"
	nonce, ciphertext, err := previous.Seal(purpose, []byte("secret retained across key rotation"))
	if err != nil {
		t.Fatal(err)
	}
	rewrapped, err := keyring.RewrapAndVerify(purpose, previous.KeyID(), nonce, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if rewrapped.KeyID != active.KeyID() {
		t.Fatalf("RewrapAndVerify() key ID = %q, want %q", rewrapped.KeyID, active.KeyID())
	}
	plaintext, err := keyring.Open(purpose, rewrapped.KeyID, rewrapped.Nonce, rewrapped.Ciphertext)
	if err != nil || string(plaintext) != "secret retained across key rotation" {
		t.Fatalf("Open(rewrapped) = %q, %v", plaintext, err)
	}
	wipeSecretBytes(plaintext)
	if _, err := keyring.RewrapAndVerify(purpose, active.KeyID(), rewrapped.Nonce, rewrapped.Ciphertext); err == nil ||
		strings.Contains(err.Error(), active.KeyID()) {
		t.Fatalf("active source rewrap error = %v, want redacted rejection", err)
	}
	if _, err := keyring.RewrapAndVerify(purpose, "removed-2024", nonce, ciphertext); err == nil ||
		strings.Contains(err.Error(), "removed-2024") {
		t.Fatalf("missing source rewrap error = %v, want redacted rejection", err)
	}
}

func TestCredentialEnvelopeWipeIsIdempotent(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := keyring.Seal("runtime-secret:slot:material:2", []byte("ciphertext cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	nonce, ciphertext := envelope.Nonce, envelope.Ciphertext
	envelope.Wipe()
	if envelope.KeyID != "" || envelope.Nonce != nil || envelope.Ciphertext != nil {
		t.Fatalf("Wipe() retained envelope fields: %+v", envelope)
	}
	for _, value := range append(nonce, ciphertext...) {
		if value != 0 {
			t.Fatal("Wipe() did not clear envelope bytes")
		}
	}
	envelope.Wipe()
	var nilEnvelope *CredentialEnvelope
	nilEnvelope.Wipe()
}

func TestCredentialKeyringFailsClosed(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := keyring.Seal("runtime-secret:slot:material:1", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := keyring.Open("runtime-secret:slot:material:1", "removed-2024", envelope.Nonce, envelope.Ciphertext); err == nil ||
		strings.Contains(err.Error(), "removed-2024") {
		t.Fatalf("unknown key error = %v, want non-disclosing failure", err)
	}
	if _, err := keyring.Open("runtime-secret:slot:other", envelope.KeyID, envelope.Nonce, envelope.Ciphertext); err == nil {
		t.Fatal("purpose mismatch was accepted")
	}
	duplicate, err := NewCredentialKeyring(active, active)
	if err == nil || duplicate != nil {
		t.Fatalf("duplicate keyring = %+v, %v", duplicate, err)
	}
}

func TestCredentialKeyringRejectsDuplicateKeyMaterialWithoutDisclosure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		activeKey byte
		previous  []byte
	}{
		{
			name:      "active and previous",
			activeKey: 0x41,
			previous:  []byte{0x41},
		},
		{
			name:      "two previous keys",
			activeKey: 0x41,
			previous:  []byte{0x42, 0x42},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			activeID := "active-2026"
			active, err := NewCredentialCipher(activeID, bytes.Repeat([]byte{testCase.activeKey}, 32))
			if err != nil {
				t.Fatal(err)
			}
			previous := make([]*CredentialCipher, 0, len(testCase.previous))
			previousIDs := make([]string, 0, len(testCase.previous))
			for index, material := range testCase.previous {
				keyID := fmt.Sprintf("previous-%d", index+1)
				cipher, cipherErr := NewCredentialCipher(keyID, bytes.Repeat([]byte{material}, 32))
				if cipherErr != nil {
					t.Fatal(cipherErr)
				}
				previous = append(previous, cipher)
				previousIDs = append(previousIDs, keyID)
			}

			keyring, keyringErr := NewCredentialKeyring(active, previous...)
			if keyringErr == nil || keyring != nil {
				t.Fatalf("NewCredentialKeyring() = %#v, %v; want redacted duplicate-material rejection", keyring, keyringErr)
			}
			for _, forbidden := range append([]string{activeID, fmt.Sprintf("%x", active.materialFingerprint)}, previousIDs...) {
				if strings.Contains(keyringErr.Error(), forbidden) {
					t.Fatalf("NewCredentialKeyring() error disclosed key ID %q: %v", forbidden, keyringErr)
				}
			}
		})
	}
}

func TestCredentialKeyringAcceptsDistinctKeyMaterial(t *testing.T) {
	t.Parallel()
	active, err := NewCredentialCipher("active-2026", bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	firstPrevious, err := NewCredentialCipher("previous-2025", bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatal(err)
	}
	secondPrevious, err := NewCredentialCipher("previous-2024", bytes.Repeat([]byte{0x43}, 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewCredentialKeyring(active, firstPrevious, secondPrevious); err != nil {
		t.Fatalf("NewCredentialKeyring() rejected distinct material: %v", err)
	}
}

func TestCredentialCipherFormattingRedactsKeyMaterialComparisonToken(t *testing.T) {
	t.Parallel()
	keyID := "active-2026"
	cipher, err := NewCredentialCipher(keyID, bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{
		fmt.Sprint(cipher), fmt.Sprintf("%+v", cipher), fmt.Sprintf("%#v", cipher),
		fmt.Sprint(*cipher), fmt.Sprintf("%+v", *cipher), fmt.Sprintf("%#v", *cipher),
	} {
		for _, forbidden := range []string{keyID, fmt.Sprintf("%x", cipher.materialFingerprint)} {
			if strings.Contains(rendered, forbidden) {
				t.Fatalf("CredentialCipher formatting disclosed protected data %q: %s", forbidden, rendered)
			}
		}
	}
}
