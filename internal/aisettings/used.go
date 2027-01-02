package aisettings

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

// What a model does in a search.
const (
	// FindsPhotos is for the model that has seen every photo.
	FindsPhotos = "search"
	// LooksAgain is for one that looks at the best results once more.
	LooksAgain = "second_look"
)

// UsedModel is what everybody may know about a model that gets their photos and words. It
// has no address and no key.
type UsedModel struct {
	For   string          `json:"for"`
	Name  string          `json:"name"`
	Where providers.Place `json:"where"`
	// Service is what an administrator calls a service outside the house.
	Service string `json:"service,omitempty"`
}

// UsedModels returns the models that answer the searches of a person now.
func (service *Service) UsedModels(ctx context.Context, userID string) ([]UsedModel, error) {
	registry, err := service.Registry(ctx)
	if err != nil {
		return nil, err
	}
	models := []UsedModel{}
	space, searched, err := service.search.SearchedWith(ctx, userID)
	if err != nil {
		return nil, err
	}
	if searched {
		if space.ProviderKind == search.ProviderOwn {
			models = append(models, UsedModel{For: FindsPhotos, Name: space.ProviderName, Where: providers.PlaceHere})
		} else {
			models = append(models, usedModel(FindsPhotos, space.ModelID, space.ProviderName, registry.Where(ctx, space.ProviderKey)))
		}
	}
	for _, judge := range registry.Judges() {
		libraries, err := service.search.LookLibraries(ctx, userID, judge.Key, judge.ConfigDigest)
		if errors.Is(err, search.ErrProviderConfigChanged) {
			continue // It has just been changed.
		}
		if err != nil {
			return nil, err
		}
		if len(libraries) != 0 && judge.Speed != nil && judge.Speed.PerSecond > 0 {
			models = append(models, usedModel(LooksAgain, judge.Model, judge.DisplayName, registry.Where(ctx, judge.Key)))
		}
	}
	return models, nil
}

func usedModel(task, id, provider string, where providers.Place) UsedModel {
	model := UsedModel{For: task, Name: shortName(id), Where: where}
	if where == providers.PlaceOutside && provider != shortened(id, maximumNameLength) {
		model.Service = provider
	}
	return model
}

// shortName leaves out who has made a model. Some servers call it by its file, and where
// that is on the server is nobody's business.
func shortName(id string) string {
	return strings.TrimSuffix(path.Base(strings.ReplaceAll(id, `\`, "/")), ".gguf")
}
