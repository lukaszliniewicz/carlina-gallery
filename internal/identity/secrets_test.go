package identity

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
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
		if _, err := LoadCredentialCipher(path); err == nil {
			t.Fatalf("shared credential key mode %o was accepted", mode)
		}
	}
}

func TestCredentialCipherAuthenticatesPurposeAndEnvelope(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x42}, 32)
	cipher, err := NewCredentialCipher(key)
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

func TestLoadCredentialCipherAcceptsRawAndBase64Files(t *testing.T) {
	t.Parallel()
	key := bytes.Repeat([]byte{0x17}, 32)
	want, err := NewCredentialCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	nonce, ciphertext, err := want.Seal("test-purpose", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{
		"raw": key, "base64": []byte(base64.RawStdEncoding.EncodeToString(key) + "\n"),
	} {
		path := filepath.Join(t.TempDir(), name+".key")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		cipher, err := LoadCredentialCipher(path)
		if err != nil {
			t.Fatalf("LoadCredentialCipher(%s) error = %v", name, err)
		}
		if plaintext, err := cipher.Open("test-purpose", nonce, ciphertext); err != nil || string(plaintext) != "secret" {
			t.Fatalf("Open() with the %s key file = %q, %v", name, plaintext, err)
		}
	}
}

func TestCredentialCipherFormattingRedactsKeyMaterial(t *testing.T) {
	t.Parallel()
	cipher, err := NewCredentialCipher(bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{
		fmt.Sprint(cipher), fmt.Sprintf("%+v", cipher), fmt.Sprintf("%#v", cipher),
		fmt.Sprint(*cipher), fmt.Sprintf("%+v", *cipher), fmt.Sprintf("%#v", *cipher),
	} {
		if strings.TrimPrefix(rendered, "identity.") != "CredentialCipher(redacted)" {
			t.Fatalf("CredentialCipher formatting = %q, want redacted", rendered)
		}
	}
}

func TestLoadCredentialCipherRedactsReferenceAndContentsInErrors(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	missingPath := filepath.Join(directory, "do-not-disclose.key")
	if _, err := LoadCredentialCipher(missingPath); !errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), missingPath) {
		t.Fatalf("missing key error = %v, want redacted reference", err)
	}
	malformedPath := filepath.Join(directory, "malformed.key")
	const malformed = "do-not-disclose-key-material"
	if err := os.WriteFile(malformedPath, []byte(malformed), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadCredentialCipher(malformedPath); err == nil ||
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
	if _, err := LoadCredentialCipher(reference); err == nil || strings.Contains(err.Error(), reference) {
		t.Fatalf("symbolic-link key error = %v, want redacted rejection", err)
	}
}
