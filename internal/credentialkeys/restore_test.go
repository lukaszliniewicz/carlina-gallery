package credentialkeys

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const testRestoreJobID = "018f0c6e-6e55-7c68-91cc-9f50c5f09ba9"

func TestRestoreProofDocumentsAreCanonicalClosedAndPurposeBound(t *testing.T) {
	t.Parallel()
	claims := testRestoreProof(t)
	purpose, plaintext, err := canonicalRestoreProof(claims)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(plaintext)
	if want := "credential-key:restore-proof:" + testInstallationID + ":generation:2:active:authority-active"; purpose != want {
		t.Fatalf("restore proof purpose = %q, want %q", purpose, want)
	}
	decoded, err := decodeRestoreProof(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if decoded != claims {
		t.Fatalf("decodeRestoreProof() = %+v, want %+v", decoded, claims)
	}

	nonce := make([]byte, 12)
	ciphertext := make([]byte, 17)
	outer, err := canonicalRestoreOuterProof(restoreOuterProof{Generation: claims.Generation, Nonce: nonce, Ciphertext: ciphertext})
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(outer)
	decodedOuter, err := decodeRestoreOuterProof(outer)
	if err != nil {
		t.Fatal(err)
	}
	defer decodedOuter.Wipe()
	if decodedOuter.Generation != claims.Generation || string(decodedOuter.Nonce) != string(nonce) || string(decodedOuter.Ciphertext) != string(ciphertext) {
		t.Fatalf("decodeRestoreOuterProof() = %+v", decodedOuter)
	}
}

func TestRestoreProofStrictDecodersRejectTamperAndNonCanonicalDocuments(t *testing.T) {
	t.Parallel()
	claims := testRestoreProof(t)
	_, plaintext, err := canonicalRestoreProof(claims)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(plaintext)
	for _, document := range [][]byte{
		append(append([]byte(nil), plaintext[:len(plaintext)-1]...), []byte(`,"unknown":1}`)...),
		[]byte(`{"schema_version":1,"schema_version":1}`),
		append(append([]byte(nil), plaintext...), ' '),
		[]byte(`{"generation":2}`),
	} {
		if _, err := decodeRestoreProof(document); !errors.Is(err, ErrRestoreProofInvalid) {
			t.Fatalf("decodeRestoreProof(%s) = %v, want ErrRestoreProofInvalid", document, err)
		}
	}

	outer, err := canonicalRestoreOuterProof(restoreOuterProof{Generation: 2, Nonce: make([]byte, 12), Ciphertext: make([]byte, 17)})
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(outer)
	for _, document := range [][]byte{
		[]byte(`{"schema_version":1,"generation":2,"nonce":"AAAAAAAAAAAAAAAA","ciphertext":"AAAAAAAAAAAAAAAAAAAAAAA=","extra":true}`),
		[]byte(`{"schema_version":1,"generation":2,"nonce":"AAAAAAAAAAAAAAAA","ciphertext":"AAAAAAAAAAAAAAAAAAAAAAA="}x`),
		append(append([]byte(nil), outer...), '\n'),
	} {
		if _, err := decodeRestoreOuterProof(document); !errors.Is(err, ErrRestoreProofInvalid) {
			t.Fatalf("decodeRestoreOuterProof(%s) = %v, want ErrRestoreProofInvalid", document, err)
		}
	}
}

func TestRestoreRewrapResultIsStrictButCanonicalizedAfterJSONBFormatting(t *testing.T) {
	t.Parallel()
	generation, canonical, err := decodeRestoreRewrapResult([]byte(`{"schema_version": 1, "target_key_generation": 2}`))
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(canonical)
	if generation != 2 || string(canonical) != `{"schema_version":1,"target_key_generation":2}` {
		t.Fatalf("decodeRestoreRewrapResult() = (%d, %s)", generation, canonical)
	}
	for _, document := range [][]byte{
		[]byte(`{"schema_version":1,"target_key_generation":2,"unknown":true}`),
		[]byte(`{"schema_version":1,"target_key_generation":2} trailing`),
		[]byte(`{"schema_version":1,"target_key_generation":1}`),
	} {
		if _, _, err := decodeRestoreRewrapResult(document); !errors.Is(err, ErrRestoreRewrapInvalid) && !errors.Is(err, ErrRestoreProofInvalid) {
			t.Fatalf("decodeRestoreRewrapResult(%s) = %v, want strict rejection", document, err)
		}
	}
}

func TestRestoreProofOpenRejectsTamperAndWrongAuthorityWithoutDisclosure(t *testing.T) {
	t.Parallel()
	keyring := testActiveOnlyRestoreKeyring(t)
	service := &Service{keyring: keyring}
	claims := testRestoreProof(t)
	purpose, plaintext, err := canonicalRestoreProof(claims)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(plaintext)
	envelope, err := keyring.Seal(purpose, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	defer envelope.Wipe()
	document, err := canonicalRestoreOuterProof(restoreOuterProof{Generation: 2, Nonce: envelope.Nonce, Ciphertext: envelope.Ciphertext})
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(document)
	authority := authority{installationID: testInstallationID, generation: 2, activeKeyID: "authority-active"}
	if _, err := service.openRestoreProof(authority, document); err != nil {
		t.Fatalf("openRestoreProof() = %v", err)
	}
	tampered := append([]byte(nil), document...)
	tampered[len(tampered)-2] ^= 1
	if _, err := service.openRestoreProof(authority, tampered); !errors.Is(err, ErrRestoreProofInvalid) {
		t.Fatalf("openRestoreProof(tampered) = %v, want ErrRestoreProofInvalid", err)
	}
	wrongAuthority := authority
	wrongAuthority.generation++
	if _, err := service.openRestoreProof(wrongAuthority, document); !errors.Is(err, ErrRestoreProofInvalid) {
		t.Fatalf("openRestoreProof(wrong authority) = %v, want ErrRestoreProofInvalid", err)
	}
	for _, err := range []error{ErrActiveOnlyKeyring, ErrRestoreProofInvalid, ErrRestoreProofWrite,
		ErrRestoreVerificationFailed, ErrRestoreRewrapInvalid, ErrRestoreSourceRemaining,
		ErrRestoreDatabaseMatchesLive, ErrRetirementRecorded} {
		for _, forbidden := range []string{"authority-active", testRestoreJobID, "/protected/", "nonce", "ciphertext", "restored_catalog"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("restore error disclosed %q: %v", forbidden, err)
			}
		}
	}
}

func TestRestoreInputAndActiveOnlyGuards(t *testing.T) {
	t.Parallel()
	if !validRestoreProofPath(filepath.Join(t.TempDir(), "restore-proof.json")) {
		t.Fatal("valid absolute proof path was rejected")
	}
	for _, path := range []string{"", "relative-proof", " /proof", "/proof/../proof", strings.Repeat("a", maximumRestoreProofPathBytes+1)} {
		if validRestoreProofPath(path) {
			t.Fatalf("invalid proof path %q was accepted", path)
		}
	}
	active, err := identity.NewCredentialCipher("authority-active", restoreTestKeyBytes("authority-active"))
	if err != nil {
		t.Fatal(err)
	}
	previous, err := identity.NewCredentialCipher("authority-previous", restoreTestKeyBytes("authority-previous"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(active, previous)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&Service{keyring: keyring}).requireActiveOnly(); !errors.Is(err, ErrActiveOnlyKeyring) {
		t.Fatalf("requireActiveOnly(previous key) = %v, want ErrActiveOnlyKeyring", err)
	}
}

func TestRestorePublicProjectionsRemainRedacted(t *testing.T) {
	t.Parallel()
	document, err := json.Marshal(struct {
		Verification RestoreVerification `json:"verification"`
		Retirement   Retirement          `json:"retirement"`
	}{
		Verification: RestoreVerification{Generation: 2, VerifiedEnvelopeCount: 5},
		Retirement:   Retirement{Generation: 2, Replayed: false},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"key_id", "job", "proof", "path", "digest", "database", "nonce", "ciphertext"} {
		if strings.Contains(string(document), forbidden) {
			t.Fatalf("restore projection disclosed %q: %s", forbidden, document)
		}
	}
}

func testRestoreProof(t *testing.T) restoreProof {
	t.Helper()
	result, err := rewrapCompletionResult(2)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(result)
	digest := sha256.Sum256(result)
	return restoreProof{
		InstallationID:         testInstallationID,
		Generation:             2,
		ActiveKeyID:            "authority-active",
		SourceKeyID:            "authority-previous",
		SuccessfulRewrapJobID:  testRestoreJobID,
		RewrapResultDigest:     fmt.Sprintf("%x", digest),
		RewrapResultGeneration: 2,
		RestoredDatabaseName:   "restored_catalog",
		VerifiedEnvelopeCount:  5,
	}
}

func testActiveOnlyRestoreKeyring(t *testing.T) *identity.CredentialKeyring {
	t.Helper()
	active, err := identity.NewCredentialCipher("authority-active", restoreTestKeyBytes("authority-active"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(active)
	if err != nil {
		t.Fatal(err)
	}
	return keyring
}

func restoreTestKeyBytes(keyID string) []byte {
	digest := sha256.Sum256([]byte(keyID))
	return append([]byte(nil), digest[:]...)
}
