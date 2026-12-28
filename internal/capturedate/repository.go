package capturedate

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

var (
	uuidPattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	hexPattern       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

const (
	dateLayout            = "2006-01-02T15:04:05"
	maximumHistory        = 50
	maximumIdempotencyKey = 512
	correctionAuthority   = "user correction"
	correctionRuleVersion = "capture-date-correction-v1"
)

// Repository owns only the correction authority. It intentionally does not
// write media revisions or any of the immutable capture-date fact tables.
type Repository struct {
	pool *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("capture date correction repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

func (repository *Repository) Status(ctx context.Context, actor Actor, assetID string) (Status, error) {
	assetID, err := normalizeUUID(assetID)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	actor, err = normalizeActor(actor, false)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, fmt.Errorf("begin capture date correction status: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck

	asset, err := authorizedAsset(ctx, transaction, actor, assetID, false)
	if err != nil {
		return Status{}, err
	}
	status, err := readStatus(ctx, transaction, assetID, asset.libraryID, asset.revisionID)
	if err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit capture date correction status: %w", err)
	}
	return status, nil
}

func (repository *Repository) Apply(ctx context.Context, actor Actor, input Input) (status Status, resultErr error) {
	var replayDigest string
	replayEligible := false
	defer func() {
		if resultErr == nil {
			return
		}
		classified := classifyApplyError(resultErr)
		if !replayEligible || !isApplyConcurrencyError(resultErr) {
			resultErr = classified
			return
		}
		replayed, found, replayErr := repository.recoverReplay(ctx, actor, input, replayDigest)
		if replayErr != nil {
			resultErr = replayErr
			return
		}
		if found {
			status, resultErr = replayed, nil
			return
		}
		resultErr = classified
	}()
	var err error
	input.AssetID, err = normalizeUUID(input.AssetID)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	input.RevisionID, err = normalizeUUID(input.RevisionID)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	actor, err = normalizeActor(actor, true)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	input.IdempotencyKey, err = normalizeIdempotencyKey(input.IdempotencyKey)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	if input.ExpectedGeneration < 0 {
		return Status{}, ErrInvalidInput
	}
	if input.Operation != OperationSet && input.Operation != OperationClear && input.Operation != OperationRestore {
		return Status{}, ErrInvalidInput
	}
	if input.Operation == OperationSet {
		if input.CorrectionRevisionID != "" || input.OffsetMinutes < -840 || input.OffsetMinutes > 840 {
			return Status{}, ErrInvalidInput
		}
	} else if input.Operation == OperationClear {
		if input.CapturedLocal != "" || input.OffsetMinutes != 0 || input.CorrectionRevisionID != "" {
			return Status{}, ErrInvalidInput
		}
	} else {
		input.CorrectionRevisionID, err = normalizeUUID(input.CorrectionRevisionID)
		if err != nil || input.CapturedLocal != "" || input.OffsetMinutes != 0 {
			return Status{}, ErrInvalidInput
		}
	}
	local, resolved, err := deriveInstant(input.CapturedLocal, input.OffsetMinutes, input.Operation)
	if err != nil {
		return Status{}, err
	}
	digest := commandDigest(input)
	replayDigest, replayEligible = digest, true
	return database.Retry(ctx, func() (Status, error) {
		return repository.applyOnce(ctx, actor, input, local, resolved, digest)
	})
}

func (repository *Repository) applyOnce(ctx context.Context, actor Actor, input Input, local, resolved time.Time, digest string) (Status, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, fmt.Errorf("begin capture date correction: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	asset, err := authorizedAsset(ctx, transaction, actor, input.AssetID, false)
	if err != nil {
		return Status{}, err
	}
	if err := lockLibraryEpoch(ctx, transaction, asset.libraryID); err != nil {
		return Status{}, err
	}
	state, err := lockAssetState(ctx, transaction, input.AssetID, asset.libraryID)
	if err != nil {
		return Status{}, err
	}
	// The current revision and source visibility are checked again after all
	// mutation locks are held. This closes the rescan/revision replacement race.
	asset, err = authorizedAsset(ctx, transaction, actor, input.AssetID, true)
	if err != nil {
		return Status{}, err
	}
	if asset.revisionID != input.RevisionID {
		return Status{}, ErrRevision
	}

	existing, err := readReplay(ctx, transaction, input.AssetID, actor.UserID, input.IdempotencyKey)
	if err != nil {
		return Status{}, err
	}
	if existing.found {
		if existing.digest != digest {
			return Status{}, ErrReplayConflict
		}
		status, err := readStatus(ctx, transaction, input.AssetID, asset.libraryID, asset.revisionID)
		if err != nil {
			return Status{}, err
		}
		status.Replayed = true
		if err := transaction.Commit(ctx); err != nil {
			return Status{}, fmt.Errorf("commit capture date correction: %w", err)
		}
		return status, nil
	}
	if state.generation != input.ExpectedGeneration {
		return Status{}, ErrGeneration
	}
	var restore *correctionValues
	if input.Operation == OperationRestore {
		restore, err = readRestoreTarget(ctx, transaction, input.CorrectionRevisionID, input.AssetID, asset.libraryID)
		if err != nil {
			return Status{}, err
		}
		local, resolved, input.OffsetMinutes = restore.local, restore.resolved, int(restore.offset)
	}
	newGeneration := state.generation + 1
	var correctionID string
	var supersedes any
	if state.headID != "" {
		supersedes = state.headID
	}
	var restores any
	if input.Operation == OperationRestore {
		restores = input.CorrectionRevisionID
	}
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.capture_date_correction_revisions (
			asset_id, library_id, generation, operation, observed_revision_id,
			captured_local, resolved_at, offset_minutes, authority, rule_version,
			supersedes_revision_id, restores_revision_id, created_by_user_id,
			created_by_session_id, request_id, idempotency_key, command_sha256
		) VALUES ($1::uuid, $2::uuid, $3, $4, $5::uuid, $6::timestamp,
			$7::timestamptz, $8, $9, $10, $11::uuid, $12::uuid,
			$13::uuid, $14::uuid, $15, $16, $17)
		RETURNING correction_revision_id::text`, input.AssetID, asset.libraryID, newGeneration,
		string(input.Operation), input.RevisionID, nullableTime(local), nullableTime(resolved), nullableOffset(input.OffsetMinutes, input.Operation),
		correctionAuthority, correctionRuleVersion, supersedes, restores, actor.UserID, actor.SessionID,
		actor.RequestID, input.IdempotencyKey, digest).Scan(&correctionID)
	if err != nil {
		return Status{}, fmt.Errorf("append capture date correction: %w", err)
	}
	active := any(nil)
	if input.Operation != OperationClear {
		active = correctionID
	}
	stateResult, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_date_correction_states
		SET generation = $3, head_correction_revision_id = $4::uuid,
			active_correction_revision_id = $5::uuid, updated_at = clock_timestamp()
		WHERE asset_id = $1::uuid AND library_id = $2::uuid AND generation = $6`,
		input.AssetID, asset.libraryID, newGeneration, correctionID, active, state.generation)
	if err != nil {
		return Status{}, fmt.Errorf("advance capture date correction state: %w", err)
	}
	if stateResult.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	epochResult, err := transaction.Exec(ctx, `
		UPDATE carlina.capture_date_correction_library_states
		SET generation = generation + 1, updated_at = clock_timestamp()
		WHERE library_id = $1::uuid`, asset.libraryID)
	if err != nil {
		return Status{}, fmt.Errorf("advance capture date correction library epoch: %w", err)
	}
	if epochResult.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	if err := photos.Refresh(ctx, transaction, []string{input.AssetID}); err != nil {
		return Status{}, err
	}
	eventType := "capture_date_correction.set"
	if input.Operation == OperationClear {
		eventType = "capture_date_correction.cleared"
	} else if input.Operation == OperationRestore {
		eventType = "capture_date_correction.restored"
	}
	if err := insertAudit(ctx, transaction, actor, asset.libraryID, eventType, input.AssetID,
		map[string]any{"generation": newGeneration, "operation": string(input.Operation), "correction_revision_id": correctionID}); err != nil {
		return Status{}, err
	}
	status, err := readStatus(ctx, transaction, input.AssetID, asset.libraryID, asset.revisionID)
	if err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit capture date correction: %w", err)
	}
	return status, nil
}

// recoverReplay opens a fresh snapshot after a concurrent transaction has
// committed. It repeats every authority and current-revision fence before it
// treats an identical idempotency key as success; the failed serializable
// transaction's snapshot cannot safely make that decision.
func (repository *Repository) recoverReplay(ctx context.Context, actor Actor, input Input, digest string) (Status, bool, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, false, fmt.Errorf("begin capture date correction replay recovery: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	asset, err := authorizedAsset(ctx, transaction, actor, input.AssetID, false)
	if err != nil {
		return Status{}, false, err
	}
	if asset.revisionID != input.RevisionID {
		return Status{}, false, ErrRevision
	}
	replay, err := readReplay(ctx, transaction, input.AssetID, actor.UserID, input.IdempotencyKey)
	if err != nil {
		return Status{}, false, err
	}
	if !replay.found {
		if err := transaction.Commit(ctx); err != nil {
			return Status{}, false, fmt.Errorf("commit capture date correction replay recovery: %w", err)
		}
		return Status{}, false, nil
	}
	if replay.digest != digest {
		return Status{}, false, ErrReplayConflict
	}
	status, err := readStatus(ctx, transaction, input.AssetID, asset.libraryID, asset.revisionID)
	if err != nil {
		return Status{}, false, err
	}
	status.Replayed = true
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, false, fmt.Errorf("commit capture date correction replay recovery: %w", err)
	}
	return status, true, nil
}

type assetRow struct {
	libraryID  string
	revisionID string
}

type correctionState struct {
	generation int64
	headID     string
}

func authorizedAsset(ctx context.Context, transaction pgx.Tx, actor Actor, assetID string, lock bool) (assetRow, error) {
	lockClause := ""
	if lock {
		lockClause = " FOR UPDATE OF asset"
	}
	var result assetRow
	var role string
	err := transaction.QueryRow(ctx, `
		SELECT asset.library_id::text, asset.current_revision_id::text, membership.role
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS current_revision
		  ON current_revision.asset_id = asset.asset_id
		 AND current_revision.revision_id = asset.current_revision_id
		 AND current_revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = current_revision.blob_id
		 AND current_revision_blob.library_id = current_revision.library_id
		JOIN carlina.sessions AS session
		  ON session.session_id = $2::uuid AND session.user_id = $3::uuid
		JOIN carlina.users AS gallery_user ON gallery_user.user_id = session.user_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id AND membership.user_id = session.user_id
		WHERE asset.asset_id = $1::uuid
		  AND asset.state = 'active' AND current_revision.state = 'ready'
		  AND session.csrf_hash = $4
		  AND session.revoked_at IS NULL
		  AND session.auth_revision = gallery_user.auth_revision
		  AND session.idle_expires_at > clock_timestamp()
		  AND session.absolute_expires_at > clock_timestamp()
		  AND gallery_user.state = 'active'
		  AND membership.state = 'active'
		  AND `+access.CurrentAssetSourceVisibilitySQL+lockClause,
		assetID, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&result.libraryID, &result.revisionID, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return assetRow{}, ErrNotFound
	}
	if err != nil {
		return assetRow{}, fmt.Errorf("authorize capture date correction asset: %w", err)
	}
	if role != "owner" && role != "manager" {
		return assetRow{}, ErrAccessDenied
	}
	return result, nil
}

func lockLibraryEpoch(ctx context.Context, transaction pgx.Tx, libraryID string) error {
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_date_correction_library_states (library_id, generation)
		VALUES ($1::uuid, 0) ON CONFLICT (library_id) DO NOTHING`, libraryID); err != nil {
		return fmt.Errorf("ensure capture date correction library state: %w", err)
	}
	if err := transaction.QueryRow(ctx, `
		SELECT generation FROM carlina.capture_date_correction_library_states
		WHERE library_id = $1::uuid FOR UPDATE`, libraryID).Scan(new(int64)); err != nil {
		return fmt.Errorf("lock capture date correction library state: %w", err)
	}
	return nil
}

func lockAssetState(ctx context.Context, transaction pgx.Tx, assetID, libraryID string) (correctionState, error) {
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.capture_date_correction_states (asset_id, library_id, generation)
		VALUES ($1::uuid, $2::uuid, 0) ON CONFLICT (asset_id) DO NOTHING`, assetID, libraryID); err != nil {
		return correctionState{}, fmt.Errorf("ensure capture date correction state: %w", err)
	}
	var state correctionState
	var head sql.NullString
	if err := transaction.QueryRow(ctx, `
		SELECT generation, head_correction_revision_id::text
		FROM carlina.capture_date_correction_states
		WHERE asset_id = $1::uuid AND library_id = $2::uuid FOR UPDATE`, assetID, libraryID).Scan(&state.generation, &head); err != nil {
		return correctionState{}, fmt.Errorf("lock capture date correction state: %w", err)
	}
	if head.Valid {
		state.headID = head.String
	}
	return state, nil
}

type replayRow struct {
	found  bool
	digest string
}

func readReplay(ctx context.Context, transaction pgx.Tx, assetID, userID, key string) (replayRow, error) {
	var digest sql.NullString
	err := transaction.QueryRow(ctx, `
		SELECT command_sha256 FROM carlina.capture_date_correction_revisions
		WHERE asset_id = $1::uuid AND created_by_user_id = $2::uuid AND idempotency_key = $3`, assetID, userID, key).Scan(&digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return replayRow{}, nil
	}
	if err != nil {
		return replayRow{}, fmt.Errorf("read capture date correction replay: %w", err)
	}
	return replayRow{found: true, digest: digest.String}, nil
}

type correctionValues struct {
	local    time.Time
	resolved time.Time
	offset   int16
}

func readRestoreTarget(ctx context.Context, transaction pgx.Tx, correctionID, assetID, libraryID string) (*correctionValues, error) {
	var target correctionValues
	var operation string
	if err := transaction.QueryRow(ctx, `
		SELECT operation, captured_local, resolved_at, offset_minutes
		FROM carlina.capture_date_correction_revisions
		WHERE correction_revision_id = $1::uuid AND asset_id = $2::uuid AND library_id = $3::uuid`,
		correctionID, assetID, libraryID).Scan(&operation, &target.local, &target.resolved, &target.offset); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalidInput
	} else if err != nil {
		return nil, fmt.Errorf("read capture date correction restore target: %w", err)
	} else if operation != string(OperationSet) && operation != string(OperationRestore) {
		return nil, ErrInvalidInput
	}
	return &target, nil
}

func readStatus(ctx context.Context, transaction pgx.Tx, assetID, libraryID, revisionID string) (Status, error) {
	status := Status{AssetID: assetID, RevisionID: revisionID, History: make([]Correction, 0, maximumHistory)}
	var activeID sql.NullString
	var generation int64
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(state.generation, 0), state.active_correction_revision_id::text
		FROM carlina.assets AS asset
		LEFT JOIN carlina.capture_date_correction_states AS state
		  ON state.asset_id = asset.asset_id AND state.library_id = asset.library_id
		WHERE asset.asset_id = $1::uuid AND asset.library_id = $2::uuid`, assetID, libraryID).Scan(&generation, &activeID); err != nil {
		return Status{}, fmt.Errorf("read capture date correction state: %w", err)
	}
	status.Generation = generation
	rows, err := transaction.Query(ctx, `
		SELECT correction.correction_revision_id::text, correction.generation,
			correction.operation, correction.observed_revision_id::text,
			correction.captured_local, correction.resolved_at, correction.offset_minutes,
			correction.created_at, creator.display_name
		FROM carlina.capture_date_correction_revisions AS correction
		JOIN carlina.users AS creator ON creator.user_id = correction.created_by_user_id
		WHERE correction.asset_id = $1::uuid AND correction.library_id = $2::uuid
		ORDER BY correction.generation DESC
		LIMIT $3`, assetID, libraryID, maximumHistory)
	if err != nil {
		return Status{}, fmt.Errorf("read capture date correction history: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		correction, err := scanCorrection(rows)
		if err != nil {
			return Status{}, fmt.Errorf("scan capture date correction history: %w", err)
		}
		status.History = append(status.History, correction)
	}
	if err := rows.Err(); err != nil {
		return Status{}, fmt.Errorf("iterate capture date correction history: %w", err)
	}
	if activeID.Valid {
		for index := range status.History {
			if status.History[index].CorrectionRevisionID == activeID.String {
				active := status.History[index]
				status.Active = &active
				break
			}
		}
	}
	return status, nil
}

type rowScanner interface{ Scan(...any) error }

func scanCorrection(row rowScanner) (Correction, error) {
	var correction Correction
	var operation string
	var local sql.NullTime
	var resolved sql.NullTime
	var offset sql.NullInt16
	if err := row.Scan(&correction.CorrectionRevisionID, &correction.Generation, &operation,
		&correction.ObservedRevisionID, &local, &resolved, &offset, &correction.CreatedAt, &correction.CreatedBy); err != nil {
		return Correction{}, err
	}
	correction.Operation = Operation(operation)
	if local.Valid {
		value := local.Time.Format(dateLayout)
		correction.CapturedLocal = &value
	}
	if resolved.Valid {
		value := resolved.Time.UTC()
		correction.CapturedAt = &value
	}
	if offset.Valid {
		value := offset.Int16
		correction.OffsetMinutes = &value
	}
	return correction, nil
}

func insertAudit(ctx context.Context, transaction pgx.Tx, actor Actor, libraryID, eventType, assetID string, details map[string]any) error {
	document, err := json.Marshal(details)
	if err != nil || len(document) > 4096 {
		return ErrInvalidInput
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, actor_session_id, library_id, event_type, subject_type,
			subject_id, outcome, request_id, details
		) VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'asset_capture_date_correction',
			$5, 'success', $6, $7::jsonb)`, actor.UserID, actor.SessionID, libraryID,
		eventType, assetID, actor.RequestID, document); err != nil {
		return fmt.Errorf("append capture date correction audit: %w", err)
	}
	return nil
}

func normalizeUUID(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !uuidPattern.MatchString(value) {
		return "", ErrInvalidInput
	}
	return value, nil
}

func normalizeActor(actor Actor, requireRequestID bool) (Actor, error) {
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	actor.RequestID = strings.TrimSpace(actor.RequestID)
	if !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(actor.SessionID) || !hexPattern.MatchString(actor.CSRFHash) {
		return Actor{}, ErrInvalidInput
	}
	if requireRequestID && !requestIDPattern.MatchString(actor.RequestID) {
		return Actor{}, ErrInvalidInput
	}
	return actor, nil
}

func normalizeIdempotencyKey(value string) (string, error) {
	if !utf8.ValidString(value) || strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", ErrInvalidInput
	}
	value = strings.TrimSpace(value)
	if len(value) < 1 || len(value) > maximumIdempotencyKey {
		return "", ErrInvalidInput
	}
	return value, nil
}

func deriveInstant(local string, offset int, operation Operation) (time.Time, time.Time, error) {
	if operation != OperationSet {
		return time.Time{}, time.Time{}, nil
	}
	if local == "" || len(local) != len(dateLayout) {
		return time.Time{}, time.Time{}, ErrInvalidInput
	}
	parsed, err := time.ParseInLocation(dateLayout, local, time.FixedZone("capture", offset*60))
	if err != nil || parsed.Year() < 1 || parsed.Format(dateLayout) != local || offset < -840 || offset > 840 || (absInt(offset) == 840 && offset%60 != 0) {
		return time.Time{}, time.Time{}, ErrInvalidInput
	}
	localCivil := time.Date(parsed.Year(), parsed.Month(), parsed.Day(), parsed.Hour(), parsed.Minute(), parsed.Second(), 0, time.UTC)
	return localCivil, parsed.UTC(), nil
}

func commandDigest(input Input) string {
	canonical := fmt.Sprintf("asset=%s\x00revision=%s\x00generation=%d\x00operation=%s\x00local=%s\x00offset=%d\x00restore=%s",
		input.AssetID, input.RevisionID, input.ExpectedGeneration, input.Operation, input.CapturedLocal, input.OffsetMinutes, input.CorrectionRevisionID)
	digest := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(digest[:])
}

func nullableTime(value time.Time) any {
	if value.IsZero() {
		return nil
	}
	return value
}

func nullableOffset(value int, operation Operation) any {
	if operation == OperationClear {
		return nil
	}
	return value
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func classifyApplyError(err error) error {
	if err == nil || errors.Is(err, ErrGeneration) {
		return err
	}
	if isApplyConcurrencyError(err) {
		return ErrGeneration
	}
	return err
}

func isApplyConcurrencyError(err error) bool {
	if errors.Is(err, ErrGeneration) || database.IsTransactionConflict(err) {
		return true
	}
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
