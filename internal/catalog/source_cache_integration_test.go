//go:build integration

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestAttachSourceCacheRejectsActivationAfterOpenBeforeCatalogPublication(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.cache-fence." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"catalog-v2"', updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid
	`, fixture.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	var materializationID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
		IdempotencyKey: "catalog-cache-fence:" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_binding_id, selection_policy_id,
			selection_generation, selection_digest, source_version
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '"catalog-v2"', 128, 'image/jpeg',
			(SELECT name FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT modified_at FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid))),
			(SELECT version FROM carlina.source_objects WHERE source_object_id=$2::uuid)
		)
	`, materializationID, fixture.SourceObjectID, fixture.SourceAssetID, fixture.LibraryID,
		fixture.SourceOwnerID, queued.Job.ID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := jobRepository.Claim(ctx, "source", "catalog-cache-fence")
	if err != nil || !found || claimed.ID != queued.Job.ID {
		t.Fatalf("Claim(source materialization) = %+v, found=%t, error=%v", claimed, found, err)
	}

	// This is the interleaving after OpenMaterialization has returned its
	// pinned original but before Cache can publish it: a new active policy has
	// no decision for the object, so the old materialization snapshot is stale.
	activateCatalogSourceCacheFencePolicy(t, ctx, pool, fixture, suffix)
	digest := sha256.Sum256([]byte("catalog-cache-fence-" + suffix))
	cacheDigest := hex.EncodeToString(digest[:])
	objectKey, err := storage.CacheObjectKey(fixture.LibraryID, cacheDigest)
	if err != nil {
		t.Fatal(err)
	}
	before := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID)
	_, err = repository.AttachSourceCache(ctx, claimed.CurrentLease(), CachedSource{
		SourceCacheRequest: SourceCacheRequest{
			MaterializationID: materializationID,
			SourceObjectID:    fixture.SourceObjectID,
			AssetID:           fixture.SourceAssetID,
			LibraryID:         fixture.LibraryID,
			BackendKey:        store.BackendKey(),
			Version:           sourceVersionOf(t, ctx, pool, fixture.SourceObjectID),
			Bytes:             128,
			MediaType:         "image/jpeg",
			Filename:          "source.jpg",
			Publication:       &sourceCachePublicationTestDouble{},
		},
		ObjectKey: objectKey,
		SHA256:    cacheDigest,
	})
	if !errors.Is(err, ErrSourceAuthorityLost) {
		t.Fatalf("AttachSourceCache(after policy activation) error = %v, want ErrSourceAuthorityLost", err)
	}
	after := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID)
	if after != before {
		t.Fatalf("source cache publication effects after rejected activation = %+v, want %+v", after, before)
	}
	if after.MaterializationState != "requested" || !after.CacheBlobNull || !after.RevisionNull ||
		!after.InspectionJobNull || after.SourceJobState != string(jobs.StateRunning) {
		t.Fatalf("rejected source cache state = %+v", after)
	}
}

func TestAttachSourceCacheRejectsMissingOrFailedNextcloudPublication(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.cache-origin-publication." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"catalog-v2"', updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid
	`, fixture.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	claimed, materializationID := enqueueCatalogSourceCacheMaterialization(t, ctx, pool, fixture,
		"catalog-origin-publication:"+suffix, `"catalog-v2"`)
	digest := sha256.Sum256([]byte("catalog-origin-publication-" + suffix))
	cacheDigest := hex.EncodeToString(digest[:])
	objectKey, err := storage.CacheObjectKey(fixture.LibraryID, cacheDigest)
	if err != nil {
		t.Fatal(err)
	}
	cacheRequest := func(publication SourceCachePublication) CachedSource {
		return CachedSource{SourceCacheRequest: SourceCacheRequest{
			MaterializationID: materializationID,
			SourceObjectID:    fixture.SourceObjectID,
			AssetID:           fixture.SourceAssetID,
			LibraryID:         fixture.LibraryID,
			BackendKey:        store.BackendKey(),
			Version:           sourceVersionOf(t, ctx, pool, fixture.SourceObjectID),
			Bytes:             128,
			MediaType:         "image/jpeg",
			Filename:          "source.jpg",
			Publication:       publication,
		}, ObjectKey: objectKey, SHA256: cacheDigest}
	}
	before := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID)
	if _, err := repository.AttachSourceCache(ctx, claimed.CurrentLease(), cacheRequest(nil)); !errors.Is(err, ErrSourceAuthorityLost) {
		t.Fatalf("AttachSourceCache(missing Nextcloud publication) error = %v, want ErrSourceAuthorityLost", err)
	}
	if after := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID); after != before {
		t.Fatalf("missing publication wrote source cache state: got %+v, want %+v", after, before)
	}

	publication := &sourceCachePublicationTestDouble{err: errors.New("origin retired")}
	if _, err := repository.AttachSourceCache(ctx, claimed.CurrentLease(), cacheRequest(publication)); !errors.Is(err, ErrSourceAuthorityLost) {
		t.Fatalf("AttachSourceCache(failed Nextcloud publication) error = %v, want ErrSourceAuthorityLost", err)
	}
	if publication.Calls() != 1 {
		t.Fatalf("failed origin publication calls = %d, want 1", publication.Calls())
	}
	if after := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID); after != before {
		t.Fatalf("failed publication wrote source cache state: got %+v, want %+v", after, before)
	}
}

func TestAttachSourceCacheRejectsRescanModifiedAtChangeBeforePublication(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.cache-modified-fence." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	snapshot := time.Date(2024, time.February, 29, 23, 59, 59, 0, time.UTC)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"catalog-v2"', modified_at = $2, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid
	`, fixture.SourceObjectID, snapshot); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	var materializationID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
		IdempotencyKey: "catalog-cache-modified-fence:" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_binding_id, selection_policy_id,
			selection_generation, selection_digest, source_version
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '"catalog-v2"', 128, 'image/jpeg',
			(SELECT name FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT modified_at FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid))),
			(SELECT version FROM carlina.source_objects WHERE source_object_id=$2::uuid)
		)
	`, materializationID, fixture.SourceObjectID, fixture.SourceAssetID, fixture.LibraryID,
		fixture.SourceOwnerID, queued.Job.ID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := jobRepository.Claim(ctx, "source", "catalog-cache-modified-fence")
	if err != nil || !found || claimed.ID != queued.Job.ID {
		t.Fatalf("Claim(source materialization) = %+v, found=%t, error=%v", claimed, found, err)
	}

	version := sourceVersionOf(t, ctx, pool, fixture.SourceObjectID)
	// A scan finds that the file was edited after it was opened and before Cache
	// can publish it.
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET modified_at = $2, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid
	`, fixture.SourceObjectID, snapshot.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("catalog-cache-modified-fence-" + suffix))
	cacheDigest := hex.EncodeToString(digest[:])
	objectKey, err := storage.CacheObjectKey(fixture.LibraryID, cacheDigest)
	if err != nil {
		t.Fatal(err)
	}
	before := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID)
	_, err = repository.AttachSourceCache(ctx, claimed.CurrentLease(), CachedSource{
		SourceCacheRequest: SourceCacheRequest{
			MaterializationID: materializationID,
			SourceObjectID:    fixture.SourceObjectID,
			AssetID:           fixture.SourceAssetID,
			LibraryID:         fixture.LibraryID,
			BackendKey:        store.BackendKey(),
			Version:           version,
			Bytes:             128,
			MediaType:         "image/jpeg",
			Filename:          "source.jpg",
			Publication:       &sourceCachePublicationTestDouble{},
		},
		ObjectKey: objectKey,
		SHA256:    cacheDigest,
	})
	if !errors.Is(err, ErrSourceVersionChanged) {
		t.Fatalf("AttachSourceCache(after modified-at rescan) error = %v, want ErrSourceVersionChanged", err)
	}
	after := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID)
	if after != before {
		t.Fatalf("source cache publication effects after stale modified-at rejection = %+v, want %+v", after, before)
	}
	if after.MaterializationState != "requested" || !after.CacheBlobNull || !after.RevisionNull ||
		!after.InspectionJobNull || after.SourceJobState != string(jobs.StateRunning) {
		t.Fatalf("stale modified-at source cache state = %+v", after)
	}
	var dateFactCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.asset_revision_date_facts
		WHERE asset_id = $1::uuid
	`, fixture.SourceAssetID).Scan(&dateFactCount); err != nil || dateFactCount != 0 {
		t.Fatalf("stale modified-at date facts = %d, error=%v; want 0", dateFactCount, err)
	}
}

func TestAttachSourceCacheLocksBindingBeforeRevocationGraph(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.cache-lock-order." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_objects
		SET etag = '"catalog-v2"', updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid
	`, fixture.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	catalogRepository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}

	var materializationID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
		IdempotencyKey: "catalog-cache-lock-order:" + suffix, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_binding_id, selection_policy_id,
			selection_generation, selection_digest, source_version
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '"catalog-v2"', 128, 'image/jpeg',
			(SELECT name FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT modified_at FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid))),
			(SELECT version FROM carlina.source_objects WHERE source_object_id=$2::uuid)
		)
	`, materializationID, fixture.SourceObjectID, fixture.SourceAssetID, fixture.LibraryID,
		fixture.SourceOwnerID, queued.Job.ID); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := jobRepository.Claim(ctx, "source", "catalog-cache-lock-order")
	if err != nil || !found || claimed.ID != queued.Job.ID {
		t.Fatalf("Claim(source materialization) = %+v, found=%t, error=%v", claimed, found, err)
	}

	session := insertCatalogSourceCacheSession(t, ctx, pool, fixture.SourceOwnerID, suffix)
	sourceRepository, err := source.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := source.NewCoordinatorWithOptions(sourceRepository, nil, nil, source.CoordinatorOptions{RemoteConcurrency: 1})
	if err != nil {
		t.Fatal(err)
	}

	// A per-test trigger pauses the real revocation after it has acquired the
	// binding lock, but before it continues into its object/materialization
	// cancellation graph. The cache call runs concurrently against that real
	// revocation transaction; the advisory lock is only the barrier.
	barrierClass := int32(42143)
	barrierObject := int32(time.Now().UnixNano() & 0x7fffffff)
	functionName := "catalog_cache_revocation_barrier_" + suffix
	triggerName := "catalog_cache_revocation_trigger_" + suffix
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE FUNCTION carlina.%s() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(%d, %d);
			RETURN NEW;
		END;
		$$
	`, functionName, barrierClass, barrierObject)); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(
			"DROP TRIGGER IF EXISTS %s ON carlina.source_bindings", triggerName))
		_, _ = pool.Exec(context.Background(), fmt.Sprintf(
			"DROP FUNCTION IF EXISTS carlina.%s()", functionName))
	}()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		CREATE TRIGGER %s BEFORE UPDATE OF state ON carlina.source_bindings
		FOR EACH ROW EXECUTE FUNCTION carlina.%s()
	`, triggerName, functionName)); err != nil {
		t.Fatal(err)
	}

	barrierConnection, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer barrierConnection.Release()
	if _, err := barrierConnection.Exec(ctx, `SELECT pg_advisory_lock($1, $2)`, barrierClass, barrierObject); err != nil {
		t.Fatal(err)
	}
	barrierLocked := true
	defer func() {
		if barrierLocked {
			_, _ = barrierConnection.Exec(context.Background(), `SELECT pg_advisory_unlock($1, $2)`, barrierClass, barrierObject)
		}
	}()

	revocationDone := make(chan error, 1)
	go func() {
		revocationDone <- coordinator.RevokeGrant(ctx, session, fixture.SourceGrantID, "catalog-cache-lock-order")
	}()
	waitForCatalogCacheRevocationBarrier(t, ctx, pool, barrierClass, barrierObject)

	digest := sha256.Sum256([]byte("catalog-cache-lock-order-" + suffix))
	cacheDigest := hex.EncodeToString(digest[:])
	objectKey, err := storage.CacheObjectKey(fixture.LibraryID, cacheDigest)
	if err != nil {
		t.Fatal(err)
	}
	publication := &sourceCachePublicationTestDouble{called: make(chan struct{})}
	attachmentDone := make(chan error, 1)
	go func() {
		_, attachErr := catalogRepository.AttachSourceCache(ctx, claimed.CurrentLease(), CachedSource{
			SourceCacheRequest: SourceCacheRequest{
				MaterializationID: materializationID,
				SourceObjectID:    fixture.SourceObjectID,
				AssetID:           fixture.SourceAssetID,
				LibraryID:         fixture.LibraryID,
				BackendKey:        store.BackendKey(),
				Version:           sourceVersionOf(t, ctx, pool, fixture.SourceObjectID),
				Bytes:             128,
				MediaType:         "image/jpeg",
				Filename:          "source.jpg",
				Publication:       publication,
			},
			ObjectKey: objectKey,
			SHA256:    cacheDigest,
		})
		attachmentDone <- attachErr
	}()
	select {
	case <-publication.called:
		// The revocation already owns the canonical binding. Reaching this
		// callback proves the origin publication fence ran before the cache
		// transaction attempted that binding lock.
	case <-time.After(5 * time.Second):
		t.Fatal("source cache attachment did not publish origin before binding lock")
	}
	waitForCatalogCacheAttachmentBarrier(t, ctx, pool)

	// The old multi-table locking statement acquired this row before the
	// binding and this NOWAIT probe failed. With the binding-first statement,
	// the real attachment is blocked on the revocation binding lock and has not
	// entered the materialization graph yet.
	probe, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var probedID string
	err = probe.QueryRow(ctx, `
		SELECT materialization_id::text
		FROM carlina.source_materializations
		WHERE materialization_id = $1::uuid
		FOR UPDATE NOWAIT
	`, materializationID).Scan(&probedID)
	if rollbackErr := probe.Rollback(ctx); rollbackErr != nil {
		t.Fatal(rollbackErr)
	}
	if err != nil || probedID != materializationID {
		t.Fatalf("cache attachment locked materialization before binding barrier: id=%q error=%v", probedID, err)
	}

	if _, err := barrierConnection.Exec(ctx, `SELECT pg_advisory_unlock($1, $2)`, barrierClass, barrierObject); err != nil {
		t.Fatal(err)
	}
	barrierLocked = false
	select {
	case err := <-revocationDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("source revocation did not finish after cache binding barrier release")
	}
	select {
	case err := <-attachmentDone:
		if !errors.Is(err, ErrSourceAuthorityLost) {
			t.Fatalf("AttachSourceCache(after revocation) error = %v, want ErrSourceAuthorityLost", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("source cache attachment did not finish after revocation")
	}

	after := sourceCachePublicationEffects(t, ctx, pool, fixture, materializationID)
	if after.MaterializationState != "requested" || !after.CacheBlobNull || !after.RevisionNull ||
		!after.InspectionJobNull {
		t.Fatalf("revoked source cache attachment published state = %+v", after)
	}
}

func insertCatalogSourceCacheSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, suffix string) identity.Session {
	t.Helper()
	tokenDigest := sha256.Sum256([]byte("catalog-cache-session-token-" + suffix))
	csrfDigest := sha256.Sum256([]byte("catalog-cache-session-csrf-" + suffix))
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label,
			idle_expires_at, absolute_expires_at
		)
		SELECT user_id, $2, $3, auth_revision, 'catalog cache lock order',
			clock_timestamp() + interval '5 minutes', clock_timestamp() + interval '10 minutes'
		FROM carlina.users
		WHERE user_id = $1::uuid
		RETURNING session_id::text
	`, userID, hex.EncodeToString(tokenDigest[:]), hex.EncodeToString(csrfDigest[:])).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return identity.Session{ID: sessionID, User: identity.User{ID: userID}}
}

func waitForCatalogCacheRevocationBarrier(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	barrierClass, barrierObject int32,
) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_locks
				WHERE locktype = 'advisory' AND classid = $1::oid AND objid = $2::oid AND NOT granted
			)
		`, barrierClass, barrierObject).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("source revocation did not reach the binding lock barrier")
}

func waitForCatalogCacheAttachmentBarrier(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'
				  AND query LIKE '%carlina.source_materializations AS sm%'
				  AND query LIKE '%FOR UPDATE OF binding%'
			)
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("source cache attachment did not wait on the revocation binding lock")
}

// sourceCachePublicationTestDouble is deliberately transaction-scoped: its
// only observable behavior is whether AttachSourceCache invokes the opaque
// capability before it acquires ordinary catalog locks.
type sourceCachePublicationTestDouble struct {
	mu     sync.Mutex
	calls  int
	err    error
	called chan struct{}
}

func (publication *sourceCachePublicationTestDouble) Publish(_ context.Context, _ pgx.Tx) error {
	publication.mu.Lock()
	defer publication.mu.Unlock()
	publication.calls++
	if publication.called != nil && publication.calls == 1 {
		close(publication.called)
	}
	return publication.err
}

func (publication *sourceCachePublicationTestDouble) Calls() int {
	publication.mu.Lock()
	defer publication.mu.Unlock()
	return publication.calls
}

type sourceCacheEffects struct {
	CacheBlobCount       int
	AssetRevisionCount   int
	SourceAssetCount     int
	MaterializationState string
	CacheBlobNull        bool
	RevisionNull         bool
	InspectionJobNull    bool
	SourceJobState       string
}

func sourceCachePublicationEffects(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture catalogSourceVisibilityFixture, materializationID string,
) sourceCacheEffects {
	t.Helper()
	var effects sourceCacheEffects
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.blobs
			 WHERE library_id = $1::uuid AND purpose = 'cache'),
			(SELECT count(*) FROM carlina.asset_revisions WHERE asset_id = $2::uuid),
			(SELECT count(*) FROM carlina.source_assets WHERE asset_id = $2::uuid),
			sm.state, sm.cache_blob_id IS NULL, sm.revision_id IS NULL,
			sm.inspection_job_id IS NULL, job.state
		FROM carlina.source_materializations AS sm
		JOIN carlina.jobs AS job ON job.job_id = sm.materialization_job_id
		WHERE sm.materialization_id = $3::uuid
	`, fixture.LibraryID, fixture.SourceAssetID, materializationID).Scan(
		&effects.CacheBlobCount, &effects.AssetRevisionCount, &effects.SourceAssetCount,
		&effects.MaterializationState, &effects.CacheBlobNull,
		&effects.RevisionNull, &effects.InspectionJobNull, &effects.SourceJobState,
	); err != nil {
		t.Fatal(err)
	}
	return effects
}

func sourceVersionOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, objectID string) (version string) {
	t.Helper()
	if err := pool.QueryRow(ctx, `
		SELECT version FROM carlina.source_objects WHERE source_object_id = $1::uuid`, objectID).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func enqueueCatalogSourceCacheMaterialization(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture catalogSourceVisibilityFixture, idempotencyKey, etag string,
) (jobs.Job, string) {
	t.Helper()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var materializationID string
	if err := pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&materializationID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]string{"materialization_id": materializationID})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
		Queue: "source", Kind: "source.materialize", Payload: payload, Priority: 20,
		IdempotencyKey: idempotencyKey, MaxAttempts: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			materialization_id, source_object_id, asset_id, library_id, requested_by,
			materialization_job_id, source_etag, source_byte_length, source_media_type,
			source_name, source_modified_at, source_binding_id, selection_policy_id,
			selection_generation, selection_digest, source_version
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7, 128, 'image/jpeg',
			(SELECT name FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT modified_at FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$2::uuid))),
			(SELECT version FROM carlina.source_objects WHERE source_object_id=$2::uuid)
		)
	`, materializationID, fixture.SourceObjectID, fixture.SourceAssetID, fixture.LibraryID,
		fixture.SourceOwnerID, queued.Job.ID, etag); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := jobRepository.Claim(ctx, "source", idempotencyKey)
	if err != nil || !found || claimed.ID != queued.Job.ID {
		t.Fatalf("Claim(source materialization) = %+v, found=%t, error=%v", claimed, found, err)
	}
	return claimed, materializationID
}

func activateCatalogSourceCacheFencePolicy(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture catalogSourceVisibilityFixture, suffix string,
) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var previousPolicyID string
	var previousGeneration int64
	if err := transaction.QueryRow(ctx, `
		SELECT active_policy_id::text, selection_generation
		FROM carlina.source_bindings
		WHERE source_binding_id = $1::uuid
		FOR UPDATE
	`, fixture.SourceGrantID).Scan(&previousPolicyID, &previousGeneration); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("catalog-cache-fence-policy-" + suffix))
	policyDigest := hex.EncodeToString(digest[:])
	var policyID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_selection_policies (
			source_binding_id, version, name, default_action, case_mode,
			definition_digest, created_by
		) VALUES ($1::uuid, 2, 'Fence policy', 'include', 'sensitive', $2, $3::uuid)
		RETURNING policy_id::text
	`, fixture.SourceGrantID, policyDigest, fixture.SourceOwnerID).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_selection_activations (
			source_binding_id, previous_policy_id, new_policy_id, generation,
			activated_by, request_id
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6)
	`, fixture.SourceGrantID, previousPolicyID, policyID, previousGeneration+1,
		fixture.SourceOwnerID, "catalog-cache-fence:"+suffix); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.source_bindings
		SET active_policy_id = $2::uuid, selection_generation = $3,
			activated_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE source_binding_id = $1::uuid
	`, fixture.SourceGrantID, policyID, previousGeneration+1); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}
