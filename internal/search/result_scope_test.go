package search

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
)

func TestFuseRankedCandidatesUsesRRFAndStableRepresentative(t *testing.T) {
	t.Parallel()
	// Asset duplicate is intentionally individually worse than the first hit,
	// but its two reciprocal-rank contributions must outrank that singleton.
	candidates := []rankedCandidate{
		{Result: Result{LibraryID: testResultLibraryID, AssetID: testResultAssetA, RevisionID: testResultRevisionA, RunID: "00000000-0000-4000-8000-000000000031", SpaceID: "00000000-0000-4000-8000-000000000041", Similarity: 0.99}, rank: 1},
		{Result: Result{LibraryID: testResultLibraryID, AssetID: testResultAssetB, RevisionID: testResultRevisionB, RunID: "00000000-0000-4000-8000-000000000032", SpaceID: "00000000-0000-4000-8000-000000000042", Similarity: 0.10}, rank: 2},
		{Result: Result{LibraryID: testResultLibraryID, AssetID: testResultAssetB, RevisionID: testResultRevisionB, RunID: "00000000-0000-4000-8000-000000000030", SpaceID: "00000000-0000-4000-8000-000000000040", Similarity: 0.01}, rank: 2},
	}
	fused := fuseRankedCandidates(candidates)
	if len(fused) != 2 || fused[0].AssetID != testResultAssetB || fused[1].AssetID != testResultAssetA {
		t.Fatalf("fused result order = %+v", fused)
	}
	if fused[0].RunID != "00000000-0000-4000-8000-000000000030" || fused[0].SpaceID != "00000000-0000-4000-8000-000000000040" {
		t.Fatalf("duplicate representative = (%s,%s), want lowest tuple", fused[0].RunID, fused[0].SpaceID)
	}
	if fused[0].RevisionID != testResultRevisionB || fused[0].LibraryID != testResultLibraryID {
		t.Fatalf("duplicate lost revision/library fence: %+v", fused[0].Result)
	}
}

func TestPrepareResultScopeVectorsEmbedsOncePerProviderSpaceIdentity(t *testing.T) {
	t.Parallel()
	space := Space{ProviderConfigDigest: "provider-a", DefinitionDigest: "definition-a", Dimension: 128}
	second := space
	scopes := []ActiveScope{
		{LibraryID: testResultLibraryID, RunID: "00000000-0000-4000-8000-000000000031", Space: space},
		{LibraryID: "00000000-0000-4000-8000-000000000022", RunID: "00000000-0000-4000-8000-000000000032", Space: second},
	}
	embedder := &countingResultScopeEmbedder{}
	vectors, err := prepareResultScopeVectors(context.Background(), scopes, "family", embedder)
	if err != nil || embedder.calls != 1 || len(vectors) != 1 {
		t.Fatalf("prepareResultScopeVectors() calls=%d vectors=%d err=%v, want one", embedder.calls, len(vectors), err)
	}
	for _, vector := range vectors {
		clearQueryVector(vector)
	}
	if embedder.deadlineSeen {
		t.Fatal("provider received an unexpected local publication deadline")
	}
}

func TestPrepareResultScopeVectorsProviderFailureClearsPreparedVectors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		cause error
	}{
		{name: "connection refused", cause: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
		{name: "caller cancellation", cause: context.Canceled},
		{name: "deadline", cause: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			first := []float32{0.6, 0.8}
			embedder := &failingResultScopeEmbedder{first: first, cause: test.cause}
			scopes := []ActiveScope{
				{Space: Space{ProviderConfigDigest: "provider-a", DefinitionDigest: "definition-a"}},
				{Space: Space{ProviderConfigDigest: "provider-a", DefinitionDigest: "definition-b"}},
			}
			vectors, err := prepareResultScopeVectors(context.Background(), scopes, "family", embedder)
			if !errors.Is(err, ErrEmbeddingUnavailable) || !errors.Is(err, test.cause) {
				t.Fatalf("provider failure classification = %v", err)
			}
			if vectors != nil || embedder.calls != 2 {
				t.Fatalf("failed preparation returned partial vectors or wrong call count: nil=%t calls=%d", vectors == nil, embedder.calls)
			}
			for _, value := range first {
				if value != 0 {
					t.Fatal("provider failure retained a prepared query vector")
				}
			}
		})
	}
}

type failingResultScopeEmbedder struct {
	first []float32
	cause error
	calls int
}

func (embedder *failingResultScopeEmbedder) EmbedText(context.Context, Space, string) ([]float32, error) {
	embedder.calls++
	if embedder.calls == 1 {
		return embedder.first, nil
	}
	return nil, embedder.cause
}

func TestResultScopeCreationContextErrorUsesOpaqueLocalTimeoutAndCallerCancellation(t *testing.T) {
	t.Parallel()
	if err := resultScopeCreationContextError(context.Background(), context.DeadlineExceeded); !errors.Is(err, ErrResultScopeUnavailable) {
		t.Fatalf("local creation expiry error = %v, want opaque unavailable", err)
	}
	caller, cancel := context.WithCancel(context.Background())
	cancel()
	if err := resultScopeCreationContextError(caller, context.DeadlineExceeded); !errors.Is(err, context.Canceled) {
		t.Fatalf("caller cancellation error = %v, want context.Canceled", err)
	}
}

type countingResultScopeEmbedder struct {
	calls        int
	deadlineSeen bool
}

func (embedder *countingResultScopeEmbedder) EmbedText(ctx context.Context, _ Space, _ string) ([]float32, error) {
	embedder.calls++
	_, embedder.deadlineSeen = ctx.Deadline()
	return []float32{1}, nil
}

const (
	testResultLibraryID = "00000000-0000-4000-8000-000000000021"
	testResultAssetA    = "00000000-0000-4000-8000-000000000011"
	testResultAssetB    = "00000000-0000-4000-8000-000000000012"
	testResultRevisionA = "00000000-0000-4000-8000-000000000051"
	testResultRevisionB = "00000000-0000-4000-8000-000000000052"
)
