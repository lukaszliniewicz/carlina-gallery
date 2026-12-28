package librarypreferences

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

type Repository struct{ pool *pgxpool.Pool }

const (
	serializationRetryBudget = 30 * time.Second
	serializationRetryBase   = 5 * time.Millisecond
	serializationRetryMax    = 100 * time.Millisecond
)

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("library preferences repository requires a database")
	}
	return &Repository{pool}, nil
}

func (r *Repository) PreferenceStatus(ctx context.Context, actor Actor, assetID string) (PreferenceStatus, error) {
	var e error
	if assetID, e = normalizeUUID(assetID); e != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	if actor, e = normalizeActor(actor, false); e != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	tx, e := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return PreferenceStatus{}, fmt.Errorf("begin library preference status: %w", e)
	}
	defer tx.Rollback(ctx)
	a, e := authorizeAsset(ctx, tx, actor, assetID, false)
	if e != nil {
		return PreferenceStatus{}, e
	}
	s, e := readStatus(ctx, tx, a)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return PreferenceStatus{}, fmt.Errorf("commit library preference status: %w", e)
	}
	return s, nil
}

func (r *Repository) ApplyPreference(ctx context.Context, actor Actor, in PreferenceInput) (PreferenceStatus, error) {
	var e error
	if actor, e = normalizeActor(actor, true); e != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	if e = normalizeInput(&in); e != nil {
		return PreferenceStatus{}, ErrInvalidInput
	}
	digest := preferenceDigest(in)
	retryCtx, cancel := retryContext(ctx)
	defer cancel()
	var last error
	for attempt := 0; ; attempt++ {
		s, e := r.applyOnce(retryCtx, actor, in, digest)
		if e == nil {
			return s, nil
		}
		if !database.IsTransactionConflict(e) {
			if ctx.Err() != nil {
				return PreferenceStatus{}, ctx.Err()
			}
			return r.resolve(ctx, actor, in, digest, e)
		}
		last = e
		if e = retryWait(retryCtx, attempt, digest); e != nil {
			return r.resolve(ctx, actor, in, digest, last)
		}
	}
}

func (r *Repository) applyOnce(ctx context.Context, actor Actor, in PreferenceInput, digest string) (PreferenceStatus, error) {
	tx, e := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if e != nil {
		return PreferenceStatus{}, e
	}
	defer tx.Rollback(ctx)
	pre, e := authorizeAsset(ctx, tx, actor, in.AssetID, false)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if pre.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, ErrRevision
	}
	binding, e := access.LockAssetSourceBinding(ctx, tx, in.AssetID, pre.libraryID)
	if errors.Is(e, access.ErrSourceAuthorityLost) {
		return PreferenceStatus{}, ErrNotFound
	}
	if e != nil {
		return PreferenceStatus{}, e
	}
	a, e := authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if a.revisionID != in.ExpectedRevisionID || a.libraryID != pre.libraryID {
		return PreferenceStatus{}, ErrRevision
	}
	if e = lockSource(ctx, tx, a, binding); e != nil {
		return PreferenceStatus{}, e
	}
	if !a.editable {
		return PreferenceStatus{}, ErrAccessDenied
	}
	state, e := lockState(ctx, tx, a, true)
	if e != nil {
		return PreferenceStatus{}, e
	}
	// The state lock may have waited; replay is never a bypass for revocation or replacement.
	a, e = authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if !a.editable {
		return PreferenceStatus{}, ErrAccessDenied
	}
	if a.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, ErrRevision
	}
	if e = ensureSource(ctx, tx, a); e != nil {
		return PreferenceStatus{}, e
	}
	replay, e := readReplay(ctx, tx, a.assetID, actor.UserID, in.IdempotencyKey)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if replay.found {
		if replay.digest != digest {
			return PreferenceStatus{}, ErrReplayConflict
		}
		s, e := readStatus(ctx, tx, a)
		if e != nil {
			return PreferenceStatus{}, e
		}
		s.Replayed = true
		return s, tx.Commit(ctx)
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
		favorite, rating, e = readRestore(ctx, tx, in.RestorePreferenceRevisionID, a)
		if e != nil {
			return PreferenceStatus{}, e
		}
	}
	epoch, e := lockEpoch(ctx, tx, a.libraryID)
	if e != nil {
		return PreferenceStatus{}, e
	}
	a, e = authorizeAsset(ctx, tx, actor, in.AssetID, true)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if !a.editable {
		return PreferenceStatus{}, ErrAccessDenied
	}
	if a.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, ErrRevision
	}
	if e = ensureSource(ctx, tx, a); e != nil {
		return PreferenceStatus{}, e
	}
	revision, e := insertRevision(ctx, tx, in, actor, a, state, favorite, rating, digest)
	if e != nil {
		return PreferenceStatus{}, e
	}
	result, e := tx.Exec(ctx, `UPDATE carlina.library_asset_preference_states SET generation=$3,head_library_asset_preference_revision_id=$4::uuid,favorite=$5,rating=$6,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND generation=$2`, a.assetID, state.generation, state.generation+1, revision, favorite, rating)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if result.RowsAffected() != 1 {
		return PreferenceStatus{}, ErrGeneration
	}
	result, e = tx.Exec(ctx, `UPDATE carlina.catalog_library_preference_projection_states SET generation=$2,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$3`, a.libraryID, epoch+1, epoch)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if result.RowsAffected() != 1 {
		return PreferenceStatus{}, ErrGeneration
	}
	if e = insertAudit(ctx, tx, actor, a.libraryID, string(in.Operation), a.assetID, state.generation+1, epoch+1); e != nil {
		return PreferenceStatus{}, e
	}
	s, e := readStatus(ctx, tx, a)
	if e != nil {
		return PreferenceStatus{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return PreferenceStatus{}, e
	}
	return s, nil
}

func (r *Repository) resolve(ctx context.Context, a Actor, in PreferenceInput, digest string, err error) (PreferenceStatus, error) {
	if !isConcurrency(err) {
		return PreferenceStatus{}, classify(err)
	}
	retryCtx, cancel := retryContext(ctx)
	defer cancel()
	for attempt := 0; ; attempt++ {
		status, found, recoveryErr := r.resolveOnce(retryCtx, a, in, digest)
		if !database.IsTransactionConflict(recoveryErr) {
			if ctx.Err() != nil {
				return PreferenceStatus{}, ctx.Err()
			}
			if recoveryErr != nil {
				return PreferenceStatus{}, classify(recoveryErr)
			}
			if found {
				return status, nil
			}
			return PreferenceStatus{}, ErrGeneration
		}
		if ctx.Err() != nil {
			return PreferenceStatus{}, ctx.Err()
		}
		if waitErr := retryWait(retryCtx, attempt, digest); waitErr != nil {
			if ctx.Err() != nil {
				return PreferenceStatus{}, ctx.Err()
			}
			// Recovery has exhausted its bounded deadline. Never surface the raw
			// PostgreSQL serialization detail as a server error to the caller.
			return PreferenceStatus{}, ErrGeneration
		}
	}
}

// resolveOnce uses a new Serializable transaction for each recovery attempt.
// A replay response is not cached authority: every attempt repeats the normal
// binding-first source, session, membership, revision and state fences.
func (r *Repository) resolveOnce(ctx context.Context, a Actor, in PreferenceInput, digest string) (PreferenceStatus, bool, error) {
	tx, e := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if e != nil {
		return PreferenceStatus{}, false, e
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	pre, e := authorizeAsset(ctx, tx, a, in.AssetID, false)
	if e != nil {
		return PreferenceStatus{}, false, e
	}
	if pre.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, false, ErrRevision
	}
	binding, e := access.LockAssetSourceBinding(ctx, tx, in.AssetID, pre.libraryID)
	if errors.Is(e, access.ErrSourceAuthorityLost) {
		return PreferenceStatus{}, false, ErrNotFound
	}
	if e != nil {
		return PreferenceStatus{}, false, e
	}
	asset, e := authorizeAsset(ctx, tx, a, in.AssetID, true)
	if e != nil {
		return PreferenceStatus{}, false, e
	}
	if !asset.editable {
		return PreferenceStatus{}, false, ErrAccessDenied
	}
	if asset.revisionID != in.ExpectedRevisionID {
		return PreferenceStatus{}, false, ErrRevision
	}
	if e = lockSource(ctx, tx, asset, binding); e != nil {
		return PreferenceStatus{}, false, e
	}
	if _, e = lockState(ctx, tx, asset, false); e != nil {
		return PreferenceStatus{}, false, e
	}
	re, e := readReplay(ctx, tx, asset.assetID, a.UserID, in.IdempotencyKey)
	if e != nil {
		return PreferenceStatus{}, false, e
	}
	if !re.found {
		if e = tx.Commit(ctx); e != nil {
			return PreferenceStatus{}, false, e
		}
		return PreferenceStatus{}, false, nil
	}
	if re.digest != digest {
		return PreferenceStatus{}, false, ErrReplayConflict
	}
	s, e := readStatus(ctx, tx, asset)
	if e != nil {
		return PreferenceStatus{}, false, e
	}
	s.Replayed = true
	if e = tx.Commit(ctx); e != nil {
		return PreferenceStatus{}, false, e
	}
	return s, true, nil
}

type assetRow struct {
	assetID, revisionID, libraryID string
	editable                       bool
}

func authorizeAsset(ctx context.Context, tx pgx.Tx, actor Actor, asset string, lock bool) (assetRow, error) {
	clause := ""
	if lock {
		clause = " FOR UPDATE OF asset,current_revision,current_revision_blob FOR SHARE OF session,user_row,membership"
	}
	var r assetRow
	var role string
	e := tx.QueryRow(ctx, `SELECT asset.asset_id::text,asset.current_revision_id::text,asset.library_id::text,membership.role FROM carlina.assets asset JOIN carlina.asset_revisions current_revision ON current_revision.revision_id=asset.current_revision_id AND current_revision.asset_id=asset.asset_id AND current_revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=current_revision.blob_id AND current_revision_blob.library_id=current_revision.library_id JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users user_row ON user_row.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=asset.library_id AND membership.user_id=session.user_id WHERE asset.asset_id=$1::uuid AND asset.state='active' AND current_revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache','source') AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=user_row.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND user_row.state='active' AND membership.state='active' AND `+access.CurrentAssetSourceVisibilitySQL+clause, asset, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&r.assetID, &r.revisionID, &r.libraryID, &role)
	if errors.Is(e, pgx.ErrNoRows) {
		return assetRow{}, ErrNotFound
	}
	if e != nil {
		return assetRow{}, e
	}
	r.editable = role == "owner" || role == "manager" || role == "contributor"
	return r, nil
}
func lockSource(ctx context.Context, tx pgx.Tx, a assetRow, b string) error {
	if e := access.LockCurrentAssetSourceAuthority(ctx, tx, a.assetID, a.libraryID, b); errors.Is(e, access.ErrSourceAuthorityLost) {
		return ErrNotFound
	} else if e != nil {
		return e
	}
	return ensureSource(ctx, tx, a)
}
func ensureSource(ctx context.Context, tx pgx.Tx, a assetRow) error {
	if e := access.RequireCurrentAssetSourceAuthority(ctx, tx, a.assetID, a.libraryID); errors.Is(e, access.ErrSourceAuthorityLost) {
		return ErrNotFound
	} else {
		return e
	}
}

type state struct {
	generation int64
	head       string
}

func lockState(ctx context.Context, tx pgx.Tx, a assetRow, create bool) (state, error) {
	if create {
		if _, e := tx.Exec(ctx, `INSERT INTO carlina.library_asset_preference_states(asset_id,library_id) VALUES($1::uuid,$2::uuid) ON CONFLICT(asset_id) DO NOTHING`, a.assetID, a.libraryID); e != nil {
			return state{}, e
		}
	}
	var s state
	var h sql.NullString
	e := tx.QueryRow(ctx, `SELECT generation,head_library_asset_preference_revision_id::text FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid FOR UPDATE`, a.assetID).Scan(&s.generation, &h)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, nil
	}
	if e != nil {
		return s, e
	}
	if h.Valid {
		s.head = h.String
	}
	return s, nil
}
func lockEpoch(ctx context.Context, tx pgx.Tx, library string) (int64, error) {
	if _, e := tx.Exec(ctx, `INSERT INTO carlina.catalog_library_preference_projection_states(library_id) VALUES($1::uuid) ON CONFLICT(library_id) DO NOTHING`, library); e != nil {
		return 0, e
	}
	var n int64
	e := tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_library_preference_projection_states WHERE library_id=$1::uuid FOR UPDATE`, library).Scan(&n)
	return n, e
}

type replay struct {
	found  bool
	digest string
}

func readReplay(ctx context.Context, tx pgx.Tx, asset, user, key string) (replay, error) {
	var d string
	e := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.library_asset_preference_revisions WHERE asset_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, asset, user, key).Scan(&d)
	if errors.Is(e, pgx.ErrNoRows) {
		return replay{}, nil
	}
	return replay{true, d}, e
}
func readRestore(ctx context.Context, tx pgx.Tx, id string, a assetRow) (bool, *int, error) {
	var f bool
	var r sql.NullInt16
	e := tx.QueryRow(ctx, `SELECT favorite,rating FROM carlina.library_asset_preference_revisions WHERE library_asset_preference_revision_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid`, id, a.assetID, a.libraryID).Scan(&f, &r)
	if errors.Is(e, pgx.ErrNoRows) {
		return false, nil, ErrInvalidInput
	}
	if e != nil {
		return false, nil, e
	}
	if !r.Valid {
		return f, nil, nil
	}
	v := int(r.Int16)
	return f, &v, nil
}
func nullable(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func insertRevision(ctx context.Context, tx pgx.Tx, in PreferenceInput, actor Actor, a assetRow, s state, f bool, r *int, digest string) (string, error) {
	var id string
	e := tx.QueryRow(ctx, `INSERT INTO carlina.library_asset_preference_revisions(asset_id,library_id,observed_revision_id,generation,operation,favorite,rating,supersedes_revision_id,restores_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9::uuid,$10::uuid,$11::uuid,$12,$13,$14) RETURNING library_asset_preference_revision_id::text`, a.assetID, a.libraryID, a.revisionID, s.generation+1, in.Operation, f, r, nullable(s.head), nullable(in.RestorePreferenceRevisionID), actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey, digest).Scan(&id)
	return id, e
}
func readStatus(ctx context.Context, tx pgx.Tx, a assetRow) (PreferenceStatus, error) {
	s := PreferenceStatus{AssetID: a.assetID, CurrentRevisionID: a.revisionID, LibraryID: a.libraryID, Editable: a.editable, History: []PreferenceHistory{}}
	var h sql.NullString
	var f sql.NullBool
	var r sql.NullInt16
	if e := tx.QueryRow(ctx, `SELECT (SELECT rating FROM carlina.photo_file_ratings WHERE asset_id=$1::uuid)`, a.assetID).Scan(&s.FileRating); e != nil {
		return s, e
	}
	e := tx.QueryRow(ctx, `SELECT generation,head_library_asset_preference_revision_id::text,favorite,rating FROM carlina.library_asset_preference_states WHERE asset_id=$1::uuid`, a.assetID).Scan(&s.Generation, &h, &f, &r)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, nil
	}
	if e != nil {
		return s, e
	}
	if h.Valid {
		s.PreferenceRevisionID = h.String
	}
	if f.Valid {
		s.Favorite = f.Bool
	}
	if r.Valid {
		v := int(r.Int16)
		s.Rating = &v
	}
	rows, e := tx.Query(ctx, `SELECT r.library_asset_preference_revision_id::text,r.generation,r.operation,r.favorite,r.rating,r.created_at,u.display_name FROM carlina.library_asset_preference_revisions r JOIN carlina.users u ON u.user_id=r.created_by_user_id WHERE r.asset_id=$1::uuid ORDER BY r.generation DESC LIMIT $2`, a.assetID, maximumHistory)
	if e != nil {
		return s, e
	}
	defer rows.Close()
	for rows.Next() {
		var x PreferenceHistory
		var op string
		var rv sql.NullInt16
		if e = rows.Scan(&x.PreferenceRevisionID, &x.Generation, &op, &x.Favorite, &rv, &x.CreatedAt, &x.CreatedBy); e != nil {
			return s, e
		}
		x.Operation = Operation(op)
		if rv.Valid {
			v := int(rv.Int16)
			x.Rating = &v
		}
		s.History = append(s.History, x)
	}
	return s, rows.Err()
}
func insertAudit(ctx context.Context, tx pgx.Tx, a Actor, library, op, asset string, g, e int64) error {
	d, _ := json.Marshal(map[string]any{"operation": op, "generation": g, "catalog_library_preference_projection_generation": e})
	_, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'library_asset_preference',$5,'success',$6,$7::jsonb)`, a.UserID, a.SessionID, library, "library_asset_preference."+op, asset, a.RequestID, d)
	return err
}
func retryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, serializationRetryBudget)
}
func retryWait(ctx context.Context, n int, d string) error {
	wait := serializationRetryBase
	for i := 0; i < n && wait < serializationRetryMax; i++ {
		wait *= 2
	}
	if wait > serializationRetryMax {
		wait = serializationRetryMax
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func isConcurrency(e error) bool {
	var p *pgconn.PgError
	return errors.Is(e, ErrGeneration) || database.IsTransactionConflict(e) || (errors.As(e, &p) && p.Code == "23505")
}
func classify(e error) error {
	if e == nil || errors.Is(e, ErrAccessDenied) || errors.Is(e, ErrNotFound) || errors.Is(e, ErrInvalidInput) || errors.Is(e, ErrGeneration) || errors.Is(e, ErrRevision) || errors.Is(e, ErrReplayConflict) {
		return e
	}
	if isConcurrency(e) {
		return ErrGeneration
	}
	return e
}
