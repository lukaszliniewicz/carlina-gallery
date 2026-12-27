//go:build integration

package testsupport_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestEnsureNextcloudOriginPinAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	firstOrigin := "https://fixture-" + suffix + ".example.test"
	secondOrigin := "https://other-fixture-" + suffix + ".example.test"

	firstRevision, err := ensureFixturePin(ctx, p, firstOrigin)
	if err != nil {
		t.Fatalf("ensure first fixture pin: %v", err)
	}
	reusedRevision, err := ensureFixturePin(ctx, p, firstOrigin)
	if err != nil {
		t.Fatalf("reuse first fixture pin: %v", err)
	}
	if reusedRevision != firstRevision {
		t.Fatalf("reused revision = %q, want %q", reusedRevision, firstRevision)
	}
	if _, err := nextcloudorigin.ResolvePinned(ctx, p, firstRevision); err == nil {
		t.Fatal("EnsureNextcloudOriginPin unexpectedly created an admitted active authority")
	}

	secondRevision, err := ensureFixturePin(ctx, p, secondOrigin)
	if err != nil {
		t.Fatalf("ensure second fixture pin: %v", err)
	}
	if secondRevision == firstRevision {
		t.Fatal("different canonical origins unexpectedly share a revision")
	}

	var witnessRevision, witnessOriginID, witnessDigest, witnessCanonical, policy, revisionDigest string
	if err := p.QueryRow(ctx, `
		SELECT witness.origin_revision_id::text, witness.origin_id::text,
		       witness.definition_digest, witness.canonical_origin,
		       definition.network_policy, revision.definition_digest
		FROM carlina.nextcloud_origin_pin_witnesses AS witness
		JOIN carlina.nextcloud_origin_definitions AS definition
		  ON definition.origin_id = witness.origin_id
		 AND definition.canonical_origin = witness.canonical_origin
		JOIN carlina.nextcloud_origin_revisions AS revision
		  ON revision.origin_revision_id = witness.origin_revision_id
		 AND revision.origin_id = witness.origin_id
		 AND revision.definition_digest = witness.definition_digest
		WHERE witness.origin_revision_id = $1::uuid`, firstRevision).Scan(
		&witnessRevision, &witnessOriginID, &witnessDigest, &witnessCanonical, &policy, &revisionDigest); err != nil {
		t.Fatalf("read exact first witness: %v", err)
	}
	if witnessRevision != firstRevision || witnessCanonical != firstOrigin || policy != "public" || witnessDigest != revisionDigest || witnessOriginID == "" {
		t.Fatalf("first witness = revision=%q origin=%q digest=%q canonical=%q policy=%q revision_digest=%q", witnessRevision, witnessOriginID, witnessDigest, witnessCanonical, policy, revisionDigest)
	}
}

func TestNextcloudOriginFixturePrivilegeRestoresBeforeDirectDMLAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	firstOrigin := "https://privilege-pin-" + suffix + ".example.test"
	secondOrigin := "https://privilege-active-" + suffix + ".example.test"
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err = testsupport.EnsureNextcloudOriginPin(ctx, tx, firstOrigin); err != nil {
		t.Fatalf("create pin fixture: %v", err)
	}
	assertFixtureOriginPrivilege(t, ctx, tx, "after creating pin")
	if _, err = testsupport.EnsureNextcloudOriginPin(ctx, tx, firstOrigin); err != nil {
		t.Fatalf("reuse pin fixture: %v", err)
	}
	assertFixtureOriginPrivilege(t, ctx, tx, "after reusing pin")
	if _, err = testsupport.EnsureNextcloudOriginActive(ctx, tx, secondOrigin); err != nil {
		t.Fatalf("create active fixture: %v", err)
	}
	assertFixtureOriginPrivilege(t, ctx, tx, "after creating active fixture")
	if _, err = testsupport.EnsureNextcloudOriginActive(ctx, tx, secondOrigin); err != nil {
		t.Fatalf("reuse active fixture: %v", err)
	}
	assertFixtureOriginPrivilege(t, ctx, tx, "after reusing active fixture")

	if _, err = tx.Exec(ctx, `SAVEPOINT direct_dml`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest) VALUES($1,'public',carlina.nextcloud_origin_definition_digest_v1($1,'public'))`, "https://forbidden-"+suffix+".example.test"); err != nil {
		t.Fatalf("ordinary direct definition insert failed before deferred proof: %v", err)
	}
	if _, err = tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err == nil {
		t.Fatal("ordinary direct definition DML unexpectedly succeeded")
	}
	if _, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT direct_dml`); err != nil {
		t.Fatal(err)
	}
	assertFixtureOriginPrivilege(t, ctx, tx, "after rejected direct DML")
}

func assertFixtureOriginPrivilege(t *testing.T, ctx context.Context, tx pgx.Tx, label string) {
	t.Helper()
	var role string
	if err := tx.QueryRow(ctx, `SELECT current_setting('session_replication_role')`).Scan(&role); err != nil {
		t.Fatalf("%s role: %v", label, err)
	}
	if role != "origin" {
		t.Fatalf("%s session_replication_role = %q, want origin", label, role)
	}
}

func TestEnsureNextcloudOriginPinSerializesConcurrentFixturesAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	origin := "https://concurrent-fixture-" + fmt.Sprintf("%d", time.Now().UnixNano()) + ".example.test"
	results := make(chan string, 2)
	errors := make(chan error, 2)
	for range 2 {
		go func() {
			revision, ensureErr := ensureFixturePin(ctx, p, origin)
			if ensureErr != nil {
				errors <- ensureErr
				return
			}
			results <- revision
		}()
	}
	var revisions [2]string
	for i := range revisions {
		select {
		case err := <-errors:
			t.Fatalf("concurrent ensure: %v", err)
		case revisions[i] = <-results:
		}
	}
	if revisions[0] == "" || revisions[0] != revisions[1] {
		t.Fatalf("concurrent revisions = %#v, want two equal non-empty IDs", revisions)
	}
}

func TestEnsureNextcloudOriginActiveAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	origin := "https://active-fixture-" + fmt.Sprintf("%d", time.Now().UnixNano()) + ".example.test"
	firstRevision, firstGeneration, err := ensureFixtureActive(ctx, p, origin)
	if err != nil {
		t.Fatalf("ensure active fixture: %v", err)
	}
	fence, err := nextcloudorigin.ResolvePinned(ctx, p, firstRevision)
	if err != nil {
		t.Fatalf("ResolvePinned(active fixture) = %v", err)
	}
	if fence.OriginRevisionID != firstRevision || fence.CanonicalOrigin != origin ||
		fence.State != nextcloudorigin.LifecycleActive || fence.ValidationState != nextcloudorigin.ValidationValidated {
		t.Fatalf("active fixture fence = %#v", fence)
	}

	snapshot, err := nextcloudorigin.ReadSnapshot(ctx, p)
	if err != nil {
		t.Fatalf("ReadSnapshot(active fixture) = %v", err)
	}
	var snapshotOrigin *nextcloudorigin.Origin
	for i := range snapshot.Origins {
		if snapshot.Origins[i].CanonicalOrigin == origin {
			snapshotOrigin = &snapshot.Origins[i]
			break
		}
	}
	if snapshot.AuthorityGeneration != firstGeneration || snapshotOrigin == nil ||
		snapshotOrigin.RevisionID != firstRevision || snapshotOrigin.ValidationState != nextcloudorigin.ValidationValidated {
		t.Fatalf("active fixture snapshot = %#v", snapshot)
	}
	var stagedCount, validationCount, activeCount int
	if err := p.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions WHERE origin_revision_id=$1::uuid AND state='staged' AND validation_state='unvalidated'),
			(SELECT count(*) FROM carlina.nextcloud_origin_validation_facts WHERE origin_revision_id=$1::uuid AND validation_kind='login_flow_ocs_dav' AND validation_state='succeeded' AND proof_digest ~ '^[0-9a-f]{64}$'),
			(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions WHERE origin_revision_id=$1::uuid AND state='active' AND validation_state='validated')`, firstRevision).Scan(&stagedCount, &validationCount, &activeCount); err != nil {
		t.Fatal(err)
	}
	if stagedCount != 1 || validationCount != 1 || activeCount != 1 {
		t.Fatalf("active fixture facts = staged=%d validation=%d active=%d", stagedCount, validationCount, activeCount)
	}

	reusedRevision, reusedGeneration, err := ensureFixtureActive(ctx, p, origin)
	if err != nil {
		t.Fatalf("reuse active fixture: %v", err)
	}
	if reusedRevision != firstRevision || reusedGeneration != firstGeneration {
		t.Fatalf("reused active fixture = revision=%q generation=%d, want revision=%q generation=%d", reusedRevision, reusedGeneration, firstRevision, firstGeneration)
	}
}

func TestEnsureNextcloudOriginActivePreservesExistingHeadsAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	firstOrigin := "https://preserved-first-" + suffix + ".example.test"
	secondOrigin := "https://preserved-second-" + suffix + ".example.test"
	firstRevision, _, err := ensureFixtureActive(ctx, p, firstOrigin)
	if err != nil {
		t.Fatalf("ensure first active fixture: %v", err)
	}
	secondRevision, _, err := ensureFixtureActive(ctx, p, secondOrigin)
	if err != nil {
		t.Fatalf("ensure second active fixture: %v", err)
	}
	for origin, revision := range map[string]string{firstOrigin: firstRevision, secondOrigin: secondRevision} {
		fence, resolveErr := nextcloudorigin.ResolvePinned(ctx, p, revision)
		if resolveErr != nil || fence.CanonicalOrigin != origin || fence.ValidationState != nextcloudorigin.ValidationValidated {
			t.Fatalf("ResolvePinned(%q) = %#v, %v", origin, fence, resolveErr)
		}
	}
	var heads, memberships int
	if err := p.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads WHERE canonical_origin IN ($1,$2)),
		       (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships membership
		        JOIN carlina.nextcloud_origin_authority_head authority
		          ON authority.singleton AND authority.authority_generation=membership.authority_generation
		        WHERE membership.canonical_origin IN ($1,$2))`, firstOrigin, secondOrigin).Scan(&heads, &memberships); err != nil {
		t.Fatal(err)
	}
	if heads != 2 || memberships != 2 {
		t.Fatalf("preserved active fixture projection = lifecycle heads=%d memberships=%d", heads, memberships)
	}
}

func TestEnsureNextcloudOriginActiveSerializesConcurrentFixturesAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	p, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	origin := "https://concurrent-active-fixture-" + fmt.Sprintf("%d", time.Now().UnixNano()) + ".example.test"
	type result struct {
		revision   string
		generation int64
		err        error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			revision, generation, ensureErr := ensureFixtureActive(ctx, p, origin)
			results <- result{revision: revision, generation: generation, err: ensureErr}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("concurrent active fixture = %v / %v", first.err, second.err)
	}
	if first.revision == "" || first.revision != second.revision || first.generation != second.generation {
		t.Fatalf("concurrent active fixtures = %#v / %#v, want one reused projection", first, second)
	}
	if fence, err := nextcloudorigin.ResolvePinned(ctx, p, first.revision); err != nil || fence.ValidationState != nextcloudorigin.ValidationValidated {
		t.Fatalf("ResolvePinned(concurrent active fixture) = %#v, %v", fence, err)
	}
}

func ensureFixturePin(ctx context.Context, pool *pgxpool.Pool, origin string) (string, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return "", fmt.Errorf("begin fixture transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	revisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, origin)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit fixture transaction: %w", err)
	}
	return revisionID, nil
}

func ensureFixtureActive(ctx context.Context, pool *pgxpool.Pool, origin string) (string, int64, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return "", 0, fmt.Errorf("begin active fixture transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	revisionID, err := testsupport.EnsureNextcloudOriginActive(ctx, tx, origin)
	if err != nil {
		return "", 0, err
	}
	var authorityGeneration int64
	if err := tx.QueryRow(ctx, `SELECT authority_generation FROM carlina.nextcloud_origin_authority_head WHERE singleton`).Scan(&authorityGeneration); err != nil {
		return "", 0, fmt.Errorf("read active fixture authority generation: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", 0, fmt.Errorf("commit active fixture transaction: %w", err)
	}
	return revisionID, authorityGeneration, nil
}
