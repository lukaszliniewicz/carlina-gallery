package locationauthority

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

const maximumHistory = 50

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("location authority repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

func (r *Repository) Status(ctx context.Context, actor Actor, assetID string) (Status, error) {
	assetID, err := normalizeUUID(assetID)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	actor, err = normalizeActor(actor, false)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, fmt.Errorf("begin location authority status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	asset, err := authorizedAsset(ctx, tx, actor, assetID, false)
	if err != nil {
		return Status{}, err
	}
	status, err := readStatus(ctx, tx, assetID, asset.libraryID, asset.revisionID)
	if err != nil {
		return Status{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit location authority status: %w", err)
	}
	return status, nil
}

func (r *Repository) Apply(ctx context.Context, actor Actor, input Input) (status Status, resultErr error) {
	var digest string
	replayEligible := false
	defer func() {
		if resultErr == nil {
			return
		}
		if !replayEligible || !concurrency(resultErr) {
			return
		}
		replayed, found, err := r.recoverReplay(ctx, actor, input, digest)
		if err != nil {
			resultErr = err
			return
		}
		if found {
			status = replayed
			resultErr = nil
			return
		}
		resultErr = ErrGeneration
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
	input.IdempotencyKey, err = normalizeKey(input.IdempotencyKey)
	if err != nil {
		return Status{}, ErrInvalidInput
	}
	if input.Operation == OperationRestore {
		input.RestoreAuthorityRevisionID, err = normalizeUUID(input.RestoreAuthorityRevisionID)
		if err != nil {
			return Status{}, ErrInvalidInput
		}
	}
	input.Latitude = canonicalCoordinate(input.Latitude)
	input.Longitude = canonicalCoordinate(input.Longitude)
	if input.ExpectedGeneration < 0 || !validOperation(input) {
		return Status{}, ErrInvalidInput
	}
	digest = commandDigest(input)
	replayEligible = true
	return database.Retry(ctx, func() (Status, error) {
		return r.applyOnce(ctx, actor, input, digest)
	})
}

func (r *Repository) applyOnce(ctx context.Context, actor Actor, input Input, digest string) (status Status, err error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, fmt.Errorf("begin location authority command: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	pre, err := authorizedAsset(ctx, tx, actor, input.AssetID, false)
	if err != nil {
		return Status{}, err
	}
	binding, err := access.LockAssetSourceBinding(ctx, tx, input.AssetID, pre.libraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return Status{}, ErrNotFound
	}
	if err != nil {
		return Status{}, fmt.Errorf("lock location source binding: %w", err)
	}
	if err = lockLibrary(ctx, tx, pre.libraryID); err != nil {
		return Status{}, err
	}
	state, err := lockState(ctx, tx, input.AssetID, pre.libraryID)
	if err != nil {
		return Status{}, err
	}
	asset, err := authorizedAsset(ctx, tx, actor, input.AssetID, true)
	if err != nil {
		return Status{}, err
	}
	if err = access.LockCurrentAssetSourceAuthority(ctx, tx, input.AssetID, asset.libraryID, binding); err != nil {
		if errors.Is(err, access.ErrSourceAuthorityLost) {
			return Status{}, ErrNotFound
		}
		return Status{}, fmt.Errorf("revalidate location source authority: %w", err)
	}
	if asset.revisionID != input.RevisionID {
		return Status{}, ErrRevision
	}
	replay, err := readReplay(ctx, tx, input.AssetID, actor.UserID, input.IdempotencyKey)
	if err != nil {
		return Status{}, err
	}
	if replay.found {
		if replay.digest != digest {
			return Status{}, ErrReplayConflict
		}
		status, err = readStatus(ctx, tx, input.AssetID, asset.libraryID, asset.revisionID)
		if err != nil {
			return Status{}, err
		}
		status.Replayed = true
		if err = tx.Commit(ctx); err != nil {
			return Status{}, classifyCommit(err)
		}
		return status, nil
	}
	if state.generation != input.ExpectedGeneration {
		return Status{}, ErrGeneration
	}
	mode, policy, manual := coordinateValues(input)
	var restores any
	if input.Operation == OperationRestore {
		restore, err := restoreTarget(ctx, tx, input.RestoreAuthorityRevisionID, input.AssetID, asset.libraryID)
		if err != nil {
			return Status{}, err
		}
		mode, policy, manual = restore.mode, restore.policy, restore.manual
		restores = input.RestoreAuthorityRevisionID
	}
	newGeneration := state.generation + 1
	var supersedes any
	if state.headID != "" {
		supersedes = state.headID
	}
	var authorityID string
	err = tx.QueryRow(ctx, `INSERT INTO carlina.asset_location_authority_revisions(asset_id,library_id,generation,operation,coordinate_mode,manual_point,release_policy,observed_revision_id,supersedes_authority_revision_id,restores_authority_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3,$4,$5,CASE WHEN $6::double precision IS NULL THEN NULL ELSE ST_SetSRID(ST_MakePoint($7,$6),4326) END,$8,$9::uuid,$10::uuid,$11::uuid,$12::uuid,$13::uuid,$14,$15,$16) RETURNING authority_revision_id::text`, input.AssetID, asset.libraryID, newGeneration, string(input.Operation), string(mode), nullableLatitude(manual), nullableLongitude(manual), string(policy), input.RevisionID, supersedes, restores, actor.UserID, actor.SessionID, actor.RequestID, input.IdempotencyKey, digest).Scan(&authorityID)
	if err != nil {
		return Status{}, fmt.Errorf("append location authority: %w", err)
	}
	result, err := tx.Exec(ctx, `UPDATE carlina.asset_location_authority_states SET generation=$3,head_authority_revision_id=$4::uuid,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND library_id=$2::uuid AND generation=$5`, input.AssetID, asset.libraryID, newGeneration, authorityID, state.generation)
	if err != nil {
		return Status{}, classifyMutation(err)
	}
	if result.RowsAffected() != 1 {
		return Status{}, ErrGeneration
	}
	if err = Refresh(ctx, tx, input.AssetID, asset.libraryID, asset.revisionID); err != nil {
		return Status{}, err
	}
	if err = insertAudit(ctx, tx, actor, asset.libraryID, input.AssetID, authorityID, newGeneration, input.Operation, policy); err != nil {
		return Status{}, err
	}
	status, err = readStatus(ctx, tx, input.AssetID, asset.libraryID, asset.revisionID)
	if err != nil {
		return Status{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Status{}, classifyCommit(err)
	}
	return status, nil
}

// PublishEXIFFact is called inside the existing inspection publication
// transaction. A nil point represents no observation and never changes history.
func PublishEXIFFact(ctx context.Context, tx pgx.Tx, assetID, libraryID, revisionID, sourceRevision string, point *Point) error {
	if _, err := normalizeUUID(assetID); err != nil {
		return ErrInvalidInput
	}
	if _, err := normalizeUUID(libraryID); err != nil {
		return ErrInvalidInput
	}
	if _, err := normalizeUUID(revisionID); err != nil {
		return ErrInvalidInput
	}
	if !regexp.MustCompile(`^[a-z][a-z0-9._:-]{0,199}$`).MatchString(sourceRevision) {
		return ErrInvalidInput
	}
	if point != nil && !validPoint(*point) {
		return ErrInvalidInput
	}
	if point != nil {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.asset_revision_location_facts(revision_id,asset_id,library_id,source_revision,point) VALUES($1::uuid,$2::uuid,$3::uuid,$4,ST_SetSRID(ST_MakePoint($6,$5),4326)) ON CONFLICT(revision_id) DO NOTHING`, revisionID, assetID, libraryID, sourceRevision, point.Latitude, point.Longitude)
		if err != nil {
			return fmt.Errorf("append EXIF location fact: %w", err)
		}
	}
	return Refresh(ctx, tx, assetID, libraryID, revisionID)
}

type assetRow struct{ libraryID, revisionID string }
type stateRow struct {
	generation int64
	headID     string
}
type replayRow struct {
	found  bool
	digest string
}
type restoreRow struct {
	mode   CoordinateMode
	policy ReleasePolicy
	manual *Point
}

func authorizedAsset(ctx context.Context, tx pgx.Tx, actor Actor, assetID string, lock bool) (assetRow, error) {
	lockClause := ""
	if lock {
		lockClause = " FOR UPDATE OF asset"
	}
	var a assetRow
	var role string
	err := tx.QueryRow(ctx, `SELECT asset.library_id::text,asset.current_revision_id::text,membership.role FROM carlina.assets asset JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users gallery_user ON gallery_user.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=asset.library_id AND membership.user_id=session.user_id WHERE asset.asset_id=$1::uuid AND asset.state='active' AND revision.state='ready' AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=gallery_user.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND gallery_user.state='active' AND membership.state='active' AND `+access.CurrentAssetSourceVisibilitySQL+lockClause, assetID, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&a.libraryID, &a.revisionID, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return assetRow{}, ErrNotFound
	}
	if err != nil {
		return assetRow{}, fmt.Errorf("authorize location authority asset: %w", err)
	}
	if role != "owner" && role != "manager" {
		return assetRow{}, ErrAccessDenied
	}
	return a, nil
}
func lockLibrary(ctx context.Context, tx pgx.Tx, libraryID string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.places_result_library_states (library_id, cursor_epoch)
		VALUES ($1::uuid, 1) ON CONFLICT (library_id) DO NOTHING`, libraryID); err != nil {
		return fmt.Errorf("ensure location library epoch: %w", err)
	}
	var ignored int
	if err := tx.QueryRow(ctx, `SELECT cursor_epoch FROM carlina.places_result_library_states WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&ignored); errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return fmt.Errorf("lock location library epoch: %w", err)
	}
	return nil
}
func lockState(ctx context.Context, tx pgx.Tx, assetID, libraryID string) (stateRow, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.asset_location_authority_states(asset_id,library_id,generation) VALUES($1::uuid,$2::uuid,0) ON CONFLICT(asset_id) DO NOTHING`, assetID, libraryID); err != nil {
		return stateRow{}, fmt.Errorf("ensure location authority state: %w", err)
	}
	var s stateRow
	var head sql.NullString
	err := tx.QueryRow(ctx, `SELECT generation,head_authority_revision_id::text FROM carlina.asset_location_authority_states WHERE asset_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, assetID, libraryID).Scan(&s.generation, &head)
	if err != nil {
		return stateRow{}, fmt.Errorf("lock location authority state: %w", err)
	}
	if head.Valid {
		s.headID = head.String
	}
	return s, nil
}
func readReplay(ctx context.Context, tx pgx.Tx, assetID, userID, key string) (replayRow, error) {
	var digest string
	err := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.asset_location_authority_revisions WHERE asset_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, assetID, userID, key).Scan(&digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return replayRow{}, nil
	}
	if err != nil {
		return replayRow{}, fmt.Errorf("read location authority replay: %w", err)
	}
	return replayRow{true, digest}, nil
}
func restoreTarget(ctx context.Context, tx pgx.Tx, id, asset, library string) (restoreRow, error) {
	var row restoreRow
	var lat, lon sql.NullFloat64
	err := tx.QueryRow(ctx, `SELECT coordinate_mode,release_policy,ST_Y(manual_point),ST_X(manual_point) FROM carlina.asset_location_authority_revisions WHERE authority_revision_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid`, id, asset, library).Scan(&row.mode, &row.policy, &lat, &lon)
	if errors.Is(err, pgx.ErrNoRows) {
		return restoreRow{}, ErrInvalidInput
	}
	if err != nil {
		return restoreRow{}, fmt.Errorf("read location authority restore target: %w", err)
	}
	if lat.Valid && lon.Valid {
		row.manual = &Point{lat.Float64, lon.Float64}
	}
	return row, nil
}
func readStatus(ctx context.Context, tx pgx.Tx, assetID, libraryID, revisionID string) (Status, error) {
	s := Status{AssetID: assetID, RevisionID: revisionID, LibraryID: libraryID, CoordinateMode: CoordinateModeSource, ReleasePolicy: ReleaseExact, History: make([]AuthorityRevision, 0, maximumHistory)}
	var head sql.NullString
	var sourceLat, sourceLon, manualLat, manualLon, effectiveLat, effectiveLon sql.NullFloat64
	err := tx.QueryRow(ctx, `WITH source_fact AS(SELECT point FROM carlina.asset_revision_location_facts WHERE revision_id=$3::uuid), authority AS(SELECT revision.authority_revision_id,revision.coordinate_mode,revision.release_policy,revision.manual_point FROM carlina.asset_location_authority_states state JOIN carlina.asset_location_authority_revisions revision ON revision.authority_revision_id=state.head_authority_revision_id WHERE state.asset_id=$1::uuid AND state.library_id=$2::uuid) SELECT COALESCE((SELECT generation FROM carlina.asset_location_authority_states WHERE asset_id=$1::uuid AND library_id=$2::uuid),0), (SELECT authority_revision_id::text FROM authority), COALESCE((SELECT coordinate_mode FROM authority),'source'),COALESCE((SELECT release_policy FROM authority),'exact'),ST_Y((SELECT point FROM source_fact)),ST_X((SELECT point FROM source_fact)),ST_Y((SELECT manual_point FROM authority)),ST_X((SELECT manual_point FROM authority)),ST_Y(CASE WHEN COALESCE((SELECT coordinate_mode FROM authority),'source')='manual' THEN (SELECT manual_point FROM authority) ELSE (SELECT point FROM source_fact) END),ST_X(CASE WHEN COALESCE((SELECT coordinate_mode FROM authority),'source')='manual' THEN (SELECT manual_point FROM authority) ELSE (SELECT point FROM source_fact) END)`, assetID, libraryID, revisionID).Scan(&s.Generation, &head, &s.CoordinateMode, &s.ReleasePolicy, &sourceLat, &sourceLon, &manualLat, &manualLon, &effectiveLat, &effectiveLon)
	if err != nil {
		return Status{}, fmt.Errorf("read location authority status: %w", err)
	}
	if head.Valid {
		s.CurrentAuthorityRevisionID = &head.String
	}
	if sourceLat.Valid && sourceLon.Valid {
		s.Source = &Point{sourceLat.Float64, sourceLon.Float64}
	}
	if manualLat.Valid && manualLon.Valid {
		s.Manual = &Point{manualLat.Float64, manualLon.Float64}
	}
	if effectiveLat.Valid && effectiveLon.Valid {
		s.Effective = &Point{effectiveLat.Float64, effectiveLon.Float64}
	}
	rows, err := tx.Query(ctx, `SELECT revision.authority_revision_id::text,revision.generation,revision.operation,revision.coordinate_mode,revision.release_policy,revision.observed_revision_id::text,ST_Y(revision.manual_point),ST_X(revision.manual_point),gallery_user.display_name,revision.created_at FROM carlina.asset_location_authority_revisions revision JOIN carlina.users gallery_user ON gallery_user.user_id=revision.created_by_user_id WHERE revision.asset_id=$1::uuid AND revision.library_id=$2::uuid ORDER BY revision.generation DESC,revision.authority_revision_id DESC LIMIT $3`, assetID, libraryID, maximumHistory)
	if err != nil {
		return Status{}, fmt.Errorf("read location authority history: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h AuthorityRevision
		var lat, lon sql.NullFloat64
		if err := rows.Scan(&h.AuthorityRevisionID, &h.Generation, &h.Operation, &h.CoordinateMode, &h.ReleasePolicy, &h.ObservedRevisionID, &lat, &lon, &h.CreatedBy, &h.CreatedAt); err != nil {
			return Status{}, fmt.Errorf("scan location authority history: %w", err)
		}
		if lat.Valid && lon.Valid {
			h.Manual = &Point{lat.Float64, lon.Float64}
		}
		s.History = append(s.History, h)
	}
	if err := rows.Err(); err != nil {
		return Status{}, fmt.Errorf("iterate location authority history: %w", err)
	}
	return s, nil
}

// Refresh puts the place of a photo on the map for the version of its file that
// is now shown. It is needed whenever another version becomes the current one.
func Refresh(ctx context.Context, tx pgx.Tx, assetID, libraryID, revisionID string) error {
	var mode string
	var policy string
	var manualLat, manualLon, sourceLat, sourceLon sql.NullFloat64
	err := tx.QueryRow(ctx, `SELECT COALESCE(authority.coordinate_mode,'source'),COALESCE(authority.release_policy,'exact'),ST_Y(authority.manual_point),ST_X(authority.manual_point),ST_Y(fact.point),ST_X(fact.point) FROM carlina.assets asset LEFT JOIN carlina.asset_location_authority_states state ON state.asset_id=asset.asset_id AND state.library_id=asset.library_id LEFT JOIN carlina.asset_location_authority_revisions authority ON authority.authority_revision_id=state.head_authority_revision_id LEFT JOIN carlina.asset_revision_location_facts fact ON fact.revision_id=$3::uuid AND fact.asset_id=asset.asset_id AND fact.library_id=asset.library_id WHERE asset.asset_id=$1::uuid AND asset.library_id=$2::uuid AND asset.current_revision_id=$3::uuid`, assetID, libraryID, revisionID).Scan(&mode, &policy, &manualLat, &manualLon, &sourceLat, &sourceLon)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve effective location: %w", err)
	}
	var lat, lon sql.NullFloat64
	if policy != "hidden" {
		if mode == string(CoordinateModeManual) {
			lat, lon = manualLat, manualLon
		} else {
			lat, lon = sourceLat, sourceLon
		}
	}
	var prior int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(max(location_revision),0) FROM carlina.asset_locations WHERE asset_id=$1::uuid AND library_id=$2::uuid`, assetID, libraryID).Scan(&prior); err != nil {
		return fmt.Errorf("read prior location projection: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM carlina.asset_locations WHERE asset_id=$1::uuid AND library_id=$2::uuid`, assetID, libraryID); err != nil {
		return fmt.Errorf("clear effective location projection: %w", err)
	}
	if !lat.Valid || !lon.Valid {
		return nil
	}
	source := "exif"
	sourceRevision := "exif-location-v1"
	if mode == string(CoordinateModeManual) {
		source = "manual"
		sourceRevision = "location-authority-v1"
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO carlina.asset_locations (revision_id, asset_id, library_id, source, source_revision, point, release_policy, location_revision, place_id)
		SELECT $1::uuid, $2::uuid, $3::uuid, $4, $5, location.point, location.release_policy, $9, `+placenames.PhotoPlaceSQL+`
		FROM (SELECT ST_SetSRID(ST_MakePoint($7, $6), 4326) AS point, $8::text AS release_policy) AS location`, revisionID, assetID, libraryID, source, sourceRevision, lat.Float64, lon.Float64, policy, prior+1)
	if err != nil {
		return fmt.Errorf("publish effective location projection: %w", err)
	}
	return nil
}
func insertAudit(ctx context.Context, tx pgx.Tx, actor Actor, library, asset, authority string, generation int64, op Operation, policy ReleasePolicy) error {
	details, err := json.Marshal(map[string]any{
		"generation": generation, "operation": string(op), "release_policy": string(policy), "authority_revision_id": authority,
	})
	if err != nil || len(details) > 4096 {
		return ErrInvalidInput
	}
	eventType := "asset_location_authority.set"
	if op == OperationSource {
		eventType = "asset_location_authority.source"
	} else if op == OperationRestore {
		eventType = "asset_location_authority.restored"
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'asset_location_authority',$5,'success',$6,$7::jsonb)`, actor.UserID, actor.SessionID, library, eventType, asset, actor.RequestID, details)
	if err != nil {
		return fmt.Errorf("append location authority audit: %w", err)
	}
	return nil
}
func (r *Repository) recoverReplay(ctx context.Context, actor Actor, input Input, digest string) (Status, bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, false, fmt.Errorf("begin location authority replay recovery: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	a, err := authorizedAsset(ctx, tx, actor, input.AssetID, false)
	if err != nil {
		return Status{}, false, err
	}
	if a.revisionID != input.RevisionID {
		return Status{}, false, ErrRevision
	}
	replay, err := readReplay(ctx, tx, input.AssetID, actor.UserID, input.IdempotencyKey)
	if err != nil {
		return Status{}, false, err
	}
	if !replay.found {
		_ = tx.Commit(ctx)
		return Status{}, false, nil
	}
	if replay.digest != digest {
		return Status{}, false, ErrReplayConflict
	}
	s, err := readStatus(ctx, tx, input.AssetID, a.libraryID, a.revisionID)
	if err != nil {
		return Status{}, false, err
	}
	s.Replayed = true
	if err = tx.Commit(ctx); err != nil {
		return Status{}, false, err
	}
	return s, true, nil
}
func normalizeUUID(v string) (string, error) {
	v = strings.ToLower(strings.TrimSpace(v))
	if !uuidPattern.MatchString(v) {
		return "", ErrInvalidInput
	}
	return v, nil
}
func normalizeActor(a Actor, unsafe bool) (Actor, error) {
	var err error
	a.UserID, err = normalizeUUID(a.UserID)
	if err != nil {
		return Actor{}, err
	}
	a.SessionID, err = normalizeUUID(a.SessionID)
	if err != nil {
		return Actor{}, err
	}
	a.CSRFHash = strings.ToLower(strings.TrimSpace(a.CSRFHash))
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a.CSRFHash) {
		return Actor{}, ErrInvalidInput
	}
	a.RequestID = strings.TrimSpace(a.RequestID)
	if unsafe && !requestIDPattern.MatchString(a.RequestID) {
		return Actor{}, ErrInvalidInput
	}
	return a, nil
}
func normalizeKey(v string) (string, error) {
	v = strings.TrimSpace(v)
	if len(v) == 0 || len(v) > 512 || strings.ContainsAny(v, "\x00\r\n\t") {
		return "", ErrInvalidInput
	}
	return v, nil
}
func validPoint(p Point) bool {
	return !math.IsNaN(p.Latitude) && !math.IsInf(p.Latitude, 0) && !math.IsNaN(p.Longitude) && !math.IsInf(p.Longitude, 0) && p.Latitude >= -90 && p.Latitude <= 90 && p.Longitude >= -180 && p.Longitude <= 180
}
func validOperation(i Input) bool {
	switch i.Operation {
	case OperationSet:
		return i.Latitude != nil && i.Longitude != nil && validPoint(Point{*i.Latitude, *i.Longitude}) && i.RestoreAuthorityRevisionID == "" && (i.ReleasePolicy == ReleaseExact || i.ReleasePolicy == ReleaseCoarse || i.ReleasePolicy == ReleaseHidden)
	case OperationSource:
		return i.Latitude == nil && i.Longitude == nil && i.RestoreAuthorityRevisionID == "" && (i.ReleasePolicy == ReleaseExact || i.ReleasePolicy == ReleaseCoarse || i.ReleasePolicy == ReleaseHidden)
	case OperationRestore:
		_, err := normalizeUUID(i.RestoreAuthorityRevisionID)
		return err == nil && i.Latitude == nil && i.Longitude == nil && i.ReleasePolicy == ""
	}
	return false
}
func coordinateValues(i Input) (CoordinateMode, ReleasePolicy, *Point) {
	if i.Operation == OperationSet {
		return CoordinateModeManual, i.ReleasePolicy, &Point{*i.Latitude, *i.Longitude}
	}
	return CoordinateModeSource, i.ReleasePolicy, nil
}
func nullableLatitude(p *Point) any {
	if p == nil {
		return nil
	}
	return p.Latitude
}
func nullableLongitude(p *Point) any {
	if p == nil {
		return nil
	}
	return p.Longitude
}
func canonicalCoordinate(value *float64) *float64 {
	if value == nil || *value != 0 {
		return value
	}
	zero := float64(0)
	return &zero
}
func commandDigest(i Input) string {
	lat, lon := "", ""
	if i.Latitude != nil {
		lat = fmt.Sprintf("%.12g", *i.Latitude)
	}
	if i.Longitude != nil {
		lon = fmt.Sprintf("%.12g", *i.Longitude)
	}
	s := fmt.Sprintf("asset=%s\x00revision=%s\x00generation=%d\x00operation=%s\x00latitude=%s\x00longitude=%s\x00release=%s\x00restore=%s", i.AssetID, i.RevisionID, i.ExpectedGeneration, i.Operation, lat, lon, i.ReleasePolicy, i.RestoreAuthorityRevisionID)
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}
func concurrency(err error) bool {
	if errors.Is(err, ErrGeneration) || database.IsTransactionConflict(err) {
		return true
	}
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// The classifiers keep the cause in the chain, so that Retry can see a
// cancelled transaction. Apply reports the bare sentinel afterwards.
func classifyMutation(err error) error {
	if concurrency(err) {
		return fmt.Errorf("%w: %w", ErrGeneration, err)
	}
	return fmt.Errorf("advance location authority state: %w", err)
}

func classifyCommit(err error) error {
	if database.IsTransactionConflict(err) {
		return fmt.Errorf("%w: %w", ErrGeneration, err)
	}
	return fmt.Errorf("commit location authority: %w", err)
}
