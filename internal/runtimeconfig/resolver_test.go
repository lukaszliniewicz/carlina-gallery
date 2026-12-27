package runtimeconfig

import (
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

func TestResolverSnapshotCacheNeverRegressesActivationGeneration(t *testing.T) {
	t.Parallel()
	resolver := &Resolver{}
	first := testResolverSnapshot(1, "first")
	second := testResolverSnapshot(2, "second")

	if got, err := resolver.installSnapshot(testResolverKey(first), first); err != nil || got.Registry != first.Registry {
		t.Fatalf("install first snapshot = %+v, %v", got, err)
	}
	if got, err := resolver.installSnapshot(testResolverKey(second), second); err != nil || got.Registry != second.Registry {
		t.Fatalf("install second snapshot = %+v, %v", got, err)
	}
	if got, err := resolver.installSnapshot(testResolverKey(first), first); err != nil || got.Registry != first.Registry {
		t.Fatalf("finish older snapshot = %+v, %v", got, err)
	}

	resolver.mutex.RLock()
	defer resolver.mutex.RUnlock()
	if resolver.cache == nil || resolver.key != testResolverKey(second) || resolver.cache.Registry != second.Registry {
		t.Fatalf("cache regressed after older completion: key=%+v snapshot=%+v", resolver.key, resolver.cache)
	}
}

func TestResolverSnapshotCacheRejectsSameGenerationIdentityDrift(t *testing.T) {
	t.Parallel()
	resolver := &Resolver{}
	first := testResolverSnapshot(3, "first")
	drifted := testResolverSnapshot(3, "drifted")

	if _, err := resolver.installSnapshot(testResolverKey(first), first); err != nil {
		t.Fatal(err)
	}
	if got, err := resolver.installSnapshot(testResolverKey(drifted), drifted); err != ErrResolutionFailed || got != (Snapshot{}) {
		t.Fatalf("same-generation drift = %+v, %v", got, err)
	}
}

func TestResolverSnapshotCacheReusesExactTuple(t *testing.T) {
	t.Parallel()
	resolver := &Resolver{}
	first := testResolverSnapshot(4, "same")
	rebuilt := first
	rebuilt.Registry = new(providers.Registry)

	if _, err := resolver.installSnapshot(testResolverKey(first), first); err != nil {
		t.Fatal(err)
	}
	got, err := resolver.installSnapshot(testResolverKey(rebuilt), rebuilt)
	if err != nil || got.Registry != first.Registry {
		t.Fatalf("exact cache tuple = %+v, %v; want original registry", got, err)
	}
}

func testResolverSnapshot(generation int64, identity string) Snapshot {
	return Snapshot{
		ActivationGeneration: generation,
		RevisionID:           identity + "-revision",
		RuntimeDigest:        identity + "-runtime",
		DefinitionSetDigest:  identity + "-definitions",
		AdapterBuild:         "galleryd." + identity,
		Registry:             new(providers.Registry),
	}
}

func testResolverKey(snapshot Snapshot) cacheKey {
	return cacheKey{
		generation:          snapshot.ActivationGeneration,
		revisionID:          snapshot.RevisionID,
		runtimeDigest:       snapshot.RuntimeDigest,
		definitionSetDigest: snapshot.DefinitionSetDigest,
		adapterBuild:        snapshot.AdapterBuild,
	}
}
