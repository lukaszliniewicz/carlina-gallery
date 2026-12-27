package runtimeconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const maximumEmbeddingProfileBytes = 64 << 10

// EmbeddingProfile is a path-free definition of one HTTP embedding provider.
// Credentials and database slot identities are supplied separately by staging.
type EmbeddingProfile struct {
	Key            string                  `json:"key"`
	Kind           search.ProviderKind     `json:"kind"`
	DisplayName    string                  `json:"display_name"`
	Endpoint       string                  `json:"endpoint"`
	RequestTimeout string                  `json:"request_timeout"`
	MaxImageBytes  int64                   `json:"max_image_bytes"`
	Spaces         []providers.SpaceConfig `json:"spaces"`
}

// DecodeEmbeddingProfile accepts one bounded object with only public fields.
func DecodeEmbeddingProfile(encoded []byte) (EmbeddingProfile, error) {
	if len(encoded) > maximumEmbeddingProfileBytes {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	raw := bytes.TrimSpace(encoded)
	if len(raw) < 2 || raw[0] != '{' {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	canonical, err := settings.CanonicalizeDocumentJSON(raw)
	if err != nil {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	decoder := json.NewDecoder(bytes.NewReader(canonical.JSON()))
	decoder.DisallowUnknownFields()
	var profile EmbeddingProfile
	if err := decoder.Decode(&profile); err != nil {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	return NormalizeEmbeddingProfile(profile)
}

// NormalizeEmbeddingProfile shares immutable space rules with runtime manifests.
// It performs no file, credential, network, or database operations.
func NormalizeEmbeddingProfile(profile EmbeddingProfile) (EmbeddingProfile, error) {
	if (profile.Kind != search.ProviderLlamaCPP && profile.Kind != search.ProviderOpenAIMultimodal) || len(profile.Spaces) != 1 {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	encoded, err := json.Marshal(profile)
	if err != nil || len(encoded) > maximumEmbeddingProfileBytes {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	canonical, err := settings.CanonicalizeDocumentJSON(encoded)
	if err != nil {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	// The manifest normalizer mutates spaces, so detach all caller-owned slices.
	var detached EmbeddingProfile
	if json.Unmarshal(canonical.JSON(), &detached) != nil {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	manifest, err := providers.NormalizeRuntimeManifest(providers.Manifest{Version: 1, Generation: 1, Providers: []providers.ProviderConfig{{
		Key: detached.Key, Kind: detached.Kind, DisplayName: detached.DisplayName,
		Endpoint: detached.Endpoint, RequestTimeout: detached.RequestTimeout,
		MaxImageBytes: detached.MaxImageBytes, Spaces: detached.Spaces,
	}}})
	if err != nil {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	p := manifest.Providers[0]
	timeout, err := time.ParseDuration(p.RequestTimeout)
	if err != nil {
		return EmbeddingProfile{}, ErrInvalidDocument
	}
	return EmbeddingProfile{Key: p.Key, Kind: p.Kind, DisplayName: p.DisplayName, Endpoint: p.Endpoint,
		RequestTimeout: timeout.String(), MaxImageBytes: p.MaxImageBytes, Spaces: p.Spaces}, nil
}
