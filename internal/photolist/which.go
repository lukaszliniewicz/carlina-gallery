package photolist

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

// Which says which photos a change or a question is about: some by their IDs, or
// all of a selection.
type Which struct {
	Photos    []string        `json:"photos"`
	Selection json.RawMessage `json:"selection"`
	// Expected is how many photos the person thinks the selection has.
	Expected *int `json:"expected"`
}

// OtherNumber is how many photos a selection has, if that is not the expected
// number.
type OtherNumber int

func (number OtherNumber) Error() string {
	return fmt.Sprintf("the selection has %d photos by now", int(number))
}

const maximumPhotos = 10_000

// ids returns those that somebody has named, each of them once.
func (which Which) ids() ([]string, error) {
	if (which.Photos == nil) == (which.Selection == nil) {
		return nil, InputError(`say which photos, with either "photos" or "selection"`)
	}
	if which.Selection != nil && which.Expected == nil {
		return nil, InputError(`a selection needs the number of photos that are "expected"`)
	}
	if len(which.Photos) > maximumPhotos {
		return nil, InputError(fmt.Sprintf("these are more than %d photos, a selection can have more", maximumPhotos))
	}
	ids := make([]string, 0, len(which.Photos))
	known := map[string]bool{}
	for _, text := range which.Photos {
		var id pgtype.UUID
		if id.Scan(text) != nil {
			return nil, InputError("a photo has no valid ID")
		}
		if text = id.String(); !known[text] {
			ids, known[text] = append(ids, text), true
		}
	}
	return ids, nil
}

// Choose returns the IDs of the photos. Those of a selection are the ones that
// the person sees, the oldest first. Named ones are not checked.
func (repository *Repository) Choose(ctx context.Context, userID string, which Which) ([]string, error) {
	ids, err := which.ids()
	if err != nil || which.Selection == nil {
		return ids, err
	}
	if ids, err = repository.Selected(ctx, userID, string(which.Selection)); err == nil && len(ids) != *which.Expected {
		err = OtherNumber(len(ids))
	}
	return ids, err
}

// Selected returns the IDs of the photos of a selection that the person sees, the
// oldest first.
func (repository *Repository) Selected(ctx context.Context, userID, text string) (ids []string, err error) {
	selection, err := ParseSelection(text)
	if err != nil {
		return nil, err
	}
	err = repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, selection)
		if err != nil {
			return err
		}
		if len(search.missing) > 0 { // {"not": …} would now mean more photos than before
			return InputError("something that the selection names is gone, so nothing has changed")
		}
		rows, _ := search.query(ctx, `
			SELECT photo.asset_id::text FROM carlina.listed_photos AS photo WHERE `+search.where+` ORDER BY photo.taken_at, photo.asset_id`)
		if ids, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("read the photos of a selection: %w", err)
		}
		return nil
	})
	return ids, err
}

// Original is what a download needs to know about a photo.
type Original struct {
	ID, Name string
	Bytes    int64
	// Taken is when the photo was taken, or added if nobody knows. Without a time
	// zone it is what the clock showed, as UTC.
	Taken time.Time
	// Unavailable says that its source cannot be reached, whoever asks.
	Unavailable bool
	// PlaceWithheld says that this person must not have the file, because the exact
	// place is in it.
	PlaceWithheld bool
}

// Originals returns those of the photos that the person can download now, the
// oldest first. Photos in the trash cannot be downloaded.
func (repository *Repository) Originals(ctx context.Context, userID string, which Which) ([]Original, error) {
	ids, err := which.ids()
	if err != nil {
		return nil, err
	}
	selection := Selection{matches: photosWith(ids)}
	if which.Selection != nil {
		if selection, err = ParseSelection(string(which.Selection)); err != nil {
			return nil, err
		}
		if selection.trash {
			return nil, InputError("photos in the trash cannot be downloaded")
		}
	}
	var originals []Original
	err = repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, selection)
		if err != nil {
			return err
		}
		viewer := search.argument(userID)
		rows, _ := search.query(ctx, `
			SELECT photo.asset_id::text, photo.name, revision.byte_length, CASE photo.taken_from WHEN 'import' THEN photo.added_at
				ELSE (photo.taken_at - make_interval(mins => COALESCE(photo.taken_offset, 0))) AT TIME ZONE 'UTC' END,
				photo.origin_id IN (SELECT source.source_binding_id FROM carlina.source_bindings AS source
					WHERE source.unavailable_since IS NOT NULL OR NOT `+nextcloudsettings.ConnectedSourceSQL+`),
				`+access.PlaceWithheldSQL+`
			FROM carlina.listed_photos AS photo JOIN carlina.asset_revisions AS revision USING (revision_id)
			JOIN carlina.library_memberships AS membership ON membership.library_id = revision.library_id AND membership.user_id = `+viewer+`::uuid
			WHERE `+search.where+` ORDER BY photo.taken_at, photo.asset_id`)
		if originals, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Original]); err != nil {
			return fmt.Errorf("read what to download: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if which.Selection != nil && len(originals) != *which.Expected {
		return nil, OtherNumber(len(originals))
	}
	if len(originals) == 0 {
		return nil, ErrNotFound
	}
	return originals, nil
}

// A Summary says what some photos have in common.
type Summary struct {
	Photos int     `json:"photos"`
	Bytes  int64   `json:"bytes"`
	Tags   []Given `json:"tags"`
	Albums []Given `json:"albums"`
}

// Given is a tag or an album, with how many of the photos have it.
type Given struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Photos int    `json:"photos"`
}

// Summary has the hundred most frequent tags and albums. It changes nothing, so a
// selection does not need the number of its photos.
func (repository *Repository) Summary(ctx context.Context, userID string, which Which) (Summary, error) {
	expected := which.Expected
	if expected == nil {
		which.Expected = new(int)
	}
	ids, err := which.ids()
	if err != nil {
		return Summary{}, err
	}
	// Named photos can also be in the trash.
	selection := Selection{trash: true, matches: photosWith(ids)}
	if which.Selection != nil {
		if selection, err = ParseSelection(string(which.Selection)); err != nil {
			return Summary{}, err
		}
	}
	summary := Summary{Tags: []Given{}, Albums: []Given{}}
	err = repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, selection)
		if err != nil {
			return err
		}
		viewer := search.argument(userID)
		rows, _ := search.query(ctx, `
			WITH chosen AS MATERIALIZED (
				SELECT photo.asset_id, photo.revision_id FROM carlina.listed_photos AS photo WHERE `+search.where+`
			)
			SELECT 'photos', '', '', count(*)::integer, COALESCE(sum(revision.byte_length), 0)::bigint
			FROM chosen JOIN carlina.asset_revisions AS revision USING (revision_id)
			UNION ALL (
				SELECT 'tag', (array_agg(tag_id::text ORDER BY tag.from_file, tag.deprecated, tag_id))[1], (array_agg(tag.name ORDER BY tag.from_file, tag.deprecated, tag_id))[1],
					count(DISTINCT asset_id)::integer AS photos, 0
				FROM chosen JOIN carlina.photo_tags USING (asset_id) JOIN `+phototags.NamesSQL+` AS tag USING (tag_id)
				GROUP BY tag.called ORDER BY photos DESC, tag.called LIMIT 100
			) UNION ALL (
				SELECT 'album', album.album_id::text, album.name, member.photos, 0
				FROM (SELECT album_id, count(*)::integer AS photos FROM chosen JOIN carlina.album_photos USING (asset_id) GROUP BY album_id) AS member
				JOIN carlina.albums AS album USING (album_id)
				JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = `+viewer+`::uuid
				WHERE `+VisibleAlbumSQL+`
				ORDER BY member.photos DESC, lower(album.name), album.album_id LIMIT 100
			)`)
		var kind string
		var given Given
		var bytes int64
		if _, err := pgx.ForEachRow(rows, []any{&kind, &given.ID, &given.Name, &given.Photos, &bytes}, func() error {
			switch kind {
			case "tag":
				summary.Tags = append(summary.Tags, given)
			case "album":
				summary.Albums = append(summary.Albums, given)
			default:
				summary.Photos, summary.Bytes = given.Photos, bytes
			}
			return nil
		}); err != nil {
			return fmt.Errorf("sum up photos: %w", err)
		}
		return nil
	})
	if err == nil && which.Selection != nil && expected != nil && summary.Photos != *expected {
		err = OtherNumber(summary.Photos)
	}
	return summary, err
}

// Within returns those of the named photos that are in the selection and that the
// person sees.
func (repository *Repository) Within(ctx context.Context, userID string, which Which) ([]string, error) {
	named, err := Which{Photos: which.Photos}.ids()
	if err != nil {
		return nil, err
	}
	selection, err := ParseSelection(string(which.Selection))
	if err != nil {
		return nil, err
	}
	var within []string
	err = repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, selection)
		if err != nil {
			return err
		}
		rows, _ := search.query(ctx, `
			SELECT photo.asset_id::text FROM carlina.listed_photos AS photo
			WHERE photo.asset_id = ANY(`+search.argument(named)+`::uuid[]) AND `+search.where)
		if within, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("find photos in a selection: %w", err)
		}
		return nil
	})
	return within, err
}

// Libraries returns those of the photos that the person sees, with the role of the
// person in each.
func (repository *Repository) Libraries(ctx context.Context, userID string, ids []string) (map[string]string, error) {
	roles := map[string]string{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		photos, err := See(ctx, transaction, userID, ids)
		for _, photo := range photos {
			roles[photo.Library] = photo.Role
		}
		return err
	})
	return roles, err
}

// Seen is a photo that a person sees, with what decides how they may change it.
type Seen struct {
	ID, Library, Version string
	// State is "active", or that of a photo in the trash or on its way.
	State string
	Role  string
	// Own says that this person has added it.
	Own bool
	// Fixed is why this person cannot move the photo to the trash or back, and FixedFile
	// why they cannot give its file another name or folder.
	Fixed, FixedFile string
}

// See returns the photos that a person sees at this moment, in the given order.
func See(ctx context.Context, transaction pgx.Tx, userID string, ids []string) ([]Seen, error) {
	rows, _ := transaction.Query(ctx, `
		SELECT asset.asset_id::text, asset.library_id::text, revision.revision_id::text, asset.state, membership.role,
			`+ownSQL+`, `+fixedSQL+`, `+fixedFileSQL+`
		FROM unnest($2::uuid[]) WITH ORDINALITY AS wanted (asset_id, position)
		JOIN carlina.listed_photos AS photo ON photo.asset_id = wanted.asset_id
		`+shownSQL+`
		LEFT JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = photo.asset_id
		LEFT JOIN carlina.source_objects AS source_object ON source_object.source_object_id = source_asset.source_object_id
		LEFT JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = source_asset.source_binding_id
		WHERE `+visibleSQL+`
		ORDER BY wanted.position`, userID, ids)
	photos, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Seen])
	if err != nil {
		return nil, fmt.Errorf("read what a person may change: %w", err)
	}
	return photos, nil
}
