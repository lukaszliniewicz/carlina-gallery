package preferences

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

// Repository is intentionally separate from tags: preferences are logical
// asset assertions and therefore survive a subsequent revision replacement.
type Repository struct{ pool *pgxpool.Pool }

const (
	serializationRetryBudget = 30 * time.Second
	serializationRetryBase   = 5 * time.Millisecond
	serializationRetryMax    = 100 * time.Millisecond
)

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("preferences repository requires a database")
	}
	return &Repository{pool}, nil
}

func (r *Repository) PreferenceStatus(ctx context.Context, actor Actor, assetID string) (PreferenceStatus, error) {
	var err error
	if assetID, err = normalizeUUID(assetID); err != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, false); err != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return PreferenceStatus{}, fmt.Errorf("begin preference status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	a, err := authorizeAsset(ctx, tx, actor, assetID, false)
	if err != nil {
		return PreferenceStatus{}, err
	}
	status, err := readStatus(ctx, tx, a, actor.UserID)
	if err != nil {
		return PreferenceStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return PreferenceStatus{}, fmt.Errorf("commit preference status: %w", err)
	}
	return status, nil
}

func (r *Repository) ApplyPreference(ctx context.Context, actor Actor, input PreferenceInput) (PreferenceStatus, error) {
	var err error
	if actor, err = normalizeActor(actor, true); err != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	if err = normalizeInput(&input); err != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	digest := preferenceDigest(input)
	retryCtx, cancel := serializationRetryContext(ctx)
	defer cancel()
	var last error
	for attempt := 0; ; attempt++ {
		status, err := r.applyOnce(retryCtx, actor, input, digest)
		if err == nil {
			return status, nil
		}
		if !database.IsTransactionConflict(err) {
			if ctx.Err() != nil {
				return PreferenceStatus{}, ctx.Err()
			}
			if retryCtx.Err() != nil && last != nil {
				return r.resolve(ctx, actor, input, digest, last)
			}
			return r.resolve(ctx, actor, input, digest, err)
		}
		last = err
		if ctx.Err() != nil {
			return PreferenceStatus{}, ctx.Err()
		}
		if err = waitSerializationRetry(retryCtx, attempt, digest); err != nil {
			if ctx.Err() != nil {
				return PreferenceStatus{}, ctx.Err()
			}
			return r.resolve(ctx, actor, input, digest, last)
		}
	}
}

func (r *Repository) applyOnce(ctx context.Context, actor Actor, in PreferenceInput, digest string) (PreferenceStatus, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return PreferenceStatus{}, fmt.Errorf("begin preference command: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Opaque preflight must precede source/binding locks. A viewer is allowed to
	// write only their own state; no role can target another user's preference.
	pre, err := authorizeAsset(ctx, tx, actor, in.AssetID, false)
	if err != nil {
		return PreferenceStatus{}, err
	}
	if pre.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, ErrRevision
	}
	binding, err := access.LockDerivativeSourceBinding(ctx, tx, in.AssetID, pre.libraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return PreferenceStatus{}, ErrNotFound
	}
	if err != nil {
		return PreferenceStatus{}, err
	}
	a, err := authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return PreferenceStatus{}, err
	}
	if a.libraryID != pre.libraryID {
		return PreferenceStatus{}, ErrNotFound
	}
	if a.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, ErrRevision
	}
	if err = lockAndRequireSource(ctx, tx, a, binding); err != nil {
		return PreferenceStatus{}, err
	}
	state, _, err := lockState(ctx, tx, a, actor.UserID, true)
	if err != nil {
		return PreferenceStatus{}, err
	}
	// State lock may wait behind another command, so check all browser and
	// source authority again before permitting even a replay response.
	a, err = authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return PreferenceStatus{}, err
	}
	if a.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, ErrRevision
	}
	if err = ensureSource(ctx, tx, a); err != nil {
		return PreferenceStatus{}, err
	}
	replay, err := readReplay(ctx, tx, a.assetID, actor.UserID, in.IdempotencyKey)
	if err != nil {
		return PreferenceStatus{}, err
	}
	if replay.found {
		if replay.digest != digest {
			return PreferenceStatus{}, ErrReplayConflict
		}
		st, err := readStatus(ctx, tx, a, actor.UserID)
		if err != nil {
			return PreferenceStatus{}, err
		}
		st.Replayed = true
		return st, tx.Commit(ctx)
	}
	if state.generation != in.ExpectedGeneration {
		return PreferenceStatus{}, ErrGeneration
	}
	favorite, rating := in.Favorite, in.Rating
	if in.Operation == Clear {
		favorite = false
		rating = nil
	}
	if in.Operation == Restore {
		favorite, rating, err = readRestore(ctx, tx, in.RestorePreferenceRevisionID, a, actor.UserID)
		if err != nil {
			return PreferenceStatus{}, err
		}
	}
	// Acquire the per-user per-library predicate epoch after replay and CAS.
	epoch, err := lockEpoch(ctx, tx, a.libraryID, actor.UserID)
	if err != nil {
		return PreferenceStatus{}, err
	}
	a, err = authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return PreferenceStatus{}, err
	}
	if a.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, ErrRevision
	}
	if err = ensureSource(ctx, tx, a); err != nil {
		return PreferenceStatus{}, err
	}
	revision, err := insertRevision(ctx, tx, in, actor, a, state, favorite, rating, digest)
	if err != nil {
		return PreferenceStatus{}, err
	}
	result, err := tx.Exec(ctx, `UPDATE carlina.asset_preference_states SET generation=$4,head_asset_preference_revision_id=$5::uuid,favorite=$6,rating=$7,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid AND generation=$3`, a.assetID, actor.UserID, state.generation, state.generation+1, revision, favorite, rating)
	if err != nil {
		return PreferenceStatus{}, fmt.Errorf("advance preference state: %w", err)
	}
	if result.RowsAffected() != 1 {
		return PreferenceStatus{}, ErrGeneration
	}
	result, err = tx.Exec(ctx, `UPDATE carlina.catalog_preference_projection_user_states SET generation=$3,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND user_id=$2::uuid AND generation=$4`, a.libraryID, actor.UserID, epoch+1, epoch)
	if err != nil {
		return PreferenceStatus{}, fmt.Errorf("advance preference projection epoch: %w", err)
	}
	if result.RowsAffected() != 1 {
		return PreferenceStatus{}, ErrGeneration
	}
	if err = insertAudit(ctx, tx, actor, a.libraryID, string(in.Operation), a.assetID, state.generation+1, epoch+1); err != nil {
		return PreferenceStatus{}, err
	}
	st, err := readStatus(ctx, tx, a, actor.UserID)
	if err != nil {
		return PreferenceStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return PreferenceStatus{}, fmt.Errorf("commit preference command: %w", err)
	}
	return st, nil
}

func (r *Repository) resolve(ctx context.Context, a Actor, in PreferenceInput, digest string, result error) (PreferenceStatus, error) {
	if !isConcurrency(result) {
		return PreferenceStatus{}, classify(result)
	}
	var found bool
	status, err := database.Retry(ctx, func() (status PreferenceStatus, err error) {
		status, found, err = r.recoverReplay(ctx, a, in, digest)
		return status, err
	})
	if err != nil {
		return PreferenceStatus{}, classify(err)
	}
	if found {
		return status, nil
	}
	return PreferenceStatus{}, classify(result)
}
func (r *Repository) recoverReplay(ctx context.Context, actor Actor, in PreferenceInput, digest string) (PreferenceStatus, bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return PreferenceStatus{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	pre, err := authorizeAsset(ctx, tx, actor, in.AssetID, false)
	if err != nil {
		return PreferenceStatus{}, false, err
	}
	if pre.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, false, ErrRevision
	}
	binding, err := access.LockDerivativeSourceBinding(ctx, tx, in.AssetID, pre.libraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return PreferenceStatus{}, false, ErrNotFound
	}
	if err != nil {
		return PreferenceStatus{}, false, err
	}
	a, err := authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return PreferenceStatus{}, false, err
	}
	if a.libraryID != pre.libraryID || a.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, false, ErrRevision
	}
	if err = lockAndRequireSource(ctx, tx, a, binding); err != nil {
		return PreferenceStatus{}, false, err
	}
	if _, found, err := lockState(ctx, tx, a, actor.UserID, false); err != nil {
		return PreferenceStatus{}, false, err
	} else if !found {
		return PreferenceStatus{}, false, tx.Commit(ctx)
	}
	a, err = authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if err != nil {
		return PreferenceStatus{}, false, err
	}
	if a.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, false, ErrRevision
	}
	if err = ensureSource(ctx, tx, a); err != nil {
		return PreferenceStatus{}, false, err
	}
	replay, err := readReplay(ctx, tx, a.assetID, actor.UserID, in.IdempotencyKey)
	if err != nil {
		return PreferenceStatus{}, false, err
	}
	if !replay.found {
		return PreferenceStatus{}, false, tx.Commit(ctx)
	}
	if replay.digest != digest {
		return PreferenceStatus{}, false, ErrReplayConflict
	}
	st, err := readStatus(ctx, tx, a, actor.UserID)
	if err != nil {
		return PreferenceStatus{}, false, err
	}
	st.Replayed = true
	return st, true, tx.Commit(ctx)
}

type assetRow struct{ assetID, revisionID, libraryID string }

func authorizeAsset(ctx context.Context, tx pgx.Tx, actor Actor, assetID string, lock bool) (assetRow, error) {
	clause := ""
	if lock {
		clause = " FOR UPDATE OF asset,current_revision,current_revision_blob FOR SHARE OF session,gallery_user,membership"
	}
	var a assetRow
	err := tx.QueryRow(ctx, `SELECT asset.asset_id::text,asset.current_revision_id::text,asset.library_id::text FROM carlina.assets asset JOIN carlina.asset_revisions current_revision ON current_revision.asset_id=asset.asset_id AND current_revision.revision_id=asset.current_revision_id AND current_revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=current_revision.blob_id AND current_revision_blob.library_id=current_revision.library_id JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users gallery_user ON gallery_user.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=asset.library_id AND membership.user_id=session.user_id WHERE asset.asset_id=$1::uuid AND asset.state='active' AND current_revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache','source') AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=gallery_user.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND gallery_user.state='active' AND membership.state='active' AND `+access.CurrentAssetSourceVisibilitySQL+clause, assetID, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&a.assetID, &a.revisionID, &a.libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return assetRow{}, ErrNotFound
	}
	if err != nil {
		return assetRow{}, fmt.Errorf("authorize preference asset: %w", err)
	}
	return a, nil
}
func lockAndRequireSource(ctx context.Context, tx pgx.Tx, a assetRow, binding string) error {
	if err := access.LockCurrentAssetSourceAuthority(ctx, tx, a.assetID, a.libraryID, binding); errors.Is(err, access.ErrSourceAuthorityLost) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return ensureSource(ctx, tx, a)
}
func ensureSource(ctx context.Context, tx pgx.Tx, a assetRow) error {
	if err := access.RequireCurrentAssetSourceAuthority(ctx, tx, a.assetID, a.libraryID); errors.Is(err, access.ErrSourceAuthorityLost) {
		return ErrNotFound
	} else {
		return err
	}
}

type preferenceState struct {
	generation int64
	headID     string
}

func lockState(ctx context.Context, tx pgx.Tx, a assetRow, user string, create bool) (preferenceState, bool, error) {
	if create {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.asset_preference_states(asset_id,library_id,scope_kind,scope_user_id,generation) VALUES($1::uuid,$2::uuid,'user',$3::uuid,0) ON CONFLICT(asset_id,scope_kind,scope_user_id) DO NOTHING`, a.assetID, a.libraryID, user); err != nil {
			return preferenceState{}, false, fmt.Errorf("ensure preference state: %w", err)
		}
	}
	var s preferenceState
	var head sql.NullString
	err := tx.QueryRow(ctx, `SELECT generation,head_asset_preference_revision_id::text FROM carlina.asset_preference_states WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid FOR UPDATE`, a.assetID, user).Scan(&s.generation, &head)
	if errors.Is(err, pgx.ErrNoRows) {
		return preferenceState{}, false, nil
	}
	if err != nil {
		return preferenceState{}, false, fmt.Errorf("lock preference state: %w", err)
	}
	if head.Valid {
		s.headID = head.String
	}
	return s, true, nil
}
func lockEpoch(ctx context.Context, tx pgx.Tx, library, user string) (int64, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.catalog_preference_projection_user_states(library_id,user_id) VALUES($1::uuid,$2::uuid) ON CONFLICT(library_id,user_id) DO NOTHING`, library, user); err != nil {
		return 0, fmt.Errorf("ensure preference projection epoch: %w", err)
	}
	var n int64
	err := tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_preference_projection_user_states WHERE library_id=$1::uuid AND user_id=$2::uuid FOR UPDATE`, library, user).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("lock preference projection epoch: %w", err)
	}
	return n, nil
}

type replay struct {
	found  bool
	digest string
}

func readReplay(ctx context.Context, tx pgx.Tx, asset, user, key string) (replay, error) {
	var d string
	err := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.asset_preference_revisions WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid AND idempotency_key=$3`, asset, user, key).Scan(&d)
	if errors.Is(err, pgx.ErrNoRows) {
		return replay{}, nil
	}
	if err != nil {
		return replay{}, fmt.Errorf("read preference replay: %w", err)
	}
	return replay{true, d}, nil
}
func readRestore(ctx context.Context, tx pgx.Tx, id string, a assetRow, user string) (bool, *int, error) {
	var f bool
	var r sql.NullInt16
	err := tx.QueryRow(ctx, `SELECT favorite,rating FROM carlina.asset_preference_revisions WHERE asset_preference_revision_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND scope_kind='user' AND scope_user_id=$4::uuid`, id, a.assetID, a.libraryID, user).Scan(&f, &r)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, ErrInvalidInput
	}
	if err != nil {
		return false, nil, fmt.Errorf("read preference restore: %w", err)
	}
	if !r.Valid {
		return f, nil, nil
	}
	value := int(r.Int16)
	return f, &value, nil
}
func insertRevision(ctx context.Context, tx pgx.Tx, in PreferenceInput, actor Actor, a assetRow, state preferenceState, f bool, r *int, digest string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO carlina.asset_preference_revisions(asset_id,library_id,scope_kind,scope_user_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,restores_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,'user',$3::uuid,$4::uuid,$5,$6,$7,$8,$9::uuid,$10::uuid,$3::uuid,$11::uuid,$12,$13,$14) RETURNING asset_preference_revision_id::text`, a.assetID, a.libraryID, actor.UserID, a.revisionID, state.generation+1, in.Operation, f, r, nullableUUID(state.headID), nullableUUID(in.RestorePreferenceRevisionID), actor.SessionID, actor.RequestID, in.IdempotencyKey, digest).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("append preference revision: %w", err)
	}
	return id, nil
}
func nullableUUID(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func readStatus(ctx context.Context, tx pgx.Tx, a assetRow, user string) (PreferenceStatus, error) {
	st := PreferenceStatus{AssetID: a.assetID, CurrentRevisionID: a.revisionID, LibraryID: a.libraryID, History: []PreferenceHistory{}}
	var head sql.NullString
	var fav sql.NullBool
	var rating sql.NullInt16
	err := tx.QueryRow(ctx, `SELECT generation,head_asset_preference_revision_id::text,favorite,rating FROM carlina.asset_preference_states WHERE asset_id=$1::uuid AND scope_kind='user' AND scope_user_id=$2::uuid`, a.assetID, user).Scan(&st.Generation, &head, &fav, &rating)
	if errors.Is(err, pgx.ErrNoRows) {
		st.Generation = 0
		return st, nil
	}
	if err != nil {
		return PreferenceStatus{}, fmt.Errorf("read preference state: %w", err)
	}
	if head.Valid {
		st.PreferenceRevisionID = head.String
	}
	if fav.Valid {
		st.Favorite = fav.Bool
	}
	if rating.Valid {
		v := int(rating.Int16)
		st.Rating = &v
	}
	rows, err := tx.Query(ctx, `SELECT r.asset_preference_revision_id::text,r.generation,r.operation,r.favorite,r.rating,r.created_at,u.display_name FROM carlina.asset_preference_revisions r JOIN carlina.users u ON u.user_id=r.created_by_user_id WHERE r.asset_id=$1::uuid AND r.scope_kind='user' AND r.scope_user_id=$2::uuid ORDER BY r.generation DESC LIMIT $3`, a.assetID, user, maximumHistory)
	if err != nil {
		return PreferenceStatus{}, fmt.Errorf("read preference history: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h PreferenceHistory
		var op string
		var rv sql.NullInt16
		if err := rows.Scan(&h.PreferenceRevisionID, &h.Generation, &op, &h.Favorite, &rv, &h.CreatedAt, &h.CreatedBy); err != nil {
			return PreferenceStatus{}, fmt.Errorf("scan preference history: %w", err)
		}
		h.Operation = Operation(op)
		if rv.Valid {
			v := int(rv.Int16)
			h.Rating = &v
		}
		st.History = append(st.History, h)
	}
	return st, rows.Err()
}
func insertAudit(ctx context.Context, tx pgx.Tx, a Actor, library, operation, asset string, generation, epoch int64) error {
	// A digest is necessary in private immutable history for replay fencing, but
	// it is deliberately not repeated in audit: the tiny favorite/rating domain
	// would make a command hash an avoidable inference channel.
	d, err := json.Marshal(map[string]any{"generation": generation, "catalog_preference_projection_generation": epoch})
	if err != nil {
		return ErrInvalidInput
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'asset_preference',$5,'success',$6,$7::jsonb)`, a.UserID, a.SessionID, library, "asset_preference."+operation, asset, a.RequestID, d)
	if err != nil {
		return fmt.Errorf("append preference audit: %w", err)
	}
	return nil
}
func serializationRetryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, serializationRetryBudget)
}
func waitSerializationRetry(ctx context.Context, attempt int, digest string) error {
	d := serializationRetryBase
	for i := 0; i < attempt && d < serializationRetryMax; i++ {
		d *= 2
	}
	if d > serializationRetryMax {
		d = serializationRetryMax
	}
	var j uint8
	for i := range digest {
		j = j*33 + digest[i]
	}
	d += time.Duration((int(j)+attempt*17)%11) * time.Millisecond
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func isConcurrency(err error) bool {
	if errors.Is(err, ErrGeneration) || database.IsTransactionConflict(err) {
		return true
	}
	var p *pgconn.PgError
	return errors.As(err, &p) && p.Code == "23505"
}
func classify(err error) error {
	if err == nil || errors.Is(err, ErrGeneration) || errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrRevision) || errors.Is(err, ErrReplayConflict) {
		return err
	}
	var p *pgconn.PgError
	if database.IsTransactionConflict(err) || errors.As(err, &p) && p.Code == "23505" {
		return ErrGeneration
	}
	return err
}
