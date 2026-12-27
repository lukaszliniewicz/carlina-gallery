//go:build integration

package database

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// TestSchema66ImportsLegacyNextcloudAuthorityAgainstPostgreSQL exercises the
// actual 65 -> 66 transition, seeding legacy schema-16 authority before the new
// migration runs.
func TestSchema66ImportsLegacyNextcloudAuthorityAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	resetSchema66Fixture(t, ctx, pool)
	for ordinal, origin := range []string{"https://cloud.example.test", "https://photos.example.test"} {
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin, ordinal) VALUES($1,$2)`, origin, ordinal+1); err != nil {
			t.Fatalf("insert legacy origin %q: %v", origin, err)
		}
	}
	var legacyRevisionID string
	var legacyGeneration int64
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES('https://photos.example.test') RETURNING revision_id::text,generation`).Scan(&legacyRevisionID, &legacyGeneration); err != nil {
		t.Fatalf("insert selected legacy revision: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin='https://photos.example.test' WHERE singleton`, legacyRevisionID, legacyGeneration); err != nil {
		t.Fatalf("select legacy runtime: %v", err)
	}
	if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
		t.Fatalf("apply schema 66: %v", err)
	}
	var definitions, revisions, validations, active, staged int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM carlina.nextcloud_origin_definitions),
		       (SELECT count(*) FROM carlina.nextcloud_origin_revisions),
		       (SELECT count(*) FROM carlina.nextcloud_origin_validation_facts),
		       (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads WHERE state='active'),
		       (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads WHERE state='staged')`).Scan(&definitions, &revisions, &validations, &active, &staged); err != nil {
		t.Fatal(err)
	}
	if definitions != 2 || revisions != 2 || validations != 0 || active != 1 || staged != 1 {
		t.Fatalf("import facts = definitions=%d revisions=%d validation=%d active=%d staged=%d", definitions, revisions, validations, active, staged)
	}
	var importedRevisionID, policy, validationState, authorityGeneration string
	if err := pool.QueryRow(ctx, `
		SELECT revision.origin_revision_id::text, definition.network_policy, lifecycle.validation_state,
		       authority.authority_generation::text
		FROM carlina.nextcloud_origin_definitions definition
		JOIN carlina.nextcloud_origin_revisions revision ON revision.origin_id=definition.origin_id
		JOIN carlina.nextcloud_origin_lifecycle_heads head ON head.origin_id=definition.origin_id
		JOIN carlina.nextcloud_origin_lifecycle_revisions lifecycle ON lifecycle.lifecycle_revision_id=head.lifecycle_revision_id
		JOIN carlina.nextcloud_origin_authority_head authority ON authority.singleton
		WHERE definition.canonical_origin='https://photos.example.test'`).Scan(&importedRevisionID, &policy, &validationState, &authorityGeneration); err != nil {
		t.Fatal(err)
	}
	if importedRevisionID != legacyRevisionID || policy != "public" || validationState != "unvalidated_bootstrap" || authorityGeneration != "1" {
		t.Fatalf("selected import = revision=%s policy=%s validation=%s generation=%s", importedRevisionID, policy, validationState, authorityGeneration)
	}
	snapshot, err := nextcloudorigin.ReadSnapshot(ctx, pool)
	if err != nil || snapshot.Generation != "1" || len(snapshot.Origins) != 2 || snapshot.Origins[1].CanonicalOrigin != "https://photos.example.test" || snapshot.Origins[1].State != nextcloudorigin.LifecycleActive || snapshot.Origins[1].ValidationState != nextcloudorigin.ValidationBootstrap {
		t.Fatalf("dormant authority snapshot = %#v, %v", snapshot, err)
	}
	if snapshot.AuthorityGeneration != 1 || snapshot.AuthorityGenerationID == "" || snapshot.Origins[1].LifecycleGeneration < 1 {
		t.Fatalf("dormant authority lost exact generation facts: %#v", snapshot)
	}
	for name, statement := range map[string]string{
		"definition update":     `UPDATE carlina.nextcloud_origin_definitions SET network_policy='private_lan'`,
		"revision delete":       `DELETE FROM carlina.nextcloud_origin_revisions`,
		"lifecycle head update": `UPDATE carlina.nextcloud_origin_lifecycle_heads SET state='retired'`,
		"authority head delete": `DELETE FROM carlina.nextcloud_origin_authority_head`,
	} {
		if _, err := pool.Exec(ctx, statement); err == nil {
			t.Fatalf("%s unexpectedly succeeded", name)
		}
	}

	// Keep schema-65 -> 66 import and immutability assertions on the exact
	// migration target. Repository acceptance below exercises the current
	// contract and therefore runs after all remaining migrations.
	if _, err := ApplyMigrationsWithPhases(ctx, pool, nil); err != nil {
		t.Fatalf("advance schema-66 import fixture to current schema: %v", err)
	}
	fence, err := nextcloudorigin.ResolvePinned(ctx, pool, legacyRevisionID)
	if err != nil || fence.OriginRevisionID != legacyRevisionID || fence.AuthorityGeneration != 1 ||
		fence.State != nextcloudorigin.LifecycleActive || fence.ValidationState != nextcloudorigin.ValidationBootstrap {
		t.Fatalf("ResolvePinned() = %#v, %v", fence, err)
	}
	publication, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if err := nextcloudorigin.Revalidate(ctx, publication, fence); err != nil {
		_ = publication.Rollback(ctx)
		t.Fatalf("Revalidate() = %v", err)
	}
	stale := fence
	stale.AuthorityGeneration++
	if err := nextcloudorigin.Revalidate(ctx, publication, stale); err == nil {
		_ = publication.Rollback(ctx)
		t.Fatal("Revalidate admitted a different authority generation")
	}
	if err := publication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := nextcloudorigin.ResolvePinned(ctx, pool, "not-a-uuid"); err != nextcloudorigin.ErrInvalid {
		t.Fatalf("ResolvePinned malformed pin error = %v", err)
	}
	var stagedRevisionID string
	if err := pool.QueryRow(ctx, `
		SELECT revision.origin_revision_id::text
		FROM carlina.nextcloud_origin_revisions AS revision
		JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=revision.origin_id
		WHERE definition.canonical_origin='https://cloud.example.test'`).Scan(&stagedRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := nextcloudorigin.ResolvePinned(ctx, pool, stagedRevisionID); err == nil {
		t.Fatal("ResolvePinned admitted staged authority")
	}
}

func TestSchema66ImportsEmptyAndSingletonLegacyAuthorityAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	t.Run("empty", func(t *testing.T) {
		resetSchema66Fixture(t, ctx, pool)
		if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
			t.Fatalf("apply schema 66 empty: %v", err)
		}
		snapshot, readErr := nextcloudorigin.ReadSnapshot(ctx, pool)
		if readErr != nil || snapshot.Generation != "1" || len(snapshot.Origins) != 0 {
			t.Fatalf("empty snapshot = %#v, %v", snapshot, readErr)
		}
	})
	t.Run("singleton", func(t *testing.T) {
		resetSchema66Fixture(t, ctx, pool)
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES('https://cloud.example.test',1)`); err != nil {
			t.Fatal(err)
		}
		var revisionID string
		var generation int64
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES('https://cloud.example.test') RETURNING revision_id::text,generation`).Scan(&revisionID, &generation); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin='https://cloud.example.test' WHERE singleton`, revisionID, generation); err != nil {
			t.Fatal(err)
		}
		if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
			t.Fatalf("apply schema 66 singleton: %v", err)
		}
		snapshot, readErr := nextcloudorigin.ReadSnapshot(ctx, pool)
		if readErr != nil || len(snapshot.Origins) != 1 || snapshot.Origins[0].RevisionID != revisionID || snapshot.Origins[0].State != nextcloudorigin.LifecycleActive || snapshot.Origins[0].ValidationState != nextcloudorigin.ValidationBootstrap {
			t.Fatalf("singleton snapshot = %#v, %v", snapshot, readErr)
		}
	})
}

func TestSchema66FenceRevalidationLocksCurrentAuthorityHeadAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	resetSchema66Fixture(t, ctx, pool)
	const origin = "https://photos.example.test"
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES($1,1)`, origin); err != nil {
		t.Fatal(err)
	}
	var legacyRevisionID string
	var legacyGeneration int64
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES($1) RETURNING revision_id::text,generation`, origin).Scan(&legacyRevisionID, &legacyGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET nextcloud_authority_initialized=true,
		    nextcloud_runtime_revision_id=$1::uuid,
		    nextcloud_runtime_generation=$2,
		    nextcloud_runtime_origin=$3
		WHERE singleton`, legacyRevisionID, legacyGeneration, origin); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyMigrationsWithPhases(ctx, pool, nil); err != nil {
		t.Fatalf("advance legacy fence fixture to current schema: %v", err)
	}
	admin, err := insertSchema68Actor(ctx, pool, "schema66-fence-admin", "admin", "c")
	if err != nil {
		t.Fatalf("insert pause administrator: %v", err)
	}
	actor := nextcloudorigin.Actor{UserID: admin.userID, SessionID: admin.sessionID, RequestID: "schema66-fence-status"}
	repository := nextcloudorigin.NewRepository(pool)
	before, err := repository.AdministratorStatus(ctx, actor)
	if err != nil || len(before.Origins) != 1 || before.Origins[0].OriginRevisionID != legacyRevisionID ||
		before.Origins[0].State != nextcloudorigin.LifecycleActive || before.Origins[0].ValidationState != nextcloudorigin.ValidationBootstrap {
		t.Fatalf("prepublication administrator status = %+v, %v", before, err)
	}
	fence, err := nextcloudorigin.ResolvePinned(ctx, pool, legacyRevisionID)
	if err != nil || fence.OriginRevisionID != legacyRevisionID || fence.AuthorityGeneration != before.Authority.Generation ||
		fence.AuthorityGenerationID != before.Authority.GenerationID || fence.AuthorityDigest != before.Authority.Digest ||
		fence.LifecycleGeneration != before.Origins[0].LifecycleGeneration || fence.State != before.Origins[0].State ||
		fence.ValidationState != before.Origins[0].ValidationState {
		t.Fatalf("prepublication fence = %#v, status = %+v, error = %v", fence, before, err)
	}

	writerPool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 1, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("open single-connection pause writer: %v", err)
	}
	writerPoolClosed := false
	closeWriterPool := func() {
		if !writerPoolClosed {
			writerPool.Close()
			writerPoolClosed = true
		}
	}
	defer closeWriterPool()
	writerConn, err := writerPool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire pause writer backend: %v", err)
	}
	var writerPID int32
	pidErr := writerConn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&writerPID)
	writerConn.Release()
	if pidErr != nil {
		t.Fatalf("read pause writer backend pid: %v", pidErr)
	}

	publication, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	publicationOpen := true
	defer func() {
		if publicationOpen {
			_ = publication.Rollback(context.Background())
		}
	}()
	var publicationPID int32
	if err := publication.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&publicationPID); err != nil {
		t.Fatal(err)
	}
	if err := nextcloudorigin.Revalidate(ctx, publication, fence); err != nil {
		t.Fatalf("Revalidate() = %v", err)
	}

	writerContext, cancelWriter := context.WithCancel(ctx)
	type pauseResult struct {
		status nextcloudorigin.AdministratorStatus
		err    error
	}
	writerDone := make(chan pauseResult, 1)
	writerStarted := false
	writerFinished := false
	defer func() {
		if publicationOpen {
			_ = publication.Rollback(context.Background())
			publicationOpen = false
		}
		if writerStarted && !writerFinished {
			select {
			case <-writerDone:
				writerFinished = true
			case <-time.After(5 * time.Second):
				cancelWriter()
				closeWriterPool()
				select {
				case <-writerDone:
					writerFinished = true
				case <-time.After(5 * time.Second):
					t.Errorf("pause writer did not stop after cancellation and pool cleanup")
				}
			}
		}
		cancelWriter()
	}()
	writerRepository := nextcloudorigin.NewRepository(writerPool)
	actor.RequestID = "schema66-fence-pause"
	writerStarted = true
	go func() {
		status, pauseErr := writerRepository.Pause(writerContext, actor, before.Authority, nextcloudorigin.LifecycleInput{
			OriginRevisionID:            legacyRevisionID,
			ExpectedLifecycleGeneration: before.Origins[0].LifecycleGeneration,
			ExpectedLifecycleState:      before.Origins[0].State,
		})
		writerDone <- pauseResult{status: status, err: pauseErr}
	}()
	if !waitForBackendBlock(ctx, pool, publicationPID, writerPID) {
		t.Fatal("administrator pause did not block on publication fence at the recorded writer backend")
	}
	if err := publication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	publicationOpen = false
	var paused pauseResult
	select {
	case paused = <-writerDone:
		writerFinished = true
	case <-time.After(5 * time.Second):
		t.Fatal("administrator pause remained blocked after publication rollback")
	}
	cancelWriter()
	if paused.err != nil {
		t.Fatalf("administrator pause after publication rollback: %v", paused.err)
	}
	if paused.status.Authority.Generation <= fence.AuthorityGeneration ||
		paused.status.Authority.GenerationID == fence.AuthorityGenerationID || paused.status.Authority.Digest == fence.AuthorityDigest {
		t.Fatalf("administrator pause did not advance the exact fence authority: before=%+v after=%+v", fence, paused.status.Authority)
	}
	if len(paused.status.Origins) != 1 || paused.status.Origins[0].OriginRevisionID != legacyRevisionID ||
		paused.status.Origins[0].State != nextcloudorigin.LifecyclePaused ||
		paused.status.Origins[0].LifecycleGeneration <= fence.LifecycleGeneration ||
		paused.status.Origins[0].ValidationState != fence.ValidationState {
		t.Fatalf("administrator pause status does not match target lifecycle: %+v", paused.status)
	}
	snapshot, err := nextcloudorigin.ReadSnapshot(ctx, pool)
	if err != nil || snapshot.AuthorityGeneration != paused.status.Authority.Generation ||
		snapshot.AuthorityGenerationID != paused.status.Authority.GenerationID || snapshot.Digest != paused.status.Authority.Digest ||
		len(snapshot.Origins) != 1 || snapshot.Origins[0].RevisionID != legacyRevisionID ||
		snapshot.Origins[0].State != paused.status.Origins[0].State ||
		snapshot.Origins[0].LifecycleGeneration != paused.status.Origins[0].LifecycleGeneration ||
		snapshot.Origins[0].ValidationState != paused.status.Origins[0].ValidationState ||
		snapshot.Origins[0].LifecycleRevisionID == fence.LifecycleRevisionID {
		t.Fatalf("post-pause authority snapshot = %+v, %v; pause status = %+v", snapshot, err, paused.status)
	}

	stalePublication, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatal(err)
	}
	if err := nextcloudorigin.Revalidate(ctx, stalePublication, fence); err == nil {
		_ = stalePublication.Rollback(context.Background())
		t.Fatal("pre-existing fence remained valid after authority-head successor")
	}
	if err := stalePublication.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := nextcloudorigin.ResolvePinned(ctx, pool, legacyRevisionID); !errors.Is(err, nextcloudorigin.ErrUnavailable) {
		t.Fatalf("ResolvePinned paused target = %v, want ErrUnavailable", err)
	}
}

func TestSchema66RejectsLegacyNoncanonicalOriginsAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	for _, origin := range []string{"https://cloud.example.test:443", "https://[2001:db8::1]:443", "https://[2001:db8::1]:99999", "https://[2001:0db8::1]", "https://[2001:::1]"} {
		t.Run(origin, func(t *testing.T) {
			resetSchema66Fixture(t, ctx, pool)
			if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES($1,1)`, origin); err != nil {
				t.Fatalf("insert legacy origin: %v", err)
			}
			if err := applyMigrationsThrough(ctx, pool, 66); err == nil {
				t.Fatalf("schema 66 accepted noncanonical legacy origin %q", origin)
			}
		})
	}
	t.Run("canonical ipv6 nondefault port imports", func(t *testing.T) {
		resetSchema66Fixture(t, ctx, pool)
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES('https://[2001:db8::1]:8443',1)`); err != nil {
			t.Fatal(err)
		}
		if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
			t.Fatalf("schema 66 rejected canonical IPv6 nondefault port: %v", err)
		}
	})
}

func TestSchema66FutureLifecycleShapesAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	resetSchema66Fixture(t, ctx, pool)
	if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
		t.Fatal(err)
	}

	var publicOriginID, publicDigest, publicRevisionID, publicLifecycleID string
	var publicLifecycleGeneration int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest)
		VALUES('https://cloud.example.test','public',carlina.nextcloud_origin_definition_digest_v1('https://cloud.example.test','public'))
		RETURNING origin_id::text,definition_digest`).Scan(&publicOriginID, &publicDigest); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_revisions(origin_id,definition_digest,provenance) VALUES($1::uuid,$2,'administrator') RETURNING origin_revision_id::text`, publicOriginID, publicDigest).Scan(&publicRevisionID); err != nil {
		t.Fatalf("admin first-origin revision: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,provenance)
		VALUES($1::uuid,$2::uuid,'staged','unvalidated','administrator')
		RETURNING lifecycle_revision_id::text,lifecycle_generation`, publicRevisionID, publicOriginID).Scan(&publicLifecycleID, &publicLifecycleGeneration); err != nil {
		t.Fatalf("admin first-origin lifecycle: %v", err)
	}
	for name, statement := range map[string]string{
		"definition digest mismatch": `INSERT INTO carlina.nextcloud_origin_revisions(origin_id,definition_digest,provenance) VALUES('` + publicOriginID + `',repeat('0',64),'administrator')`,
		"revision self predecessor":  `INSERT INTO carlina.nextcloud_origin_revisions(origin_revision_id,origin_id,definition_digest,predecessor_origin_revision_id,provenance) VALUES('00000000-0000-4000-8000-000000000066','` + publicOriginID + `','` + publicDigest + `','00000000-0000-4000-8000-000000000066','administrator')`,
		"validated without fact":     `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,predecessor_lifecycle_revision_id,provenance) VALUES('` + publicRevisionID + `','` + publicOriginID + `','active','validated','` + publicLifecycleID + `','administrator')`,
	} {
		if _, err := pool.Exec(ctx, statement); err == nil {
			t.Fatalf("%s unexpectedly succeeded", name)
		}
	}

	var privateOriginID, privateDigest, privateRevisionID, privateLifecycleID string
	var privateLifecycleGeneration int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest)
		VALUES('https://cloud.example.test','private_lan',carlina.nextcloud_origin_definition_digest_v1('https://cloud.example.test','private_lan'))
		RETURNING origin_id::text,definition_digest`).Scan(&privateOriginID, &privateDigest); err != nil {
		t.Fatalf("policy successor definition: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_revisions(origin_id,definition_digest,predecessor_origin_revision_id,provenance)
		VALUES($1::uuid,$2,$3::uuid,'administrator') RETURNING origin_revision_id::text`, privateOriginID, privateDigest, publicRevisionID).Scan(&privateRevisionID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,predecessor_lifecycle_revision_id,provenance)
		VALUES($1::uuid,$2::uuid,'staged','unvalidated',$3::uuid,'administrator') RETURNING lifecycle_revision_id::text,lifecycle_generation`, privateRevisionID, privateOriginID, publicLifecycleID).Scan(&privateLifecycleID, &privateLifecycleGeneration); err != nil {
		t.Fatal(err)
	}
	var failedFactID int64
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_validation_facts(origin_revision_id,validation_kind,validation_state) VALUES($1::uuid,'login_flow_ocs_dav','failed') RETURNING validation_id`, privateRevisionID).Scan(&failedFactID); err != nil {
		t.Fatal(err)
	}
	for name, statement := range map[string]string{
		"validated from failed fact":              `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,predecessor_lifecycle_revision_id,provenance) VALUES('` + privateRevisionID + `','` + privateOriginID + `','active','validated',` + strconv.FormatInt(failedFactID, 10) + `,'failed','` + privateLifecycleID + `','administrator')`,
		"failed lifecycle wrong exact fact state": `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,predecessor_lifecycle_revision_id,provenance) VALUES('` + privateRevisionID + `','` + privateOriginID + `','paused','validation_failed',` + strconv.FormatInt(failedFactID, 10) + `,'succeeded','` + privateLifecycleID + `','administrator')`,
	} {
		if _, err := pool.Exec(ctx, statement); err == nil {
			t.Fatalf("%s unexpectedly succeeded", name)
		}
	}
	var failedLifecycleID string
	var failedLifecycleGeneration int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,predecessor_lifecycle_revision_id,provenance)
		VALUES($1::uuid,$2::uuid,'paused','validation_failed',$3,'failed',$4::uuid,'administrator')
		RETURNING lifecycle_revision_id::text,lifecycle_generation`, privateRevisionID, privateOriginID, failedFactID, privateLifecycleID).Scan(&failedLifecycleID, &failedLifecycleGeneration); err != nil {
		t.Fatalf("failed lifecycle with exact fact: %v", err)
	}
	var succeededFactID int64
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_validation_facts(origin_revision_id,validation_kind,validation_state,proof_digest) VALUES($1::uuid,'login_flow_ocs_dav','succeeded',repeat('b',64)) RETURNING validation_id`, privateRevisionID).Scan(&succeededFactID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,predecessor_lifecycle_revision_id,provenance)
		VALUES($1::uuid,$2::uuid,'active','validated',$3,'succeeded',$4::uuid,'administrator')`, privateRevisionID, privateOriginID, succeededFactID, failedLifecycleID); err != nil {
		t.Fatalf("validated lifecycle with exact successful fact: %v", err)
	}

	var generation int64
	var generationID, authorityDigest string
	line := "https://cloud.example.test\n" + failedLifecycleID + "\npaused"
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance)
		VALUES(1,carlina.nextcloud_origin_authority_digest_v1($1),'administrator')
		RETURNING authority_generation,authority_generation_id::text,authority_digest`, line).Scan(&generation, &generationID, &authorityDigest); err != nil {
		t.Fatal(err)
	}
	unsafeAuthorityMutation(t, ctx, pool, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_heads(canonical_origin,origin_id,lifecycle_revision_id,lifecycle_generation,state)
		VALUES('https://cloud.example.test',$1::uuid,$2::uuid,$3,'paused')`, privateOriginID, failedLifecycleID, failedLifecycleGeneration)
	unsafeAuthorityMutation(t, ctx, pool, `
		INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state)
		VALUES($1,$2::uuid,'https://cloud.example.test',$3::uuid,$4,'paused')`, generation, privateOriginID, failedLifecycleID, failedLifecycleGeneration)
	unsafeAuthorityMutation(t, ctx, pool, `UPDATE carlina.nextcloud_origin_authority_head SET authority_generation=$1,authority_generation_id=$2::uuid,authority_digest=$3 WHERE singleton`, generation, generationID, authorityDigest)
	snapshot, err := nextcloudorigin.ReadSnapshot(ctx, pool)
	if err != nil || len(snapshot.Origins) != 1 || snapshot.Origins[0].State != nextcloudorigin.LifecyclePaused || snapshot.Origins[0].ValidationState != nextcloudorigin.ValidationFailed {
		t.Fatalf("failed paused snapshot = %#v, %v", snapshot, err)
	}

	var successorGeneration int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance)
		VALUES($1,repeat('a',64),'administrator') RETURNING authority_generation`, generation).Scan(&successorGeneration); err != nil {
		t.Fatal(err)
	}
	unsafeAuthorityMutation(t, ctx, pool, `
		INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state)
		VALUES($1,$2::uuid,'https://cloud.example.test',$3::uuid,$4,'staged')`, successorGeneration, publicOriginID, publicLifecycleID, publicLifecycleGeneration)
	if err := unsafeAuthorityMutationError(ctx, pool, `
		INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state)
		VALUES($1,$2::uuid,'https://cloud.example.test',$3::uuid,$4,'paused')`, successorGeneration, privateOriginID, failedLifecycleID, failedLifecycleGeneration); err == nil {
		t.Fatal("same canonical origin policy successors coexisted in one authority generation")
	}
}

func TestSchema66RejectsOverlongDNSNamesAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tooLongLabel := "https://" + strings.Repeat("a", 64) + ".example.test"
	tooLongHost := "https://" + strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 63) + ".test"
	for _, origin := range []string{tooLongLabel, tooLongHost} {
		t.Run("legacy "+origin[:24], func(t *testing.T) {
			resetSchema66Fixture(t, ctx, pool)
			if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES($1,1)`, origin); err != nil {
				t.Fatal(err)
			}
			if err := applyMigrationsThrough(ctx, pool, 66); err == nil {
				t.Fatalf("schema 66 accepted overlong legacy host")
			}
		})
		t.Run("definition "+origin[:24], func(t *testing.T) {
			resetSchema66Fixture(t, ctx, pool)
			if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest) VALUES($1,'public',carlina.nextcloud_origin_definition_digest_v1($1,'public'))`, origin); err == nil {
				t.Fatalf("definition constraint accepted overlong host")
			}
		})
	}
}

func TestSchema66SameCanonicalPolicySuccessorReplacesLogicalHeadAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	resetSchema66Fixture(t, ctx, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES('https://cloud.example.test',1)`); err != nil {
		t.Fatal(err)
	}
	var legacyRevisionID string
	var legacyGeneration int64
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES('https://cloud.example.test') RETURNING revision_id::text,generation`).Scan(&legacyRevisionID, &legacyGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin='https://cloud.example.test' WHERE singleton`, legacyRevisionID, legacyGeneration); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
		t.Fatal(err)
	}
	var publicOriginID, publicLifecycleID string
	if err := pool.QueryRow(ctx, `
		SELECT definition.origin_id::text,lifecycle.lifecycle_revision_id::text
		FROM carlina.nextcloud_origin_definitions definition
		JOIN carlina.nextcloud_origin_revisions revision ON revision.origin_id=definition.origin_id
		JOIN carlina.nextcloud_origin_lifecycle_heads head ON head.origin_id=definition.origin_id
		JOIN carlina.nextcloud_origin_lifecycle_revisions lifecycle ON lifecycle.lifecycle_revision_id=head.lifecycle_revision_id
		WHERE definition.canonical_origin='https://cloud.example.test'`).Scan(&publicOriginID, &publicLifecycleID); err != nil {
		t.Fatal(err)
	}
	var privateOriginID, privateDigest, privateRevisionID, privateLifecycleID string
	var privateLifecycleGeneration int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest)
		VALUES('https://cloud.example.test','private_lan',carlina.nextcloud_origin_definition_digest_v1('https://cloud.example.test','private_lan'))
		RETURNING origin_id::text,definition_digest`).Scan(&privateOriginID, &privateDigest); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_revisions(origin_id,definition_digest,predecessor_origin_revision_id,provenance)
		VALUES($1::uuid,$2,$3::uuid,'administrator') RETURNING origin_revision_id::text`, privateOriginID, privateDigest, legacyRevisionID).Scan(&privateRevisionID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,predecessor_lifecycle_revision_id,provenance)
		VALUES($1::uuid,$2::uuid,'staged','unvalidated',$3::uuid,'administrator')
		RETURNING lifecycle_revision_id::text,lifecycle_generation`, privateRevisionID, privateOriginID, publicLifecycleID).Scan(&privateLifecycleID, &privateLifecycleGeneration); err != nil {
		t.Fatal(err)
	}
	unsafeAuthorityMutation(t, ctx, pool, `
		UPDATE carlina.nextcloud_origin_lifecycle_heads
		SET origin_id=$1::uuid,lifecycle_revision_id=$2::uuid,lifecycle_generation=$3,state='staged'
		WHERE canonical_origin='https://cloud.example.test'`, privateOriginID, privateLifecycleID, privateLifecycleGeneration)
	var successorGeneration int64
	var successorGenerationID, successorDigest string
	line := "https://cloud.example.test\n" + privateLifecycleID + "\nstaged"
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance)
		VALUES(1,carlina.nextcloud_origin_authority_digest_v1($1),'administrator')
		RETURNING authority_generation,authority_generation_id::text,authority_digest`, line).Scan(&successorGeneration, &successorGenerationID, &successorDigest); err != nil {
		t.Fatal(err)
	}
	unsafeAuthorityMutation(t, ctx, pool, `
		INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state)
		VALUES($1,$2::uuid,'https://cloud.example.test',$3::uuid,$4,'staged')`, successorGeneration, privateOriginID, privateLifecycleID, privateLifecycleGeneration)
	unsafeAuthorityMutation(t, ctx, pool, `
		UPDATE carlina.nextcloud_origin_authority_head SET authority_generation=$1,authority_generation_id=$2::uuid,authority_digest=$3 WHERE singleton`, successorGeneration, successorGenerationID, successorDigest)
	snapshot, err := nextcloudorigin.ReadSnapshot(ctx, pool)
	if err != nil || snapshot.Generation != strconv.FormatInt(successorGeneration, 10) || len(snapshot.Origins) != 1 || snapshot.Origins[0].ID != privateOriginID || snapshot.Origins[0].NetworkPolicy != nextcloudorigin.NetworkPrivateLAN || snapshot.Origins[0].LifecycleRevisionID != privateLifecycleID {
		t.Fatalf("successor snapshot = %#v, %v", snapshot, err)
	}
	var oldDefinition, oldRevision, oldLifecycle, oldMembership int
	if err := pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM carlina.nextcloud_origin_definitions WHERE origin_id=$1::uuid),
		       (SELECT count(*) FROM carlina.nextcloud_origin_revisions WHERE origin_revision_id=$2::uuid),
		       (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=$3::uuid),
		       (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships WHERE authority_generation=1 AND origin_id=$1::uuid)`, publicOriginID, legacyRevisionID, publicLifecycleID).Scan(&oldDefinition, &oldRevision, &oldLifecycle, &oldMembership); err != nil {
		t.Fatal(err)
	}
	if oldDefinition != 1 || oldRevision != 1 || oldLifecycle != 1 || oldMembership != 1 {
		t.Fatalf("old authority history lost: %d/%d/%d/%d", oldDefinition, oldRevision, oldLifecycle, oldMembership)
	}
	for name, statement := range map[string]string{
		"old definition": `UPDATE carlina.nextcloud_origin_definitions SET network_policy='private_lan' WHERE origin_id='` + publicOriginID + `'`,
		"old revision":   `DELETE FROM carlina.nextcloud_origin_revisions WHERE origin_revision_id='` + legacyRevisionID + `'`,
		"old membership": `DELETE FROM carlina.nextcloud_origin_authority_memberships WHERE authority_generation=1 AND origin_id='` + publicOriginID + `'`,
	} {
		if _, err := pool.Exec(ctx, statement); err == nil {
			t.Fatalf("%s unexpectedly mutated", name)
		}
	}
}

func unsafeAuthorityMutation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, arguments ...any) {
	t.Helper()
	if err := unsafeAuthorityMutationError(ctx, pool, statement, arguments...); err != nil {
		t.Fatalf("unsafe test authority setup: %v", err)
	}
}

func unsafeAuthorityMutationError(ctx context.Context, pool *pgxpool.Pool, statement string, arguments ...any) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, statement, arguments...); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func waitForBackendBlock(ctx context.Context, pool *pgxpool.Pool, holderPID, waitingPID int32) bool {
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT $1::integer = ANY(pg_blocking_pids($2::integer))`, holderPID, waitingPID).Scan(&blocked); err != nil {
			return false
		}
		if blocked {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return false
		case <-ticker.C:
		}
	}
}

func resetSchema66Fixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(ctx, `DROP SCHEMA IF EXISTS carlina CASCADE`); err != nil {
		t.Fatalf("drop disposable Carlina schema: %v", err)
	}
	if err := applyMigrationsThrough(ctx, pool, 65); err != nil {
		t.Fatalf("apply through schema 65: %v", err)
	}
}
