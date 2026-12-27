//go:build integration

package sourcemutation

import (
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
)

func TestTrashManagedPageCursorAndEpochGuardsPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	fixture := insertMutationFixture(t, ctx, pool, "trash-page")
	pending, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "trash-page-command"})
	if err != nil || pending.LifecycleState != TrashPending {
		t.Fatalf("Apply() = %#v, %v", pending, err)
	}
	retentionRepository, err := retention.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	managedHold, err := retentionRepository.ApplyHold(ctx, retention.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "trash-managed-hold"}, retention.HoldInput{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: retention.ApplyHold, IdempotencyKey: "trash-managed-hold"})
	if err != nil || !managedHold.Held || managedHold.State != retention.Held {
		t.Fatalf("managed hold status=%+v err=%v, want held", managedHold, err)
	}
	second := insertMutationAssetInLibrary(t, ctx, pool, fixture, "trash-page-second")
	if _, err = repository.Apply(ctx, second.Actor, Input{AssetID: second.AssetID, ExpectedRevisionID: second.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "trash-page-second-command"}); err != nil {
		t.Fatal(err)
	}
	page, err := repository.Trash(ctx, fixture.Actor, TrashOptions{Limit: 1})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("Trash() = %#v, %v", page, err)
	}
	item := page.Items[0]
	if item.LibraryID != fixture.LibraryID || item.Filename == "" || item.TrashedAt.IsZero() || item.LifecycleState != TrashPending || item.Generation != 1 {
		t.Fatalf("unsafe or incomplete Trash item: %#v", item)
	}
	// A direct lifecycle rewrite has no same-transaction projection advance.
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET state='trashed',lifecycle_generation=2 WHERE asset_id=$1::uuid`, fixture.AssetID); err == nil {
		t.Fatal("direct lifecycle update unexpectedly succeeded")
	}
	// The projection cannot be bumped independently of immutable lifecycle proof.
	if _, err = pool.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, fixture.LibraryID); err == nil || !strings.Contains(err.Error(), "same-transaction lifecycle, retention or purge event") {
		t.Fatalf("arbitrary trash epoch update = %v", err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET trashed_at=clock_timestamp() WHERE asset_id=$1::uuid`, fixture.AssetID); err == nil || !strings.Contains(err.Error(), "trashed_at") {
		t.Fatalf("direct trashed_at update = %v", err)
	}

	// A legal terminal transition advances the epoch and invalidates the cursor.
	if pending.ActiveMutation == nil {
		t.Fatal("pending managed Trash status lacked active mutation")
	}
	claimed := claimExactMutationJob(t, ctx, pool, jobRepository, pending.ActiveMutation.MutationID, "trash-page-worker")
	if err = repository.ProcessSourceMutation(ctx, claimed); err != nil {
		t.Fatalf("ProcessSourceMutation() = %v", err)
	}
	if page.NextCursor == "" {
		t.Fatal("first Trash page lacked a continuation cursor")
	}
	if _, err = repository.Trash(ctx, fixture.Actor, TrashOptions{Cursor: page.NextCursor, Limit: 1}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("old cursor after lifecycle epoch = %v, want ErrInvalidInput", err)
	}
}

func TestTrashNextcloudPendingAndUnauthorizedScopePostgreSQL(t *testing.T) {
	ctx, pool, repository, _ := openMutationAcceptance(t)
	fixture := insertNextcloudMutationFixture(t, ctx, pool, "trash-nextcloud-page")
	if _, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "trash-nextcloud-page-command"}); err != nil {
		t.Fatal(err)
	}
	retentionRepository, err := retention.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	hold, err := retentionRepository.ApplyHold(ctx, retention.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash, RequestID: "trash-nextcloud-hold"}, retention.HoldInput{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: retention.ApplyHold, IdempotencyKey: "trash-nextcloud-hold"})
	if err != nil || !hold.Held || hold.State != retention.ExternalRetention {
		t.Fatalf("nextcloud hold status=%+v err=%v, want held external_retention", hold, err)
	}
	page, err := repository.Trash(ctx, fixture.Actor, TrashOptions{LibraryIDs: []string{fixture.LibraryID}})
	if err != nil || len(page.Items) != 1 || page.Items[0].AssetID != fixture.AssetID || page.Items[0].LifecycleState != TrashPending || page.Items[0].RetentionState != RetentionExternalRetention {
		t.Fatalf("nextcloud pending Trash() = %#v, %v", page, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_bindings SET state='revoked' WHERE source_binding_id=$1::uuid`, fixture.BindingID); err != nil {
		t.Fatal(err)
	}
	if _, err := retentionRepository.HoldStatus(ctx, retention.Actor{UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID, CSRFHash: fixture.Actor.CSRFHash}, fixture.AssetID); !errors.Is(err, retention.ErrNotFound) {
		t.Fatalf("source-revoked retention hold status=%v, want opaque not found", err)
	}
	var foreignLibrary string
	if err = pool.QueryRow(ctx, `SELECT library_id::text FROM carlina.libraries WHERE library_id<>$1::uuid LIMIT 1`, fixture.LibraryID).Scan(&foreignLibrary); err == nil {
		if _, err = repository.Trash(ctx, fixture.Actor, TrashOptions{LibraryIDs: []string{foreignLibrary}}); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("foreign Trash scope = %v, want ErrAccessDenied", err)
		}
	}
}
