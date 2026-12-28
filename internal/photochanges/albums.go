package photochanges

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
)

// addToAlbum puts photos at the end of an album.
type addToAlbum struct {
	album string
	// positions are those of photos that were in the album before, and cover is the
	// one that stood for it.
	positions map[string]int32
	cover     string
}

type removeFromAlbum struct{ album string }

// Whether somebody may change an album depends on the album.
func (adding *addToAlbum) rules() rules        { return rules{photos: 1000} }
func (removing *removeFromAlbum) rules() rules { return rules{photos: 1000} }

func (adding *addToAlbum) apply(ctx context.Context, batch *batch) error {
	library, err := albums.Lock(ctx, batch.Tx, batch.actor.UserID, adding.album)
	if err != nil {
		return err
	}
	rows, _ := batch.Query(ctx, `
		SELECT asset_id::text FROM carlina.album_photos WHERE album_id = $1::uuid AND asset_id = ANY($2::uuid[])`, adding.album, batch.ids())
	present, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	inAlbum := setOf(present)
	var ids []string
	var positions []*int32
	for _, photo := range batch.photos {
		switch {
		case inAlbum[photo.ID]:
			batch.unchanged++
			continue
		case photo.Library != library:
			batch.refuse(photo.ID, OtherLibrary)
			continue
		}
		var before *int32
		if position, ok := adding.positions[photo.ID]; ok {
			before = &position
		}
		ids, positions = append(ids, photo.ID), append(positions, before)
		batch.done(photo.ID, map[string]any{"remove_from_album": adding.album})
	}
	if len(ids) == 0 {
		return nil
	}
	if _, err := batch.Exec(ctx, `
		INSERT INTO carlina.album_photos (album_id, asset_id, position)
		SELECT $1::uuid, added.asset_id, COALESCE(added.position, last.position + added.place)
		FROM unnest($2::uuid[], $3::integer[]) WITH ORDINALITY AS added (asset_id, position, place),
			(SELECT COALESCE(max(position), 0) AS position FROM carlina.album_photos WHERE album_id = $1::uuid) AS last`,
		adding.album, ids, positions); err != nil {
		return err
	}
	if adding.cover == "" {
		return nil
	}
	_, err = batch.Exec(ctx, `
		UPDATE carlina.albums SET cover_id = $2::uuid WHERE album_id = $1::uuid AND cover_id IS NULL AND $2::uuid = ANY($3::uuid[])`,
		adding.album, adding.cover, ids)
	return err
}

func (removing *removeFromAlbum) apply(ctx context.Context, batch *batch) error {
	if _, err := albums.Lock(ctx, batch.Tx, batch.actor.UserID, removing.album); err != nil {
		return err
	}
	rows, _ := batch.Query(ctx, `
		SELECT member.asset_id::text, member.position, album.cover_id IS NOT DISTINCT FROM member.asset_id
		FROM carlina.album_photos AS member JOIN carlina.albums AS album USING (album_id)
		WHERE member.album_id = $1::uuid AND member.asset_id = ANY($2::uuid[])`, removing.album, batch.ids())
	batch.removed = &removed{album: removing.album, positions: map[string]int32{}}
	var id string
	var position int32
	var isCover bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &position, &isCover}, func() error {
		batch.removed.positions[id] = position
		if isCover {
			batch.removed.cover = id
		}
		return nil
	}); err != nil {
		return err
	}
	for _, photo := range batch.photos {
		if _, ok := batch.removed.positions[photo.ID]; !ok {
			batch.unchanged++
			continue
		}
		batch.removed.photos = append(batch.removed.photos, photo.ID)
		batch.done(photo.ID)
	}
	_, err := batch.Exec(ctx, `
		DELETE FROM carlina.album_photos WHERE album_id = $1::uuid AND asset_id = ANY($2::uuid[])`, removing.album, batch.removed.photos)
	return err
}

// removed are photos that were taken out of an album. One change puts all of them
// back where they were.
type removed struct {
	album     string
	photos    []string
	positions map[string]int32
	cover     string
}

func (all *removed) with(more *removed) *removed {
	if all == nil {
		return more
	}
	if more == nil {
		return all
	}
	all.photos = append(all.photos, more.photos...)
	maps.Copy(all.positions, more.positions)
	all.cover = cmp.Or(all.cover, more.cover)
	return all
}

func (all *removed) undo() []Undo {
	if all == nil || len(all.photos) == 0 {
		return nil
	}
	change := map[string]any{"add_to_album": all.album, "positions": all.positions}
	if all.cover != "" {
		change["cover"] = all.cover
	}
	text, _ := json.Marshal(change)
	return []Undo{{all.photos, text}}
}
