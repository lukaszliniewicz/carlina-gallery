//go:build integration

package search

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestListRunsCapsRecentHistoryAndRetainsOldestActiveRun(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, "recent."+suffix)
	definitionDigest := hexDigest("recent-history:" + suffix)
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool), []ProviderDefinition{{
		Key: "recent." + suffix, Kind: ProviderOpenCLIP, DisplayName: "Recent history fixture",
		ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}}, []SpaceDefinition{{
		ProviderKey: "recent." + suffix, Key: "recent." + suffix, Version: 1, DisplayName: "Recent history fixture",
		ModelID: "test-model", ModelRevision: "test-revision", Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("b", 64), InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: definitionDigest,
	}})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %d spaces, %v", len(spaces), err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID, strings.Repeat("a", 64), definitionDigest, true); err != nil {
		t.Fatal(err)
	}
	oldest := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	if !oldest.Active {
		t.Fatal("oldest fixture run did not become active")
	}
	type pendingRun struct{ actorID, runID string }
	pending := make([]pendingRun, 0, 105)
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, run := range pending {
			if _, err := repository.CancelRun(cleanupContext, run.actorID, run.runID, "recent-history-fixture-cleanup"); err != nil {
				t.Errorf("cancel history fixture run: %v", err)
			}
		}
	})
	var newest Run
	for index := 0; index < 104; index++ {
		newest, err = repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true, LibraryID: fixture.LibraryID, SpaceID: spaces[0].ID, CreatedBy: fixture.UserID, RequestID: "recent." + suffix + "." + strconv.Itoa(index)})
		if err != nil {
			t.Fatalf("create history run %d: %v", index, err)
		}
		pending = append(pending, pendingRun{actorID: fixture.UserID, runID: newest.ID})
	}
	other := insertEmbeddingFixture(t, ctx, pool, "other."+suffix)
	otherRun, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true, LibraryID: other.LibraryID, SpaceID: spaces[0].ID, CreatedBy: other.UserID, RequestID: "recent.other." + suffix})
	if err != nil {
		t.Fatal(err)
	}
	pending = append(pending, pendingRun{actorID: other.UserID, runID: otherRun.ID})
	// Grant the querying user access to the other library as well, so library
	// filtering is proven independently from the membership predicate.
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'owner',$2::uuid)`, other.LibraryID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	otherRuns, err := repository.ListRuns(ctx, fixture.UserID, other.LibraryID)
	if err != nil || len(otherRuns) != 1 || otherRuns[0].ID != otherRun.ID {
		t.Fatalf("accessible other library history = %d rows, %v", len(otherRuns), err)
	}
	runs, err := repository.ListRuns(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 100 || runs[0].ID != oldest.ID || !runs[0].Active || runs[1].ID != newest.ID {
		t.Fatalf("bounded history = %d rows, active/newest retained=%t/%t", len(runs), len(runs) > 0 && runs[0].ID == oldest.ID, len(runs) > 1 && runs[1].ID == newest.ID)
	}
	for index, run := range runs {
		if run.LibraryID != fixture.LibraryID || run.ID == otherRun.ID {
			t.Fatal("other-library run escaped the library predicate")
		}
		if index > 1 && runs[index-1].Generation <= run.Generation {
			t.Fatal("recent inactive history is not in descending generation order")
		}
	}
	if runs[len(runs)-1].Generation != newest.Generation-98 {
		t.Fatal("history did not retain the newest 99 inactive runs")
	}
	denied, err := repository.ListRuns(ctx, other.UserID, fixture.LibraryID)
	if err != nil || len(denied) != 0 {
		t.Fatalf("nonmember history = %d rows, %v", len(denied), err)
	}
}
