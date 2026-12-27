package providers

import (
	"context"
	"errors"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// ObserveAttestation prepares a profile against an explicitly operator-selected
// runtime using only fixed public canaries. It does not register, validate or
// activate a Gallery configuration. The operator must independently verify the
// model/artifact identity: observing an endpoint cannot establish that identity.
// Credential is borrowed and wiped on every path.
func ObserveAttestation(ctx context.Context, config ProviderConfig, credential []byte) (SpaceConfig, error) {
	defer clear(credential)
	if ctx == nil || len(config.Spaces) != 1 ||
		(config.Kind != search.ProviderLlamaCPP && config.Kind != search.ProviderOpenAIMultimodal) ||
		config.APIKeyFile != "" || config.CredentialFile != "" {
		return SpaceConfig{}, errors.New("embedding profile observation is invalid")
	}
	config.Spaces = append([]SpaceConfig(nil), config.Spaces...)
	config.Spaces[0].AttestationText = "Carlina Gallery provider attestation v1"
	config.Spaces[0].AttestationSHA256 = strings.Repeat("0", 64)
	config.Spaces[0].AttestationImageSHA256 = strings.Repeat("0", 64)
	manifest, err := NormalizeRuntimeManifest(Manifest{Version: 1, Generation: 1, Providers: []ProviderConfig{config}})
	if err != nil {
		return SpaceConfig{}, errors.New("embedding profile observation is invalid")
	}
	registry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{ProviderKey: config.Key, Kind: config.Kind, Bearer: credential}})
	if err != nil {
		return SpaceConfig{}, errors.New("embedding profile observation could not prepare the runtime")
	}
	runtime := registry.providers[config.Key]
	space := runtime.config.Spaces[0]
	dimension, err := runtime.adapter.probe(ctx, runtime.config, space)
	if err != nil || (dimension != space.NativeDimension && dimension != space.Dimension) {
		return SpaceConfig{}, errors.New("embedding profile observation failed the capability check")
	}
	text, err := runtime.adapter.embedText(ctx, runtime.config, space, space.AttestationText)
	if err != nil {
		return SpaceConfig{}, errors.New("embedding profile observation failed the text check")
	}
	text, err = normalizeProviderVector(text, space)
	if err != nil {
		return SpaceConfig{}, errors.New("embedding profile observation failed the text check")
	}
	image, err := runtime.adapter.embedImage(ctx, runtime.config, space, "image/png", attestationImagePNG())
	if err != nil {
		return SpaceConfig{}, errors.New("embedding profile observation failed the image check")
	}
	image, err = normalizeProviderVector(image, space)
	if err != nil {
		return SpaceConfig{}, errors.New("embedding profile observation failed the image check")
	}
	space.AttestationSHA256 = vectorFingerprint(text)
	space.AttestationImageSHA256 = vectorFingerprint(image)
	// Repeating both canaries rejects an unstable observation. The explicit
	// multimodal adapter also checks that contrasting images change the vector.
	if err := probeAttestation(ctx, runtime, space); err != nil {
		return SpaceConfig{}, errors.New("embedding profile observation was unstable or image input was ignored")
	}
	config.Spaces[0] = space
	observed, err := NormalizeRuntimeManifest(Manifest{Version: 1, Generation: 1, Providers: []ProviderConfig{config}})
	if err != nil {
		return SpaceConfig{}, errors.New("observed embedding profile is invalid")
	}
	return observed.Providers[0].Spaces[0], nil
}
