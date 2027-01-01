package providers

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

var (
	identifierPattern  = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	lowerSHA256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ProviderConfig is a connected provider as it is saved. Its key is not part of
// it.
type ProviderConfig struct {
	Key            string              `json:"key"`
	Kind           search.ProviderKind `json:"kind"`
	DisplayName    string              `json:"display_name"`
	Endpoint       string              `json:"endpoint,omitempty"`
	Location       string              `json:"location,omitempty"`
	RequestTimeout string              `json:"request_timeout,omitempty"`
	MaxImageBytes  int64               `json:"max_image_bytes,omitempty"`
	Spaces         []SpaceConfig       `json:"spaces"`
	// Describes is the model of an OpenAI-compatible provider, which has no spaces.
	Describes *DescribingModel `json:"describes,omitempty"`
	// Judges is the model of a provider for a second look, which has no spaces either.
	Judges *JudgingModel `json:"judges,omitempty"`
	// Speed is what the last test of it has shown, if there was one.
	Speed *Speed `json:"speed,omitempty"`

	timeout      time.Duration
	configDigest string
}

type SpaceConfig struct {
	Key                 string          `json:"key"`
	Version             int             `json:"version"`
	DisplayName         string          `json:"display_name"`
	ModelID             string          `json:"model_id"`
	ModelRevision       string          `json:"model_revision"`
	Dimension           int             `json:"dimension"`
	NativeDimension     int             `json:"native_dimension"`
	AdapterContract     string          `json:"adapter_contract"`
	Preprocessing       json.RawMessage `json:"preprocessing"`
	InputRecipeKey      string          `json:"input_recipe_key,omitempty"`
	InputFormatKey      string          `json:"input_format_key,omitempty"`
	QueryInstruction    string          `json:"query_instruction,omitempty"`
	DocumentInstruction string          `json:"document_instruction,omitempty"`
	// AttestationText is a fixed, non-sensitive canary embedded during a health
	// probe. It binds otherwise mutable remote model aliases to a known output.
	// The hashes belong to the identity of the vectors and match the answers
	// only on the processor that they were computed on.
	AttestationText        string `json:"attestation_text,omitempty"`
	AttestationSHA256      string `json:"attestation_sha256,omitempty"`
	AttestationImageSHA256 string `json:"attestation_image_sha256,omitempty"`
	// Reference holds the answers that the model gave when it was connected.
	// Later answers have to be close to them.
	Reference *Reference `json:"reference,omitempty"`

	preprocessingDigest string
	definitionDigest    string
}

// Normalize fills in what may be left out and refuses what cannot work.
func (provider ProviderConfig) Normalize() (ProviderConfig, error) {
	provider, err := provider.normalizeTransport()
	if err != nil {
		return ProviderConfig{}, err
	}
	if (provider.Kind == search.ProviderOpenAICompatible) != (provider.Describes != nil) ||
		(provider.Kind == search.ProviderSecondLook) != (provider.Judges != nil) {
		return ProviderConfig{}, fmt.Errorf("provider %q must have a model of its kind", provider.Key)
	}
	if provider.Describes != nil && len(provider.Spaces) == 0 {
		provider.Describes, err = provider.Describes.normalize()
		return provider, err
	}
	if provider.Judges != nil && len(provider.Spaces) == 0 {
		provider.Judges, err = provider.Judges.normalize()
		return provider, err
	}
	if len(provider.Spaces) < 1 || len(provider.Spaces) > 32 || provider.Describes != nil || provider.Judges != nil {
		return ProviderConfig{}, fmt.Errorf("embedding provider %q must define between 1 and 32 spaces", provider.Key)
	}
	provider.Spaces = append([]SpaceConfig(nil), provider.Spaces...)
	identities := make(map[string]struct{}, len(provider.Spaces))
	for index := range provider.Spaces {
		space := &provider.Spaces[index]
		if err := normalizeSpace(provider.Key, provider.Kind, space); err != nil {
			return ProviderConfig{}, err
		}
		identity := fmt.Sprintf("%s:%d", space.Key, space.Version)
		if _, duplicate := identities[identity]; duplicate {
			return ProviderConfig{}, fmt.Errorf("embedding space %q is duplicated", identity)
		}
		identities[identity] = struct{}{}
	}
	return provider, nil
}

// normalizeTransport covers everything but the spaces.
func (provider ProviderConfig) normalizeTransport() (ProviderConfig, error) {
	provider.Key = strings.TrimSpace(provider.Key)
	provider.DisplayName = strings.TrimSpace(provider.DisplayName)
	provider.Location = strings.TrimSpace(provider.Location)
	if provider.Kind == search.ProviderVertex && provider.Location == "" {
		provider.Location = "global"
	}
	if !identifierPattern.MatchString(provider.Key) || provider.DisplayName == "" ||
		len([]rune(provider.DisplayName)) > 200 {
		return ProviderConfig{}, fmt.Errorf("embedding provider has an invalid key or display name")
	}
	if provider.RequestTimeout == "" {
		provider.RequestTimeout = "60s"
	}
	timeout, err := time.ParseDuration(provider.RequestTimeout)
	if err != nil || timeout < time.Second || timeout > LongestTimeout(provider.Kind) {
		return ProviderConfig{}, fmt.Errorf("embedding provider %q request_timeout must be between 1s and %s", provider.Key, LongestTimeout(provider.Kind))
	}
	provider.timeout = timeout
	if provider.MaxImageBytes == 0 {
		provider.MaxImageBytes = 16 << 20
	}
	if provider.MaxImageBytes < 64<<10 || provider.MaxImageBytes > 64<<20 {
		return ProviderConfig{}, fmt.Errorf("embedding provider %q max_image_bytes must be between 64 KiB and 64 MiB", provider.Key)
	}
	switch provider.Kind {
	case search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal, search.ProviderOpenAICompatible, search.ProviderSecondLook:
		if provider.Location != "" {
			return ProviderConfig{}, fmt.Errorf("embedding provider %q must not have a location", provider.Key)
		}
	case search.ProviderOwn:
		// There is nothing to reach.
	case search.ProviderVertex:
		if provider.Location != "global" {
			return ProviderConfig{}, fmt.Errorf("Vertex provider %q must use the location global", provider.Key)
		}
	default:
		return ProviderConfig{}, fmt.Errorf("embedding provider %q has unsupported kind %q", provider.Key, provider.Kind)
	}
	if provider.Endpoint, err = NormalizeEndpoint(provider.Kind, provider.Endpoint); err != nil {
		return ProviderConfig{}, fmt.Errorf("embedding provider %q endpoint: %w", provider.Key, err)
	}
	return provider, nil
}

// LongestDescribingTimeout is for a computer without a graphics card, which can need many
// minutes to describe a photo.
const LongestDescribingTimeout = time.Hour

// LongestTimeout limits how long a provider may take for one answer.
func LongestTimeout(kind search.ProviderKind) time.Duration {
	if kind == search.ProviderOpenAICompatible {
		return LongestDescribingTimeout
	}
	return 5 * time.Minute
}

// destinationDigest covers where a provider's requests go. Together with the key
// it decides whether work in progress may go on, so names and limits are not in
// it: they can change under a running job.
func (provider ProviderConfig) destinationDigest() string {
	return digestJSON(struct {
		Key      string              `json:"key"`
		Kind     search.ProviderKind `json:"kind"`
		Endpoint string              `json:"endpoint,omitempty"`
		Location string              `json:"location,omitempty"`
	}{provider.Key, provider.Kind, provider.Endpoint, provider.Location})
}

// NormalizeEndpoint accepts the address of a server without a path, and none for the
// model of the gallery and for Google, whose addresses are fixed. Only OpenAI-compatible
// services have a path, most of them /v1. For a second look, that is the path if there is
// none. Whether plain HTTP is safe there is decided
// when a connection is opened, because it depends on the addresses that the name
// has at that moment.
func NormalizeEndpoint(kind search.ProviderKind, value string) (string, error) {
	value = strings.TrimSuffix(strings.TrimSpace(value), "/")
	if kind == search.ProviderVertex || kind == search.ProviderOwn {
		if value != "" {
			return "", fmt.Errorf("must be empty")
		}
		return "", nil
	}
	withPath := kind == search.ProviderOpenAICompatible || kind == search.ProviderSecondLook
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Path != "" && !withPath || len(parsed.Host) > 260 || len(parsed.Path) > 1000 {
		return "", fmt.Errorf("must be an HTTP(S) origin without credentials, path, query, or fragment")
	}
	path := strings.TrimRight(parsed.EscapedPath(), "/")
	if path == "" && kind == search.ProviderSecondLook {
		path = "/v1"
	}
	return parsed.Scheme + "://" + strings.ToLower(parsed.Host) + path, nil
}

func normalizeSpace(providerKey string, kind search.ProviderKind, space *SpaceConfig) error {
	space.Key = strings.TrimSpace(space.Key)
	space.DisplayName = strings.TrimSpace(space.DisplayName)
	space.ModelID = strings.TrimSpace(space.ModelID)
	space.ModelRevision = strings.TrimSpace(space.ModelRevision)
	space.AdapterContract = strings.TrimSpace(space.AdapterContract)
	space.InputRecipeKey = strings.TrimSpace(space.InputRecipeKey)
	space.InputFormatKey = strings.TrimSpace(space.InputFormatKey)
	if space.InputRecipeKey == "" {
		space.InputRecipeKey = "catalogue"
	}
	if space.InputFormatKey == "" {
		space.InputFormatKey = "jpeg"
	}
	space.QueryInstruction = strings.TrimSpace(space.QueryInstruction)
	space.DocumentInstruction = strings.TrimSpace(space.DocumentInstruction)
	space.AttestationText = strings.TrimSpace(space.AttestationText)
	space.AttestationSHA256 = strings.TrimSpace(space.AttestationSHA256)
	space.AttestationImageSHA256 = strings.TrimSpace(space.AttestationImageSHA256)
	if !identifierPattern.MatchString(space.Key) || space.Version < 1 ||
		space.DisplayName == "" || len([]rune(space.DisplayName)) > 200 ||
		space.ModelID == "" || len(space.ModelID) > 300 || space.ModelRevision == "" || len(space.ModelRevision) > 300 ||
		space.Dimension < 128 || space.Dimension > 4096 || space.NativeDimension < space.Dimension || space.NativeDimension > 8192 ||
		!identifierPattern.MatchString(space.AdapterContract) || len(space.QueryInstruction) > 2000 ||
		!identifierPattern.MatchString(space.InputRecipeKey) ||
		!identifierPattern.MatchString(space.InputFormatKey) ||
		len(space.DocumentInstruction) > 2000 {
		return fmt.Errorf("embedding space %q has invalid immutable fields", providerKey+":"+space.Key)
	}
	switch kind {
	case search.ProviderOpenAIMultimodal:
		if space.AdapterContract != "carlina-openai-multimodal-v1" {
			return fmt.Errorf("embedding space %q must use adapter contract carlina-openai-multimodal-v1", providerKey+":"+space.Key)
		}
		if space.DocumentInstruction != "" {
			return fmt.Errorf("embedding space %q document_instruction must be empty for openai_multimodal", providerKey+":"+space.Key)
		}
	case search.ProviderLlamaCPP:
		// llama.cpp supports configured query and document instructions.
	default:
		if space.QueryInstruction != "" || space.DocumentInstruction != "" {
			return fmt.Errorf("embedding space %q instructions are supported only by llama.cpp and openai_multimodal adapters", providerKey+":"+space.Key)
		}
	}
	if kind == search.ProviderVertex && space.ModelID != "gemini-embedding-2" {
		return fmt.Errorf("embedding space %q must use the supported Vertex model gemini-embedding-2", providerKey+":"+space.Key)
	}
	if err := validateSpaceAttestation(providerKey, kind, *space); err != nil {
		return err
	}
	var preprocessing map[string]any
	if len(space.Preprocessing) == 0 || len(space.Preprocessing) > 65_536 ||
		json.Unmarshal(space.Preprocessing, &preprocessing) != nil || preprocessing == nil {
		return fmt.Errorf("embedding space %q preprocessing must be a bounded JSON object", providerKey+":"+space.Key)
	}
	canonical, err := json.Marshal(preprocessing)
	if err != nil {
		return fmt.Errorf("canonicalize embedding preprocessing: %w", err)
	}
	space.Preprocessing = canonical
	space.preprocessingDigest = digestBytes(canonical)
	space.definitionDigest = digestJSON(struct {
		ProviderKind           search.ProviderKind `json:"provider_kind"`
		Key                    string              `json:"key"`
		Version                int                 `json:"version"`
		ModelID                string              `json:"model_id"`
		ModelRevision          string              `json:"model_revision"`
		Dimension              int                 `json:"dimension"`
		NativeDimension        int                 `json:"native_dimension"`
		AdapterContract        string              `json:"adapter_contract"`
		PreprocessingDigest    string              `json:"preprocessing_digest"`
		InputRecipeKey         string              `json:"input_recipe_key"`
		InputFormatKey         string              `json:"input_format_key"`
		QueryInstruction       string              `json:"query_instruction"`
		DocumentInstruction    string              `json:"document_instruction"`
		AttestationText        string              `json:"attestation_text"`
		AttestationSHA256      string              `json:"attestation_sha256"`
		AttestationImageSHA256 string              `json:"attestation_image_sha256"`
	}{kind, space.Key, space.Version, space.ModelID, space.ModelRevision,
		space.Dimension, space.NativeDimension, space.AdapterContract,
		space.preprocessingDigest, space.InputRecipeKey, space.InputFormatKey,
		space.QueryInstruction, space.DocumentInstruction, space.AttestationText,
		space.AttestationSHA256, space.AttestationImageSHA256})
	return nil
}

func validateSpaceAttestation(providerKey string, kind search.ProviderKind, space SpaceConfig) error {
	identity := providerKey + ":" + space.Key
	hasText := space.AttestationText != ""
	hasDigest := space.AttestationSHA256 != ""
	hasImageDigest := space.AttestationImageSHA256 != ""
	if hasText != hasDigest || hasText != hasImageDigest {
		return fmt.Errorf("embedding space %q attestation_text, attestation_sha256, and attestation_image_sha256 must be supplied together", identity)
	}
	if (kind == search.ProviderLlamaCPP || kind == search.ProviderVertex ||
		kind == search.ProviderOpenAIMultimodal) && !hasText {
		return fmt.Errorf("embedding space %q requires an attestation for mutable %s providers", identity, kind)
	}
	if !hasText {
		return nil
	}
	if len(space.AttestationText) > 4096 || strings.ContainsRune(space.AttestationText, '\x00') {
		return fmt.Errorf("embedding space %q attestation_text must be between 1 and 4096 bytes without NUL", identity)
	}
	if !lowerSHA256Pattern.MatchString(space.AttestationSHA256) {
		return fmt.Errorf("embedding space %q attestation_sha256 must be a lowercase SHA-256 hex digest", identity)
	}
	if !lowerSHA256Pattern.MatchString(space.AttestationImageSHA256) {
		return fmt.Errorf("embedding space %q attestation_image_sha256 must be a lowercase SHA-256 hex digest", identity)
	}
	return nil
}

// definitions returns what the search tables store about a provider.
func (provider ProviderConfig) definitions() (search.ProviderDefinition, []search.SpaceDefinition) {
	capabilities, _ := json.Marshal(map[string]any{
		"image": len(provider.Spaces) != 0, "text": len(provider.Spaces) != 0, "provider_kind": provider.Kind,
	})
	spaces := make([]search.SpaceDefinition, 0, len(provider.Spaces))
	for _, space := range provider.Spaces {
		spaces = append(spaces, search.SpaceDefinition{
			ProviderKey: provider.Key, Key: space.Key, Version: space.Version,
			DisplayName: space.DisplayName, ModelID: space.ModelID,
			ModelRevision: space.ModelRevision, Dimension: space.Dimension,
			NativeDimension: space.NativeDimension, AdapterContract: space.AdapterContract,
			PreprocessingDigest: space.preprocessingDigest,
			InputRecipeKey:      space.InputRecipeKey,
			InputFormatKey:      space.InputFormatKey,
			QueryInstruction:    space.QueryInstruction,
			DocumentInstruction: space.DocumentInstruction,
			DefinitionDigest:    space.definitionDigest,
		})
	}
	return search.ProviderDefinition{
		Key: provider.Key, Kind: provider.Kind, DisplayName: provider.DisplayName,
		ConfigDigest: provider.configDigest, Capabilities: capabilities,
		RequiresDisclosure: provider.Kind != search.ProviderOwn,
	}, spaces
}

func (provider ProviderConfig) space(key string, version int) (SpaceConfig, bool) {
	for _, space := range provider.Spaces {
		if space.Key == key && space.Version == version {
			return space, true
		}
	}
	return SpaceConfig{}, false
}

func digestJSON(value any) string {
	encoded, _ := json.Marshal(value)
	return digestBytes(encoded)
}

func digestBytes(value []byte) string {
	hash := sha256.Sum256(value)
	return hex.EncodeToString(hash[:])
}

// privateCredentialIdentity hashes private adapter configuration with an
// explicit versioned domain and length framing. Callers must pass only the
// exact material retained by the adapter; the returned opaque digest is the
// only credential-derived value allowed to leave adapter construction.
func privateCredentialIdentity(domain string, components ...[]byte) string {
	hasher := sha256.New()
	_, _ = hasher.Write([]byte("carlina-gallery.embedding-provider-credential.v1\x00"))
	parts := append([][]byte{[]byte(domain)}, components...)
	var encodedLength [8]byte
	for _, part := range parts {
		binary.BigEndian.PutUint64(encodedLength[:], uint64(len(part)))
		_, _ = hasher.Write(encodedLength[:])
		_, _ = hasher.Write(part)
	}
	return hex.EncodeToString(hasher.Sum(nil))
}
