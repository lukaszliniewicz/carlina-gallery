package providers

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const maximumManifestBytes = 1 << 20

var (
	manifestIdentifierPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	lowerSHA256Pattern        = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type Manifest struct {
	Version    int              `json:"version"`
	Generation int64            `json:"generation"`
	Providers  []ProviderConfig `json:"providers"`
}

type ProviderConfig struct {
	Key            string              `json:"key"`
	Kind           search.ProviderKind `json:"kind"`
	DisplayName    string              `json:"display_name"`
	Endpoint       string              `json:"endpoint,omitempty"`
	APIKeyFile     string              `json:"api_key_file,omitempty"`
	CredentialFile string              `json:"credential_file,omitempty"`
	Location       string              `json:"location,omitempty"`
	RequestTimeout string              `json:"request_timeout,omitempty"`
	MaxImageBytes  int64               `json:"max_image_bytes,omitempty"`
	Spaces         []SpaceConfig       `json:"spaces"`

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
	AttestationText        string `json:"attestation_text,omitempty"`
	AttestationSHA256      string `json:"attestation_sha256,omitempty"`
	AttestationImageSHA256 string `json:"attestation_image_sha256,omitempty"`

	preprocessingDigest string
	definitionDigest    string
}

func LoadManifest(path string) (Manifest, error) {
	path = filepath.Clean(strings.TrimSpace(path))
	if path == "" || path == "." {
		return Manifest{}, fmt.Errorf("embedding provider manifest path is required")
	}
	pathInfo, err := os.Lstat(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("open embedding provider manifest: %w", err)
	}
	if !pathInfo.Mode().IsRegular() || pathInfo.Size() < 2 || pathInfo.Size() > maximumManifestBytes {
		return Manifest{}, fmt.Errorf("embedding provider manifest must be a regular file between 2 bytes and 1 MiB")
	}
	file, info, err := openProviderRegularReference(path, pathInfo)
	if err != nil {
		if errors.Is(err, errProviderReferenceNotRegular) {
			return Manifest{}, fmt.Errorf("embedding provider manifest must be a regular file between 2 bytes and 1 MiB")
		}
		if errors.Is(err, errProviderReferenceChanged) {
			return Manifest{}, fmt.Errorf("embedding provider manifest changed while opening")
		}
		return Manifest{}, fmt.Errorf("open embedding provider manifest: %w", err)
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Size() < 2 || info.Size() > maximumManifestBytes {
		return Manifest{}, fmt.Errorf("embedding provider manifest must be a regular file between 2 bytes and 1 MiB")
	}
	decoder := json.NewDecoder(&limitedReader{reader: file, remaining: maximumManifestBytes})
	decoder.DisallowUnknownFields()
	var manifest Manifest
	if err := decoder.Decode(&manifest); err != nil {
		return Manifest{}, fmt.Errorf("decode embedding provider manifest: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Manifest{}, fmt.Errorf("embedding provider manifest must contain one JSON object")
	}
	return normalizeManifest(manifest)
}

func normalizeManifest(manifest Manifest) (Manifest, error) {
	return normalizeManifestForCredentialSource(manifest, false)
}

// normalizeRuntimeManifest prepares provider definitions supplied by the
// database resolver. Runtime credentials are already loaded into memory, so
// credential file references are neither required nor part of the resolved
// configuration identity.
func normalizeRuntimeManifest(manifest Manifest) (Manifest, error) {
	return normalizeManifestForCredentialSource(manifest, true)
}

// NormalizeRuntimeManifest applies the same bounded provider and space rules
// used by the database resolver without opening files, constructing adapters,
// or reading credentials. Runtime configuration staging uses this narrow seam
// to reject invalid transport/profile edits before they become immutable.
func NormalizeRuntimeManifest(manifest Manifest) (Manifest, error) {
	return normalizeRuntimeManifest(manifest)
}

func normalizeManifestForCredentialSource(manifest Manifest, inMemoryCredentials bool) (Manifest, error) {
	if manifest.Version != 1 {
		return Manifest{}, fmt.Errorf("embedding provider manifest version must be 1")
	}
	if manifest.Generation < 1 {
		return Manifest{}, fmt.Errorf("embedding provider manifest generation must be positive")
	}
	if len(manifest.Providers) < 1 || len(manifest.Providers) > 32 {
		return Manifest{}, fmt.Errorf("embedding provider manifest must define between 1 and 32 providers")
	}
	providerKeys := make(map[string]struct{}, len(manifest.Providers))
	spaceIdentities := make(map[string]struct{})
	for providerIndex := range manifest.Providers {
		provider := &manifest.Providers[providerIndex]
		provider.Key = strings.TrimSpace(provider.Key)
		provider.DisplayName = strings.TrimSpace(provider.DisplayName)
		provider.Endpoint = strings.TrimSuffix(strings.TrimSpace(provider.Endpoint), "/")
		provider.APIKeyFile = cleanSecretReference(provider.APIKeyFile)
		provider.CredentialFile = cleanSecretReference(provider.CredentialFile)
		provider.Location = strings.TrimSpace(provider.Location)
		if provider.Kind == search.ProviderVertex && provider.Location == "" {
			provider.Location = "global"
		}
		if !manifestIdentifierPattern.MatchString(provider.Key) || provider.DisplayName == "" ||
			len([]rune(provider.DisplayName)) > 200 {
			return Manifest{}, fmt.Errorf("embedding provider %d has an invalid key or display name", providerIndex)
		}
		if _, duplicate := providerKeys[provider.Key]; duplicate {
			return Manifest{}, fmt.Errorf("embedding provider key %q is duplicated", provider.Key)
		}
		providerKeys[provider.Key] = struct{}{}
		if provider.RequestTimeout == "" {
			provider.RequestTimeout = "60s"
		}
		timeout, err := time.ParseDuration(provider.RequestTimeout)
		if err != nil || timeout < time.Second || timeout > 5*time.Minute {
			return Manifest{}, fmt.Errorf("embedding provider %q request_timeout must be between 1s and 5m", provider.Key)
		}
		provider.timeout = timeout
		if provider.MaxImageBytes == 0 {
			provider.MaxImageBytes = 16 << 20
		}
		if provider.MaxImageBytes < 64<<10 || provider.MaxImageBytes > 64<<20 {
			return Manifest{}, fmt.Errorf("embedding provider %q max_image_bytes must be between 64 KiB and 64 MiB", provider.Key)
		}
		if err := validateProviderTransport(*provider, inMemoryCredentials); err != nil {
			return Manifest{}, err
		}
		if len(provider.Spaces) < 1 || len(provider.Spaces) > 32 {
			return Manifest{}, fmt.Errorf("embedding provider %q must define between 1 and 32 spaces", provider.Key)
		}
		for spaceIndex := range provider.Spaces {
			space := &provider.Spaces[spaceIndex]
			if err := normalizeSpace(provider.Key, provider.Kind, space); err != nil {
				return Manifest{}, err
			}
			identity := provider.Key + ":" + space.Key + ":" + fmt.Sprint(space.Version)
			if _, duplicate := spaceIdentities[identity]; duplicate {
				return Manifest{}, fmt.Errorf("embedding space %q is duplicated", identity)
			}
			spaceIdentities[identity] = struct{}{}
		}
		if inMemoryCredentials {
			// The database resolver constructs this identity from resolved
			// transport fields only, then NewRegistryWithCredentials binds it
			// to the exact loaded secret bytes. Do not add file references here:
			// they are host-local source hints, not runtime configuration.
			provider.configDigest = runtimeProviderConfigDigest(*provider)
			continue
		}
		// The manifest path remains legacy import compatibility. Its digest
		// deliberately includes file references until the file manifest is
		// removed from runtime construction in a later cutover slice.
		provider.configDigest = digestJSON(struct {
			Key            string              `json:"key"`
			Kind           search.ProviderKind `json:"kind"`
			Endpoint       string              `json:"endpoint,omitempty"`
			APIKeyFile     string              `json:"api_key_file,omitempty"`
			CredentialFile string              `json:"credential_file,omitempty"`
			Location       string              `json:"location,omitempty"`
			RequestTimeout string              `json:"request_timeout"`
			MaxImageBytes  int64               `json:"max_image_bytes"`
		}{provider.Key, provider.Kind, provider.Endpoint, provider.APIKeyFile,
			provider.CredentialFile, provider.Location, provider.RequestTimeout,
			provider.MaxImageBytes})
	}
	return manifest, nil
}

func runtimeProviderConfigDigest(provider ProviderConfig) string {
	return digestJSON(struct {
		Key            string              `json:"key"`
		Kind           search.ProviderKind `json:"kind"`
		Endpoint       string              `json:"endpoint,omitempty"`
		Location       string              `json:"location,omitempty"`
		RequestTimeout string              `json:"request_timeout"`
		MaxImageBytes  int64               `json:"max_image_bytes"`
	}{provider.Key, provider.Kind, provider.Endpoint, provider.Location,
		provider.RequestTimeout, provider.MaxImageBytes})
}

func validateProviderTransport(provider ProviderConfig, inMemoryCredentials bool) error {
	for _, reference := range []string{provider.APIKeyFile, provider.CredentialFile} {
		if reference != "" && !filepath.IsAbs(reference) {
			return fmt.Errorf("embedding provider %q secret references must be absolute paths", provider.Key)
		}
	}
	switch provider.Kind {
	case search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal:
		if provider.Endpoint == "" || provider.CredentialFile != "" || provider.Location != "" {
			return fmt.Errorf("embedding provider %q has invalid HTTP adapter fields", provider.Key)
		}
		if err := validateInternalEndpoint(provider.Endpoint); err != nil {
			return fmt.Errorf("embedding provider %q endpoint: %w", provider.Key, err)
		}
		if provider.Kind == search.ProviderLlamaCPP || provider.Kind == search.ProviderOpenAIMultimodal {
			endpoint, _ := url.Parse(provider.Endpoint) // Already parsed above.
			address := net.ParseIP(endpoint.Hostname())
			if address == nil || !address.IsLoopback() {
				return fmt.Errorf("embedding provider %q requires a literal loopback origin or private tunnel until remote disclosure scopes are implemented", provider.Key)
			}
		}
	case search.ProviderVertex:
		if provider.Endpoint != "" || provider.APIKeyFile != "" ||
			(!inMemoryCredentials && provider.CredentialFile == "") {
			return fmt.Errorf("Vertex provider %q requires only credential_file and location transport fields", provider.Key)
		}
		if provider.Location != "global" {
			return fmt.Errorf("Vertex provider %q must use global for gemini-embedding-2", provider.Key)
		}
	default:
		return fmt.Errorf("embedding provider %q has unsupported kind %q", provider.Key, provider.Kind)
	}
	return nil
}

func validateInternalEndpoint(value string) error {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return fmt.Errorf("must be an HTTP(S) origin without credentials, path, query, or fragment")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("must use http or https")
	}
	if parsed.Scheme == "http" {
		host := parsed.Hostname()
		address := net.ParseIP(host)
		if host != "localhost" && (address == nil || !address.IsLoopback()) {
			return fmt.Errorf("unencrypted HTTP is permitted only on loopback; use TLS or a private tunnel")
		}
	}
	return nil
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
	if !manifestIdentifierPattern.MatchString(space.Key) || space.Version < 1 ||
		space.DisplayName == "" || len([]rune(space.DisplayName)) > 200 ||
		space.ModelID == "" || len(space.ModelID) > 300 || space.ModelRevision == "" || len(space.ModelRevision) > 300 ||
		space.Dimension < 128 || space.Dimension > 4096 || space.NativeDimension < space.Dimension || space.NativeDimension > 8192 ||
		!manifestIdentifierPattern.MatchString(space.AdapterContract) || len(space.QueryInstruction) > 2000 ||
		!manifestIdentifierPattern.MatchString(space.InputRecipeKey) ||
		!manifestIdentifierPattern.MatchString(space.InputFormatKey) ||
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

func (manifest Manifest) Definitions() (int64, []search.ProviderDefinition, []search.SpaceDefinition) {
	providers := make([]search.ProviderDefinition, 0, len(manifest.Providers))
	spaces := make([]search.SpaceDefinition, 0)
	for _, provider := range manifest.Providers {
		capabilities, _ := json.Marshal(map[string]any{
			"image": true, "text": true, "provider_kind": provider.Kind,
		})
		providers = append(providers, search.ProviderDefinition{
			Key: provider.Key, Kind: provider.Kind, DisplayName: provider.DisplayName,
			ConfigDigest: provider.configDigest, Capabilities: capabilities,
			RequiresDisclosure: embeddingProviderRequiresDisclosure(provider),
		})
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
	}
	return manifest.Generation, providers, spaces
}

func (provider ProviderConfig) space(key string, version int) (SpaceConfig, bool) {
	for _, space := range provider.Spaces {
		if space.Key == key && space.Version == version {
			return space, true
		}
	}
	return SpaceConfig{}, false
}

func cleanSecretReference(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	return filepath.Clean(value)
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

func credentialBoundProviderDigest(manifestDigest, credentialIdentity string) string {
	return privateCredentialIdentity("provider-config", []byte(manifestDigest), []byte(credentialIdentity))
}

// Small local equivalents keep manifest parsing bounded without retaining a
// second complete copy of the secret-reference document in memory.
type limitedReader struct {
	reader    *os.File
	remaining int64
}

func (reader *limitedReader) Read(buffer []byte) (int, error) {
	if reader.remaining <= 0 {
		return 0, fmt.Errorf("embedding provider manifest exceeds 1 MiB")
	}
	if int64(len(buffer)) > reader.remaining {
		buffer = buffer[:reader.remaining]
	}
	count, err := reader.reader.Read(buffer)
	reader.remaining -= int64(count)
	return count, err
}

// A provider name is never evidence of where bytes go. Only a validated literal
// loopback OpenCLIP origin is local processing; localhost/DNS is not sufficient.
func embeddingProviderRequiresDisclosure(provider ProviderConfig) bool {
	if provider.Kind != search.ProviderOpenCLIP || validateInternalEndpoint(provider.Endpoint) != nil {
		return true
	}
	endpoint, err := url.Parse(provider.Endpoint)
	if err != nil {
		return true
	}
	address := net.ParseIP(endpoint.Hostname())
	return address == nil || !address.IsLoopback()
}
