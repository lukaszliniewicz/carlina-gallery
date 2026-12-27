package setup

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"path"
	"strings"
	"unicode/utf8"
)

const (
	// ReleaseManifestFilename is a signed-bundle sidecar, not a payload-tree
	// member. Later tree inspection inventories payload files only and permits
	// this envelope file solely beside the payload tree.
	ReleaseManifestFilename = "release.manifest.json"
	// ReleaseManifestSignatureFilename is the detached signature sidecar for
	// ReleaseManifestFilename and is likewise outside the payload tree.
	ReleaseManifestSignatureFilename = "release.manifest.sig"
)

// ReleaseManifest describes the complete regular-file surface of an immutable
// release. Its detached signature is over its exact canonical JSON bytes.
// Signature material is intentionally not embedded in this document.
type ReleaseManifest struct {
	Version            int                `json:"version"`
	KeyID              string             `json:"key_id"`
	Revision           string             `json:"revision"`
	SchemaMin          uint32             `json:"schema_min"`
	SchemaMax          uint32             `json:"schema_max"`
	MediaStackIdentity string             `json:"media_stack_identity"`
	RuntimeContract    string             `json:"runtime_contract"`
	TreeSHA256         string             `json:"tree_sha256"`
	Files              []ReleaseFileEntry `json:"files"`
}

// ReleaseFileEntry permits only files with ordinary public executable or data
// modes. Symlinks, directories, devices, set-id bits, and writable group/world
// modes cannot be represented.
type ReleaseFileEntry struct {
	Path   string `json:"path"`
	Mode   uint32 `json:"mode"`
	Length int64  `json:"length"`
	SHA256 string `json:"sha256"`
}

// SealReleaseManifest calculates the deterministic static-tree digest after
// validating every immutable file entry. Signing remains explicit so callers
// cannot mistake construction for trust verification.
func SealReleaseManifest(manifest ReleaseManifest) (ReleaseManifest, error) {
	manifest.TreeSHA256 = ""
	if !validReleaseManifest(manifest, false) {
		return ReleaseManifest{}, ErrInvalidReleaseManifest
	}
	tree, err := releaseTreeDigest(manifest.Files)
	if err != nil {
		return ReleaseManifest{}, ErrInvalidReleaseManifest
	}
	manifest.TreeSHA256 = tree
	return manifest, nil
}

// MarshalReleaseManifest returns the unsigned exact bytes covered by a
// detached Ed25519 signature. It refuses a stale tree digest.
func MarshalReleaseManifest(manifest ReleaseManifest) ([]byte, error) {
	if !validReleaseManifest(manifest, true) {
		return nil, ErrInvalidReleaseManifest
	}
	tree, err := releaseTreeDigest(manifest.Files)
	if err != nil || manifest.TreeSHA256 != tree {
		return nil, ErrInvalidReleaseManifest
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, ErrInvalidReleaseManifest
	}
	return encoded, nil
}

// ReleaseManifestDigest returns the ordinary SHA-256 of the exact manifest
// bytes recorded by ReleaseState. It does not stand in for signature checking.
func ReleaseManifestDigest(manifest ReleaseManifest) (string, error) {
	encoded, err := MarshalReleaseManifest(manifest)
	if err != nil {
		return "", ErrInvalidReleaseManifest
	}
	return sha256Hex(encoded), nil
}

// ParseReleaseManifest accepts exactly one canonical unsigned manifest. A
// caller must still call VerifyReleaseManifest before using it for activation.
func ParseReleaseManifest(encoded []byte) (ReleaseManifest, error) {
	fields, err := decodeJSONObject(encoded)
	if err != nil || !exactFields(fields, "version", "key_id", "revision", "schema_min", "schema_max", "media_stack_identity", "runtime_contract", "tree_sha256", "files") {
		return ReleaseManifest{}, ErrInvalidReleaseManifest
	}
	manifest := ReleaseManifest{}
	if decodeValue(fields["version"], &manifest.Version) != nil ||
		decodeValue(fields["key_id"], &manifest.KeyID) != nil ||
		decodeValue(fields["revision"], &manifest.Revision) != nil ||
		decodeValue(fields["schema_min"], &manifest.SchemaMin) != nil ||
		decodeValue(fields["schema_max"], &manifest.SchemaMax) != nil ||
		decodeValue(fields["media_stack_identity"], &manifest.MediaStackIdentity) != nil ||
		decodeValue(fields["runtime_contract"], &manifest.RuntimeContract) != nil ||
		decodeValue(fields["tree_sha256"], &manifest.TreeSHA256) != nil {
		return ReleaseManifest{}, ErrInvalidReleaseManifest
	}
	files, valid := decodeReleaseFileEntries(fields["files"])
	if !valid {
		return ReleaseManifest{}, ErrInvalidReleaseManifest
	}
	manifest.Files = files
	canonical, marshalErr := MarshalReleaseManifest(manifest)
	if marshalErr != nil || !bytes.Equal(encoded, canonical) {
		return ReleaseManifest{}, ErrInvalidReleaseManifest
	}
	return manifest, nil
}

func decodeReleaseFileEntries(raw json.RawMessage) ([]ReleaseFileEntry, bool) {
	entries, err := decodeJSONArray(raw, 100000)
	if err != nil || len(entries) == 0 {
		return nil, false
	}
	result := make([]ReleaseFileEntry, 0, len(entries))
	for _, entryRaw := range entries {
		fields, decodeErr := decodeJSONObject(entryRaw)
		if decodeErr != nil || !exactFields(fields, "path", "mode", "length", "sha256") {
			return nil, false
		}
		entry := ReleaseFileEntry{}
		if decodeValue(fields["path"], &entry.Path) != nil || decodeValue(fields["mode"], &entry.Mode) != nil ||
			decodeValue(fields["length"], &entry.Length) != nil || decodeValue(fields["sha256"], &entry.SHA256) != nil {
			return nil, false
		}
		result = append(result, entry)
	}
	return result, true
}

// VerifyReleaseManifest verifies the named, detached Ed25519 signature using
// only the supplied closed key map. expectedKeyID is the immutable setup
// authority's pinned selection; a bundle cannot choose a different valid key.
// It never falls back to embedded keys or network key discovery.
func VerifyReleaseManifest(manifest ReleaseManifest, signature []byte, expectedKeyID string, trustKeys map[string]ed25519.PublicKey) error {
	encoded, err := MarshalReleaseManifest(manifest)
	if err != nil {
		return ErrInvalidReleaseManifest
	}
	if !validKeyID(expectedKeyID) || manifest.KeyID != expectedKeyID {
		return ErrUnexpectedReleaseTrustKey
	}
	publicKey, ok := trustKeys[manifest.KeyID]
	if !ok || len(publicKey) != ed25519.PublicKeySize {
		return ErrUnknownReleaseTrustKey
	}
	trusted := append(ed25519.PublicKey(nil), publicKey...)
	if len(signature) != ed25519.SignatureSize || !ed25519.Verify(trusted, encoded, signature) {
		return ErrInvalidReleaseSignature
	}
	return nil
}

func validReleaseManifest(manifest ReleaseManifest, requireTreeDigest bool) bool {
	if manifest.Version != ReleaseManifestVersion || !validKeyID(manifest.KeyID) || !validRevision(manifest.Revision) ||
		!validSchemaRange(manifest.SchemaMin, manifest.SchemaMax) || !validMediaStackIdentity(manifest.MediaStackIdentity) ||
		manifest.RuntimeContract != ReleaseRuntimeContractV5 ||
		len(manifest.Files) == 0 || len(manifest.Files) > 100000 || (requireTreeDigest && !validDigest(manifest.TreeSHA256)) {
		return false
	}
	for index, entry := range manifest.Files {
		if !validReleaseFileEntry(entry) || (index > 0 && manifest.Files[index-1].Path >= entry.Path) {
			return false
		}
	}
	return hasRequiredReleaseRuntimePayload(manifest.Files)
}

// hasRequiredReleaseRuntimePayload keeps the signed release manifest specific
// to the Carlina application rather than treating it as a generic archive.
// The exact tree verifier remains responsible for every additional payload.
func hasRequiredReleaseRuntimePayload(files []ReleaseFileEntry) bool {
	var galleryd, web, builder, vips, vipsHeader, libRawCapabilities bool
	for _, entry := range files {
		switch entry.Path {
		case "galleryd":
			galleryd = entry.Mode == 0o755 && entry.Length > 0
		case "web/index.html":
			web = entry.Mode == 0o644 && entry.Length > 0
		// The privileged media-stack runner executes only this signed source
		// packet.  Every script/helper which can influence its options or
		// native output is therefore an exact non-empty manifest member.
		case "scripts/build-media-stack.sh":
			builder = entry.Mode == 0o755 && entry.Length > 0
		case "scripts/carlina-vips":
			vips = entry.Mode == 0o755 && entry.Length > 0
		case "scripts/carlina-vipsheader":
			vipsHeader = entry.Mode == 0o755 && entry.Length > 0
		case "scripts/libraw-capabilities.cpp":
			libRawCapabilities = entry.Mode == 0o644 && entry.Length > 0
		}
	}
	return galleryd && web && builder && vips && vipsHeader && libRawCapabilities
}

// releaseTreeDigest is a direct SHA-256 over the canonical file inventory. It
// is the manifest's static-tree root, whereas the installation, release-state,
// and local-root document digests use distinct domains for authority binding.
func releaseTreeDigest(files []ReleaseFileEntry) (string, error) {
	encoded, err := json.Marshal(files)
	if err != nil {
		return "", err
	}
	return sha256Hex(encoded), nil
}

func validReleaseFileEntry(entry ReleaseFileEntry) bool {
	return validReleasePath(entry.Path) && (entry.Mode == 0o644 || entry.Mode == 0o755) &&
		entry.Length >= 0 && entry.Length <= 1<<50 && validDigest(entry.SHA256)
}

func validReleasePath(value string) bool {
	if value == ReleaseManifestFilename || value == ReleaseManifestSignatureFilename {
		return false
	}
	if value == "" || len(value) > 1024 || !utf8.ValidString(value) || strings.ContainsAny(value, "\x00\\") || path.IsAbs(value) || path.Clean(value) != value || value == "." {
		return false
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	return true
}
