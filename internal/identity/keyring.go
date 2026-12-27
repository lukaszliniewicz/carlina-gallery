package identity

import (
	"crypto/subtle"
	"fmt"
)

const maximumPreviousCredentialKeys = 4

// CredentialEnvelope is an in-memory AES-GCM envelope. It is intentionally
// not a JSON/API projection; callers persist it only in a repository that
// keeps envelope data out of read responses.
type CredentialEnvelope struct {
	KeyID      string `json:"-"`
	Nonce      []byte `json:"-"`
	Ciphertext []byte `json:"-"`
}

func (CredentialEnvelope) String() string {
	return "CredentialEnvelope(redacted)"
}

func (CredentialEnvelope) GoString() string {
	return "identity.CredentialEnvelope(redacted)"
}

// Wipe overwrites and releases the envelope nonce and ciphertext after the
// caller has persisted or otherwise finished with it. It also clears KeyID so
// a wiped envelope cannot be accidentally reused. Wipe is safe to call more
// than once, including on a nil receiver.
func (envelope *CredentialEnvelope) Wipe() {
	if envelope == nil {
		return
	}
	wipeSecretBytes(envelope.Nonce)
	wipeSecretBytes(envelope.Ciphertext)
	envelope.KeyID = ""
	envelope.Nonce = nil
	envelope.Ciphertext = nil
}

// CredentialKeyring keeps exactly one active CredentialCipher plus a small,
// explicitly retained set of previous ciphers. Encryption always uses the
// active key; decryption chooses the key named by the persisted envelope.
// It lets repositories rewrap envelopes without changing their semantic
// secret-material identity.
type CredentialKeyring struct {
	active         *CredentialCipher
	keys           map[string]*CredentialCipher
	previousKeyIDs []string
}

func NewCredentialKeyring(active *CredentialCipher, previous ...*CredentialCipher) (*CredentialKeyring, error) {
	if active == nil || active.KeyID() == "" {
		return nil, fmt.Errorf("active credential cipher is required")
	}
	if len(previous) > maximumPreviousCredentialKeys {
		return nil, fmt.Errorf("credential keyring supports at most %d previous keys", maximumPreviousCredentialKeys)
	}
	keys := make(map[string]*CredentialCipher, len(previous)+1)
	previousKeyIDs := make([]string, 0, len(previous))
	configuredCiphers := make([]*CredentialCipher, 0, len(previous)+1)
	keys[active.KeyID()] = active
	configuredCiphers = append(configuredCiphers, active)
	for _, candidate := range previous {
		if candidate == nil || candidate.KeyID() == "" {
			return nil, fmt.Errorf("previous credential cipher is required")
		}
		if _, exists := keys[candidate.KeyID()]; exists {
			return nil, fmt.Errorf("credential keyring contains a duplicate key ID")
		}
		for _, configured := range configuredCiphers {
			if subtle.ConstantTimeCompare(candidate.materialFingerprint[:], configured.materialFingerprint[:]) == 1 {
				return nil, fmt.Errorf("credential keyring cannot use duplicate key material")
			}
		}
		keys[candidate.KeyID()] = candidate
		previousKeyIDs = append(previousKeyIDs, candidate.KeyID())
		configuredCiphers = append(configuredCiphers, candidate)
	}
	return &CredentialKeyring{active: active, keys: keys, previousKeyIDs: previousKeyIDs}, nil
}

// ContainsKey reports whether the configured active or retained previous
// keyring can open an envelope named by keyID. It does not expose a cipher.
func (keyring *CredentialKeyring) ContainsKey(keyID string) bool {
	if keyring == nil || keyring.keys == nil {
		return false
	}
	_, exists := keyring.keys[keyID]
	return exists
}

// PreviousKeyIDs returns the configured previous key identifiers in stable
// manifest order. The returned slice is a copy.
func (keyring *CredentialKeyring) PreviousKeyIDs() []string {
	if keyring == nil || len(keyring.previousKeyIDs) == 0 {
		return nil
	}
	return append([]string(nil), keyring.previousKeyIDs...)
}

// VerifyKeyReference proves that one protected key file contains the same
// material retained under keyID by this already loaded keyring. It exposes
// neither material nor fingerprints and is intended for protected backup and
// restore boundaries that must close key-file replacement races.
func (keyring *CredentialKeyring) VerifyKeyReference(keyID, file string) error {
	if keyring == nil || keyring.keys == nil || keyID == "" || file == "" {
		return fmt.Errorf("credential key reference cannot be verified")
	}
	expected, ok := keyring.keys[keyID]
	if !ok || expected == nil {
		return fmt.Errorf("credential key reference cannot be verified")
	}
	candidate, err := LoadCredentialCipher(file, keyID)
	if err != nil || candidate == nil || subtle.ConstantTimeCompare(expected.materialFingerprint[:], candidate.materialFingerprint[:]) != 1 {
		return fmt.Errorf("credential key reference cannot be verified")
	}
	return nil
}

func (keyring *CredentialKeyring) ActiveKeyID() string {
	if keyring == nil || keyring.active == nil {
		return ""
	}
	return keyring.active.KeyID()
}

// Seal creates an envelope with the active cipher. The caller owns the
// plaintext and must wipe it after the surrounding operation finishes.
func (keyring *CredentialKeyring) Seal(purpose string, plaintext []byte) (CredentialEnvelope, error) {
	if keyring == nil || keyring.active == nil {
		return CredentialEnvelope{}, fmt.Errorf("credential keyring is not configured")
	}
	nonce, ciphertext, err := keyring.active.Seal(purpose, plaintext)
	if err != nil {
		return CredentialEnvelope{}, err
	}
	return CredentialEnvelope{KeyID: keyring.active.KeyID(), Nonce: nonce, Ciphertext: ciphertext}, nil
}

// SealWithKeyID seals with the exact configured active or retained cipher.
// It is only for migration-inferred generation attestation bootstrap and
// recovery/rewrap metadata; ordinary secret writes must use Seal. Callers
// must DB-fence their authority before accepting its returned envelope.
func (keyring *CredentialKeyring) SealWithKeyID(
	keyID, purpose string, plaintext []byte,
) (CredentialEnvelope, error) {
	if keyring == nil || len(keyring.keys) == 0 {
		return CredentialEnvelope{}, fmt.Errorf("credential keyring is not configured")
	}
	if !keyIDPattern.MatchString(keyID) {
		return CredentialEnvelope{}, fmt.Errorf("credential envelope key is unavailable")
	}
	cipher, exists := keyring.keys[keyID]
	if !exists || cipher == nil {
		return CredentialEnvelope{}, fmt.Errorf("credential envelope key is unavailable")
	}
	nonce, ciphertext, err := cipher.Seal(purpose, plaintext)
	if err != nil {
		return CredentialEnvelope{}, err
	}
	return CredentialEnvelope{KeyID: keyID, Nonce: nonce, Ciphertext: ciphertext}, nil
}

// Open authenticates and opens an envelope with its named cipher. Unknown,
// malformed, and unauthenticated envelopes deliberately collapse to stable
// non-sensitive errors; the persisted key ID is not echoed.
func (keyring *CredentialKeyring) Open(purpose, keyID string, nonce, ciphertext []byte) ([]byte, error) {
	if keyring == nil || len(keyring.keys) == 0 {
		return nil, fmt.Errorf("credential keyring is not configured")
	}
	cipher, exists := keyring.keys[keyID]
	if !exists || cipher == nil {
		return nil, fmt.Errorf("credential envelope key is unavailable")
	}
	plaintext, err := cipher.Open(purpose, nonce, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("credential envelope cannot be opened")
	}
	return plaintext, nil
}

// RewrapAndVerify opens an existing envelope using its retained previous key,
// seals it using the active key, then authenticates and constant-time verifies
// the result before returning it. It owns and overwrites the transient
// plaintext. Rewrapping an already-active envelope is rejected so callers do
// not use this operation as an unversioned rewrite primitive.
func (keyring *CredentialKeyring) RewrapAndVerify(
	purpose, sourceKeyID string, nonce, ciphertext []byte,
) (CredentialEnvelope, error) {
	if keyring == nil || keyring.active == nil || len(keyring.keys) == 0 {
		return CredentialEnvelope{}, fmt.Errorf("credential keyring is not configured")
	}
	if sourceKeyID == keyring.active.KeyID() {
		return CredentialEnvelope{}, fmt.Errorf("credential envelope is already sealed with the active key")
	}

	plaintext, err := keyring.Open(purpose, sourceKeyID, nonce, ciphertext)
	if err != nil {
		return CredentialEnvelope{}, fmt.Errorf("credential envelope rewrap failed")
	}
	defer wipeSecretBytes(plaintext)

	rewrapped, err := keyring.Seal(purpose, plaintext)
	if err != nil {
		return CredentialEnvelope{}, fmt.Errorf("credential envelope rewrap failed")
	}
	verified, err := keyring.Open(purpose, rewrapped.KeyID, rewrapped.Nonce, rewrapped.Ciphertext)
	if err != nil {
		rewrapped.Wipe()
		return CredentialEnvelope{}, fmt.Errorf("credential envelope rewrap verification failed")
	}
	defer wipeSecretBytes(verified)
	if subtle.ConstantTimeCompare(plaintext, verified) != 1 {
		rewrapped.Wipe()
		return CredentialEnvelope{}, fmt.Errorf("credential envelope rewrap verification failed")
	}
	return rewrapped, nil
}
