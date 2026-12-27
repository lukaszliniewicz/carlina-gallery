package setup

import (
	"bytes"
	"encoding/json"
)

const localRootManifestDigestDomain = "carlina.gallery.setup.local-roots.v1\x00"

// LocalRootManifestDocument is the revisioned operator authority for
// local_readonly roots. HostPath never becomes a browser/API projection; the
// source runtime receives only this controlled input after setup inspection.
type LocalRootManifestDocument struct {
	Version    int              `json:"version"`
	Generation uint64           `json:"generation"`
	Digest     string           `json:"digest"`
	Roots      []LocalRootEntry `json:"roots"`
}

type LocalRootEntry struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	HostPath string `json:"host_path"`
}

type unsignedLocalRootManifestDocument struct {
	Version    int              `json:"version"`
	Generation uint64           `json:"generation"`
	Roots      []LocalRootEntry `json:"roots"`
}

func (document LocalRootManifestDocument) unsigned() unsignedLocalRootManifestDocument {
	return unsignedLocalRootManifestDocument{
		Version: document.Version, Generation: document.Generation,
		Roots: append([]LocalRootEntry(nil), document.Roots...),
	}
}

// SealLocalRootManifestDocument validates and attaches a domain-separated
// digest. It does not inspect paths or replace an on-disk manifest.
func SealLocalRootManifestDocument(document LocalRootManifestDocument) (LocalRootManifestDocument, error) {
	document.Digest = ""
	if !validLocalRootManifestDocument(document, false) {
		return LocalRootManifestDocument{}, ErrInvalidLocalRootManifest
	}
	digest, err := canonicalDigest(localRootManifestDigestDomain, document.unsigned())
	if err != nil {
		return LocalRootManifestDocument{}, ErrInvalidLocalRootManifest
	}
	document.Digest = digest
	return document, nil
}

// MarshalLocalRootManifestDocument returns the only persistent encoding of
// local source authority and refuses a stale or missing digest.
func MarshalLocalRootManifestDocument(document LocalRootManifestDocument) ([]byte, error) {
	if !validLocalRootManifestDocument(document, true) {
		return nil, ErrInvalidLocalRootManifest
	}
	digest, err := canonicalDigest(localRootManifestDigestDomain, document.unsigned())
	if err != nil || document.Digest != digest {
		return nil, ErrInvalidLocalRootManifest
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, ErrInvalidLocalRootManifest
	}
	return encoded, nil
}

// ParseLocalRootManifestDocument accepts only a complete, exact canonical
// manifest. It performs lexical checks only; symlink, mount, and managed-root
// overlap checks remain the responsibility of the setup inspector.
func ParseLocalRootManifestDocument(encoded []byte) (LocalRootManifestDocument, error) {
	fields, err := decodeJSONObject(encoded)
	if err != nil || !exactFields(fields, "version", "generation", "digest", "roots") {
		return LocalRootManifestDocument{}, ErrInvalidLocalRootManifest
	}
	var document LocalRootManifestDocument
	if decodeValue(fields["version"], &document.Version) != nil ||
		decodeValue(fields["generation"], &document.Generation) != nil ||
		decodeValue(fields["digest"], &document.Digest) != nil {
		return LocalRootManifestDocument{}, ErrInvalidLocalRootManifest
	}
	roots, valid := decodeLocalRootEntries(fields["roots"])
	if !valid {
		return LocalRootManifestDocument{}, ErrInvalidLocalRootManifest
	}
	document.Roots = roots
	if !validLocalRootManifestDocument(document, true) {
		return LocalRootManifestDocument{}, ErrInvalidLocalRootManifest
	}
	canonical, err := MarshalLocalRootManifestDocument(document)
	if err != nil || !bytes.Equal(encoded, canonical) {
		return LocalRootManifestDocument{}, ErrInvalidLocalRootManifest
	}
	return document, nil
}

func decodeLocalRootEntries(raw json.RawMessage) ([]LocalRootEntry, bool) {
	entries, err := decodeJSONArray(raw, 128)
	if err != nil {
		return nil, false
	}
	result := make([]LocalRootEntry, 0, len(entries))
	for _, entryRaw := range entries {
		fields, decodeErr := decodeJSONObject(entryRaw)
		if decodeErr != nil || !exactFields(fields, "id", "label", "host_path") {
			return nil, false
		}
		entry := LocalRootEntry{}
		if decodeValue(fields["id"], &entry.ID) != nil || decodeValue(fields["label"], &entry.Label) != nil || decodeValue(fields["host_path"], &entry.HostPath) != nil {
			return nil, false
		}
		result = append(result, entry)
	}
	return result, true
}

func validLocalRootManifestDocument(document LocalRootManifestDocument, requireDigest bool) bool {
	if document.Version != LocalRootManifestDocumentVersion || (requireDigest && !validDigest(document.Digest)) || document.Roots == nil || len(document.Roots) > 128 {
		return false
	}
	if document.Generation == 0 && len(document.Roots) != 0 {
		return false
	}
	for index, root := range document.Roots {
		if !validLocalRootID(root.ID) || !validLabel(root.Label) || !validAbsoluteLinuxPath(root.HostPath) {
			return false
		}
		if index > 0 && document.Roots[index-1].ID >= root.ID {
			return false
		}
	}
	for first := range document.Roots {
		for second := first + 1; second < len(document.Roots); second++ {
			if lexicalContains(document.Roots[first].HostPath, document.Roots[second].HostPath) || lexicalContains(document.Roots[second].HostPath, document.Roots[first].HostPath) {
				return false
			}
		}
	}
	return true
}

// ValidateLocalRootManifestSuccessor proves that two sealed operator documents
// are adjacent revisions. The later protected-write/CAS adapter owns I/O and
// uses this check to ensure an idempotent apply retains, rather than rewrites,
// an unchanged manifest.
func ValidateLocalRootManifestSuccessor(previous, next LocalRootManifestDocument) error {
	if !sealedLocalRootManifestDocument(previous) || !sealedLocalRootManifestDocument(next) ||
		previous.Generation == ^uint64(0) || next.Generation != previous.Generation+1 || localRootEntriesEqual(previous.Roots, next.Roots) {
		return ErrInvalidLocalRootManifestSuccessor
	}
	return nil
}

func sealedLocalRootManifestDocument(document LocalRootManifestDocument) bool {
	_, err := MarshalLocalRootManifestDocument(document)
	return err == nil
}

func localRootEntriesEqual(first, second []LocalRootEntry) bool {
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
