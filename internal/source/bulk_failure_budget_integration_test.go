//go:build integration

package source

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestBulkGrantFailurePersistenceSurvivesObservedContention(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
	t.Cleanup(func() { fixture.cleanup(t) })
	coordinator := &Coordinator{repository: fixture.sources}
	seed := func() {
		step, acquireErr := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "bulk-contention-reconcile")
		if acquireErr != nil {
			t.Fatal(acquireErr)
		}
		scan, applyErr := fixture.sources.applyStep(ctx, step, []discoveredObject{{ExternalID: "bulk-contention-root", IdentityKind: "fileid", Path: step.Directory, Name: "Existing", IsCollection: true}}, 0, testDAVBinding{})
		if applyErr != nil || scan.State != "completed" {
			t.Fatalf("contention root reconciliation = %q, %v", scan.State, applyErr)
		}
		cancelLatestPreparation(t, ctx, coordinator, fixture.session, fixture.bindingID)
	}
	seed()
	var objectID string
	if err := pool.QueryRow(ctx, `SELECT source_object_id::text FROM carlina.source_objects WHERE source_grant_id=$1::uuid`, fixture.bindingID).Scan(&objectID); err != nil {
		t.Fatal(err)
	}
	exerciseBulkFailurePersistenceContention(t, ctx, pool, coordinator, fixture.sources, fixture.session, fixture.bindingID, objectID)
	exerciseScheduledDAVPublicationFences(t, ctx, pool, coordinator, fixture)
	exerciseScopedDAVRecoveryControls(t, ctx, pool, coordinator, fixture)

	seed()
	var state string
	var missing bool
	if err := pool.QueryRow(ctx, `SELECT state,missing_at IS NOT NULL FROM carlina.source_objects WHERE source_object_id=$1::uuid`, objectID).Scan(&state, &missing); err != nil || state != "active" || missing {
		t.Fatalf("contention object restoration = %q, missing %t, error=%v", state, missing, err)
	}
}

// The small grant-only case retains restoration coverage alongside the large
// DAV connector-authorization-loss case, using the same observed barrier.
func exerciseBulkFailurePersistenceContention(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	coordinator *Coordinator, repository *Repository, session identity.Session, grantID, objectID string,
) {
	t.Helper()
	step, err := repository.acquireStep(ctx, session, grantID, "source-bulk-contention")
	if err != nil {
		t.Fatal(err)
	}
	invalidationErr := requireDAVDenialUnderObjectLock(t, ctx, pool, objectID, func() error {
		return coordinator.persistFailure(step, classifyDAVFailure(nextcloud.ErrDAVForbidden), testDAVBinding{})
	})
	if invalidationErr != nil {
		t.Fatalf("scoped DAV authority denial=%v", invalidationErr)
	}
	assertDAVGrantState(t, ctx, pool, grantID, "inaccessible")
	var activeObjects int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_objects WHERE source_grant_id=$1::uuid AND state='active'`, grantID).Scan(&activeObjects); err != nil || activeObjects != 1 {
		t.Fatalf("inventory retained after denial=%d, error=%v", activeObjects, err)
	}

}
