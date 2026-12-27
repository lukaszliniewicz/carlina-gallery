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
	"strings"
)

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

// CredentialCipher encrypts stored passwords, tokens and API keys with
// AES-256-GCM. A gallery has one key. It comes from a protected file and is
// never stored in the database.
type CredentialCipher struct {
	aead cipher.AEAD
}

func NewCredentialCipher(key []byte) (*CredentialCipher, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("credential key must contain exactly 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize credential cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize credential AEAD: %w", err)
	}
	return &CredentialCipher{aead: aead}, nil
}

// LoadCredentialCipher accepts a protected file with the 32 bytes of the key,
// or with their base64 or base64url representation.
func LoadCredentialCipher(filePath string) (*CredentialCipher, error) {
	data, err := readProtectedCredentialReference(filePath, maximumCredentialKeyFileBytes)
	if err != nil {
		return nil, err
	}
	defer wipeSecretBytes(data)
	key, err := decodeCredentialKey(data)
	if err != nil {
		return nil, err
	}
	defer wipeSecretBytes(key)
	return NewCredentialCipher(key)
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

// String and GoString keep the key out of logs and diagnostics.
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
	ciphertext := credentialCipher.aead.Seal(nil, nonce, plaintext, additionalData(purpose))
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
	plaintext, err := credentialCipher.aead.Open(nil, nonce, ciphertext, additionalData(purpose))
	if err != nil {
		return nil, fmt.Errorf("credential envelope authentication failed")
	}
	return plaintext, nil
}

// additionalData binds a ciphertext to its purpose, which names its row.
func additionalData(purpose string) []byte {
	return []byte("carlina-gallery:credential:v1:" + purpose)
}

func validateCipherPurpose(purpose string) error {
	if len(purpose) < 1 || len(purpose) > 512 || strings.TrimSpace(purpose) != purpose {
		return fmt.Errorf("credential purpose must contain 1 to 512 trimmed characters")
	}
	return nil
}
