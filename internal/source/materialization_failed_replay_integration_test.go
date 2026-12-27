//go:build integration

package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestPreparationSkipsPhotosThatCannotBeImportedPostgreSQL(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	initializeSourceFailedReplayCredentialAuthority(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("direct request for a damaged photo is a conflict", func(t *testing.T) {
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer transaction.Rollback(ctx) //nolint:errcheck
		fixture := createCurrentTerminalDecodeReplayFixture(t, ctx, transaction, true)
		beforeMaterializations, beforeJobs := materializationReplayCounts(t, ctx, transaction, fixture.objectID)
		beforeJobID := materializationReplayJobID(t, ctx, transaction, fixture.materializationID)
		_, err = repository.requestMaterializationTx(ctx, transaction,
			identity.Session{User: identity.User{ID: fixture.userID}}, fixture.sourceBindingID,
			fixture.objectID, "failed-replay-direct-request")
		if !errors.Is(err, ErrConflict) || !errors.Is(err, errSourceObjectNotMaterializable) {
			t.Fatalf("requestMaterializationTx(exact current terminal decode) = %v, want ErrConflict and terminal per-object sentinel", err)
		}
		afterMaterializations, afterJobs := materializationReplayCounts(t, ctx, transaction, fixture.objectID)
		if beforeMaterializations != afterMaterializations || beforeJobs != afterJobs {
			t.Fatalf("direct request changed replay facts: materializations %d->%d jobs %d->%d",
				beforeMaterializations, afterMaterializations, beforeJobs, afterJobs)
		}
		if afterJobID := materializationReplayJobID(t, ctx, transaction, fixture.materializationID); afterJobID != beforeJobID {
			t.Fatalf("direct terminal request changed materialization job %q to %q", beforeJobID, afterJobID)
		}
		assertFailedReplayProjectionUnchanged(t, ctx, transaction, fixture)
	})

	for _, test := range []struct {
		name    string
		current bool
		mutate  func(context.Context, pgx.Tx, materializationReplayFixture) error
	}{
		{
			name: "historical failed revision is not current", current: false,
			mutate: func(ctx context.Context, tx pgx.Tx, fixture materializationReplayFixture) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid`,
					fixture.assetID, fixture.currentRevisionID)
				return err
			},
		},
		{
			name: "different inspection failure code", current: true,
			mutate: func(ctx context.Context, tx pgx.Tx, fixture materializationReplayFixture) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.jobs SET last_error_code = 'media.invalid_image'
					WHERE job_id = (SELECT inspection_job_id FROM carlina.asset_revisions WHERE revision_id = $1::uuid)`,
					fixture.historicalRevisionID)
				return err
			},
		},
		{
			name: "source blob unavailable", current: true,
			mutate: func(ctx context.Context, tx pgx.Tx, fixture materializationReplayFixture) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.blobs SET state = 'orphaned'
					WHERE blob_id = (SELECT cache_blob_id FROM carlina.source_materializations WHERE materialization_id = $1::uuid)`,
					fixture.materializationID)
				return err
			},
		},
		{
			name: "source blob has another purpose", current: true,
			mutate: func(ctx context.Context, tx pgx.Tx, fixture materializationReplayFixture) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.blobs SET purpose = 'cache'
					WHERE blob_id = (SELECT cache_blob_id FROM carlina.source_materializations WHERE materialization_id = $1::uuid)`,
					fixture.materializationID)
				return err
			},
		},
		{
			name: "revision witness differs", current: true,
			mutate: func(ctx context.Context, tx pgx.Tx, fixture materializationReplayFixture) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.asset_revisions SET source_filename = 'different.jpg'
					WHERE revision_id = $1::uuid`, fixture.historicalRevisionID)
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			transaction, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer transaction.Rollback(ctx) //nolint:errcheck
			fixture := createCurrentTerminalDecodeReplayFixture(t, ctx, transaction, test.current)
			if err := test.mutate(ctx, transaction, fixture); err != nil {
				t.Fatal(err)
			}
			beforeMaterializations, beforeJobs := materializationReplayCounts(t, ctx, transaction, fixture.objectID)
			_, err = repository.requestMaterializationTx(ctx, transaction,
				identity.Session{User: identity.User{ID: fixture.userID}}, fixture.sourceBindingID,
				fixture.objectID, "failed-replay-negative:"+test.name)
			if !errors.Is(err, ErrConflict) || !errors.Is(err, errSourceObjectNotMaterializable) {
				t.Fatalf("requestMaterializationTx(%s) = %v, want a conflict that concerns only this photo", test.name, err)
			}
			afterMaterializations, afterJobs := materializationReplayCounts(t, ctx, transaction, fixture.objectID)
			if beforeMaterializations != afterMaterializations || beforeJobs != afterJobs {
				t.Fatalf("negative replay changed durable work: materializations %d->%d jobs %d->%d",
					beforeMaterializations, afterMaterializations, beforeJobs, afterJobs)
			}
		})
	}

	// The full preparation method owns and commits its own transaction, so this
	// synthetic fixture is committed only after the rollback-only direct probes.
	// The parent-owned disposable database is removed after this acceptance run.
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	fixture := createCurrentTerminalDecodeReplayFixture(t, ctx, transaction, true)
	healthyObjectID := insertHealthyDAVReplayObject(t, ctx, transaction, fixture)
	failedMaterializationJobID := materializationReplayJobID(t, ctx, transaction, fixture.materializationID)
	snapshot := loadReplayPreparationSnapshot(t, ctx, transaction, fixture.sourceBindingID)
	started, err := repository.startPreparationTx(ctx, transaction, queryReplayScanID(t, ctx, transaction, fixture.objectID),
		snapshot, identity.Session{User: identity.User{ID: fixture.userID}}, "failed-replay-bulk-preparation")
	if err != nil || !started.Created || started.Preparation.EligibleCount != 2 {
		_ = transaction.Rollback(ctx)
		t.Fatalf("startPreparationTx(terminal replay) = %+v, %v; want a two-object frontier", started, err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	jobID, payload := sourcePreparationJob(t, ctx, pool, started.Preparation.ID)
	lease := claimExactPreparationJob(t, ctx, pool, jobID)
	batch, err := repository.processPreparationBatch(ctx, lease, payload, 16)
	if err != nil || batch.State != "enqueued" {
		t.Fatalf("processPreparationBatch(terminal replay plus healthy item) = %+v, %v; want enqueued", batch, err)
	}
	state, processed, enqueued, replayed, skipped, _, _ := sourcePreparationState(t, ctx, pool, started.Preparation.ID)
	if state != "enqueued" || processed != 2 || enqueued != 1 || replayed != 0 || skipped != 1 {
		t.Fatalf("preparation outcome state=%q processed=%d enqueued=%d replayed=%d skipped=%d; want enqueued/2/1/0/1",
			state, processed, enqueued, replayed, skipped)
	}
	assertFailedReplayProjectionUnchanged(t, ctx, pool, fixture)
	if afterJobID := materializationReplayJobID(t, ctx, pool, fixture.materializationID); afterJobID != failedMaterializationJobID {
		t.Fatalf("preparation changed terminal cached materialization job %q to %q", failedMaterializationJobID, afterJobID)
	}
	var healthyMaterializations, healthyQueuedJobs int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_materializations
		WHERE source_object_id = $1::uuid AND state = 'requested'`, healthyObjectID).Scan(&healthyMaterializations); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_materializations AS materialization
		JOIN carlina.jobs AS job ON job.job_id = materialization.materialization_job_id
		WHERE materialization.source_object_id = $1::uuid AND job.queue = 'source'
		  AND job.kind = 'source.materialize' AND job.state = 'queued'`, healthyObjectID).Scan(&healthyQueuedJobs); err != nil {
		t.Fatal(err)
	}
	if healthyMaterializations != 1 || healthyQueuedJobs != 1 {
		t.Fatalf("healthy DAV replay created materializations=%d queued jobs=%d; want one each", healthyMaterializations, healthyQueuedJobs)
	}
}

func createCurrentTerminalDecodeReplayFixture(t *testing.T, ctx context.Context, transaction pgx.Tx,
	current bool,
) materializationReplayFixture {
	t.Helper()
	fixture := createMaterializationReplayFixture(t, ctx, transaction, true)
	seedMaterializationReplayAccess(t, ctx, transaction, fixture)
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.blobs AS blob
		SET purpose = 'source', object_key = 'sources/' || blob.library_id::text || '/' || blob.sha256
		WHERE blob.blob_id = (
			SELECT materialization.cache_blob_id
			FROM carlina.source_materializations AS materialization
			WHERE materialization.materialization_id = $1::uuid
		)
	`, fixture.materializationID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.asset_revisions
		SET state = 'failed', inspection_error_code = 'media.decode_failed', inspected_at = clock_timestamp()
		WHERE revision_id = $1::uuid
	`, fixture.historicalRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = 'dead', result = NULL, last_error_code = 'media.decode_failed',
			last_error_message = 'synthetic decode failure', finished_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE job_id = (
			SELECT inspection_job_id FROM carlina.asset_revisions WHERE revision_id = $1::uuid
		)
	`, fixture.historicalRevisionID); err != nil {
		t.Fatal(err)
	}
	if current {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid
		`, fixture.assetID, fixture.historicalRevisionID); err != nil {
			t.Fatal(err)
		}
	}
	return fixture
}

func initializeSourceFailedReplayCredentialAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	cipher, err := identity.NewCredentialCipher("source-failed-replay", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	keyService, err := credentialkeys.NewService(pool, jobRepository, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if err := keyService.Synchronize(ctx); err != nil {
		t.Fatalf("initialize disposable target credential authority: %v", err)
	}
}

func seedMaterializationReplayAccess(t *testing.T, ctx context.Context, transaction pgx.Tx,
	fixture materializationReplayFixture,
) {
	t.Helper()
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)
	`, fixture.libraryID, fixture.userID); err != nil {
		t.Fatal(err)
	}
	var activeKeyID string
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(credential_active_key_id, '')
		FROM carlina.installation WHERE singleton
	`).Scan(&activeKeyID); err != nil {
		t.Fatal(err)
	}
	if activeKeyID == "" {
		t.Fatal("credential key authority is incomplete in the empty replay target")
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.connector_credentials
			(connector_account_id, secret_kind, key_id, nonce, ciphertext)
		VALUES ($1::uuid, 'app_password', $2, $3, $4)
	`, fixture.connectorID, activeKeyID, []byte("012345678901"), []byte("01234567890123456")); err != nil {
		t.Fatal(err)
	}
}

func insertHealthyDAVReplayObject(t *testing.T, ctx context.Context, transaction pgx.Tx,
	fixture materializationReplayFixture,
) string {
	t.Helper()
	var scanID, objectID string
	if err := transaction.QueryRow(ctx, `
		SELECT seen_scan_id::text FROM carlina.source_objects WHERE source_object_id = $1::uuid
	`, fixture.objectID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id,
			external_id, identity_kind, path, name, is_collection, media_type, etag,
			content_length, modified_at, permissions, state, seen_scan_id
		)
		VALUES ($1::uuid, $1::uuid, $2::uuid, $3::uuid,
			'fileid:healthy-replay-target', 'fileid', '/Photos/healthy-replay-target.jpg',
			'healthy-replay-target.jpg', FALSE, 'image/jpeg', '"healthy-v1"', 64,
			'2024-03-03T04:05:06Z'::timestamptz, 'D', 'active', $4::uuid)
		RETURNING source_object_id::text
	`, fixture.sourceBindingID, fixture.connectorID, fixture.libraryID, scanID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	return objectID
}

func loadReplayPreparationSnapshot(t *testing.T, ctx context.Context, transaction pgx.Tx, bindingID string) preparationSnapshot {
	t.Helper()
	var snapshot preparationSnapshot
	if err := transaction.QueryRow(ctx, `
		SELECT binding.source_binding_id::text, binding.library_id::text, binding.kind,
			policy.policy_id::text, binding.selection_generation, policy.definition_digest,
			binding.authority_revision
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		WHERE binding.source_binding_id = $1::uuid
	`, bindingID).Scan(&snapshot.BindingID, &snapshot.LibraryID, &snapshot.Kind, &snapshot.PolicyID,
		&snapshot.SelectionGeneration, &snapshot.SelectionDigest, &snapshot.AuthorityRevision); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func queryReplayScanID(t *testing.T, ctx context.Context, transaction pgx.Tx, objectID string) string {
	t.Helper()
	var scanID string
	if err := transaction.QueryRow(ctx, `
		SELECT seen_scan_id::text FROM carlina.source_objects WHERE source_object_id = $1::uuid
	`, objectID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	return scanID
}

func materializationReplayCounts(t *testing.T, ctx context.Context, transaction pgx.Tx, objectID string) (materializations, jobs int) {
	t.Helper()
	if err := transaction.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_materializations WHERE source_object_id = $1::uuid
	`, objectID).Scan(&materializations); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs`).Scan(&jobs); err != nil {
		t.Fatal(err)
	}
	return materializations, jobs
}

func materializationReplayJobID(t *testing.T, ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, materializationID string) string {
	t.Helper()
	var jobID string
	if err := queryer.QueryRow(ctx, `
		SELECT materialization_job_id::text FROM carlina.source_materializations
		WHERE materialization_id = $1::uuid
	`, materializationID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	return jobID
}

func assertFailedReplayProjectionUnchanged(t *testing.T, ctx context.Context, queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, fixture materializationReplayFixture) {
	t.Helper()
	var state, revisionState, currentRevisionID, jobState, errorCode, blobPurpose, blobState string
	var requestRevision int64
	if err := queryer.QueryRow(ctx, `
		SELECT materialization.state, materialization.request_revision,
			revision.state, asset.current_revision_id::text,
			inspection.state, inspection.last_error_code, blob.purpose, blob.state
		FROM carlina.source_materializations AS materialization
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = materialization.revision_id
		JOIN carlina.assets AS asset ON asset.asset_id = materialization.asset_id
		JOIN carlina.jobs AS inspection ON inspection.job_id = materialization.inspection_job_id
		JOIN carlina.blobs AS blob ON blob.blob_id = materialization.cache_blob_id
		WHERE materialization.materialization_id = $1::uuid
	`, fixture.materializationID).Scan(&state, &requestRevision, &revisionState, &currentRevisionID,
		&jobState, &errorCode, &blobPurpose, &blobState); err != nil {
		t.Fatal(err)
	}
	if state != "cached" || requestRevision != 1 || revisionState != "failed" ||
		currentRevisionID != fixture.historicalRevisionID || jobState != "dead" ||
		errorCode != "media.decode_failed" || blobPurpose != "source" || blobState != "available" {
		t.Fatalf("terminal decode replay changed: materialization=%q/%d revision=%q current=%q inspection=%q/%q blob=%q/%q",
			state, requestRevision, revisionState, currentRevisionID, jobState, errorCode, blobPurpose, blobState)
	}
}
