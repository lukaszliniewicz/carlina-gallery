package providers

import (
	"context"
	"encoding/base64"
	"net/http"
)

type openCLIPAdapter struct {
	client *http.Client
	bearer string
}

type openCLIPModelsResponse struct {
	Models []struct {
		ID        string `json:"id"`
		Revision  string `json:"revision"`
		Dimension int    `json:"dimension"`
	} `json:"models"`
}

type openCLIPEmbeddingRequest struct {
	Model    string                   `json:"model"`
	Revision string                   `json:"revision"`
	Input    []openCLIPEmbeddingInput `json:"input"`
}

type openCLIPEmbeddingInput struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
}

type openCLIPEmbeddingResponse struct {
	Model     string `json:"model"`
	Revision  string `json:"revision"`
	Dimension int    `json:"dimension"`
	Data      []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func newOpenCLIPAdapter(config ProviderConfig) (adapter, string, error) {
	bearer := ""
	var err error
	if config.APIKeyFile != "" {
		bearer, err = readSecretLine(config.APIKeyFile)
		if err != nil {
			return nil, "", err
		}
	}
	identity := bearerCredentialIdentity(config, bearer)
	return &openCLIPAdapter{client: newProviderHTTPClient(config.timeout), bearer: bearer}, identity, nil
}

func newOpenCLIPAdapterFromBearer(config ProviderConfig, material []byte) (adapter, string, error) {
	bearer, err := normalizeBearerCredentialMaterial(material)
	if err != nil {
		return nil, "", err
	}
	identity := bearerCredentialIdentityBytes(config, bearer)
	// The HTTP header API necessarily retains this one string copy for the
	// lifetime of the adapter. The mutable source buffer is wiped by
	// NewRegistryWithCredentials before it returns.
	return &openCLIPAdapter{client: newProviderHTTPClient(config.timeout), bearer: string(bearer)}, identity, nil
}

func (adapter *openCLIPAdapter) probe(ctx context.Context, provider ProviderConfig,
	space SpaceConfig,
) (int, error) {
	var response openCLIPModelsResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodGet,
		provider.Endpoint+"/v1/models", adapter.bearer, nil, &response); err != nil {
		return 0, err
	}
	for _, model := range response.Models {
		if model.ID == space.ModelID && model.Revision == space.ModelRevision {
			return model.Dimension, nil
		}
	}
	return 0, &ProviderError{Code: "provider.model_unavailable", Retryable: false,
		Err: ErrProviderUnavailable}
}

func (adapter *openCLIPAdapter) embedImage(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, mediaType string, data []byte,
) ([]float32, error) {
	return adapter.embed(ctx, provider, space, openCLIPEmbeddingInput{
		Type: "image", MediaType: mediaType, Data: base64.StdEncoding.EncodeToString(data),
	})
}

func (adapter *openCLIPAdapter) embedText(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, text string,
) ([]float32, error) {
	return adapter.embed(ctx, provider, space, openCLIPEmbeddingInput{Type: "text", Text: text})
}

func (adapter *openCLIPAdapter) embed(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, input openCLIPEmbeddingInput,
) ([]float32, error) {
	request := openCLIPEmbeddingRequest{
		Model: space.ModelID, Revision: space.ModelRevision,
		Input: []openCLIPEmbeddingInput{input},
	}
	var response openCLIPEmbeddingResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodPost,
		provider.Endpoint+"/v1/embeddings", adapter.bearer, request, &response); err != nil {
		return nil, err
	}
	if response.Model != space.ModelID || response.Revision != space.ModelRevision ||
		response.Dimension != space.NativeDimension || len(response.Data) != 1 ||
		response.Data[0].Index != 0 || len(response.Data[0].Embedding) != response.Dimension {
		return nil, &ProviderError{Code: "provider.response_invalid", Retryable: false,
			Err: ErrProviderResponse}
	}
	return response.Data[0].Embedding, nil
}

var _ adapter = (*openCLIPAdapter)(nil)
