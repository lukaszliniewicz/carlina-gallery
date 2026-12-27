package identity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

type previousCredentialKeyReference struct {
	keyID string
	file  string
}

// CredentialKeyReference is a host-local protected-file reference used by the
// setup backup boundary. It is never an API projection or log value.
type CredentialKeyReference struct {
	KeyID string
	File  string
}

// LoadCredentialKeyReferences validates the complete keyring and returns its
// active-plus-previous protected file references in stable manifest order.
// Callers must keep the returned paths within a root-only control plane.
func LoadCredentialKeyReferences(activeFile, activeID, previousManifestFile string) ([]CredentialKeyReference, error) {
	if _, err := LoadCredentialKeyring(activeFile, activeID, previousManifestFile); err != nil {
		return nil, err
	}
	result := []CredentialKeyReference{{KeyID: activeID, File: activeFile}}
	if strings.TrimSpace(previousManifestFile) == "" {
		return result, nil
	}
	document, err := readProtectedCredentialReference(previousManifestFile, maximumPreviousKeyManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("previous credential key manifest cannot be loaded: %w", err)
	}
	defer wipeSecretBytes(document)
	entries, err := decodePreviousCredentialKeyManifest(document, activeID)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		result = append(result, CredentialKeyReference{KeyID: entry.keyID, File: entry.file})
	}
	return result, nil
}

// LoadCredentialKeyring loads the compatibility active key and the bounded
// protected previous-key manifest. An empty previousManifestFile deliberately
// preserves active-only installations. Key paths and bytes never leave this
// host-local boundary through an error or returned projection.
func LoadCredentialKeyring(activeFile, activeID, previousManifestFile string) (*CredentialKeyring, error) {
	active, err := LoadCredentialCipher(activeFile, activeID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(previousManifestFile) == "" {
		return NewCredentialKeyring(active)
	}

	document, err := readProtectedCredentialReference(previousManifestFile, maximumPreviousKeyManifestBytes)
	if err != nil {
		return nil, fmt.Errorf("previous credential key manifest cannot be loaded: %w", err)
	}
	defer wipeSecretBytes(document)
	entries, err := decodePreviousCredentialKeyManifest(document, active.KeyID())
	if err != nil {
		return nil, err
	}

	previous := make([]*CredentialCipher, 0, len(entries))
	for _, entry := range entries {
		cipher, loadErr := LoadCredentialCipher(entry.file, entry.keyID)
		if loadErr != nil {
			return nil, fmt.Errorf("previous credential key cannot be loaded: %w", loadErr)
		}
		previous = append(previous, cipher)
	}
	keyring, err := NewCredentialKeyring(active, previous...)
	if err != nil {
		return nil, fmt.Errorf("credential keyring cannot be initialized: %w", err)
	}
	return keyring, nil
}

func decodePreviousCredentialKeyManifest(document []byte, activeKeyID string) ([]previousCredentialKeyReference, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("previous credential key manifest must contain one JSON object")
	}

	seenFields := map[string]bool{}
	version, versionSet := 0, false
	entries := []previousCredentialKeyReference(nil)
	entriesSet := false
	for decoder.More() {
		token, tokenErr := decoder.Token()
		field, valid := token.(string)
		if tokenErr != nil || !valid || seenFields[field] {
			return nil, fmt.Errorf("previous credential key manifest is invalid")
		}
		seenFields[field] = true
		switch field {
		case "version":
			if err := decoder.Decode(&version); err != nil {
				return nil, fmt.Errorf("previous credential key manifest version is invalid")
			}
			versionSet = true
		case "keys":
			parsed, parseErr := decodePreviousCredentialKeyEntries(decoder)
			if parseErr != nil {
				return nil, parseErr
			}
			entries = parsed
			entriesSet = true
		default:
			return nil, fmt.Errorf("previous credential key manifest contains an unknown field")
		}
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return nil, fmt.Errorf("previous credential key manifest is invalid")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("previous credential key manifest must contain one JSON object")
	}
	if !versionSet || !entriesSet || version != 1 {
		return nil, fmt.Errorf("previous credential key manifest version must be 1")
	}
	if len(entries) > maximumPreviousKeyManifestEntries {
		return nil, fmt.Errorf("previous credential key manifest supports at most %d keys", maximumPreviousKeyManifestEntries)
	}

	seenIDs := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if !keyIDPattern.MatchString(entry.keyID) {
			return nil, fmt.Errorf("previous credential key manifest contains an invalid key ID")
		}
		if entry.keyID == activeKeyID {
			return nil, fmt.Errorf("previous credential key manifest must not retain the active key")
		}
		if _, exists := seenIDs[entry.keyID]; exists {
			return nil, fmt.Errorf("previous credential key manifest contains duplicate key IDs")
		}
		seenIDs[entry.keyID] = struct{}{}
		if !validPreviousCredentialKeyFileReference(entry.file) {
			return nil, fmt.Errorf("previous credential key manifest contains an invalid protected file reference")
		}
	}
	return entries, nil
}

func decodePreviousCredentialKeyEntries(decoder *json.Decoder) ([]previousCredentialKeyReference, error) {
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, fmt.Errorf("previous credential key manifest keys must be an array")
	}
	entries := make([]previousCredentialKeyReference, 0, maximumPreviousKeyManifestEntries)
	for decoder.More() {
		if len(entries) == maximumPreviousKeyManifestEntries {
			return nil, fmt.Errorf("previous credential key manifest supports at most %d keys", maximumPreviousKeyManifestEntries)
		}
		entry, entryErr := decodePreviousCredentialKeyEntry(decoder)
		if entryErr != nil {
			return nil, entryErr
		}
		entries = append(entries, entry)
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim(']') {
		return nil, fmt.Errorf("previous credential key manifest keys are invalid")
	}
	return entries, nil
}

func decodePreviousCredentialKeyEntry(decoder *json.Decoder) (previousCredentialKeyReference, error) {
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return previousCredentialKeyReference{}, fmt.Errorf("previous credential key manifest entry is invalid")
	}
	entry := previousCredentialKeyReference{}
	seenFields := map[string]bool{}
	for decoder.More() {
		token, tokenErr := decoder.Token()
		field, valid := token.(string)
		if tokenErr != nil || !valid || seenFields[field] {
			return previousCredentialKeyReference{}, fmt.Errorf("previous credential key manifest entry is invalid")
		}
		seenFields[field] = true
		switch field {
		case "key_id":
			if err := decoder.Decode(&entry.keyID); err != nil {
				return previousCredentialKeyReference{}, fmt.Errorf("previous credential key manifest entry is invalid")
			}
		case "file":
			if err := decoder.Decode(&entry.file); err != nil {
				return previousCredentialKeyReference{}, fmt.Errorf("previous credential key manifest entry is invalid")
			}
		default:
			return previousCredentialKeyReference{}, fmt.Errorf("previous credential key manifest entry contains an unknown field")
		}
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') || !seenFields["key_id"] || !seenFields["file"] || len(seenFields) != 2 {
		return previousCredentialKeyReference{}, fmt.Errorf("previous credential key manifest entry is invalid")
	}
	return entry, nil
}

func validPreviousCredentialKeyFileReference(reference string) bool {
	return reference != "" && strings.TrimSpace(reference) == reference &&
		filepath.IsAbs(reference) && filepath.Clean(reference) == reference
}
