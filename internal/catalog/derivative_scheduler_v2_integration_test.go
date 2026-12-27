//go:build integration

package catalog

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestExplicitTypedPlannerUsesExecutableV3Selection(t *testing.T) {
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
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, "planner.v3."+suffix, "planner.v3."+suffix)
	cleanupQueuedSourceVisibilityDerivativeJobs(t, pool, fixture.SourceRevisionID)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	target := inspectionTargetForRuntimeAcceptance(t, ctx, pool, fixture.SourceRevisionID)

	before := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID)
	if err := scheduleExplicitTypedDerivativePlan(ctx, repository, pool, target); err != nil {
		t.Fatalf("executable v3 planner error = %v", err)
	}
	if after := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); after <= before {
		t.Fatalf("executable v3 planner attempts = %d after %d, want explicit work enqueued", after, before)
	}
}
