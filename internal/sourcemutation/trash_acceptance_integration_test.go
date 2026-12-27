//go:build integration

package sourcemutation

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// This file is deliberately separate from the focused Trash tests.  It uses
// disposable PostgreSQL state to qualify the projection's lifecycle fences,
// source-authority redaction, and the bounded keyset plan.  Nothing here
// contacts or mutates a real source connector.

func TestTrashAcceptanceManagedLibrariesTieCursorAndProjectionGuardsPostgreSQL(t *testing.T) {
	ctx, pool, repository, _ := openMutationAcceptance(t)
	first := insertMutationFixture(t, ctx, pool, "trash-acceptance-first")
	secondLibrary := insertMutationFixture(t, ctx, pool, "trash-acceptance-second")
	second := secondLibrary
	second.Actor = first.Actor
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'contributor','active','exact',1,$2::uuid)`, second.LibraryID, first.UserID); err != nil {
		t.Fatal(err)
	}
	third := insertMutationAssetInLibrary(t, ctx, pool, first, "trash-acceptance-third")

	inputs := []struct {
		fixture mutationFixture
		key     string
	}{
		{first, "trash-acceptance-first"},
		{third, "trash-acceptance-third"},
		{second, "trash-acceptance-second"},
	}
	for _, item := range inputs {
		status, err := repository.Apply(ctx, first.Actor, Input{
			AssetID: item.fixture.AssetID, ExpectedRevisionID: item.fixture.RevisionID,
			ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: item.key,
		})
		if err != nil || status.LifecycleState != TrashPending {
			t.Fatalf("Apply(%s) = %+v, %v", item.fixture.AssetID, status, err)
		}
	}

	var beforeReplay int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.trash_library_projection_states WHERE library_id=$1::uuid`, first.LibraryID).Scan(&beforeReplay); err != nil {
		t.Fatal(err)
	}
	replayed, err := repository.Apply(ctx, first.Actor, Input{
		AssetID: first.AssetID, ExpectedRevisionID: first.RevisionID,
		ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "trash-acceptance-first",
	})
	if err != nil || !replayed.Replayed {
		t.Fatalf("exact replay = %+v, %v", replayed, err)
	}
	var afterReplay int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.trash_library_projection_states WHERE library_id=$1::uuid`, first.LibraryID).Scan(&afterReplay); err != nil {
		t.Fatal(err)
	}
	if afterReplay != beforeReplay {
		t.Fatalf("exact replay advanced Trash epoch from %d to %d", beforeReplay, afterReplay)
	}

	// Complete all three pending managed-original heads in one legal lifecycle
	// transaction.  The same timestamp makes the secondary asset_id key the
	// only tie-breaker exercised by the global keyset merge.
	tiedAt := time.Now().UTC().Truncate(time.Microsecond)
	completeManagedTrashAt(t, ctx, pool, []mutationFixture{first, third, second}, tiedAt)
	page, err := repository.Trash(ctx, first.Actor, TrashOptions{Limit: 2})
	if err != nil || len(page.Items) != 2 || page.NextCursor == "" {
		t.Fatalf("first global Trash page = %+v, %v", page, err)
	}
	continuation, err := repository.Trash(ctx, first.Actor, TrashOptions{Cursor: page.NextCursor, Limit: 2})
	if err != nil || len(continuation.Items) != 1 || continuation.NextCursor != "" {
		t.Fatalf("continuation global Trash page = %+v, %v", continuation, err)
	}
	gotIDs := make([]string, 0, len(page.Items)+len(continuation.Items))
	for _, item := range page.Items {
		if item.TrashedAt.UTC() != tiedAt || item.LifecycleState != Trashed || item.Generation != 2 {
			t.Fatalf("incomplete tied Trash item = %+v", item)
		}
		gotIDs = append(gotIDs, item.AssetID)
	}
	for _, item := range continuation.Items {
		if item.TrashedAt.UTC() != tiedAt || item.LifecycleState != Trashed || item.Generation != 2 {
			t.Fatalf("incomplete tied continuation item = %+v", item)
		}
		gotIDs = append(gotIDs, item.AssetID)
	}
	wantIDs := []string{first.AssetID, third.AssetID, second.AssetID}
	sort.Slice(wantIDs, func(i, j int) bool { return wantIDs[i] > wantIDs[j] })
	if !equalStrings(gotIDs, wantIDs) {
		t.Fatalf("global tie order = %v, want asset_id DESC %v", gotIDs, wantIDs)
	}

	// A subsequent legal command in the exact scope invalidates the old cursor.
	fourth := insertMutationAssetInLibrary(t, ctx, pool, first, "trash-acceptance-fourth")
	if _, err = repository.Apply(ctx, first.Actor, Input{AssetID: fourth.AssetID, ExpectedRevisionID: fourth.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "trash-acceptance-fourth"}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Trash(ctx, first.Actor, TrashOptions{Cursor: page.NextCursor, Limit: 2}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("cursor after legal lifecycle transition = %v, want ErrInvalidInput", err)
	}

	// These are intentionally separate autocommit transactions so a rejected
	// statement cannot poison the following guard assertion.
	guard := insertMutationFixture(t, ctx, pool, "trash-acceptance-guards")
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET state='trash_pending',lifecycle_generation=1,trashed_at=clock_timestamp() WHERE asset_id=$1::uuid`, guard.AssetID); err == nil {
		t.Fatal("direct lifecycle transition without event/epoch unexpectedly succeeded")
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, guard.LibraryID); err == nil {
		t.Fatal("epoch bump without current-transaction event unexpectedly succeeded")
	}
	legal := insertMutationFixture(t, ctx, pool, "trash-acceptance-timestamp")
	if _, err = repository.Apply(ctx, legal.Actor, Input{AssetID: legal.AssetID, ExpectedRevisionID: legal.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "trash-acceptance-timestamp"}); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.assets SET trashed_at=clock_timestamp() WHERE asset_id=$1::uuid`, legal.AssetID); err == nil {
		t.Fatal("direct trashed_at-only update unexpectedly succeeded")
	}
}

func TestTrashAcceptanceAuthorityMatrixPostgreSQL(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)

	t.Run("managed session revocation", func(t *testing.T) {
		f := insertMutationFixture(t, ctx, pool, "trash-authority-session")
		trashManagedForAcceptance(t, ctx, repository, f)
		assertTrashVisible(t, ctx, repository, f.Actor, f.AssetID)
		if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance' WHERE session_id=$1::uuid`, f.Actor.SessionID); err != nil {
			t.Fatal(err)
		}
		assertTrashHidden(t, ctx, repository, f.Actor, f.AssetID)
	})

	t.Run("managed membership loss", func(t *testing.T) {
		f := insertMutationFixture(t, ctx, pool, "trash-authority-membership")
		trashManagedForAcceptance(t, ctx, repository, f)
		assertTrashVisible(t, ctx, repository, f.Actor, f.AssetID)
		if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.LibraryID, f.UserID); err != nil {
			t.Fatal(err)
		}
		assertTrashHidden(t, ctx, repository, f.Actor, f.AssetID)
	})

	t.Run("explicit unauthorized library", func(t *testing.T) {
		f := insertMutationFixture(t, ctx, pool, "trash-authority-foreign")
		other := insertMutationFixture(t, ctx, pool, "trash-authority-foreign-other")
		trashManagedForAcceptance(t, ctx, repository, other)
		if _, err := repository.Trash(ctx, f.Actor, TrashOptions{LibraryIDs: []string{other.LibraryID}}); !errors.Is(err, ErrAccessDenied) {
			t.Fatalf("foreign explicit scope = %v, want ErrAccessDenied", err)
		}
	})

	t.Run("local readonly and source backed are not enumerable", func(t *testing.T) {
		f := insertMutationFixture(t, ctx, pool, "trash-authority-local-source")
		insertLocalSourceAuthority(t, ctx, pool, f)
		assertTrashHidden(t, ctx, repository, f.Actor, f.AssetID)
	})

	for _, test := range []struct {
		name   string
		mutate func(context.Context, *pgxpool.Pool, nextcloudMutationFixture) error
	}{
		{name: "binding revoked", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_bindings SET state='revoked' WHERE source_binding_id=$1::uuid`, f.BindingID)
			return err
		}},
		{name: "connector revoked", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.connector_accounts SET state='revoked',revoked_at=clock_timestamp() WHERE connector_account_id=$1::uuid`, f.ConnectorID)
			return err
		}},
		{name: "grant revoked and revision drift", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, f.GrantID)
			return err
		}},
		{name: "credential revoked", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.connector_credentials SET state='revoked',revoked_at=clock_timestamp(),nonce=NULL,ciphertext=NULL WHERE credential_id=$1::uuid`, f.CredentialID)
			return err
		}},
		{name: "current policy excludes", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_selection_decisions SET action='exclude' WHERE source_object_id=$1::uuid AND policy_id=$2::uuid`, f.ObjectID, f.SelectionID)
			return err
		}},
		{name: "owner membership lost", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, f.LibraryID, f.UserID)
			return err
		}},
	} {
		t.Run("nextcloud "+test.name, func(t *testing.T) {
			f := insertNextcloudMutationFixture(t, ctx, pool, "trash-authority-"+strings.ReplaceAll(test.name, " ", "-"))
			trashNextcloudForAcceptance(t, ctx, repository, f)
			assertTrashVisible(t, ctx, repository, f.Actor, f.AssetID)
			if err := test.mutate(ctx, pool, f); err != nil {
				t.Fatalf("authority mutation: %v", err)
			}
			testsupport.Relist(t, pool, f.AssetID)
			assertTrashHidden(t, ctx, repository, f.Actor, f.AssetID)
		})
	}

	// The exact supported lifecycle heads are all visible while their remote
	// evidence remains authoritative: pending -> trashed -> restore_pending.
	nc := insertNextcloudMutationFixture(t, ctx, pool, "trash-authority-heads")
	trashNextcloudForAcceptance(t, ctx, repository, nc)
	assertTrashState(t, ctx, repository, nc.Actor, nc.AssetID, TrashPending)
	processor, err := NewProcessor(repository, &acceptanceNextcloudAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	pendingStatus, err := repository.Status(ctx, nc.Actor, nc.AssetID)
	if err != nil || pendingStatus.ActiveMutation == nil {
		t.Fatalf("pending status = %+v, %v", pendingStatus, err)
	}
	job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, pendingStatus.ActiveMutation.MutationID, "trash-authority-heads-trash")
	if err = processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatal(err)
	}
	assertTrashState(t, ctx, repository, nc.Actor, nc.AssetID, Trashed)
	restore, err := repository.Apply(ctx, nc.Actor, Input{AssetID: nc.AssetID, ExpectedRevisionID: nc.RevisionID, ExpectedGeneration: 2, Operation: Restore, IdempotencyKey: "trash-authority-heads-restore"})
	if err != nil || restore.LifecycleState != RestorePending {
		t.Fatalf("restore pending = %+v, %v", restore, err)
	}
	assertTrashState(t, ctx, repository, nc.Actor, nc.AssetID, RestorePending)
}

func trashManagedForAcceptance(t *testing.T, ctx context.Context, repository *Repository, fixture mutationFixture) {
	t.Helper()
	status, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "acceptance-managed-" + fixture.AssetID})
	if err != nil || status.LifecycleState != TrashPending {
		t.Fatalf("managed Trash fixture = %+v, %v", status, err)
	}
}

func trashNextcloudForAcceptance(t *testing.T, ctx context.Context, repository *Repository, fixture nextcloudMutationFixture) {
	t.Helper()
	status, err := repository.Apply(ctx, fixture.Actor, Input{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.RevisionID, ExpectedGeneration: 0, Operation: Trash, IdempotencyKey: "acceptance-nextcloud-" + fixture.AssetID})
	if err != nil || status.LifecycleState != TrashPending {
		t.Fatalf("Nextcloud Trash fixture = %+v, %v", status, err)
	}
}

func assertTrashVisible(t *testing.T, ctx context.Context, repository *Repository, actor Actor, assetID string) {
	t.Helper()
	page, err := repository.Trash(ctx, actor, TrashOptions{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.AssetID == assetID {
			return
		}
	}
	t.Fatalf("Trash() did not contain known asset %s: %+v", assetID, page)
}

func assertTrashHidden(t *testing.T, ctx context.Context, repository *Repository, actor Actor, assetID string) {
	t.Helper()
	page, err := repository.Trash(ctx, actor, TrashOptions{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.AssetID == assetID {
			t.Fatalf("Trash() retained unauthorized asset %s: %+v", assetID, page)
		}
	}
}

func assertTrashState(t *testing.T, ctx context.Context, repository *Repository, actor Actor, assetID string, want LifecycleState) {
	t.Helper()
	page, err := repository.Trash(ctx, actor, TrashOptions{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		if item.AssetID == assetID {
			if item.LifecycleState != want {
				t.Fatalf("Trash() state=%q, want %q", item.LifecycleState, want)
			}
			return
		}
	}
	t.Fatalf("Trash() did not contain %s in state %q", assetID, want)
}

func completeManagedTrashAt(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixtures []mutationFixture, at time.Time) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	for _, fixture := range fixtures {
		var mutationID, revisionID, userID, sessionID, requestID string
		var generation int64
		if err = tx.QueryRow(ctx, `SELECT a.lifecycle_mutation_id::text,a.current_revision_id::text,a.lifecycle_generation,i.created_by_user_id::text,i.created_by_session_id::text,i.request_id FROM carlina.assets a JOIN carlina.source_mutation_intents i ON i.mutation_id=a.lifecycle_mutation_id WHERE a.asset_id=$1::uuid FOR UPDATE`, fixture.AssetID).Scan(&mutationID, &revisionID, &generation, &userID, &sessionID, &requestID); err != nil {
			t.Fatal(err)
		}
		if generation != 1 {
			t.Fatalf("fixture %s generation=%d, want pending generation 1", fixture.AssetID, generation)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_lifecycle_events(asset_id,library_id,mutation_id,generation,operation,transition,from_state,to_state,observed_revision_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'trash','completed','trash_pending','trashed',$5::uuid)`, fixture.AssetID, fixture.LibraryID, mutationID, generation+1, revisionID); err != nil {
			t.Fatal(err)
		}
		details := `{"operation":"trash","transition":"completed","generation":2}`
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'source_mutation.trash','source_mutation',$4,'success',$5,$6::jsonb)`, userID, sessionID, fixture.LibraryID, mutationID, requestID, details); err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET state='trashed',lifecycle_generation=$2,trashed_at=$3,updated_at=$3 WHERE asset_id=$1::uuid`, fixture.AssetID, generation+1, at); err != nil {
			t.Fatal(err)
		}
	}
	seenLibraries := make(map[string]struct{})
	for _, fixture := range fixtures {
		if _, ok := seenLibraries[fixture.LibraryID]; ok {
			continue
		}
		seenLibraries[fixture.LibraryID] = struct{}{}
		if _, err = tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1 WHERE library_id=$1::uuid`, fixture.LibraryID); err != nil {
			t.Fatal(err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range fixtures {
		testsupport.Relist(t, pool, fixture.AssetID)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
