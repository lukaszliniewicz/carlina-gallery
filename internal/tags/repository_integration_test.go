//go:build integration

package tags

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// This deliberately exercises the database-owned part of the contract. The
// service's live session/source-visibility fence is covered by the API-facing
// integration suite; these assertions ensure direct SQL cannot bypass the
// immutable complete-snapshot rules that service code relies on.
func TestSchema34And35SeedAndProtectTaxonomyAndCatalogTagProjectionState(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	suffix := time.Now().UTC().Format("20060102150405.000000000")
	var storeID, libraryID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores (backend_key,kind) VALUES ($1,'local') RETURNING store_id::text`, "tags-it-store-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "tags-it-library-"+suffix, "Tags integration library", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	var generation int64
	var versionID string
	var nodes, roots int
	if err := pool.QueryRow(ctx, `SELECT generation,active_taxonomy_version_id::text,(SELECT count(*) FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id=s.active_taxonomy_version_id),(SELECT count(*) FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id=s.active_taxonomy_version_id AND n.parent_node_id IS NULL) FROM carlina.taxonomy_states s WHERE library_id=$1::uuid`, libraryID).Scan(&generation, &versionID, &nodes, &roots); err != nil {
		t.Fatal(err)
	}
	if generation != 1 || nodes < 5 || roots != 5 {
		t.Fatalf("seed = generation=%d nodes=%d roots=%d, want complete default", generation, nodes, roots)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, libraryID); epoch != 0 {
		t.Fatalf("seed catalog tag projection epoch = %d, want zero", epoch)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.catalog_tag_projection_library_states SET generation=1 WHERE library_id=$1::uuid`, libraryID); err != nil {
		t.Fatalf("advance catalog tag projection epoch directly: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.catalog_tag_projection_library_states SET updated_at=clock_timestamp() WHERE library_id=$1::uuid`, libraryID); err == nil {
		t.Fatal("catalog tag projection update without a generation advance unexpectedly succeeded")
	} else {
		assertPostgresCode(t, err, "23514")
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.catalog_tag_projection_library_states SET generation=3 WHERE library_id=$1::uuid`, libraryID); err == nil {
		t.Fatal("skip catalog tag projection epoch advance unexpectedly succeeded")
	} else {
		assertPostgresCode(t, err, "23514")
	}
	_, err = pool.Exec(ctx, `DELETE FROM carlina.catalog_tag_projection_library_states WHERE library_id=$1::uuid`, libraryID)
	assertPostgresCode(t, err, "55000")

	_, err = pool.Exec(ctx, `UPDATE carlina.taxonomy_versions SET operation='rename' WHERE taxonomy_version_id=$1::uuid`, versionID)
	assertPostgresCode(t, err, "55000")
	var nodeID string
	if err := pool.QueryRow(ctx, `SELECT node_id::text FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid LIMIT 1`, versionID).Scan(&nodeID); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `DELETE FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND node_id=$2::uuid`, versionID, nodeID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `DELETE FROM carlina.taxonomy_versions WHERE taxonomy_version_id=$1::uuid`, versionID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `DELETE FROM carlina.taxonomy_states WHERE library_id=$1::uuid`, libraryID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND node_id=$2::uuid`, versionID, nodeID)
	assertPostgresCode(t, err, "55000")

	var futureLibraryID string
	if futureLibraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "tags-it-future-"+suffix, "Tags future integration library", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, futureLibraryID); epoch != 0 {
		t.Fatalf("future-library catalog tag projection epoch = %d, want zero", epoch)
	}
	_, err = pool.Exec(ctx, `INSERT INTO carlina.taxonomy_stable_nodes(library_id,node_id,node_key) VALUES($1::uuid,$2::uuid,'schema35-global-unique')`, futureLibraryID, nodeID)
	assertPostgresCode(t, err, "23505")
}

func TestCatalogTagProjectionEpochFencesAndConcurrentWriters(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var animalID, subjectID string
	for _, node := range taxonomy.Nodes {
		switch node.Label {
		case "animal":
			animalID = node.ID
		case "subject":
			subjectID = node.ID
		}
	}
	if animalID == "" || subjectID == "" {
		t.Fatal("default taxonomy leaves are missing")
	}
	firstInput := UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "catalog-tag-projection-first"}
	if _, err := repository.ApplyUserTags(ctx, actor, firstInput); err != nil {
		t.Fatalf("first tag write: %v", err)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 1 {
		t.Fatalf("first tag write epoch = %d, want one", epoch)
	}
	if replayed, err := repository.ApplyUserTags(ctx, actor, firstInput); err != nil || !replayed.Replayed {
		t.Fatalf("exact replay = %+v, %v", replayed, err)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 1 {
		t.Fatalf("exact replay advanced epoch to %d", epoch)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRename, NodeID: subjectID, Label: "Subjects", IdempotencyKey: "catalog-tag-projection-taxonomy-only"}); err != nil {
		t.Fatalf("taxonomy-only change: %v", err)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 1 {
		t.Fatalf("taxonomy-only change advanced tag epoch to %d", epoch)
	}
	updatedTaxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updatedTaxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "catalog-tag-projection-stale"}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale tag write = %v, want generation fence", err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: "10000000-0000-4000-8000-000000000035", ExpectedGeneration: 1, ExpectedTaxonomyGeneration: updatedTaxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "catalog-tag-projection-stale-revision"}); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale revision tag write = %v, want revision fence", err)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 1 {
		t.Fatalf("failed stale command advanced epoch to %d", epoch)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, status.LibraryID, actor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, ExpectedTaxonomyGeneration: updatedTaxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "catalog-tag-projection-revoked"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked tag write = %v, want hidden target", err)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 1 {
		t.Fatalf("revoked command advanced epoch to %d", epoch)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET state='active',revoked_at=NULL WHERE library_id=$1::uuid AND user_id=$2::uuid`, status.LibraryID, actor.UserID); err != nil {
		t.Fatal(err)
	}
	assetA, revisionA := insertTagsRepositoryAdditionalAsset(t, ctx, pool, status.LibraryID)
	assetB, revisionB := insertTagsRepositoryAdditionalAsset(t, ctx, pool, status.LibraryID)
	start := make(chan struct{})
	results := make(chan error, 2)
	var group sync.WaitGroup
	for _, input := range []UserTagInput{
		{AssetID: assetA, RevisionID: revisionA, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updatedTaxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "catalog-tag-projection-concurrent-a"},
		{AssetID: assetB, RevisionID: revisionB, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updatedTaxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "catalog-tag-projection-concurrent-b"},
	} {
		group.Add(1)
		go func(input UserTagInput) {
			defer group.Done()
			<-start
			_, err := repository.ApplyUserTags(ctx, actor, input)
			results <- err
		}(input)
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("concurrent distinct asset tag write: %v", err)
		}
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 3 {
		t.Fatalf("two concurrent distinct-asset writes epoch = %d, want three", epoch)
	}
	var auditGenerations []int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(array_agg((details->>'catalog_tag_projection_generation')::bigint ORDER BY (details->>'catalog_tag_projection_generation')::bigint),'{}') FROM carlina.audit_events WHERE library_id=$1::uuid AND event_type='user_tag.set'`, status.LibraryID).Scan(&auditGenerations); err != nil {
		t.Fatal(err)
	}
	if len(auditGenerations) != 3 || auditGenerations[0] != 1 || auditGenerations[1] != 2 || auditGenerations[2] != 3 {
		t.Fatalf("catalog tag projection audit generations = %v, want [1 2 3]", auditGenerations)
	}
}

func TestCatalogTagProjectionEpochRetriesEightDistinctAssetWriters(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	actor, seedAssetID, _ := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	seedStatus, err := repository.UserTagStatus(ctx, actor, seedAssetID)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.TaxonomyStatus(ctx, actor, seedStatus.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var animalID string
	for _, node := range status.Nodes {
		if node.Label == "animal" {
			animalID = node.ID
			break
		}
	}
	if animalID == "" {
		t.Fatal("default taxonomy animal leaf is missing")
	}
	assets := make([]struct{ assetID, revisionID string }, 8)
	for index := range assets {
		assets[index].assetID, assets[index].revisionID = insertTagsRepositoryAdditionalAsset(t, ctx, pool, status.LibraryID)
	}
	start := make(chan struct{})
	results := make(chan error, len(assets))
	var group sync.WaitGroup
	for index, asset := range assets {
		group.Add(1)
		go func(index int, asset struct{ assetID, revisionID string }) {
			defer group.Done()
			<-start
			_, err := repository.ApplyUserTags(ctx, actor, UserTagInput{
				AssetID: asset.assetID, RevisionID: asset.revisionID,
				ExpectedGeneration: 0, ExpectedTaxonomyGeneration: status.Generation,
				Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: fmt.Sprintf("catalog-tag-projection-eight-%d", index),
			})
			results <- err
		}(index, asset)
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("eight distinct-asset projection writer = %v", err)
		}
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != int64(len(assets)) {
		t.Fatalf("eight-writer catalog tag projection epoch = %d, want %d", epoch, len(assets))
	}
	var heads, audits int
	if err := pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM carlina.user_tag_states WHERE library_id=$1::uuid AND active_user_tag_revision_id IS NOT NULL),
		(SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND event_type='user_tag.set')`, status.LibraryID).Scan(&heads, &audits); err != nil {
		t.Fatal(err)
	}
	if heads != len(assets) || audits != len(assets) {
		t.Fatalf("eight-writer cardinality heads=%d audits=%d, want %d each", heads, audits, len(assets))
	}
}

func TestCatalogTagProjectionEpochDirectSQLHeadLinkage(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	// A direct state/head transition can satisfy every schema-34 provenance
	// rule, but still must not leave catalog pagination authority unchanged.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.user_tag_states(asset_id,revision_id,library_id,generation) VALUES($1::uuid,$2::uuid,$3::uuid,0)`, assetID, revisionID, status.LibraryID); err != nil {
		t.Fatal(err)
	}
	first := publishDirectTagRevision(t, ctx, tx, actor, assetID, revisionID, status.LibraryID, 1, "set", taxonomy.VersionID, taxonomy.Generation, nil, nil, "epoch-link-missing")
	if _, err := tx.Exec(ctx, `UPDATE carlina.user_tag_states SET generation=1,head_user_tag_revision_id=$3::uuid,active_user_tag_revision_id=$3::uuid,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, assetID, revisionID, first); err != nil {
		t.Fatal(err)
	}
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	assetA, revisionA := insertTagsRepositoryAdditionalAsset(t, ctx, pool, status.LibraryID)
	assetB, revisionB := insertTagsRepositoryAdditionalAsset(t, ctx, pool, status.LibraryID)
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	for _, pair := range []struct{ assetID, revisionID, key string }{
		{assetA, revisionA, "epoch-link-bulk-a"},
		{assetB, revisionB, "epoch-link-bulk-b"},
	} {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.user_tag_states(asset_id,revision_id,library_id,generation) VALUES($1::uuid,$2::uuid,$3::uuid,0)`, pair.assetID, pair.revisionID, status.LibraryID); err != nil {
			t.Fatal(err)
		}
		head := publishDirectTagRevision(t, ctx, tx, actor, pair.assetID, pair.revisionID, status.LibraryID, 1, "set", taxonomy.VersionID, taxonomy.Generation, nil, nil, pair.key)
		if _, err := tx.Exec(ctx, `UPDATE carlina.user_tag_states SET generation=1,head_user_tag_revision_id=$3::uuid,active_user_tag_revision_id=$3::uuid,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, pair.assetID, pair.revisionID, head); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.catalog_tag_projection_library_states SET generation=1,updated_at=clock_timestamp() WHERE library_id=$1::uuid`, status.LibraryID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("one epoch advance for two direct heads: %v", err)
	}
	if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 1 {
		t.Fatalf("bulk direct head epoch = %d, want one", epoch)
	}
}

func TestUserTagForeignAssetDoesNotContendOnManagedSourceFence(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, _, _ := insertTagsRepositoryFixture(t, ctx, pool)
	foreignActor, foreignAssetID, foreignRevisionID := insertTagsRepositoryFixture(t, ctx, pool)
	if actor.UserID == foreignActor.UserID {
		t.Fatal("foreign fixture reused the caller user")
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.UserTagStatus(ctx, actor, foreignAssetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign asset preflight visibility = %v, want opaque not found", err)
	}
	locker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Rollback(ctx) //nolint:errcheck
	if _, err := locker.Exec(ctx, `SELECT asset_id FROM carlina.assets WHERE asset_id=$1::uuid FOR UPDATE`, foreignAssetID); err != nil {
		t.Fatal(err)
	}
	probe, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authorizeAsset(ctx, probe, actor, foreignAssetID, false, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign asset nonlocking authorization while asset is locked = %v, want opaque not found", err)
	}
	if err := probe.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	foreignContext, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, err = repository.ApplyUserTags(foreignContext, actor, UserTagInput{
		AssetID: foreignAssetID, RevisionID: foreignRevisionID,
		ExpectedGeneration: 0, ExpectedTaxonomyGeneration: 1,
		Operation: TagSet, IdempotencyKey: "foreign-asset-no-fence-contention",
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign asset while its source fence is locked = %v, want immediate opaque not found", err)
	}
}

func TestUserTagRevokeWinsBeforeLockedAuthorityRecheck(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	for _, test := range []struct {
		name   string
		revoke func(context.Context, pgx.Tx, Actor, string) error
	}{
		{
			name: "membership",
			revoke: func(ctx context.Context, tx pgx.Tx, actor Actor, libraryID string) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, actor.UserID)
				return err
			},
		},
		{
			name: "session",
			revoke: func(ctx context.Context, tx pgx.Tx, actor Actor, _ string) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test-revoke' WHERE session_id=$1::uuid AND user_id=$2::uuid`, actor.SessionID, actor.UserID)
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
			repository, err := NewRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			status, err := repository.UserTagStatus(ctx, actor, assetID)
			if err != nil {
				t.Fatal(err)
			}
			taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
			if err != nil {
				t.Fatal(err)
			}
			revoker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer revoker.Rollback(ctx) //nolint:errcheck
			if err := test.revoke(ctx, revoker, actor, status.LibraryID); err != nil {
				t.Fatal(err)
			}

			result := make(chan error, 1)
			go func() {
				_, err := repository.ApplyUserTags(ctx, actor, UserTagInput{
					AssetID: assetID, RevisionID: revisionID,
					ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation,
					Operation: TagSet, IdempotencyKey: "revoke-wins-" + test.name,
				})
				result <- err
			}()
			waitForUserTagAuthorityLockWait(t, ctx, pool)
			if err := revoker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-result:
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("writer after %s revoke wins = %v, want opaque not found", test.name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("writer did not finish after %s revoke committed", test.name)
			}
			var states, audits int
			if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.user_tag_states WHERE asset_id=$1::uuid AND revision_id=$2::uuid),(SELECT count(*) FROM carlina.audit_events WHERE subject_id=$1::text AND event_type LIKE 'user_tag.%')`, assetID, revisionID).Scan(&states, &audits); err != nil {
				t.Fatal(err)
			}
			if states != 0 || audits != 0 {
				t.Fatalf("revoke-winning writer left states=%d audits=%d", states, audits)
			}
			if epoch := catalogTagProjectionEpoch(t, ctx, pool, status.LibraryID); epoch != 0 {
				t.Fatalf("revoke-winning writer advanced projection epoch to %d", epoch)
			}
		})
	}
}

func TestUserTagReplayRecoveryRevokeWins(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	for _, test := range []struct {
		name   string
		revoke func(context.Context, pgx.Tx, Actor, string) error
	}{
		{
			name: "membership",
			revoke: func(ctx context.Context, tx pgx.Tx, actor Actor, libraryID string) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, libraryID, actor.UserID)
				return err
			},
		},
		{
			name: "session",
			revoke: func(ctx context.Context, tx pgx.Tx, actor Actor, _ string) error {
				_, err := tx.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test-replay-revoke' WHERE session_id=$1::uuid AND user_id=$2::uuid`, actor.SessionID, actor.UserID)
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
			repository, err := NewRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			before, err := repository.UserTagStatus(ctx, actor, assetID)
			if err != nil {
				t.Fatal(err)
			}
			taxonomy, err := repository.TaxonomyStatus(ctx, actor, before.LibraryID)
			if err != nil {
				t.Fatal(err)
			}
			input := UserTagInput{
				AssetID: assetID, RevisionID: revisionID,
				ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation,
				Operation: TagSet, IdempotencyKey: "replay-revoke-wins-" + test.name,
			}
			if _, err := repository.ApplyUserTags(ctx, actor, input); err != nil {
				t.Fatalf("seed replayable tag command: %v", err)
			}
			revoker, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer revoker.Rollback(ctx) //nolint:errcheck
			if err := test.revoke(ctx, revoker, actor, before.LibraryID); err != nil {
				t.Fatal(err)
			}
			result := make(chan struct {
				found bool
				err   error
			}, 1)
			go func() {
				_, found, err := repository.recoverTagReplay(ctx, actor, input, tagDigest(input))
				result <- struct {
					found bool
					err   error
				}{found: found, err: err}
			}()
			waitForUserTagAuthorityLockWait(t, ctx, pool)
			if err := revoker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case outcome := <-result:
				if outcome.found || !errors.Is(outcome.err, ErrNotFound) {
					t.Fatalf("replay recovery after %s revoke = found=%t err=%v, want hidden target", test.name, outcome.found, outcome.err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("replay recovery did not finish after %s revoke committed", test.name)
			}
			if epoch := catalogTagProjectionEpoch(t, ctx, pool, before.LibraryID); epoch != 1 {
				t.Fatalf("replay recovery after %s revoke changed epoch to %d", test.name, epoch)
			}
			var heads, audits int
			if err := pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM carlina.user_tag_states WHERE asset_id=$1::uuid AND revision_id=$2::uuid AND active_user_tag_revision_id IS NOT NULL),
				(SELECT count(*) FROM carlina.audit_events WHERE subject_id=$1::text AND event_type='user_tag.set')`, assetID, revisionID).Scan(&heads, &audits); err != nil {
				t.Fatal(err)
			}
			if heads != 1 || audits != 1 {
				t.Fatalf("replay recovery after %s revoke altered persisted command heads=%d audits=%d", test.name, heads, audits)
			}
		})
	}
}

func TestUserTagReplayRecoveryDoesNotCreateEmptyState(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	input := UserTagInput{
		AssetID: assetID, RevisionID: revisionID,
		ExpectedGeneration: 0, ExpectedTaxonomyGeneration: 1,
		Operation: TagSet, IdempotencyKey: "replay-no-empty-state",
	}
	if _, found, err := repository.recoverTagReplay(ctx, actor, input, tagDigest(input)); err != nil || found {
		t.Fatalf("recovery without prior command = found=%t err=%v", found, err)
	}
	var states int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.user_tag_states WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, assetID, revisionID).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if states != 0 {
		t.Fatalf("recovery created empty tag states = %d", states)
	}
}

func waitForUserTagAuthorityLockWait(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname=current_database() AND pid <> pg_backend_pid()
				  AND wait_event_type='Lock'
				  AND query LIKE '%FROM carlina.assets asset%'
			)
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("writer did not block at locked actor authority recheck")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRepositoryTaxonomyAndExactRevisionTagSnapshots(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	before, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatalf("initial user tags: %v", err)
	}
	if before.Generation != 0 || before.RevisionID != revisionID || len(before.Tags) != 0 {
		t.Fatalf("initial user tags = %+v", before)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, before.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var subjectID, animalID string
	for _, node := range taxonomy.Nodes {
		if node.Label == "subject" {
			subjectID = node.ID
		}
		if node.Label == "animal" {
			animalID = node.ID
		}
	}
	if subjectID == "" || animalID == "" {
		t.Fatal("default template does not expose subject/animal")
	}
	updated, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: before.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Pet", IdempotencyKey: "tags-repository-taxonomy"})
	if err != nil {
		t.Fatalf("create taxonomy child: %v", err)
	}
	if updated.Generation != taxonomy.Generation+1 || len(updated.Nodes) != len(taxonomy.Nodes)+1 {
		t.Fatalf("updated taxonomy = %+v", updated)
	}
	// An exact repeat is a replay, while a divergent body with the same key is
	// rejected instead of silently applying a second tree mutation.
	replay, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: before.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Pet", IdempotencyKey: "tags-repository-taxonomy"})
	if err != nil || !replay.Replayed {
		t.Fatalf("taxonomy replay = %+v, %v", replay, err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: before.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Different", IdempotencyKey: "tags-repository-taxonomy"}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("taxonomy divergent replay error = %v", err)
	}
	tagsStatus, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updated.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "tags-repository-set"})
	if err != nil {
		t.Fatalf("set user tag: %v", err)
	}
	if tagsStatus.Generation != 1 || len(tagsStatus.Tags) != 1 || tagsStatus.Tags[0].NodeID != animalID {
		t.Fatalf("set user tags = %+v", tagsStatus)
	}
	tagsReplay, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updated.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "tags-repository-set"})
	if err != nil || !tagsReplay.Replayed {
		t.Fatalf("user tag replay = %+v, %v", tagsReplay, err)
	}
	renamed, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: before.LibraryID, ExpectedGeneration: updated.Generation, Operation: TaxonomyRename, NodeID: subjectID, Label: "Subjects", IdempotencyKey: "tags-repository-taxonomy-advance"})
	if err != nil {
		t.Fatalf("advance taxonomy after tag command: %v", err)
	}
	lateReplay, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updated.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "tags-repository-set"})
	if err != nil || !lateReplay.Replayed {
		t.Fatalf("late user tag replay after taxonomy advance = %+v, %v", lateReplay, err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updated.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "tags-repository-set"}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("late divergent user tag replay error = %v", err)
	}
	cleared, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, ExpectedTaxonomyGeneration: renamed.Generation, Operation: TagSet, NodeIDs: []string{}, IdempotencyKey: "tags-repository-clear"})
	if err != nil || cleared.Generation != 2 || len(cleared.Tags) != 0 {
		t.Fatalf("clear tags = %+v, %v", cleared, err)
	}
	restored, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 2, ExpectedTaxonomyGeneration: renamed.Generation, Operation: TagRestore, RestoreRevisionID: tagsStatus.History[0].RevisionID, IdempotencyKey: "tags-repository-restore"})
	if err != nil || restored.Generation != 3 || len(restored.Tags) != 1 {
		t.Fatalf("restore tags = %+v, %v", restored, err)
	}
	var auditCount int
	var details string
	if err := pool.QueryRow(ctx, `SELECT count(*),COALESCE((SELECT details::text FROM carlina.audit_events WHERE subject_id=$1 AND event_type='user_tag.set' ORDER BY event_id LIMIT 1),'') FROM carlina.audit_events WHERE subject_id=$1 AND event_type LIKE 'user_tag.%'`, assetID).Scan(&auditCount, &details); err != nil {
		t.Fatal(err)
	}
	if auditCount != 3 || strings.Contains(details, "Pet") || strings.Contains(details, "tags.jpg") {
		t.Fatalf("user tag audit count/details = %d %s", auditCount, details)
	}
	var publishedRevisionID string
	if err := pool.QueryRow(ctx, `SELECT head_user_tag_revision_id::text FROM carlina.user_tag_states WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, assetID, revisionID).Scan(&publishedRevisionID); err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO carlina.user_tag_revision_members(user_tag_revision_id,asset_id,revision_id,library_id,node_id) SELECT $1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid`, publishedRevisionID, assetID, revisionID, before.LibraryID, animalID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `DELETE FROM carlina.user_tag_revisions WHERE user_tag_revision_id=$1::uuid`, publishedRevisionID)
	assertPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `DELETE FROM carlina.user_tag_states WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, assetID, revisionID)
	assertPostgresCode(t, err, "55000")
	if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test-revoke' WHERE session_id=$1::uuid`, actor.SessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: updated.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "tags-repository-set"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked delayed replay = %v, want ErrNotFound", err)
	}
}

func TestTaxonomyCardinalityAndCurrentTagVersionFences(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var mediaID, sceneID, animalID, natureID string
	for _, node := range taxonomy.Nodes {
		switch node.Label {
		case "media":
			mediaID = node.ID
		case "scene":
			sceneID = node.ID
		case "animal":
			animalID = node.ID
		case "nature":
			natureID = node.ID
		}
	}
	if mediaID == "" || sceneID == "" || animalID == "" || natureID == "" {
		t.Fatal("default taxonomy leaves are incomplete")
	}
	tagged, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID, natureID}, IdempotencyKey: "cardinality-tag-two-multiple"})
	if err != nil || len(tagged.Tags) != 2 {
		t.Fatalf("tag two multiple roots = %+v, %v", tagged, err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyMove, NodeID: animalID, ParentNodeID: mediaID, IdempotencyKey: "cardinality-move-to-media"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("move multiple node into media = %v, want ErrInvalidInput", err)
	}
	unchangedTaxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil || unchangedTaxonomy.Generation != taxonomy.Generation {
		t.Fatalf("rejected move changed taxonomy = %+v, %v", unchangedTaxonomy, err)
	}
	unchangedTags, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil || unchangedTags.Generation != tagged.Generation || len(unchangedTags.Tags) != 2 {
		t.Fatalf("rejected move changed tag head = %+v, %v", unchangedTags, err)
	}
	moved, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyMove, NodeID: animalID, ParentNodeID: sceneID, IdempotencyKey: "cardinality-move-within-multiple"})
	if err != nil || moved.Generation != taxonomy.Generation+1 {
		t.Fatalf("equal-cardinality move = %+v, %v", moved, err)
	}

	// The set command cannot choose a stale historical taxonomy even when its
	// selected IDs would otherwise be syntactically valid.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	publishDirectTagRevision(t, ctx, tx, actor, assetID, revisionID, status.LibraryID, tagged.Generation+1, "set", taxonomy.VersionID, taxonomy.Generation, tagged.History[0].RevisionID, nil, "cardinality-stale-set")
	assertPostgresCode(t, tx.Commit(ctx), "23514")
}

func TestEqualCardinalityMoveAndTagWriteRacePreservesTags(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var sceneID, animalID, natureID string
	for _, node := range taxonomy.Nodes {
		switch node.Label {
		case "scene":
			sceneID = node.ID
		case "animal":
			animalID = node.ID
		case "nature":
			natureID = node.ID
		}
	}
	if sceneID == "" || animalID == "" || natureID == "" {
		t.Fatal("default taxonomy leaves are incomplete")
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID, natureID}, IdempotencyKey: "race-cardinality-initial-tags"}); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type raceResult struct {
		kind string
		err  error
	}
	results := make(chan raceResult, 2)
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		<-start
		_, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyMove, NodeID: animalID, ParentNodeID: sceneID, IdempotencyKey: "race-cardinality-move"})
		results <- raceResult{kind: "move", err: err}
	}()
	go func() {
		defer group.Done()
		<-start
		// This exact retry must replay whether it locks before or after the
		// taxonomy move advances the currently active taxonomy generation.
		_, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID, natureID}, IdempotencyKey: "race-cardinality-initial-tags"})
		results <- raceResult{kind: "tag", err: err}
	}()
	close(start)
	group.Wait()
	close(results)
	moveSuccess, tagSuccess := 0, 0
	for result := range results {
		switch result.kind {
		case "move":
			if result.err != nil {
				t.Fatalf("move/tag race move error = %v", result.err)
			}
			moveSuccess++
		case "tag":
			if result.err == nil {
				tagSuccess++
			} else {
				t.Fatalf("move/tag race tag error = %v", result.err)
			}
		}
	}
	if moveSuccess != 1 || tagSuccess != 1 {
		t.Fatalf("move/tag replay race outcomes move=%d tag_success=%d", moveSuccess, tagSuccess)
	}
	currentTaxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range currentTaxonomy.Nodes {
		if node.ID == animalID && node.Cardinality != "multiple" {
			t.Fatalf("raced move changed stable cardinality: %+v", node)
		}
	}
	currentTags, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil || len(currentTags.Tags) != 2 {
		t.Fatalf("raced move/tag lost assertions = %+v, %v", currentTags, err)
	}
}

func TestRepositoryUserTagConcurrentReplayAndGenerationFence(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	var animalID string
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range taxonomy.Nodes {
		if node.Label == "animal" {
			animalID = node.ID
		}
	}
	if animalID == "" {
		t.Fatal("animal leaf is missing")
	}

	input := UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "tags-race-identical"}
	start := make(chan struct{})
	results := make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			_, err := repository.ApplyUserTags(ctx, actor, input)
			results <- err
		}()
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("identical concurrent replay error = %v", err)
		}
	}
	current, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Generation != 1 || len(current.History) != 1 {
		t.Fatalf("concurrent exact replay produced %+v", current)
	}

	// Two distinct generation-1 commands cannot both silently win.
	start = make(chan struct{})
	results = make(chan error, 2)
	for index := range 2 {
		group.Add(1)
		key := "tags-race-generation-a"
		if index == 1 {
			key = "tags-race-generation-b"
		}
		go func(key string) {
			defer group.Done()
			<-start
			_, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 1, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: key})
			results <- err
		}(key)
	}
	close(start)
	group.Wait()
	close(results)
	successes, generationErrors := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrGeneration) {
			generationErrors++
		} else {
			t.Fatalf("divergent generation race error = %v", err)
		}
	}
	if successes != 1 || generationErrors != 1 {
		t.Fatalf("divergent generation race = successes %d generation errors %d", successes, generationErrors)
	}
}

func TestTaxonomySnapshotDirectSQLRejectsEmptyOrUnsafeCoverage(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, _ := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}

	// Version-level validation makes a zero-node historical row uncommittable,
	// even before an attacker attempts to point state at it.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	versionID := nextDirectTaxonomyVersionID(t, ctx, tx)
	publishDirectTaxonomyVersion(t, ctx, tx, actor, status.LibraryID, versionID, taxonomy.Generation+100, taxonomy.VersionID, "direct-empty")
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	// A stable ID cannot be added independently of a complete successor
	// snapshot: the active state must keep covering every known stable node.
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.taxonomy_stable_nodes(library_id,node_key) VALUES($1::uuid,$2)`, status.LibraryID, "node.direct-orphan")
	if err != nil {
		t.Fatal(err)
	}
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	for _, invalid := range []struct {
		key       string
		transform string
	}{
		{"direct-root-deprecated", "CASE WHEN source.parent_node_id IS NULL THEN true ELSE source.deprecated END"},
		{"direct-cardinality", "CASE WHEN source.parent_node_id IS NULL THEN source.cardinality WHEN source.cardinality = 'multiple' THEN 'single' ELSE source.cardinality END"},
	} {
		tx, err = pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Snapshot membership is constructed before its immutable parent. The
		// parent FK is deferred specifically for this publication ordering.
		versionID = nextDirectTaxonomyVersionID(t, ctx, tx)
		if invalid.key == "direct-root-deprecated" {
			_, err = tx.Exec(ctx, `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT $1::uuid,library_id,node_id,parent_node_id,label,slug,cardinality,`+invalid.transform+` FROM carlina.taxonomy_version_nodes source WHERE source.taxonomy_version_id=$2::uuid`, versionID, taxonomy.VersionID)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT $1::uuid,library_id,node_id,parent_node_id,label,slug,`+invalid.transform+`,deprecated FROM carlina.taxonomy_version_nodes source WHERE source.taxonomy_version_id=$2::uuid`, versionID, taxonomy.VersionID)
		}
		if err != nil {
			t.Fatal(err)
		}
		publishDirectTaxonomyVersion(t, ctx, tx, actor, status.LibraryID, versionID, taxonomy.Generation+101+int64(len(invalid.key)), taxonomy.VersionID, invalid.key)
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}
}

func TestSchema34DirectSQLRejectsFalseProvenance(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var subjectID, animalID string
	for _, node := range seed.Nodes {
		switch node.Label {
		case "subject":
			subjectID = node.ID
		case "animal":
			animalID = node.ID
		}
	}
	if subjectID == "" || animalID == "" {
		t.Fatal("default fixture taxonomy is incomplete")
	}
	created, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: seed.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Provenance Child", IdempotencyKey: "provenance-create"})
	if err != nil {
		t.Fatal(err)
	}
	var laterNodeID string
	for _, node := range created.Nodes {
		if node.Label == "Provenance Child" {
			laterNodeID = node.ID
		}
	}
	if laterNodeID == "" {
		t.Fatal("created taxonomy node is missing")
	}
	// A normal restore proves the deferred validator accepts the documented
	// target clone plus later deprecated tombstone construction.
	restoredTaxonomy, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: created.Generation, Operation: TaxonomyRestore, RestoreVersionID: seed.VersionID, IdempotencyKey: "provenance-restore"})
	if err != nil {
		t.Fatalf("ordinary taxonomy restore: %v", err)
	}
	for _, node := range restoredTaxonomy.Nodes {
		if node.ID == laterNodeID && !node.Deprecated {
			t.Fatal("later taxonomy node was not restored as a tombstone")
		}
	}

	for _, invalid := range []struct {
		key              string
		operation        string
		predecessor      any
		restores         any
		forceLaterActive bool
	}{
		{"null-predecessor", "rename", nil, nil, false},
		{"nonadjacent-predecessor", "rename", seed.VersionID, nil, false},
		{"restore-without-target", "restore", restoredTaxonomy.VersionID, nil, false},
		{"nonrestore-with-target", "rename", restoredTaxonomy.VersionID, seed.VersionID, false},
		// This has a complete and structurally valid snapshot, but the later
		// node is not the required predecessor-copy tombstone.
		{"false-restore-content", "restore", restoredTaxonomy.VersionID, seed.VersionID, true},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		versionID := nextDirectTaxonomyVersionID(t, ctx, tx)
		copyDirectTaxonomySnapshot(t, ctx, tx, versionID, restoredTaxonomy.VersionID, invalid.forceLaterActive, laterNodeID)
		publishDirectTaxonomyVersionDetails(t, ctx, tx, actor, status.LibraryID, versionID, restoredTaxonomy.Generation+1, invalid.operation, invalid.predecessor, invalid.restores, "provenance-"+invalid.key)
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}

	for _, update := range []struct {
		query string
		args  []any
	}{
		{`UPDATE carlina.taxonomy_states SET generation=generation+1 WHERE library_id=$1::uuid`, []any{status.LibraryID}},
		{`UPDATE carlina.taxonomy_states SET generation=1,active_taxonomy_version_id=$2::uuid WHERE library_id=$1::uuid`, []any{status.LibraryID, seed.VersionID}},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, update.query, update.args...); err != nil {
			t.Fatal(err)
		}
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}
	// A pre-existing valid revision cannot be used to manufacture a positive
	// tag state: the state machine must first record its zero-generation base.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	directTagID := publishDirectTagRevision(t, ctx, tx, actor, assetID, revisionID, status.LibraryID, 1, "set", restoredTaxonomy.VersionID, restoredTaxonomy.Generation, nil, nil, "provenance-positive-initial-state")
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.user_tag_states(asset_id,revision_id,library_id,generation,head_user_tag_revision_id,active_user_tag_revision_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,$4::uuid,$4::uuid)`, assetID, revisionID, status.LibraryID, directTagID); err != nil {
		t.Fatal(err)
	}
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	firstTags, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: restoredTaxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "provenance-tags-set"})
	if err != nil {
		t.Fatal(err)
	}
	clearedTags, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: firstTags.Generation, ExpectedTaxonomyGeneration: restoredTaxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "provenance-tags-clear"})
	if err != nil {
		t.Fatal(err)
	}
	emptyRestoreTarget := clearedTags.History[0].RevisionID
	emptyRestoredTags, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: clearedTags.Generation, ExpectedTaxonomyGeneration: restoredTaxonomy.Generation, Operation: TagRestore, RestoreRevisionID: emptyRestoreTarget, IdempotencyKey: "provenance-tags-empty-restore"})
	if err != nil || len(emptyRestoredTags.Tags) != 0 {
		t.Fatalf("ordinary empty user-tag restore = %+v, %v", emptyRestoredTags, err)
	}
	var tagHeadID string
	if err := pool.QueryRow(ctx, `SELECT head_user_tag_revision_id::text FROM carlina.user_tag_states WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, assetID, revisionID).Scan(&tagHeadID); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct {
		key         string
		operation   string
		taxonomyID  string
		taxonomyGen int64
		restores    any
	}{
		{"taxonomy-generation", "set", restoredTaxonomy.VersionID, restoredTaxonomy.Generation + 1, nil},
		{"set-with-restore", "set", restoredTaxonomy.VersionID, restoredTaxonomy.Generation, firstTags.History[0].RevisionID},
		{"restore-without-target", "restore", restoredTaxonomy.VersionID, restoredTaxonomy.Generation, nil},
		// The target's first set contains animal; an empty direct restore is a
		// false history even though an empty snapshot itself is valid.
		{"false-restore-members", "restore", restoredTaxonomy.VersionID, restoredTaxonomy.Generation, firstTags.History[0].RevisionID},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		publishDirectTagRevision(t, ctx, tx, actor, assetID, revisionID, status.LibraryID, emptyRestoredTags.Generation+1, invalid.operation, invalid.taxonomyID, invalid.taxonomyGen, tagHeadID, invalid.restores, "provenance-tag-"+invalid.key)
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}
	for _, update := range []struct {
		query string
		args  []any
	}{
		{`UPDATE carlina.user_tag_states SET generation=generation+1 WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, []any{assetID, revisionID}},
		{`UPDATE carlina.user_tag_states SET generation=1,head_user_tag_revision_id=$3::uuid,active_user_tag_revision_id=$3::uuid WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, []any{assetID, revisionID, firstTags.History[0].RevisionID}},
	} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, update.query, update.args...); err != nil {
			t.Fatal(err)
		}
		assertPostgresCode(t, tx.Commit(ctx), "23514")
	}
}

func TestSchema34RejectsUnlinkedPublishedSuccessors(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	orphanVersionID := nextDirectTaxonomyVersionID(t, ctx, tx)
	copyDirectTaxonomySnapshot(t, ctx, tx, orphanVersionID, taxonomy.VersionID, false, "")
	publishDirectTaxonomyVersion(t, ctx, tx, actor, status.LibraryID, orphanVersionID, taxonomy.Generation+1, taxonomy.VersionID, "orphan-successor")
	assertPostgresCode(t, tx.Commit(ctx), "23514")

	var subjectID string
	for _, node := range taxonomy.Nodes {
		if node.Label == "subject" {
			subjectID = node.ID
		}
	}
	if subjectID == "" {
		t.Fatal("subject root is missing")
	}
	advancedTaxonomy, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRename, NodeID: subjectID, Label: "Subjects", IdempotencyKey: "orphan-normal-taxonomy"})
	if err != nil {
		t.Fatalf("normal taxonomy state-linked command: %v", err)
	}
	empty, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: advancedTaxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "orphan-empty-set"})
	if err != nil || empty.Generation != 1 {
		t.Fatalf("normal empty tag set = %+v, %v", empty, err)
	}
	var tagHeadID string
	if err := pool.QueryRow(ctx, `SELECT head_user_tag_revision_id::text FROM carlina.user_tag_states WHERE asset_id=$1::uuid AND revision_id=$2::uuid`, assetID, revisionID).Scan(&tagHeadID); err != nil {
		t.Fatal(err)
	}
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	publishDirectTagRevision(t, ctx, tx, actor, assetID, revisionID, status.LibraryID, empty.Generation+1, "set", advancedTaxonomy.VersionID, advancedTaxonomy.Generation, tagHeadID, nil, "orphan-tag-successor")
	assertPostgresCode(t, tx.Commit(ctx), "23514")
	if restored, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: empty.Generation, ExpectedTaxonomyGeneration: advancedTaxonomy.Generation, Operation: TagRestore, RestoreRevisionID: empty.History[0].RevisionID, IdempotencyKey: "orphan-empty-restore"}); err != nil || restored.Generation != 2 || len(restored.Tags) != 0 {
		t.Fatalf("normal empty tag restore = %+v, %v", restored, err)
	}
}

func TestTagSetPreservesOnlyImmediatelySelectedLegacyNodes(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var animalID string
	for _, node := range taxonomy.Nodes {
		if node.Label == "animal" {
			animalID = node.ID
		}
	}
	if animalID == "" {
		t.Fatal("default animal leaf is missing")
	}
	first, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "legacy-initial"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: animalID, Label: "Dog", IdempotencyKey: "legacy-child"}); err != nil {
		t.Fatal(err)
	}
	currentTaxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: first.Generation, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "legacy-stale-taxonomy"}); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale taxonomy generation error = %v", err)
	}
	preserved, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: first.Generation, ExpectedTaxonomyGeneration: currentTaxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "legacy-preserve"})
	if err != nil || len(preserved.Tags) != 1 {
		t.Fatalf("preserve historical non-leaf = %+v, %v", preserved, err)
	}
	// An unrelated tree edit must not silently erase a deliberate legacy value;
	// it remains carry-forward eligible only because it is in the immediate head.
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: currentTaxonomy.Generation, Operation: TaxonomyRename, NodeID: animalID, Label: "Animals", IdempotencyKey: "legacy-unrelated"}); err != nil {
		t.Fatal(err)
	}
	newTaxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	preserved, err = repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: preserved.Generation, ExpectedTaxonomyGeneration: newTaxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "legacy-preserve-after-edit"})
	if err != nil {
		t.Fatalf("preserve after unrelated taxonomy edit: %v", err)
	}
	preservedRevisionID := preserved.History[0].RevisionID
	removed, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: preserved.Generation, ExpectedTaxonomyGeneration: newTaxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "legacy-remove"})
	if err != nil || len(removed.Tags) != 0 {
		t.Fatalf("remove legacy selection = %+v, %v", removed, err)
	}
	rolledBack, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: removed.Generation, ExpectedTaxonomyGeneration: newTaxonomy.Generation, Operation: TagRestore, RestoreRevisionID: preservedRevisionID, IdempotencyKey: "legacy-restore-preserved"})
	if err != nil || len(rolledBack.Tags) != 1 || rolledBack.Tags[0].NodeID != animalID {
		t.Fatalf("restore preserved non-leaf = %+v, %v", rolledBack, err)
	}
	removedAgain, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: rolledBack.Generation, ExpectedTaxonomyGeneration: newTaxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "legacy-remove-again"})
	if err != nil || len(removedAgain.Tags) != 0 {
		t.Fatalf("remove restored legacy selection = %+v, %v", removedAgain, err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: removedAgain.Generation, ExpectedTaxonomyGeneration: newTaxonomy.Generation, Operation: TagSet, NodeIDs: []string{animalID}, IdempotencyKey: "legacy-readd"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("re-add non-leaf error = %v", err)
	}
}

func TestTaxonomyRestoreAndAccessFences(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, revisionID := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRestore, RestoreVersionID: "10000000-0000-4000-8000-000000000099", IdempotencyKey: "restore-missing"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("missing taxonomy restore = %v", err)
	}
	foreignVersion := insertForeignTaxonomy(t, ctx, pool, actor)
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRestore, RestoreVersionID: foreignVersion, IdempotencyKey: "restore-foreign"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("foreign taxonomy restore = %v", err)
	}
	badCSRF := actor
	badCSRF.CSRFHash = strings.Repeat("c", 64)
	if _, err := repository.UserTagStatus(ctx, badCSRF, assetID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bad csrf tags status = %v", err)
	}
	if _, err := repository.TaxonomyStatus(ctx, badCSRF, status.LibraryID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bad csrf taxonomy status = %v", err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: "10000000-0000-4000-8000-000000000098", ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "wrong-current-revision"}); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale current revision = %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.library_memberships SET role='viewer' WHERE library_id=$1::uuid AND user_id=$2::uuid`, status.LibraryID, actor.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyRestore, RestoreVersionID: taxonomy.VersionID, IdempotencyKey: "viewer-taxonomy"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("viewer taxonomy write = %v", err)
	}
	if _, err := repository.ApplyUserTags(ctx, actor, UserTagInput{AssetID: assetID, RevisionID: revisionID, ExpectedGeneration: 0, ExpectedTaxonomyGeneration: taxonomy.Generation, Operation: TagSet, NodeIDs: nil, IdempotencyKey: "viewer-tags"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("viewer tag write = %v", err)
	}
}

func TestTaxonomyConcurrentIdenticalReplayAuditsOnce(t *testing.T) {
	pool := openTagsIntegrationPool(t)
	defer pool.Close()
	ctx := context.Background()
	actor, assetID, _ := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}
	taxonomy, err := repository.TaxonomyStatus(ctx, actor, status.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	var subjectID string
	for _, node := range taxonomy.Nodes {
		if node.Label == "subject" {
			subjectID = node.ID
		}
	}
	input := TaxonomyInput{LibraryID: status.LibraryID, ExpectedGeneration: taxonomy.Generation, Operation: TaxonomyCreate, ParentNodeID: subjectID, Label: "Concurrent", IdempotencyKey: "taxonomy-concurrent"}
	start := make(chan struct{})
	results := make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			_, err := repository.ApplyTaxonomy(ctx, actor, input)
			results <- err
		}()
	}
	close(start)
	group.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("taxonomy concurrent replay = %v", err)
		}
	}
	var auditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND event_type='taxonomy.create'`, status.LibraryID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatalf("taxonomy audit count = %d, want one", auditCount)
	}
}

func insertForeignTaxonomy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, actor Actor) string {
	t.Helper()
	suffix := time.Now().UTC().Format("20060102150405.000000000")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var storeID, libraryID, versionID string
	var insertErr error
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, `tags-foreign-store-`+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, tx, `tags-foreign-library-`+suffix, "Foreign taxonomy", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role) VALUES($1::uuid,$2::uuid,'owner')`, libraryID, actor.UserID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id=$1::uuid`, libraryID).Scan(&versionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return versionID
}

func openTagsIntegrationPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func nextDirectTaxonomyVersionID(t *testing.T, ctx context.Context, tx pgx.Tx) string {
	t.Helper()
	var versionID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&versionID); err != nil {
		t.Fatal(err)
	}
	return versionID
}

func publishDirectTaxonomyVersion(t *testing.T, ctx context.Context, tx pgx.Tx, actor Actor, libraryID, versionID string, generation int64, predecessorID, key string) {
	t.Helper()
	publishDirectTaxonomyVersionDetails(t, ctx, tx, actor, libraryID, versionID, generation, "rename", predecessorID, nil, key)
}

func publishDirectTaxonomyVersionDetails(t *testing.T, ctx context.Context, tx pgx.Tx, actor Actor, libraryID, versionID string, generation int64, operation string, predecessorID, restoresID any, key string) {
	t.Helper()
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.taxonomy_versions(taxonomy_version_id,library_id,generation,operation,predecessor_version_id,restores_version_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3,$4,$5::uuid,$6::uuid,$7::uuid,$8::uuid,$9,$10,repeat('a',64))`, versionID, libraryID, generation, operation, predecessorID, restoresID, actor.UserID, actor.SessionID, "direct-taxonomy-"+key, key); err != nil {
		t.Fatal(err)
	}
}

func copyDirectTaxonomySnapshot(t *testing.T, ctx context.Context, tx pgx.Tx, versionID, sourceVersionID string, forceLaterActive bool, laterNodeID string) {
	t.Helper()
	query := `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT $1::uuid,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated FROM carlina.taxonomy_version_nodes source WHERE source.taxonomy_version_id=$2::uuid`
	args := []any{versionID, sourceVersionID}
	if forceLaterActive {
		query = `INSERT INTO carlina.taxonomy_version_nodes(taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) SELECT $1::uuid,library_id,node_id,parent_node_id,label,slug,cardinality,CASE WHEN source.node_id=$3::uuid THEN false ELSE deprecated END FROM carlina.taxonomy_version_nodes source WHERE source.taxonomy_version_id=$2::uuid`
		args = append(args, laterNodeID)
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		t.Fatal(err)
	}
}

func publishDirectTagRevision(t *testing.T, ctx context.Context, tx pgx.Tx, actor Actor, assetID, revisionID, libraryID string, generation int64, operation, taxonomyVersionID string, taxonomyGeneration int64, supersedesID, restoresID any, key string) string {
	t.Helper()
	var tagRevisionID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&tagRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.user_tag_revisions(user_tag_revision_id,asset_id,revision_id,library_id,generation,operation,taxonomy_version_id,taxonomy_generation,supersedes_revision_id,restores_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7::uuid,$8,$9::uuid,$10::uuid,$11::uuid,$12::uuid,$13,$14,repeat('b',64))`, tagRevisionID, assetID, revisionID, libraryID, generation, operation, taxonomyVersionID, taxonomyGeneration, supersedesID, restoresID, actor.UserID, actor.SessionID, "direct-user-tag-"+key, key); err != nil {
		t.Fatal(err)
	}
	return tagRevisionID
}

func insertTagsRepositoryFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (Actor, string, string) {
	t.Helper()
	suffix := time.Now().UTC().Format("20060102150405.000000000")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var storeID, libraryID, userID, sessionID, assetID, blobID, revisionID, inspectionJobID string
	var insertErr error
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "tags-repo-store-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, tx, "tags-repo-library-"+suffix, "Tags repo library", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES('Tags repository user') RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'0'),repeat('b',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, suffix).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role) VALUES($1::uuid,$2::uuid,'owner')`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,repeat('c',64),1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "tags-repo/"+suffix).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'tags.jpg','image/jpeg',1,repeat('c',64),'ready',32,24,32,24,1,'tags-test-v1',clock_timestamp(),$4::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, inspectionJobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: strings.Repeat("b", 64), RequestID: "tags-repository-request"}, assetID, revisionID
}

func insertTagsRepositoryAdditionalAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) (string, string) {
	t.Helper()
	suffix := time.Now().UTC().Format("20060102150405.000000000")
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var storeID, assetID, blobID, revisionID, inspectionJobID string
	if err := tx.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'d'),1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, "tags-repo-additional/"+suffix).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'tags-additional.jpg','image/jpeg',1,lpad(md5($1::text),64,'d'),'ready',32,24,32,24,1,'tags-test-v1',clock_timestamp(),$4::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, inspectionJobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return assetID, revisionID
}

func catalogTagProjectionEpoch(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID string) int64 {
	t.Helper()
	var generation int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.catalog_tag_projection_library_states WHERE library_id=$1::uuid`, libraryID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	return generation
}

func assertPostgresCode(t *testing.T, err error, want string) {
	t.Helper()
	var postgresErr *pgconn.PgError
	if !errors.As(err, &postgresErr) || postgresErr.Code != want {
		t.Fatalf("PostgreSQL error = %v, want code %s", err, want)
	}
}
