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
	"net"
	"slices"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

var (
	ErrInvalidCredential      = errors.New("the provider key cannot be used")
	ErrProviderNotConfigured  = errors.New("embedding provider is not connected or has lost its key")
	ErrProviderConfigMismatch = errors.New("embedding provider was changed since the work began")
	ErrSpaceMismatch          = errors.New("embedding space was changed since the work began")
	ErrProviderUnavailable    = errors.New("embedding provider is unavailable")
	ErrProviderResponse       = errors.New("embedding provider returned an invalid response")
)

type ProviderError struct {
	// Models are names that the server offers instead of the requested one.
	Models         []string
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
}

type adapter interface {
	probe(context.Context, ProviderConfig, SpaceConfig) (int, error)
	embedImage(context.Context, ProviderConfig, SpaceConfig, string, []byte) ([]float32, error)
	embedText(context.Context, ProviderConfig, SpaceConfig, string) ([]float32, error)
}

// providerRuntime has an adapter for the spaces of a provider, a chat if it describes
// photos behind the interface of OpenAI, or a judge for a second look.
type providerRuntime struct {
	config  ProviderConfig
	adapter adapter
	chat    *chatAdapter
	judge   *judgeAdapter
}

// Registry holds the connected providers, ready for use.
type Registry struct {
	// Own is the model that the gallery runs itself, if this process has it.
	Own       OwnModel
	providers map[string]providerRuntime
}

func NewRegistry() *Registry {
	return &Registry{providers: map[string]providerRuntime{}}
}

// Add prepares a provider with its key. The bytes of the key stay with the
// caller, who clears them.
func (registry *Registry) Add(config ProviderConfig, credential []byte) error {
	config, err := config.Normalize()
	if err != nil {
		return err
	}
	if _, duplicate := registry.providers[config.Key]; duplicate {
		return fmt.Errorf("embedding provider key %q is duplicated", config.Key)
	}
	runtime, err := newProviderRuntime(config, credential, registry.Own)
	if err != nil {
		return err
	}
	registry.providers[config.Key] = runtime
	return nil
}

func newProviderRuntime(config ProviderConfig, credential []byte, own OwnModel) (providerRuntime, error) {
	var implementation adapter
	var chat *chatAdapter
	var judge *judgeAdapter
	var identity string
	var err error
	switch config.Kind {
	case search.ProviderOwn:
		implementation = ownAdapter{own}
	case search.ProviderVertex:
		implementation, identity, err = newVertexAdapter(config, credential)
	case search.ProviderLlamaCPP:
		implementation, identity, err = newLlamaCPPAdapter(config, credential)
	case search.ProviderOpenAIMultimodal:
		implementation, identity, err = newOpenAIMultimodalAdapter(config, credential)
	case search.ProviderOpenAICompatible:
		chat = &chatAdapter{client: newProviderHTTPClient(config)}
		chat.bearer, identity, err = bearerCredential(config.Kind, credential)
	case search.ProviderSecondLook:
		judge = &judgeAdapter{client: newProviderHTTPClient(config)}
		judge.bearer, identity, err = bearerCredential(config.Kind, credential)
	default:
		err = fmt.Errorf("unsupported embedding provider kind %q", config.Kind)
	}
	if err != nil {
		return providerRuntime{}, fmt.Errorf("prepare embedding provider %q: %w", config.Key, err)
	}
	config.configDigest = privateCredentialIdentity("provider-config", []byte(config.destinationDigest()), []byte(identity))
	return providerRuntime{config: config, adapter: implementation, chat: chat, judge: judge}, nil
}

// Definitions returns what the search tables store about one provider.
func (registry *Registry) Definitions(key string) (search.ProviderDefinition, []search.SpaceDefinition) {
	return registry.providers[key].config.definitions()
}

// Where says in which place a provider is.
func (registry *Registry) Where(ctx context.Context, key string) Place {
	return registry.providers[key].config.place(ctx, net.DefaultResolver.LookupNetIP)
}

func (registry *Registry) Probe(ctx context.Context, space search.Space) ProbeResult {
	started := time.Now()
	runtime, config, err := registry.runtimeSpace(space)
	result := ProbeResult{
		ProviderKey: space.ProviderKey, Kind: space.ProviderKind, Code: "ok",
	}
	if err == nil {
		result.Dimension, _, err = runtime.check(ctx, config, false)
	}
	result.LatencyMS = float64(time.Since(started).Microseconds()) / 1000
	if err != nil {
		result.Code = ErrorCode(err)
		return result
	}
	result.Healthy = true
	return result
}

// Verify tries a provider before it is saved and returns it as it is to be
// saved. A space without reference answers takes those that it gets now; the
// provider has said before which model it holds.
func Verify(ctx context.Context, config ProviderConfig, credential []byte) (ProviderConfig, error) {
	registry := NewRegistry()
	if err := registry.Add(config, credential); err != nil {
		return ProviderConfig{}, err
	}
	runtime := registry.providers[config.Key]
	config.Spaces = slices.Clone(config.Spaces)
	for index, space := range runtime.config.Spaces {
		_, reference, err := runtime.check(ctx, space, space.Reference == nil)
		if err != nil {
			return ProviderConfig{}, err
		}
		if space.Reference == nil {
			config.Spaces[index].Reference = reference
		}
	}
	return config, nil
}

// check asks the provider about its model and compares its answers. With learn,
// whatever it answers is accepted as long as it looks at pictures.
func (runtime providerRuntime) check(ctx context.Context, space SpaceConfig, learn bool) (int, *Reference, error) {
	dimension, err := runtime.adapter.probe(ctx, runtime.config, space)
	if err != nil {
		return dimension, nil, err
	}
	var reference *Reference
	if space.AttestationText != "" {
		if reference, err = probeAttestation(ctx, runtime, space, learn); err != nil {
			return dimension, nil, err
		}
	}
	if dimension != space.NativeDimension && dimension != space.Dimension {
		return dimension, nil, &ProviderError{Code: "provider.dimension_mismatch", Err: ErrProviderResponse}
	}
	return dimension, reference, nil
}

// Reference holds the answers of a model to the attestation inputs.
type Reference struct {
	Text  []float32 `json:"text"`
	Image []float32 `json:"image"`
}

// sameModelSimilarity is how close the answers of one model to one input are.
// Another processor rounds differently; another model is far further off.
const sameModelSimilarity = 0.999

// similar compares two normalised vectors.
func similar(first, second []float32) bool {
	if len(first) != len(second) {
		return false
	}
	var cosine float64
	for index := range first {
		cosine += float64(first[index]) * float64(second[index])
	}
	return cosine >= sameModelSimilarity
}

// sameAnswer compares an answer with the one in the reference. A space that was
// saved without reference has only the hash of the exact answer.
func sameAnswer(vector, reference []float32, fingerprint string) bool {
	if reference != nil {
		return similar(vector, reference)
	}
	return subtle.ConstantTimeCompare([]byte(vectorFingerprint(vector)), []byte(fingerprint)) == 1
}

func probeAttestation(ctx context.Context, runtime providerRuntime, config SpaceConfig, learn bool) (*Reference, error) {
	mismatch := &ProviderError{Code: "provider.attestation_mismatch", Retryable: false, Err: ErrProviderUnavailable}
	var expected Reference
	if config.Reference != nil {
		expected = *config.Reference
	}
	textVector, err := runtime.adapter.embedText(ctx, runtime.config, config, config.AttestationText)
	if err != nil {
		return nil, err
	}
	textVector, err = normalizeProviderVector(textVector, config)
	if err != nil {
		return nil, err
	}
	if !learn && !sameAnswer(textVector, expected.Text, config.AttestationSHA256) {
		return nil, mismatch
	}
	imageVector, err := runtime.adapter.embedImage(ctx, runtime.config, config, "image/png", attestationImagePNG())
	if err != nil {
		return nil, err
	}
	imageVector, err = normalizeProviderVector(imageVector, config)
	if err != nil {
		return nil, err
	}
	if !learn && !sameAnswer(imageVector, expected.Image, config.AttestationImageSHA256) {
		return nil, mismatch
	}
	// Another picture has to give another answer, or the model does not look.
	blind := &ProviderError{Code: "provider.capability_mismatch", Retryable: false, Err: ErrProviderUnavailable}
	secondImage, err := contrastAttestationImagePNG()
	if err != nil {
		return nil, blind
	}
	secondVector, err := runtime.adapter.embedImage(ctx, runtime.config, config, "image/png", secondImage)
	if err != nil {
		return nil, err
	}
	secondVector, err = normalizeProviderVector(secondVector, config)
	if err != nil {
		return nil, err
	}
	if similar(secondVector, imageVector) {
		return nil, blind
	}
	return &Reference{Text: textVector, Image: imageVector}, nil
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

// ErrorCode names what went wrong without any detail of the answer.
func ErrorCode(err error) string {
	var providerError *ProviderError
	if errors.As(err, &providerError) && identifierPattern.MatchString(providerError.Code) {
		return providerError.Code
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "provider.timeout"
	}
	return "provider.unavailable"
}
