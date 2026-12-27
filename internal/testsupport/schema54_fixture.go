package testsupport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
)

// SyntheticMediaRuntimeArtifactDigest is a clearly synthetic proof placeholder
// for fixtures. It is not derived from or associated with a native artifact.
const SyntheticMediaRuntimeArtifactDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// Schema54Actor is the private identity/session tuple used by schema-54
// integration tests. It intentionally contains only synthetic test values.
// Derivative-policy tests can map it to derivativepolicy.Actor without making
// this setup package depend on the package under test.
type Schema54Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

// Schema54Fixture is a fresh library in the schema-52 migration shape whose
// owner is also an administrator and whose installation media-runtime head
// has been staged, validated and activated through the schema-53 repository.
// The library remains at generation one until the caller invokes the public
// schema-54 activation command.
type Schema54Fixture struct {
	LibraryID         string
	OriginalStoreID   string
	DerivativeStoreID string
	Actor             Schema54Actor
	RuntimeGeneration int64
}

// NewSchema54Fixture creates the exact starting state shared by policy and
// catalog acceptance tests. It uses only synthetic local stores and never
// touches a Nextcloud or shared database.
func NewSchema54Fixture(ctx context.Context, pool *pgxpool.Pool, suffix string) (Schema54Fixture, error) {
	suffix = strings.TrimSpace(suffix)
	if suffix == "" {
		return Schema54Fixture{}, fmt.Errorf("schema54 fixture suffix is empty")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return Schema54Fixture{}, fmt.Errorf("begin schema54 fixture: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var originalStoreID, derivativeStoreID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, "schema54.original."+suffix).Scan(&originalStoreID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 original store: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text`, "schema54.derivative."+suffix).Scan(&derivativeStoreID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 derivative store: %w", err)
	}
	libraryID, err := InsertLibraryWithMigrationBindingTx(ctx, tx,
		"schema54.library."+suffix, "Schema 54 library "+suffix,
		originalStoreID, derivativeStoreID, "")
	if err != nil {
		return Schema54Fixture{}, err
	}

	var userID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $2, 'admin') RETURNING user_id::text`,
		"schema54."+suffix, "Schema 54 owner "+suffix).Scan(&userID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 owner: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)`, libraryID, userID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 owner membership: %w", err)
	}
	csrfSum := sha256.Sum256([]byte("schema54.csrf." + suffix))
	csrfHash := hex.EncodeToString(csrfSum[:])
	tokenSum := sha256.Sum256([]byte("schema54.token." + suffix))
	tokenHash := hex.EncodeToString(tokenSum[:])
	var sessionID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.sessions
			(user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
		SELECT user_id, $2, $3, auth_revision, clock_timestamp()+interval '1 hour',
			clock_timestamp()+interval '2 hours'
		FROM carlina.users WHERE user_id=$1::uuid
		RETURNING session_id::text`, userID, tokenHash, csrfHash).Scan(&sessionID); err != nil {
		return Schema54Fixture{}, fmt.Errorf("insert schema54 owner session: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Schema54Fixture{}, fmt.Errorf("commit schema54 identity fixture: %w", err)
	}

	actor := mediaruntime.Actor{UserID: userID, SessionID: sessionID, RequestID: "schema54.runtime." + suffix}
	runtimeRepository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		return Schema54Fixture{}, fmt.Errorf("create schema54 runtime repository: %w", err)
	}
	var expectedRuntimeGeneration int64
	if err := pool.QueryRow(ctx, `SELECT media_runtime_activation_generation FROM carlina.installation WHERE singleton`).Scan(&expectedRuntimeGeneration); err != nil {
		return Schema54Fixture{}, fmt.Errorf("read schema54 runtime generation: %w", err)
	}
	profile, err := runtimeRepository.StageProfile(ctx, actor, mediaruntime.ProfileInput{
		MediaStackIdentity: "galleryd.schema54.test-v1",
		Limits: mediaruntime.Limits{
			MaximumInspectionSourceBytes: mediaruntime.DefaultMaximumInspectionSourceBytes,
			MaximumSourcePixels:          mediaruntime.DefaultMaximumSourcePixels,
			MaximumSourceDimension:       mediaruntime.DefaultMaximumSourceDimension,
			MaximumDerivativeBytes:       mediaruntime.DefaultMaximumDerivativeBytes,
			MaximumDecodeBytes:           mediaruntime.DefaultMaximumDecodeBytes,
			MaximumActiveMediaJobs:       mediaruntime.DefaultMaximumActiveMediaJobs,
			MaximumNativeThreadsPerJob:   mediaruntime.DefaultMaximumNativeThreadsPerJob,
		},
	})
	if err != nil {
		return Schema54Fixture{}, fmt.Errorf("stage schema54 media runtime: %w", err)
	}
	facts := mediaruntime.CapabilityFacts{
		ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true,
		AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true,
	}
	validation, err := runtimeRepository.RecordValidation(ctx, actor, mediaruntime.ValidationInput{
		ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity,
		Status: "ok", ArtifactDigest: SyntheticMediaRuntimeArtifactDigest, Facts: facts,
	})
	if err != nil {
		return Schema54Fixture{}, fmt.Errorf("validate schema54 media runtime: %w", err)
	}
	snapshot, err := runtimeRepository.Activate(ctx, actor, mediaruntime.ActivateInput{
		ExpectedGeneration: expectedRuntimeGeneration, ProfileID: profile.ProfileID, ValidationID: validation.ValidationID,
		Reason: "schema54 integration fixture",
	})
	if err != nil {
		return Schema54Fixture{}, fmt.Errorf("activate schema54 media runtime: %w", err)
	}
	return Schema54Fixture{
		LibraryID: libraryID, OriginalStoreID: originalStoreID, DerivativeStoreID: derivativeStoreID,
		Actor:             Schema54Actor{UserID: userID, SessionID: sessionID, CSRFHash: csrfHash, RequestID: "schema54.policy." + suffix},
		RuntimeGeneration: snapshot.ActivationGeneration,
	}, nil
}

// Schema54Suffix returns a collision-resistant test suffix without exposing
// time handling in each caller.
func Schema54Suffix(prefix string) string {
	return fmt.Sprintf("%s-%x", strings.TrimSpace(prefix), time.Now().UnixNano())
}
