package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"
)

// DescribingModel is a model behind the interface of OpenAI that describes photos. Many
// services have this interface, and so do programs like Ollama, llama.cpp and vLLM.
type DescribingModel struct {
	ID string `json:"id"`
	// AtOnce is how many photos the model gets at the same time.
	AtOnce int `json:"at_once"`
	// AnswerTokens is how long an answer may be. Without a number, it is the usual one.
	// A server that has another name for it gets that with the extra fields.
	AnswerTokens int `json:"answer_tokens,omitempty"`
	// Extra are fields that a request needs besides those of the gallery, for example
	// {"chat_template_kwargs": {"enable_thinking": false}}.
	Extra json.RawMessage `json:"extra,omitempty"`
	// Answers is the best way in which the server keeps an answer in form.
	// MeasureDescribing finds it out.
	Answers string `json:"answers"`
}

// Ways to get an answer in the right form, the best one first.
const (
	answersBySchema = "json_schema"
	answersAsObject = "json_object"
	answersAsText   = "text"
)

const (
	maximumAtOnce     = 16
	maximumExtraBytes = 4096
	// A limit stops a model that does not find an end. The usual one leaves room for a long
	// text in a picture, or for some thoughts before the answer.
	usualAnswerTokens   = 8192
	minimumAnswerTokens = 256
	maximumAnswerTokens = 65_536
)

func (model DescribingModel) normalize() (*DescribingModel, error) {
	model.ID = strings.TrimSpace(model.ID)
	if model.ID == "" || len(model.ID) > MaximumModelNameLength {
		return nil, errors.New("a provider that describes photos needs the name of its model")
	}
	if model.AtOnce < 1 || model.AtOnce > maximumAtOnce {
		return nil, fmt.Errorf("a model can get from 1 to %d photos at once", maximumAtOnce)
	}
	if model.AnswerTokens == 0 {
		model.AnswerTokens = usualAnswerTokens
	}
	if model.AnswerTokens < minimumAnswerTokens || model.AnswerTokens > maximumAnswerTokens {
		return nil, fmt.Errorf("an answer can have from %d to %d tokens", minimumAnswerTokens, maximumAnswerTokens)
	}
	if !slices.Contains([]string{answersBySchema, answersAsObject, answersAsText}, model.Answers) {
		return nil, errors.New("it is not known how the model answers")
	}
	var extra map[string]json.RawMessage
	if len(model.Extra) > maximumExtraBytes || len(model.Extra) != 0 && json.Unmarshal(model.Extra, &extra) != nil {
		return nil, fmt.Errorf("the extra fields have to be a JSON object of at most %d bytes", maximumExtraBytes)
	}
	for _, field := range []string{"model", "messages", "response_format", "stream"} {
		if _, taken := extra[field]; taken {
			return nil, fmt.Errorf("the gallery fills in %q itself", field)
		}
	}
	if len(extra) == 0 {
		model.Extra = nil
	}
	return &model, nil
}

type chatAdapter struct {
	client *http.Client
	bearer string
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
			Refusal string `json:"refusal"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// describe asks the model about a picture, or without one if it is missing.
func (adapter *chatAdapter) describe(ctx context.Context, provider ProviderConfig, input VisionRequest) (VisionResponse, error) {
	body := map[string]any{"max_tokens": provider.Describes.AnswerTokens}
	var extra map[string]json.RawMessage
	if len(provider.Describes.Extra) != 0 {
		if err := json.Unmarshal(provider.Describes.Extra, &extra); err != nil {
			return VisionResponse{}, invalidVisionRequest()
		}
	}
	if _, named := extra["max_completion_tokens"]; named {
		delete(body, "max_tokens")
	}
	for field, value := range extra {
		body[field] = value
	}
	content := []any{map[string]any{"type": "text", "text": input.Instructions + visionCanonicalRulesPrefix + string(input.ResponseSchema)}}
	if len(input.Image) != 0 {
		content = append(content, map[string]any{"type": "image_url", "image_url": map[string]any{
			"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(input.Image),
		}})
	}
	body["model"] = provider.Describes.ID
	body["messages"] = []any{map[string]any{"role": "user", "content": content}}
	switch provider.Describes.Answers {
	case answersBySchema:
		body["response_format"] = map[string]any{"type": answersBySchema, "json_schema": map[string]any{
			"name": "answer", "strict": true, "schema": input.ResponseSchema,
		}}
	case answersAsObject:
		body["response_format"] = map[string]any{"type": answersAsObject}
	}
	var response chatResponse
	if err := providerJSONRequestWithLimitAndAuthorize(ctx, adapter.client, http.MethodPost, provider.Endpoint+"/chat/completions",
		adapter.bearer, body, &response, maximumVisionResponseBytes, input.AuthorizeEgress); err != nil {
		return VisionResponse{}, err
	}
	if len(response.Choices) == 0 {
		return VisionResponse{}, invalidVisionResponse()
	}
	switch choice := response.Choices[0]; {
	case choice.Message.Refusal != "" || choice.FinishReason == "content_filter":
		return VisionResponse{}, blockedVisionResponse()
	case choice.FinishReason == "length":
		return VisionResponse{}, &ProviderError{Code: "vision.output_truncated", Err: ErrProviderResponse}
	default:
		answer, found := objectIn(choice.Message.Content)
		if !found {
			return VisionResponse{}, invalidVisionResponse()
		}
		return VisionResponse{Components: answer}, nil
	}
}

// objectIn finds the JSON object in what a model says. Some think aloud before it, or
// put it between marks for code.
func objectIn(text string) (json.RawMessage, bool) {
	if _, after, thought := strings.Cut(text, "</think>"); thought {
		text = after
	}
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end < start || !utf8.ValidString(text) {
		return nil, false
	}
	object := json.RawMessage(text[start : end+1])
	var fields map[string]json.RawMessage
	return object, json.Unmarshal(object, &fields) == nil
}

// CheckVision asks a model for the colour of two plain pictures. Without an error, it
// sees pictures and answers in the right form.
func (registry *Registry) CheckVision(ctx context.Context, providerKey, expectedConfigDigest, modelID string) error {
	for _, one := range []struct {
		name  string
		shade color.RGBA
	}{{"red", color.RGBA{220, 20, 20, 255}}, {"blue", color.RGBA{20, 40, 220, 255}}} {
		canvas := image.NewRGBA(image.Rect(0, 0, 224, 224))
		draw.Draw(canvas, canvas.Bounds(), image.NewUniform(one.shade), image.Point{}, draw.Src)
		var picture bytes.Buffer
		if err := jpeg.Encode(&picture, canvas, nil); err != nil {
			return fmt.Errorf("make a picture for a check: %w", err)
		}
		response, err := registry.GenerateVision(ctx, providerKey, expectedConfigDigest, VisionRequest{
			ModelID: modelID, MediaType: "image/jpeg", Image: picture.Bytes(),
			Instructions: `Which colour does this picture have: red, yellow, green or blue? Answer with a JSON object that has the name of the colour as "colour".`,
			ResponseSchema: json.RawMessage(`{"type":"object","properties":{"colour":{"type":"string","enum":["red","yellow","green","blue"]}},` +
				`"required":["colour"],"additionalProperties":false}`),
		})
		if err != nil {
			return err
		}
		var answer struct {
			Colour string `json:"colour"`
		}
		if json.Unmarshal(response.Components, &answer) != nil || !strings.EqualFold(strings.TrimSpace(answer.Colour), one.name) {
			return &ProviderError{Code: "provider.capability_mismatch", Err: ErrProviderResponse}
		}
	}
	return nil
}

// MeasureDescribing tries a provider that describes photos, and finds out the best way
// to get answers in the right form. It only sends plain pictures. An answer that does
// not fit is a ProviderError; any other error means that the config or the key cannot
// be used at all.
func MeasureDescribing(ctx context.Context, config ProviderConfig, credential []byte) (ProviderConfig, error) {
	var runtime providerRuntime
	var failure error
	for _, way := range []string{answersBySchema, answersAsObject, answersAsText} {
		model := *config.Describes
		model.Answers = way
		config.Describes = &model
		registry := NewRegistry()
		if err := registry.Add(config, credential); err != nil {
			return ProviderConfig{}, err
		}
		runtime = registry.providers[config.Key]
		failure = registry.CheckVision(ctx, config.Key, runtime.config.configDigest, model.ID)
		if failure == nil {
			config.Describes = runtime.config.Describes
			return config, nil
		}
		switch ErrorCode(failure) {
		case "provider.request_rejected", "provider.remote_error", "provider.capability_mismatch", "vision.response_invalid", "vision.output_truncated":
		default: // another way would not change anything
			return ProviderConfig{}, failure
		}
	}
	switch ErrorCode(failure) {
	case "provider.request_rejected", "provider.remote_error":
		failure = runtime.chat.explain(ctx, runtime.config, failure)
	case "vision.response_invalid", "vision.output_truncated":
		failure = &ProviderError{Code: "provider.unusable_answers", Err: ErrProviderResponse}
	}
	return ProviderConfig{}, failure
}

// explain finds out why a server has refused a question: it may not have the model, not
// have this interface at this address, or have a model that sees no pictures.
func (adapter *chatAdapter) explain(ctx context.Context, provider ProviderConfig, refusal error) error {
	// Words alone come first. Some servers list a model under another name than the one to
	// which it answers.
	wordsOnly := provider
	asText := *provider.Describes
	asText.Answers = answersAsText
	wordsOnly.Describes = &asText
	_, err := adapter.describe(ctx, wordsOnly, VisionRequest{Instructions: "Answer with an empty JSON object.", ResponseSchema: json.RawMessage(`{"type":"object"}`)})
	if err == nil || ErrorCode(err) == "vision.response_invalid" {
		return &ProviderError{Code: "provider.capability_mismatch", Err: ErrProviderUnavailable}
	}
	var models openAIMultimodalModelsResponse
	err = providerJSONRequest(ctx, adapter.client, http.MethodGet, provider.Endpoint+"/models", adapter.bearer, nil, &models)
	names := make([]string, len(models.Data))
	for index, model := range models.Data {
		names[index] = model.ID
	}
	if len(names) != 0 && !slices.Contains(names, provider.Describes.ID) {
		return modelNotFound(names)
	}
	var refused *ProviderError
	if err != nil && errors.As(refusal, &refused) && refused.HTTPStatus == http.StatusNotFound {
		return &ProviderError{Code: "provider.wrong_address", HTTPStatus: refused.HTTPStatus, Err: ErrProviderUnavailable}
	}
	return refusal
}
