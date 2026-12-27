//go:build integration

package source

import (
	"context"
	"encoding/json"
	"path"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestDAVScanReadOnlyAuthorityLocksPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal("open configured disposable DAV lock database failed")
	}
	t.Cleanup(pool.Close)
	t.Run("scan responses retain binding through partial and completed steps", func(t *testing.T) {
		fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
		t.Cleanup(func() { fixture.cleanup(t) })
		step, err := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "dav-response-binding")
		if err != nil {
			t.Fatal(err)
		}
		scanID := step.ScanID
		child := discoveredObject{ExternalID: "dav-response-child", IdentityKind: "fileid",
			Path: path.Join(step.Directory, "Child"), Name: "Child", IsCollection: true}
		objects := append(davAuthorityRootListing(step), child)
		for _, state := range []string{"running", "completed"} {
			scan, err := fixture.sources.applyStep(ctx, step, objects, 0, testDAVBinding{})
			if err != nil {
				t.Fatal(err)
			}
			if scan.State != state || scan.ID != scanID {
				t.Fatalf("scan response state=%s id=%s, want state=%s id=%s", scan.State, scan.ID, state, scanID)
			}
			encoded, err := json.Marshal(scan)
			if err != nil {
				t.Fatal(err)
			}
			var response map[string]any
			if err := json.Unmarshal(encoded, &response); err != nil {
				t.Fatal(err)
			}
			if response["source_binding_id"] != fixture.bindingID {
				t.Fatalf("%s scan source_binding_id=%v, want %s", state, response["source_binding_id"], fixture.bindingID)
			}
			if state == "running" {
				step, err = fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "dav-response-binding-resume")
				if err != nil {
					t.Fatal(err)
				}
				objects = []discoveredObject{child}
			}
		}
	})
	for _, operation := range []string{"interactive acquisition", "scheduled acquisition", "application", "grant-only failure"} {
		t.Run(operation+" remains compatible with shared authority", func(t *testing.T) {
			fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
			t.Cleanup(func() { fixture.cleanup(t) })
			var step scanStep
			var job jobs.Job
			var target ScheduledReconcile
			if operation == "scheduled acquisition" {
				job, target = prepareDAVAuthorityScheduledScan(t, ctx, pool, fixture, fixture.bindingID)
			} else if operation != "interactive acquisition" {
				step, err = fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "dav-lock-prepare")
				if err != nil {
					t.Fatal(err)
				}
			}
			holder, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(ctx) }()
			holdDAVScanSharedAuthority(t, ctx, holder, fixture)
			bounded, boundedCancel := context.WithTimeout(ctx, 2*time.Second)
			defer boundedCancel()
			switch operation {
			case "interactive acquisition":
				step, err = fixture.sources.acquireStep(bounded, fixture.session, fixture.bindingID, "dav-lock-interactive")
			case "scheduled acquisition":
				step, err = fixture.sources.acquireScheduledStep(bounded, job.CurrentLease(), target)
			case "application":
				var scan Scan
				scan, err = fixture.sources.applyStep(bounded, step, davAuthorityRootListing(step), 0, testDAVBinding{})
				if err == nil && scan.State != "completed" {
					t.Fatalf("shared-authority application state=%s, want completed", scan.State)
				}
			case "grant-only failure":
				err = fixture.sources.recordStepFailure(bounded, step, classifyDAVFailure(nextcloud.ErrDAVForbidden), testDAVBinding{})
			}
			if err != nil {
				t.Fatalf("%s must finish while connector, user and membership SHARE locks remain held: %v", operation, err)
			}
			if step.ScanID == "" {
				t.Fatal("real scan lease was not acquired")
			}
			var connectorState string
			if err := pool.QueryRow(ctx, `SELECT state FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid`, fixture.connectorID).Scan(&connectorState); err != nil || connectorState != "active" {
				t.Fatalf("read-only connector authority changed state=%s error=%v", connectorState, err)
			}
			if operation == "grant-only failure" {
				assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible")
			} else {
				assertDAVGrantState(t, ctx, pool, fixture.bindingID, "active")
			}
		})
	}

	t.Run("two bindings sharing authority permit the ordered binding batch to finish", func(t *testing.T) {
		fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
		t.Cleanup(func() { fixture.cleanup(t) })
		other := createDAVAuthoritySiblingGrant(t, ctx, fixture)
		first, second := fixture.bindingID, other
		if first > second {
			first, second = second, first
		}
		job, target := prepareDAVAuthorityScheduledScan(t, ctx, pool, fixture, second)
		batch, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = batch.Rollback(ctx) }()
		if err := lockDAVScanBinding(ctx, batch, first); err != nil {
			t.Fatal(err)
		}
		holdDAVScanSharedAuthority(t, ctx, batch, fixture)
		// A batch has locked its first binding and read the shared witnesses.
		// An exclusive connector acquisition on the second binding would wait
		// for this batch, which next needs that same second binding. Require the
		// real scheduled acquisition and publication to finish before advancing
		// the batch, avoiding dependence on PostgreSQL's deadlock victim choice.
		bounded, boundedCancel := context.WithTimeout(ctx, 2*time.Second)
		defer boundedCancel()
		step, err := fixture.sources.acquireScheduledStep(bounded, job.CurrentLease(), target)
		if err != nil {
			t.Fatalf("second binding acquisition blocked behind shared connector witnesses: %v", err)
		}
		scan, err := fixture.sources.applyStep(bounded, step, davAuthorityRootListing(step), 0, testDAVBinding{})
		if err != nil || scan.State != "completed" {
			t.Fatalf("second binding application state=%s error=%v", scan.State, err)
		}
		if err := lockNextcloudConnectorBindings(bounded, batch, fixture.connectorID); err != nil {
			t.Fatalf("ordered two-binding batch could not finish: %v", err)
		}
		if err := batch.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		assertDAVGrantState(t, ctx, pool, first, "active")
		assertDAVGrantState(t, ctx, pool, second, "active")
	})

	t.Run("connector reauthorization remains an exclusive current writer", func(t *testing.T) {
		fixture := newCreateGrantBindingLockFixture(t, ctx, pool)
		t.Cleanup(func() { fixture.cleanup(t) })
		other := createDAVAuthoritySiblingGrant(t, ctx, fixture)
		firstRevision := assertDAVGrantState(t, ctx, pool, fixture.bindingID, "active")
		otherRevision := assertDAVGrantState(t, ctx, pool, other, "active")
		step, err := fixture.sources.acquireStep(ctx, fixture.session, fixture.bindingID, "dav-lock-denial")
		if err != nil {
			t.Fatal(err)
		}
		holder, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback(ctx) }()
		if _, err := holder.Exec(ctx, `SELECT connector_account_id FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid FOR SHARE`, fixture.connectorID); err != nil {
			t.Fatal(err)
		}
		var holderPID int32
		if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
			t.Fatal(err)
		}
		writerContext, writerCancel := context.WithTimeout(ctx, 10*time.Second)
		defer writerCancel()
		done := make(chan error, 1)
		go func() {
			done <- fixture.sources.recordStepFailure(writerContext, step, classifyDAVFailure(nextcloud.ErrUnauthorized), testDAVBinding{})
		}()
		waitForDAVAuthorityFailureWriter(t, ctx, pool, holderPID)
		select {
		case err := <-done:
			t.Fatalf("connector writer bypassed shared connector lock: %v", err)
		default:
		}
		if err := holder.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-writerContext.Done():
			t.Fatal("connector denial did not finish after shared lock release")
		}
		var state string
		if err := pool.QueryRow(ctx, `SELECT state FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid`, fixture.connectorID).Scan(&state); err != nil || state != "reauthorization_required" {
			t.Fatalf("connector denial state=%s error=%v", state, err)
		}
		if assertDAVGrantState(t, ctx, pool, fixture.bindingID, "inaccessible") != firstRevision+1 || assertDAVGrantState(t, ctx, pool, other, "inaccessible") != otherRevision+1 {
			t.Fatal("connector-wide denial did not fence both grants exactly once")
		}
	})
}

func holdDAVScanSharedAuthority(t *testing.T, ctx context.Context, transaction pgx.Tx, fixture createGrantBindingLockFixture) {
	t.Helper()
	var connectorID string
	if err := transaction.QueryRow(ctx, `SELECT c.connector_account_id::text
		FROM carlina.connector_accounts AS c
		JOIN carlina.users AS u ON u.user_id=c.user_id
		JOIN carlina.library_memberships AS m ON m.user_id=u.user_id AND m.library_id=$2::uuid
		WHERE c.connector_account_id=$1::uuid
		FOR SHARE OF c,u,m`, fixture.connectorID, fixture.libraryID).Scan(&connectorID); err != nil || connectorID != fixture.connectorID {
		t.Fatalf("hold current shared DAV authority: %v", err)
	}
}

func createDAVAuthoritySiblingGrant(t *testing.T, ctx context.Context, fixture createGrantBindingLockFixture) string {
	t.Helper()
	result, err := fixture.sources.createGrant(ctx, fixture.session, CreateGrantInput{ConnectorAccountID: fixture.connectorID, LibraryID: fixture.libraryID, RootPath: "/Sibling"}, "dav-lock-sibling")
	if err != nil || !result.Created {
		t.Fatalf("create second real shared-connector binding: created=%t error=%v", result.Created, err)
	}
	return result.Grant.ID
}

func prepareDAVAuthorityScheduledScan(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture createGrantBindingLockFixture, bindingID string) (jobs.Job, ScheduledReconcile) {
	t.Helper()
	// Prioritize this fixture's exact current binding in the real scheduler.
	if _, err := pool.Exec(ctx, `UPDATE carlina.source_bindings SET next_reconcile_at='1970-01-01T00:00:00Z' WHERE source_binding_id=$1::uuid`, bindingID); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.sources.scheduleReconciliations(ctx, time.Minute, 1)
	if err != nil || result.Created != 1 {
		t.Fatalf("schedule exact current DAV binding: %+v error=%v", result, err)
	}
	job, found, err := fixture.sources.jobs.ClaimKind(ctx, "source", "source.reconcile", "dav-authority-lock-test")
	if err != nil || !found {
		t.Fatalf("claim real scheduled DAV lease: found=%t error=%v", found, err)
	}
	var payload ScheduledReconcile
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	target, err := fixture.sources.resolveDAVScheduledTarget(ctx, payload)
	if err != nil || target.GrantID != bindingID {
		t.Fatalf("resolve scheduled DAV target: grant=%s error=%v", target.GrantID, err)
	}
	return job, target
}

func davAuthorityRootListing(step scanStep) []discoveredObject {
	return []discoveredObject{{ExternalID: "dav-authority-root", IdentityKind: "fileid", Path: step.Directory, Name: path.Base(step.Directory), IsCollection: true}}
}

func waitForDAVAuthorityFailureWriter(t *testing.T, ctx context.Context, pool *pgxpool.Pool, holderPID int32) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity AS activity
			WHERE $1=ANY(pg_blocking_pids(activity.pid))
			 AND activity.query LIKE '%FROM carlina.source_scans scan%'
		)`, holderPID).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("connector denial did not wait on the shared connector witness")
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}
