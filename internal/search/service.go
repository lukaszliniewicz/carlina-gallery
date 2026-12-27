package search

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

type semanticRepository interface {
	ActiveScopes(context.Context, string, SearchOptions) ([]ActiveScope, error)
	SearchExact(context.Context, string, ActiveScope, []float32, int) ([]Result, error)
}

// TextEmbedder is the provider-neutral query embedding contract consumed by a
// semantic request. Implementations are held only through the immutable
// runtime returned by TextRuntimeResolver.
type TextEmbedder interface {
	EmbedText(context.Context, Space, string) ([]float32, error)
}

// TextRuntime is one immutable provider snapshot for one semantic request.
// ActivationGeneration makes the acquisition boundary explicit even though
// query vectors themselves are never persisted.
type TextRuntime struct {
	ActivationGeneration int64
	Embedder             TextEmbedder
}

// TextRuntimeResolver acquires the current immutable provider snapshot. A
// Service calls it at most once per request and never retains the returned
// adapter beyond that request.
type TextRuntimeResolver interface {
	ResolveTextRuntime(context.Context) (TextRuntime, error)
}

// Service coordinates authorized retrieval across libraries that may use
// different immutable embedding spaces. Query vectors are never persisted.
type Service struct {
	repository semanticRepository
	runtime    TextRuntimeResolver
}

func NewService(repository semanticRepository, runtime TextRuntimeResolver) (*Service, error) {
	if repository == nil || runtime == nil {
		return nil, fmt.Errorf("semantic-search service requires repository and runtime resolver dependencies")
	}
	return &Service{repository: repository, runtime: runtime}, nil
}

func (service *Service) Search(ctx context.Context, userID, query string,
	options SearchOptions,
) ([]Result, error) {
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 32_768 {
		return nil, ErrInvalidInput
	}
	options, err := normalizeSearchOptions(options)
	if err != nil {
		return nil, err
	}
	scopes, err := service.repository.ActiveScopes(ctx, userID, options)
	if err != nil {
		return nil, err
	}
	if len(scopes) == 0 {
		return []Result{}, nil
	}
	runtime, err := service.runtime.ResolveTextRuntime(ctx)
	if err != nil {
		return nil, err
	}
	if runtime.ActivationGeneration < 1 || runtime.Embedder == nil {
		return nil, ErrEmbeddingUnavailable
	}

	queryVectors := make(map[string][]float32, len(scopes))
	defer func() {
		for _, vector := range queryVectors {
			clearQueryVector(vector)
		}
	}()
	merged := make([]Result, 0, min(options.Limit*len(scopes), MaximumSearchLimit*len(scopes)))
	for _, scope := range scopes {
		spaceIdentity := scope.Space.ProviderConfigDigest + ":" + scope.Space.DefinitionDigest
		vector, exists := queryVectors[spaceIdentity]
		if !exists {
			vector, err = runtime.Embedder.EmbedText(ctx, scope.Space, query)
			if err != nil {
				return nil, fmt.Errorf("embed semantic query for space %q: %w: %w", scope.Space.ID, ErrEmbeddingUnavailable, err)
			}
			queryVectors[spaceIdentity] = vector
		}
		results, err := service.repository.SearchExact(ctx, userID, scope, vector, options.Limit)
		if err != nil {
			return nil, err
		}
		for index := range results {
			results[index].RankScore = 1.0 / float64(60+index+1)
			merged = append(merged, results[index])
		}
	}
	sort.SliceStable(merged, func(left, right int) bool {
		if merged[left].RankScore != merged[right].RankScore {
			return merged[left].RankScore > merged[right].RankScore
		}
		if merged[left].Similarity != merged[right].Similarity {
			return merged[left].Similarity > merged[right].Similarity
		}
		return merged[left].AssetID < merged[right].AssetID
	})
	if len(merged) > options.Limit {
		merged = merged[:options.Limit]
	}
	return merged, nil
}

func clearQueryVector(vector []float32) {
	for index := range vector {
		vector[index] = 0
	}
}
