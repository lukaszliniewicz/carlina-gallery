//go:build integration

package source

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestPreparationAndMaterializationPublicationLockOrderPostgreSQL(t *testing.T) {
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

	fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
	objectID := ""
	materializationJobIDs := make([]string, 0, 1)
	t.Cleanup(func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cleanupCancel()
		if objectID != "" {
			if _, err := pool.Exec(cleanupContext, `
				DELETE FROM carlina.source_materializations
				WHERE source_object_id = $1::uuid`, objectID); err != nil {
				t.Errorf("clean up fixture source materialization: %v", err)
			}
		}
		fixture.cleanup(t)
		for _, jobID := range materializationJobIDs {
			if _, err := pool.Exec(cleanupContext,
				`DELETE FROM carlina.jobs WHERE job_id = $1::uuid`, jobID); err != nil {
				t.Errorf("clean up source materialization job: %v", err)
			}
		}
	})
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.libraries
		SET derivative_store_id = $2::uuid
		WHERE library_id = $1::uuid`, fixture.libraryID, fixture.storeID); err != nil {
		t.Fatal(err)
	}
	objectID = insertPublicationLockDAVObject(t, ctx, pool, fixture)

	t.Run("preparation authority shared witnesses remain publication compatible", func(t *testing.T) {
		assertPreparationAuthoritySharedPublicationWitnesses(t, ctx, pool, fixture, objectID)
	})

	t.Run("preparation store validation does not invert publication locks", func(t *testing.T) {
		runSourcePublicationConnectorLockInterleaving(t, ctx, pool, fixture,
			func(actionContext context.Context, transaction pgx.Tx) error {
				return fixture.sources.revalidatePreparationStoreForLibrary(actionContext, transaction, fixture.libraryID)
			})
	})

	t.Run("materialization request does not upgrade its library lock", func(t *testing.T) {
		runSourcePublicationConnectorLockInterleaving(t, ctx, pool, fixture,
			func(actionContext context.Context, transaction pgx.Tx) error {
				result, err := fixture.sources.requestMaterializationTx(actionContext, transaction, fixture.session,
					fixture.bindingID, objectID, "source-publication-lock-interleaving")
				if err != nil {
					return err
				}
				if !result.Created || result.Materialization.State != "requested" {
					return fmt.Errorf("requestMaterializationTx() created=%t state=%q, want a new requested job",
						result.Created, result.Materialization.State)
				}
				materializationJobIDs = append(materializationJobIDs, result.Materialization.JobID)
				return nil
			})
	})

	t.Run("shared store validation fences mutators", func(t *testing.T) {
		assertPreparationStoreSharedMutationFence(t, ctx, pool, fixture)
	})
}

func insertPublicationLockDAVObject(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture createGrantBindingLockFixture,
) string {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()

	var policyID, digest string
	var grantRevision, authorityRevision, selectionGeneration int64
	if err := transaction.QueryRow(ctx, `
		SELECT policy.policy_id::text, policy.definition_digest,
			source_grant.grant_revision, binding.authority_revision, binding.selection_generation
		FROM carlina.source_grants AS source_grant
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = source_grant.source_grant_id
		 AND binding.nextcloud_source_grant_id = source_grant.source_grant_id
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id
		 AND policy.source_binding_id = binding.source_binding_id
		WHERE source_grant.source_grant_id = $1::uuid`, fixture.bindingID).Scan(
		&policyID, &digest, &grantRevision, &authorityRevision, &selectionGeneration); err != nil {
		t.Fatal(err)
	}
	var scanID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (
			source_grant_id, grant_revision, source_binding_id, authority_revision,
			selection_policy_id, selection_generation, selection_digest,
			state, pending_paths, started_by, completed_at
		)
		VALUES ($1::uuid, $2, $1::uuid, $3, $4::uuid, $5, $6,
			'completed', ARRAY[]::text[], $7::uuid, clock_timestamp())
		RETURNING scan_id::text`, fixture.bindingID, grantRevision, authorityRevision,
		policyID, selectionGeneration, digest, fixture.targetUserID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	var objectID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_binding_id, source_grant_id, connector_account_id, library_id,
			external_id, identity_kind, path, name, is_collection, media_type, etag,
			content_length, modified_at, permissions, state, seen_scan_id
		)
		VALUES ($1::uuid, $1::uuid, $2::uuid, $3::uuid,
			'fileid:synthetic-lock-interleaving', 'fileid',
			'/Existing/synthetic-lock-interleaving.jpg', 'synthetic-lock-interleaving.jpg',
			FALSE, 'image/jpeg', '"synthetic-lock-v1"', 128,
			'2024-02-03T04:05:06Z'::timestamptz, 'D', 'active', $4::uuid)
		RETURNING source_object_id::text`, fixture.bindingID, fixture.connectorID,
		fixture.libraryID, scanID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	var decisionAction, normalizedPath string
	if err := transaction.QueryRow(ctx, `
		SELECT decision.action, decision.normalized_path
		FROM carlina.source_selection_decisions AS decision
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = decision.source_binding_id
		 AND binding.active_policy_id = decision.policy_id
		WHERE decision.source_object_id = $1::uuid`, objectID).Scan(&decisionAction, &normalizedPath); err != nil {
		t.Fatalf("read synthetic DAV selection decision: %v", err)
	}
	if decisionAction != "include" || normalizedPath != "/synthetic-lock-interleaving.jpg" {
		t.Fatalf("synthetic DAV selection = action %q path %q, want include /synthetic-lock-interleaving.jpg",
			decisionAction, normalizedPath)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return objectID
}

func runSourcePublicationConnectorLockInterleaving(t *testing.T, parentContext context.Context,
	pool *pgxpool.Pool, fixture createGrantBindingLockFixture,
	sourceAction func(context.Context, pgx.Tx) error,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parentContext, 8*time.Second)
	publisher, err := pool.Begin(ctx)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	publisherOpen := true
	source, err := pool.Begin(ctx)
	if err != nil {
		_ = publisher.Rollback(context.Background())
		cancel()
		t.Fatal(err)
	}
	sourceOpen := true
	publisherStarted := false
	publisherDone := make(chan error, 1)
	defer func() {
		cleanupContext, cleanupCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cleanupCancel()
		if sourceOpen {
			_ = source.Rollback(cleanupContext)
		}
		if publisherStarted {
			select {
			case <-publisherDone:
			case <-time.After(3 * time.Second):
				t.Error("publication connector lock query did not drain after transaction cleanup")
			}
		}
		if publisherOpen {
			_ = publisher.Rollback(cleanupContext)
		}
		cancel()
	}()

	var publisherPID, sourcePID int32
	if err := publisher.QueryRow(ctx, `
		SELECT library_id FROM carlina.libraries
		WHERE library_id = $1::uuid FOR KEY SHARE`, fixture.libraryID).Scan(new(string)); err != nil {
		t.Fatal(err)
	}
	if err := publisher.QueryRow(ctx, `
		SELECT store_id FROM carlina.stores
		WHERE store_id = $1::uuid FOR SHARE`, fixture.storeID).Scan(new(string)); err != nil {
		t.Fatal(err)
	}
	if err := publisher.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&publisherPID); err != nil {
		t.Fatal(err)
	}
	if err := source.QueryRow(ctx, `
		SELECT connector_account_id FROM carlina.connector_accounts
		WHERE connector_account_id = $1::uuid FOR UPDATE`, fixture.connectorID).Scan(new(string)); err != nil {
		t.Fatal(err)
	}
	if err := source.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&sourcePID); err != nil {
		t.Fatal(err)
	}

	publisherStarted = true
	go func() {
		var locked bool
		err := publisher.QueryRow(ctx, `
			SELECT TRUE FROM carlina.connector_accounts
			WHERE connector_account_id = $1::uuid FOR SHARE`, fixture.connectorID).Scan(&locked)
		if err == nil && !locked {
			err = errors.New("publication connector lock query returned false")
		}
		publisherDone <- err
	}()
	if err := waitForBackendBlockedBy(t, ctx, pool, publisherPID, sourcePID); err != nil {
		t.Fatalf("publication did not block on the source-owned connector row: %v", err)
	}

	if err := sourceAction(ctx, source); err != nil {
		t.Fatalf("source work waited on publication's library lock or failed: %v", err)
	}
	if err := source.Commit(ctx); err != nil {
		t.Fatalf("commit source transaction while publication waits: %v", err)
	}
	sourceOpen = false
	select {
	case err := <-publisherDone:
		publisherStarted = false
		if err != nil {
			t.Fatalf("publication connector FOR SHARE after source commit: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("publication connector lock did not finish after source commit: %v", ctx.Err())
	}
	if err := publisher.Commit(ctx); err != nil {
		t.Fatalf("commit publication lock transaction: %v", err)
	}
	publisherOpen = false
}

func waitForBackendBlockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	blockedPID, blockingPID int32,
) error {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting, blockedByExpected bool
		err := pool.QueryRow(ctx, `
			SELECT COALESCE(activity.wait_event_type = 'Lock', FALSE),
				$2 = ANY(pg_blocking_pids(activity.pid))
			FROM pg_stat_activity AS activity
			WHERE activity.pid = $1`, blockedPID, blockingPID).Scan(&waiting, &blockedByExpected)
		if err != nil {
			return err
		}
		if waiting && blockedByExpected {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("backend %d did not report a lock wait blocked by backend %d", blockedPID, blockingPID)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func assertPreparationStoreSharedMutationFence(t *testing.T, ctx context.Context,
	pool *pgxpool.Pool, fixture createGrantBindingLockFixture,
) {
	t.Helper()
	storeFence, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = storeFence.Rollback(ctx) }()
	if err := fixture.sources.revalidatePreparationStoreForLibrary(ctx, storeFence, fixture.libraryID); err != nil {
		t.Fatalf("revalidatePreparationStoreForLibrary() = %v", err)
	}
	rows := []struct {
		name string
		id   string
		sql  string
	}{
		{name: "library", id: fixture.libraryID, sql: `SELECT library_id::text FROM carlina.libraries WHERE library_id = $1::uuid FOR UPDATE NOWAIT`},
		{name: "store", id: fixture.storeID, sql: `SELECT store_id::text FROM carlina.stores WHERE store_id = $1::uuid FOR UPDATE NOWAIT`},
	}
	for _, row := range rows {
		t.Run(row.name+" mutation waits", func(t *testing.T) {
			probe, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var id string
			err = probe.QueryRow(ctx, row.sql, row.id).Scan(&id)
			_ = probe.Rollback(ctx)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("FOR UPDATE NOWAIT while source shared fence is held returned %v, want SQLSTATE 55P03", err)
			}
		})
	}
	if err := storeFence.Commit(ctx); err != nil {
		t.Fatalf("release shared store validation fence: %v", err)
	}
	for _, row := range rows {
		t.Run(row.name+" mutation succeeds after release", func(t *testing.T) {
			probe, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = probe.Rollback(ctx) }()
			var id string
			if err := probe.QueryRow(ctx, row.sql, row.id).Scan(&id); err != nil {
				t.Fatalf("FOR UPDATE NOWAIT after shared fence release: %v", err)
			}
		})
	}
}
