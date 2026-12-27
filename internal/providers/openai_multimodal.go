package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

type openAIMultimodalAdapter struct {
	client *http.Client
	bearer string
}

type openAIMultimodalModelsResponse struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

type openAIMultimodalEmbeddingRequest struct {
	Model          string                           `json:"model"`
	EncodingFormat string                           `json:"encoding_format"`
	CachePrompt    bool                             `json:"cache_prompt"`
	Input          []openAIMultimodalEmbeddingInput `json:"input"`
}

type openAIMultimodalEmbeddingInput struct {
	Content []openAIMultimodalEmbeddingContent `json:"content"`
}

type openAIMultimodalEmbeddingContent struct {
	Type     string                             `json:"type"`
	Text     string                             `json:"text,omitempty"`
	ImageURL *openAIMultimodalEmbeddingImageURL `json:"image_url,omitempty"`
}

type openAIMultimodalEmbeddingImageURL struct {
	URL string `json:"url"`
}

type openAIMultimodalEmbeddingResponse struct {
	Model json.RawMessage `json:"model"`
	Data  []struct {
		Index     *int      `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func newOpenAIMultimodalAdapter(config ProviderConfig) (adapter, string, error) {
	bearer := ""
	var err error
	if config.APIKeyFile != "" {
		var material []byte
		material, err = readProviderBearerFileWithMinimum(config.APIKeyFile, 0o007, 1)
		if err != nil {
			return nil, "", err
		}
		bearer = string(material)
		clear(material)
	}
	identity := bearerCredentialIdentity(config, bearer)
	return &openAIMultimodalAdapter{client: newProviderHTTPClient(config.timeout), bearer: bearer}, identity, nil
}

func newOpenAIMultimodalAdapterFromBearer(config ProviderConfig, material []byte) (adapter, string, error) {
	bearer, err := normalizeBearerCredentialMaterialWithMinimum(material, 1)
	if err != nil {
		return nil, "", err
	}
	identity := bearerCredentialIdentityBytes(config, bearer)
	// The HTTP header API necessarily retains this one string copy for the
	// lifetime of the adapter. NewRegistryWithCredentials wipes the borrowed
	// mutable source buffer before it returns.
	return &openAIMultimodalAdapter{client: newProviderHTTPClient(config.timeout), bearer: string(bearer)}, identity, nil
}

func (adapter *openAIMultimodalAdapter) probe(ctx context.Context, provider ProviderConfig,
	space SpaceConfig,
) (int, error) {
	var response openAIMultimodalModelsResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodGet,
		provider.Endpoint+"/v1/models", adapter.bearer, nil, &response); err != nil {
		return 0, err
	}
	matches := 0
	for _, model := range response.Data {
		if model.ID == space.ModelID {
			matches++
		}
	}
	if matches != 1 {
		return 0, &ProviderError{Code: "provider.model_unavailable", Retryable: false,
			Err: ErrProviderUnavailable}
	}
	// OpenAI-compatible /v1/models responses do not reliably expose the actual
	// embedding width. Registry attestation validates vectors against this
	// configured value, so do not infer it from optional model metadata.
	return space.NativeDimension, nil
}

func (adapter *openAIMultimodalAdapter) embedImage(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, mediaType string, data []byte,
) ([]float32, error) {
	return adapter.embed(ctx, provider, space, openAIMultimodalEmbeddingContent{
		Type: "image_url",
		ImageURL: &openAIMultimodalEmbeddingImageURL{
			URL: "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data),
		},
	})
}

func (adapter *openAIMultimodalAdapter) embedText(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, text string,
) ([]float32, error) {
	prefix := strings.TrimSpace(space.QueryInstruction)
	if prefix != "" {
		text = prefix + " " + text
	}
	return adapter.embed(ctx, provider, space, openAIMultimodalEmbeddingContent{
		Type: "text",
		Text: text,
	})
}

func (adapter *openAIMultimodalAdapter) embed(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, content openAIMultimodalEmbeddingContent,
) ([]float32, error) {
	request := openAIMultimodalEmbeddingRequest{
		Model: space.ModelID, EncodingFormat: "float", CachePrompt: false,
		Input: []openAIMultimodalEmbeddingInput{{Content: []openAIMultimodalEmbeddingContent{content}}},
	}
	var response openAIMultimodalEmbeddingResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodPost,
		provider.Endpoint+"/v1/embeddings", adapter.bearer, request, &response); err != nil {
		return nil, err
	}
	if len(response.Model) > 0 {
		var model string
		if err := json.Unmarshal(response.Model, &model); err != nil || model != space.ModelID {
			return nil, invalidOpenAIMultimodalResponse()
		}
	}
	if len(response.Data) != 1 || response.Data[0].Index == nil || *response.Data[0].Index != 0 || len(response.Data[0].Embedding) == 0 {
		return nil, invalidOpenAIMultimodalResponse()
	}
	return response.Data[0].Embedding, nil
}

func invalidOpenAIMultimodalResponse() error {
	return &ProviderError{Code: "provider.response_invalid", Retryable: false,
		Err: ErrProviderResponse}
}

var _ adapter = (*openAIMultimodalAdapter)(nil)
