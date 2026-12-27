package photolist

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

type AlbumName struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Album struct {
	AlbumName
	Description string `json:"description"`
	Library     string `json:"library"`
	// Private albums are those that the person who asks has created for themselves.
	Private bool `json:"private"`
	Smart   bool `json:"smart"`
	// Order is "date", the oldest first, or "hand".
	Order string `json:"order"`
	// Photos counts those that this person may see. From and Until are the days of
	// the first and the last of them, if they have a date.
	Photos int     `json:"photos"`
	From   *string `json:"from,omitempty"`
	Until  *string `json:"until,omitempty"`
	// Cover has up to three photos: the chosen one, and then the newest.
	Cover []Photo      `json:"cover"`
	May   MayWithAlbum `json:"may"`
}

type MayWithAlbum struct {
	Change bool `json:"change"`
	// Hide is about sharing a private album and taking it back.
	Hide bool `json:"hide"`
}

// These are the rules for "album" as a member of its library ("membership"). An
// album without a visible photo is there only for those who may change it, because
// its name says something about what is hidden.
//
// Viewers can have private albums, but they cannot give one to the library.
const (
	VisibleAlbumSQL   = `(NOT album.private OR album.created_by = membership.user_id)`
	MayChangeAlbumSQL = `(album.private OR membership.role <> 'viewer')`
	MayHideAlbumSQL   = `(album.created_by = membership.user_id AND membership.role <> 'viewer')`
)

// Albums returns those of all libraries of a person, the latest first. Empty ones
// come before them, because somebody is about to fill them.
func (repository *Repository) Albums(ctx context.Context, userID string) ([]Album, error) {
	return repository.albums(ctx, userID, nil)
}

// Album returns one album, or ErrNotFound if this person may not see it.
func (repository *Repository) Album(ctx context.Context, userID, id string) (Album, error) {
	if !isID(id) {
		return Album{}, ErrNotFound
	}
	albums, err := repository.albums(ctx, userID, &id)
	if err != nil {
		return Album{}, err
	}
	if len(albums) == 0 {
		return Album{}, ErrNotFound
	}
	return albums[0], nil
}

func (repository *Repository) albums(ctx context.Context, userID string, id *string) ([]Album, error) {
	albums := []Album{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, userID, Selection{})
		if err != nil {
			return err
		}
		libraries, viewer, only := search.argument(search.libraries()), search.argument(userID), search.argument(id)
		rows, _ := search.query(ctx, `
			WITH known AS MATERIALIZED (
				SELECT album.*, `+MayChangeAlbumSQL+` AS may_change, `+MayHideAlbumSQL+` AS may_hide
				FROM carlina.albums AS album
				JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = `+viewer+`::uuid
				WHERE album.library_id = ANY(`+libraries+`::uuid[]) AND `+VisibleAlbumSQL+` AND (`+only+`::uuid IS NULL OR album.album_id = `+only+`::uuid)
			)
			SELECT album.album_id::text, album.name, album.description, album.library_id::text, album.private, album.photo_order,
				COALESCE(shown.photos, 0), shown.first::text, shown.last::text, COALESCE(shown.cover, '{}')::text[], album.may_change, album.may_hide
			FROM known AS album LEFT JOIN (
				SELECT known.album_id, count(*)::integer AS photos, min(`+taken.day+`) AS first, max(`+taken.day+`) AS last,
					(array_agg(photo.asset_id ORDER BY photo.asset_id IS NOT DISTINCT FROM known.cover_id DESC, photo.taken_at DESC, photo.asset_id))[1:3] AS cover
				FROM known JOIN carlina.album_photos AS member USING (album_id)
				JOIN carlina.listed_photos AS photo ON photo.asset_id = member.asset_id
				WHERE `+search.where+` GROUP BY known.album_id
			) AS shown USING (album_id)
			WHERE album.may_change OR shown.photos > 0
			ORDER BY shown.photos IS NOT NULL, shown.last DESC NULLS LAST, lower(album.name), album.album_id`)
		var album Album
		var cover, covers []string
		wanted := [][]string{}
		if _, err := pgx.ForEachRow(rows, []any{&album.ID, &album.Name, &album.Description, &album.Library, &album.Private, &album.Order,
			&album.Photos, &album.From, &album.Until, &cover, &album.May.Change, &album.May.Hide}, func() error {
			albums, wanted, covers = append(albums, album), append(wanted, cover), append(covers, cover...)
			album, cover = Album{}, nil
			return nil
		}); err != nil {
			return fmt.Errorf("read albums: %w", err)
		}
		photos, err := Load(ctx, transaction, userID, covers)
		if err != nil {
			return err
		}
		loaded := map[string]Photo{}
		for _, photo := range photos {
			loaded[photo.ID] = photo
		}
		for index := range albums {
			albums[index].Cover = []Photo{}
			for _, id := range wanted[index] {
				if photo, shown := loaded[id]; shown {
					albums[index].Cover = append(albums[index].Cover, photo)
				}
			}
		}
		return nil
	})
	return albums, err
}
