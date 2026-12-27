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

// TextEmbedder turns a query into a vector of the given space. It refuses when
// the provider of the space has changed since the space was read.
type TextEmbedder interface {
	EmbedText(context.Context, Space, string) ([]float32, error)
}

// Service coordinates authorized retrieval across libraries that may use
// different immutable embedding spaces. Query vectors are never persisted.
type Service struct {
	repository semanticRepository
	embedder   TextEmbedder
}

func NewService(repository semanticRepository, embedder TextEmbedder) (*Service, error) {
	if repository == nil || embedder == nil {
		return nil, fmt.Errorf("semantic-search service requires a repository and an embedder")
	}
	return &Service{repository: repository, embedder: embedder}, nil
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
			vector, err = service.embedder.EmbedText(ctx, scope.Space, query)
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
