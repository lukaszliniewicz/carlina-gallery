package providers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
)

type llamaCPPAdapter struct {
	client      *http.Client
	bearer      string
	propsMutex  sync.Mutex
	cachedProps llamaPropsResponse
	hasProps    bool
}

type llamaRouterModelsResponse struct {
	Models []struct {
		Name         string   `json:"name"`
		Model        string   `json:"model"`
		Capabilities []string `json:"capabilities"`
	} `json:"models"`
}

type llamaOpenAIModelsResponse struct {
	Data []struct {
		ID   string `json:"id"`
		Meta struct {
			EmbeddingDimension int `json:"n_embd"`
			ContextSize        int `json:"n_ctx"`
		} `json:"meta"`
	} `json:"data"`
}

type llamaPropsResponse struct {
	MediaMarker string `json:"media_marker"`
	BuildInfo   string `json:"build_info"`
	Modalities  struct {
		Vision bool `json:"vision"`
	} `json:"modalities"`
}

type llamaEmbeddingRequest struct {
	Content       []llamaEmbeddingInput `json:"content"`
	NormalizeMode int                   `json:"embd_normalize"`
	CachePrompt   bool                  `json:"cache_prompt"`
}

type llamaEmbeddingInput struct {
	PromptString   string   `json:"prompt_string"`
	MultimodalData []string `json:"multimodal_data,omitempty"`
}

type llamaEmbeddingResponseItem struct {
	Index     int             `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}

func newLlamaCPPAdapter(config ProviderConfig, credential []byte) (adapter, string, error) {
	bearer, identity, err := bearerCredential(config.Kind, credential)
	if err != nil {
		return nil, "", err
	}
	return &llamaCPPAdapter{client: newProviderHTTPClient(config), bearer: bearer}, identity, nil
}

func (adapter *llamaCPPAdapter) probe(ctx context.Context, provider ProviderConfig,
	space SpaceConfig,
) (int, error) {
	var routerModels llamaRouterModelsResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodGet,
		provider.Endpoint+"/models", adapter.bearer, nil, &routerModels); err != nil {
		return 0, err
	}
	var openAIModels llamaOpenAIModelsResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodGet,
		provider.Endpoint+"/v1/models", adapter.bearer, nil, &openAIModels); err != nil {
		return 0, err
	}
	foundModel := false
	multimodal := false
	names := make([]string, 0, len(routerModels.Models))
	for _, model := range routerModels.Models {
		names = append(names, model.Name)
		if model.Name == space.ModelID || model.Model == space.ModelID {
			foundModel = true
			for _, capability := range model.Capabilities {
				multimodal = multimodal || capability == "multimodal"
			}
		}
	}
	if !foundModel {
		return 0, modelNotFound(names)
	}
	dimension := 0
	for _, model := range openAIModels.Data {
		if model.ID == space.ModelID {
			dimension = model.Meta.EmbeddingDimension
		}
	}
	props, err := adapter.props(ctx, provider, true)
	if err != nil {
		return 0, err
	}
	if !multimodal || !props.Modalities.Vision || dimension < 1 {
		return 0, &ProviderError{Code: "provider.capability_mismatch", Retryable: false,
			Err: ErrProviderUnavailable}
	}
	return dimension, nil
}

func (adapter *llamaCPPAdapter) embedImage(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, _ string, data []byte,
) ([]float32, error) {
	props, err := adapter.props(ctx, provider, false)
	if err != nil {
		return nil, err
	}
	instruction := space.DocumentInstruction
	if instruction == "" {
		instruction = "Represent the user's input."
	}
	picture := []string{base64.StdEncoding.EncodeToString(data)}
	embed := func(marker string) ([]float32, error) {
		return adapter.embed(ctx, provider, llamaEmbeddingInput{
			PromptString: llamaPrompt(instruction, marker), MultimodalData: picture,
		})
	}
	vector, err := embed(props.MediaMarker)
	// llama-server makes a new marker every time it starts, and fails to read a
	// prompt with the old one (status 500).
	var refused *ProviderError
	if errors.As(err, &refused) && (refused.HTTPStatus == http.StatusInternalServerError || refused.HTTPStatus == http.StatusBadRequest) {
		if fresh, propsErr := adapter.props(ctx, provider, true); propsErr == nil && fresh.MediaMarker != props.MediaMarker {
			return embed(fresh.MediaMarker)
		}
	}
	return vector, err
}

func (adapter *llamaCPPAdapter) embedText(ctx context.Context, provider ProviderConfig,
	space SpaceConfig, text string,
) ([]float32, error) {
	instruction := space.QueryInstruction
	if instruction == "" {
		instruction = "Retrieve images relevant to the user's query."
	}
	return adapter.embed(ctx, provider, llamaEmbeddingInput{
		PromptString: llamaPrompt(instruction, text),
	})
}

func (adapter *llamaCPPAdapter) props(ctx context.Context,
	provider ProviderConfig, fresh bool,
) (llamaPropsResponse, error) {
	adapter.propsMutex.Lock()
	if !fresh && adapter.hasProps {
		props := adapter.cachedProps
		adapter.propsMutex.Unlock()
		return props, nil
	}
	adapter.propsMutex.Unlock()
	var props llamaPropsResponse
	if err := providerJSONRequest(ctx, adapter.client, http.MethodGet,
		provider.Endpoint+"/props", adapter.bearer, nil, &props); err != nil {
		return llamaPropsResponse{}, err
	}
	if !props.Modalities.Vision || len(props.MediaMarker) < 1 || len(props.MediaMarker) > 256 ||
		strings.ContainsAny(props.MediaMarker, "\r\n\t ") {
		return llamaPropsResponse{}, &ProviderError{Code: "provider.capability_mismatch",
			Retryable: false, Err: ErrProviderResponse}
	}
	adapter.propsMutex.Lock()
	adapter.cachedProps = props
	adapter.hasProps = true
	adapter.propsMutex.Unlock()
	return props, nil
}

func (adapter *llamaCPPAdapter) embed(ctx context.Context, provider ProviderConfig,
	input llamaEmbeddingInput,
) ([]float32, error) {
	request := llamaEmbeddingRequest{
		Content:       []llamaEmbeddingInput{input},
		NormalizeMode: 2,
		CachePrompt:   false,
	}
	var response []llamaEmbeddingResponseItem
	if err := providerJSONRequest(ctx, adapter.client, http.MethodPost,
		provider.Endpoint+"/embeddings", adapter.bearer, request, &response); err != nil {
		return nil, err
	}
	if len(response) != 1 || response[0].Index != 0 {
		return nil, &ProviderError{Code: "provider.response_invalid", Retryable: false,
			Err: ErrProviderResponse}
	}
	var nested [][]float32
	if err := json.Unmarshal(response[0].Embedding, &nested); err == nil {
		if len(nested) != 1 {
			return nil, &ProviderError{Code: "provider.pooling_invalid", Retryable: false,
				Err: ErrProviderResponse}
		}
		return nested[0], nil
	}
	var flat []float32
	if err := json.Unmarshal(response[0].Embedding, &flat); err != nil || len(flat) == 0 {
		return nil, &ProviderError{Code: "provider.response_invalid", Retryable: false,
			Err: ErrProviderResponse}
	}
	return flat, nil
}

func llamaPrompt(instruction, content string) string {
	instruction = strings.TrimSpace(instruction)
	if instruction == "" {
		instruction = "Represent the user's input."
	}
	if !strings.ContainsAny(instruction[len(instruction)-1:], ".!?") {
		instruction += "."
	}
	return fmt.Sprintf("<|im_start|>system\n%s<|im_end|>\n<|im_start|>user\n%s<|im_end|>\n<|im_start|>assistant\n",
		instruction, content)
}

var _ adapter = (*llamaCPPAdapter)(nil)
