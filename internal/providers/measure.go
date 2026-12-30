package providers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const (
	attestationText = "Carlina Gallery provider attestation v1"

	// A server only says the name of its model. Whether the model behind the name
	// is still the same shows in its answers to the attestation inputs.
	unversionedModel = "unversioned"

	maximumListedModels = 50

	// MaximumModelNameLength limits the name of a model wherever somebody gives one.
	MaximumModelNameLength = 200
)

// Measure finds out what a model that somebody runs or rents returns. The config
// has one space with the name of the model and, if wanted, its instructions. The
// result has everything but its own key and version. Only a fixed text and two
// generated pictures are sent. An answer that does not fit is a ProviderError;
// any other error means that the config or the key cannot be used at all.
func Measure(ctx context.Context, config ProviderConfig, credential []byte) (SpaceConfig, error) {
	if len(config.Spaces) != 1 {
		return SpaceConfig{}, errors.New("measuring needs exactly one model")
	}
	space := SpaceConfig{
		Key: "measured", Version: 1, DisplayName: config.Spaces[0].ModelID,
		ModelID: config.Spaces[0].ModelID, ModelRevision: unversionedModel,
		Preprocessing:    json.RawMessage(`{}`),
		QueryInstruction: config.Spaces[0].QueryInstruction, DocumentInstruction: config.Spaces[0].DocumentInstruction,
		AttestationText: attestationText,
	}
	switch config.Kind {
	case search.ProviderLlamaCPP:
		space.AdapterContract = "carlina-llamacpp-v1"
	case search.ProviderOpenAIMultimodal:
		space.AdapterContract = "carlina-openai-multimodal-v1"
	default:
		return SpaceConfig{}, errors.New("this kind of provider has a fixed model")
	}
	config, err := config.normalizeTransport()
	if err != nil {
		return SpaceConfig{}, err
	}
	runtime, err := newProviderRuntime(config, credential, nil)
	if err != nil {
		return SpaceConfig{}, err
	}
	declared, err := runtime.adapter.probe(ctx, config, space)
	if err != nil {
		return SpaceConfig{}, err
	}
	text, err := runtime.adapter.embedText(ctx, config, space, attestationText)
	if err != nil {
		return SpaceConfig{}, err
	}
	space.Dimension, space.NativeDimension = len(text), len(text)
	if declared != 0 && declared != len(text) || len(text) < 128 || len(text) > 4096 {
		return SpaceConfig{}, &ProviderError{Code: "provider.dimension_mismatch", Err: ErrProviderResponse}
	}
	if text, err = normalizeProviderVector(text, space); err != nil {
		return SpaceConfig{}, err
	}
	image, err := runtime.adapter.embedImage(ctx, config, space, "image/png", attestationImagePNG())
	if err != nil {
		return SpaceConfig{}, withoutImages(err)
	}
	if image, err = normalizeProviderVector(image, space); err != nil {
		return SpaceConfig{}, err
	}
	space.AttestationSHA256 = vectorFingerprint(text)
	space.AttestationImageSHA256 = vectorFingerprint(image)
	space.Reference = &Reference{Text: text, Image: image}
	if err := normalizeSpace(config.Key, config.Kind, &space); err != nil {
		return SpaceConfig{}, err
	}
	// Asking again shows whether the answers are stable enough to recognise the
	// model by, and whether another picture makes a difference.
	if _, err := probeAttestation(ctx, runtime, space, false); err != nil {
		var refused *ProviderError
		if errors.As(err, &refused) && refused.Code == "provider.attestation_mismatch" {
			return SpaceConfig{}, &ProviderError{Code: "provider.unstable_answers", Err: ErrProviderResponse}
		}
		return SpaceConfig{}, err
	}
	return space, nil
}

// DefinitionDigest identifies the vectors of a space. Vectors can be compared
// and taken over exactly when it is the same.
func DefinitionDigest(kind search.ProviderKind, space SpaceConfig) (string, error) {
	err := normalizeSpace("measured", kind, &space)
	return space.definitionDigest, err
}

// withoutImages recognises a model that has just embedded a text and refuses a
// picture. Servers answer that with a rejection or an internal error.
func withoutImages(err error) error {
	var refused *ProviderError
	if errors.As(err, &refused) && (refused.Code == "provider.request_rejected" ||
		refused.HTTPStatus == http.StatusInternalServerError || refused.HTTPStatus == http.StatusNotImplemented) {
		return &ProviderError{Code: "provider.capability_mismatch", HTTPStatus: refused.HTTPStatus, Err: ErrProviderUnavailable}
	}
	return err
}

// modelNotFound carries the names that the server does offer, for the person who
// has to choose one of them.
func modelNotFound(names []string) error {
	models := make([]string, 0, min(len(names), maximumListedModels))
	for _, name := range names {
		if len(models) == maximumListedModels {
			break
		}
		if name != "" && len(name) <= MaximumModelNameLength && strings.IndexFunc(name, func(character rune) bool {
			return character == unicode.ReplacementChar || !unicode.IsPrint(character)
		}) < 0 {
			models = append(models, name)
		}
	}
	return &ProviderError{Code: "provider.model_unavailable", Models: models, Err: ErrProviderUnavailable}
}
