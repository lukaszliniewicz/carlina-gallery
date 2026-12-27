package providers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

var (
	ErrProviderNotConfigured  = errors.New("embedding provider is not configured")
	ErrProviderConfigMismatch = errors.New("embedding provider configuration does not match runtime configuration")
	ErrSpaceMismatch          = errors.New("embedding space does not match runtime configuration")
	ErrProviderUnavailable    = errors.New("embedding provider is unavailable")
	ErrProviderResponse       = errors.New("embedding provider returned an invalid response")
)

type ProviderError struct {
	googleStatus   string
	parameterHints []string
	HTTPStatus     int
	Code           string
	Retryable      bool
	Err            error
}

func (err *ProviderError) Error() string {
	if err == nil {
		return "embedding provider error"
	}
	if err.Err != nil {
		return err.Err.Error()
	}
	return "embedding provider error"
}

func (err *ProviderError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Err
}

type ProbeResult struct {
	ProviderKey string              `json:"provider_key"`
	Kind        search.ProviderKind `json:"kind"`
	Healthy     bool                `json:"healthy"`
	Code        string              `json:"code"`
	LatencyMS   float64             `json:"latency_ms"`
	Dimension   int                 `json:"dimension,omitempty"`
	// ObservedProviderConfigDigest and ObservedSpaceDefinitionDigest fence a
	// probe result to the exact runtime configuration that produced it. They
	// are deliberately omitted from public doctor output.
	ObservedProviderConfigDigest  string `json:"-"`
	ObservedSpaceDefinitionDigest string `json:"-"`
}

type adapter interface {
	probe(context.Context, ProviderConfig, SpaceConfig) (int, error)
	embedImage(context.Context, ProviderConfig, SpaceConfig, string, []byte) ([]float32, error)
	embedText(context.Context, ProviderConfig, SpaceConfig, string) ([]float32, error)
}

type providerRuntime struct {
	config  ProviderConfig
	adapter adapter
}

type Registry struct {
	manifest  Manifest
	providers map[string]providerRuntime
}

func NewRegistry(manifest Manifest) (*Registry, error) {
	normalized, err := normalizeManifest(manifest)
	if err != nil {
		return nil, err
	}
	return newRegistry(normalized, newFileAdapter)
}

// NewRegistryWithCredentials builds a registry from a database-resolved
// manifest and credential material that has already been loaded into memory.
// It never opens a credential path. The constructor takes ownership of all
// credential byte buffers and wipes them before returning on every path.
func NewRegistryWithCredentials(manifest Manifest, credentials []ProviderCredential) (*Registry, error) {
	defer wipeProviderCredentials(credentials)
	normalized, err := normalizeRuntimeManifest(manifest)
	if err != nil {
		return nil, err
	}
	indexed, err := indexProviderCredentials(normalized, credentials)
	if err != nil {
		return nil, err
	}
	return newRegistry(normalized, func(config ProviderConfig) (adapter, string, error) {
		credential := indexed[config.Key]
		switch config.Kind {
		case search.ProviderOpenCLIP:
			return newOpenCLIPAdapterFromBearer(config, credential.Bearer)
		case search.ProviderVertex:
			return newVertexAdapterFromMaterial(config, credential.VertexServiceAccountJSON)
		case search.ProviderLlamaCPP:
			return newLlamaCPPAdapterFromBearer(config, credential.Bearer)
		case search.ProviderOpenAIMultimodal:
			return newOpenAIMultimodalAdapterFromBearer(config, credential.Bearer)
		default:
			return nil, "", fmt.Errorf("unsupported embedding provider kind %q", config.Kind)
		}
	})
}

type adapterConstructor func(ProviderConfig) (adapter, string, error)

func newRegistry(normalized Manifest, construct adapterConstructor) (*Registry, error) {
	registry := &Registry{manifest: normalized, providers: make(map[string]providerRuntime, len(normalized.Providers))}
	for index := range registry.manifest.Providers {
		config := registry.manifest.Providers[index]
		implementation, credentialIdentity, err := construct(config)
		if err != nil {
			return nil, fmt.Errorf("prepare embedding provider %q: %w", config.Key, err)
		}
		// Bind definitions and runtime calls to the exact credential material
		// loaded by this adapter construction. No path re-read is permitted here:
		// that would create a credential/digest TOCTOU window.
		config.configDigest = credentialBoundProviderDigest(config.configDigest, credentialIdentity)
		registry.manifest.Providers[index] = config
		registry.providers[config.Key] = providerRuntime{config: config, adapter: implementation}
	}
	return registry, nil
}

func newFileAdapter(config ProviderConfig) (adapter, string, error) {
	switch config.Kind {
	case search.ProviderOpenCLIP:
		return newOpenCLIPAdapter(config)
	case search.ProviderVertex:
		return newVertexAdapter(config)
	case search.ProviderLlamaCPP:
		return newLlamaCPPAdapter(config)
	case search.ProviderOpenAIMultimodal:
		return newOpenAIMultimodalAdapter(config)
	default:
		return nil, "", fmt.Errorf("unsupported embedding provider kind %q", config.Kind)
	}
}

func (registry *Registry) Definitions() (int64, []search.ProviderDefinition, []search.SpaceDefinition) {
	return registry.manifest.Definitions()
}

func (registry *Registry) Probe(ctx context.Context, space search.Space) ProbeResult {
	started := time.Now()
	runtime, config, err := registry.runtimeSpace(space)
	result := ProbeResult{
		ProviderKey: space.ProviderKey, Kind: space.ProviderKind, Code: "ok",
		ObservedSpaceDefinitionDigest: space.DefinitionDigest,
	}
	if configured, exists := registry.providers[space.ProviderKey]; exists {
		result.ObservedProviderConfigDigest = configured.config.configDigest
	}
	if err == nil {
		result.Dimension, err = runtime.adapter.probe(ctx, runtime.config, config)
	}
	if err == nil && config.AttestationText != "" {
		err = probeAttestation(ctx, runtime, config)
	}
	result.LatencyMS = float64(time.Since(started).Microseconds()) / 1000
	if err != nil {
		result.Healthy = false
		result.Code = providerErrorCode(err)
		return result
	}
	result.Healthy = result.Dimension == space.NativeDimension || result.Dimension == space.Dimension
	if !result.Healthy {
		result.Code = "provider.dimension_mismatch"
	}
	return result
}

func probeAttestation(ctx context.Context, runtime providerRuntime, config SpaceConfig) error {
	textVector, err := runtime.adapter.embedText(ctx, runtime.config, config, config.AttestationText)
	if err != nil {
		return err
	}
	textVector, err = normalizeProviderVector(textVector, config)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(vectorFingerprint(textVector)), []byte(config.AttestationSHA256)) != 1 {
		return &ProviderError{Code: "provider.attestation_mismatch", Retryable: false,
			Err: ErrProviderUnavailable}
	}
	imageVector, err := runtime.adapter.embedImage(ctx, runtime.config, config, "image/png", attestationImagePNG())
	if err != nil {
		return err
	}
	imageVector, err = normalizeProviderVector(imageVector, config)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(vectorFingerprint(imageVector)), []byte(config.AttestationImageSHA256)) != 1 {
		return &ProviderError{Code: "provider.attestation_mismatch", Retryable: false,
			Err: ErrProviderUnavailable}
	}
	if runtime.config.Kind == search.ProviderOpenAIMultimodal {
		secondImage, err := contrastAttestationImagePNG()
		if err != nil {
			return &ProviderError{Code: "provider.capability_mismatch", Retryable: false,
				Err: ErrProviderUnavailable}
		}
		secondVector, err := runtime.adapter.embedImage(ctx, runtime.config, config, "image/png", secondImage)
		if err != nil {
			return err
		}
		secondVector, err = normalizeProviderVector(secondVector, config)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(vectorFingerprint(secondVector)),
			[]byte(vectorFingerprint(imageVector))) == 1 {
			return &ProviderError{Code: "provider.capability_mismatch", Retryable: false,
				Err: ErrProviderUnavailable}
		}
	}
	return nil
}

func contrastAttestationImagePNG() ([]byte, error) {
	original, err := png.Decode(bytes.NewReader(attestationImagePNG()))
	if err != nil {
		return nil, err
	}
	canvas := image.NewRGBA(original.Bounds())
	for y := original.Bounds().Min.Y; y < original.Bounds().Max.Y; y++ {
		for x := original.Bounds().Min.X; x < original.Bounds().Max.X; x++ {
			red, green, blue, alpha := original.At(x, y).RGBA()
			canvas.SetRGBA(x, y, color.RGBA{
				R: 255 - uint8(red>>8), G: 255 - uint8(green>>8),
				B: 255 - uint8(blue>>8), A: uint8(alpha >> 8),
			})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, canvas); err != nil {
		return nil, err
	}
	return encoded.Bytes(), nil
}

func attestationImagePNG() []byte {
	// Fixed 224x224 RGB image tiled from a 4x3 palette. Pixels are row-major:
	// midnight, ivory, amber, blue; teal, coral, lime, violet; charcoal, white,
	// crimson, cyan. A normal vision-input size avoids undocumented edge cases
	// in managed providers while keeping every adapter on the identical path.
	pixels := [12]color.RGBA{
		{26, 39, 64, 255}, {238, 238, 238, 255}, {255, 183, 3, 255}, {1, 80, 156, 255},
		{0, 121, 107, 255}, {255, 112, 67, 255}, {174, 213, 129, 255}, {106, 27, 154, 255},
		{38, 50, 56, 255}, {255, 255, 255, 255}, {198, 40, 40, 255}, {0, 188, 212, 255},
	}
	canvas := image.NewRGBA(image.Rect(0, 0, 224, 224))
	for y := range 224 {
		for x := range 224 {
			paletteIndex := (y*3/224)*4 + x*4/224
			canvas.SetRGBA(x, y, pixels[paletteIndex])
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, canvas); err != nil {
		panic("encode fixed embedding attestation image: " + err.Error())
	}
	return encoded.Bytes()
}

func (registry *Registry) EmbedImage(ctx context.Context, space search.Space, mediaType string,
	data []byte,
) ([]float32, error) {
	runtime, config, err := registry.runtimeSpace(space)
	if err != nil {
		return nil, err
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType != "image/jpeg" && mediaType != "image/png" && mediaType != "image/webp" {
		return nil, &ProviderError{Code: "provider.unsupported_media", Retryable: false,
			Err: fmt.Errorf("embedding input media type is not supported")}
	}
	if len(data) < 1 || int64(len(data)) > runtime.config.MaxImageBytes {
		return nil, &ProviderError{Code: "provider.image_size", Retryable: false,
			Err: fmt.Errorf("embedding input image is outside configured size bounds")}
	}
	vector, err := runtime.adapter.embedImage(ctx, runtime.config, config, mediaType, data)
	if err != nil {
		return nil, err
	}
	return normalizeProviderVector(vector, config)
}

func (registry *Registry) EmbedText(ctx context.Context, space search.Space, text string) ([]float32, error) {
	runtime, config, err := registry.runtimeSpace(space)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 32_768 {
		return nil, &ProviderError{Code: "provider.text_size", Retryable: false,
			Err: fmt.Errorf("embedding query must contain between 1 and 32768 bytes")}
	}
	vector, err := runtime.adapter.embedText(ctx, runtime.config, config, text)
	if err != nil {
		return nil, err
	}
	return normalizeProviderVector(vector, config)
}

func (registry *Registry) runtimeSpace(space search.Space) (providerRuntime, SpaceConfig, error) {
	runtime, exists := registry.providers[space.ProviderKey]
	if !exists || runtime.config.Kind != space.ProviderKind {
		return providerRuntime{}, SpaceConfig{}, &ProviderError{
			Code: "provider.not_configured", Retryable: false, Err: ErrProviderNotConfigured,
		}
	}
	if !lowerSHA256Pattern.MatchString(space.ProviderConfigDigest) ||
		space.ProviderConfigDigest != runtime.config.configDigest {
		return providerRuntime{}, SpaceConfig{}, &ProviderError{
			Code: "provider.config_mismatch", Retryable: false, Err: ErrProviderConfigMismatch,
		}
	}
	config, exists := runtime.config.space(space.Key, space.Version)
	if !exists || config.definitionDigest != space.DefinitionDigest ||
		config.ModelID != space.ModelID || config.ModelRevision != space.ModelRevision ||
		config.Dimension != space.Dimension || config.NativeDimension != space.NativeDimension ||
		config.AdapterContract != space.AdapterContract ||
		config.preprocessingDigest != space.PreprocessingDigest ||
		config.InputRecipeKey != space.InputRecipeKey || config.InputFormatKey != space.InputFormatKey {
		return providerRuntime{}, SpaceConfig{}, &ProviderError{
			Code: "provider.space_mismatch", Retryable: false, Err: ErrSpaceMismatch,
		}
	}
	return runtime, config, nil
}

func normalizeProviderVector(vector []float32, space SpaceConfig) ([]float32, error) {
	if len(vector) != space.NativeDimension && len(vector) != space.Dimension {
		return nil, &ProviderError{Code: "provider.dimension_mismatch", Retryable: false,
			Err: ErrProviderResponse}
	}
	if len(vector) > space.Dimension {
		vector = vector[:space.Dimension]
	}
	result := append([]float32(nil), vector...)
	var squared float64
	for _, value := range result {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, &ProviderError{Code: "provider.non_finite", Retryable: false,
				Err: ErrProviderResponse}
		}
		squared += float64(value) * float64(value)
	}
	if squared == 0 {
		return nil, &ProviderError{Code: "provider.zero_vector", Retryable: false,
			Err: ErrProviderResponse}
	}
	norm := float32(math.Sqrt(squared))
	for index := range result {
		result[index] /= norm
	}
	return result, nil
}

// vectorFingerprint is the immutable output attestation used for mutable
// provider aliases. Its input must already be the final normalized and
// dimension-truncated vector. Each coordinate is rounded to signed int32 at
// 1e-5 precision, encoded little-endian, then SHA-256 hashed as lowercase hex.
func vectorFingerprint(vector []float32) string {
	encoded := make([]byte, len(vector)*4)
	for index, value := range vector {
		binary.LittleEndian.PutUint32(encoded[index*4:], uint32(int32(math.Round(float64(value)*100_000))))
	}
	hash := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", hash[:])
}

func providerErrorCode(err error) string {
	var providerError *ProviderError
	if errors.As(err, &providerError) && manifestIdentifierPattern.MatchString(providerError.Code) {
		return providerError.Code
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "provider.timeout"
	}
	return "provider.unavailable"
}
