//go:build integration

package search

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestRetainedIndexRemovalSerializesActivation(t *testing.T) {
	dsn := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, dsn, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	queue, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := NewRepository(pool, queue)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	providerDigest, definitionDigest := hexDigest("retained-provider:"+suffix), hexDigest("retained-definition:"+suffix)
	fixture := insertEmbeddingFixture(t, ctx, pool, suffix)
	spaces, err := repo.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool), []ProviderDefinition{{
		Key: "retained." + suffix, Kind: ProviderOpenAIMultimodal, DisplayName: "Synthetic multimodal profile", ConfigDigest: providerDigest, Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}}, []SpaceDefinition{{ProviderKey: "retained." + suffix, Key: "retained-space." + suffix, Version: 1, DisplayName: "Synthetic image space", ModelID: "synthetic", ModelRevision: "synthetic-v1", Dimension: 128, NativeDimension: 128, AdapterContract: "carlina-openai-multimodal-v1", PreprocessingDigest: strings.Repeat("b", 64), InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: definitionDigest}})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("definitions: %v", err)
	}
	if err = repo.RecordSpaceProbe(ctx, 0, spaces[0].ID, providerDigest, definitionDigest, true); err != nil {
		t.Fatal(err)
	}
	current := buildEmbeddingRun(t, ctx, repo, queue, fixture, spaces[0].ID, true)
	retained := buildEmbeddingRun(t, ctx, repo, queue, fixture, spaces[0].ID, false)
	// Both commands target the same retained index. Either activation wins and
	// removal refuses, or removal wins and activation refuses. Never both.
	start := make(chan struct{})
	var group sync.WaitGroup
	var activationErr, removalErr error
	group.Add(2)
	go func() {
		defer group.Done()
		<-start
		_, activationErr = repo.ActivateRun(ctx, fixture.UserID, retained.ID, "race-activate")
	}()
	go func() {
		defer group.Done()
		<-start
		_, removalErr = repo.PurgeInactiveRun(ctx, fixture.UserID, retained.ID, "race-remove")
	}()
	close(start)
	group.Wait()
	if (activationErr == nil) == (removalErr == nil) {
		t.Fatalf("commands must have one winner: activation=%v removal=%v", activationErr, removalErr)
	}
	selected, err := repo.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := repo.GetRun(ctx, fixture.UserID, retained.ID)
	if err != nil {
		t.Fatal(err)
	}
	if activationErr == nil {
		if !errors.Is(removalErr, ErrConflict) || selected.RunID != retained.ID || after.State != RunReady || !after.Active {
			t.Fatalf("activation outcome: state=%s active=%t err=%v", after.State, after.Active, removalErr)
		}
	} else if !errors.Is(activationErr, ErrRunNotReady) || selected.RunID != current.ID || after.State != RunPurging || after.Active {
		t.Fatalf("removal outcome: state=%s active=%t err=%v", after.State, after.Active, activationErr)
	}
	if removalErr == nil {
		job, found, err := queue.Claim(ctx, Queue, "retained-purge-cleanup")
		if err != nil || !found || job.Kind != JobKindPurgeRun {
			t.Fatalf("claim retained purge: %v found=%t", err, found)
		}
		var payload RunPayload
		if json.Unmarshal(job.Payload, &payload) != nil || payload.RunID != retained.ID {
			t.Fatal("retained purge identity mismatch")
		}
		if complete, deleted, err := repo.PurgeChunk(ctx, job.CurrentLease(), payload, 1000); err != nil || !complete || deleted != 2 {
			t.Fatalf("retained purge closeout: complete=%t deleted=%d err=%v", complete, deleted, err)
		}
	}
}
