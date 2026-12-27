//go:build integration

package catalog

import (
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// This is the input-ledger boundary, not a rendering/transport benchmark. The
// existing materializer suite separately exercises physical publication/deletion.
// A shorter scheduling retry must fit inside ordinary used-input retention;
// keeping the original indefinitely would hide the admission problem.
func TestBackgroundCapacityRetryReusesUsedSourceInputPostgreSQL(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	suffix := testsupport.Schema54Suffix("background-input-delay")
	fixture := newRevisionSourceInputFixtureWithIdle(t, ctx, pool, repository, suffix, true, 30)
	first := newRevisionSourceInputDerivativeLease(t, ctx, pool, repository.jobs, fixture, suffix+"first", 2)
	input, err := repository.AcquireRevisionSourceInput(ctx, first, fixture.RevisionID)
	if err != nil || input.Hold == nil || input.DeferredJob != nil {
		t.Fatalf("first consumer did not acquire existing input: %+v, %v", input, err)
	}
	fixture.trackHold(*input.Hold)
	if err = repository.ReleaseSourceInput(ctx, *input.Hold); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.jobs.Complete(ctx, first, jobs.Completion{}); err != nil {
		t.Fatal(err)
	}
	// Exercise the used clock, even though the unused ten-minute grace expired.
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_input_reservations
		SET ready_at=clock_timestamp()-interval '1 hour',
		    last_used_at=clock_timestamp()-interval '10 seconds'
		WHERE input_id=$1::uuid`, fixture.InputID); err != nil {
		t.Fatal(err)
	}
	head := readRevisionInputPriorityHead(t, ctx, pool, fixture)
	retry := time.NewTimer(5 * time.Second)
	defer retry.Stop()
	reclaim := time.NewTicker(time.Second)
	defer reclaim.Stop()
waiting:
	for {
		if claims, claimErr := repository.ClaimSourceInputReclamation(ctx, fixture.BackendKey, 1); claimErr != nil || len(claims) != 0 {
			t.Fatalf("normal reclamation during admission delay: claims=%d, %v", len(claims), claimErr)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-retry.C:
			break waiting
		case <-reclaim.C:
		}
	}
	second := newRevisionSourceInputDerivativeLease(t, ctx, pool, repository.jobs, fixture, suffix+"second", 3)
	reused, err := repository.AcquireRevisionSourceInput(ctx, second, fixture.RevisionID)
	if err != nil || reused.Hold == nil || reused.DeferredJob != nil ||
		reused.Hold.InputID != fixture.InputID || reused.ObjectKey != fixture.InputObjectKey ||
		reused.BackendKey != fixture.BackendKey {
		t.Fatalf("delayed consumer did not reuse exact input: %+v, %v", reused, err)
	}
	fixture.trackHold(*reused.Hold)
	if after := readRevisionInputPriorityHead(t, ctx, pool, fixture); after != head {
		t.Fatalf("reuse created another acquisition: before=%+v after=%+v", head, after)
	}
	if err = repository.ReleaseSourceInput(ctx, *reused.Hold); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.jobs.Complete(ctx, second, jobs.Completion{}); err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `UPDATE carlina.source_input_reservations
		SET last_used_at=clock_timestamp()-interval '31 seconds'
		WHERE input_id=$1::uuid`, fixture.InputID); err != nil {
		t.Fatal(err)
	}
	claims, err := repository.ClaimSourceInputReclamation(ctx, fixture.BackendKey, 1)
	if err != nil || len(claims) != 1 || claims[0].InputID != fixture.InputID {
		t.Fatalf("expired used input was not reclaimable: %+v, %v", claims, err)
	}
	if err = repository.CompleteSourceInputReclamation(ctx, claims[0]); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.source_input_reservations
		WHERE input_id=$1::uuid`, fixture.InputID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("reclamation retained reservation: count=%d, %v", remaining, err)
	}
}
