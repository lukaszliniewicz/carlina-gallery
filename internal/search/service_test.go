package search

import (
	"context"
	"errors"
	"testing"
)

func TestServiceEmbedsOncePerImmutableSpaceAndMergesRanks(t *testing.T) {
	t.Parallel()
	firstSpace := testServiceSpace("00000000-0000-4000-8000-000000000011", "digest-a")
	secondSpace := testServiceSpace("00000000-0000-4000-8000-000000000012", "digest-b")
	rotatedFirstSpace := firstSpace
	rotatedFirstSpace.ProviderConfigDigest = "provider-config-b"
	repository := &fakeSemanticRepository{scopes: []ActiveScope{
		{LibraryID: "00000000-0000-4000-8000-000000000021", RunID: "00000000-0000-4000-8000-000000000031", Space: firstSpace},
		{LibraryID: "00000000-0000-4000-8000-000000000022", RunID: "00000000-0000-4000-8000-000000000032", Space: firstSpace},
		{LibraryID: "00000000-0000-4000-8000-000000000023", RunID: "00000000-0000-4000-8000-000000000033", Space: secondSpace},
		{LibraryID: "00000000-0000-4000-8000-000000000024", RunID: "00000000-0000-4000-8000-000000000034", Space: rotatedFirstSpace},
	}}
	embedder := &fakeTextEmbedder{}
	resolver := &fakeTextRuntimeResolver{runtime: TextRuntime{ActivationGeneration: 7, Embedder: embedder}}
	service, err := NewService(repository, resolver)
	if err != nil {
		t.Fatal(err)
	}
	results, err := service.Search(context.Background(), "00000000-0000-4000-8000-000000000001",
		"yellow flower", SearchOptions{Limit: 2})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resolver.calls != 1 || embedder.calls != 3 || repository.calls != 4 {
		t.Fatalf("calls = %d runtime resolutions, %d embeds, %d searches", resolver.calls, embedder.calls, repository.calls)
	}
	if len(results) != 2 || results[0].AssetID != repository.scopes[0].LibraryID ||
		results[1].AssetID != repository.scopes[1].LibraryID {
		t.Fatalf("Search() results = %+v", results)
	}
}

func TestServiceRejectsInvalidQueryAndPropagatesProviderFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		cause error
	}{
		{name: "provider offline", cause: errors.New("provider offline")},
		{name: "caller cancellation", cause: context.Canceled},
		{name: "deadline", cause: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			repository := &fakeSemanticRepository{scopes: []ActiveScope{{
				LibraryID: "00000000-0000-4000-8000-000000000021",
				RunID:     "00000000-0000-4000-8000-000000000031",
				Space:     testServiceSpace("00000000-0000-4000-8000-000000000011", "digest-a"),
			}}}
			embedder := &fakeTextEmbedder{err: test.cause}
			service, _ := NewService(repository, &fakeTextRuntimeResolver{runtime: TextRuntime{ActivationGeneration: 3, Embedder: embedder}})
			if _, err := service.Search(context.Background(), "user", "  ", SearchOptions{}); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("empty query error = %v", err)
			}
			results, err := service.Search(context.Background(), "00000000-0000-4000-8000-000000000001", "flower", SearchOptions{})
			if !errors.Is(err, ErrEmbeddingUnavailable) || !errors.Is(err, test.cause) {
				t.Fatalf("provider error classification = %v", err)
			}
			if results != nil || repository.calls != 0 || embedder.calls != 1 {
				t.Fatalf("failed embedding produced partial search work: nil=%t searches=%d embeds=%d", results == nil, repository.calls, embedder.calls)
			}
		})
	}
}

func TestServiceAcquiresOneFreshRuntimePerRequestAndSkipsEmptyScope(t *testing.T) {
	t.Parallel()
	repository := &fakeSemanticRepository{scopes: []ActiveScope{{
		LibraryID: "00000000-0000-4000-8000-000000000021",
		RunID:     "00000000-0000-4000-8000-000000000031",
		Space:     testServiceSpace("00000000-0000-4000-8000-000000000011", "digest-a"),
	}}}
	resolver := &fakeTextRuntimeResolver{runtime: TextRuntime{
		ActivationGeneration: 1, Embedder: &fakeTextEmbedder{},
	}}
	service, err := NewService(repository, resolver)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := service.Search(context.Background(), "00000000-0000-4000-8000-000000000001",
			"flower", SearchOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if resolver.calls != 2 {
		t.Fatalf("runtime resolutions = %d, want one per request", resolver.calls)
	}
	repository.scopes = nil
	if _, err := service.Search(context.Background(), "00000000-0000-4000-8000-000000000001",
		"flower", SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if resolver.calls != 2 {
		t.Fatalf("runtime resolutions after empty scopes = %d, want unchanged", resolver.calls)
	}
}

type fakeSemanticRepository struct {
	scopes []ActiveScope
	calls  int
}

func (repository *fakeSemanticRepository) ActiveScopes(_ context.Context, _ string,
	_ SearchOptions,
) ([]ActiveScope, error) {
	return repository.scopes, nil
}

func (repository *fakeSemanticRepository) SearchExact(_ context.Context, _ string,
	scope ActiveScope, _ []float32, limit int,
) ([]Result, error) {
	repository.calls++
	return []Result{{AssetID: scope.LibraryID, Similarity: 0.9 - float64(repository.calls)/100}}, nil
}

type fakeTextEmbedder struct {
	calls int
	err   error
}

type fakeTextRuntimeResolver struct {
	runtime TextRuntime
	err     error
	calls   int
}

func (resolver *fakeTextRuntimeResolver) ResolveTextRuntime(context.Context) (TextRuntime, error) {
	resolver.calls++
	return resolver.runtime, resolver.err
}

func (embedder *fakeTextEmbedder) EmbedText(_ context.Context, _ Space, _ string) ([]float32, error) {
	embedder.calls++
	if embedder.err != nil {
		return nil, embedder.err
	}
	vector := make([]float32, 128)
	vector[0] = 1
	return vector, nil
}

func testServiceSpace(id, digest string) Space {
	return Space{ID: id, ProviderConfigDigest: "provider-config-a",
		DefinitionDigest: digest, Dimension: 128}
}
