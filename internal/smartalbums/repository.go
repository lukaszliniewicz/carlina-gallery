package smartalbums

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"golang.org/x/text/unicode/norm"
)

const (
	maximumHistory      = 50
	serializationBudget = 30 * time.Second
	cursorVersion       = "smart-album-v1"
)

var uuidRX = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type Repository struct {
	pool     *pgxpool.Pool
	timeline timelineExecutor
}

type timelineExecutor interface {
	TimelineInTransaction(context.Context, pgx.Tx, string, catalog.TimelineOptions, catalog.TimelineInternalScope) (catalog.TimelinePage, error)
}

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("smart albums repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

// NewRepositoryWithCatalog wires the optional safe Timeline projection seam.
// The base constructor remains valid for command/status/list-only callers.
func NewRepositoryWithCatalog(pool *pgxpool.Pool, executor timelineExecutor) (*Repository, error) {
	repository, err := NewRepository(pool)
	if err != nil {
		return nil, err
	}
	if executor == nil {
		return nil, fmt.Errorf("smart albums catalog executor is required")
	}
	repository.timeline = executor
	return repository, nil
}

func (r *Repository) Apply(ctx context.Context, actor Actor, in Input) (Status, error) {
	var err error
	if actor, err = normalizeActor(actor, true); err != nil {
		return Status{}, ErrInvalidInput
	}
	if in, err = normalizeInput(in); err != nil {
		return Status{}, err
	}
	if in.Operation != Create {
		if in.LibraryID, err = r.albumLibrary(ctx, actor, in.SmartAlbumID); err != nil {
			return Status{}, err
		}
	}
	digest := digestInput(in)
	deadline := time.Now().Add(serializationBudget)
	for attempt := 0; ; attempt++ {
		status, applyErr := r.applyOnce(ctx, actor, in, digest)
		if duplicateKey(applyErr) {
			replay, found, recoverErr := r.recover(ctx, actor, in, digest)
			if recoverErr != nil {
				return Status{}, classify(recoverErr)
			}
			if found {
				return replay, nil
			}
			return Status{}, ErrGeneration
		}
		if !database.IsTransactionConflict(applyErr) {
			return status, classify(applyErr)
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			replay, found, recoverErr := r.recover(ctx, actor, in, digest)
			if recoverErr != nil {
				return Status{}, classify(recoverErr)
			}
			if found {
				return replay, nil
			}
			return Status{}, ErrGeneration
		}
		delay := time.Duration(5+(attempt*17+int(digest[attempt%len(digest)]))%47) * time.Millisecond
		select {
		case <-ctx.Done():
			return Status{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (r *Repository) applyOnce(ctx context.Context, actor Actor, in Input, digest string) (Status, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = authLibrary(ctx, tx, actor, in.LibraryID, true, false); err != nil {
		return Status{}, err
	}
	if in.Operation == Create {
		return r.create(ctx, tx, actor, in, digest)
	}
	state, err := lockState(ctx, tx, in.SmartAlbumID, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	if _, err = authLibrary(ctx, tx, actor, in.LibraryID, true, true); err != nil {
		return Status{}, err
	}
	if replay, found, replayErr := readReplay(ctx, tx, in.LibraryID, actor.UserID, in.IdempotencyKey); replayErr != nil {
		return Status{}, replayErr
	} else if found {
		if replay.digest != digest {
			return Status{}, ErrReplayConflict
		}
		result, statusErr := readStatus(ctx, tx, replay.albumID, in.LibraryID)
		if statusErr == nil {
			result.Replayed = true
		}
		return result, statusErr
	}
	if state.Generation != in.ExpectedGeneration {
		return Status{}, ErrGeneration
	}
	name, archived, expression := state.Name, state.Archived, state.Expression
	var restoredFrom string
	switch in.Operation {
	case Rename:
		if archived || in.Name == name {
			return Status{}, ErrInvalidInput
		}
		name = in.Name
	case Archive:
		if archived {
			return Status{}, ErrInvalidInput
		}
		archived = true
	case Reactivate:
		if !archived {
			return Status{}, ErrInvalidInput
		}
		archived = false
	case UpdateExpression:
		if archived || equalExpression(expression, in.Expression) {
			return Status{}, ErrInvalidInput
		}
		expression = in.Expression
	case RestoreExpression:
		if archived {
			return Status{}, ErrInvalidInput
		}
		var restoreErr error
		expression, restoreErr = readRevisionExpression(ctx, tx, in.RestoreRevisionID, in.SmartAlbumID, in.LibraryID)
		if restoreErr != nil {
			return Status{}, restoreErr
		}
		if equalExpression(expression, state.Expression) {
			return Status{}, ErrInvalidInput
		}
		restoredFrom = in.RestoreRevisionID
	default:
		return Status{}, ErrInvalidInput
	}
	if err = validateStaticAlbum(ctx, tx, in.LibraryID, expression.StaticAlbumID); err != nil {
		return Status{}, err
	}
	epoch, err := lockEpoch(ctx, tx, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	if _, err = authLibrary(ctx, tx, actor, in.LibraryID, true, true); err != nil {
		return Status{}, err
	}
	revisionID, err := newUUID(ctx, tx)
	if err != nil {
		return Status{}, err
	}
	if err = insertRevision(ctx, tx, revisionID, actor, in, state, name, archived, expression, restoredFrom, digest); err != nil {
		return Status{}, err
	}
	if err = advanceState(ctx, tx, in.SmartAlbumID, in.LibraryID, state, revisionID, name, archived, expression); err != nil {
		return Status{}, err
	}
	if err = advanceEpoch(ctx, tx, in.LibraryID, epoch); err != nil {
		return Status{}, err
	}
	if err = insertAudit(ctx, tx, actor, in.LibraryID, in.SmartAlbumID, in.Operation, state.Generation+1, epoch+1); err != nil {
		return Status{}, err
	}
	result, err := readStatus(ctx, tx, in.SmartAlbumID, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	return result, tx.Commit(ctx)
}

func (r *Repository) create(ctx context.Context, tx pgx.Tx, actor Actor, in Input, digest string) (Status, error) {
	if replay, found, err := readReplay(ctx, tx, in.LibraryID, actor.UserID, in.IdempotencyKey); err != nil {
		return Status{}, err
	} else if found {
		if replay.digest != digest {
			return Status{}, ErrReplayConflict
		}
		if _, err = authLibrary(ctx, tx, actor, in.LibraryID, true, true); err != nil {
			return Status{}, err
		}
		result, err := readStatus(ctx, tx, replay.albumID, in.LibraryID)
		if err == nil {
			result.Replayed = true
		}
		return result, err
	}
	if err := validateStaticAlbum(ctx, tx, in.LibraryID, in.Expression.StaticAlbumID); err != nil {
		return Status{}, err
	}
	epoch, err := lockEpoch(ctx, tx, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	if _, err = authLibrary(ctx, tx, actor, in.LibraryID, true, true); err != nil {
		return Status{}, err
	}
	var albumID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.smart_albums(library_id) VALUES($1::uuid) RETURNING smart_album_id::text`, in.LibraryID).Scan(&albumID); err != nil {
		return Status{}, err
	}
	revisionID, err := newUUID(ctx, tx)
	if err != nil {
		return Status{}, err
	}
	createInput := in
	createInput.SmartAlbumID = albumID
	if err = insertRevision(ctx, tx, revisionID, actor, createInput, smartState{}, in.Name, false, in.Expression, "", digest); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.smart_album_states(smart_album_id,library_id,generation,head_smart_album_revision_id,name,archived,expression_version,filename_terms,capture_after,capture_before,exact_tag_node_ids,tag_branch_node_ids,static_album_id,sort) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4,false,1,$5::text[],$6,$7,$8::uuid[],$9::uuid[],$10::uuid,$11)`, albumID, in.LibraryID, revisionID, in.Name, databaseStringArray(in.Expression.FilenameTerms), nullableTime(in.Expression.CaptureAfter), nullableTime(in.Expression.CaptureBefore), databaseStringArray(in.Expression.ExactTagNodeIDs), databaseStringArray(in.Expression.TagBranchNodeIDs), nullUUID(in.Expression.StaticAlbumID), in.Expression.Sort); err != nil {
		return Status{}, err
	}
	if err = advanceEpoch(ctx, tx, in.LibraryID, epoch); err != nil {
		return Status{}, err
	}
	if err = insertAudit(ctx, tx, actor, in.LibraryID, albumID, Create, 1, epoch+1); err != nil {
		return Status{}, err
	}
	result, err := readStatus(ctx, tx, albumID, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	return result, tx.Commit(ctx)
}

func (r *Repository) Status(ctx context.Context, actor Actor, albumID string) (Status, error) {
	var err error
	if albumID, err = uuid(albumID); err != nil {
		return Status{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, false); err != nil {
		return Status{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var libraryID string
	if err = tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.smart_album_states WHERE smart_album_id=$1::uuid`, albumID).Scan(&libraryID); errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrNotFound
	} else if err != nil {
		return Status{}, err
	}
	if _, err = authLibrary(ctx, tx, actor, libraryID, false, false); err != nil {
		return Status{}, err
	}
	result, err := readStatus(ctx, tx, albumID, libraryID)
	if err != nil {
		return Status{}, err
	}
	return result, tx.Commit(ctx)
}

func (r *Repository) List(ctx context.Context, actor Actor, libraryID, cursor string, limit int) (Page, error) {
	var err error
	if libraryID, err = uuid(libraryID); err != nil {
		return Page{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, false); err != nil {
		return Page{}, ErrInvalidInput
	}
	if limit < 1 || limit > 200 {
		limit = 100
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Page{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = authLibrary(ctx, tx, actor, libraryID, false, false); err != nil {
		return Page{}, err
	}
	var generation int64
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.smart_album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&generation); err != nil {
		return Page{}, err
	}
	var after cursorState
	if cursor != "" {
		if after, err = decodeCursor(cursor); err != nil || after.Version != cursorVersion || after.LibraryID != libraryID || after.Generation != generation {
			return Page{}, ErrCursor
		}
	}
	rows, err := tx.Query(ctx, `SELECT state.smart_album_id::text,state.name,state.archived,state.generation,state.head_smart_album_revision_id::text,state.expression_version,state.filename_terms,state.capture_after,state.capture_before,state.exact_tag_node_ids::text[],state.tag_branch_node_ids::text[],COALESCE(state.static_album_id::text,''),state.sort,root.created_at FROM carlina.smart_album_states state JOIN carlina.smart_albums root ON root.smart_album_id=state.smart_album_id AND root.library_id=state.library_id WHERE state.library_id=$1::uuid AND (NOT $2::boolean OR (state.archived,state.name,state.smart_album_id)>($3::boolean,$4::text,$5::uuid)) ORDER BY state.archived,state.name,state.smart_album_id LIMIT $6`, libraryID, cursor != "", after.Archived, after.Name, nullUUID(after.ID), limit+1)
	if err != nil {
		return Page{}, err
	}
	defer rows.Close()
	page := Page{LibraryGeneration: generation}
	for rows.Next() {
		var album SmartAlbum
		var version int16
		if err = scanAlbum(rows, &album, &version); err != nil {
			return Page{}, err
		}
		album.LibraryID = libraryID
		page.Albums = append(page.Albums, album)
	}
	if err = rows.Err(); err != nil {
		return Page{}, err
	}
	if len(page.Albums) > limit {
		last := page.Albums[limit-1]
		page.Albums = page.Albums[:limit]
		page.NextCursor = encodeCursor(cursorState{Version: cursorVersion, LibraryID: libraryID, Generation: generation, Archived: last.Archived, Name: last.Name, ID: last.ID})
	}
	return page, tx.Commit(ctx)
}

// Items runs the smart head authorization and the existing safe Timeline
// projection in one repeatable-read transaction. The internal scope prevents
// a smart-album cursor being replayed in ordinary Timeline or another head.
func (r *Repository) Items(ctx context.Context, actor Actor, albumID, cursor string, limit int) (ItemPage, error) {
	if r.timeline == nil {
		return ItemPage{}, fmt.Errorf("smart album items are unavailable")
	}
	var err error
	if albumID, err = uuid(albumID); err != nil {
		return ItemPage{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, false); err != nil {
		return ItemPage{}, ErrInvalidInput
	}
	if limit < 1 || limit > 200 {
		limit = 100
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return ItemPage{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var libraryID string
	if err = tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.smart_album_states WHERE smart_album_id=$1::uuid`, albumID).Scan(&libraryID); errors.Is(err, pgx.ErrNoRows) {
		return ItemPage{}, ErrNotFound
	} else if err != nil {
		return ItemPage{}, err
	}
	if _, err = authLibrary(ctx, tx, actor, libraryID, false, false); err != nil {
		return ItemPage{}, err
	}
	album, err := readAlbum(ctx, tx, albumID, libraryID)
	if err != nil {
		return ItemPage{}, err
	}
	scope, err := catalog.NewTimelineInternalScope("smart-album-items-v1", album.ID, fmt.Sprintf("%d", album.Generation), album.HeadRevisionID, expressionDigest(album.Expression), string(album.Expression.Sort))
	if err != nil {
		return ItemPage{}, err
	}
	filter := catalog.CatalogFilter{FilenameTerms: album.Expression.FilenameTerms, CaptureAfter: album.Expression.CaptureAfter, CaptureBefore: album.Expression.CaptureBefore, AlbumID: album.Expression.StaticAlbumID, ExactTagNodeIDs: album.Expression.ExactTagNodeIDs, TagBranchNodeIDs: album.Expression.TagBranchNodeIDs}
	page, err := r.timeline.TimelineInTransaction(ctx, tx, actor.UserID, catalog.TimelineOptions{LibraryIDs: []string{libraryID}, Limit: limit, Cursor: cursor, Sort: string(album.Expression.Sort), Filter: filter}, scope)
	if errors.Is(err, catalog.ErrInvalidTimelineQuery) {
		return ItemPage{}, ErrCursor
	}
	if errors.Is(err, catalog.ErrAccessDenied) {
		return ItemPage{}, ErrNotFound
	}
	if err != nil {
		return ItemPage{}, err
	}
	result := ItemPage{Album: album, Items: page.Items, NextCursor: page.NextCursor}
	if err = tx.Commit(ctx); err != nil {
		return ItemPage{}, err
	}
	return result, nil
}

type smartState struct {
	Generation   int64
	HeadID, Name string
	Archived     bool
	Expression   Expression
}
type replay struct{ digest, albumID string }

func lockState(ctx context.Context, tx pgx.Tx, id, library string) (smartState, error) {
	var state smartState
	var version int16
	err := tx.QueryRow(ctx, `SELECT generation,head_smart_album_revision_id::text,name,archived,expression_version,filename_terms,capture_after,capture_before,exact_tag_node_ids::text[],tag_branch_node_ids::text[],COALESCE(static_album_id::text,''),sort FROM carlina.smart_album_states WHERE smart_album_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, id, library).Scan(&state.Generation, &state.HeadID, &state.Name, &state.Archived, &version, &state.Expression.FilenameTerms, &state.Expression.CaptureAfter, &state.Expression.CaptureBefore, &state.Expression.ExactTagNodeIDs, &state.Expression.TagBranchNodeIDs, &state.Expression.StaticAlbumID, &state.Expression.Sort)
	if errors.Is(err, pgx.ErrNoRows) {
		return state, ErrNotFound
	}
	if err != nil {
		return state, err
	}
	if version != 1 {
		return state, ErrNotFound
	}
	return state, nil
}

func readStatus(ctx context.Context, tx pgx.Tx, id, library string) (Status, error) {
	var result Status
	var err error
	result.Album, result.LibraryGeneration, err = readAlbumWithEpoch(ctx, tx, id, library)
	if err != nil {
		return result, err
	}
	rows, err := tx.Query(ctx, `SELECT revision.smart_album_revision_id::text,revision.generation,revision.operation,revision.name,revision.archived,revision.expression_version,revision.filename_terms,revision.capture_after,revision.capture_before,revision.exact_tag_node_ids::text[],revision.tag_branch_node_ids::text[],COALESCE(revision.static_album_id::text,''),revision.sort,revision.created_at,COALESCE(user_row.display_name,'') FROM carlina.smart_album_revisions revision LEFT JOIN carlina.users user_row ON user_row.user_id=revision.created_by_user_id WHERE revision.smart_album_id=$1::uuid ORDER BY revision.generation DESC LIMIT $2`, id, maximumHistory)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var h History
		var expressionVersion int16
		if err = rows.Scan(&h.RevisionID, &h.Generation, &h.Operation, &h.Name, &h.Archived, &expressionVersion, &h.Expression.FilenameTerms, &h.Expression.CaptureAfter, &h.Expression.CaptureBefore, &h.Expression.ExactTagNodeIDs, &h.Expression.TagBranchNodeIDs, &h.Expression.StaticAlbumID, &h.Expression.Sort, &h.CreatedAt, &h.CreatedBy); err != nil {
			return result, err
		}
		if expressionVersion != 1 {
			return result, ErrNotFound
		}
		result.History = append(result.History, h)
	}
	return result, rows.Err()
}

func readAlbum(ctx context.Context, tx pgx.Tx, id, library string) (SmartAlbum, error) {
	album, _, err := readAlbumWithEpoch(ctx, tx, id, library)
	return album, err
}

func readAlbumWithEpoch(ctx context.Context, tx pgx.Tx, id, library string) (SmartAlbum, int64, error) {
	var album SmartAlbum
	var generation int64
	var version int16
	err := tx.QueryRow(ctx, `SELECT state.smart_album_id::text,state.library_id::text,state.name,state.archived,state.generation,state.head_smart_album_revision_id::text,state.expression_version,state.filename_terms,state.capture_after,state.capture_before,state.exact_tag_node_ids::text[],state.tag_branch_node_ids::text[],COALESCE(state.static_album_id::text,''),state.sort,root.created_at,epoch.generation FROM carlina.smart_album_states state JOIN carlina.smart_albums root ON root.smart_album_id=state.smart_album_id AND root.library_id=state.library_id JOIN carlina.smart_album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.smart_album_id=$1::uuid AND state.library_id=$2::uuid`, id, library).Scan(&album.ID, &album.LibraryID, &album.Name, &album.Archived, &album.Generation, &album.HeadRevisionID, &version, &album.Expression.FilenameTerms, &album.Expression.CaptureAfter, &album.Expression.CaptureBefore, &album.Expression.ExactTagNodeIDs, &album.Expression.TagBranchNodeIDs, &album.Expression.StaticAlbumID, &album.Expression.Sort, &album.CreatedAt, &generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return album, 0, ErrNotFound
	}
	if err != nil {
		return album, 0, err
	}
	if version != 1 {
		return album, 0, ErrNotFound
	}
	return album, generation, nil
}

func scanAlbum(rows pgx.Rows, album *SmartAlbum, version *int16) error {
	return rows.Scan(&album.ID, &album.Name, &album.Archived, &album.Generation, &album.HeadRevisionID, version, &album.Expression.FilenameTerms, &album.Expression.CaptureAfter, &album.Expression.CaptureBefore, &album.Expression.ExactTagNodeIDs, &album.Expression.TagBranchNodeIDs, &album.Expression.StaticAlbumID, &album.Expression.Sort, &album.CreatedAt)
}

func readRevisionExpression(ctx context.Context, tx pgx.Tx, revisionID, id, library string) (Expression, error) {
	var x Expression
	var version int16
	err := tx.QueryRow(ctx, `SELECT expression_version,filename_terms,capture_after,capture_before,exact_tag_node_ids::text[],tag_branch_node_ids::text[],COALESCE(static_album_id::text,''),sort FROM carlina.smart_album_revisions WHERE smart_album_revision_id=$1::uuid AND smart_album_id=$2::uuid AND library_id=$3::uuid`, revisionID, id, library).Scan(&version, &x.FilenameTerms, &x.CaptureAfter, &x.CaptureBefore, &x.ExactTagNodeIDs, &x.TagBranchNodeIDs, &x.StaticAlbumID, &x.Sort)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, ErrNotFound
	}
	if err != nil {
		return x, err
	}
	if version != 1 {
		return x, ErrNotFound
	}
	return x, nil
}

func insertRevision(ctx context.Context, tx pgx.Tx, revisionID string, actor Actor, in Input, state smartState, name string, archived bool, expression Expression, restoreID, digest string) error {
	var predecessor any
	if state.HeadID != "" {
		predecessor = state.HeadID
	}
	var restore any
	if restoreID != "" {
		restore = restoreID
	}
	_, err := tx.Exec(ctx, `INSERT INTO carlina.smart_album_revisions(smart_album_revision_id,smart_album_id,library_id,generation,operation,predecessor_revision_id,restore_revision_id,name,archived,expression_version,filename_terms,capture_after,capture_before,exact_tag_node_ids,tag_branch_node_ids,static_album_id,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6::uuid,$7::uuid,$8,$9,1,$10::text[],$11,$12,$13::uuid[],$14::uuid[],$15::uuid,$16,$17::uuid,$18::uuid,$19,$20,$21)`, revisionID, in.SmartAlbumID, in.LibraryID, state.Generation+1, in.Operation, predecessor, restore, name, archived, databaseStringArray(expression.FilenameTerms), nullableTime(expression.CaptureAfter), nullableTime(expression.CaptureBefore), databaseStringArray(expression.ExactTagNodeIDs), databaseStringArray(expression.TagBranchNodeIDs), nullUUID(expression.StaticAlbumID), expression.Sort, actor.UserID, actor.SessionID, actor.RequestID, in.IdempotencyKey, digest)
	return err
}

func advanceState(ctx context.Context, tx pgx.Tx, id, library string, state smartState, revisionID, name string, archived bool, expression Expression) error {
	tag, err := tx.Exec(ctx, `UPDATE carlina.smart_album_states SET generation=$3,head_smart_album_revision_id=$4::uuid,name=$5,archived=$6,expression_version=1,filename_terms=$7::text[],capture_after=$8,capture_before=$9,exact_tag_node_ids=$10::uuid[],tag_branch_node_ids=$11::uuid[],static_album_id=$12::uuid,sort=$13,updated_at=clock_timestamp() WHERE smart_album_id=$1::uuid AND library_id=$2::uuid AND generation=$14`, id, library, state.Generation+1, revisionID, name, archived, databaseStringArray(expression.FilenameTerms), nullableTime(expression.CaptureAfter), nullableTime(expression.CaptureBefore), databaseStringArray(expression.ExactTagNodeIDs), databaseStringArray(expression.TagBranchNodeIDs), nullUUID(expression.StaticAlbumID), expression.Sort, state.Generation)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}

func lockEpoch(ctx context.Context, tx pgx.Tx, library string) (int64, error) {
	var generation int64
	err := tx.QueryRow(ctx, `SELECT generation FROM carlina.smart_album_library_projection_states WHERE library_id=$1::uuid FOR UPDATE`, library).Scan(&generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return generation, err
}
func advanceEpoch(ctx context.Context, tx pgx.Tx, library string, generation int64) error {
	tag, err := tx.Exec(ctx, `UPDATE carlina.smart_album_library_projection_states SET generation=$2,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$3`, library, generation+1, generation)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}

func readReplay(ctx context.Context, tx pgx.Tx, library, user, key string) (replay, bool, error) {
	var r replay
	err := tx.QueryRow(ctx, `SELECT command_sha256,smart_album_id::text FROM carlina.smart_album_revisions WHERE library_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, library, user, key).Scan(&r.digest, &r.albumID)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	return r, true, nil
}
func (r *Repository) recover(ctx context.Context, actor Actor, in Input, digest string) (Status, bool, error) {
	deadline := time.Now().Add(serializationBudget)
	for attempt := 0; ; attempt++ {
		status, found, err := r.recoverOnce(ctx, actor, in, digest)
		if !database.IsTransactionConflict(err) {
			return status, found, err
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return Status{}, false, ErrGeneration
		}
		delay := time.Duration(5+(attempt*17+int(digest[attempt%len(digest)]))%47) * time.Millisecond
		select {
		case <-ctx.Done():
			return Status{}, false, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (r *Repository) recoverOnce(ctx context.Context, actor Actor, in Input, digest string) (Status, bool, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, false, err
	}
	defer tx.Rollback(ctx)
	if _, err = authLibrary(ctx, tx, actor, in.LibraryID, true, true); err != nil {
		return Status{}, false, err
	}
	replay, found, err := readReplay(ctx, tx, in.LibraryID, actor.UserID, in.IdempotencyKey)
	if err != nil || !found {
		return Status{}, found, err
	}
	if replay.digest != digest {
		return Status{}, false, ErrReplayConflict
	}
	if _, err = lockState(ctx, tx, replay.albumID, in.LibraryID); err != nil {
		return Status{}, false, err
	}
	// The locked session/user/membership witness is checked again after the
	// target head lock, so a revocation racing recovery cannot return a replay.
	if _, err = authLibrary(ctx, tx, actor, in.LibraryID, true, true); err != nil {
		return Status{}, false, err
	}
	status, err := readStatus(ctx, tx, replay.albumID, in.LibraryID)
	if err == nil {
		status.Replayed = true
	}
	if err != nil {
		return Status{}, false, err
	}
	return status, true, tx.Commit(ctx)
}

func (r *Repository) albumLibrary(ctx context.Context, actor Actor, id string) (string, error) {
	var library string
	err := r.pool.QueryRow(ctx, `SELECT state.library_id::text FROM carlina.smart_album_states state JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users user_row ON user_row.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=state.library_id AND membership.user_id=session.user_id WHERE state.smart_album_id=$1::uuid AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=user_row.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND user_row.state='active' AND membership.state='active'`, id, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&library)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return library, err
}

func validateStaticAlbum(ctx context.Context, tx pgx.Tx, library, album string) error {
	if album == "" {
		return nil
	}
	var found bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.albums WHERE album_id=$1::uuid AND library_id=$2::uuid)`, album, library).Scan(&found)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	return nil
}

func authLibrary(ctx context.Context, tx pgx.Tx, actor Actor, library string, write, lock bool) (string, error) {
	clause := ""
	if lock {
		clause = " FOR SHARE OF session,user_row,membership"
	}
	var role string
	err := tx.QueryRow(ctx, `SELECT membership.role FROM carlina.libraries library JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users user_row ON user_row.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=library.library_id AND membership.user_id=session.user_id WHERE library.library_id=$1::uuid AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=user_row.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND user_row.state='active' AND membership.state='active'`+clause, library, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if write && role == "viewer" {
		return "", ErrAccessDenied
	}
	return role, nil
}

func insertAudit(ctx context.Context, tx pgx.Tx, actor Actor, library, album string, op Operation, generation, epoch int64) error {
	details, _ := json.Marshal(map[string]any{"generation": generation, "library_projection_generation": epoch, "operation": op})
	_, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'smart_album',$5,'success',$6,$7::jsonb)`, actor.UserID, actor.SessionID, library, "smart_album."+string(op), album, actor.RequestID, details)
	return err
}

func normalizeActor(actor Actor, write bool) (Actor, error) {
	var err error
	if actor.UserID, err = uuid(actor.UserID); err != nil {
		return actor, err
	}
	if actor.SessionID, err = uuid(actor.SessionID); err != nil {
		return actor, err
	}
	actor.CSRFHash = strings.ToLower(strings.TrimSpace(actor.CSRFHash))
	actor.RequestID = norm.NFC.String(strings.TrimSpace(actor.RequestID))
	if write && (!sha256Hex(actor.CSRFHash) || !validText(actor.RequestID, 1, 128)) {
		return actor, ErrInvalidInput
	}
	return actor, nil
}

func normalizeInput(in Input) (Input, error) {
	var err error
	in.IdempotencyKey = norm.NFC.String(strings.TrimSpace(in.IdempotencyKey))
	if !validText(in.IdempotencyKey, 1, 512) {
		return in, ErrInvalidInput
	}
	switch in.Operation {
	case Create:
		if in.LibraryID, err = uuid(in.LibraryID); err == nil {
			if in.SmartAlbumID != "" || in.ExpectedGeneration != 0 || in.RestoreRevisionID != "" {
				err = ErrInvalidInput
			}
			if err == nil {
				in.Name, err = title(in.Name)
				if err == nil {
					in.Expression, err = normalizeExpression(in.Expression)
				}
			}
		}
	case Rename:
		if in.LibraryID != "" || in.ExpectedGeneration < 1 || !zeroExpression(in.Expression) || in.RestoreRevisionID != "" {
			err = ErrInvalidInput
		} else {
			in.SmartAlbumID, err = uuid(in.SmartAlbumID)
			if err == nil {
				in.Name, err = title(in.Name)
			}
		}
	case Archive, Reactivate:
		if in.LibraryID != "" || in.ExpectedGeneration < 1 || in.Name != "" || !zeroExpression(in.Expression) || in.RestoreRevisionID != "" {
			err = ErrInvalidInput
		} else {
			in.SmartAlbumID, err = uuid(in.SmartAlbumID)
		}
	case UpdateExpression:
		if in.LibraryID != "" || in.ExpectedGeneration < 1 || in.Name != "" || in.RestoreRevisionID != "" {
			err = ErrInvalidInput
		} else {
			in.SmartAlbumID, err = uuid(in.SmartAlbumID)
			if err == nil {
				in.Expression, err = normalizeExpression(in.Expression)
			}
		}
	case RestoreExpression:
		if in.LibraryID != "" || in.ExpectedGeneration < 1 || in.Name != "" || !zeroExpression(in.Expression) {
			err = ErrInvalidInput
		} else {
			in.SmartAlbumID, err = uuid(in.SmartAlbumID)
			if err == nil {
				in.RestoreRevisionID, err = uuid(in.RestoreRevisionID)
			}
		}
	default:
		err = ErrInvalidInput
	}
	if err != nil {
		return in, ErrInvalidInput
	}
	return in, nil
}

func normalizeExpression(value Expression) (Expression, error) {
	// Smart-album expression v1 persists whitespace-free literal terms. Catalog
	// filter v6 phrases are an interactive Timeline/Folders successor and must
	// not silently reinterpret immutable v1 definitions.
	for _, term := range value.FilenameTerms {
		if strings.IndexFunc(term, unicode.IsSpace) >= 0 {
			return value, ErrInvalidInput
		}
	}
	filter, err := catalog.NormalizeCatalogFilter(catalog.CatalogFilter{FilenameTerms: value.FilenameTerms, CaptureAfter: value.CaptureAfter, CaptureBefore: value.CaptureBefore, AlbumID: value.StaticAlbumID, ExactTagNodeIDs: value.ExactTagNodeIDs, TagBranchNodeIDs: value.TagBranchNodeIDs})
	if err != nil {
		return value, ErrInvalidInput
	}
	value.FilenameTerms = canonicalStrings(filter.FilenameTerms)
	value.CaptureAfter = filter.CaptureAfter
	value.CaptureBefore = filter.CaptureBefore
	if !millisecondAligned(value.CaptureAfter) || !millisecondAligned(value.CaptureBefore) {
		return value, ErrInvalidInput
	}
	value.ExactTagNodeIDs = filter.ExactTagNodeIDs
	value.TagBranchNodeIDs = filter.TagBranchNodeIDs
	value.StaticAlbumID = filter.AlbumID
	switch value.Sort {
	case "":
		value.Sort = SortCaptureNewest
	case SortCaptureNewest, SortCaptureOldest, SortImportNewest, SortImportOldest, SortFilenameAscending:
	default:
		return value, ErrInvalidInput
	}
	if len(value.FilenameTerms) == 0 && value.CaptureAfter == nil && value.CaptureBefore == nil && len(value.ExactTagNodeIDs) == 0 && len(value.TagBranchNodeIDs) == 0 && value.StaticAlbumID == "" && value.Sort == SortCaptureNewest {
		return value, ErrInvalidInput
	}
	return value, nil
}

func millisecondAligned(value *time.Time) bool {
	return value == nil || value.Nanosecond()%int(time.Millisecond) == 0
}

func canonicalStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, len(values))
	for index, value := range values {
		out[index] = strings.ToLower(value)
	}
	sort.Strings(out)
	n := 0
	for _, value := range out {
		if n == 0 || out[n-1] != value {
			out[n] = value
			n++
		}
	}
	return out[:n]
}
func zeroExpression(value Expression) bool {
	return len(value.FilenameTerms) == 0 && value.CaptureAfter == nil && value.CaptureBefore == nil && len(value.ExactTagNodeIDs) == 0 && len(value.TagBranchNodeIDs) == 0 && value.StaticAlbumID == "" && value.Sort == ""
}
func equalExpression(left, right Expression) bool {
	left, _ = normalizeStoredExpression(left)
	right, _ = normalizeStoredExpression(right)
	return strings.Join(left.FilenameTerms, "\x1f") == strings.Join(right.FilenameTerms, "\x1f") && sameTime(left.CaptureAfter, right.CaptureAfter) && sameTime(left.CaptureBefore, right.CaptureBefore) && strings.Join(left.ExactTagNodeIDs, "\x1f") == strings.Join(right.ExactTagNodeIDs, "\x1f") && strings.Join(left.TagBranchNodeIDs, "\x1f") == strings.Join(right.TagBranchNodeIDs, "\x1f") && left.StaticAlbumID == right.StaticAlbumID && left.Sort == right.Sort
}
func normalizeStoredExpression(value Expression) (Expression, error) {
	if value.Sort == "" {
		value.Sort = SortCaptureNewest
	}
	return value, nil
}
func sameTime(left, right *time.Time) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Equal(*right)
}
func uuid(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !uuidRX.MatchString(value) {
		return "", ErrInvalidInput
	}
	return value, nil
}
func title(value string) (string, error) {
	value = norm.NFC.String(strings.TrimSpace(value))
	if !validText(value, 1, 160) {
		return "", ErrInvalidInput
	}
	return value, nil
}
func validText(value string, min, max int) bool {
	if !utf8.ValidString(value) || len([]rune(value)) < min || len([]rune(value)) > max || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}
func sha256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, r := range value {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
func digestInput(in Input) string {
	document, _ := json.Marshal(struct {
		Library, Album, Name, Restore string
		Generation                    int64
		Operation                     Operation
		Expression                    Expression
	}{in.LibraryID, in.SmartAlbumID, in.Name, in.RestoreRevisionID, in.ExpectedGeneration, in.Operation, in.Expression})
	sum := sha256.Sum256(document)
	return hex.EncodeToString(sum[:])
}

func expressionDigest(expression Expression) string {
	document, _ := json.Marshal(expression)
	sum := sha256.Sum256(document)
	return hex.EncodeToString(sum[:])
}
func newUUID(ctx context.Context, tx pgx.Tx) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id)
	return id, err
}
func nullableTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC()
}
func databaseStringArray(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
func nullUUID(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func duplicateKey(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}
func classify(err error) error {
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrGeneration) || errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrReplayConflict) {
		return err
	}
	if database.IsTransactionConflict(err) || duplicateKey(err) {
		return ErrGeneration
	}
	return err
}

type cursorState struct {
	Version, LibraryID string
	Generation         int64
	Archived           bool
	Name, ID           string
}

func encodeCursor(cursor cursorState) string {
	document, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(document)
}
func decodeCursor(value string) (cursorState, error) {
	var cursor cursorState
	if len(value) == 0 || len(value) > 8192 {
		return cursor, ErrCursor
	}
	document, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(document) == 0 || len(document) > 4096 || !utf8.Valid(document) {
		return cursor, ErrCursor
	}
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&cursor); err != nil {
		return cursor, ErrCursor
	}
	if err = decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return cursor, ErrCursor
	}
	if normalized, normalizeErr := uuid(cursor.LibraryID); normalizeErr != nil || normalized != cursor.LibraryID {
		return cursor, ErrCursor
	}
	if normalized, normalizeErr := uuid(cursor.ID); normalizeErr != nil || normalized != cursor.ID {
		return cursor, ErrCursor
	}
	if cursor.Version != cursorVersion || cursor.Generation < 0 || !validText(cursor.Name, 1, 160) || norm.NFC.String(cursor.Name) != cursor.Name {
		return cursor, ErrCursor
	}
	return cursor, nil
}
