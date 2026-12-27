// Package runtimeconfig owns the path-free, database-authoritative embedding
// runtime configuration. It is deliberately internal: it is not an API DTO
// package and it never exposes credential material or legacy-file facts.
package runtimeconfig

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	// DocumentDomain names this closed provider-runtime document independently
	// of the enclosing settings-revision schema.
	DocumentDomain = "carlina.embedding-runtime.v1"
	SchemaVersion  = 1

	runtimeManifestGeneration int64 = 1

	httpBearerPurpose = "embedding.api_key"
	httpBearerKind    = "api_key"
	vertexPurpose     = "embedding.runtime.vertex"
	vertexKind        = "service_account"
)

var runtimeUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Document is the sole persisted semantic shape for a provider runtime. It
// intentionally has no source generation, manifest/file reference, secret
// value, encrypted envelope fact, key ID, or credential-derived digest.
type Document struct {
	Domain        string     `json:"domain"`
	SchemaVersion int        `json:"schema_version"`
	Providers     []Provider `json:"providers"`
}

// Provider retains every safe runtime ProviderConfig field while replacing the
// legacy credential-file reference with an opaque database secret-slot ID.
type Provider struct {
	Key              string              `json:"key"`
	Kind             search.ProviderKind `json:"kind"`
	DisplayName      string              `json:"display_name"`
	Endpoint         string              `json:"endpoint,omitempty"`
	Location         string              `json:"location,omitempty"`
	RequestTimeout   string              `json:"request_timeout"`
	MaxImageBytes    int64               `json:"max_image_bytes"`
	CredentialSlotID string              `json:"credential_slot_id"`
	Spaces           []Space             `json:"spaces"`
}

// Space retains every safe runtime SpaceConfig semantic field.
type Space struct {
	Key                    string          `json:"key"`
	Version                int             `json:"version"`
	DisplayName            string          `json:"display_name"`
	ModelID                string          `json:"model_id"`
	ModelRevision          string          `json:"model_revision"`
	Dimension              int             `json:"dimension"`
	NativeDimension        int             `json:"native_dimension"`
	AdapterContract        string          `json:"adapter_contract"`
	Preprocessing          json.RawMessage `json:"preprocessing"`
	InputRecipeKey         string          `json:"input_recipe_key"`
	InputFormatKey         string          `json:"input_format_key"`
	QueryInstruction       string          `json:"query_instruction,omitempty"`
	DocumentInstruction    string          `json:"document_instruction,omitempty"`
	AttestationText        string          `json:"attestation_text,omitempty"`
	AttestationSHA256      string          `json:"attestation_sha256,omitempty"`
	AttestationImageSHA256 string          `json:"attestation_image_sha256,omitempty"`
}

func (document Document) String() string {
	return fmt.Sprintf("runtimeconfig.Document{Domain:%q SchemaVersion:%d Providers:%d}",
		document.Domain, document.SchemaVersion, len(document.Providers))
}

func (document Document) GoString() string { return document.String() }

// CanonicalizeDocument normalizes array order before applying settings'
// bounded canonical JSON serializer. Callers store only its returned private
// canonical document, never an arbitrary JSON payload.
func CanonicalizeDocument(document Document) (settings.CanonicalDocument, error) {
	normalized, err := normalizeDocument(document)
	if err != nil {
		return settings.CanonicalDocument{}, err
	}
	canonical, err := settings.CanonicalizeTypedDocument(normalized)
	if err != nil {
		return settings.CanonicalDocument{}, fmt.Errorf("%w: canonical runtime document", ErrInvalidDocument)
	}
	return canonical, nil
}

// DecodeDocument accepts exactly one settings-bounded JSON object, rejects
// unknown fields at every typed level, and requires the stored representation
// already be this package's canonical typed form.
func DecodeDocument(encoded []byte) (Document, error) {
	canonical, err := settings.CanonicalizeDocumentJSON(encoded)
	if err != nil {
		return Document{}, fmt.Errorf("%w: bounded runtime document", ErrInvalidDocument)
	}
	decoder := json.NewDecoder(bytes.NewReader(canonical.JSON()))
	decoder.DisallowUnknownFields()
	var document Document
	if err := decoder.Decode(&document); err != nil {
		return Document{}, fmt.Errorf("%w: typed runtime document", ErrInvalidDocument)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Document{}, fmt.Errorf("%w: runtime document trailing data", ErrInvalidDocument)
	}
	normalized, err := normalizeDocument(document)
	if err != nil {
		return Document{}, err
	}
	typedCanonical, err := settings.CanonicalizeTypedDocument(normalized)
	if err != nil || !bytes.Equal(typedCanonical.JSON(), canonical.JSON()) {
		return Document{}, fmt.Errorf("%w: noncanonical runtime document", ErrInvalidDocument)
	}
	return normalized, nil
}

func normalizeDocument(document Document) (Document, error) {
	if document.Domain != DocumentDomain || document.SchemaVersion != SchemaVersion ||
		len(document.Providers) < 1 || len(document.Providers) > 32 {
		return Document{}, ErrInvalidDocument
	}
	normalized := Document{
		Domain:        document.Domain,
		SchemaVersion: document.SchemaVersion,
		Providers:     make([]Provider, len(document.Providers)),
	}
	providerKeys := make(map[string]struct{}, len(document.Providers))
	slotIDs := make(map[string]struct{}, len(document.Providers))
	for index, provider := range document.Providers {
		if provider.Key == "" || !runtimeUUIDPattern.MatchString(provider.CredentialSlotID) ||
			len(provider.Spaces) < 1 || len(provider.Spaces) > 32 {
			return Document{}, ErrInvalidDocument
		}
		timeout, err := time.ParseDuration(provider.RequestTimeout)
		if err != nil || timeout < time.Second || timeout > 5*time.Minute {
			return Document{}, ErrInvalidDocument
		}
		if _, duplicate := providerKeys[provider.Key]; duplicate {
			return Document{}, ErrInvalidDocument
		}
		if _, duplicate := slotIDs[provider.CredentialSlotID]; duplicate {
			return Document{}, ErrInvalidDocument
		}
		providerKeys[provider.Key] = struct{}{}
		slotIDs[provider.CredentialSlotID] = struct{}{}
		normalizedProvider := Provider{
			Key: provider.Key, Kind: provider.Kind, DisplayName: provider.DisplayName,
			Endpoint: provider.Endpoint, Location: provider.Location,
			RequestTimeout: timeout.String(), MaxImageBytes: provider.MaxImageBytes,
			CredentialSlotID: provider.CredentialSlotID,
			Spaces:           make([]Space, len(provider.Spaces)),
		}
		spaceKeys := make(map[string]struct{}, len(provider.Spaces))
		for spaceIndex, space := range provider.Spaces {
			identity := space.Key + "\x00" + fmt.Sprint(space.Version)
			if space.Key == "" || space.Version < 1 || len(space.Preprocessing) == 0 {
				return Document{}, ErrInvalidDocument
			}
			if _, duplicate := spaceKeys[identity]; duplicate {
				return Document{}, ErrInvalidDocument
			}
			spaceKeys[identity] = struct{}{}
			normalizedProvider.Spaces[spaceIndex] = Space{
				Key: space.Key, Version: space.Version, DisplayName: space.DisplayName,
				ModelID: space.ModelID, ModelRevision: space.ModelRevision, Dimension: space.Dimension,
				NativeDimension: space.NativeDimension, AdapterContract: space.AdapterContract,
				Preprocessing:  append(json.RawMessage(nil), space.Preprocessing...),
				InputRecipeKey: space.InputRecipeKey, InputFormatKey: space.InputFormatKey,
				QueryInstruction: space.QueryInstruction, DocumentInstruction: space.DocumentInstruction,
				AttestationText: space.AttestationText, AttestationSHA256: space.AttestationSHA256,
				AttestationImageSHA256: space.AttestationImageSHA256,
			}
		}
		sort.Slice(normalizedProvider.Spaces, func(left, right int) bool {
			if normalizedProvider.Spaces[left].Key != normalizedProvider.Spaces[right].Key {
				return normalizedProvider.Spaces[left].Key < normalizedProvider.Spaces[right].Key
			}
			return normalizedProvider.Spaces[left].Version < normalizedProvider.Spaces[right].Version
		})
		normalized.Providers[index] = normalizedProvider
	}
	sort.Slice(normalized.Providers, func(left, right int) bool {
		return normalized.Providers[left].Key < normalized.Providers[right].Key
	})
	// Provider/space semantics must stay aligned with adapter construction. This
	// performs only normalization and bounded validation; it opens no files,
	// constructs no credentials, and makes no network requests.
	manifest, err := providers.NormalizeRuntimeManifest(normalized.manifest())
	if err != nil {
		return Document{}, ErrInvalidDocument
	}
	slots := make(map[string]string, len(normalized.Providers))
	for _, provider := range normalized.Providers {
		slots[provider.Key] = provider.CredentialSlotID
	}
	return documentFromNormalizedRuntimeManifest(manifest, slots)
}

func documentFromManifest(manifest providers.Manifest, slots map[string]string) (Document, error) {
	normalized, err := providers.NormalizeRuntimeManifest(manifest)
	if err != nil {
		return Document{}, ErrInvalidDocument
	}
	return documentFromNormalizedRuntimeManifest(normalized, slots)
}

func documentFromNormalizedRuntimeManifest(manifest providers.Manifest, slots map[string]string) (Document, error) {
	document := Document{Domain: DocumentDomain, SchemaVersion: SchemaVersion, Providers: make([]Provider, 0, len(manifest.Providers))}
	for _, configured := range manifest.Providers {
		slotID := slots[configured.Key]
		if !runtimeUUIDPattern.MatchString(slotID) {
			return Document{}, ErrInvalidDocument
		}
		provider := Provider{
			Key: configured.Key, Kind: configured.Kind, DisplayName: configured.DisplayName,
			Endpoint: configured.Endpoint, Location: configured.Location,
			RequestTimeout: configured.RequestTimeout, MaxImageBytes: configured.MaxImageBytes,
			CredentialSlotID: slotID, Spaces: make([]Space, 0, len(configured.Spaces)),
		}
		for _, configuredSpace := range configured.Spaces {
			provider.Spaces = append(provider.Spaces, Space{
				Key: configuredSpace.Key, Version: configuredSpace.Version, DisplayName: configuredSpace.DisplayName,
				ModelID: configuredSpace.ModelID, ModelRevision: configuredSpace.ModelRevision,
				Dimension: configuredSpace.Dimension, NativeDimension: configuredSpace.NativeDimension,
				AdapterContract: configuredSpace.AdapterContract,
				Preprocessing:   append(json.RawMessage(nil), configuredSpace.Preprocessing...),
				InputRecipeKey:  configuredSpace.InputRecipeKey, InputFormatKey: configuredSpace.InputFormatKey,
				QueryInstruction: configuredSpace.QueryInstruction, DocumentInstruction: configuredSpace.DocumentInstruction,
				AttestationText:        configuredSpace.AttestationText,
				AttestationSHA256:      configuredSpace.AttestationSHA256,
				AttestationImageSHA256: configuredSpace.AttestationImageSHA256,
			})
		}
		document.Providers = append(document.Providers, provider)
	}
	return document, nil
}

func (document Document) manifest() providers.Manifest {
	manifest := providers.Manifest{
		Version: 1,
		// This harmless positive runtime-only placeholder is deliberately not a
		// persisted source-manifest generation. Database activation generation
		// is the synchronization fence.
		Generation: runtimeManifestGeneration,
		Providers:  make([]providers.ProviderConfig, 0, len(document.Providers)),
	}
	for _, configured := range document.Providers {
		provider := providers.ProviderConfig{
			Key: configured.Key, Kind: configured.Kind, DisplayName: configured.DisplayName,
			Endpoint: configured.Endpoint, Location: configured.Location,
			RequestTimeout: configured.RequestTimeout, MaxImageBytes: configured.MaxImageBytes,
			Spaces: make([]providers.SpaceConfig, 0, len(configured.Spaces)),
		}
		for _, configuredSpace := range configured.Spaces {
			provider.Spaces = append(provider.Spaces, providers.SpaceConfig{
				Key: configuredSpace.Key, Version: configuredSpace.Version, DisplayName: configuredSpace.DisplayName,
				ModelID: configuredSpace.ModelID, ModelRevision: configuredSpace.ModelRevision,
				Dimension: configuredSpace.Dimension, NativeDimension: configuredSpace.NativeDimension,
				AdapterContract: configuredSpace.AdapterContract,
				Preprocessing:   append(json.RawMessage(nil), configuredSpace.Preprocessing...),
				InputRecipeKey:  configuredSpace.InputRecipeKey, InputFormatKey: configuredSpace.InputFormatKey,
				QueryInstruction: configuredSpace.QueryInstruction, DocumentInstruction: configuredSpace.DocumentInstruction,
				AttestationText:        configuredSpace.AttestationText,
				AttestationSHA256:      configuredSpace.AttestationSHA256,
				AttestationImageSHA256: configuredSpace.AttestationImageSHA256,
			})
		}
		manifest.Providers = append(manifest.Providers, provider)
	}
	return manifest
}

func slotMetadata(kind search.ProviderKind, key string) (settings.CreateSecretSlotInput, error) {
	// Slot keys share a global namespace. A domain-framed digest of the public
	// provider key remains stable even for a maximum-length provider key, while
	// avoiding accidental collision with any future setting domain. It contains
	// no source path and is never derived from credential material.
	slotKey := runtimeSlotKey(key)
	switch kind {
	case search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal:
		return settings.CreateSecretSlotInput{Key: slotKey, Purpose: httpBearerPurpose, Kind: httpBearerKind}, nil
	case search.ProviderVertex:
		return settings.CreateSecretSlotInput{Key: slotKey, Purpose: vertexPurpose, Kind: vertexKind}, nil
	default:
		return settings.CreateSecretSlotInput{}, ErrInvalidDocument
	}
}

func runtimeSlotKey(providerKey string) string {
	hash := sha256.Sum256([]byte("carlina.embedding-runtime.slot.v1\x00" + providerKey))
	return "embedding.provider." + hex.EncodeToString(hash[:])
}
