//go:build integration

package sourcemutation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
		{name: "connector runtime unavailable", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			// Schema 13 deliberately constrains DAV bindings to runtime_available
			// = TRUE; runtime loss is represented by the connector becoming
			// unavailable, while local bindings use the boolean directly.
			_, err := pool.Exec(ctx, `UPDATE carlina.connector_accounts SET state='revoked',revoked_at=clock_timestamp() WHERE connector_account_id=$1::uuid`, f.ConnectorID)
			return err
		}},
		{name: "grant revoked and revision drift", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp(),grant_revision=grant_revision+1 WHERE source_grant_id=$1::uuid`, f.GrantID)
			return err
		}},
		{name: "credential revoked", mutate: func(ctx context.Context, pool *pgxpool.Pool, f nextcloudMutationFixture) error {
			_, err := pool.Exec(ctx, `UPDATE carlina.connector_credentials SET state='revoked',revoked_at=clock_timestamp(),key_id=NULL,nonce=NULL,ciphertext=NULL,envelope_version=envelope_version+1 WHERE credential_id=$1::uuid`, f.CredentialID)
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

func TestTrashAcceptanceScalePlanPostgreSQL(t *testing.T) {
	if os.Getenv("CARLINA_TRASH_SCALE") != "1" {
		t.Skip("set CARLINA_TRASH_SCALE=1 to run the 140k PostgreSQL plan qualification")
	}
	ctx, pool, repository, _ := openMutationAcceptance(t)
	first := insertMutationFixture(t, ctx, pool, "trash-scale-first")
	second := insertMutationFixture(t, ctx, pool, "trash-scale-second")
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,'contributor','active','exact',1,$2::uuid)`, second.LibraryID, first.UserID); err != nil {
		t.Fatal(err)
	}
	const perLibrary = 70000
	seedTrashScale(t, ctx, pool, first, second, perLibrary)
	page, err := repository.Trash(ctx, first.Actor, TrashOptions{LibraryIDs: []string{first.LibraryID, second.LibraryID}, Limit: 60})
	if err != nil || len(page.Items) != 60 || page.NextCursor == "" {
		t.Fatalf("scale initial page = %d items, cursor=%q, err=%v", len(page.Items), page.NextCursor, err)
	}
	firstPlan := explainTrashAcceptancePlan(t, ctx, pool, []string{first.LibraryID, second.LibraryID}, nil, nil, 61)
	assertTrashAcceptancePlan(t, firstPlan, 2*61)
	last := page.Items[len(page.Items)-1]
	continuationPlan := explainTrashAcceptancePlan(t, ctx, pool, []string{first.LibraryID, second.LibraryID}, &last.TrashedAt, &last.AssetID, 61)
	assertTrashAcceptancePlan(t, continuationPlan, 2*61)
	continuation, err := repository.Trash(ctx, first.Actor, TrashOptions{LibraryIDs: []string{first.LibraryID, second.LibraryID}, Cursor: page.NextCursor, Limit: 60})
	if err != nil || len(continuation.Items) != 60 {
		t.Fatalf("scale continuation page = %d items, err=%v", len(continuation.Items), err)
	}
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
}

func seedTrashScale(t *testing.T, ctx context.Context, pool *pgxpool.Pool, first, second mutationFixture, perLibrary int) {
	t.Helper()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// The production transition trigger intentionally verifies the matching
	// audit row with a per-asset predicate. Running 140k individually valid
	// lifecycle publications through that trigger in one seed transaction makes
	// the fixture quadratic (there is no audit subject index). This is a
	// test-only bulk construction: every FK/check fact is still populated, the
	// role is local to this disposable transaction, and the complete proof is
	// validated immediately after commit below.
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `CREATE TEMP TABLE trash_scale_seed(library_id uuid NOT NULL,blob_id uuid NOT NULL,seq bigint NOT NULL,asset_id uuid NOT NULL,revision_id uuid NOT NULL,mutation_id uuid NOT NULL,job_id uuid NOT NULL,inspection_job_id uuid NOT NULL,PRIMARY KEY(library_id,seq)) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO trash_scale_seed(library_id,blob_id,seq,asset_id,revision_id,mutation_id,job_id,inspection_job_id) SELECT $1::uuid,$2::uuid,n,gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid() FROM generate_series(1,$5::bigint) n UNION ALL SELECT $3::uuid,$4::uuid,n,gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid() FROM generate_series(1,$5::bigint) n`, first.LibraryID, first.BlobID, second.LibraryID, second.BlobID, perLibrary); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.assets(asset_id,library_id,state,current_revision_id) SELECT asset_id,library_id,'active',revision_id FROM trash_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,state,result,finished_at) SELECT inspection_job_id,'source','source.inspect','succeeded','{}'::jsonb,clock_timestamp() FROM trash_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_revisions(revision_id,asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) SELECT revision_id,asset_id,library_id,blob_id,1,'scale-'||seq||'.jpg','image/jpeg',128,repeat('a',64),'ready',24,16,24,16,1,'acceptance-v1',clock_timestamp(),inspection_job_id FROM trash_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.jobs(job_id,queue,kind,payload,state,priority,idempotency_key,max_attempts) SELECT job_id,'source','source.mutation',jsonb_build_object('mutation_id',mutation_id::text,'execution_generation',1),'queued',900,'source.mutation.'||mutation_id::text,5 FROM trash_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_mutation_intents(mutation_id,asset_id,library_id,observed_revision_id,execution_generation,operation,target_kind,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) SELECT mutation_id,asset_id,library_id,revision_id,1,'trash','managed_original',$1::uuid,$2::uuid,'scale-trash-'||seq||'-'||asset_id::text,'scale-trash-'||seq||'-'||asset_id::text,repeat('c',64) FROM trash_scale_seed`, first.UserID, first.Actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_lifecycle_events(asset_id,library_id,mutation_id,generation,operation,transition,from_state,to_state,observed_revision_id) SELECT asset_id,library_id,mutation_id,1,'trash','requested','active','trash_pending',revision_id FROM trash_scale_seed`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) SELECT $1::uuid,$2::uuid,library_id,'source_mutation.trash','source_mutation',mutation_id::text,'success','scale-trash-'||seq||'-'||asset_id::text,jsonb_build_object('operation','trash','transition','requested','generation',1) FROM trash_scale_seed`, first.UserID, first.Actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets a SET state='trash_pending',lifecycle_generation=1,lifecycle_mutation_id=s.mutation_id,trashed_at=clock_timestamp()-(s.seq%100000)::double precision*interval '1 second',updated_at=clock_timestamp() FROM trash_scale_seed s WHERE a.asset_id=s.asset_id AND a.library_id=s.library_id`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.trash_library_projection_states SET generation=generation+1,last_projection_xid=pg_current_xact_id() WHERE library_id IN ($1::uuid,$2::uuid)`, first.LibraryID, second.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='origin'`); err != nil {
		t.Fatal(err)
	}
	// The replica-mode bulk construction deliberately suppresses the normal
	// assets_retention_hold_seed trigger. Restore the production invariant
	// before commit so this corpus exercises the actual Trash inner join.
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.asset_retention_hold_states(asset_id,library_id) SELECT asset_id,library_id FROM trash_scale_seed ON CONFLICT (asset_id) DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	validateTrashScaleSeed(t, ctx, pool, first, second, perLibrary*2)
	// A fresh disposable database has no optimizer statistics yet. Refresh the
	// tables that determine the lifecycle candidate join so the plan measures
	// normal post-ingest behavior rather than a pre-analyze cold estimate.
	for _, table := range []string{"carlina.assets", "carlina.asset_revisions", "carlina.blobs", "carlina.asset_retention_hold_states", "carlina.retention_library_policy_states"} {
		if _, err = pool.Exec(ctx, "ANALYZE "+table); err != nil {
			t.Fatal(err)
		}
	}
}

func validateTrashScaleSeed(t *testing.T, ctx context.Context, pool *pgxpool.Pool, first, second mutationFixture, want int) {
	t.Helper()
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.assets a JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.library_id=a.library_id AND r.revision_id=a.current_revision_id JOIN carlina.blobs b ON b.blob_id=r.blob_id AND b.library_id=r.library_id WHERE a.library_id IN ($1::uuid,$2::uuid) AND r.source_filename LIKE 'scale-%' AND a.state='trash_pending' AND a.lifecycle_generation=1 AND a.source_attachment_generation=0 AND r.state='ready' AND b.state='available' AND b.purpose='original'`, first.LibraryID, second.LibraryID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != want {
		t.Fatalf("scale lifecycle heads=%d, want %d", rows, want)
	}
	var holdCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_retention_hold_states h JOIN carlina.assets a ON a.asset_id=h.asset_id AND a.library_id=h.library_id JOIN carlina.asset_revisions r ON r.revision_id=a.current_revision_id AND r.asset_id=a.asset_id AND r.library_id=a.library_id WHERE a.library_id IN ($1::uuid,$2::uuid) AND r.source_filename LIKE 'scale-%' AND h.generation=0 AND h.head_hold_revision_id IS NULL AND NOT h.held`, first.LibraryID, second.LibraryID).Scan(&holdCount); err != nil {
		t.Fatal(err)
	}
	if holdCount != want {
		t.Fatalf("scale inactive retention holds=%d, want %d", holdCount, want)
	}
	var intentCount, eventCount, jobCount, auditCount int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.source_mutation_intents WHERE idempotency_key LIKE 'scale-trash-%'),(SELECT count(*) FROM carlina.asset_lifecycle_events e JOIN carlina.source_mutation_intents i ON i.mutation_id=e.mutation_id WHERE i.idempotency_key LIKE 'scale-trash-%' AND e.transition='requested'),(SELECT count(*) FROM carlina.jobs WHERE idempotency_key LIKE 'source.mutation.%' AND idempotency_key IN (SELECT 'source.mutation.'||mutation_id::text FROM carlina.source_mutation_intents WHERE idempotency_key LIKE 'scale-trash-%')),(SELECT count(*) FROM carlina.audit_events WHERE request_id LIKE 'scale-trash-%')`).Scan(&intentCount, &eventCount, &jobCount, &auditCount); err != nil {
		t.Fatal(err)
	}
	if intentCount != want || eventCount != want || jobCount != want || auditCount != want {
		t.Fatalf("scale proof counts intents=%d events=%d jobs=%d audits=%d, want %d each", intentCount, eventCount, jobCount, auditCount, want)
	}
	var invalid int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_mutation_intents i JOIN carlina.assets a ON a.lifecycle_mutation_id=i.mutation_id AND a.asset_id=i.asset_id AND a.library_id=i.library_id JOIN carlina.asset_lifecycle_events e ON e.mutation_id=i.mutation_id AND e.asset_id=i.asset_id AND e.library_id=i.library_id AND e.generation=1 JOIN carlina.jobs j ON j.idempotency_key='source.mutation.'||i.mutation_id::text WHERE i.idempotency_key LIKE 'scale-trash-%' AND (i.operation<>'trash' OR i.target_kind<>'managed_original' OR i.execution_generation<>1 OR a.state<>'trash_pending' OR e.transition<>'requested' OR e.from_state<>'active' OR e.to_state<>'trash_pending' OR j.state<>'queued' OR j.payload<>jsonb_build_object('mutation_id',i.mutation_id::text,'execution_generation',1))`).Scan(&invalid); err != nil {
		t.Fatal(err)
	}
	if invalid != 0 {
		t.Fatalf("scale lifecycle proof mismatches=%d", invalid)
	}
	var epoch, linked int64
	if err := pool.QueryRow(ctx, `SELECT min(p.generation),count(*) FILTER (WHERE e.xmin::text::xid8=p.last_projection_xid) FROM carlina.trash_library_projection_states p JOIN carlina.asset_lifecycle_events e ON e.library_id=p.library_id WHERE p.library_id IN ($1::uuid,$2::uuid) AND e.generation=1 AND e.asset_id IN (SELECT a.asset_id FROM carlina.assets a JOIN carlina.asset_revisions r ON r.asset_id=a.asset_id AND r.library_id=a.library_id AND r.revision_id=a.current_revision_id WHERE r.source_filename LIKE 'scale-%')`, first.LibraryID, second.LibraryID).Scan(&epoch, &linked); err != nil {
		t.Fatal(err)
	}
	if epoch != 1 || linked != int64(want) {
		t.Fatalf("scale projection epoch=%d linked_events=%d, want epoch=1 and %d linked events", epoch, linked, want)
	}
}

func explainTrashAcceptancePlan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraries []string, beforeAt *time.Time, beforeID *string, limit int) []byte {
	t.Helper()
	var raw []byte
	if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, BUFFERS, COSTS OFF, FORMAT JSON)`+trashItemsQuery, libraries, beforeAt, beforeID, limit).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	t.Logf("Trash EXPLAIN ANALYZE/BUFFERS (limit=%d,cursor=%t): %s", limit, beforeAt != nil, trashPlanTimingSummary(raw))
	return raw
}

func trashPlanTimingSummary(raw []byte) string {
	var document []map[string]any
	if err := json.Unmarshal(raw, &document); err != nil || len(document) == 0 {
		return fmt.Sprintf("unparseable plan (%d bytes)", len(raw))
	}
	top := document[0]
	plan, _ := top["Plan"].(map[string]any)
	return fmt.Sprintf("planning_ms=%v execution_ms=%v root_shared_hit=%v root_shared_read=%v root_temp_read=%v root_temp_written=%v root_actual_rows=%v", top["Planning Time"], top["Execution Time"], plan["Shared Hit Blocks"], plan["Shared Read Blocks"], plan["Temp Read Blocks"], plan["Temp Written Blocks"], plan["Actual Rows"])
}

func assertTrashAcceptancePlan(t *testing.T, raw []byte, candidateBound int) {
	t.Helper()
	lower := strings.ToLower(string(raw))
	for _, forbidden := range []string{"asset_lifecycle_events", "offset", "derivative"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("Trash plan contains forbidden %q: %s", forbidden, raw)
		}
	}
	if !strings.Contains(lower, "assets_library_trash") || !strings.Contains(lower, "\"sort\"") {
		t.Fatalf("Trash plan did not show partial index and bounded merge sort: %s", raw)
	}
	var document []map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	maxSortRows := 0.0
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if strings.EqualFold(fmt.Sprint(node["Node Type"]), "Sort") {
			if rows, ok := node["Actual Rows"].(float64); ok && rows > maxSortRows {
				maxSortRows = rows
			}
		}
		for _, value := range node {
			switch child := value.(type) {
			case map[string]any:
				walk(child)
			case []any:
				for _, entry := range child {
					if childNode, ok := entry.(map[string]any); ok {
						walk(childNode)
					}
				}
			}
		}
	}
	for _, entry := range document {
		walk(entry)
	}
	if maxSortRows > float64(candidateBound) {
		t.Fatalf("Trash merge sort processed %.0f rows, bound=%d: %s", maxSortRows, candidateBound, raw)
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
