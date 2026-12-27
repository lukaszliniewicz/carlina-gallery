//go:build integration

package capturedate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestCaptureDateCorrectionsPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 8, MinConnections: 0, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	defer pool.Close()

	fixture := createCorrectionFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	setInput := Input{
		AssetID: fixture.assetID, RevisionID: fixture.revisionID, ExpectedGeneration: 0,
		Operation: OperationSet, CapturedLocal: "2026-08-20T12:34:56", OffsetMinutes: 120,
		IdempotencyKey: "set-owner-1",
	}
	setStatus, err := repository.Apply(ctx, fixture.owner, setInput)
	if err != nil {
		t.Fatalf("owner set: %v", err)
	}
	if setStatus.Generation != 1 || setStatus.Active == nil || setStatus.Active.Operation != OperationSet || setStatus.Active.CapturedAt == nil || !setStatus.Active.CapturedAt.Equal(time.Date(2026, 8, 20, 10, 34, 56, 0, time.UTC)) {
		t.Fatalf("set status = %+v", setStatus)
	}
	assertCorrectionAuditAndEpoch(t, ctx, pool, fixture.libraryID, fixture.assetID, 1, 1)
	assertImmutableFactUnchanged(t, ctx, pool, fixture)

	replayed, err := repository.Apply(ctx, fixture.owner, setInput)
	if err != nil || !replayed.Replayed || replayed.Generation != 1 {
		t.Fatalf("same replay = %+v, %v", replayed, err)
	}
	assertCorrectionAuditAndEpoch(t, ctx, pool, fixture.libraryID, fixture.assetID, 1, 1)
	mismatch := setInput
	mismatch.CapturedLocal = "2026-08-20T12:34:57"
	if _, err := repository.Apply(ctx, fixture.owner, mismatch); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("mismatched replay error = %v, want ErrReplayConflict", err)
	}

	staleRevision := setInput
	staleRevision.ExpectedGeneration = 1
	staleRevision.IdempotencyKey = "stale-revision"
	staleRevision.RevisionID = fixture.staleRevisionID
	if _, err := repository.Apply(ctx, fixture.owner, staleRevision); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale revision error = %v, want ErrRevision", err)
	}
	managerSet := setInput
	managerSet.ExpectedGeneration = 1
	managerSet.IdempotencyKey = "set-manager-1"
	managerSet.CapturedLocal = "2026-08-21T12:34:56"
	if _, err := repository.Apply(ctx, fixture.manager, managerSet); err != nil {
		t.Fatalf("manager set: %v", err)
	}
	staleGeneration := managerSet
	staleGeneration.ExpectedGeneration = 1
	staleGeneration.IdempotencyKey = "stale-generation"
	if _, err := repository.Apply(ctx, fixture.owner, staleGeneration); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale generation error = %v, want ErrGeneration", err)
	}

	clearInput := Input{
		AssetID: fixture.assetID, RevisionID: fixture.revisionID, ExpectedGeneration: 2,
		Operation: OperationClear, IdempotencyKey: "clear-manager-1",
	}
	clearStatus, err := repository.Apply(ctx, fixture.manager, clearInput)
	if err != nil || clearStatus.Generation != 3 || clearStatus.Active != nil {
		t.Fatalf("clear = %+v, %v", clearStatus, err)
	}
	var clearLocal, clearResolved, clearOffset any
	if err := pool.QueryRow(ctx, `
		SELECT captured_local, resolved_at, offset_minutes
		FROM carlina.capture_date_correction_revisions
		WHERE asset_id = $1::uuid AND generation = 3`, fixture.assetID).Scan(&clearLocal, &clearResolved, &clearOffset); err != nil {
		t.Fatalf("read clear row: %v", err)
	}
	if clearLocal != nil || clearResolved != nil || clearOffset != nil {
		t.Fatalf("clear row retained date fields: local=%v resolved=%v offset=%v", clearLocal, clearResolved, clearOffset)
	}

	restoreInput := Input{
		AssetID: fixture.assetID, RevisionID: fixture.revisionID, ExpectedGeneration: 3,
		Operation: OperationRestore, CorrectionRevisionID: setStatus.Active.CorrectionRevisionID,
		IdempotencyKey: "restore-owner-1",
	}
	restored, err := repository.Apply(ctx, fixture.owner, restoreInput)
	if err != nil || restored.Generation != 4 || restored.Active == nil || restored.Active.Operation != OperationRestore {
		t.Fatalf("restore = %+v, %v", restored, err)
	}
	var restoreSource string
	if err := pool.QueryRow(ctx, `
		SELECT restores_revision_id::text
		FROM carlina.capture_date_correction_revisions
		WHERE asset_id = $1::uuid AND generation = 4`, fixture.assetID).Scan(&restoreSource); err != nil {
		t.Fatalf("read restore row: %v", err)
	}
	if restoreSource != setStatus.Active.CorrectionRevisionID {
		t.Fatalf("restore source = %q, want %q", restoreSource, setStatus.Active.CorrectionRevisionID)
	}
	assertCorrectionAuditAndEpoch(t, ctx, pool, fixture.libraryID, fixture.assetID, 4, 4)
	assertImmutableCorrection(t, ctx, pool, fixture.assetID, setStatus.Active.CorrectionRevisionID)

	for _, denied := range []struct {
		name  string
		actor Actor
		err   error
	}{
		{name: "contributor", actor: fixture.contributor, err: ErrAccessDenied},
		{name: "revoked membership", actor: fixture.revoked, err: ErrNotFound},
		{name: "expired session", actor: fixture.expired, err: ErrNotFound},
		{name: "rotated csrf", actor: fixture.rotatedCSRF, err: ErrNotFound},
	} {
		t.Run(denied.name, func(t *testing.T) {
			if _, err := repository.Status(ctx, denied.actor, fixture.assetID); !errors.Is(err, denied.err) {
				t.Fatalf("status error = %v, want %v", err, denied.err)
			}
			input := Input{AssetID: fixture.assetID, RevisionID: fixture.revisionID, ExpectedGeneration: 4, Operation: OperationClear, IdempotencyKey: "denied-" + denied.name}
			if _, err := repository.Apply(ctx, denied.actor, input); !errors.Is(err, denied.err) {
				t.Fatalf("apply error = %v, want %v", err, denied.err)
			}
		})
	}

	concurrentGeneration := int64(4)
	var wait sync.WaitGroup
	results := make(chan error, 2)
	for index, actor := range []Actor{fixture.owner, fixture.manager} {
		wait.Add(1)
		go func(index int, actor Actor) {
			defer wait.Done()
			input := Input{
				AssetID: fixture.assetID, RevisionID: fixture.revisionID, ExpectedGeneration: concurrentGeneration,
				Operation: OperationSet, CapturedLocal: fmt.Sprintf("2026-08-2%dT12:34:56", index+2), OffsetMinutes: 120,
				IdempotencyKey: fmt.Sprintf("race-%d", index),
			}
			_, err := repository.Apply(ctx, actor, input)
			results <- err
		}(index, actor)
	}
	wait.Wait()
	close(results)
	successes, generations := 0, 0
	for err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrGeneration) {
			generations++
		} else {
			t.Fatalf("concurrent result = %v, want nil or ErrGeneration", err)
		}
	}
	if successes != 1 || generations != 1 {
		t.Fatalf("concurrent results successes=%d generation-conflicts=%d", successes, generations)
	}
	assertCorrectionAuditAndEpoch(t, ctx, pool, fixture.libraryID, fixture.assetID, 5, 5)
	assertImmutableFactUnchanged(t, ctx, pool, fixture)

	identicalInput := Input{
		AssetID: fixture.assetID, RevisionID: fixture.revisionID, ExpectedGeneration: 5,
		Operation: OperationSet, CapturedLocal: "2026-08-24T12:34:56", OffsetMinutes: 120,
		IdempotencyKey: "race-identical",
	}
	identicalResults := make(chan struct {
		status Status
		err    error
	}, 2)
	for range 2 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			status, err := repository.Apply(ctx, fixture.owner, identicalInput)
			identicalResults <- struct {
				status Status
				err    error
			}{status: status, err: err}
		}()
	}
	wait.Wait()
	close(identicalResults)
	replayedResponses := 0
	for result := range identicalResults {
		if result.err != nil || result.status.Generation != 6 {
			t.Fatalf("identical concurrent replay = %+v, %v", result.status, result.err)
		}
		if result.status.Replayed {
			replayedResponses++
		}
	}
	if replayedResponses != 1 {
		t.Fatalf("identical concurrent replay responses marked replayed = %d, want 1", replayedResponses)
	}
	assertCorrectionAuditAndEpoch(t, ctx, pool, fixture.libraryID, fixture.assetID, 6, 6)
	var identicalRows int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.capture_date_correction_revisions
		WHERE asset_id = $1::uuid AND idempotency_key = $2`, fixture.assetID, identicalInput.IdempotencyKey).Scan(&identicalRows); err != nil {
		t.Fatal(err)
	}
	if identicalRows != 1 {
		t.Fatalf("identical concurrent replay appended %d rows, want 1", identicalRows)
	}

	status, err := repository.Status(ctx, fixture.owner, fixture.assetID)
	if err != nil {
		t.Fatalf("final status: %v", err)
	}
	document, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"request_id", "idempotency_key", "command_sha256", "session_id"} {
		if strings.Contains(string(document), secret) {
			t.Fatalf("browser status exposes %q: %s", secret, document)
		}
	}
}

type correctionFixture struct {
	libraryID       string
	assetID         string
	revisionID      string
	staleRevisionID string
	owner           Actor
	manager         Actor
	contributor     Actor
	revoked         Actor
	expired         Actor
	rotatedCSRF     Actor
}

func createCorrectionFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) correctionFixture {
	t.Helper()
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	var storeID, libraryID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind) VALUES ($1, 'local') RETURNING store_id::text`, "phase3c-correction-"+suffix).Scan(&storeID); err != nil {
		t.Fatalf("insert store: %v", err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "phase3c-correction-"+suffix, "Phase 3C correction "+suffix, storeID, "", ""); insertErr != nil {
		t.Fatalf("insert library: %v", insertErr)
	}
	type principal struct {
		userID, sessionID, csrf string
	}
	insertPrincipal := func(name, csrf string, expires time.Time) principal {
		var userID, sessionID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO carlina.users (username, display_name)
			VALUES ($1, $2) RETURNING user_id::text`, "phase3c"+name+suffix, "Phase 3C "+name).Scan(&userID); err != nil {
			t.Fatalf("insert %s user: %v", name, err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO carlina.sessions (
				user_id, token_hash, csrf_hash, auth_revision, client_label,
				created_at, last_seen_at, rotated_at, idle_expires_at, absolute_expires_at
			) VALUES ($1::uuid, $2, $3, 1, $4, $5, $5, $5, $6, $6)
			RETURNING session_id::text`, userID, sessionTokenHash(name+suffix), csrf, "phase3c-test", expires.Add(-2*time.Hour), expires).Scan(&sessionID); err != nil {
			t.Fatalf("insert %s session: %v", name, err)
		}
		return principal{userID: userID, sessionID: sessionID, csrf: csrf}
	}
	now := time.Now().UTC()
	owner := insertPrincipal("owner", strings.Repeat("a", 64), now.Add(time.Hour))
	manager := insertPrincipal("manager", strings.Repeat("b", 64), now.Add(time.Hour))
	contributor := insertPrincipal("contributor", strings.Repeat("c", 64), now.Add(time.Hour))
	revoked := insertPrincipal("revoked", strings.Repeat("d", 64), now.Add(time.Hour))
	expired := insertPrincipal("expired", strings.Repeat("e", 64), now.Add(-time.Hour))
	for _, principal := range []struct {
		value principal
		role  string
		state string
	}{
		{owner, "owner", "active"}, {manager, "manager", "active"}, {contributor, "contributor", "active"}, {revoked, "manager", "revoked"}, {expired, "owner", "active"},
	} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO carlina.library_memberships (library_id, user_id, role, state, revoked_at)
			VALUES ($1::uuid, $2::uuid, $3, $4, CASE WHEN $4 = 'revoked' THEN clock_timestamp() ELSE NULL END)`, libraryID, principal.value.userID, principal.role, principal.state); err != nil {
			t.Fatalf("insert %s membership: %v", principal.role, err)
		}
	}
	var blobID, assetID, revisionID, staleRevisionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.blobs (library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
		VALUES ($1::uuid, $2::uuid, 'original', $3, repeat('1', 64), 11, 'image/jpeg')
		RETURNING blob_id::text`, libraryID, storeID, "phase3c-correction-"+suffix+".jpg").Scan(&blobID); err != nil {
		t.Fatalf("insert blob: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.assets (library_id) VALUES ($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	insertRevision := func(number int, filename string) string {
		var revisionID, inspectionJobID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO carlina.jobs (
				queue, kind, payload, state, priority, idempotency_key, max_attempts,
				result, finished_at
			) VALUES ('media', 'media.inspect', '{}'::jsonb, 'succeeded', 10, $1, 5,
				'{}'::jsonb, clock_timestamp())
			RETURNING job_id::text`, "phase3c-inspect-"+suffix+fmt.Sprintf("-%d", number)).Scan(&inspectionJobID); err != nil {
			t.Fatalf("insert inspection job %d: %v", number, err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO carlina.asset_revisions (
				asset_id, library_id, blob_id, revision_number, source_filename,
				media_type, byte_length, sha256, state, source_width, source_height,
				width, height, orientation, inspection_version, inspected_at, inspection_job_id
			) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, 'image/jpeg', 11, repeat('1', 64), 'ready',
				100, 100, 100, 100, 1, 'media-inspection-v1', clock_timestamp(), $6::uuid)
			RETURNING revision_id::text`, assetID, libraryID, blobID, number, filename, inspectionJobID).Scan(&revisionID); err != nil {
			t.Fatalf("insert revision %d: %v", number, err)
		}
		return revisionID
	}
	staleRevisionID = insertRevision(1, "phase3c-stale.jpg")
	revisionID = insertRevision(2, "phase3c-current.jpg")
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid`, assetID, revisionID); err != nil {
		t.Fatalf("set current revision: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.asset_revision_date_facts (
			revision_id, asset_id, library_id, source, rule_version, status,
			confidence, captured_local, resolved_at, offset_minutes
		) VALUES ($1::uuid, $2::uuid, $3::uuid, 'exif', 'exif-original-v1', 'resolved',
			'camera_reported', '2026-08-19 12:34:56', '2026-08-19 10:34:56+00', 120)`, revisionID, assetID, libraryID); err != nil {
		t.Fatalf("insert immutable date fact: %v", err)
	}
	actor := func(principal principal, csrf string) Actor {
		return Actor{UserID: principal.userID, SessionID: principal.sessionID, CSRFHash: csrf, RequestID: "phase3c-" + suffix}
	}
	return correctionFixture{
		libraryID: libraryID, assetID: assetID, revisionID: revisionID, staleRevisionID: staleRevisionID,
		owner: actor(owner, owner.csrf), manager: actor(manager, manager.csrf), contributor: actor(contributor, contributor.csrf),
		revoked: actor(revoked, revoked.csrf), expired: actor(expired, expired.csrf), rotatedCSRF: actor(owner, strings.Repeat("f", 64)),
	}
}

func sessionTokenHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func assertCorrectionAuditAndEpoch(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, assetID string, generation, auditCount int) {
	t.Helper()
	var epoch int64
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.capture_date_correction_library_states WHERE library_id = $1::uuid`, libraryID).Scan(&epoch); err != nil {
		t.Fatalf("read correction epoch: %v", err)
	}
	if epoch != int64(generation) {
		t.Fatalf("correction epoch = %d, want %d", epoch, generation)
	}
	var audits int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.audit_events
		WHERE library_id = $1::uuid AND subject_id = $2 AND subject_type = 'asset_capture_date_correction'`, libraryID, assetID).Scan(&audits); err != nil {
		t.Fatalf("read correction audits: %v", err)
	}
	if audits != auditCount {
		t.Fatalf("correction audits = %d, want %d", audits, auditCount)
	}
}

func assertImmutableFactUnchanged(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture correctionFixture) {
	t.Helper()
	var local time.Time
	var resolved time.Time
	var offset int16
	if err := pool.QueryRow(ctx, `
		SELECT captured_local, resolved_at, offset_minutes
		FROM carlina.asset_revision_date_facts
		WHERE revision_id = $1::uuid AND source = 'exif' AND rule_version = 'exif-original-v1'`, fixture.revisionID).Scan(&local, &resolved, &offset); err != nil {
		t.Fatalf("read immutable fact: %v", err)
	}
	if local.Format("2006-01-02 15:04:05") != "2026-08-19 12:34:56" || !resolved.Equal(time.Date(2026, 8, 19, 10, 34, 56, 0, time.UTC)) || offset != 120 {
		t.Fatalf("immutable fact changed: local=%s resolved=%s offset=%d", local, resolved, offset)
	}
}

func assertImmutableCorrection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID, correctionID string) {
	t.Helper()
	for _, statement := range []string{
		`UPDATE carlina.capture_date_correction_revisions SET operation = 'clear' WHERE correction_revision_id = $1::uuid`,
		`DELETE FROM carlina.capture_date_correction_revisions WHERE correction_revision_id = $1::uuid`,
	} {
		if _, err := pool.Exec(ctx, statement, correctionID); err == nil {
			t.Fatalf("immutable correction mutation unexpectedly succeeded")
		} else {
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "55000" {
				t.Fatalf("immutable correction error = %v, want SQLSTATE 55000", err)
			}
		}
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.capture_date_correction_revisions WHERE asset_id = $1::uuid`, assetID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 4 {
		t.Fatalf("correction history after immutable checks = %d, want 4", count)
	}
}
