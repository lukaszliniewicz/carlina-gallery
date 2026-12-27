package providers

import (
	"errors"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// ErrLegacyProviderImportVertexUnsupported means a legacy file manifest
// includes a Vertex provider. Phase 1A intentionally leaves Vertex's
// service-account reference protected and operator-managed; this importer
// never opens or copies it. The error is stable and deliberately excludes the
// provider key and credential path.
var ErrLegacyProviderImportVertexUnsupported = errors.New("Vertex providers are not supported by legacy provider import")

// WithLegacyManifestForImport is the one-time bridge from the v1 file
// manifest to the database-backed runtime-configuration flow. It loads and
// normalizes the legacy manifest, then reads each eligible HTTP api_key_file
// at most once into callback-scoped mutable buffers. It never creates a
// registry or makes a network request.
//
// The callback receives one credential for every manifest provider. HTTP
// bearer material is optional: an empty api_key_file produces an empty
// bearer. This function retains ownership of every supplied buffer and wipes
// them when the callback returns, returns an error, or panics. Callbacks must
// not retain, serialize, format, or otherwise expose the credentials, and any
// callback error must itself be safe to surface.
func WithLegacyManifestForImport(path string, callback func(Manifest, []ProviderCredential) error) error {
	if callback == nil {
		return errors.New("legacy provider import callback is required")
	}

	manifest, err := LoadManifest(path)
	if err != nil {
		return err
	}
	// Reject Vertex before reading any credential file. Beyond avoiding its
	// service-account reference, this keeps the Phase 1A operator-only path
	// from being silently converted into a persistence payload.
	for _, provider := range manifest.Providers {
		if provider.Kind == search.ProviderVertex {
			return ErrLegacyProviderImportVertexUnsupported
		}
	}

	credentials := make([]ProviderCredential, len(manifest.Providers))
	// Keep the original slice headers separately. A callback may replace an
	// element in its view of credentials; it must not thereby prevent this
	// boundary from wiping the buffers it owns.
	ownedBearers := make([][]byte, len(manifest.Providers))
	defer func() {
		for _, bearer := range ownedBearers {
			clear(bearer)
		}
	}()

	for index, provider := range manifest.Providers {
		credentials[index] = ProviderCredential{ProviderKey: provider.Key, Kind: provider.Kind}
		switch provider.Kind {
		case search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal:
			if provider.APIKeyFile == "" {
				continue
			}
			minimum := minimumBearerSecretBytes
			if provider.Kind == search.ProviderLlamaCPP || provider.Kind == search.ProviderOpenAIMultimodal {
				minimum = 1
			}
			bearer, err := readProviderBearerFileWithMinimum(provider.APIKeyFile, 0o007, minimum)
			if err != nil {
				return err
			}
			credentials[index].Bearer = bearer
			ownedBearers[index] = bearer
		default:
			// LoadManifest already rejects unknown kinds. Keep this branch so a
			// future manifest kind cannot accidentally acquire a file-reader.
			return errors.New("legacy provider import has unsupported provider kind")
		}
	}
	return callback(manifest, credentials)
}
