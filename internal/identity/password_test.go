package identity

import (
	"errors"
	"strings"
	"testing"
)

func TestArgon2idPasswordRoundTrip(t *testing.T) {
	t.Parallel()
	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	password := []byte("correct horse carlina battery")
	hash, err := hasher.Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Fatalf("hash = %q", hash)
	}
	matched, err := hasher.Verify(password, hash)
	if err != nil || !matched {
		t.Fatalf("Verify(correct) = %v, %v", matched, err)
	}
	matched, err = hasher.Verify([]byte("incorrect but long password"), hash)
	if err != nil || matched {
		t.Fatalf("Verify(incorrect) = %v, %v", matched, err)
	}
	second, err := hasher.Hash(password)
	if err != nil || second == hash {
		t.Fatalf("salted hashes must differ: second=%q error=%v", second, err)
	}
}

func TestArgon2idParserRejectsUnboundedOrMalformedHashes(t *testing.T) {
	t.Parallel()
	malformed := []string{
		"", "$argon2i$v=19$m=19456,t=2,p=1$aaaa$bbbb",
		"$argon2id$v=19$m=999999999,t=2,p=1$MTIzNDU2Nzg5MDEyMzQ1Ng$MTIzNDU2Nzg5MDEyMzQ1Ng",
		"$argon2id$v=19$t=2,m=19456,p=1$MTIzNDU2Nzg5MDEyMzQ1Ng$MTIzNDU2Nzg5MDEyMzQ1Ng",
	}
	for _, encoded := range malformed {
		if _, _, _, err := parseArgon2Hash(encoded); err == nil {
			t.Errorf("parseArgon2Hash(%q) error = nil", encoded)
		}
	}
}

func TestPasswordPolicy(t *testing.T) {
	t.Parallel()
	for _, password := range [][]byte{[]byte("short"), make([]byte, 1025), {0xff, 0xfe, 0xfd, 'a', 'b', 'c', 'd', 'e', 'f', 'g', 'h', 'i'}} {
		if err := ValidatePassword(password); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("ValidatePassword(%d bytes) = %v", len(password), err)
		}
	}
	if err := ValidatePassword([]byte("długi-i-poprawny-sekret")); err != nil {
		t.Fatalf("Unicode password rejected: %v", err)
	}
}

func BenchmarkArgon2idDefaultHash(b *testing.B) {
	hasher, err := NewArgon2idHasher(DefaultArgon2Parameters())
	if err != nil {
		b.Fatal(err)
	}
	password := []byte("benchmark password is never a credential")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := hasher.Hash(password); err != nil {
			b.Fatal(err)
		}
	}
}
