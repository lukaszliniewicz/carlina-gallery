package albums

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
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
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

const (
	maximumHistory      = 50
	serializationBudget = 30 * time.Second
	cursorVersion       = "album-v1"
	itemCursorVersion   = "album-v2"
)

var uuidRX = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("albums repository requires a database")
	}
	return &Repository{pool}, nil
}

func (r *Repository) Apply(ctx context.Context, actor Actor, in Input) (Status, error) {
	var err error
	if actor, err = normalActor(actor, true); err != nil {
		return Status{}, ErrInvalidInput
	}
	if in, err = normalInput(in); err != nil {
		return Status{}, err
	}
	if in.Operation != Create {
		// Album-ID commands deliberately do not accept a caller-declared library
		// scope. Resolve the stable album identity first, then bind that derived
		// scope into the digest and every transactional authority check.
		if in.LibraryID, err = r.albumLibrary(ctx, in.AlbumID); err != nil {
			return Status{}, err
		}
	}
	digest := digestInput(in)
	deadline := time.Now().Add(serializationBudget)
	var attempt int
	for {
		status, err := r.applyOnce(ctx, actor, in, digest)
		if duplicateKey(err) {
			replayed, found, recoveryErr := r.recover(ctx, actor, in, digest)
			if recoveryErr != nil {
				return Status{}, classify(recoveryErr)
			}
			if found {
				return replayed, nil
			}
			return Status{}, ErrGeneration
		}
		if !database.IsTransactionConflict(err) {
			return status, classify(err)
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			replay, found, re := r.recover(ctx, actor, in, digest)
			if re != nil {
				return Status{}, classify(re)
			}
			if found {
				return replay, nil
			}
			return Status{}, ErrGeneration
		}
		attempt++
		delay := time.Duration(5+(attempt*17+int(digest[(attempt-1)%len(digest)]))%47) * time.Millisecond
		select {
		case <-ctx.Done():
			return Status{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}
func (r *Repository) applyOnce(ctx context.Context, a Actor, in Input, digest string) (Status, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Status{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Opaque nonlocking preflight is intentionally before any foreign source
	// witness lock. Asset commands then lock binding -> asset/revision -> actor
	// authority -> album/member state -> library epoch, consistently.
	if _, err = authLibrary(ctx, tx, a, in.LibraryID, true, false); err != nil {
		return Status{}, err
	}
	// A known exact replay must remain independent of the former destination:
	// it is fenced below by the current target asset/member incarnation. For a
	// new explicit move, resolve the destination's logical member first, before
	// taking any source/asset locks; then fence both assets in stable ID order.
	// This prevents an album-order ordinal from becoming a visibility oracle.
	_, replayAlreadyExists, err := readReplay(ctx, tx, in.LibraryID, a.UserID, in.IdempotencyKey)
	if err != nil {
		return Status{}, err
	}
	var destinationAssetID string
	if in.Operation == MoveMember && in.BeforeOrdinal > 0 && !replayAlreadyExists {
		if destinationAssetID, err = preflightMoveDestination(ctx, tx, in.AlbumID, in.LibraryID, in.BeforeOrdinal); err != nil {
			return Status{}, err
		}
	}
	var asset assetRow
	if assetOperation(in.Operation) {
		assetIDs := []string{in.AssetID}
		if destinationAssetID != "" && destinationAssetID != in.AssetID {
			assetIDs = append(assetIDs, destinationAssetID)
		}
		sort.Strings(assetIDs)
		prefetched := make(map[string]assetRow, len(assetIDs))
		for _, assetID := range assetIDs {
			prefetched[assetID], err = preflightAsset(ctx, tx, a, assetID)
			if err != nil {
				return Status{}, err
			}
			if prefetched[assetID].libraryID != in.LibraryID {
				return Status{}, ErrNotFound
			}
		}
		locked := make(map[string]assetRow, len(assetIDs))
		for _, assetID := range assetIDs {
			candidate := prefetched[assetID]
			kind, e := access.LockDerivativeSourceBinding(ctx, tx, candidate.assetID, candidate.libraryID)
			if e != nil {
				return Status{}, hideSource(e)
			}
			candidate, err = authAsset(ctx, tx, a, assetID, true, true)
			if err != nil {
				return Status{}, err
			}
			if candidate.libraryID != in.LibraryID {
				return Status{}, ErrNotFound
			}
			if assetID == in.AssetID && candidate.revisionID != in.RevisionID {
				return Status{}, ErrRevision
			}
			if err = access.LockCurrentAssetSourceAuthority(ctx, tx, candidate.assetID, candidate.libraryID, kind); err != nil {
				return Status{}, hideSource(err)
			}
			locked[assetID] = candidate
		}
		asset = locked[in.AssetID]
	}
	if _, err = authLibrary(ctx, tx, a, in.LibraryID, true, true); err != nil {
		return Status{}, err
	}
	if in.Operation == Create {
		return r.create(ctx, tx, a, in, digest)
	}
	state, err := lockAlbum(ctx, tx, in.AlbumID, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	if assetOperation(in.Operation) {
		if asset, err = authAsset(ctx, tx, a, in.AssetID, true, true); err != nil {
			return Status{}, err
		}
		if asset.revisionID != in.RevisionID {
			return Status{}, ErrRevision
		}
		if err = access.RequireCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID); err != nil {
			return Status{}, hideSource(err)
		}
	}
	var member memberState
	if assetOperation(in.Operation) {
		member, err = lockMember(ctx, tx, in.AlbumID, in.AssetID, in.LibraryID)
		if err != nil {
			return Status{}, err
		}
	}
	var caption captionState
	if captionOperation(in.Operation) && member.exists {
		caption, err = lockCaption(ctx, tx, in.AlbumID, in.AssetID, in.LibraryID, member.ordinal)
		if err != nil {
			return Status{}, err
		}
	}
	var order orderState
	if (in.Operation == Remove || in.Operation == MoveMember) && member.exists {
		order, err = lockOrder(ctx, tx, in.AlbumID, in.AssetID, in.LibraryID, member.ordinal)
		if err != nil {
			return Status{}, err
		}
	}
	// Resolve the exact idempotent command only after the live current member
	// incarnation is fenced. A replay is not allowed to revive a removed or
	// re-added member incarnation.
	if replay, found, err := readReplay(ctx, tx, in.LibraryID, a.UserID, in.IdempotencyKey); err != nil {
		return Status{}, err
	} else if found {
		if replay.digest != digest {
			return Status{}, ErrReplayConflict
		}
		if incarnationOperation(in.Operation) && (!member.exists || replay.memberOrdinal == 0 || replay.memberOrdinal != member.ordinal) {
			return Status{}, ErrNotFound
		}
		s, err := readStatus(ctx, tx, in.AlbumID, in.LibraryID)
		if err == nil {
			s.Replayed = true
		}
		return s, err
	}
	if destinationAssetID != "" {
		// The destination was only an opaque preflight lookup. Re-read both its
		// current source authority and exact current member/order incarnation
		// while the album is serialized, binding the ordinal to the pre-resolved
		// logical asset without returning that identity to the caller.
		destination, destinationErr := authAsset(ctx, tx, a, destinationAssetID, true, true)
		if destinationErr != nil {
			return Status{}, destinationErr
		}
		if destination.libraryID != in.LibraryID {
			return Status{}, ErrNotFound
		}
		if destinationErr = access.RequireCurrentAssetSourceAuthority(ctx, tx, destination.assetID, destination.libraryID); destinationErr != nil {
			return Status{}, hideSource(destinationErr)
		}
		if _, destinationErr = lockMoveDestination(ctx, tx, in.AlbumID, in.LibraryID, in.BeforeOrdinal, destinationAssetID); destinationErr != nil {
			return Status{}, destinationErr
		}
	}
	if state.generation != in.ExpectedGeneration {
		return Status{}, ErrGeneration
	}
	epoch, err := lockEpoch(ctx, tx, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	// Epoch wait is another authority fence.
	if _, err = authLibrary(ctx, tx, a, in.LibraryID, true, true); err != nil {
		return Status{}, err
	}
	if assetOperation(in.Operation) {
		asset, err = authAsset(ctx, tx, a, in.AssetID, true, true)
		if err != nil {
			return Status{}, err
		}
		if asset.revisionID != in.RevisionID {
			return Status{}, ErrRevision
		}
		if err = access.RequireCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID); err != nil {
			return Status{}, hideSource(err)
		}
	}
	name, archived, next, cover := state.name, state.archived, state.next, state.coverAssetID
	ordinal := int64(0)
	var nextCaption *string
	var nextRank string
	switch in.Operation {
	case Rename:
		if archived {
			return Status{}, ErrInvalidInput
		}
		if in.Name == state.name {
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
	case Add:
		if archived || (member.exists && member.included) {
			return Status{}, ErrInvalidInput
		}
		ordinal = next
		next++
		nextRank, err = appendOrderRank(ctx, tx, in.AlbumID, in.LibraryID)
		if err != nil {
			return Status{}, err
		}
	case Remove:
		if archived || !member.exists || !member.included || !order.exists || !order.included {
			return Status{}, ErrInvalidInput
		}
		ordinal = member.ordinal
		nextRank = order.rank
		if cover == in.AssetID {
			// One complete remove snapshot cannot leave a dangling cover.
			cover = ""
		}
	case SetCover:
		if archived || !member.exists || !member.included {
			return Status{}, ErrInvalidInput
		}
		if cover == in.AssetID {
			return Status{}, ErrInvalidInput
		}
		cover = in.AssetID
	case ClearCover:
		if archived || cover == "" {
			return Status{}, ErrInvalidInput
		}
		cover = ""
	case SetCaption:
		if archived || !member.exists || !member.included || (caption.exists && caption.hasCaption && caption.caption == in.Caption) {
			return Status{}, ErrInvalidInput
		}
		if (caption.exists && caption.generation != in.ExpectedCaptionGeneration) || (!caption.exists && in.ExpectedCaptionGeneration != 0) {
			return Status{}, ErrGeneration
		}
		captionValue := in.Caption
		nextCaption = &captionValue
		ordinal = member.ordinal
	case ClearCaption:
		if archived || !member.exists || !member.included || !caption.exists || !caption.hasCaption {
			return Status{}, ErrInvalidInput
		}
		if caption.generation != in.ExpectedCaptionGeneration {
			return Status{}, ErrGeneration
		}
		ordinal = member.ordinal
	case RestoreCaption:
		if archived || !member.exists || !member.included || !caption.exists {
			return Status{}, ErrInvalidInput
		}
		if caption.generation != in.ExpectedCaptionGeneration {
			return Status{}, ErrGeneration
		}
		restored, restoreErr := readCaptionRevision(ctx, tx, in, member.ordinal)
		if restoreErr != nil || restored.generation >= caption.generation || restored.id == caption.headID || (restored.hasCaption == caption.hasCaption && (!restored.hasCaption || restored.caption == caption.caption)) {
			return Status{}, ErrInvalidInput
		}
		if restored.hasCaption {
			captionValue := restored.caption
			nextCaption = &captionValue
		}
		ordinal = member.ordinal
	case MoveMember:
		if archived || !member.exists || !member.included || !order.exists || !order.included {
			return Status{}, ErrInvalidInput
		}
		ordinal = member.ordinal
		nextRank, err = moveOrderRank(ctx, tx, in.AlbumID, in.LibraryID, member.ordinal, order.rank, in.BeforeOrdinal)
		if err != nil {
			return Status{}, err
		}
	default:
		return Status{}, ErrInvalidInput
	}
	var revisionID string
	if err = tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&revisionID); err != nil {
		return Status{}, err
	}
	if in.Operation == Add || in.Operation == Remove {
		// The deferred parent FK intentionally permits constructing the member
		// event before publishing its immutable command. Once the command row is
		// visible, the insert guard prevents any later history rewrite.
		if err = advanceMember(ctx, tx, in, member, revisionID, ordinal); err != nil {
			return Status{}, err
		}
	}
	if orderOperation(in.Operation) {
		if err = advanceOrder(ctx, tx, in, order, ordinal, revisionID, nextRank); err != nil {
			return Status{}, err
		}
	}
	if captionOperation(in.Operation) {
		if err = advanceCaption(ctx, tx, in, caption, member.ordinal, revisionID, nextCaption); err != nil {
			return Status{}, err
		}
	}
	if err = insertRevision(ctx, tx, revisionID, a, in, state, name, archived, next, cover, ordinal, digest); err != nil {
		return Status{}, err
	}
	if err = advanceAlbum(ctx, tx, in.AlbumID, in.LibraryID, state, revisionID, name, archived, next, cover); err != nil {
		return Status{}, err
	}
	if err = advanceEpoch(ctx, tx, in.LibraryID, epoch); err != nil {
		return Status{}, err
	}
	if err = insertAudit(ctx, tx, a, in.LibraryID, in.AlbumID, in.Operation, state.generation+1, epoch+1, digest); err != nil {
		return Status{}, err
	}
	s, err := readStatus(ctx, tx, in.AlbumID, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	return s, tx.Commit(ctx)
}
func (r *Repository) create(ctx context.Context, tx pgx.Tx, a Actor, in Input, digest string) (Status, error) {
	if replay, found, err := readReplay(ctx, tx, in.LibraryID, a.UserID, in.IdempotencyKey); err != nil {
		return Status{}, err
	} else if found {
		if replay.digest != digest {
			return Status{}, ErrReplayConflict
		}
		s, err := readStatus(ctx, tx, replay.albumID, in.LibraryID)
		if err == nil {
			s.Replayed = true
		}
		return s, err
	}
	epoch, err := lockEpoch(ctx, tx, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	if _, err = authLibrary(ctx, tx, a, in.LibraryID, true, true); err != nil {
		return Status{}, err
	}
	var albumID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.albums(library_id) VALUES($1::uuid) RETURNING album_id::text`, in.LibraryID).Scan(&albumID); err != nil {
		return Status{}, err
	}
	var revisionID string
	if err = tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&revisionID); err != nil {
		return Status{}, err
	}
	if err = insertRevision(ctx, tx, revisionID, a, Input{LibraryID: in.LibraryID, AlbumID: albumID, Operation: Create, Name: in.Name, IdempotencyKey: in.IdempotencyKey}, albumState{}, in.Name, false, 1, "", 0, digest); err != nil {
		return Status{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.album_states(album_id,library_id,generation,head_album_revision_id,name,archived,next_ordinal) VALUES($1::uuid,$2::uuid,1,$3::uuid,$4,false,1)`, albumID, in.LibraryID, revisionID, in.Name); err != nil {
		return Status{}, err
	}
	if err = advanceEpoch(ctx, tx, in.LibraryID, epoch); err != nil {
		return Status{}, err
	}
	if err = insertAudit(ctx, tx, a, in.LibraryID, albumID, Create, 1, epoch+1, digest); err != nil {
		return Status{}, err
	}
	s, err := readStatus(ctx, tx, albumID, in.LibraryID)
	if err != nil {
		return Status{}, err
	}
	return s, tx.Commit(ctx)
}

func (r *Repository) Status(ctx context.Context, a Actor, albumID string) (Status, error) {
	return r.status(ctx, a, albumID, false)
}
func (r *Repository) StatusWithCover(ctx context.Context, a Actor, albumID string) (Status, error) {
	return r.status(ctx, a, albumID, true)
}
func (r *Repository) status(ctx context.Context, a Actor, albumID string, includeCover bool) (Status, error) {
	albumID, e := uuid(albumID)
	if e != nil {
		return Status{}, ErrInvalidInput
	}
	a, e = normalActor(a, false)
	if e != nil {
		return Status{}, ErrInvalidInput
	}
	tx, e := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return Status{}, e
	}
	defer tx.Rollback(ctx)
	var libraryID string
	e = tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.album_states WHERE album_id=$1::uuid`, albumID).Scan(&libraryID)
	if errors.Is(e, pgx.ErrNoRows) {
		return Status{}, ErrNotFound
	}
	if e != nil {
		return Status{}, e
	}
	if _, e = authLibrary(ctx, tx, a, libraryID, false, false); e != nil {
		return Status{}, e
	}
	s, e := readStatus(ctx, tx, albumID, libraryID)
	if e != nil {
		return Status{}, e
	}
	if includeCover {
		covers := []Album{s.Album}
		if e = hydrateAlbumCovers(ctx, tx, a.UserID, covers); e != nil {
			return Status{}, e
		}
		s.Album = covers[0]
	}
	return s, tx.Commit(ctx)
}
func (r *Repository) List(ctx context.Context, a Actor, libraryID, cursor string, limit int) (AlbumPage, error) {
	return r.list(ctx, a, libraryID, cursor, limit, false)
}
func (r *Repository) ListWithCovers(ctx context.Context, a Actor, libraryID, cursor string, limit int) (AlbumPage, error) {
	return r.list(ctx, a, libraryID, cursor, limit, true)
}
func (r *Repository) list(ctx context.Context, a Actor, libraryID, cursor string, limit int, includeCover bool) (AlbumPage, error) {
	libraryID, e := uuid(libraryID)
	if e != nil {
		return AlbumPage{}, ErrInvalidInput
	}
	a, e = normalActor(a, false)
	if e != nil {
		return AlbumPage{}, ErrInvalidInput
	}
	if limit < 1 || limit > 200 {
		limit = 100
	}
	tx, e := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return AlbumPage{}, e
	}
	defer tx.Rollback(ctx)
	if _, e = authLibrary(ctx, tx, a, libraryID, false, false); e != nil {
		return AlbumPage{}, e
	}
	var generation int64
	if e = tx.QueryRow(ctx, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid`, libraryID).Scan(&generation); e != nil {
		return AlbumPage{}, e
	}
	var c albumCursor
	if cursor != "" {
		if c, e = decodeCursor(cursor); e != nil || c.Version != cursorVersion || c.LibraryID != libraryID || c.Generation != generation {
			return AlbumPage{}, ErrCursor
		}
	}
	rows, e := tx.Query(ctx, `SELECT album_id::text,name,archived,generation,head_album_revision_id::text,next_ordinal,COALESCE(cover_asset_id::text,''),created_at FROM carlina.album_states JOIN carlina.albums USING(album_id,library_id) WHERE album_states.library_id=$1::uuid AND (NOT $2::boolean OR (archived,name,album_id) > ($3::boolean,$4::text,$5::uuid)) ORDER BY archived,name,album_id LIMIT $6`, libraryID, cursor != "", c.Archived, c.Name, nullUUID(c.ID), limit+1)
	if e != nil {
		return AlbumPage{}, e
	}
	defer rows.Close()
	p := AlbumPage{LibraryGeneration: generation}
	for rows.Next() {
		var x Album
		if e = rows.Scan(&x.ID, &x.Name, &x.Archived, &x.Generation, &x.HeadRevisionID, &x.NextOrdinal, &x.CoverAssetID, &x.CreatedAt); e != nil {
			return AlbumPage{}, e
		}
		x.LibraryID = libraryID
		p.Albums = append(p.Albums, x)
	}
	if e = rows.Err(); e != nil {
		return AlbumPage{}, e
	}
	if len(p.Albums) > limit {
		last := p.Albums[limit-1]
		p.Albums = p.Albums[:limit]
		p.NextCursor = encodeCursor(albumCursor{Version: cursorVersion, LibraryID: libraryID, Generation: generation, Archived: last.Archived, Name: last.Name, ID: last.ID})
	}
	if includeCover {
		if e = hydrateAlbumCovers(ctx, tx, a.UserID, p.Albums); e != nil {
			return AlbumPage{}, e
		}
	}
	return p, tx.Commit(ctx)
}
func (r *Repository) Items(ctx context.Context, a Actor, albumID, cursor string, limit int) (ItemPage, error) {
	return r.items(ctx, a, albumID, cursor, limit, false)
}
func (r *Repository) ItemsWithCaptions(ctx context.Context, a Actor, albumID, cursor string, limit int) (ItemPage, error) {
	return r.items(ctx, a, albumID, cursor, limit, true)
}
func (r *Repository) items(ctx context.Context, a Actor, albumID, cursor string, limit int, includeCaptions bool) (ItemPage, error) {
	albumID, err := uuid(albumID)
	if err != nil {
		return ItemPage{}, ErrInvalidInput
	}
	a, err = normalActor(a, false)
	if err != nil {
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
	var page ItemPage
	if err = tx.QueryRow(ctx, `SELECT state.album_id::text,state.library_id::text,state.name,state.archived,state.generation,state.head_album_revision_id::text,state.next_ordinal,album.created_at FROM carlina.album_states state JOIN carlina.albums album ON album.album_id=state.album_id AND album.library_id=state.library_id WHERE state.album_id=$1::uuid`, albumID).Scan(&page.Album.ID, &page.Album.LibraryID, &page.Album.Name, &page.Album.Archived, &page.Album.Generation, &page.Album.HeadRevisionID, &page.Album.NextOrdinal, &page.Album.CreatedAt); errors.Is(err, pgx.ErrNoRows) {
		return ItemPage{}, ErrNotFound
	} else if err != nil {
		return ItemPage{}, err
	}
	if _, err = authLibrary(ctx, tx, a, page.Album.LibraryID, false, false); err != nil {
		return ItemPage{}, err
	}
	var after itemCursor
	if cursor != "" {
		if after, err = decodeItemCursor(cursor); err != nil || after.Version != itemCursorVersion || after.AlbumID != albumID || after.Generation != page.Album.Generation {
			return ItemPage{}, ErrCursor
		}
	}
	captionSelect := "NULL::text"
	captionJoin := ""
	if includeCaptions {
		captionSelect = "caption_state.caption"
		captionJoin = " LEFT JOIN carlina.album_member_caption_states caption_state ON caption_state.album_id=member.album_id AND caption_state.asset_id=member.asset_id AND caption_state.library_id=member.library_id AND caption_state.member_ordinal=member.ordinal"
	}
	rows, err := tx.Query(ctx, `SELECT member.asset_id::text,asset.current_revision_id::text,member.ordinal,ordering.rank::text,`+captionSelect+` FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included`+captionJoin+` JOIN carlina.assets asset ON asset.asset_id=member.asset_id AND asset.library_id=member.library_id JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND (NOT $3::boolean OR (ordering.rank,member.ordinal)>($4::numeric,$5::bigint)) AND asset.state='active' AND revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache','source') AND `+access.CurrentAssetSourceVisibilitySQL+` ORDER BY ordering.rank,member.ordinal LIMIT $6`, albumID, page.Album.LibraryID, cursor != "", cursorRank(after.Rank), after.Ordinal, limit+1)
	if err != nil {
		return ItemPage{}, err
	}
	defer rows.Close()
	type frontier struct {
		assetID, revisionID string
		ordinal             int64
		rank                string
		caption             *string
	}
	frontierRows := make([]frontier, 0, limit+1)
	for rows.Next() {
		var row frontier
		if err = rows.Scan(&row.assetID, &row.revisionID, &row.ordinal, &row.rank, &row.caption); err != nil {
			return ItemPage{}, err
		}
		frontierRows = append(frontierRows, row)
	}
	if err = rows.Err(); err != nil {
		return ItemPage{}, err
	}
	pageRows := frontierRows
	if len(frontierRows) > limit {
		pageRows = frontierRows[:limit]
		last := pageRows[len(pageRows)-1]
		page.NextCursor = encodeItemCursor(itemCursor{Version: itemCursorVersion, AlbumID: albumID, Generation: page.Album.Generation, Rank: last.rank, Ordinal: last.ordinal})
	}
	sources := make([]catalog.AlbumItemSource, len(pageRows))
	ordinalByAsset := make(map[string]int64, len(pageRows))
	captionByAsset := make(map[string]*string, len(pageRows))
	for index, row := range pageRows {
		sources[index] = catalog.AlbumItemSource{AssetID: row.assetID, RevisionID: row.revisionID, LibraryID: page.Album.LibraryID}
		ordinalByAsset[row.assetID] = row.ordinal
		if row.caption != nil {
			caption := *row.caption
			captionByAsset[row.assetID] = &caption
		}
	}
	items, err := catalog.LoadCurrentTimelineItems(ctx, tx, a.UserID, sources)
	if err != nil {
		return ItemPage{}, err
	}
	page.Items = make([]AlbumItem, 0, len(items))
	for _, item := range items {
		page.Items = append(page.Items, AlbumItem{Ordinal: ordinalByAsset[item.AssetID], Item: item, Caption: captionByAsset[item.AssetID]})
	}
	if err = tx.Commit(ctx); err != nil {
		return ItemPage{}, err
	}
	return page, nil
}

// hydrateAlbumCovers is the opt-in safe projection seam for header-negotiated
// v2 album responses. It resolves all nonempty logical covers in one bounded
// frontier and delegates final authorization/source/deliverability checks to
// the catalog projection. A historical/currently unavailable cover therefore
// remains in internal state but is omitted from the browser response.
func hydrateAlbumCovers(ctx context.Context, tx pgx.Tx, userID string, albums []Album) error {
	type coverSource struct{ albumID, assetID, revisionID, libraryID string }
	ids := make([]string, 0, len(albums))
	for _, album := range albums {
		if album.CoverAssetID != "" {
			ids = append(ids, album.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT state.album_id::text,asset.asset_id::text,asset.current_revision_id::text,asset.library_id::text
		FROM carlina.album_states state
		JOIN carlina.assets asset ON asset.asset_id=state.cover_asset_id AND asset.library_id=state.library_id
		JOIN carlina.asset_revisions revision ON revision.revision_id=asset.current_revision_id AND revision.asset_id=asset.asset_id AND revision.library_id=asset.library_id
		JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=revision.library_id
		WHERE state.album_id=ANY($1::uuid[]) AND asset.state='active' AND revision.state='ready'
		  AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache','source')`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	sources := make([]catalog.AlbumItemSource, 0, len(ids))
	for rows.Next() {
		var source coverSource
		if err = rows.Scan(&source.albumID, &source.assetID, &source.revisionID, &source.libraryID); err != nil {
			return err
		}
		sources = append(sources, catalog.AlbumItemSource{AssetID: source.assetID, RevisionID: source.revisionID, LibraryID: source.libraryID})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	items, err := catalog.LoadCurrentTimelineItems(ctx, tx, userID, sources)
	if err != nil {
		return err
	}
	itemByAsset := make(map[string]catalog.TimelineItem, len(items))
	for _, item := range items {
		itemByAsset[item.AssetID] = item
	}
	for index := range albums {
		if item, ok := itemByAsset[albums[index].CoverAssetID]; ok {
			cover := item
			albums[index].Cover = &cover
		}
	}
	return nil
}
func (r *Repository) AssetMemberships(ctx context.Context, a Actor, assetID string) ([]AssetMembership, error) {
	assetID, e := uuid(assetID)
	if e != nil {
		return nil, ErrInvalidInput
	}
	a, e = normalActor(a, false)
	if e != nil {
		return nil, ErrInvalidInput
	}
	tx, e := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if e != nil {
		return nil, e
	}
	defer tx.Rollback(ctx)
	asset, e := authAsset(ctx, tx, a, assetID, false, false)
	if e != nil {
		return nil, e
	}
	rows, e := tx.Query(ctx, `SELECT state.album_id::text,state.library_id::text,state.ordinal,album.name,album.archived,album.generation FROM carlina.album_member_states state JOIN carlina.album_states album ON album.album_id=state.album_id AND album.library_id=state.library_id WHERE state.asset_id=$1::uuid AND state.library_id=$2::uuid AND state.included ORDER BY album.archived,album.name,state.album_id`, asset.assetID, asset.libraryID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []AssetMembership
	for rows.Next() {
		var x AssetMembership
		var library string
		if e = rows.Scan(&x.AlbumID, &library, &x.Ordinal, &x.Name, &x.Archived, &x.Generation); e != nil {
			return nil, e
		}
		out = append(out, x)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	return out, tx.Commit(ctx)
}

// CaptionStatus returns only the current member incarnation. Historical
// caption rows from a removed incarnation deliberately resolve as not found.
func (r *Repository) CaptionStatus(ctx context.Context, a Actor, albumID, assetID string) (MemberCaptionStatus, error) {
	albumID, err := uuid(albumID)
	if err != nil {
		return MemberCaptionStatus{}, ErrInvalidInput
	}
	assetID, err = uuid(assetID)
	if err != nil {
		return MemberCaptionStatus{}, ErrInvalidInput
	}
	a, err = normalActor(a, false)
	if err != nil {
		return MemberCaptionStatus{}, ErrInvalidInput
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return MemberCaptionStatus{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	asset, err := authAsset(ctx, tx, a, assetID, false, false)
	if err != nil {
		return MemberCaptionStatus{}, err
	}
	var ordinal int64
	err = tx.QueryRow(ctx, `SELECT member.ordinal FROM carlina.album_member_states member JOIN carlina.album_states album ON album.album_id=member.album_id AND album.library_id=member.library_id WHERE member.album_id=$1::uuid AND member.asset_id=$2::uuid AND member.library_id=$3::uuid AND member.included`, albumID, asset.assetID, asset.libraryID).Scan(&ordinal)
	if errors.Is(err, pgx.ErrNoRows) {
		return MemberCaptionStatus{}, ErrNotFound
	}
	if err != nil {
		return MemberCaptionStatus{}, err
	}
	status := MemberCaptionStatus{AlbumID: albumID, AssetID: asset.assetID}
	var caption sql.NullString
	err = tx.QueryRow(ctx, `SELECT generation,head_album_member_caption_revision_id::text,caption FROM carlina.album_member_caption_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4`, albumID, asset.assetID, asset.libraryID, ordinal).Scan(&status.Generation, &status.CaptionRevisionID, &caption)
	if errors.Is(err, pgx.ErrNoRows) {
		return status, tx.Commit(ctx)
	}
	if err != nil {
		return MemberCaptionStatus{}, err
	}
	if caption.Valid {
		value := caption.String
		status.Caption = &value
	}
	rows, err := tx.Query(ctx, `SELECT revision.album_member_caption_revision_id::text,revision.generation,revision.operation,revision.caption,revision.created_at,COALESCE(user_row.display_name,'') FROM carlina.album_member_caption_revisions revision JOIN carlina.album_revisions command ON command.album_revision_id=revision.album_revision_id LEFT JOIN carlina.users user_row ON user_row.user_id=command.created_by_user_id WHERE revision.album_id=$1::uuid AND revision.asset_id=$2::uuid AND revision.library_id=$3::uuid AND revision.member_ordinal=$4 ORDER BY revision.generation DESC LIMIT $5`, albumID, asset.assetID, asset.libraryID, ordinal, maximumHistory)
	if err != nil {
		return MemberCaptionStatus{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var history MemberCaptionHistory
		var value sql.NullString
		if err = rows.Scan(&history.RevisionID, &history.Generation, &history.Operation, &value, &history.CreatedAt, &history.CreatedBy); err != nil {
			return MemberCaptionStatus{}, err
		}
		if value.Valid {
			captionValue := value.String
			history.Caption = &captionValue
		}
		status.History = append(status.History, history)
	}
	if err = rows.Err(); err != nil {
		return MemberCaptionStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return MemberCaptionStatus{}, err
	}
	return status, nil
}

type albumState struct {
	generation   int64
	headID, name string
	archived     bool
	next         int64
	coverAssetID string
}
type memberState struct {
	exists              bool
	generation, ordinal int64
	headID              string
	included            bool
}
type captionState struct {
	exists, hasCaption bool
	generation         int64
	headID, caption    string
}
type captionRevision struct {
	id, caption string
	generation  int64
	hasCaption  bool
}
type orderState struct {
	exists, included bool
	generation       int64
	headID, rank     string
}
type assetRow struct{ assetID, revisionID, libraryID string }
type replay struct {
	found           bool
	digest, albumID string
	memberOrdinal   int64
}

func lockAlbum(c context.Context, t pgx.Tx, id, lib string) (albumState, error) {
	var s albumState
	e := t.QueryRow(c, `SELECT generation,head_album_revision_id::text,name,archived,next_ordinal,COALESCE(cover_asset_id::text,'') FROM carlina.album_states WHERE album_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, id, lib).Scan(&s.generation, &s.headID, &s.name, &s.archived, &s.next, &s.coverAssetID)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, e
}
func lockMember(c context.Context, t pgx.Tx, album, asset, lib string) (memberState, error) {
	var s memberState
	e := t.QueryRow(c, `SELECT generation,head_album_member_revision_id::text,included,ordinal FROM carlina.album_member_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid FOR UPDATE`, album, asset, lib).Scan(&s.generation, &s.headID, &s.included, &s.ordinal)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, nil
	}
	if e == nil {
		s.exists = true
	}
	return s, e
}
func lockCaption(c context.Context, t pgx.Tx, album, asset, lib string, ordinal int64) (captionState, error) {
	var s captionState
	var value sql.NullString
	e := t.QueryRow(c, `SELECT generation,head_album_member_caption_revision_id::text,caption FROM carlina.album_member_caption_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 FOR UPDATE`, album, asset, lib, ordinal).Scan(&s.generation, &s.headID, &value)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, nil
	}
	if e != nil {
		return s, e
	}
	s.exists = true
	s.hasCaption = value.Valid
	s.caption = value.String
	return s, nil
}
func lockOrder(c context.Context, t pgx.Tx, album, asset, lib string, ordinal int64) (orderState, error) {
	var s orderState
	e := t.QueryRow(c, `SELECT generation,head_album_member_order_revision_id::text,included,rank::text FROM carlina.album_member_order_states WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 FOR UPDATE`, album, asset, lib, ordinal).Scan(&s.generation, &s.headID, &s.included, &s.rank)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, nil
	}
	if e == nil {
		s.exists = true
	}
	return s, e
}

// preflightMoveDestination deliberately has no row lock: the caller needs the
// destination asset ID before acquiring any binding/asset authority locks. Its
// result is opaque and must be revalidated under lockMoveDestination after the
// album lock is held.
func preflightMoveDestination(c context.Context, t pgx.Tx, album, library string, ordinal int64) (string, error) {
	var assetID string
	err := t.QueryRow(c, `SELECT member.asset_id::text
		FROM carlina.album_member_order_states ordering
		JOIN carlina.album_member_states member
		  ON member.album_id=ordering.album_id
		 AND member.asset_id=ordering.asset_id
		 AND member.library_id=ordering.library_id
		 AND member.ordinal=ordering.member_ordinal
		 AND member.included
		WHERE ordering.album_id=$1::uuid
		  AND ordering.library_id=$2::uuid
		  AND ordering.member_ordinal=$3
		  AND ordering.included`, album, library, ordinal).Scan(&assetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return assetID, err
}

// lockMoveDestination binds an explicit before ordinal to the same logical
// asset which passed the source/ready/deliverable fence. The complete joined
// current heads are locked after lockAlbum, so remove/re-add and source revoke
// races cannot publish against a stale or hidden destination.
func lockMoveDestination(c context.Context, t pgx.Tx, album, library string, ordinal int64, assetID string) (orderState, error) {
	var s orderState
	err := t.QueryRow(c, `SELECT ordering.generation,ordering.head_album_member_order_revision_id::text,ordering.included,ordering.rank::text
		FROM carlina.album_member_order_states ordering
		JOIN carlina.album_member_states member
		  ON member.album_id=ordering.album_id
		 AND member.asset_id=ordering.asset_id
		 AND member.library_id=ordering.library_id
		 AND member.ordinal=ordering.member_ordinal
		WHERE ordering.album_id=$1::uuid
		  AND ordering.library_id=$2::uuid
		  AND ordering.member_ordinal=$3
		  AND ordering.asset_id=$4::uuid
		  AND ordering.included
		  AND member.included
		FOR UPDATE OF ordering,member`, album, library, ordinal, assetID).Scan(&s.generation, &s.headID, &s.included, &s.rank)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	if err == nil {
		s.exists = true
	}
	return s, err
}
func readCaptionRevision(c context.Context, t pgx.Tx, in Input, ordinal int64) (captionRevision, error) {
	var revision captionRevision
	var value sql.NullString
	e := t.QueryRow(c, `SELECT album_member_caption_revision_id::text,generation,caption FROM carlina.album_member_caption_revisions WHERE album_member_caption_revision_id=$1::uuid AND album_id=$2::uuid AND asset_id=$3::uuid AND library_id=$4::uuid AND member_ordinal=$5`, in.RestoreCaptionRevisionID, in.AlbumID, in.AssetID, in.LibraryID, ordinal).Scan(&revision.id, &revision.generation, &value)
	if errors.Is(e, pgx.ErrNoRows) {
		return revision, ErrNotFound
	}
	if e != nil {
		return revision, e
	}
	revision.hasCaption = value.Valid
	revision.caption = value.String
	return revision, nil
}
func lockEpoch(c context.Context, t pgx.Tx, lib string) (int64, error) {
	var n int64
	e := t.QueryRow(c, `SELECT generation FROM carlina.album_library_projection_states WHERE library_id=$1::uuid FOR UPDATE`, lib).Scan(&n)
	if errors.Is(e, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	return n, e
}
func advanceEpoch(c context.Context, t pgx.Tx, lib string, n int64) error {
	tag, e := t.Exec(c, `UPDATE carlina.album_library_projection_states SET generation=$2,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$3`, lib, n+1, n)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
func advanceAlbum(c context.Context, t pgx.Tx, id, lib string, s albumState, rev, name string, arch bool, next int64, cover string) error {
	tag, e := t.Exec(c, `UPDATE carlina.album_states SET generation=$3,head_album_revision_id=$4::uuid,name=$5,archived=$6,next_ordinal=$7,cover_asset_id=$8::uuid,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND library_id=$2::uuid AND generation=$9`, id, lib, s.generation+1, rev, name, arch, next, nullUUID(cover), s.generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
func advanceMember(c context.Context, t pgx.Tx, in Input, s memberState, revision string, ordinal int64) error {
	if !s.exists {
		_, e := t.Exec(c, `INSERT INTO carlina.album_member_revisions(album_revision_id,album_id,library_id,asset_id,operation,ordinal) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6)`, revision, in.AlbumID, in.LibraryID, in.AssetID, in.Operation, ordinal)
		if e != nil {
			return e
		}
		_, e = t.Exec(c, `INSERT INTO carlina.album_member_states(album_id,asset_id,library_id,generation,head_album_member_revision_id,included,ordinal) SELECT $1::uuid,$2::uuid,$3::uuid,1,album_member_revision_id,true,$4 FROM carlina.album_member_revisions WHERE album_revision_id=$5::uuid`, in.AlbumID, in.AssetID, in.LibraryID, ordinal, revision)
		return e
	}
	var event string
	e := t.QueryRow(c, `INSERT INTO carlina.album_member_revisions(album_revision_id,album_id,library_id,asset_id,operation,ordinal) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6) RETURNING album_member_revision_id::text`, revision, in.AlbumID, in.LibraryID, in.AssetID, in.Operation, ordinal).Scan(&event)
	if e != nil {
		return e
	}
	tag, e := t.Exec(c, `UPDATE carlina.album_member_states SET generation=$4,head_album_member_revision_id=$5::uuid,included=$6,ordinal=$7,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND generation=$8`, in.AlbumID, in.AssetID, in.LibraryID, s.generation+1, event, in.Operation == Add, ordinal, s.generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
func advanceCaption(c context.Context, t pgx.Tx, in Input, s captionState, ordinal int64, albumRevisionID string, caption *string) error {
	var captionRevisionID string
	if e := t.QueryRow(c, `SELECT gen_random_uuid()::text`).Scan(&captionRevisionID); e != nil {
		return e
	}
	var predecessor any
	if s.exists {
		predecessor = s.headID
	}
	var restore any
	if in.Operation == RestoreCaption {
		restore = in.RestoreCaptionRevisionID
	}
	generation := int64(1)
	if s.exists {
		generation = s.generation + 1
	}
	if _, e := t.Exec(c, `INSERT INTO carlina.album_member_caption_revisions(album_member_caption_revision_id,album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,predecessor_caption_revision_id,restore_caption_revision_id,observed_revision_id,caption) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8,$9::uuid,$10::uuid,$11::uuid,$12)`, captionRevisionID, albumRevisionID, in.AlbumID, in.AssetID, in.LibraryID, ordinal, generation, in.Operation, predecessor, restore, in.RevisionID, caption); e != nil {
		return e
	}
	if !s.exists {
		_, e := t.Exec(c, `INSERT INTO carlina.album_member_caption_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_caption_revision_id,caption) VALUES($1::uuid,$2::uuid,$3::uuid,$4,1,$5::uuid,$6)`, in.AlbumID, in.AssetID, in.LibraryID, ordinal, captionRevisionID, caption)
		return e
	}
	tag, e := t.Exec(c, `UPDATE carlina.album_member_caption_states SET generation=$5,head_album_member_caption_revision_id=$6::uuid,caption=$7,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 AND generation=$8`, in.AlbumID, in.AssetID, in.LibraryID, ordinal, generation, captionRevisionID, caption, s.generation)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
func appendOrderRank(c context.Context, t pgx.Tx, album, library string) (string, error) {
	var rank string
	err := t.QueryRow(c, `SELECT (ordering.rank+1024)::text FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included ORDER BY ordering.rank DESC,ordering.member_ordinal DESC LIMIT 1`, album, library).Scan(&rank)
	if errors.Is(err, pgx.ErrNoRows) {
		return "1024", nil
	}
	return rank, err
}
func currentOrderRank(c context.Context, t pgx.Tx, album, library string, ordinal int64) (string, error) {
	var rank string
	err := t.QueryRow(c, `SELECT ordering.rank::text FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.member_ordinal=$3 AND ordering.included`, album, library, ordinal).Scan(&rank)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return rank, err
}
func moveOrderRank(c context.Context, t pgx.Tx, album, library string, targetOrdinal int64, currentRank string, beforeOrdinal int64) (string, error) {
	if beforeOrdinal == targetOrdinal {
		return "", ErrInvalidInput
	}
	var successor int64
	err := t.QueryRow(c, `SELECT ordering.member_ordinal FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND (ordering.rank,ordering.member_ordinal)>($3::numeric,$4::bigint) ORDER BY ordering.rank,ordering.member_ordinal LIMIT 1`, album, library, currentRank, targetOrdinal).Scan(&successor)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	if (beforeOrdinal == 0 && errors.Is(err, pgx.ErrNoRows)) || (beforeOrdinal > 0 && successor == beforeOrdinal) {
		return "", ErrInvalidInput
	}
	var previous, next string
	if beforeOrdinal > 0 {
		err = nil
		next, err = currentOrderRank(c, t, album, library, beforeOrdinal)
		if err != nil {
			return "", err
		}
		err = t.QueryRow(c, `SELECT ordering.rank::text FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND ordering.member_ordinal<>$3 AND (ordering.rank,ordering.member_ordinal)<($4::numeric,$5::bigint) ORDER BY ordering.rank DESC,ordering.member_ordinal DESC LIMIT 1`, album, library, targetOrdinal, next, beforeOrdinal).Scan(&previous)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	} else {
		err := t.QueryRow(c, `SELECT ordering.rank::text FROM carlina.album_member_order_states ordering JOIN carlina.album_member_states member ON member.album_id=ordering.album_id AND member.asset_id=ordering.asset_id AND member.library_id=ordering.library_id AND member.ordinal=ordering.member_ordinal AND member.included WHERE ordering.album_id=$1::uuid AND ordering.library_id=$2::uuid AND ordering.included AND ordering.member_ordinal<>$3 ORDER BY ordering.rank DESC,ordering.member_ordinal DESC LIMIT 1`, album, library, targetOrdinal).Scan(&previous)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	if previous == "" && next == "" {
		return "", ErrInvalidInput
	}
	var rank string
	switch {
	case previous == "":
		err = t.QueryRow(c, `SELECT ($1::numeric-1024)::text`, next).Scan(&rank)
	case next == "":
		err = t.QueryRow(c, `SELECT ($1::numeric+1024)::text`, previous).Scan(&rank)
	default:
		err = t.QueryRow(c, `SELECT (($1::numeric+$2::numeric)/2)::text`, previous, next).Scan(&rank)
	}
	if err != nil {
		return "", err
	}
	if rank == currentRank {
		return "", ErrInvalidInput
	}
	return rank, nil
}
func advanceOrder(c context.Context, t pgx.Tx, in Input, s orderState, ordinal int64, albumRevisionID, rank string) error {
	if !validRank(rank) {
		// Rebalance is deliberately a later audited slice. Do not publish an
		// unpageable rank merely because its private numeric precision is spent.
		return ErrInvalidInput
	}
	var orderRevisionID string
	if err := t.QueryRow(c, `SELECT gen_random_uuid()::text`).Scan(&orderRevisionID); err != nil {
		return err
	}
	generation := int64(1)
	var predecessor any
	if s.exists {
		generation = s.generation + 1
		predecessor = s.headID
	}
	included := in.Operation != Remove
	if _, err := t.Exec(c, `INSERT INTO carlina.album_member_order_revisions(album_member_order_revision_id,album_revision_id,album_id,asset_id,library_id,member_ordinal,generation,operation,predecessor_order_revision_id,observed_revision_id,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5::uuid,$6,$7,$8,$9::uuid,$10::uuid,$11::numeric)`, orderRevisionID, albumRevisionID, in.AlbumID, in.AssetID, in.LibraryID, ordinal, generation, in.Operation, predecessor, in.RevisionID, rank); err != nil {
		return err
	}
	if !s.exists {
		_, err := t.Exec(c, `INSERT INTO carlina.album_member_order_states(album_id,asset_id,library_id,member_ordinal,generation,head_album_member_order_revision_id,included,rank) VALUES($1::uuid,$2::uuid,$3::uuid,$4,1,$5::uuid,true,$6::numeric)`, in.AlbumID, in.AssetID, in.LibraryID, ordinal, orderRevisionID, rank)
		return err
	}
	tag, err := t.Exec(c, `UPDATE carlina.album_member_order_states SET generation=$5,head_album_member_order_revision_id=$6::uuid,included=$7,rank=$8::numeric,updated_at=clock_timestamp() WHERE album_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid AND member_ordinal=$4 AND generation=$9`, in.AlbumID, in.AssetID, in.LibraryID, ordinal, generation, orderRevisionID, included, rank, s.generation)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}
func insertRevision(c context.Context, t pgx.Tx, revisionID string, a Actor, in Input, s albumState, name string, arch bool, next int64, cover string, ordinal int64, d string) error {
	var predecessor any
	if s.headID != "" {
		predecessor = s.headID
	}
	var member, memberOrd any
	if ordinal > 0 {
		member = in.AssetID
		memberOrd = ordinal
	}
	var observed any
	if in.Operation == SetCover {
		observed = in.RevisionID
	}
	_, err := t.Exec(c, `INSERT INTO carlina.album_revisions(album_revision_id,album_id,library_id,generation,operation,predecessor_revision_id,name,archived,next_ordinal,cover_asset_id,cover_observed_revision_id,member_asset_id,member_ordinal,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6::uuid,$7,$8,$9,$10::uuid,$11::uuid,$12::uuid,$13,$14::uuid,$15::uuid,$16,$17,$18)`, revisionID, in.AlbumID, in.LibraryID, s.generation+1, string(in.Operation), predecessor, name, arch, next, nullUUID(cover), observed, member, memberOrd, a.UserID, a.SessionID, a.RequestID, in.IdempotencyKey, d)
	return err
}
func readReplay(c context.Context, t pgx.Tx, lib, user, key string) (replay, bool, error) {
	var r replay
	var ordinal sql.NullInt64
	e := t.QueryRow(c, `SELECT command_sha256,album_id::text,member_ordinal FROM carlina.album_revisions WHERE library_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, lib, user, key).Scan(&r.digest, &r.albumID, &ordinal)
	if errors.Is(e, pgx.ErrNoRows) {
		return r, false, nil
	}
	if e != nil {
		return r, false, e
	}
	r.found = true
	if ordinal.Valid {
		r.memberOrdinal = ordinal.Int64
	}
	return r, true, nil
}
func readStatus(c context.Context, t pgx.Tx, id, lib string) (Status, error) {
	var s Status
	var created time.Time
	e := t.QueryRow(c, `SELECT state.album_id::text,state.library_id::text,state.name,state.archived,state.generation,state.head_album_revision_id::text,state.next_ordinal,COALESCE(state.cover_asset_id::text,''),album.created_at,epoch.generation FROM carlina.album_states state JOIN carlina.albums album ON album.album_id=state.album_id AND album.library_id=state.library_id JOIN carlina.album_library_projection_states epoch ON epoch.library_id=state.library_id WHERE state.album_id=$1::uuid AND state.library_id=$2::uuid`, id, lib).Scan(&s.Album.ID, &s.Album.LibraryID, &s.Album.Name, &s.Album.Archived, &s.Album.Generation, &s.Album.HeadRevisionID, &s.Album.NextOrdinal, &s.Album.CoverAssetID, &created, &s.LibraryGeneration)
	if errors.Is(e, pgx.ErrNoRows) {
		return s, ErrNotFound
	}
	if e != nil {
		return s, e
	}
	s.Album.CreatedAt = created
	rows, e := t.Query(c, `SELECT revision.album_revision_id::text,revision.generation,revision.operation,COALESCE(revision.member_ordinal,0),revision.name,revision.archived,revision.created_at,COALESCE(user_row.display_name,'') FROM carlina.album_revisions revision LEFT JOIN carlina.users user_row ON user_row.user_id=revision.created_by_user_id WHERE revision.album_id=$1::uuid ORDER BY revision.generation DESC LIMIT $2`, id, maximumHistory)
	if e != nil {
		return s, e
	}
	defer rows.Close()
	for rows.Next() {
		var h History
		if e = rows.Scan(&h.RevisionID, &h.Generation, &h.Operation, &h.Ordinal, &h.Name, &h.Archived, &h.CreatedAt, &h.CreatedBy); e != nil {
			return s, e
		}
		s.History = append(s.History, h)
	}
	return s, rows.Err()
}
func authLibrary(c context.Context, t pgx.Tx, a Actor, lib string, write, lock bool) (string, error) {
	clause := ""
	if lock {
		// Metadata commands have no asset to fence actor authority through.
		// Share-lock every mutable session/user/membership witness before taking
		// album CAS state. This matches authAsset and deliberately avoids an
		// unsafe SHARE-to-UPDATE membership upgrade after an asset command.
		clause = " FOR SHARE OF session,user_row,membership"
	}
	var role string
	e := t.QueryRow(c, `SELECT membership.role FROM carlina.libraries library JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users user_row ON user_row.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=library.library_id AND membership.user_id=session.user_id WHERE library.library_id=$1::uuid AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=user_row.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND user_row.state='active' AND membership.state='active'`+clause, lib, a.SessionID, a.UserID, a.CSRFHash).Scan(&role)
	if errors.Is(e, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if e != nil {
		return "", e
	}
	if write && role == "viewer" {
		return "", ErrAccessDenied
	}
	return role, nil
}
func preflightAsset(c context.Context, t pgx.Tx, a Actor, id string) (assetRow, error) {
	return authAsset(c, t, a, id, false, true)
}
func authAsset(c context.Context, t pgx.Tx, a Actor, id string, lock, write bool) (assetRow, error) {
	clause := ""
	if lock {
		clause = " FOR UPDATE OF asset,current_revision,current_revision_blob FOR SHARE OF session,user_row,membership"
	}
	var x assetRow
	var role string
	e := t.QueryRow(c, `SELECT asset.asset_id::text,asset.current_revision_id::text,asset.library_id::text,membership.role FROM carlina.assets asset JOIN carlina.asset_revisions current_revision ON current_revision.revision_id=asset.current_revision_id AND current_revision.asset_id=asset.asset_id AND current_revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=current_revision.blob_id AND current_revision_blob.library_id=current_revision.library_id JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users user_row ON user_row.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=asset.library_id AND membership.user_id=session.user_id WHERE asset.asset_id=$1::uuid AND asset.state='active' AND current_revision.state='ready' AND current_revision_blob.state='available' AND current_revision_blob.purpose IN ('original','cache','source') AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=user_row.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND user_row.state='active' AND membership.state='active' AND `+access.CurrentAssetSourceVisibilitySQL+clause, id, a.SessionID, a.UserID, a.CSRFHash).Scan(&x.assetID, &x.revisionID, &x.libraryID, &role)
	if errors.Is(e, pgx.ErrNoRows) {
		return x, ErrNotFound
	}
	if e != nil {
		return x, e
	}
	if write && role == "viewer" {
		return x, ErrAccessDenied
	}
	return x, nil
}
func insertAudit(c context.Context, t pgx.Tx, a Actor, lib, album string, op Operation, generation, epoch int64, d string) error {
	details, _ := json.Marshal(map[string]any{"generation": generation, "library_projection_generation": epoch, "operation": op, "command_sha256": d})
	_, e := t.Exec(c, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,'album',$5,'success',$6,$7::jsonb)`, a.UserID, a.SessionID, lib, "album."+string(op), album, a.RequestID, details)
	return e
}
func (r *Repository) recover(c context.Context, a Actor, in Input, d string) (Status, bool, error) {
	deadline := time.Now().Add(serializationBudget)
	for attempt := 1; ; attempt++ {
		status, found, err := r.recoverOnce(c, a, in, d)
		if !database.IsTransactionConflict(err) {
			return status, found, err
		}
		if c.Err() != nil || time.Now().After(deadline) {
			return Status{}, false, err
		}
		delay := time.Duration(5+(attempt*17+int(d[(attempt-1)%len(d)]))%47) * time.Millisecond
		select {
		case <-c.Done():
			return Status{}, false, c.Err()
		case <-time.After(delay):
		}
	}
}

func (r *Repository) recoverOnce(c context.Context, a Actor, in Input, d string) (Status, bool, error) {
	tx, e := r.pool.BeginTx(c, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if e != nil {
		return Status{}, false, e
	}
	defer tx.Rollback(c)
	if assetOperation(in.Operation) {
		// Replay is not a cache read: preserve the same binding-first source
		// fence as publication before acquiring actor/membership locks.
		preflight, e := preflightAsset(c, tx, a, in.AssetID)
		if e != nil {
			return Status{}, false, e
		}
		if preflight.libraryID != in.LibraryID {
			return Status{}, false, ErrNotFound
		}
		kind, e := access.LockDerivativeSourceBinding(c, tx, preflight.assetID, preflight.libraryID)
		if e != nil {
			return Status{}, false, hideSource(e)
		}
		x, e := authAsset(c, tx, a, in.AssetID, true, true)
		if e != nil {
			return Status{}, false, e
		}
		if x.revisionID != in.RevisionID {
			return Status{}, false, ErrRevision
		}
		if e = access.LockCurrentAssetSourceAuthority(c, tx, x.assetID, x.libraryID, kind); e != nil {
			return Status{}, false, hideSource(e)
		}
		if e = access.RequireCurrentAssetSourceAuthority(c, tx, x.assetID, x.libraryID); e != nil {
			return Status{}, false, hideSource(e)
		}
	}
	if _, e = authLibrary(c, tx, a, in.LibraryID, true, true); e != nil {
		return Status{}, false, e
	}
	var replayMember memberState
	if incarnationOperation(in.Operation) {
		if _, e = lockAlbum(c, tx, in.AlbumID, in.LibraryID); e != nil {
			return Status{}, false, e
		}
		member, memberErr := lockMember(c, tx, in.AlbumID, in.AssetID, in.LibraryID)
		if memberErr != nil {
			return Status{}, false, memberErr
		}
		if !member.exists {
			return Status{}, false, ErrNotFound
		}
		replayMember = member
		if captionOperation(in.Operation) {
			if _, e = lockCaption(c, tx, in.AlbumID, in.AssetID, in.LibraryID, member.ordinal); e != nil {
				return Status{}, false, e
			}
		} else if in.Operation == Remove || in.Operation == MoveMember {
			order, orderErr := lockOrder(c, tx, in.AlbumID, in.AssetID, in.LibraryID, member.ordinal)
			if orderErr != nil {
				return Status{}, false, orderErr
			}
			if !order.exists {
				return Status{}, false, ErrNotFound
			}
		}
	}
	q, found, e := readReplay(c, tx, in.LibraryID, a.UserID, in.IdempotencyKey)
	if e != nil || !found {
		return Status{}, false, e
	}
	if q.digest != d {
		return Status{}, false, ErrReplayConflict
	}
	if incarnationOperation(in.Operation) && (q.memberOrdinal == 0 || q.memberOrdinal != replayMember.ordinal) {
		return Status{}, false, ErrNotFound
	}
	s, e := readStatus(c, tx, q.albumID, in.LibraryID)
	if e == nil {
		s.Replayed = true
	}
	return s, true, e
}

func (r *Repository) albumLibrary(ctx context.Context, albumID string) (string, error) {
	var libraryID string
	err := r.pool.QueryRow(ctx, `SELECT library_id::text FROM carlina.album_states WHERE album_id=$1::uuid`, albumID).Scan(&libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return libraryID, nil
}
func normalActor(a Actor, write bool) (Actor, error) {
	var e error
	if a.UserID, e = uuid(a.UserID); e != nil {
		return a, e
	}
	if a.SessionID, e = uuid(a.SessionID); e != nil {
		return a, e
	}
	a.CSRFHash = strings.ToLower(strings.TrimSpace(a.CSRFHash))
	a.RequestID = norm.NFC.String(strings.TrimSpace(a.RequestID))
	if write && (!sha256Hex(a.CSRFHash) || !validRequestID(a.RequestID)) {
		return a, ErrInvalidInput
	}
	return a, nil
}
func normalInput(in Input) (Input, error) {
	var e error
	if in.IdempotencyKey = norm.NFC.String(strings.TrimSpace(in.IdempotencyKey)); !validBoundedText(in.IdempotencyKey, 1, 512) {
		return in, ErrInvalidInput
	}
	if in.BeforeOrdinal < 0 {
		return in, ErrInvalidInput
	}
	switch in.Operation {
	case Create:
		if in.LibraryID, e = uuid(in.LibraryID); e != nil {
			return in, ErrInvalidInput
		}
		if in.AlbumID != "" || in.AssetID != "" || in.RevisionID != "" || in.ExpectedGeneration != 0 || in.ExpectedCaptionGeneration != 0 || in.Caption != "" || in.RestoreCaptionRevisionID != "" || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.Name, e = title(in.Name)
	case Rename:
		if in.LibraryID != "" || in.AssetID != "" || in.RevisionID != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration != 0 || in.Caption != "" || in.RestoreCaptionRevisionID != "" || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
		if e == nil {
			in.Name, e = title(in.Name)
		}
	case Archive, Reactivate:
		if in.LibraryID != "" || in.Name != "" || in.AssetID != "" || in.RevisionID != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration != 0 || in.Caption != "" || in.RestoreCaptionRevisionID != "" || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
	case Add, Remove, SetCover:
		if in.LibraryID != "" || in.Name != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration != 0 || in.Caption != "" || in.RestoreCaptionRevisionID != "" || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
		if e == nil {
			in.AssetID, e = uuid(in.AssetID)
		}
		if e == nil {
			in.RevisionID, e = uuid(in.RevisionID)
		}
	case ClearCover:
		if in.LibraryID != "" || in.Name != "" || in.AssetID != "" || in.RevisionID != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration != 0 || in.Caption != "" || in.RestoreCaptionRevisionID != "" || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
	case SetCaption:
		if in.LibraryID != "" || in.Name != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration < 0 || in.RestoreCaptionRevisionID != "" || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
		if e == nil {
			in.AssetID, e = uuid(in.AssetID)
		}
		if e == nil {
			in.RevisionID, e = uuid(in.RevisionID)
		}
		if e == nil {
			in.Caption, e = captionText(in.Caption)
		}
	case ClearCaption:
		if in.LibraryID != "" || in.Name != "" || in.Caption != "" || in.RestoreCaptionRevisionID != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration < 1 || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
		if e == nil {
			in.AssetID, e = uuid(in.AssetID)
		}
		if e == nil {
			in.RevisionID, e = uuid(in.RevisionID)
		}
	case RestoreCaption:
		if in.LibraryID != "" || in.Name != "" || in.Caption != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration < 1 || in.BeforeOrdinal != 0 {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
		if e == nil {
			in.AssetID, e = uuid(in.AssetID)
		}
		if e == nil {
			in.RevisionID, e = uuid(in.RevisionID)
		}
		if e == nil {
			in.RestoreCaptionRevisionID, e = uuid(in.RestoreCaptionRevisionID)
		}
	case MoveMember:
		if in.LibraryID != "" || in.Name != "" || in.ExpectedGeneration < 1 || in.ExpectedCaptionGeneration != 0 || in.Caption != "" || in.RestoreCaptionRevisionID != "" {
			return in, ErrInvalidInput
		}
		in.AlbumID, e = uuid(in.AlbumID)
		if e == nil {
			in.AssetID, e = uuid(in.AssetID)
		}
		if e == nil {
			in.RevisionID, e = uuid(in.RevisionID)
		}
	default:
		e = ErrInvalidInput
	}
	if e != nil {
		return in, ErrInvalidInput
	}
	return in, nil
}
func uuid(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if !uuidRX.MatchString(s) {
		return "", ErrInvalidInput
	}
	return s, nil
}
func title(s string) (string, error) {
	s = norm.NFC.String(strings.TrimSpace(s))
	if !validBoundedText(s, 1, 160) {
		return "", ErrInvalidInput
	}
	return s, nil
}
func captionText(s string) (string, error) {
	s = norm.NFC.String(strings.TrimSpace(s))
	if !validBoundedText(s, 1, 1000) {
		return "", ErrInvalidInput
	}
	return s, nil
}
func validRequestID(value string) bool { return validBoundedText(strings.TrimSpace(value), 1, 128) }
func validBoundedText(value string, minimum, maximum int) bool {
	if !utf8.ValidString(value) || len([]rune(value)) < minimum || len([]rune(value)) > maximum || strings.TrimSpace(value) != value {
		return false
	}
	for _, runeValue := range value {
		if runeValue < 0x20 || (runeValue >= 0x7f && runeValue <= 0x9f) {
			return false
		}
	}
	return true
}
func sha256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return false
		}
	}
	return true
}
func digestInput(in Input) string {
	b, _ := json.Marshal(struct {
		Library, Album, Asset, Revision, Name, Caption, RestoreCaptionRevision string
		Gen, CaptionGen, BeforeOrdinal                                         int64
		Op                                                                     Operation
	}{in.LibraryID, in.AlbumID, in.AssetID, in.RevisionID, in.Name, in.Caption, in.RestoreCaptionRevisionID, in.ExpectedGeneration, in.ExpectedCaptionGeneration, in.BeforeOrdinal, in.Operation})
	x := sha256.Sum256(b)
	return hex.EncodeToString(x[:])
}
func hideSource(e error) error {
	if errors.Is(e, access.ErrSourceAuthorityLost) {
		return ErrNotFound
	}
	return e
}
func assetOperation(op Operation) bool {
	return op == Add || op == Remove || op == SetCover || op == MoveMember || captionOperation(op)
}
func captionOperation(op Operation) bool {
	return op == SetCaption || op == ClearCaption || op == RestoreCaption
}
func orderOperation(op Operation) bool { return op == Add || op == Remove || op == MoveMember }
func incarnationOperation(op Operation) bool {
	return op == Add || op == Remove || op == MoveMember || captionOperation(op)
}
func duplicateKey(e error) bool { var p *pgconn.PgError; return errors.As(e, &p) && p.Code == "23505" }
func classify(e error) error {
	if e == nil || errors.Is(e, ErrNotFound) || errors.Is(e, ErrInvalidInput) || errors.Is(e, ErrGeneration) || errors.Is(e, ErrAccessDenied) || errors.Is(e, ErrRevision) || errors.Is(e, ErrReplayConflict) {
		return e
	}
	if database.IsTransactionConflict(e) || duplicateKey(e) {
		return ErrGeneration
	}
	return e
}
func nullUUID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

type albumCursor struct {
	Version, LibraryID string
	Generation         int64
	Archived           bool
	Name, ID           string
}

type itemCursor struct {
	Version, AlbumID    string
	Rank                string
	Generation, Ordinal int64
}

func encodeItemCursor(cursor itemCursor) string {
	document, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(document)
}
func decodeItemCursor(value string) (itemCursor, error) {
	var cursor itemCursor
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
	if cursor.Version != itemCursorVersion || cursor.Generation < 1 || cursor.Ordinal < 1 || !validRank(cursor.Rank) {
		return cursor, ErrCursor
	}
	if cursor.AlbumID, err = uuid(cursor.AlbumID); err != nil {
		return cursor, ErrCursor
	}
	return cursor, nil
}

func validRank(value string) bool {
	// optional sign plus at most 64 integer and 64 fractional digits
	if len(value) == 0 || len(value) > 130 {
		return false
	}
	if value[0] == '-' {
		value = value[1:]
	}
	parts := strings.Split(value, ".")
	if len(parts) > 2 || len(parts[0]) == 0 || len(parts[0]) > 64 || (len(parts) == 2 && (len(parts[1]) == 0 || len(parts[1]) > 64)) {
		return false
	}
	for _, part := range parts {
		for _, r := range part {
			if r < '0' || r > '9' {
				return false
			}
		}
	}
	return true
}
func cursorRank(value string) string {
	if value == "" {
		return "0"
	}
	return value
}

func encodeCursor(c albumCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}
func decodeCursor(v string) (albumCursor, error) {
	var c albumCursor
	if len(v) == 0 || len(v) > 8192 {
		return c, ErrCursor
	}
	b, e := base64.RawURLEncoding.DecodeString(v)
	if e != nil || len(b) == 0 || len(b) > 4096 || !utf8.Valid(b) {
		return c, ErrCursor
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	if e = decoder.Decode(&c); e != nil {
		return c, ErrCursor
	}
	if e = decoder.Decode(&struct{}{}); !errors.Is(e, io.EOF) {
		return c, ErrCursor
	}
	if c.Version != cursorVersion || c.Generation < 0 {
		return c, ErrCursor
	}
	if c.LibraryID, e = uuid(c.LibraryID); e != nil {
		return c, ErrCursor
	}
	if c.ID, e = uuid(c.ID); e != nil {
		return c, ErrCursor
	}
	if c.Name, e = title(c.Name); e != nil {
		return c, ErrCursor
	}
	return c, nil
}

var _ = sql.NullString{}
var _ = catalog.TimelineItem{}
