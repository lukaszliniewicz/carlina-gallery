package identity

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadCredentialKeyringLoadsOrderedPreviousProtectedKeys(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	activePath := writeCredentialKeyTestFile(t, directory, "active.key", 0x41)
	firstPreviousPath := writeCredentialKeyTestFile(t, directory, "previous-one.key", 0x42)
	secondPreviousPath := writeCredentialKeyTestFile(t, directory, "previous-two.key", 0x43)
	manifestPath := writePreviousCredentialKeyManifest(t, directory, []map[string]string{
		{"key_id": "previous-2025", "file": firstPreviousPath},
		{"key_id": "previous-2024", "file": secondPreviousPath},
	})

	keyring, err := LoadCredentialKeyring(activePath, "active-2026", manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if keyring.ActiveKeyID() != "active-2026" {
		t.Fatalf("ActiveKeyID() = %q", keyring.ActiveKeyID())
	}
	if got := keyring.PreviousKeyIDs(); !slicesEqual(got, []string{"previous-2025", "previous-2024"}) {
		t.Fatalf("PreviousKeyIDs() = %q", got)
	}
	if !keyring.ContainsKey("active-2026") || !keyring.ContainsKey("previous-2025") || keyring.ContainsKey("missing") {
		t.Fatal("loaded keyring membership is incorrect")
	}
	previous, err := LoadCredentialCipher(firstPreviousPath, "previous-2025")
	if err != nil {
		t.Fatal(err)
	}
	purpose := "nextcloud:account-id:app_password"
	nonce, ciphertext, err := previous.Seal(purpose, []byte("old connector password"))
	if err != nil {
		t.Fatal(err)
	}
	rewrapped, err := keyring.RewrapAndVerify(purpose, "previous-2025", nonce, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if rewrapped.KeyID != "active-2026" {
		t.Fatalf("rewrapped key ID = %q", rewrapped.KeyID)
	}
}

func TestLoadCredentialKeyReferencesUsesValidatedManifestOrder(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	activePath := writeCredentialKeyTestFile(t, directory, "active.key", 0x41)
	firstPath := writeCredentialKeyTestFile(t, directory, "first.key", 0x42)
	secondPath := writeCredentialKeyTestFile(t, directory, "second.key", 0x43)
	manifestPath := writePreviousCredentialKeyManifest(t, directory, []map[string]string{
		{"key_id": "previous-2025", "file": firstPath},
		{"key_id": "previous-2024", "file": secondPath},
	})
	references, err := LoadCredentialKeyReferences(activePath, "active-2026", manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []CredentialKeyReference{{KeyID: "active-2026", File: activePath}, {KeyID: "previous-2025", File: firstPath}, {KeyID: "previous-2024", File: secondPath}}
	if len(references) != len(want) {
		t.Fatalf("LoadCredentialKeyReferences() = %#v", references)
	}
	for index := range want {
		if references[index] != want[index] {
			t.Fatalf("LoadCredentialKeyReferences()[%d] = %#v, want %#v", index, references[index], want[index])
		}
	}
}

func TestCredentialKeyringVerifyKeyReference(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	activePath := writeCredentialKeyTestFile(t, directory, "active.key", 0x31)
	active, err := LoadCredentialCipher(activePath, "credential-active")
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := NewCredentialKeyring(active)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := writeCredentialKeyTestFile(t, directory, "copy.key", 0x31)
	if err := keyring.VerifyKeyReference("credential-active", copyPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copyPath, bytes.Repeat([]byte{0x32}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := keyring.VerifyKeyReference("credential-active", copyPath); err == nil || strings.Contains(err.Error(), copyPath) {
		t.Fatalf("mismatched reference error = %v", err)
	}
}

func TestLoadCredentialKeyringAllowsActiveOnlyCompatibility(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	activePath := writeCredentialKeyTestFile(t, directory, "active.key", 0x41)
	keyring, err := LoadCredentialKeyring(activePath, "active-2026", "")
	if err != nil {
		t.Fatal(err)
	}
	if !keyring.ContainsKey("active-2026") || len(keyring.PreviousKeyIDs()) != 0 {
		t.Fatalf("active-only keyring has unexpected keys: %q", keyring.PreviousKeyIDs())
	}
}

func TestLoadCredentialKeyringRejectsEquivalentRawAndEncodedKeyMaterialWithoutDisclosure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		active      []byte
		previous    []byte
		manifestKey []map[string]string
	}{
		{
			name:     "active raw and previous standard base64",
			active:   bytes.Repeat([]byte{0x41}, 32),
			previous: []byte(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x41}, 32))),
			manifestKey: []map[string]string{
				{"key_id": "previous-2025", "file": "previous-one.key"},
			},
		},
		{
			name:     "previous raw and previous URL base64",
			active:   bytes.Repeat([]byte{0x41}, 32),
			previous: bytes.Repeat([]byte{0x42}, 32),
			manifestKey: []map[string]string{
				{"key_id": "previous-2025", "file": "previous-one.key"},
				{"key_id": "previous-2024", "file": "previous-two.key"},
			},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			directory := t.TempDir()
			activePath := writeCredentialKeyTestContents(t, directory, "active.key", testCase.active)
			previousOnePath := writeCredentialKeyTestContents(t, directory, "previous-one.key", testCase.previous)
			manifestEntries := make([]map[string]string, len(testCase.manifestKey))
			for index, entry := range testCase.manifestKey {
				manifestEntries[index] = map[string]string{
					"key_id": entry["key_id"],
					"file":   previousOnePath,
				}
			}
			if len(manifestEntries) == 2 {
				manifestEntries[1]["file"] = writeCredentialKeyTestContents(
					t, directory, "previous-two.key", []byte(base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0x42}, 32))),
				)
			}
			manifestPath := writePreviousCredentialKeyManifest(t, directory, manifestEntries)

			keyring, err := LoadCredentialKeyring(activePath, "active-2026", manifestPath)
			if err == nil || keyring != nil {
				t.Fatalf("LoadCredentialKeyring() = %#v, %v; want redacted duplicate-material rejection", keyring, err)
			}
			for _, forbidden := range []string{
				activePath, previousOnePath, manifestPath, "active-2026", "previous-2025", "previous-2024",
			} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("LoadCredentialKeyring() error disclosed protected data %q: %v", forbidden, err)
				}
			}
		})
	}
}

func TestLoadCredentialKeyringRejectsUnsafeOrInvalidManifest(t *testing.T) {
	directory := t.TempDir()
	activePath := writeCredentialKeyTestFile(t, directory, "active.key", 0x41)
	previousPath := writeCredentialKeyTestFile(t, directory, "previous.key", 0x42)

	entries := []map[string]string{{"key_id": "previous-2025", "file": previousPath}}
	moreEntries := make([]map[string]string, 0, maximumPreviousCredentialKeys+1)
	for index := range maximumPreviousCredentialKeys + 1 {
		moreEntries = append(moreEntries, map[string]string{
			"key_id": "previous-202" + string(rune('0'+index)),
			"file":   previousPath,
		})
	}
	tests := []struct {
		name     string
		document []byte
		wantErr  string
	}{
		{name: "unknown root field", document: []byte(`{"version":1,"keys":[],"extra":true}`), wantErr: "unknown field"},
		{name: "trailing object", document: []byte(`{"version":1,"keys":[]}{}`), wantErr: "one JSON object"},
		{name: "duplicate root field", document: []byte(`{"version":1,"version":1,"keys":[]}`), wantErr: "invalid"},
		{name: "unknown entry field", document: []byte(`{"version":1,"keys":[{"key_id":"previous-2025","file":"/tmp/key","extra":true}]}`), wantErr: "unknown field"},
		{name: "missing entry field", document: []byte(`{"version":1,"keys":[{"key_id":"previous-2025"}]}`), wantErr: "entry is invalid"},
		{name: "duplicate key identifier", document: marshalPreviousCredentialKeyManifest(t, append(entries, entries[0])), wantErr: "duplicate key IDs"},
		{name: "active key identifier", document: marshalPreviousCredentialKeyManifest(t, []map[string]string{{"key_id": "active-2026", "file": previousPath}}), wantErr: "must not retain"},
		{name: "invalid key identifier", document: marshalPreviousCredentialKeyManifest(t, []map[string]string{{"key_id": "Bad Key", "file": previousPath}}), wantErr: "invalid key ID"},
		{name: "too many keys", document: marshalPreviousCredentialKeyManifest(t, moreEntries), wantErr: "at most"},
		{name: "relative key reference", document: []byte(`{"version":1,"keys":[{"key_id":"previous-2025","file":"relative.key"}]}`), wantErr: "invalid protected file reference"},
		{name: "wrong version", document: []byte(`{"version":2,"keys":[]}`), wantErr: "version must be 1"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manifestPath := filepath.Join(directory, strings.ReplaceAll(test.name, " ", "-")+".json")
			if err := os.WriteFile(manifestPath, test.document, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadCredentialKeyring(activePath, "active-2026", manifestPath)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("LoadCredentialKeyring() error = %v, want %q", err, test.wantErr)
			}
			for _, forbidden := range []string{manifestPath, previousPath, string(test.document)} {
				if strings.Contains(err.Error(), forbidden) {
					t.Fatalf("manifest error disclosed protected material: %q", err)
				}
			}
		})
	}
}

func TestLoadCredentialKeyringRejectsUnsafePreviousKeyFileWithoutDisclosure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACLs are not represented by Unix mode bits")
	}
	directory := t.TempDir()
	activePath := writeCredentialKeyTestFile(t, directory, "active.key", 0x41)
	previousPath := filepath.Join(directory, "previous.key")
	if err := os.WriteFile(previousPath, bytes.Repeat([]byte{0x42}, 32), 0o640); err != nil {
		t.Fatal(err)
	}
	manifestPath := writePreviousCredentialKeyManifest(t, directory, []map[string]string{
		{"key_id": "previous-2025", "file": previousPath},
	})
	_, err := LoadCredentialKeyring(activePath, "active-2026", manifestPath)
	if err == nil || strings.Contains(err.Error(), previousPath) {
		t.Fatalf("LoadCredentialKeyring() error = %v, want redacted unsafe-file rejection", err)
	}
}

func TestLoadCredentialKeyringRequiresPrivateManifestFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACLs are not represented by Unix mode bits")
	}
	directory := t.TempDir()
	activePath := writeCredentialKeyTestFile(t, directory, "active.key", 0x41)
	previousPath := writeCredentialKeyTestFile(t, directory, "previous.key", 0x42)
	manifestPath := writePreviousCredentialKeyManifest(t, directory, []map[string]string{
		{"key_id": "previous-2025", "file": previousPath},
	})
	if err := os.Chmod(manifestPath, 0o640); err != nil {
		t.Fatal(err)
	}
	_, err := LoadCredentialKeyring(activePath, "active-2026", manifestPath)
	if err == nil || strings.Contains(err.Error(), manifestPath) {
		t.Fatalf("LoadCredentialKeyring() error = %v, want redacted private-manifest rejection", err)
	}
}

func writeCredentialKeyTestFile(t *testing.T, directory, name string, value byte) string {
	t.Helper()
	return writeCredentialKeyTestContents(t, directory, name, bytes.Repeat([]byte{value}, 32))
}

func writeCredentialKeyTestContents(t *testing.T, directory, name string, contents []byte) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writePreviousCredentialKeyManifest(t *testing.T, directory string, entries []map[string]string) string {
	t.Helper()
	path := filepath.Join(directory, "previous-keys.json")
	if err := os.WriteFile(path, marshalPreviousCredentialKeyManifest(t, entries), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func marshalPreviousCredentialKeyManifest(t *testing.T, entries []map[string]string) []byte {
	t.Helper()
	document, err := json.Marshal(struct {
		Version int                 `json:"version"`
		Keys    []map[string]string `json:"keys"`
	}{Version: 1, Keys: entries})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func slicesEqual(first, second []string) bool {
	if len(first) != len(second) {
		return false
	}
	for index := range first {
		if first[index] != second[index] {
			return false
		}
	}
	return true
}
