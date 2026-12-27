//go:build integration

package source

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// TestTargetedMaterializationPromotesHistoricalCachedRevisionAgainstPostgreSQL
// exercises the shared targeted request protocol directly. The exact source
// witness is already cached, but its immutable revision is historical while a
// different ready revision is current. A replay must promote the cached
// revision projection without creating another materialization or job.
func TestTargetedMaterializationPromotesHistoricalCachedRevisionAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	fixture := createMaterializationReplayFixture(t, ctx, transaction, true)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	authority := fixture.authority()
	session := identity.Session{User: identity.User{ID: fixture.userID}}
	object := fixture.normalizedObject()

	var materializationCount, jobCount int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations`).Scan(&materializationCount); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}

	result, created, requeued, err := repository.requestTargetedMaterialization(ctx, transaction,
		authority, session, fixture.objectID, object)
	if err != nil {
		t.Fatalf("requestTargetedMaterialization() = error %v", err)
	}
	if created || requeued {
		t.Fatalf("requestTargetedMaterialization() created=%t requeued=%t, want both false", created, requeued)
	}
	if result.ID != fixture.materializationID || result.State != "cached" || result.RevisionID != fixture.historicalRevisionID {
		t.Fatalf("replayed materialization = %+v, want cached historical revision %s", result, fixture.historicalRevisionID)
	}

	var currentRevisionID string
	if err := transaction.QueryRow(ctx, `
		SELECT current_revision_id::text
		FROM carlina.assets
		WHERE asset_id = $1::uuid AND library_id = $2::uuid`, fixture.assetID, fixture.libraryID).Scan(&currentRevisionID); err != nil {
		t.Fatal(err)
	}
	if currentRevisionID != fixture.historicalRevisionID {
		t.Fatalf("asset current revision after replay = %s, want historical %s", currentRevisionID, fixture.historicalRevisionID)
	}
	var afterMaterializations, afterJobs int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations`).Scan(&afterMaterializations); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs`).Scan(&afterJobs); err != nil {
		t.Fatal(err)
	}
	if afterMaterializations != materializationCount || afterJobs != jobCount {
		t.Fatalf("replay changed durable counts: materializations %d->%d jobs %d->%d", materializationCount, afterMaterializations, jobCount, afterJobs)
	}
}

// TestPlanRestoredMaterializationReplaysHistoricalCachedRevisionAgainstPostgreSQL
// exercises the production restore-planner entry point, including current
// root/policy qualification, before it reaches the shared targeted request
// protocol. The restored observation is in-root and included, while its exact
// cached immutable revision is historical rather than current.
func TestPlanRestoredMaterializationReplaysHistoricalCachedRevisionAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var mutationID string
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&mutationID); err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	cipher, err := identity.NewCredentialCipher("materialization-replay", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	keyService, err := credentialkeys.NewService(pool, jobRepository, keyring)
	if err != nil {
		t.Fatal(err)
	}
	if err := keyService.Synchronize(ctx); err != nil {
		t.Fatal(err)
	}
	fixture := createMaterializationReplayFixtureWithMutation(t, ctx, transaction, true, mutationID)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := NewCoordinatorWithOptions(repository, nil, nil, CoordinatorOptions{RemoteConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}
	modifiedAt := fixture.modifiedAt
	request := sourcemutation.NextcloudMutationRequest{
		MutationID: mutationID, SourceBindingID: fixture.sourceBindingID, SourceGrantID: fixture.grantID,
		ConnectorID: fixture.connectorID, CredentialID: fixture.credentialID, SourceObjectID: fixture.objectID,
		FileID: "replay-file", Path: fixture.path, Name: fixture.name, ETag: fixture.etag,
		MediaType: fixture.mediaType, Permissions: "D", ActorUserID: fixture.userID,
		ModifiedAt: &modifiedAt, Bytes: fixture.bytes, Operation: sourcemutation.Restore,
	}
	evidence := sourcemutation.NextcloudMutationEvidence{
		RemoteFileID: "replay-file", ObservedPath: fixture.path, ObservedName: fixture.name,
		ObservedETag: fixture.etag, ObservedBytes: fixture.bytes, ObservedMediaType: fixture.mediaType,
		ObservedModifiedAt: &modifiedAt, ObservedPermissions: "D",
	}
	var materializationCount, jobCount int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations`).Scan(&materializationCount); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs`).Scan(&jobCount); err != nil {
		t.Fatal(err)
	}
	if err := coordinator.PlanRestoredMaterialization(ctx, transaction, request, evidence); err != nil {
		t.Fatalf("PlanRestoredMaterialization() = %v", err)
	}
	var currentRevisionID string
	if err := transaction.QueryRow(ctx, `
		SELECT current_revision_id::text
		FROM carlina.assets
		WHERE asset_id = $1::uuid AND library_id = $2::uuid`, fixture.assetID, fixture.libraryID).Scan(&currentRevisionID); err != nil {
		t.Fatal(err)
	}
	if currentRevisionID != fixture.historicalRevisionID {
		t.Fatalf("planner current revision = %s, want historical %s", currentRevisionID, fixture.historicalRevisionID)
	}
	var afterMaterializations, afterJobs int
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.source_materializations`).Scan(&afterMaterializations); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `SELECT count(*) FROM carlina.jobs`).Scan(&afterJobs); err != nil {
		t.Fatal(err)
	}
	if afterMaterializations != materializationCount || afterJobs != jobCount {
		t.Fatalf("planner replay changed durable counts: materializations %d->%d jobs %d->%d", materializationCount, afterMaterializations, jobCount, afterJobs)
	}
	var objectState, mutationState, objectExternalID, objectPath, objectName, decisionAction string
	if err := transaction.QueryRow(ctx, `
		SELECT object.state, object.mutation_state, object.external_id, object.path, object.name, decision.action
		FROM carlina.source_objects AS object
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = object.source_object_id
		 AND decision.source_binding_id = object.source_binding_id
		 AND decision.policy_id = $2::uuid
		WHERE object.source_object_id = $1::uuid`, fixture.objectID, fixture.selectionPolicyID).Scan(
		&objectState, &mutationState, &objectExternalID, &objectPath, &objectName, &decisionAction); err != nil {
		t.Fatal(err)
	}
	if objectState != "active" || mutationState != "active" || objectExternalID != "fileid:replay-file" || objectPath != fixture.path || objectName != fixture.name || decisionAction != "include" {
		t.Fatalf("qualified source projection = state=%q mutation=%q external=%q path=%q name=%q decision=%q", objectState, mutationState, objectExternalID, objectPath, objectName, decisionAction)
	}
	var visible bool
	if err := transaction.QueryRow(ctx, `
		SELECT `+access.CurrentAssetSourceVisibilitySQL+`
		FROM carlina.assets AS asset
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = (
			SELECT revision.blob_id FROM carlina.asset_revisions AS revision
			WHERE revision.revision_id = asset.current_revision_id
			  AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
		  )
		WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid`, fixture.assetID, fixture.libraryID).Scan(&visible); err != nil {
		t.Fatal(err)
	}
	if !visible {
		t.Fatal("planner replay left the source-backed asset invisible to the catalog predicate")
	}
}

// TestTargetedMaterializationRejectsCancelledRequestedReplayAgainstPostgreSQL
// proves that a requested row whose currently running job has cancellation
// requested is not treated as a safe idempotent replay. The job state is
// intentionally running: PostgreSQL's job shape rejects cancellation markers
// on queued jobs, while the replay guard covers both queued and live-running
// jobs.
func TestTargetedMaterializationRejectsCancelledRequestedReplayAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	fixture := createMaterializationReplayFixture(t, ctx, transaction, false)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = repository.requestTargetedMaterialization(ctx, transaction,
		fixture.authority(), identity.Session{User: identity.User{ID: fixture.userID}}, fixture.objectID, fixture.normalizedObject())
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("requestTargetedMaterialization(cancel-requested running job) = %v, want ErrConflict", err)
	}
	var materializationState string
	if err := transaction.QueryRow(ctx, `
		SELECT state
		FROM carlina.source_materializations
		WHERE materialization_id = $1::uuid`, fixture.materializationID).Scan(&materializationState); err != nil {
		t.Fatal(err)
	}
	if materializationState != "requested" {
		t.Fatalf("cancelled replay changed materialization state to %q", materializationState)
	}
}

type materializationReplayFixture struct {
	userID               string
	libraryID            string
	sourceBindingID      string
	grantID              string
	connectorID          string
	selectionPolicyID    string
	selectionDigest      string
	objectID             string
	assetID              string
	materializationID    string
	historicalRevisionID string
	currentRevisionID    string
	etag                 string
	bytes                int64
	mediaType            string
	name                 string
	path                 string
	modifiedAt           time.Time
	mutationID           string
	credentialID         string
	sessionID            string
}

func (fixture materializationReplayFixture) authority() nextcloudUploadAuthority {
	return nextcloudUploadAuthority{
		sourceBindingID:     fixture.sourceBindingID,
		grantID:             fixture.grantID,
		connectorID:         fixture.connectorID,
		libraryID:           fixture.libraryID,
		selectionPolicyID:   fixture.selectionPolicyID,
		selectionGeneration: 1,
		selectionDigest:     fixture.selectionDigest,
	}
}

func (fixture materializationReplayFixture) normalizedObject() normalizedVerifiedNextcloudUploadObject {
	modifiedAt := fixture.modifiedAt
	return normalizedVerifiedNextcloudUploadObject{
		externalID: "fileid:replay-file", identityKind: "fileid", path: fixture.path,
		name: fixture.name, etag: fixture.etag, bytes: fixture.bytes, mediaType: fixture.mediaType,
		modifiedAt: &modifiedAt, permissions: "D",
	}
}

func createMaterializationReplayFixture(t *testing.T, ctx context.Context, transaction pgx.Tx, cached bool) materializationReplayFixture {
	return createMaterializationReplayFixtureWithMutation(t, ctx, transaction, cached, "")
}

func createMaterializationReplayFixtureWithMutation(t *testing.T, ctx context.Context, transaction pgx.Tx, cached bool, mutationID string) materializationReplayFixture {
	t.Helper()
	fixture := materializationReplayFixture{
		etag: `"replay-v1"`, bytes: 128, mediaType: "image/jpeg", name: "historical.jpg",
		path: "/Photos/historical.jpg", modifiedAt: time.Date(2024, 2, 3, 4, 5, 6, 0, time.UTC),
		mutationID: mutationID,
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ('replaytest', 'Replay Test')
		RETURNING user_id::text`).Scan(&fixture.userID); err != nil {
		t.Fatal(err)
	}
	var originalStoreID, derivativeStoreID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ('replay-original', 'local')
		RETURNING store_id::text`).Scan(&originalStoreID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ('replay-derivative', 'local')
		RETURNING store_id::text`).Scan(&derivativeStoreID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if fixture.libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, transaction,
		"replay-library", "Replay Library", originalStoreID, derivativeStoreID, ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	// The library helper flushes its setup with ALL IMMEDIATE. Restore this
	// transaction's deferred fixture mode before seeding cyclic source facts.
	if _, err := transaction.Exec(ctx, `SET CONSTRAINTS ALL DEFERRED`); err != nil {
		t.Fatal(err)
	}
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, transaction, "https://replay.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, origin_revision_id, external_subject, login_name, display_name
		)
		VALUES ($1::uuid, 'nextcloud', 'https://replay.example.test', $2::uuid, 'replay-user', 'replay-login', 'Replay Nextcloud')
		RETURNING connector_account_id::text`, fixture.userID, originRevisionID).Scan(&fixture.connectorID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos')
		RETURNING source_grant_id::text`, fixture.connectorID, fixture.libraryID).Scan(&fixture.grantID); err != nil {
		t.Fatal(err)
	}
	fixture.sourceBindingID = fixture.grantID
	if err := transaction.QueryRow(ctx, `
		SELECT active_policy_id::text, definition_digest
		FROM carlina.source_bindings AS binding
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		WHERE binding.source_binding_id = $1::uuid`, fixture.sourceBindingID).Scan(&fixture.selectionPolicyID, &fixture.selectionDigest); err != nil {
		t.Fatal(err)
	}
	var scanID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (
			source_grant_id, grant_revision, source_binding_id, authority_revision,
			selection_policy_id, selection_generation, selection_digest,
			state, pending_paths, started_by, completed_at
		)
		VALUES ($1::uuid, 1, $2::uuid, 1, $3::uuid, 1, $4,
			'completed', ARRAY[]::text[], $5::uuid, clock_timestamp())
		RETURNING scan_id::text`, fixture.grantID, fixture.sourceBindingID, fixture.selectionPolicyID,
		fixture.selectionDigest, fixture.userID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id,
			external_id, identity_kind, path, name, is_collection, media_type, etag,
			content_length, modified_at, permissions, state, seen_scan_id, mutation_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'fileid:replay-file', 'fileid', $5, $6,
			FALSE, $7, $8, $9, $10, 'D', 'active', $11::uuid, NULLIF($12, '')::uuid)
		RETURNING source_object_id::text`, fixture.sourceBindingID, fixture.grantID, fixture.connectorID,
		fixture.libraryID, fixture.path, fixture.name, fixture.mediaType, fixture.etag, fixture.bytes,
		fixture.modifiedAt, scanID, mutationID).Scan(&fixture.objectID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.assets (library_id)
		VALUES ($1::uuid)
		RETURNING asset_id::text`, fixture.libraryID).Scan(&fixture.assetID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_binding_id, source_grant_id, connector_account_id, library_id, asset_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid)`, fixture.objectID,
		fixture.sourceBindingID, fixture.grantID, fixture.connectorID, fixture.libraryID, fixture.assetID); err != nil {
		t.Fatal(err)
	}
	var historicalBlobID, currentBlobID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
		VALUES ($1::uuid, $2::uuid, 'cache', 'replay-historical', repeat('1', 64), $3, $4)
		RETURNING blob_id::text`, fixture.libraryID, derivativeStoreID, fixture.bytes, fixture.mediaType).Scan(&historicalBlobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
		VALUES ($1::uuid, $2::uuid, 'cache', 'replay-current', repeat('2', 64), $3, $4)
		RETURNING blob_id::text`, fixture.libraryID, derivativeStoreID, fixture.bytes, fixture.mediaType).Scan(&currentBlobID); err != nil {
		t.Fatal(err)
	}
	var materializationJobID, historicalInspectionJobID, currentInspectionJobID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, payload, state, finished_at)
		VALUES ('source', 'source.materialize', '{}'::jsonb, 'succeeded', clock_timestamp())
		RETURNING job_id::text`).Scan(&materializationJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, payload, state, finished_at)
		VALUES ('media', 'media.inspect', '{}'::jsonb, 'succeeded', clock_timestamp())
		RETURNING job_id::text`).Scan(&historicalInspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, payload, state, finished_at)
		VALUES ('media', 'media.inspect', '{}'::jsonb, 'succeeded', clock_timestamp())
		RETURNING job_id::text`).Scan(&currentInspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions (
			asset_id, library_id, blob_id, revision_number, source_filename, source_modified_at,
			media_type, byte_length, sha256, state, width, height, source_width, source_height, orientation,
			inspection_version, inspected_at, inspection_job_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 1, $4, $5, $6, $7, repeat('1', 64), 'ready',
			32, 24, 32, 24, 1, 'replay-test-v1', clock_timestamp(), $8::uuid)
		RETURNING revision_id::text`, fixture.assetID, fixture.libraryID, historicalBlobID, fixture.name,
		fixture.modifiedAt, fixture.mediaType, fixture.bytes, historicalInspectionJobID).Scan(&fixture.historicalRevisionID); err != nil {
		t.Fatal(err)
	}
	currentModifiedAt := fixture.modifiedAt.Add(time.Hour)
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions (
			asset_id, library_id, blob_id, revision_number, source_filename, source_modified_at,
			media_type, byte_length, sha256, state, width, height, source_width, source_height, orientation,
			inspection_version, inspected_at, inspection_job_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 2, 'current.jpg', $4, $5, $6, repeat('2', 64), 'ready',
			32, 24, 32, 24, 1, 'replay-test-v1', clock_timestamp(), $7::uuid)
		RETURNING revision_id::text`, fixture.assetID, fixture.libraryID, currentBlobID, currentModifiedAt,
		fixture.mediaType, fixture.bytes, currentInspectionJobID).Scan(&fixture.currentRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.assets
		SET current_revision_id = $2::uuid
		WHERE asset_id = $1::uuid AND library_id = $3::uuid`, fixture.assetID, fixture.currentRevisionID, fixture.libraryID); err != nil {
		t.Fatal(err)
	}
	if mutationID != "" {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.library_memberships (library_id, user_id, role)
			VALUES ($1::uuid, $2::uuid, 'owner')`, fixture.libraryID, fixture.userID); err != nil {
			t.Fatal(err)
		}
		var activeCredentialKeyID string
		if err := transaction.QueryRow(ctx, `SELECT credential_active_key_id FROM carlina.installation WHERE singleton`).Scan(&activeCredentialKeyID); err != nil {
			t.Fatal(err)
		}
		if activeCredentialKeyID == "" {
			t.Fatal("credential key authority did not expose an active key")
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.connector_credentials (
				connector_account_id, secret_kind, key_id, nonce, ciphertext
			)
			VALUES ($1::uuid, 'app_password', $2, decode(repeat('a', 24), 'hex'), decode(repeat('b', 36), 'hex'))
			RETURNING credential_id::text`, fixture.connectorID, activeCredentialKeyID).Scan(&fixture.credentialID); err != nil {
			t.Fatal(err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.sessions (
				user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at
			)
			VALUES ($1::uuid, repeat('c', 64), repeat('d', 64), 1,
				clock_timestamp() + interval '1 hour', clock_timestamp() + interval '2 hours')
			RETURNING session_id::text`, fixture.userID).Scan(&fixture.sessionID); err != nil {
			t.Fatal(err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.source_mutation_intents (
				mutation_id, asset_id, library_id, observed_revision_id, execution_generation,
				operation, target_kind, created_by_user_id, created_by_session_id,
				request_id, idempotency_key, command_sha256
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, 'restore', 'nextcloud_dav',
				$5::uuid, $6::uuid, 'replay-planner', 'replay-planner-idempotency', repeat('e', 64))`,
			mutationID, fixture.assetID, fixture.libraryID, fixture.currentRevisionID, fixture.userID,
			fixture.sessionID); err != nil {
			t.Fatal(err)
		}
	}
	if cached {
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.source_materializations (
				source_object_id, asset_id, library_id, requested_by, materialization_job_id,
				source_etag, source_byte_length, source_media_type, source_name, source_modified_at,
				state, cache_blob_id, revision_id, inspection_job_id, source_binding_id,
				selection_policy_id, selection_generation, selection_digest, completed_at
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8, $9, $10,
				'cached', $11::uuid, $12::uuid, $13::uuid, $14::uuid, $15::uuid, 1, $16, clock_timestamp())
			RETURNING materialization_id::text`, fixture.objectID, fixture.assetID, fixture.libraryID,
			fixture.userID, materializationJobID, fixture.etag, fixture.bytes, fixture.mediaType, fixture.name,
			fixture.modifiedAt, historicalBlobID, fixture.historicalRevisionID, historicalInspectionJobID,
			fixture.sourceBindingID, fixture.selectionPolicyID, fixture.selectionDigest).Scan(&fixture.materializationID); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.jobs
			SET state = 'running', lease_owner = 'replay-test', lease_token = gen_random_uuid(),
				lease_expires_at = clock_timestamp() + interval '5 minutes',
				cancel_requested_at = clock_timestamp(), started_at = clock_timestamp(), finished_at = NULL
			WHERE job_id = $1::uuid`, materializationJobID); err != nil {
			t.Fatal(err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.source_materializations (
				source_object_id, asset_id, library_id, requested_by, materialization_job_id,
				source_etag, source_byte_length, source_media_type, source_name, source_modified_at,
				source_binding_id, selection_policy_id, selection_generation, selection_digest
			)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, $7, $8, $9, $10,
				$11::uuid, $12::uuid, 1, $13)
			RETURNING materialization_id::text`, fixture.objectID, fixture.assetID, fixture.libraryID,
			fixture.userID, materializationJobID, fixture.etag, fixture.bytes, fixture.mediaType, fixture.name,
			fixture.modifiedAt, fixture.sourceBindingID, fixture.selectionPolicyID, fixture.selectionDigest).Scan(&fixture.materializationID); err != nil {
			t.Fatal(err)
		}
	}
	return fixture
}

func TestTargetedMaterializationRestartsAnAbandonedImport(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	fixture := createMaterializationReplayFixture(t, ctx, transaction, false)
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.jobs AS job
		SET state = 'dead', cancel_requested_at = NULL, lease_owner = NULL, lease_token = NULL,
			lease_expires_at = NULL, finished_at = clock_timestamp()
		FROM carlina.source_materializations AS materialization
		WHERE materialization.materialization_id = $1::uuid
		  AND job.job_id = materialization.materialization_job_id`, fixture.materializationID); err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	restarted, _, _, err := repository.requestTargetedMaterialization(ctx, transaction,
		fixture.authority(), identity.Session{User: identity.User{ID: fixture.userID}}, fixture.objectID, fixture.normalizedObject())
	if err != nil || restarted.ID != fixture.materializationID || restarted.State != "requested" || restarted.RequestRevision != 2 {
		t.Fatalf("requestTargetedMaterialization(dead job) = %+v, %v, want the same import requested again", restarted, err)
	}
}
