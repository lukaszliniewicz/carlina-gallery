//go:build integration

package database

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// TestMigration44And45BackfillPreexistingSourceStatePostgreSQL
// deliberately pauses the migration ledger at schema43, creates a valid source
// mapping, and then applies schemas44 and 45. This protects the forward upgrade path
// rather than merely testing source attachment after a clean install.
func TestMigration44And45BackfillPreexistingSourceStatePostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err = applyMigrationsThrough(ctx, pool, 43); err != nil {
		t.Fatalf("apply migrations through schema43: %v", err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var userID, storeID, libraryID, connectorID, grantID, scanID, objectID, assetID string
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.users(username,display_name,system_role)
		VALUES($1,$2,'user') RETURNING user_id::text
	`, "migration44-backfill-"+suffix, "Migration 44 backfill").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.stores(backend_key,kind)
		VALUES($1,'local') RETURNING store_id::text
	`, "migration44-backfill-store-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_store_id)
		VALUES($1,$2,$3::uuid,$3::uuid) RETURNING library_id::text
	`, "migration44-backfill-library-"+suffix, "Migration 44 backfill", storeID).Scan(&libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by)
		VALUES($1::uuid,$2::uuid,'owner',$2::uuid)
	`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts(user_id,provider,server_url,external_subject,login_name)
		VALUES($1::uuid,'nextcloud','https://migration44.example.test',$2,$2)
		RETURNING connector_account_id::text
	`, userID, "migration44-"+suffix).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path)
		VALUES($1::uuid,$2::uuid,'/Photos') RETURNING source_grant_id::text
	`, connectorID, libraryID).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,pending_paths,started_by,state,completed_at)
		VALUES($1::uuid,1,$1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp())
		RETURNING scan_id::text
	`, grantID, userID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.source_objects(
			source_grant_id,connector_account_id,library_id,source_binding_id,external_id,identity_kind,
			path,name,is_collection,media_type,etag,content_length,modified_at,seen_scan_id)
		VALUES($1::uuid,$2::uuid,$3::uuid,$1::uuid,$4,'fileid','/Photos/backfill.jpg',
			'backfill.jpg',false,'image/jpeg','"migration44"',1,'2026-08-21T12:34:56Z'::timestamptz,$5::uuid)
		RETURNING source_object_id::text
	`, grantID, connectorID, libraryID, "migration44-object-"+suffix, scanID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.assets(library_id) VALUES($1::uuid)
		RETURNING asset_id::text
	`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `
		INSERT INTO carlina.source_assets(
			source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id)
		VALUES($1::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid)
	`, objectID, grantID, connectorID, libraryID, assetID); err != nil {
		t.Fatal(err)
	}
	var beforeGeneration int64
	if err = pool.QueryRow(ctx, `
		SELECT source_attachment_generation
		FROM (SELECT 0::bigint AS source_attachment_generation) AS pre_schema44
	`).Scan(&beforeGeneration); err != nil || beforeGeneration != 0 {
		t.Fatalf("schema43 pre-backfill witness = %d, err=%v", beforeGeneration, err)
	}
	if err = applyMigrationsThrough(ctx, pool, 44); err != nil {
		t.Fatalf("apply schema44 over preexisting source mapping: %v", err)
	}
	var generation int64
	if err = pool.QueryRow(ctx, `SELECT source_attachment_generation FROM carlina.assets WHERE asset_id=$1::uuid`, assetID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if generation != 1 {
		t.Fatalf("schema44 backfill generation=%d, want 1", generation)
	}
	var cacheBlobID, materializationJobID, inspectionJobID, revisionID string
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type)
		SELECT $1::uuid,original_store_id,'cache','migration45-backfill-cache',repeat('a',64),1,'image/jpeg'
		FROM carlina.libraries WHERE library_id=$1::uuid
		RETURNING blob_id::text
	`, libraryID).Scan(&cacheBlobID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.jobs(queue,kind,state,result,finished_at)
		VALUES('source','source.materialize','succeeded','{}'::jsonb,clock_timestamp())
		RETURNING job_id::text
	`).Scan(&materializationJobID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.jobs(queue,kind,state,result,finished_at)
		VALUES('source','source.inspect','succeeded','{}'::jsonb,clock_timestamp())
		RETURNING job_id::text
	`).Scan(&inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions(
			asset_id,library_id,blob_id,revision_number,source_filename,source_modified_at,
			media_type,byte_length,sha256,state,source_width,source_height,width,height,
			orientation,inspection_version,inspected_at,inspection_job_id)
		VALUES($1::uuid,$2::uuid,$3::uuid,1,'backfill.jpg',NULL,'image/jpeg',1,repeat('a',64),
			'ready',1,1,1,1,1,'migration45-test',clock_timestamp(),$4::uuid)
		RETURNING revision_id::text
	`, assetID, libraryID, cacheBlobID, inspectionJobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `
		UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid AND library_id=$3::uuid
	`, assetID, revisionID, libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `
		INSERT INTO carlina.source_materializations(
			source_object_id,asset_id,library_id,requested_by,materialization_job_id,
			source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,
			inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,
			completed_at)
		SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,object.etag,object.content_length,
			object.media_type,'cached',$6::uuid,$7::uuid,$8::uuid,object.source_binding_id,
			binding.active_policy_id,binding.selection_generation,policy.definition_digest,clock_timestamp()
		FROM carlina.source_objects object
		JOIN carlina.source_bindings binding ON binding.source_binding_id=object.source_binding_id
		JOIN carlina.source_selection_policies policy ON policy.policy_id=binding.active_policy_id
		WHERE object.source_object_id=$1::uuid
	`, objectID, assetID, libraryID, userID, materializationJobID, cacheBlobID, revisionID, inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err = applyMigrationsThrough(ctx, pool, 45); err != nil {
		t.Fatalf("apply schema45 over preexisting source materialization: %v", err)
	}
	var sourceName string
	var sourceModifiedAt *time.Time
	if err = pool.QueryRow(ctx, `
		SELECT source_name,source_modified_at
		FROM carlina.source_materializations
		WHERE source_object_id=$1::uuid AND revision_id=$2::uuid
	`, objectID, revisionID).Scan(&sourceName, &sourceModifiedAt); err != nil {
		t.Fatal(err)
	}
	if sourceName != "backfill.jpg" || sourceModifiedAt != nil {
		t.Fatalf("schema45 source witness=(%q,%v), want revision filename and preserved NULL modified_at", sourceName, sourceModifiedAt)
	}
}
