package identity

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

var keyIDPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)

func newOpaqueSecret() (string, string, error) {
	buffer := make([]byte, 32)
	defer wipeSecretBytes(buffer)
	if _, err := rand.Read(buffer); err != nil {
		return "", "", fmt.Errorf("generate opaque secret: %w", err)
	}
	secret := base64.RawURLEncoding.EncodeToString(buffer)
	return secret, hashSecret(secret), nil
}

func hashSecret(secret string) string {
	return hashSecretBytes([]byte(secret))
}

func hashSecretBytes(secret []byte) string {
	digest := sha256.Sum256(secret)
	return hex.EncodeToString(digest[:])
}

func validOpaqueSecret(secret string) bool {
	if len(secret) != 43 {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(secret)
	return err == nil && len(decoded) == 32
}

// CredentialCipher encrypts connector secrets with AES-256-GCM. The key is a
// deployment secret loaded from a protected file and is never stored in the
// database.
type CredentialCipher struct {
	keyID               string
	aead                cipher.AEAD
	materialFingerprint [sha256.Size]byte
}

func NewCredentialCipher(keyID string, key []byte) (*CredentialCipher, error) {
	if !keyIDPattern.MatchString(keyID) {
		return nil, fmt.Errorf("credential key ID must match %s", keyIDPattern.String())
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("credential key must contain exactly 32 bytes")
	}
	materialFingerprint := sha256.Sum256(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize credential cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize credential AEAD: %w", err)
	}
	return &CredentialCipher{
		keyID:               keyID,
		aead:                aead,
		materialFingerprint: materialFingerprint,
	}, nil
}

// LoadCredentialCipher accepts a raw 32-byte protected file or a
// base64/base64url representation. It remains the active-key compatibility
// API; LoadCredentialKeyring extends it with bounded previous keys.
func LoadCredentialCipher(filePath, keyID string) (*CredentialCipher, error) {
	data, err := readProtectedCredentialReference(filePath, maximumCredentialKeyFileBytes)
	if err != nil {
		return nil, err
	}
	defer wipeSecretBytes(data)
	return NewCredentialCipherFromEncoded(keyID, data)
}

// NewCredentialCipherFromEncoded constructs a credential cipher from an
// already protected raw or base64-encoded 32-byte key. It does not retain or
// modify encoded; callers remain responsible for wiping their buffer. This is
// the descriptor-reader counterpart to LoadCredentialCipher for boundaries
// that must not reopen a path after safely opening a file themselves.
func NewCredentialCipherFromEncoded(keyID string, encoded []byte) (*CredentialCipher, error) {
	key, err := decodeCredentialKey(encoded)
	if err != nil {
		return nil, err
	}
	defer wipeSecretBytes(key)
	return NewCredentialCipher(keyID, key)
}

func decodeCredentialKey(data []byte) ([]byte, error) {
	if len(data) == 32 {
		key := make([]byte, 32)
		copy(key, data)
		return key, nil
	}

	encoded := bytes.TrimSpace(data)
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		candidate := make([]byte, encoding.DecodedLen(len(encoded)))
		length, decodeErr := encoding.Decode(candidate, encoded)
		if decodeErr == nil && length == 32 {
			return candidate[:length], nil
		}
		wipeSecretBytes(candidate)
	}
	return nil, fmt.Errorf("credential key file must encode exactly 32 bytes")
}

func wipeSecretBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func (credentialCipher *CredentialCipher) KeyID() string {
	if credentialCipher == nil {
		return ""
	}
	return credentialCipher.keyID
}

// String and GoString intentionally suppress the key identifier and the
// process-private key-material comparison token from logs and diagnostics.
func (credentialCipher CredentialCipher) String() string {
	return "CredentialCipher(redacted)"
}

func (credentialCipher CredentialCipher) GoString() string {
	return "identity.CredentialCipher(redacted)"
}

func (credentialCipher *CredentialCipher) Seal(purpose string, plaintext []byte) ([]byte, []byte, error) {
	if credentialCipher == nil || credentialCipher.aead == nil {
		return nil, nil, fmt.Errorf("credential cipher is not configured")
	}
	if err := validateCipherPurpose(purpose); err != nil {
		return nil, nil, err
	}
	if len(plaintext) < 1 || len(plaintext) > 16368 {
		return nil, nil, fmt.Errorf("credential plaintext must contain 1 to 16368 bytes")
	}
	nonce := make([]byte, credentialCipher.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, fmt.Errorf("generate credential nonce: %w", err)
	}
	ciphertext := credentialCipher.aead.Seal(nil, nonce, plaintext, credentialCipher.additionalData(purpose))
	return nonce, ciphertext, nil
}

func (credentialCipher *CredentialCipher) Open(purpose string, nonce, ciphertext []byte) ([]byte, error) {
	if credentialCipher == nil || credentialCipher.aead == nil {
		return nil, fmt.Errorf("credential cipher is not configured")
	}
	if err := validateCipherPurpose(purpose); err != nil {
		return nil, err
	}
	if len(nonce) != credentialCipher.aead.NonceSize() || len(ciphertext) < credentialCipher.aead.Overhead() {
		return nil, fmt.Errorf("credential envelope is invalid")
	}
	plaintext, err := credentialCipher.aead.Open(nil, nonce, ciphertext, credentialCipher.additionalData(purpose))
	if err != nil {
		return nil, fmt.Errorf("credential envelope authentication failed")
	}
	return plaintext, nil
}

func (credentialCipher *CredentialCipher) additionalData(purpose string) []byte {
	return []byte("carlina-gallery:credential:v1:" + credentialCipher.keyID + ":" + purpose)
}

func validateCipherPurpose(purpose string) error {
	if len(purpose) < 1 || len(purpose) > 512 || strings.TrimSpace(purpose) != purpose {
		return fmt.Errorf("credential purpose must contain 1 to 512 trimmed characters")
	}
	return nil
}
