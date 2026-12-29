package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/jpeg"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const (
	maximumVisionImageBytes    = 4 << 20
	maximumVisionOutputBytes   = 512 << 10
	maximumVisionResponseBytes = 512 << 10
	maximumVisionFieldBytes    = 65_536
	maximumVisionTokens        = 10_000_000
)

var visionModelPattern = regexp.MustCompile(`^gemini-[a-z0-9][a-z0-9.-]{0,110}$`)

type VisionRequest struct {
	ModelID         string
	MediaResolution string
	Instructions    string
	ResponseSchema  json.RawMessage
	MediaType       string
	Image           []byte
	MaxOutputTokens int
	AuthorizeEgress func(context.Context) error `json:"-"`
}

type VisionUsage struct {
	PromptTokens  int `json:"prompt_tokens"`
	OutputTokens  int `json:"output_tokens"`
	TotalTokens   int `json:"total_tokens"`
	CachedTokens  int `json:"cached_tokens"`
	ThoughtTokens int `json:"thought_tokens"`
	ImageTokens   int `json:"image_tokens,omitempty"`
}

type VisionResponse struct {
	Components   json.RawMessage `json:"-"`
	ModelVersion string          `json:"model_version,omitempty"`
	ResponseID   string          `json:"response_id,omitempty"`
	Usage        VisionUsage     `json:"usage"`
	UsageKnown   bool            `json:"usage_known"`
}

type VisionProvider struct {
	Key          string              `json:"provider_key"`
	DisplayName  string              `json:"display_name"`
	ConfigDigest string              `json:"-"`
	Kind         search.ProviderKind `json:"-"`
	// Models are the names of those that somebody can choose.
	Models []string `json:"-"`
	// AtOnce is how many photos each of them gets at the same time.
	AtOnce int `json:"-"`
	// Timeout is how long an answer may take.
	Timeout time.Duration `json:"-"`
}

// vertexVisionModels are those of Google that answer with a structure, the better one
// first.
var vertexVisionModels = []string{"gemini-3.8-flash", "gemini-3.5-flash-lite"}

const vertexVisionAtOnce = 4

type vertexVisionRequest struct {
	Contents         []vertexVisionContent        `json:"contents"`
	GenerationConfig vertexVisionGenerationConfig `json:"generationConfig"`
}

type vertexVisionContent struct {
	Role  string                  `json:"role"`
	Parts []vertexVisionInputPart `json:"parts"`
}

type vertexVisionInputPart struct {
	Text            string                       `json:"text,omitempty"`
	InlineData      *vertexVisionInlineData      `json:"inlineData,omitempty"`
	MediaResolution *vertexVisionMediaResolution `json:"mediaResolution,omitempty"`
}
type vertexVisionMediaResolution struct {
	Level string `json:"level"`
}

type vertexVisionInlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type vertexVisionGenerationConfig struct {
	MaxOutputTokens    int             `json:"maxOutputTokens"`
	ResponseMIMEType   string          `json:"responseMimeType"`
	ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
}

type vertexVisionResponse struct {
	Candidates     []vertexVisionCandidate `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata json.RawMessage `json:"usageMetadata"`
	ModelVersion  string          `json:"modelVersion"`
	ResponseID    string          `json:"responseId"`
}

type vertexVisionCandidate struct {
	Content struct {
		Parts []json.RawMessage `json:"parts"`
	} `json:"content"`
	FinishReason string `json:"finishReason"`
}

type vertexVisionUsageMetadata struct {
	PromptTokenCount        json.RawMessage `json:"promptTokenCount"`
	CandidatesTokenCount    json.RawMessage `json:"candidatesTokenCount"`
	TotalTokenCount         json.RawMessage `json:"totalTokenCount"`
	CachedContentTokenCount json.RawMessage `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      json.RawMessage `json:"thoughtsTokenCount"`
	PromptTokensDetails     json.RawMessage `json:"promptTokensDetails"`
}

type vertexVisionPromptTokenDetail struct {
	Modality   string          `json:"modality"`
	TokenCount json.RawMessage `json:"tokenCount"`
}

// VisionProviders returns the providers that can describe photos.
func (registry *Registry) VisionProviders() []VisionProvider {
	providers := make([]VisionProvider, 0)
	for _, runtime := range registry.providers {
		provider := VisionProvider{
			Key: runtime.config.Key, DisplayName: runtime.config.DisplayName, ConfigDigest: runtime.config.configDigest,
			Kind: runtime.config.Kind, Models: vertexVisionModels, AtOnce: vertexVisionAtOnce, Timeout: runtime.config.timeout,
		}
		if model := runtime.config.Describes; model != nil {
			provider.Models, provider.AtOnce = []string{model.ID}, model.AtOnce
		} else if provider.Kind != search.ProviderVertex {
			continue
		}
		providers = append(providers, provider)
	}
	sort.Slice(providers, func(left, right int) bool {
		return providers[left].Key < providers[right].Key
	})
	return providers
}

func (registry *Registry) GenerateVision(ctx context.Context, providerKey, expectedConfigDigest string,
	input VisionRequest,
) (VisionResponse, error) {
	runtime, exists := registry.providers[providerKey]
	if !exists || runtime.config.Kind != search.ProviderVertex && runtime.chat == nil {
		return VisionResponse{}, &ProviderError{Code: "provider.not_configured", Retryable: false,
			Err: ErrProviderNotConfigured}
	}
	if expectedConfigDigest == "" || expectedConfigDigest != runtime.config.configDigest {
		return VisionResponse{}, &ProviderError{Code: "provider.config_mismatch", Retryable: false,
			Err: ErrProviderConfigMismatch}
	}
	if runtime.chat != nil {
		if _, err := validateVisionRequest(runtime.config, input); err != nil {
			return VisionResponse{}, err
		}
		return runtime.chat.describe(ctx, runtime.config, input)
	}
	adapter, ok := runtime.adapter.(*vertexAdapter)
	if !ok {
		return VisionResponse{}, &ProviderError{Code: "provider.not_configured", Retryable: false,
			Err: ErrProviderNotConfigured}
	}
	if runtime.config.Location != "global" || runtime.config.Endpoint != "" {
		return VisionResponse{}, &ProviderError{Code: "provider.config_invalid", Retryable: false,
			Err: ErrProviderUnavailable}
	}

	validated, err := validateVisionRequest(runtime.config, input)
	if err != nil {
		return VisionResponse{}, err
	}
	token, err := adapter.accessToken(ctx)
	if err != nil {
		return VisionResponse{}, err
	}

	requestBody := vertexVisionRequest{
		Contents: []vertexVisionContent{{
			Role: "user",
			Parts: []vertexVisionInputPart{
				{Text: input.Instructions + visionCanonicalRulesPrefix + string(input.ResponseSchema)},
				{InlineData: &vertexVisionInlineData{
					MIMEType: "image/jpeg", Data: base64.StdEncoding.EncodeToString(input.Image),
				}, MediaResolution: &vertexVisionMediaResolution{Level: validated.mediaResolution}},
			},
		}},
		GenerationConfig: vertexVisionGenerationConfig{
			MaxOutputTokens:    validated.maxOutputTokens,
			ResponseMIMEType:   "application/json",
			ResponseJSONSchema: validated.responseSchema,
		},
	}
	endpoint := "https://aiplatform.googleapis.com/v1/projects/" +
		url.PathEscape(adapter.credential.ProjectID) + "/locations/global/publishers/google/models/" +
		url.PathEscape(input.ModelID) + ":generateContent"
	var response vertexVisionResponse
	if err := providerJSONRequestWithLimitAndAuthorize(ctx, adapter.client, http.MethodPost, endpoint,
		token, requestBody, &response, maximumVisionResponseBytes, input.AuthorizeEgress); err != nil {
		var providerError *ProviderError
		if errors.As(err, &providerError) && providerError.Code == "provider.response_invalid" {
			return VisionResponse{}, invalidVisionResponse()
		}
		return VisionResponse{}, err
	}
	return parseVertexVisionResponse(response)
}

type validatedVisionRequest struct {
	mediaResolution string
	maxOutputTokens int
	responseSchema  json.RawMessage
}

const visionCanonicalRulesPrefix = "\nFull response rules (validated locally):\n"

func validateVisionRequest(provider ProviderConfig, input VisionRequest) (validatedVisionRequest, error) {
	if len(input.Instructions)+len(visionCanonicalRulesPrefix)+len(input.ResponseSchema) > maximumVisionFieldBytes {
		return validatedVisionRequest{}, invalidVisionRequest()
	}
	known := len(input.ModelID) <= 128 && visionModelPattern.MatchString(input.ModelID)
	if provider.Describes != nil {
		known = input.ModelID == provider.Describes.ID
	}
	if !known || len(input.Instructions) < 1 || len(input.Instructions) > maximumVisionFieldBytes ||
		!utf8.ValidString(input.Instructions) {
		return validatedVisionRequest{}, invalidVisionRequest()
	}
	resolution := strings.ToLower(input.MediaResolution)
	if resolution == "" {
		resolution = "high"
	}
	switch resolution {
	case "low", "medium", "high":
	default:
		return validatedVisionRequest{}, invalidVisionRequest()
	}
	maxOutputTokens := input.MaxOutputTokens
	if maxOutputTokens == 0 {
		maxOutputTokens = 4096
	}
	if maxOutputTokens < 256 || maxOutputTokens > 8192 {
		return validatedVisionRequest{}, invalidVisionRequest()
	}
	schema, err := validatedVisionSchema(input.ResponseSchema)
	if err != nil {
		return validatedVisionRequest{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(input.MediaType), "image/jpeg") || len(input.Image) < 1 {
		return validatedVisionRequest{}, invalidVisionRequest()
	}
	maximumImageBytes := int64(maximumVisionImageBytes)
	if provider.MaxImageBytes < maximumImageBytes {
		maximumImageBytes = provider.MaxImageBytes
	}
	if maximumImageBytes < 1 || int64(len(input.Image)) > maximumImageBytes {
		return validatedVisionRequest{}, invalidVisionRequest()
	}
	dimensions, err := jpeg.DecodeConfig(bytes.NewReader(input.Image))
	if err != nil || dimensions.Width < 1 || dimensions.Height < 1 ||
		dimensions.Width > 2560 || dimensions.Height > 2560 ||
		int64(dimensions.Width)*int64(dimensions.Height) > 6_553_600 {
		return validatedVisionRequest{}, invalidVisionRequest()
	}
	return validatedVisionRequest{
		mediaResolution: "MEDIA_RESOLUTION_" + strings.ToUpper(resolution),
		maxOutputTokens: maxOutputTokens,
		responseSchema:  schema,
	}, nil
}

func invalidVisionRequest() error {
	return &ProviderError{Code: "vision.request_invalid", Retryable: false,
		Err: errors.New("vision request is outside supported bounds")}
}

func parseVertexVisionResponse(response vertexVisionResponse) (VisionResponse, error) {
	safe := VisionResponse{
		ModelVersion: boundedVisionMetadata(response.ModelVersion),
		ResponseID:   boundedVisionMetadata(response.ResponseID),
	}
	usage, usageKnown, usageValid := visionUsage(response.UsageMetadata)
	if !usageValid {
		return safe, invalidVisionResponse()
	}
	safe.Usage = usage
	safe.UsageKnown = usageKnown

	if blockReason := response.PromptFeedback.BlockReason; blockReason != "" &&
		blockReason != "BLOCK_REASON_UNSPECIFIED" {
		return safe, blockedVisionResponse()
	}
	if len(response.Candidates) != 1 {
		return safe, invalidVisionResponse()
	}
	candidate := response.Candidates[0]
	switch candidate.FinishReason {
	case "STOP":
	case "MAX_TOKENS":
		return safe, &ProviderError{Code: "vision.output_truncated", Retryable: false,
			Err: ErrProviderResponse}
	case "SAFETY", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "RECITATION", "IMAGE_SAFETY":
		return safe, blockedVisionResponse()
	default:
		return safe, invalidVisionResponse()
	}

	var content strings.Builder
	if len(candidate.Content.Parts) == 0 {
		return safe, invalidVisionResponse()
	}
	for _, rawPart := range candidate.Content.Parts {
		var part map[string]json.RawMessage
		if err := json.Unmarshal(rawPart, &part); err != nil || part == nil {
			return safe, invalidVisionResponse()
		}
		var thought bool
		if rawThought, exists := part["thought"]; exists {
			if err := json.Unmarshal(rawThought, &thought); err != nil {
				return safe, invalidVisionResponse()
			}
		}
		if thought {
			continue
		}
		for name := range part {
			if name != "text" && name != "thought" && name != "thoughtSignature" {
				return safe, invalidVisionResponse()
			}
		}
		rawText, exists := part["text"]
		if !exists {
			return safe, invalidVisionResponse()
		}
		var text string
		if err := json.Unmarshal(rawText, &text); err != nil {
			return safe, invalidVisionResponse()
		}
		content.WriteString(text)
		if content.Len() > maximumVisionOutputBytes {
			return safe, invalidVisionResponse()
		}
	}
	encodedComponents := []byte(content.String())
	if len(encodedComponents) == 0 || !utf8.Valid(encodedComponents) || !json.Valid(encodedComponents) {
		return safe, invalidVisionResponse()
	}
	var components map[string]json.RawMessage
	if err := json.Unmarshal(encodedComponents, &components); err != nil || components == nil {
		return safe, invalidVisionResponse()
	}
	safe.Components = json.RawMessage(append([]byte(nil), encodedComponents...))
	return safe, nil
}

func visionUsage(raw json.RawMessage) (VisionUsage, bool, bool) {
	if len(raw) == 0 {
		return VisionUsage{}, false, true
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return VisionUsage{}, false, true
	}
	if trimmed[0] != '{' {
		return VisionUsage{}, false, false
	}
	var metadata vertexVisionUsageMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return VisionUsage{}, false, false
	}
	var counts [5]int64
	promptKnown, totalKnown := false, false
	for index, rawCount := range []json.RawMessage{
		metadata.PromptTokenCount, metadata.CandidatesTokenCount, metadata.TotalTokenCount,
		metadata.CachedContentTokenCount, metadata.ThoughtsTokenCount,
	} {
		count, present, valid := parseVisionTokenCount(rawCount)
		if !valid {
			return VisionUsage{}, false, false
		}
		if count < 0 || count > maximumVisionTokens {
			return VisionUsage{}, false, false
		}
		counts[index] = count
		if index == 0 {
			promptKnown = present
		}
		if index == 2 {
			totalKnown = present
		}
	}
	var details []vertexVisionPromptTokenDetail
	if len(metadata.PromptTokensDetails) > 0 {
		trimmedDetails := bytes.TrimSpace(metadata.PromptTokensDetails)
		if len(trimmedDetails) == 0 || trimmedDetails[0] != '[' ||
			json.Unmarshal(metadata.PromptTokensDetails, &details) != nil {
			return VisionUsage{}, false, false
		}
	}
	var imageTokens int64
	for _, detail := range details {
		tokenCount, _, valid := parseVisionTokenCount(detail.TokenCount)
		if !valid || tokenCount < 0 || tokenCount > maximumVisionTokens {
			return VisionUsage{}, false, false
		}
		if strings.EqualFold(detail.Modality, "IMAGE") {
			imageTokens += tokenCount
			if imageTokens > maximumVisionTokens {
				return VisionUsage{}, false, false
			}
		}
	}
	return VisionUsage{
		PromptTokens: int(counts[0]), OutputTokens: int(counts[1]),
		TotalTokens: int(counts[2]), CachedTokens: int(counts[3]),
		ThoughtTokens: int(counts[4]), ImageTokens: int(imageTokens),
	}, promptKnown && totalKnown, true
}

func parseVisionTokenCount(raw json.RawMessage) (int64, bool, bool) {
	if len(raw) == 0 {
		return 0, false, true
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return 0, false, false
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return 0, false, true
	}
	if trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9') {
		return 0, false, false
	}
	var count int64
	if err := json.Unmarshal(trimmed, &count); err != nil {
		return 0, false, false
	}
	return count, true, true
}

func boundedVisionMetadata(value string) string {
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > 200 {
		return ""
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return ""
		}
	}
	return value
}

func invalidVisionResponse() error {
	return &ProviderError{Code: "vision.response_invalid", Retryable: false, Err: ErrProviderResponse}
}

func blockedVisionResponse() error {
	return &ProviderError{Code: "vision.blocked", Retryable: false,
		Err: errors.New("vision response was blocked")}
}
