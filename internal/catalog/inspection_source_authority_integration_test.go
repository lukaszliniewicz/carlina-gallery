//go:build integration

package catalog

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestCompleteInspectionRequiresCurrentSourceAuthorityPostgreSQL(t *testing.T) {
	ctx, pool := openInspectionAuthorityTestDatabase(t)
	for _, test := range []struct {
		name     string
		withdraw func(*testing.T, context.Context, *pgxpool.Pool, catalogSourceVisibilityFixture)
	}{
		{
			name: "revoked source grant",
			withdraw: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture) {
				mustCatalogVisibilityExec(t, ctx, pool, `
					UPDATE carlina.source_grants
					SET state='revoked', revoked_at=clock_timestamp()
					WHERE source_grant_id=$1::uuid`, fixture.SourceGrantID)
			},
		},
		{
			name: "selection exclusion",
			withdraw: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture catalogSourceVisibilityFixture) {
				mustCatalogVisibilityFixtureExec(t, ctx, pool, `
					UPDATE carlina.source_selection_decisions AS decision
					SET action='exclude'
					FROM carlina.source_bindings AS binding
					WHERE decision.source_object_id=$1::uuid
					  AND decision.source_binding_id=binding.source_binding_id
					  AND decision.policy_id=binding.active_policy_id`, fixture.SourceObjectID)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
			filename := "private-marker_2024-02-29_23-59-59.jpg"
			fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool,
				"inspection-source-authority-"+suffix,
				"catalog.inspection-source-authority."+suffix, filename)
			prepared := prepareInspectionAuthorityPublication(t, ctx, pool, fixture, suffix, true)
			test.withdraw(t, ctx, pool, fixture)

			_, err := prepared.repository.CompleteInspection(ctx, prepared.lease, prepared.target, media.Inspection{
				Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24,
				Width: 32, Height: 24, Orientation: 1,
			}, previews.Finished{})
			if !errors.Is(err, ErrSourceAuthorityLost) {
				t.Fatalf("CompleteInspection() error = %v, want ErrSourceAuthorityLost", err)
			}
			var revisionState, inspectionVersion, jobState string
			var dateFacts int
			if err := pool.QueryRow(ctx, `
				SELECT revision.state, COALESCE(revision.inspection_version, ''), job.state,
					(SELECT count(*) FROM carlina.asset_revision_date_facts AS fact
					 WHERE fact.revision_id=revision.revision_id)
				FROM carlina.asset_revisions AS revision
				JOIN carlina.jobs AS job ON job.job_id=revision.inspection_job_id
				WHERE revision.revision_id=$1::uuid`, prepared.target.RevisionID).Scan(
				&revisionState, &inspectionVersion, &jobState, &dateFacts); err != nil {
				t.Fatal(err)
			}
			if revisionState != "pending_metadata" || inspectionVersion != "" ||
				jobState != string(jobs.StateRunning) || dateFacts != 0 {
				t.Fatalf("rejected source inspection effects: revision=%q inspection=%q job=%q date_facts=%d",
					revisionState, inspectionVersion, jobState, dateFacts)
			}
		})
	}
}

func TestCompleteInspectionAcceptsManagedOriginalAuthorityPostgreSQL(t *testing.T) {
	ctx, pool := openInspectionAuthorityTestDatabase(t)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool,
		"inspection-managed-authority-"+suffix,
		"catalog.inspection-managed-authority."+suffix)
	prepared := prepareInspectionAuthorityPublication(t, ctx, pool, fixture, suffix, false)
	completed, err := prepared.repository.CompleteInspection(ctx, prepared.lease, prepared.target, media.Inspection{
		Version: media.InspectionVersion, SourceWidth: 32, SourceHeight: 24,
		Width: 32, Height: 24, Orientation: 1,
	}, previews.Finished{})
	if err != nil || completed.State != jobs.StateSucceeded {
		t.Fatalf("CompleteInspection(managed original) = %+v, %v", completed, err)
	}
}

type inspectionAuthorityPublication struct {
	repository *Repository
	lease      jobs.Lease
	target     InspectionTarget
}

func openInspectionAuthorityTestDatabase(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 12, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("open isolated integration database: %v", err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

func prepareInspectionAuthorityPublication(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture catalogSourceVisibilityFixture, suffix string, sourceBacked bool,
) inspectionAuthorityPublication {
	t.Helper()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	revisionID, assetID := fixture.ManagedRevisionID, fixture.ManagedAssetID
	if sourceBacked {
		revisionID, assetID = fixture.SourceRevisionID, fixture.SourceAssetID
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "media", Kind: "media.inspect",
		Payload:  []byte(`{"revision_id":"` + revisionID + `"}`),
		Priority: 1000, IdempotencyKey: "inspection-source-authority:" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatalf("enqueue inspection fixture: %v", err)
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	if _, err := transaction.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if sourceBacked {
		var sourceBlobID string
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.blobs (
				library_id, store_id, purpose, object_key, sha256, byte_length, media_type
			)
			SELECT revision.library_id, blob.store_id, 'source',
				'sources/' || revision.library_id::text || '/' || revision.sha256,
				revision.sha256, revision.byte_length, revision.media_type
			FROM carlina.asset_revisions AS revision
			JOIN carlina.blobs AS blob ON blob.blob_id=revision.blob_id
			WHERE revision.revision_id=$1::uuid
			RETURNING blob_id::text`, revisionID).Scan(&sourceBlobID); err != nil {
			t.Fatalf("insert logical source witness blob: %v", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.source_materializations
			SET cache_blob_id=$2::uuid, inspection_job_id=$3::uuid,
				updated_at=clock_timestamp()
			WHERE materialization_id=$1::uuid`, fixture.SourceMaterializationID, sourceBlobID, queued.Job.ID); err != nil {
			t.Fatalf("point materialization at logical source witness: %v", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.asset_revisions
			SET blob_id=$2::uuid, state='pending_metadata', inspection_job_id=$3::uuid,
				source_width=NULL, source_height=NULL, width=NULL, height=NULL,
				orientation=NULL, captured_at=NULL, captured_local=NULL,
				captured_offset_minutes=NULL, inspection_version=NULL,
				inspection_error_code=NULL, inspection_warnings='{}'::text[], inspected_at=NULL
			WHERE revision_id=$1::uuid`, revisionID, sourceBlobID, queued.Job.ID); err != nil {
			t.Fatalf("prepare pending source revision: %v", err)
		}
	} else {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.asset_revisions
			SET state='pending_metadata', inspection_job_id=$2::uuid,
				source_width=NULL, source_height=NULL, width=NULL, height=NULL,
				orientation=NULL, captured_at=NULL, captured_local=NULL,
				captured_offset_minutes=NULL, inspection_version=NULL,
				inspection_error_code=NULL, inspection_warnings='{}'::text[], inspected_at=NULL
			WHERE revision_id=$1::uuid`, revisionID, queued.Job.ID); err != nil {
			t.Fatalf("prepare pending managed revision: %v", err)
		}
	}
	testsupport.Relist(t, transaction, assetID)
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	claimed, err := claimCatalogJobByID(ctx, pool, jobRepository, queued.Job.ID,
		"media", "media.inspect", "inspection-authority-"+suffix, time.Minute)
	if err != nil {
		t.Fatalf("claim inspection fixture: %v", err)
	}
	var target InspectionTarget
	var sourceFilename, mediaType string
	if err := pool.QueryRow(ctx, `
		SELECT job.job_id::text, revision.revision_id::text, revision.asset_id::text,
			revision.library_id::text, revision.blob_id::text, store.backend_key,
			blob.object_key, revision.sha256, revision.byte_length,
			revision.source_filename, revision.media_type
		FROM carlina.asset_revisions AS revision
		JOIN carlina.blobs AS blob ON blob.blob_id=revision.blob_id AND blob.library_id=revision.library_id
		JOIN carlina.stores AS store ON store.store_id=blob.store_id
		JOIN carlina.jobs AS job ON job.job_id=revision.inspection_job_id
		WHERE revision.revision_id=$1::uuid AND revision.state='pending_metadata'`, revisionID).Scan(
		&target.JobID, &target.RevisionID, &target.AssetID, &target.LibraryID,
		&target.BlobID, &target.BackendKey, &target.ObjectKey, &target.SHA256,
		&target.Bytes, &sourceFilename, &mediaType); err != nil {
		t.Fatalf("read inspection target fixture: %v", err)
	}
	target.SourceFormat, err = resolveTargetSourceFormat(sourceFilename, mediaType)
	if err != nil {
		t.Fatal(err)
	}
	if target.JobID != claimed.ID || target.AssetID != assetID ||
		target.LibraryID != fixture.LibraryID || target.ObjectKey == "" {
		t.Fatalf("inspection target fixture is inconsistent: %+v", target)
	}
	return inspectionAuthorityPublication{repository: repository, lease: claimed.CurrentLease(), target: target}
}
