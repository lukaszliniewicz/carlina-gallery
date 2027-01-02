package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// JudgingModel is a model that says how well a photo fits some words. It looks again at
// the best results of a search.
type JudgingModel struct {
	ID string `json:"id"`
	// AtOnce is how many photos the model gets at the same time.
	AtOnce int `json:"at_once"`
	// Asks is the way to ask that the server understands. MeasureJudging finds it out.
	Asks string `json:"asks"`
}

// Ways to ask, the best one first.
const (
	// asksForDecision is the interface for models that decide, such as d1-2B and d3-mini.
	asksForDecision = "systemone"
	// asksForWord is for every other model that sees pictures. What counts is how likely
	// a "yes" is, and not only whether the model says it.
	asksForWord = "yes_or_no"
	// asksForWordAtOnce is the same for a model that would think before the answer.
	asksForWordAtOnce = "yes_or_no_at_once"
)

// UsualJudgingAtOnce keeps a graphics card busy while the next photo is on its way. It is
// not more, because llama-server always goes on with the first of its places that has
// work: with four, the first photos of a search waited until the last ones were done.
const UsualJudgingAtOnce = 2

func (model JudgingModel) normalize() (*JudgingModel, error) {
	model.ID = strings.TrimSpace(model.ID)
	if model.ID == "" || len(model.ID) > MaximumModelNameLength {
		return nil, errors.New("a provider for a second look needs the name of its model")
	}
	if model.AtOnce < 1 || model.AtOnce > maximumAtOnce {
		return nil, fmt.Errorf("a model can get from 1 to %d photos at once", maximumAtOnce)
	}
	if !slices.Contains([]string{asksForDecision, asksForWord, asksForWordAtOnce}, model.Asks) {
		return nil, errors.New("it is not known how to ask the model")
	}
	return &model, nil
}

// Judge is a connected model for a second look.
type Judge struct {
	Key         string
	DisplayName string
	// Model is its name on the server.
	Model        string
	ConfigDigest string
	AtOnce       int
	Speed        *Speed
}

// Judges returns the models that can look again at the results of a search.
func (registry *Registry) Judges() []Judge {
	judges := []Judge{}
	for _, runtime := range registry.providers {
		if model := runtime.config.Judges; model != nil {
			judges = append(judges, Judge{
				Key: runtime.config.Key, DisplayName: runtime.config.DisplayName, Model: model.ID, ConfigDigest: runtime.config.configDigest,
				AtOnce: model.AtOnce, Speed: runtime.config.Speed,
			})
		}
	}
	sort.Slice(judges, func(left, right int) bool { return judges[left].Key < judges[right].Key })
	return judges
}

// Judge says how likely a picture, a JPEG, is what somebody means with some words, from
// 0 to 1. Right before the picture leaves, authorize can still refuse it.
func (registry *Registry) Judge(ctx context.Context, providerKey, expectedConfigDigest, words string, picture []byte,
	authorize func(context.Context) error,
) (float64, error) {
	runtime, exists := registry.providers[providerKey]
	if !exists || runtime.judge == nil {
		return 0, &ProviderError{Code: "provider.not_configured", Err: ErrProviderNotConfigured}
	}
	if expectedConfigDigest == "" || expectedConfigDigest != runtime.config.configDigest {
		return 0, &ProviderError{Code: "provider.config_mismatch", Err: ErrProviderConfigMismatch}
	}
	if len(picture) == 0 || int64(len(picture)) > runtime.config.MaxImageBytes {
		return 0, &ProviderError{Code: "provider.image_size", Err: errors.New("the picture is empty or too large")}
	}
	return runtime.judge.ask(ctx, runtime.config, words, picture, authorize)
}

type judgeAdapter struct {
	client *http.Client
	bearer string
}

func (adapter *judgeAdapter) ask(ctx context.Context, provider ProviderConfig, words string, picture []byte,
	authorize func(context.Context) error,
) (float64, error) {
	address := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(picture)
	// These are the questions that docs/search-model-comparison.md has measured.
	question := fmt.Sprintf("Somebody searches their photos for: %q. Is this photo what they are looking for?", words)
	if provider.Judges.Asks == asksForDecision {
		return adapter.decision(ctx, provider, map[string]any{
			"model": provider.Judges.ID, "state": map[string]any{"search": words}, "images": []string{address},
			"questions": map[string]any{"match": map[string]any{"type": "noul", "instructions": question}},
		}, authorize)
	}
	body := map[string]any{
		"model": provider.Judges.ID, "max_tokens": 1, "temperature": 0, "logprobs": true, "top_logprobs": 20,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": address}},
			map[string]any{"type": "text", "text": question + " Answer with yes or no."},
		}}},
	}
	if provider.Judges.Asks == asksForWordAtOnce {
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}
	return adapter.word(ctx, provider, body, authorize)
}

func (adapter *judgeAdapter) decision(ctx context.Context, provider ProviderConfig, body any, authorize func(context.Context) error) (float64, error) {
	var response struct {
		Answers struct {
			Match struct {
				Likely *float64 `json:"noul"`
			} `json:"match"`
		} `json:"answers"`
	}
	if err := providerJSONRequestWithLimitAndAuthorize(ctx, adapter.client, http.MethodPost, provider.Endpoint+"/systemone",
		adapter.bearer, body, &response, maximumVisionResponseBytes, authorize); err != nil {
		return 0, err
	}
	likely := response.Answers.Match.Likely
	if likely == nil || !(*likely >= 0 && *likely <= 1) {
		return 0, unusableJudgement()
	}
	return *likely, nil
}

func (adapter *judgeAdapter) word(ctx context.Context, provider ProviderConfig, body any, authorize func(context.Context) error) (float64, error) {
	var response struct {
		Choices []struct {
			Logprobs struct {
				Content []struct {
					Top []struct {
						Token   string  `json:"token"`
						Logprob float64 `json:"logprob"`
					} `json:"top_logprobs"`
				} `json:"content"`
			} `json:"logprobs"`
		} `json:"choices"`
	}
	if err := providerJSONRequestWithLimitAndAuthorize(ctx, adapter.client, http.MethodPost, provider.Endpoint+"/chat/completions",
		adapter.bearer, body, &response, maximumVisionResponseBytes, authorize); err != nil {
		return 0, err
	}
	if len(response.Choices) == 0 || len(response.Choices[0].Logprobs.Content) == 0 {
		return 0, unusableJudgement()
	}
	var yes, no float64
	for _, candidate := range response.Choices[0].Logprobs.Content[0].Top {
		switch strings.ToLower(strings.TrimSpace(candidate.Token)) {
		case "yes":
			yes += math.Exp(candidate.Logprob)
		case "no":
			no += math.Exp(candidate.Logprob)
		}
	}
	// A model that begins with something else has not answered.
	if likely := yes / (yes + no); yes+no >= 0.5 && likely >= 0 && likely <= 1 {
		return likely, nil
	}
	return 0, unusableJudgement()
}

func unusableJudgement() error {
	return &ProviderError{Code: "provider.unusable_answers", Err: ErrProviderResponse}
}

// MeasureJudging tries a model for a second look, and finds out how to ask it. It only
// sends two plain pictures. If the model had to be loaded for the first one, the config
// says afterwards how long that took. An answer that does not fit is a ProviderError; any other
// error means that the config or the key cannot be used at all.
func MeasureJudging(ctx context.Context, config ProviderConfig, credential []byte) (ProviderConfig, error) {
	var tried ProviderConfig
	var adapter *judgeAdapter
	var failure error
	for _, way := range []string{asksForDecision, asksForWord, asksForWordAtOnce} {
		model := *config.Judges
		model.Asks = way
		config.Judges = &model
		registry := NewRegistry()
		if err := registry.Add(config, credential); err != nil {
			return ProviderConfig{}, err
		}
		runtime := registry.providers[config.Key]
		tried, adapter = runtime.config, runtime.judge
		loading, err := adapter.check(ctx, tried)
		if err == nil {
			config.Judges = tried.Judges
			speed := Speed{}
			if config.Speed != nil {
				speed = *config.Speed
			}
			if loading > 0 {
				speed.LoadingSeconds = loading
			}
			config.Speed = &speed
			return config, nil
		}
		// A server without the interface for decisions says little by that. What the last
		// way shows is about the model.
		if failure == nil || way != asksForDecision && ErrorCode(err) != "provider.request_rejected" {
			failure = err
		}
		switch ErrorCode(err) {
		case "provider.request_rejected", "provider.remote_error", "provider.response_invalid", "provider.unusable_answers", "provider.capability_mismatch":
		default: // another way would not change anything
			return ProviderConfig{}, err
		}
	}
	return ProviderConfig{}, adapter.explain(ctx, tried, failure)
}

// check asks about two plain pictures. A model that sees them knows which one is red. It
// returns how many seconds the model was being loaded, or 0 if it was there.
func (adapter *judgeAdapter) check(ctx context.Context, provider ProviderConfig) (float64, error) {
	var likely, took [2]float64
	for index, shade := range []color.RGBA{{220, 20, 20, 255}, {20, 40, 220, 255}} {
		picture, err := plainPicture(shade)
		if err != nil {
			return 0, err
		}
		began := time.Now()
		if likely[index], err = adapter.ask(ctx, provider, "a plain red picture", picture, nil); err != nil {
			return 0, err
		}
		took[index] = time.Since(began).Seconds()
	}
	if likely[0] <= likely[1] {
		return 0, &ProviderError{Code: "provider.capability_mismatch", Err: ErrProviderResponse}
	}
	return loadingTime(took[0] - took[1]), nil
}

// loadingTime leaves out what is only chance.
func loadingTime(seconds float64) float64 {
	if seconds < 0.5 {
		return 0
	}
	return math.Round(seconds*10) / 10
}

// explain finds out whether the server has the model at all.
func (adapter *judgeAdapter) explain(ctx context.Context, provider ProviderConfig, refusal error) error {
	var refused *ProviderError
	if !errors.As(refusal, &refused) || refused.Code != "provider.request_rejected" && refused.Code != "provider.remote_error" {
		return refusal
	}
	var models openAIMultimodalModelsResponse
	err := providerJSONRequest(ctx, adapter.client, http.MethodGet, provider.Endpoint+"/models", adapter.bearer, nil, &models)
	if err != nil {
		if refused.HTTPStatus == http.StatusNotFound {
			return &ProviderError{Code: "provider.wrong_address", HTTPStatus: refused.HTTPStatus, Err: ErrProviderUnavailable}
		}
		return refusal
	}
	names := make([]string, len(models.Data))
	for index, model := range models.Data {
		names[index] = model.ID
	}
	if len(names) != 0 && !slices.Contains(names, provider.Judges.ID) {
		return modelNotFound(names)
	}
	return &ProviderError{Code: "provider.capability_mismatch", HTTPStatus: refused.HTTPStatus, Err: ErrProviderUnavailable}
}

// Speed is how fast a model was with generated pictures.
type Speed struct {
	PerSecond float64 `json:"per_second"`
	// LoadingSeconds is how much longer the first picture took, because the model was not
	// in the memory. It is 0 if that has never been seen.
	LoadingSeconds float64   `json:"loading_seconds"`
	MeasuredAt     time.Time `json:"measured_at"`
}

const (
	// speedTime is enough for a number that people can go by. A model that is slower than
	// that gets one picture for each place.
	speedTime     = 8 * time.Second
	speedPictures = 60
	speedFailures = 3 // in a row
)

// MeasureSpeed lets a model for search or for a second look work on generated pictures
// that are as large as those of photos.
func MeasureSpeed(ctx context.Context, config ProviderConfig, credential []byte) (Speed, error) {
	registry := NewRegistry()
	if err := registry.Add(config, credential); err != nil {
		return Speed{}, err
	}
	provider := registry.providers[config.Key]
	width, height, atOnce := 1152, 768, 1 // as a medium preview, and one after the other
	ask := func(ctx context.Context, picture []byte) error {
		_, err := provider.adapter.embedImage(ctx, provider.config, provider.config.Spaces[0], "image/jpeg", picture)
		return err
	}
	switch {
	case provider.judge != nil:
		width, height, atOnce = JudgedSide, JudgedSide*2/3, provider.config.Judges.AtOnce
		ask = func(ctx context.Context, picture []byte) error {
			_, err := provider.judge.ask(ctx, provider.config, "a beach without any people", picture, nil)
			return err
		}
	case provider.adapter == nil:
		return Speed{}, errors.New("the speed of this provider is not known in advance")
	}
	// They are made in advance, so that only the model is measured.
	pictures := make([][]byte, speedPictures+1)
	var made errgroup.Group
	made.SetLimit(runtime.GOMAXPROCS(0))
	for number := range pictures {
		made.Go(func() (err error) {
			pictures[number], err = colourfulPicture(number, width, height)
			return err
		})
	}
	if err := made.Wait(); err != nil {
		return Speed{}, err
	}
	return measureSpeed(ctx, atOnce, speedTime, func(ctx context.Context, number int) error { return ask(ctx, pictures[number]) })
}

// JudgedSide is the longer side of a picture for a second look. With 512 pixels, d1-2B
// takes 44 % longer and is not better.
const JudgedSide = 384

func encodedJPEG(buffer *bytes.Buffer, err error) ([]byte, error) {
	if err != nil {
		return nil, fmt.Errorf("make a picture for a check: %w", err)
	}
	return buffer.Bytes(), nil
}

var pictureQuality = &jpeg.Options{Quality: 88}
