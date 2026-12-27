package identity

import (
	"bytes"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOpaqueSecretsAreRandomAndHashable(t *testing.T) {
	t.Parallel()
	first, firstHash, err := newOpaqueSecret()
	if err != nil {
		t.Fatal(err)
	}
	second, secondHash, err := newOpaqueSecret()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || firstHash == secondHash || !validOpaqueSecret(first) || hashSecret(first) != firstHash {
		t.Fatalf("invalid opaque secret contract")
	}
	if validOpaqueSecret(first+"x") || validOpaqueSecret("not-a-secret") {
		t.Fatal("malformed opaque secret accepted")
	}
}

func TestLoadCredentialCipherRejectsSharedKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACLs are not represented by Unix mode bits")
	}
	for _, mode := range []os.FileMode{0o640, 0o604} {
		path := filepath.Join(t.TempDir(), fmt.Sprintf("credential-%o.key", mode))
		if err := os.WriteFile(path, bytes.Repeat([]byte{0x17}, 32), mode); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadCredentialCipher(path, "test-key"); err == nil {
			t.Fatalf("shared credential key mode %o was accepted", mode)
		}
	}
}

func TestCredentialCipherAuthenticatesPurposeAndEnvelope(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x42}, 32)
	cipher, err := NewCredentialCipher("primary-2026", key)
	if err != nil {
		t.Fatal(err)
	}
	nonce, ciphertext, err := cipher.Seal("nextcloud:account-id:app_password", []byte("secret app password"))
	if err != nil {
		t.Fatal(err)
	}
	plaintext, err := cipher.Open("nextcloud:account-id:app_password", nonce, ciphertext)
	if err != nil || string(plaintext) != "secret app password" {
		t.Fatalf("Open() = %q, %v", plaintext, err)
	}
	if _, err := cipher.Open("nextcloud:different:app_password", nonce, ciphertext); err == nil {
		t.Fatal("ciphertext was not bound to its purpose")
	}
	tampered := append([]byte(nil), ciphertext...)
	tampered[len(tampered)-1] ^= 1
	if _, err := cipher.Open("nextcloud:account-id:app_password", nonce, tampered); err == nil {
		t.Fatal("tampered ciphertext authenticated")
	}
}

func TestLoadCredentialCipherFromBase64File(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "credential.key")
	key := bytes.Repeat([]byte{0x17}, 32)
	if err := os.WriteFile(path, []byte(base64.RawStdEncoding.EncodeToString(key)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cipher, err := LoadCredentialCipher(path, "test-key")
	if err != nil || cipher.KeyID() != "test-key" {
		t.Fatalf("LoadCredentialCipher() = %+v, %v", cipher, err)
	}
}

func TestNewCredentialCipherFromEncodedAcceptsRawAndBase64WithoutRetainingInput(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	for _, encoded := range [][]byte{append([]byte(nil), key...), []byte(base64.StdEncoding.EncodeToString(key))} {
		before := append([]byte(nil), encoded...)
		cipher, err := NewCredentialCipherFromEncoded("test-key", encoded)
		if err != nil || cipher == nil || cipher.KeyID() != "test-key" {
			t.Fatalf("NewCredentialCipherFromEncoded() = %#v, %v", cipher, err)
		}
		for index := range encoded {
			encoded[index] ^= 0xff
		}
		if subtle.ConstantTimeCompare(before, encoded) == 1 {
			t.Fatal("test did not mutate caller buffer")
		}
		nonce, ciphertext, err := cipher.Seal("test-purpose", []byte("secret"))
		if err != nil {
			t.Fatal(err)
		}
		plaintext, err := cipher.Open("test-purpose", nonce, ciphertext)
		if err != nil || string(plaintext) != "secret" {
			t.Fatalf("cipher retained caller storage: plaintext=%q error=%v", plaintext, err)
		}
	}
}

func TestLoadCredentialCipherRedactsReferenceAndContentsInErrors(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	missingPath := filepath.Join(directory, "do-not-disclose.key")
	if _, err := LoadCredentialCipher(missingPath, "test-key"); err == nil || strings.Contains(err.Error(), missingPath) {
		t.Fatalf("missing key error = %v, want redacted reference", err)
	}
	malformedPath := filepath.Join(directory, "malformed.key")
	const malformed = "do-not-disclose-key-material"
	if err := os.WriteFile(malformedPath, []byte(malformed), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentialCipher(malformedPath, "test-key"); err == nil ||
		strings.Contains(err.Error(), malformedPath) || strings.Contains(err.Error(), malformed) {
		t.Fatalf("malformed key error = %v, want redacted reference and contents", err)
	}
}

func TestLoadCredentialCipherRejectsSymbolicLinkWithoutDisclosure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic-link creation is not universally available to Windows test users")
	}
	directory := t.TempDir()
	target := filepath.Join(directory, "target.key")
	if err := os.WriteFile(target, bytes.Repeat([]byte{0x17}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	reference := filepath.Join(directory, "reference.key")
	if err := os.Symlink(target, reference); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentialCipher(reference, "test-key"); err == nil || strings.Contains(err.Error(), reference) {
		t.Fatalf("symbolic-link key error = %v, want redacted rejection", err)
	}
}
