package providers

import (
	"context"
	"encoding/json"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/searchmodel"
)

// OwnKey is the key of the model that the gallery runs itself.
const OwnKey = "own-siglip2"

// OwnModel is the part of searchmodel.Model that answers searches. The media worker asks
// the other part, for pictures, without a registry.
type OwnModel interface {
	// Check returns an error as long as the files of the model are not there.
	Check() error
	Embed(ctx context.Context, text string) ([]float32, error)
}

// Own returns the model of the gallery as a provider. Its files are checked when they
// come, so it needs no attestation. As with Builtin, every field of the space is part of
// the identity of its vectors.
func Own() ProviderConfig {
	return ProviderConfig{
		Key: OwnKey, Kind: search.ProviderOwn, DisplayName: "SigLIP 2",
		Spaces: []SpaceConfig{{
			Key: "siglip2-b-16-224", Version: 1, DisplayName: "SigLIP2 ViT-B/16",
			ModelID: "google/siglip2-base-patch16-224", ModelRevision: searchmodel.Revision,
			Dimension: searchmodel.Dimension, NativeDimension: searchmodel.Dimension, AdapterContract: "carlina-search-v1",
			Preprocessing: json.RawMessage(`{"image":"squash to 224 x 224, bicubic as in Pillow 12","text":"NFC, small letters, no punctuation"}`),
		}},
	}
}

type ownAdapter struct{ model OwnModel }

func (adapter ownAdapter) probe(context.Context, ProviderConfig, SpaceConfig) (int, error) {
	if adapter.model == nil || adapter.model.Check() != nil {
		return 0, &ProviderError{Code: "provider.fetching", Retryable: true, Err: ErrProviderUnavailable}
	}
	return searchmodel.Dimension, nil
}

func (adapter ownAdapter) embedImage(context.Context, ProviderConfig, SpaceConfig, string, []byte) ([]float32, error) {
	return nil, &ProviderError{Code: "provider.unavailable", Err: ErrProviderUnavailable}
}

func (adapter ownAdapter) embedText(ctx context.Context, _ ProviderConfig, _ SpaceConfig, text string) ([]float32, error) {
	if adapter.model == nil {
		return nil, &ProviderError{Code: "provider.unavailable", Retryable: true, Err: ErrProviderUnavailable}
	}
	return adapter.model.Embed(ctx, text)
}
