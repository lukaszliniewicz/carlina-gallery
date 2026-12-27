//go:build integration

package preferences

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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// This is the broad PostgreSQL acceptance lane for schema 37.  It deliberately
// speaks to the preferences repository and direct SQL only; browser decoding,
// catalog predicates, and UI assertions have their own package-level tests.
func openPreferencesAcceptance(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 32, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool
}

type preferenceFixture struct {
	LibraryID string
	StoreID   string
	AssetID   string
	Revision  string
	Actor     Actor
	Actors    map[string]Actor
}

func TestPreferenceAcceptanceLifecycleAuthorizationAndPrivacyPostgreSQL(t *testing.T) {
	ctx, pool := openPreferencesAcceptance(t)
	fixture := insertPreferenceFixture(t, ctx, pool, "managed")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	initial, err := repository.PreferenceStatus(ctx, fixture.Actor, fixture.AssetID)
	if err != nil || initial.Generation != 0 || initial.PreferenceRevisionID != "" || len(initial.History) != 0 {
		t.Fatalf("initial status = %+v, %v", initial, err)
	}
	for role, actor := range fixture.Actors {
		rating := 2
		status, applyErr := repository.ApplyPreference(ctx, actor, PreferenceInput{
			AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0,
			Operation: Set, Favorite: role != "viewer", Rating: &rating, IdempotencyKey: "role-" + role,
		})
		if applyErr != nil || status.Generation != 1 {
			t.Fatalf("%s private write = %+v, %v", role, status, applyErr)
		}
		own, statusErr := repository.PreferenceStatus(ctx, actor, fixture.AssetID)
		if statusErr != nil || own.Generation != 1 || len(own.History) != 1 {
			t.Fatalf("%s private status = %+v, %v", role, own, statusErr)
		}
	}
	// Each scope has its own compact state and projection epoch; writing one
	// user's preference must not expose or advance another user's state.
	first, err := repository.PreferenceStatus(ctx, fixture.Actor, fixture.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := repository.PreferenceStatus(ctx, fixture.Actors["viewer"], fixture.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Generation != 1 || other.Generation != 1 || first.PreferenceRevisionID == other.PreferenceRevisionID {
		t.Fatalf("user scopes crossed: first=%+v other=%+v", first, other)
	}

	// Exercise a complete snapshot lifecycle in the contributor's private
	// scope: combined, rating-only, clear, and exact historical restore.
	combined, err := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 1,
		Operation: Set, Favorite: true, Rating: intPtr(5), IdempotencyKey: "combined",
	})
	if err != nil || combined.Generation != 2 || !combined.Favorite || combined.Rating == nil || *combined.Rating != 5 {
		t.Fatalf("combined set = %+v, %v", combined, err)
	}
	ratingOnly, err := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 2,
		Operation: Set, Favorite: false, Rating: intPtr(3), IdempotencyKey: "rating-only",
	})
	if err != nil || ratingOnly.Generation != 3 || ratingOnly.Favorite || ratingOnly.Rating == nil || *ratingOnly.Rating != 3 {
		t.Fatalf("rating-only set = %+v, %v", ratingOnly, err)
	}
	cleared, err := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 3,
		Operation: Clear, IdempotencyKey: "clear",
	})
	if err != nil || cleared.Generation != 4 || cleared.Favorite || cleared.Rating != nil {
		t.Fatalf("clear = %+v, %v", cleared, err)
	}
	restored, err := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 4,
		Operation: Restore, RestorePreferenceRevisionID: combined.PreferenceRevisionID, IdempotencyKey: "restore",
	})
	if err != nil || restored.Generation != 5 || !restored.Favorite || restored.Rating == nil || *restored.Rating != 5 {
		t.Fatalf("restore = %+v, %v", restored, err)
	}
	if _, err = repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 5,
		Operation: Set, Favorite: false, IdempotencyKey: "false-null",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("false/null set = %v, want ErrInvalidInput", err)
	}
	for _, rating := range []int{0, 6} {
		if _, err = repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
			AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 5,
			Operation: Set, Favorite: true, Rating: &rating, IdempotencyKey: fmt.Sprintf("bad-rating-%d", rating),
		}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("rating %d = %v, want ErrInvalidInput", rating, err)
		}
	}

	// A different user sees an empty private scope and cannot restore another
	// user's history. The domain result is intentionally non-enumerating.
	viewer := insertPreferenceActor(t, ctx, pool, fixture.LibraryID, "viewer", "Preferences history reader")
	viewerStatus, err := repository.PreferenceStatus(ctx, viewer, fixture.AssetID)
	if err != nil || viewerStatus.Generation != 0 || len(viewerStatus.History) != 0 {
		t.Fatalf("viewer scope after contributor history = %+v, %v", viewerStatus, err)
	}
	if _, err = repository.ApplyPreference(ctx, viewer, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0,
		Operation: Restore, RestorePreferenceRevisionID: combined.PreferenceRevisionID, IdempotencyKey: "cross-user-restore",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("cross-user restore = %v, want ErrInvalidInput", err)
	}

	serialized, marshalErr := json.Marshal(restored)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	response := string(serialized)
	for _, secret := range []string{fixture.Actor.UserID, fixture.Actor.SessionID, fixture.Actor.CSRFHash, "/private/source"} {
		if strings.Contains(response, secret) {
			t.Fatalf("preference response exposed private identity/provenance %q: %s", secret, response)
		}
	}
	for _, entry := range restored.History {
		if entry.CreatedBy == "" || strings.Contains(entry.CreatedBy, fixture.Actor.UserID) || strings.Contains(entry.CreatedBy, fixture.Actor.SessionID) {
			t.Fatalf("history attribution is not a safe display name: %+v", entry)
		}
	}

	var auditDetails []string
	if err = pool.QueryRow(ctx, `SELECT array_agg(details::text ORDER BY created_at) FROM carlina.audit_events WHERE subject_type='asset_preference' AND subject_id=$1`, fixture.AssetID).Scan(&auditDetails); err != nil {
		t.Fatal(err)
	}
	for _, details := range auditDetails {
		if strings.Contains(details, fixture.Actor.UserID) || strings.Contains(details, fixture.Actor.SessionID) || strings.Contains(details, fixture.Revision) || strings.Contains(details, "/private/source") {
			t.Fatalf("audit details exposed private identity/provenance: %s", details)
		}
	}
}

func TestPreferenceAcceptanceRevisionReplacementAndStaleFencePostgreSQL(t *testing.T) {
	ctx, pool := openPreferencesAcceptance(t)
	fixture := insertPreferenceFixture(t, ctx, pool, "replacement")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0,
		Operation: Set, Favorite: true, Rating: intPtr(4), IdempotencyKey: "before-replacement",
	})
	if err != nil {
		t.Fatal(err)
	}
	newRevision := replacePreferenceRevision(t, ctx, pool, fixture)
	current, err := repository.PreferenceStatus(ctx, fixture.Actor, fixture.AssetID)
	if err != nil || current.CurrentRevisionID != newRevision || current.Generation != status.Generation || len(current.History) != 1 {
		t.Fatalf("logical preference after replacement = %+v, %v", current, err)
	}
	if strings.Contains(fmt.Sprintf("%+v", current.History), fixture.Revision) {
		t.Fatal("history exposed the observed source revision")
	}
	// A direct transaction can otherwise fabricate a complete successor, state
	// head, and +1 projection epoch while claiming it observed the old revision.
	// The database (not merely repository input validation) must reject it at
	// the publication frontier.
	beforeDirectStale := preferenceMutationFacts(t, ctx, pool, fixture)
	assertDirectStaleObservedPublicationFails(t, ctx, pool, fixture)
	if afterDirectStale := preferenceMutationFacts(t, ctx, pool, fixture); afterDirectStale != beforeDirectStale {
		t.Fatalf("stale observed direct SQL mutated preference facts: before=%+v after=%+v", beforeDirectStale, afterDirectStale)
	}
	// Existing logical preference history survives replacement, and the next
	// normal command is fenced to and records the replacement revision.
	updated, err := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: newRevision, ExpectedGeneration: 1,
		Operation: Clear, IdempotencyKey: "after-replacement",
	})
	if err != nil || updated.Generation != 2 || updated.Favorite || updated.Rating != nil || updated.CurrentRevisionID != newRevision {
		t.Fatalf("normal replacement publication = %+v, %v", updated, err)
	}
	before := preferenceMutationFacts(t, ctx, pool, fixture)
	if _, err = repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 2,
		Operation: Clear, IdempotencyKey: "stale-revision",
	}); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale revision write = %v, want ErrRevision", err)
	}
	if after := preferenceMutationFacts(t, ctx, pool, fixture); after != before {
		t.Fatalf("stale write mutated preference facts: before=%+v after=%+v", before, after)
	}
}

// TestPreferencePublicationRaceAgainstReplacementPostgreSQL is the MVCC proof
// for the deferred publication trigger. The preference transaction establishes
// a Repeatable Read snapshot of the old head, then a replacement commits. Its
// delayed current-revision proof must take a row lock and abort rather than
// publish a stale-observed successor through that old snapshot.
func TestPreferencePublicationRaceAgainstReplacementPostgreSQL(t *testing.T) {
	ctx, pool := openPreferencesAcceptance(t)
	fixture := insertPreferenceFixture(t, ctx, pool, "replacement-race")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
		AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0,
		Operation: Set, Favorite: true, IdempotencyKey: "replacement-race-seed",
	}); err != nil {
		t.Fatal(err)
	}
	before := preferenceMutationFacts(t, ctx, pool, fixture)
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var generation, epoch int64
	var predecessor string
	// No lock here: this is deliberately the old MVCC snapshot which an
	// unlocked deferred trigger used to trust.
	if err = tx.QueryRow(ctx, `SELECT generation,head_asset_preference_revision_id::text FROM carlina.asset_preference_states WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid`, fixture.AssetID, fixture.Actor.UserID).Scan(&generation, &predecessor); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.Actor.UserID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	newRevision := replacePreferenceRevision(t, ctx, pool, fixture)
	var staleRevisionID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.asset_preference_revisions(asset_id,library_id,scope_kind,scope_user_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,'user',$3::uuid,$4::uuid,$5,'clear',false,NULL,$6::uuid,$3::uuid,$7::uuid,'replacement-race','replacement-race',repeat('b',64)) RETURNING asset_preference_revision_id::text`, fixture.AssetID, fixture.LibraryID, fixture.Actor.UserID, fixture.Revision, generation+1, predecessor, fixture.Actor.SessionID).Scan(&staleRevisionID); err != nil {
		t.Fatalf("append stale-snapshot successor: %v", err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.asset_preference_states SET generation=$3,head_asset_preference_revision_id=$4::uuid,favorite=false,rating=NULL WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid AND generation=$5`, fixture.AssetID, fixture.Actor.UserID, generation+1, staleRevisionID, generation); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.catalog_preference_projection_user_states SET generation=$3 WHERE library_id=$1::uuid AND user_id=$2::uuid AND generation=$4`, fixture.LibraryID, fixture.Actor.UserID, epoch+1, epoch); err != nil {
		t.Fatal(err)
	}
	err = tx.Commit(ctx)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || (pgErr.Code != "40001" && pgErr.Code != "23514") {
		t.Fatalf("stale Repeatable Read publication error = %v, want 40001 or 23514", err)
	}
	if after := preferenceMutationFacts(t, ctx, pool, fixture); after != before {
		t.Fatalf("replacement race advanced preference facts: before=%+v after=%+v", before, after)
	}
	current, err := repository.PreferenceStatus(ctx, fixture.Actor, fixture.AssetID)
	if err != nil || current.CurrentRevisionID != newRevision || current.Generation != before.Generation {
		t.Fatalf("replacement race changed logical preference survival = %+v, %v", current, err)
	}
}

func assertDirectStaleObservedPublicationFails(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture preferenceFixture) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var generation, epoch int64
	var predecessor, revisionID string
	if err = tx.QueryRow(ctx, `SELECT generation,head_asset_preference_revision_id::text FROM carlina.asset_preference_states WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid FOR UPDATE`, fixture.AssetID, fixture.Actor.UserID).Scan(&generation, &predecessor); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND user_id=$2::uuid FOR UPDATE`, fixture.LibraryID, fixture.Actor.UserID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.asset_preference_revisions(asset_id,library_id,scope_kind,scope_user_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,'user',$3::uuid,$4::uuid,$5,'clear',false,NULL,$6::uuid,$3::uuid,$7::uuid,'direct-stale-observed','direct-stale-observed',repeat('f',64)) RETURNING asset_preference_revision_id::text`, fixture.AssetID, fixture.LibraryID, fixture.Actor.UserID, fixture.Revision, generation+1, predecessor, fixture.Actor.SessionID).Scan(&revisionID); err != nil {
		t.Fatalf("insert direct stale observed successor: %v", err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.asset_preference_states SET generation=$3,head_asset_preference_revision_id=$4::uuid,favorite=false,rating=NULL WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid AND generation=$5`, fixture.AssetID, fixture.Actor.UserID, generation+1, revisionID, generation); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.catalog_preference_projection_user_states SET generation=$3 WHERE library_id=$1::uuid AND user_id=$2::uuid AND generation=$4`, fixture.LibraryID, fixture.Actor.UserID, epoch+1, epoch); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err == nil {
		t.Fatal("direct stale observed revision publication committed")
	}
}

type preferenceMutationFact struct {
	Generation int64
	Head       string
	Epoch      int64
	Audits     int64
}

func preferenceMutationFacts(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture preferenceFixture) preferenceMutationFact {
	t.Helper()
	var fact preferenceMutationFact
	if err := pool.QueryRow(ctx, `SELECT generation,coalesce(head_asset_preference_revision_id::text,'' ) FROM carlina.asset_preference_states WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid`, fixture.AssetID, fixture.Actor.UserID).Scan(&fact.Generation, &fact.Head); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT generation FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.Actor.UserID).Scan(&fact.Epoch); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE subject_type='asset_preference' AND subject_id=$1 AND actor_user_id=$2::uuid`, fixture.AssetID, fixture.Actor.UserID).Scan(&fact.Audits); err != nil {
		t.Fatal(err)
	}
	return fact
}

func TestPreferenceAcceptanceAuthorityDenialsAreOpaqueAndSideEffectFreePostgreSQL(t *testing.T) {
	ctx, pool := openPreferencesAcceptance(t)
	for _, scenario := range []string{"trash", "unready", "unavailable_blob", "session", "membership", "source_grant", "source_selection"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := insertPreferenceFixture(t, ctx, pool, scenario)
			var source sourcePreferenceAuthority
			if scenario == "source_grant" || scenario == "source_selection" {
				source = attachPreferenceSourceAuthority(t, ctx, pool, fixture)
			}
			switch scenario {
			case "trash":
				setPreferenceTestAssetState(t, ctx, pool, fixture.AssetID, "trashed")
			case "unready":
				mustExecPreference(t, ctx, pool, `UPDATE carlina.asset_revisions SET state='pending_metadata' WHERE revision_id=$1::uuid`, fixture.Revision)
			case "unavailable_blob":
				mustExecPreference(t, ctx, pool, `UPDATE carlina.blobs SET state='orphaned' WHERE blob_id=(SELECT blob_id FROM carlina.asset_revisions WHERE revision_id=$1::uuid)`, fixture.Revision)
			case "session":
				mustExecPreference(t, ctx, pool, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='acceptance' WHERE session_id=$1::uuid`, fixture.Actor.SessionID)
			case "membership":
				mustExecPreference(t, ctx, pool, `UPDATE carlina.library_memberships SET state='revoked',revoked_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.Actor.UserID)
			case "source_grant":
				mustExecPreference(t, ctx, pool, `UPDATE carlina.source_grants SET state='revoked',revoked_at=clock_timestamp() WHERE source_grant_id=$1::uuid`, source.GrantID)
			case "source_selection":
				mustExecPreference(t, ctx, pool, `UPDATE carlina.source_selection_decisions SET action='exclude' WHERE source_object_id=$1::uuid AND policy_id=$2::uuid`, source.ObjectID, source.PolicyID)
			}
			before := preferenceMutationFacts(t, ctx, pool, fixture)
			repository, err := NewRepository(pool)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = repository.PreferenceStatus(ctx, fixture.Actor, fixture.AssetID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("status = %v, want opaque ErrNotFound", err)
			}
			if _, err = repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{
				AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0,
				Operation: Set, Favorite: true, IdempotencyKey: "denied-" + scenario,
			}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("write = %v, want opaque ErrNotFound", err)
			}
			if after := preferenceMutationFacts(t, ctx, pool, fixture); after != before {
				t.Fatalf("denied authority mutated state: before=%+v after=%+v", before, after)
			}
		})
	}
}

// setPreferenceTestAssetState creates a pre-existing hidden fixture for the
// schema-37 authority matrix. It does not exercise source mutation lifecycle;
// use the transaction-local replication-role override only so this legacy
// test can retain its tiny fixture, with generation zero and a valid
// active/trashed_at shape, without adding a production bypass.
func setPreferenceTestAssetState(t *testing.T, ctx context.Context, pool *pgxpool.Pool, assetID, state string) {
	t.Helper()
	if state != "active" && state != "trashed" {
		t.Fatalf("invalid preference fixture state %q", state)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		t.Fatal(err)
	}
	trashedAt := "NULL"
	if state == "trashed" {
		trashedAt = "clock_timestamp()"
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET state=$2,lifecycle_generation=0,lifecycle_mutation_id=NULL,trashed_at=`+trashedAt+` WHERE asset_id=$1::uuid`, assetID, state); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPreferenceAcceptanceReplayCASAndEpochContentionPostgreSQL(t *testing.T) {
	ctx, pool := openPreferencesAcceptance(t)
	fixture := insertPreferenceFixture(t, ctx, pool, "concurrency")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	input := PreferenceInput{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: intPtr(5), IdempotencyKey: "same-key"}
	results := make(chan struct {
		status PreferenceStatus
		err    error
	}, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, applyErr := repository.ApplyPreference(ctx, fixture.Actor, input)
			results <- struct {
				status PreferenceStatus
				err    error
			}{status, applyErr}
		}()
	}
	wg.Wait()
	close(results)
	normal, replayed := 0, 0
	for result := range results {
		if result.err != nil {
			t.Fatalf("identical concurrent command = %v", result.err)
		}
		if result.status.Replayed {
			replayed++
		} else {
			normal++
		}
	}
	if normal != 1 || replayed != 1 {
		t.Fatalf("identical replay outcomes normal=%d replayed=%d", normal, replayed)
	}
	facts := preferenceMutationFacts(t, ctx, pool, fixture)
	if facts.Generation != 1 || facts.Epoch != 1 || facts.Audits != 1 {
		t.Fatalf("identical replay duplicated state: %+v", facts)
	}
	if _, err = repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 1, Operation: Clear, IdempotencyKey: "same-key"}); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent replay = %v, want ErrReplayConflict", err)
	}

	// Distinct commands fenced at the same generation cannot silently win over
	// each other. Exactly one publishes the adjacent state, the other reports
	// the generation conflict after its transaction retries/recovery.
	distinct := []PreferenceInput{
		{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 1, Operation: Set, Favorite: true, Rating: intPtr(4), IdempotencyKey: "distinct-a"},
		{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 1, Operation: Clear, IdempotencyKey: "distinct-b"},
	}
	results2 := make(chan struct{ err error }, 2)
	for _, command := range distinct {
		wg.Add(1)
		go func(command PreferenceInput) {
			defer wg.Done()
			_, applyErr := repository.ApplyPreference(ctx, fixture.Actor, command)
			results2 <- struct{ err error }{applyErr}
		}(command)
	}
	wg.Wait()
	close(results2)
	accepted, conflicts := 0, 0
	for result := range results2 {
		switch {
		case result.err == nil:
			accepted++
		case errors.Is(result.err, ErrGeneration):
			conflicts++
		default:
			t.Fatalf("distinct command = %v", result.err)
		}
	}
	if accepted != 1 || conflicts != 1 {
		t.Fatalf("distinct CAS outcomes accepted=%d conflicts=%d", accepted, conflicts)
	}
}

func TestPreferenceAcceptanceManyAssetsAndUsersHaveIndependentEpochsPostgreSQL(t *testing.T) {
	ctx, pool := openPreferencesAcceptance(t)
	fixture := insertPreferenceFixture(t, ctx, pool, "many")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	type target struct{ asset, revision string }
	targets := make([]target, 0, 8)
	for index := 0; index < 8; index++ {
		asset, revision := insertPreferenceAsset(t, ctx, pool, fixture.LibraryID, "many", index, "original")
		targets = append(targets, target{asset, revision})
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(targets))
	for index, item := range targets {
		wg.Add(1)
		go func(index int, item target) {
			defer wg.Done()
			rating := (index % 5) + 1
			_, applyErr := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{AssetID: item.asset, ExpectedRevisionID: item.revision, ExpectedGeneration: 0, Operation: Set, Favorite: index%2 == 0, Rating: &rating, IdempotencyKey: fmt.Sprintf("many-%d", index)})
			errs <- applyErr
		}(index, item)
	}
	wg.Wait()
	close(errs)
	for applyErr := range errs {
		if applyErr != nil {
			t.Fatalf("independent asset write = %v", applyErr)
		}
	}
	var generation, epoch int64
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, fixture.Actor.UserID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if epoch != 8 {
		t.Fatalf("shared user/library epoch=%d, want 8", epoch)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_preference_states WHERE library_id=$1::uuid AND scope_user_id=$2::uuid AND generation=1`, fixture.LibraryID, fixture.Actor.UserID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if generation != 8 {
		t.Fatalf("asset heads=%d, want 8", generation)
	}
	other := fixture.Actors["viewer"]
	if _, err = repository.ApplyPreference(ctx, other, PreferenceInput{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: intPtr(1), IdempotencyKey: "other-user"}); err != nil {
		t.Fatal(err)
	}
	var userEpoch int64
	if err = pool.QueryRow(ctx, `SELECT generation FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND user_id=$2::uuid`, fixture.LibraryID, other.UserID).Scan(&userEpoch); err != nil {
		t.Fatal(err)
	}
	if userEpoch != 1 {
		t.Fatalf("other user epoch=%d, want 1", userEpoch)
	}
}

func TestPreferenceAcceptanceImmutableSQLGuardsPostgreSQL(t *testing.T) {
	ctx, pool := openPreferencesAcceptance(t)
	fixture := insertPreferenceFixture(t, ctx, pool, "guards")
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repository.ApplyPreference(ctx, fixture.Actor, PreferenceInput{AssetID: fixture.AssetID, ExpectedRevisionID: fixture.Revision, ExpectedGeneration: 0, Operation: Set, Favorite: true, Rating: intPtr(5), IdempotencyKey: "guard-seed"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		sql  string
		args []any
	}{
		{"rewrite revision", `UPDATE carlina.asset_preference_revisions SET favorite=false WHERE asset_preference_revision_id=$1::uuid`, []any{status.PreferenceRevisionID}},
		{"delete revision", `DELETE FROM carlina.asset_preference_revisions WHERE asset_preference_revision_id=$1::uuid`, []any{status.PreferenceRevisionID}},
		{"delete state", `DELETE FROM carlina.asset_preference_states WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid`, []any{fixture.AssetID, fixture.Actor.UserID}},
		{"rewind state", `UPDATE carlina.asset_preference_states SET generation=0,head_asset_preference_revision_id=NULL,favorite=NULL,rating=NULL WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid`, []any{fixture.AssetID, fixture.Actor.UserID}},
		{"rewrite epoch", `UPDATE carlina.catalog_preference_projection_user_states SET generation=0 WHERE library_id=$1::uuid AND user_id=$2::uuid`, []any{fixture.LibraryID, fixture.Actor.UserID}},
		{"delete epoch", `DELETE FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND user_id=$2::uuid`, []any{fixture.LibraryID, fixture.Actor.UserID}},
	} {
		t.Run(test.name, func(t *testing.T) { expectPreferenceSQLFailure(t, ctx, pool, test.sql, test.args...) })
	}

	// An immutable valid-looking revision cannot be published by itself: the
	// deferred trigger requires an adjacent state head and same-xact epoch.
	expectPreferenceSQLFailure(t, ctx, pool, `INSERT INTO carlina.asset_preference_revisions(asset_id,library_id,scope_kind,scope_user_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) SELECT state.asset_id,state.library_id,'user',state.scope_user_id,asset.current_revision_id,state.generation+1,'set',true,4,state.head_asset_preference_revision_id,state.scope_user_id,$3::uuid,'orphan-request','orphan-key',repeat('e',64) FROM carlina.asset_preference_states state JOIN carlina.assets asset ON asset.asset_id=state.asset_id AND asset.library_id=state.library_id WHERE state.asset_id=$1::uuid AND state.scope_kind='user' AND state.scope_user_id=$2::uuid`, fixture.AssetID, fixture.Actor.UserID, fixture.Actor.SessionID)

	// A valid session for a different active member cannot be used as the
	// provenance of this user's command. The composite session/user FK must
	// reject it immediately, before deferred head-publication checks run.
	expectPreferenceImmediateSQLCode(t, ctx, pool, `INSERT INTO carlina.asset_preference_revisions(asset_id,library_id,scope_kind,scope_user_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) SELECT state.asset_id,state.library_id,'user',state.scope_user_id,asset.current_revision_id,state.generation+1,'set',true,4,state.head_asset_preference_revision_id,state.scope_user_id,$3::uuid,'wrong-session-user','wrong-session-user',repeat('a',64) FROM carlina.asset_preference_states state JOIN carlina.assets asset ON asset.asset_id=state.asset_id AND asset.library_id=state.library_id WHERE state.asset_id=$1::uuid AND state.scope_kind='user' AND state.scope_user_id=$2::uuid`, "23503", fixture.AssetID, fixture.Actor.UserID, fixture.Actors["viewer"].SessionID)

	// The two independent user scopes may legitimately have separate heads;
	// each must have exactly one matching per-user/library epoch.
	var heads, epochs int64
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_preference_states WHERE asset_id=$1::uuid AND generation=1`, fixture.AssetID).Scan(&heads); err != nil {
		t.Fatal(err)
	}
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND generation=1`, fixture.LibraryID).Scan(&epochs); err != nil {
		t.Fatal(err)
	}
	if heads != 1 || epochs != 1 {
		t.Fatalf("guard fixture heads=%d epochs=%d", heads, epochs)
	}
}

func intPtr(value int) *int { return &value }

func mustExecPreference(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(ctx, statement, args...); err != nil {
		t.Fatal(err)
	}
}

func expectPreferenceSQLFailure(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement string, args ...any) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = tx.Exec(ctx, statement, args...); err == nil {
		if err = tx.Commit(ctx); err == nil {
			t.Fatalf("SQL unexpectedly succeeded: %s", statement)
		}
	}
}

func expectPreferenceImmediateSQLCode(t *testing.T, ctx context.Context, pool *pgxpool.Pool, statement, code string, args ...any) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	_, err = tx.Exec(ctx, statement, args...)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("direct SQL error = %v, want PostgreSQL %s before deferred publication checks", err, code)
	}
}

type sourcePreferenceAuthority struct {
	GrantID  string
	PolicyID string
	ObjectID string
}

// attachPreferenceSourceAuthority creates the smallest source-backed graph
// needed to exercise the shared grant/selection visibility fence. It uses the
// fixture actor as the connector owner; no credential material is real or
// persisted outside this disposable database.
func attachPreferenceSourceAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture preferenceFixture) sourcePreferenceAuthority {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var source sourcePreferenceAuthority
	var connectorID, bindingID, scanID, sourceObjectID, sourceBlobID, inspectionJobID, materializationJobID string
	var activeKey *string
	if err = tx.QueryRow(ctx, `SELECT credential_active_key_id FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&activeKey); err != nil {
		t.Fatal(err)
	}
	if activeKey == nil {
		key := "preferences-source-test-key"
		if _, err = tx.Exec(ctx, `UPDATE carlina.installation SET credential_active_key_id=$1,credential_key_generation=1 WHERE singleton`, key); err != nil {
			t.Fatal(err)
		}
		activeKey = &key
	}
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, "https://preferences.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,'nextcloud','https://preferences.example.test',$2::uuid,$3,$3) RETURNING connector_account_id::text`, fixture.Actor.UserID, originRevisionID, "preferences-"+fixture.AssetID).Scan(&connectorID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.connector_credentials(connector_account_id,secret_kind,key_id,nonce,ciphertext,envelope_version) VALUES($1::uuid,'app_password',$2,repeat('n',12)::bytea,repeat('c',17)::bytea,1)`, connectorID, *activeKey); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_grants(connector_account_id,library_id,root_path) VALUES($1::uuid,$2::uuid,'/Photos') RETURNING source_grant_id::text`, connectorID, fixture.LibraryID).Scan(&source.GrantID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT source_binding_id::text,active_policy_id::text FROM carlina.source_bindings WHERE nextcloud_source_grant_id=$1::uuid`, source.GrantID).Scan(&bindingID, &source.PolicyID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_scans(source_grant_id,grant_revision,source_binding_id,authority_revision,pending_paths,started_by,state,completed_at) VALUES($1::uuid,1,$1::uuid,1,ARRAY[]::text[],$2::uuid,'completed',clock_timestamp()) RETURNING scan_id::text`, source.GrantID, fixture.Actor.UserID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.source_objects(source_grant_id,source_binding_id,connector_account_id,library_id,external_id,identity_kind,path,name,modified_at,is_collection,media_type,etag,content_length,seen_scan_id) SELECT $1::uuid,$1::uuid,$2::uuid,$3::uuid,$4,'fileid','/Photos/'||revision.source_filename,revision.source_filename,revision.source_modified_at,false,'image/jpeg','"preferences-v1"',1,$5::uuid FROM carlina.assets AS asset JOIN carlina.asset_revisions AS revision ON revision.revision_id=asset.current_revision_id WHERE asset.asset_id=$6::uuid RETURNING source_object_id::text`, source.GrantID, connectorID, fixture.LibraryID, "preferences-object-"+fixture.AssetID, scanID, fixture.AssetID).Scan(&sourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_assets(source_object_id,source_grant_id,source_binding_id,connector_account_id,library_id,asset_id) VALUES($1::uuid,$2::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid)`, sourceObjectID, source.GrantID, connectorID, fixture.LibraryID, fixture.AssetID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `SELECT blob_id::text,inspection_job_id::text FROM carlina.asset_revisions WHERE revision_id=$1::uuid`, fixture.Revision).Scan(&sourceBlobID, &inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('source','source.materialize','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&materializationJobID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.source_materializations(source_object_id,asset_id,library_id,requested_by,materialization_job_id,source_etag,source_byte_length,source_media_type,state,cache_blob_id,revision_id,inspection_job_id,source_binding_id,selection_policy_id,selection_generation,selection_digest,source_name,source_modified_at,completed_at) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,'"preferences-v1"',1,'image/jpeg','cached',$6::uuid,$8::uuid,$7::uuid,(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid),(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid))),(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$8::uuid),(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$8::uuid),clock_timestamp())`, sourceObjectID, fixture.AssetID, fixture.LibraryID, fixture.Actor.UserID, materializationJobID, sourceBlobID, inspectionJobID, fixture.Revision); err != nil {
		t.Fatal(err)
	}
	source.ObjectID = sourceObjectID
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return source
}

func insertPreferenceFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, label string) preferenceFixture {
	t.Helper()
	suffix := fmt.Sprintf("%s-%d", label, time.Now().UnixNano())
	var fixture preferenceFixture
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "preferences-"+suffix).Scan(&fixture.StoreID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if fixture.LibraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "preferences-"+suffix, "Preferences "+label, fixture.StoreID, fixture.StoreID, ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	fixture.Actor = insertPreferenceActor(t, ctx, pool, fixture.LibraryID, "contributor", "Preferences contributor "+suffix)
	fixture.Actors = map[string]Actor{
		"contributor": fixture.Actor,
		"viewer":      insertPreferenceActor(t, ctx, pool, fixture.LibraryID, "viewer", "Preferences viewer "+suffix),
		"manager":     insertPreferenceActor(t, ctx, pool, fixture.LibraryID, "manager", "Preferences manager "+suffix),
		"owner":       insertPreferenceActor(t, ctx, pool, fixture.LibraryID, "owner", "Preferences owner "+suffix),
	}
	fixture.AssetID, fixture.Revision = insertPreferenceAsset(t, ctx, pool, fixture.LibraryID, label, 0, "original")
	return fixture
}

func insertPreferenceActor(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, role, displayName string) Actor {
	t.Helper()
	var userID, sessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES($1) RETURNING user_id::text`, displayName).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,$3,$2::uuid)`, libraryID, userID, role); err != nil {
		t.Fatal(err)
	}
	csrfDigest := sha256.Sum256([]byte("preferences-csrf\x00" + displayName))
	csrf := hex.EncodeToString(csrfDigest[:])
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'a'),$3,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, userID, displayName+time.Now().String(), csrf).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrf, RequestID: "preferences-" + role + "-" + fmt.Sprintf("%d", time.Now().UnixNano())}
}

func insertPreferenceAsset(t *testing.T, ctx context.Context, pool *pgxpool.Pool, libraryID, label string, index int, purpose string) (string, string) {
	t.Helper()
	var storeID, blobID, assetID, revisionID, jobID string
	if err := pool.QueryRow(ctx, `SELECT original_store_id::text FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	identity := fmt.Sprintf("%s-%d-%d", label, index, time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,$3,$4,lpad(md5($4),64,'b'),1,'image/jpeg') RETURNING blob_id::text`, libraryID, storeID, purpose, "preferences/"+identity+".jpg").Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, libraryID).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,$4,'image/jpeg',1,lpad(md5($4),64,'c'),'ready',1,1,1,1,1,'preferences-test-v1',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, assetID, libraryID, blobID, identity+".jpg", jobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, assetID, revisionID); err != nil {
		t.Fatal(err)
	}
	return assetID, revisionID
}

func replacePreferenceRevision(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture preferenceFixture) string {
	t.Helper()
	var blobID, jobID, revisionID string
	identity := "replacement-" + fmt.Sprintf("%d", time.Now().UnixNano())
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,lpad(md5($3),64,'d'),1,'image/jpeg') RETURNING blob_id::text`, fixture.LibraryID, fixture.StoreID, "preferences/"+identity+".jpg").Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,2,$4,'image/jpeg',1,lpad(md5($4),64,'e'),'ready',1,1,1,1,1,'preferences-test-v2',clock_timestamp(),$5::uuid) RETURNING revision_id::text`, fixture.AssetID, fixture.LibraryID, blobID, identity+".jpg", jobID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	mustExecPreference(t, ctx, pool, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, fixture.AssetID, revisionID)
	return revisionID
}
