package photolist

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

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
	// Smart albums have the photos that their selection finds. Only those who may
	// change the album get the selection.
	Smart     bool            `json:"smart"`
	Selection json.RawMessage `json:"selection,omitempty"`
	// Fills names the conditions in the selection of a single album. What this person
	// may not see has no name.
	Fills []Label `json:"fills,omitempty"`
	// Order is "date", the oldest first, or "hand".
	Order   string    `json:"order"`
	Created time.Time `json:"created"`
	// Photos counts those that this person may see. From and Until are the days of
	// the first and the last of them, if they have a date.
	Photos int     `json:"photos"`
	From   *string `json:"from,omitempty"`
	Until  *string `json:"until,omitempty"`
	// Unavailable says that the photos of a smart album by meaning cannot be found
	// now, for example because the model does not answer. They are not counted then.
	Unavailable bool `json:"unavailable,omitempty"`
	// Cover has up to three photos: the chosen one, and then the newest.
	Cover []Photo      `json:"cover"`
	May   MayWithAlbum `json:"may"`

	// covers are the IDs of the photos in Cover.
	covers []string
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
		search, err := newSearch(ctx, transaction, repository, userID, Selection{})
		if err != nil {
			return err
		}
		if albums, err = search.knownAlbums(ctx, id); err != nil {
			return fmt.Errorf("read albums: %w", err)
		}
		if err := search.describe(ctx, albums); err != nil {
			return fmt.Errorf("read the photos of albums: %w", err)
		}
		if id != nil && len(albums) > 0 && albums[0].Unavailable && !albums[0].May.Change {
			return ErrNoAnswer // nobody knows whether this person sees a photo in it
		}
		albums = slices.DeleteFunc(albums, func(album Album) bool { return album.Photos == 0 && !album.May.Change })
		if id != nil && len(albums) > 0 && albums[0].Smart && albums[0].May.Change {
			if albums[0].Fills, err = search.labels(ctx, albums[0].Selection); err != nil {
				return err
			}
		}
		var covers []string
		for index := range albums {
			covers = append(covers, albums[index].covers...)
			if !albums[index].May.Change {
				albums[index].Selection = nil
			}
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
			album := &albums[index]
			album.Cover = []Photo{}
			for _, id := range album.covers {
				if photo, shown := loaded[id]; shown {
					album.Cover = append(album.Cover, photo)
				}
			}
		}
		return nil
	})
	slices.SortFunc(albums, func(a, b Album) int {
		until := func(album Album) string {
			if album.Until == nil {
				return ""
			}
			return *album.Until
		}
		empty := func(album Album) int {
			if album.Photos == 0 && !album.Unavailable {
				return 0
			}
			return 1
		}
		return cmp.Or(empty(a)-empty(b), strings.Compare(until(b), until(a)),
			strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), strings.Compare(a.ID, b.ID))
	})
	return albums, err
}

// knownAlbums are those that the person may see if there is a photo in them.
func (search *search) knownAlbums(ctx context.Context, id *string) ([]Album, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT album.album_id::text, album.name, album.description, album.library_id::text, album.private, album.photo_order, album.selection, album.created_at,
			`+MayChangeAlbumSQL+`, `+MayHideAlbumSQL+`
		FROM carlina.albums AS album
		JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = $1::uuid
		WHERE album.library_id = ANY($2::uuid[]) AND `+VisibleAlbumSQL+` AND ($3::uuid IS NULL OR album.album_id = $3::uuid)`,
		search.userID, search.libraries(), id)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (album Album, err error) {
		err = row.Scan(&album.ID, &album.Name, &album.Description, &album.Library, &album.Private, &album.Order, &album.Selection, &album.Created, &album.May.Change, &album.May.Hide)
		album.Smart = album.Selection != nil
		return album, err
	})
}

// describe adds the number, the days and the covers of the photos that the person
// sees in the albums. Each smart album is a question of its own.
func (search *search) describe(ctx context.Context, albums []Album) error {
	known := map[string]*Album{}
	unasked := unaskedTexts{userID: search.userID}
	for index := range albums {
		album := &albums[index]
		if !album.Smart {
			known[album.ID] = album
			continue
		}
		some, err := search.and(ctx, smartAlbum(album.ID, album.Library, string(album.Selection)))
		if more, unknown := errors.AsType[unaskedTexts](err); unknown {
			unasked.space, unasked.texts = more.space, append(unasked.texts, more.texts...)
			continue
		}
		if _, album.Unavailable = errors.AsType[Unavailable](err); album.Unavailable {
			continue
		}
		if err != nil {
			return err
		}
		rows, _ := some.query(ctx, `
			WITH chosen AS MATERIALIZED (
				SELECT photo.asset_id, photo.taken_at, `+taken.day+` AS day FROM carlina.listed_photos AS photo WHERE `+some.where+`
			)
			SELECT count(*)::integer, min(day)::text, max(day)::text,
				ARRAY(SELECT asset_id::text FROM chosen ORDER BY taken_at DESC, asset_id LIMIT 3)
			FROM chosen`)
		if _, err := pgx.ForEachRow(rows, []any{&album.Photos, &album.From, &album.Until, &album.covers}, func() error { return nil }); err != nil {
			return err
		}
	}
	if len(unasked.texts) > 0 {
		return unasked // all of them at once
	}
	chosen := len(search.arguments) + 1
	rows, _ := search.query(ctx, fmt.Sprintf(`
		SELECT album.album_id::text, count(*)::integer, min(%[1]s)::text, max(%[1]s)::text,
			(array_agg(photo.asset_id::text ORDER BY photo.asset_id IS NOT DISTINCT FROM album.cover_id DESC, photo.taken_at DESC, photo.asset_id))[1:3]
		FROM carlina.albums AS album JOIN carlina.album_photos AS member USING (album_id)
		JOIN carlina.listed_photos AS photo ON photo.asset_id = member.asset_id
		WHERE album.album_id = ANY($%[2]d::uuid[]) AND %[3]s GROUP BY album.album_id`, taken.day, chosen, search.where), slices.Collect(maps.Keys(known)))
	var id string
	var shown Album
	_, err := pgx.ForEachRow(rows, []any{&id, &shown.Photos, &shown.From, &shown.Until, &shown.covers}, func() error {
		album := known[id]
		album.Photos, album.From, album.Until, album.covers = shown.Photos, shown.From, shown.Until, shown.covers
		shown = Album{}
		return nil
	})
	return err
}

// CheckSmartAlbum says what is wrong with the selection of a smart album. What is
// shared has to mean the same for everybody, apart from the photos that they do
// not see.
func CheckSmartAlbum(ctx context.Context, transaction pgx.Tx, userID, library, text string, private bool) error {
	selection, err := ParseSelection(text)
	if err != nil {
		return err
	}
	if selection.trash {
		return InputError("an album cannot have photos from the trash")
	}
	if selection.mine && !private {
		return InputError("an album for the library cannot depend on your own favourites, stars or albums")
	}
	search, err := newSearch(ctx, transaction, &Repository{}, userID, Selection{})
	if err != nil {
		return err
	}
	// The conditions become SQL, but nobody looks for the photos.
	if _, err := smartAlbum("", library, text)(ctx, search); err != nil {
		return err
	}
	if len(search.missing) > 0 {
		return InputError("something that the selection names is gone")
	}
	if search.private && !private {
		return InputError("an album for the library cannot be made from a private one")
	}
	return nil
}
