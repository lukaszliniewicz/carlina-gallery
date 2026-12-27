package providers

import (
	"fmt"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// ProviderCredential is one provider's already-resolved credential material.
//
// NewRegistryWithCredentials takes ownership of caller-supplied mutable byte
// slices, while WithLegacyManifestForImport owns the byte slices it supplies to
// its callback. Both overwrite that material before returning, whether their
// constructor or callback succeeds, fails, or panics. Callers must not reuse
// or retain those slices after the boundary call ends.
// Bearer is optional for OpenCLIP, llama.cpp, and OpenAI multimodal.
// VertexServiceAccountJSON is required for Vertex and is bounded, parsed in
// memory, and never persisted by this package. The type deliberately has no
// JSON representation of its contents and redacts itself in ordinary string
// formatting.
type ProviderCredential struct {
	ProviderKey              string              `json:"-"`
	Kind                     search.ProviderKind `json:"-"`
	Bearer                   []byte              `json:"-"`
	VertexServiceAccountJSON []byte              `json:"-"`
}

func (credential ProviderCredential) String() string {
	return fmt.Sprintf("ProviderCredential{ProviderKey:%q Kind:%q credentials:<redacted>}",
		credential.ProviderKey, credential.Kind)
}

func (credential ProviderCredential) GoString() string {
	return credential.String()
}

func wipeProviderCredentials(credentials []ProviderCredential) {
	for index := range credentials {
		clear(credentials[index].Bearer)
		clear(credentials[index].VertexServiceAccountJSON)
	}
}

func indexProviderCredentials(
	manifest Manifest, credentials []ProviderCredential,
) (map[string]ProviderCredential, error) {
	indexed := make(map[string]ProviderCredential, len(credentials))
	configured := make(map[string]ProviderConfig, len(manifest.Providers))
	for _, provider := range manifest.Providers {
		configured[provider.Key] = provider
	}
	for _, credential := range credentials {
		provider, exists := configured[credential.ProviderKey]
		if !exists {
			return nil, fmt.Errorf("runtime credential provider %q is not configured", credential.ProviderKey)
		}
		if provider.Kind != credential.Kind {
			return nil, fmt.Errorf("runtime credential provider %q kind does not match configured provider", credential.ProviderKey)
		}
		if _, duplicate := indexed[credential.ProviderKey]; duplicate {
			return nil, fmt.Errorf("runtime credential provider %q is duplicated", credential.ProviderKey)
		}
		switch credential.Kind {
		case search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal:
			if len(credential.VertexServiceAccountJSON) != 0 {
				return nil, fmt.Errorf("runtime credential provider %q has incompatible credential material", credential.ProviderKey)
			}
		case search.ProviderVertex:
			if len(credential.Bearer) != 0 || len(credential.VertexServiceAccountJSON) == 0 {
				return nil, fmt.Errorf("runtime credential provider %q requires Vertex service-account material", credential.ProviderKey)
			}
		default:
			return nil, fmt.Errorf("runtime credential provider %q has unsupported kind", credential.ProviderKey)
		}
		indexed[credential.ProviderKey] = credential
	}
	for _, provider := range manifest.Providers {
		if _, exists := indexed[provider.Key]; !exists {
			return nil, fmt.Errorf("runtime credential provider %q is required", provider.Key)
		}
	}
	return indexed, nil
}
