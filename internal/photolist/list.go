// Package photolist answers which photos a person may see, in order and in parts.
package photolist

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// Photo is what every list says about a photo.
type Photo struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Library string `json:"library"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	// As shown, after turning.
	Width  int `json:"width"`
	Height int `json:"height"`
	// Taken is what a clock showed where the photo was taken, if there is a date.
	// Offset is how many minutes that clock was ahead of UTC, if somebody knows.
	Taken   *string   `json:"taken"`
	Offset  *int      `json:"offset"`
	DayOnly bool      `json:"day_only"`
	Added   time.Time `json:"added"`
	// Place is the name of the town, or of the region for a person who may not know
	// more.
	Place string `json:"place,omitempty"`
	// Favourite and the stars are those of the person who asks. Without stars of
	// their own the photo has those of the library.
	Favourite bool         `json:"favourite"`
	Rating    int          `json:"rating,omitempty"`
	Previews  previews.Set `json:"previews"`
	// Trashed is when somebody moved the photo to the trash.
	Trashed *time.Time `json:"trashed,omitempty"`
}

// Query is a part of a list.
type Query struct {
	Selection Selection
	// Sort is "taken" or "added" with the newest first, "taken_oldest",
	// "added_oldest", "name", "album", which is the order by hand in the one album
	// of the selection, or "trashed" for the trash. Nothing means "taken".
	Sort string
	// Month is a month such as "2024-07", or "none" for photos without a date.
	Month string
	// After and Before are places in the list, from an earlier page.
	After, Before string
	Limit         int
}

type Page struct {
	Photos []Photo `json:"photos"`
	// Next and Previous are the places to go on from, or null at the ends.
	Next     *string `json:"next"`
	Previous *string `json:"previous"`
	// Unprepared is how many more photos the order "meaning" could have, if the model
	// knew them already. Only the first page says so.
	Unprepared int `json:"unprepared,omitempty"`
	// Missing names what the selection asks for and is gone.
	Missing []map[string]string `json:"missing,omitempty"`

	// words are those that the order "meaning" is about, if it is about words, and album is
	// the library of the smart album that they come from.
	words, album string
}

type Months struct {
	Months  []Month             `json:"months"`
	Undated Undated             `json:"undated"`
	Missing []map[string]string `json:"missing,omitempty"`
}

type Month struct {
	Month  string `json:"month"`
	Photos int    `json:"photos"`
	// Days is on how many different days they were taken.
	Days int `json:"days"`
	// Width is the sum of the proportions, which says how tall the month is on a
	// page.
	Width float64 `json:"width"`
}

type Undated struct {
	Photos int     `json:"photos"`
	Width  float64 `json:"width"`
}

// An order is by one value, and by photo where that is equal.
type order struct {
	value, kind string
	newestFirst bool
	// date is what decides the month, if the order has months.
	date *date
}

// A date is one of the two that a photo has. The day is null for a photo without
// the date.
type date struct{ column, kind, day, known string }

var (
	taken = date{
		"photo.taken_at", "timestamp",
		"CASE WHEN photo.taken_from <> 'import' THEN photo.taken_at::date END", " AND photo.taken_from <> 'import'",
	}
	added   = date{"photo.added_at", "timestamptz", "(photo.added_at AT TIME ZONE 'UTC')::date", ""}
	trashed = date{"photo.trashed_at", "timestamptz", "(photo.trashed_at AT TIME ZONE 'UTC')::date", " AND photo.trashed_at IS NOT NULL"}
)

// OldestFirstSQL sorts photos by the time they were taken. Those without a date
// come last here, too.
const OldestFirstSQL = `photo.taken_at + CASE photo.taken_from WHEN 'import' THEN interval '4000 years' ELSE interval '0' END`

var orders = map[string]order{
	"":             {taken.column, taken.kind, true, &taken},
	"taken":        {taken.column, taken.kind, true, &taken},
	"added":        {added.column, added.kind, true, &added},
	"taken_oldest": {OldestFirstSQL, taken.kind, false, &taken},
	"added_oldest": {added.column, added.kind, false, &added},
	"name":         {nameKey, "text", false, nil},
	"album":        {"member.position", "integer", false, nil},
	"meaning":      {"COALESCE(ranked.distance, 3)", "float8", false, nil}, // 2 is the largest distance
	"trashed":      {trashed.column, trashed.kind, true, &trashed},
}

// during matches photos from one moment until another. Either may be open.
func (date *date) during(search *search, from, before time.Time) string {
	sql := "TRUE" + date.known
	if !from.IsZero() {
		sql += " AND " + date.column + " >= " + search.argument(from) + "::" + date.kind
	}
	if !before.IsZero() {
		sql += " AND " + date.column + " < " + search.argument(before) + "::" + date.kind
	}
	return sql
}

const maximumLimit = 500

// Repository answers which photos a person may see.
type Repository struct {
	pool *pgxpool.Pool
	// Model is for conditions by meaning. Without it they are Unavailable.
	Model Model
	// ServerFolder says what people call a folder of this server, by the ID that its source
	// has for it.
	ServerFolder func(rootID string) string
}

func New(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

// Page returns a part of a list. It has fewer photos than the limit only at the
// end.
func (repository *Repository) Page(ctx context.Context, userID string, query Query) (Page, error) {
	order, known := orders[query.Sort]
	if !known {
		return Page{}, InputError(`the order has to be "taken", "added", "name", "album", "trashed" or "meaning"`)
	}
	if err := query.Selection.fits(query.Sort); err != nil {
		return Page{}, err
	}
	if query.Limit < 1 || query.Limit > maximumLimit {
		return Page{}, InputError(fmt.Sprintf("the limit has to be from 1 to %d", maximumLimit))
	}
	if query.After != "" && query.Before != "" {
		return Page{}, InputError(`a list goes on either "after" or "before" a place`)
	}
	backwards := query.Before != ""
	place, err := order.parse(query.After + query.Before)
	if err != nil {
		return Page{}, err
	}
	page := Page{Photos: []Photo{}}
	err = repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository, userID, query.Selection)
		if err != nil {
			return err
		}
		if err := search.month(order, query.Month); err != nil {
			return err
		}
		if query.Sort == "album" {
			if slices.Contains(search.smart, query.Selection.album) {
				return InputError("a smart album has no order by hand")
			}
			search.from += " JOIN carlina.album_photos AS member ON member.asset_id = photo.asset_id AND member.album_id = " +
				search.argument(query.Selection.album) + "::uuid"
		}
		if query.Sort == "meaning" {
			if err := search.inOrder(); err != nil {
				return err
			}
			if len(search.rankings) == 1 {
				page.words, page.album = search.rankings[0].text, search.rankings[0].album
			}
			if place == nil {
				if page.Unprepared, err = search.unprepared(ctx); err != nil {
					return err
				}
			}
		}
		page.Missing = search.missing
		places := map[string]any{}
		// One more than wanted says whether the list goes on. If the list of photos
		// is behind, the loader leaves some out, and the next ones take their places.
		for {
			wanted := query.Limit + 1 - len(page.Photos)
			ids, last, err := search.next(ctx, order, place, backwards, wanted, places)
			if err != nil {
				return err
			}
			photos, err := Load(ctx, transaction, userID, ids)
			if err != nil {
				return err
			}
			page.Photos = append(page.Photos, photos...)
			if len(ids) < wanted || len(page.Photos) > query.Limit {
				break
			}
			place = &last
		}
		more := len(page.Photos) > query.Limit
		page.Photos = page.Photos[:min(len(page.Photos), query.Limit)]
		if backwards {
			slices.Reverse(page.Photos)
		}
		if len(page.Photos) == 0 {
			return nil
		}
		first, last := page.Photos[0].ID, page.Photos[len(page.Photos)-1].ID
		if backwards || more {
			page.Next = position{places[last], last}.text()
		}
		if backwards && more || query.After != "" {
			page.Previous = position{places[first], first}.text()
		}
		return nil
	})
	return page, err
}

// next returns the photos that follow a place, and the place of the last one.
func (search *search) next(ctx context.Context, order order, place *position, backwards bool, limit int, places map[string]any) (ids []string, last position, err error) {
	comparison, direction := ">", "ASC"
	if order.newestFirst != backwards {
		comparison, direction = "<", "DESC"
	}
	where, arguments := search.where, []any{limit}
	number := len(search.arguments) + 1
	if place != nil {
		where += fmt.Sprintf(" AND (%s, photo.asset_id) %s ($%d::%s, $%d::uuid)", order.value, comparison, number+1, order.kind, number+2)
		arguments = append(arguments, place.value, place.assetID)
	}
	rows, _ := search.query(ctx, fmt.Sprintf(`
		SELECT photo.asset_id::text, %[1]s FROM %[5]s
		WHERE %[2]s ORDER BY %[1]s %[3]s, photo.asset_id %[3]s LIMIT $%[4]d`, order.value, where, direction, number, search.from), arguments...)
	if _, err := pgx.ForEachRow(rows, []any{&last.assetID, &last.value}, func() error {
		ids = append(ids, last.assetID)
		places[last.assetID] = last.value
		return nil
	}); err != nil {
		return nil, position{}, fmt.Errorf("read a list of photos: %w", err)
	}
	return ids, last, nil
}

func (search *search) month(order order, month string) error {
	if month == "" {
		return nil
	}
	if month == "none" && order.date == &taken {
		// The first half lets the index find them.
		search.where += " AND photo.taken_at < '0200-01-01' AND photo.taken_from = 'import'"
		return nil
	}
	start, err := time.Parse("2006-01", month)
	if err != nil || order.date == nil {
		return InputError(`a month looks like "2024-07", and the list has to be in the order of time`)
	}
	search.where += " AND " + order.date.during(search, start, start.AddDate(0, 1, 0))
	return nil
}

// Months returns how many photos a list has in each month, in its order.
func (repository *Repository) Months(ctx context.Context, userID string, selection Selection, sort string) (Months, error) {
	order := orders[sort]
	if order.date == nil {
		return Months{}, InputError(`only the orders "taken", "added" and "trashed" have months`)
	}
	if err := selection.fits(sort); err != nil {
		return Months{}, err
	}
	direction := "ASC"
	if order.newestFirst {
		direction = "DESC"
	}
	months := Months{Months: []Month{}}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository, userID, selection)
		if err != nil {
			return err
		}
		months.Missing = search.missing
		rows, _ := search.query(ctx, `
			SELECT COALESCE(to_char(day, 'YYYY-MM'), ''), sum(photos)::integer, count(day)::integer, round(sum(width)::numeric, 3)::double precision
			FROM (
				SELECT `+order.date.day+` AS day, count(*) AS photos, sum(photo.proportion::double precision) AS width
				FROM carlina.listed_photos AS photo WHERE `+search.where+` GROUP BY 1
			) AS days
			GROUP BY 1 ORDER BY 1 `+direction)
		var month Month
		if _, err := pgx.ForEachRow(rows, []any{&month.Month, &month.Photos, &month.Days, &month.Width}, func() error {
			if month.Month == "" {
				months.Undated = Undated{month.Photos, month.Width}
			} else {
				months.Months = append(months.Months, month)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("count the photos of each month: %w", err)
		}
		return nil
	})
	return months, err
}

const (
	// shownSQL joins what decides whether a person may see "photo" at this moment,
	// whatever the list of photos says. $1 is the person.
	shownSQL = `JOIN carlina.assets AS asset
		  ON asset.asset_id = photo.asset_id AND (photo.trashed_at IS NULL) = (asset.state IN ('active', 'restore_pending'))
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = asset.current_revision_id AND revision.state = 'ready'
		JOIN carlina.blobs AS current_revision_blob ON current_revision_blob.blob_id = revision.blob_id
		 AND (current_revision_blob.state = 'available' OR asset.state = 'purge_pending')
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id AND membership.user_id = $1::uuid AND membership.state = 'active'
		JOIN carlina.users AS person ON person.user_id = membership.user_id AND person.state = 'active'`

	// Without a subquery of its own the planner tests this twice.
	visibleSQL = `(SELECT ` + access.ListedAssetSourceVisibilitySQL + `)`
)

// Load returns what lists say about photos, in the same order. It leaves out
// those that the person may not see. Photos in the trash are among them, until
// they are deleted for good.
func Load(ctx context.Context, transaction pgx.Tx, userID string, assetIDs []string) ([]Photo, error) {
	rows, _ := transaction.Query(ctx, `
		SELECT asset.asset_id::text, revision.revision_id::text, asset.library_id::text, revision.source_filename, 'photo', revision.width, revision.height,
			CASE WHEN photo.taken_from <> 'import' THEN to_char(photo.taken_at, 'YYYY-MM-DD"T"HH24:MI:SS') END,
			photo.taken_offset, photo.taken_from IN ('day in name', 'corrected day'), asset.created_at,
			COALESCE((
				SELECT shown.name FROM carlina.asset_locations AS location
				JOIN carlina.places AS place ON place.place_id = location.place_id
				JOIN carlina.places AS shown ON shown.place_id = `+placenames.ShownPlaceSQL+`
				WHERE location.revision_id = revision.revision_id), ''),
			COALESCE(mine.favorite, FALSE),
			COALESCE(mine.rating,
				(SELECT rating FROM carlina.photo_file_ratings WHERE asset_id = asset.asset_id AND rating > 0), 0),
			photo.trashed_at
		FROM unnest($2::uuid[]) WITH ORDINALITY AS wanted (asset_id, position)
		JOIN carlina.listed_photos AS photo ON photo.asset_id = wanted.asset_id
		`+shownSQL+`
		LEFT JOIN carlina.asset_preference_states AS mine
		  ON mine.asset_id = asset.asset_id AND mine.scope_kind = 'user' AND mine.scope_user_id = $1::uuid
		WHERE `+visibleSQL+`
		ORDER BY wanted.position`, userID, assetIDs)
	photos, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (photo Photo, err error) {
		err = row.Scan(&photo.ID, &photo.Version, &photo.Library, &photo.Name, &photo.Kind, &photo.Width, &photo.Height,
			&photo.Taken, &photo.Offset, &photo.DayOnly, &photo.Added, &photo.Place, &photo.Favourite, &photo.Rating, &photo.Trashed)
		photo.Added = photo.Added.UTC()
		if photo.Trashed != nil {
			*photo.Trashed = photo.Trashed.UTC()
		}
		return photo, err
	})
	if err != nil {
		return nil, fmt.Errorf("load photos: %w", err)
	}
	versions := make([]string, len(photos))
	for index, photo := range photos {
		versions[index] = photo.Version
	}
	pictures, err := previews.ForRevisions(ctx, transaction, versions)
	for index := range photos {
		photos[index].Previews = pictures[photos[index].Version]
	}
	return photos, err
}

// Places returns towns whose names begin with a text, for choosing where a photo
// was taken. They come from a public list and say nothing about photos.
func (repository *Repository) Places(ctx context.Context, text string) ([]placenames.Place, error) {
	return placenames.Find(ctx, repository.pool, text)
}

// read lets a list and what it looks up see the same moment. If that needs a text
// that the model does not know, it asks and begins again.
func (repository *Repository) read(ctx context.Context, read func(pgx.Tx) error) error {
	for range maximumRounds {
		err := pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, read)
		texts, unknown := errors.AsType[unaskedTexts](err)
		if !unknown {
			return err
		}
		if err := repository.Model.Ask(ctx, texts.userID, texts.space, texts.texts); err != nil {
			return err
		}
	}
	return ErrNoAnswer
}

// A position is the place of a photo in a list. It stays right when photos come
// and go, because it does not count them.
type position struct {
	value   any
	assetID string
}

func (position position) text() *string {
	value := fmt.Sprint(position.value)
	if moment, isTime := position.value.(time.Time); isTime {
		value = moment.UTC().Format(time.RFC3339Nano)
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(position.assetID + value))
	return &text
}

func (order order) parse(text string) (*position, error) {
	if text == "" {
		return nil, nil
	}
	const idLength = 36
	wrong := InputError("this place is not from a list in this order")
	decoded, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || len(decoded) < idLength {
		return nil, wrong
	}
	var id pgtype.UUID
	if id.Scan(string(decoded[:idLength])) != nil {
		return nil, wrong
	}
	value := string(decoded[idLength:])
	if order.kind == "text" {
		if strings.ContainsRune(value, 0) {
			return nil, wrong
		}
		return &position{value, id.String()}, nil
	}
	if order.kind == "float8" {
		number, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return nil, wrong
		}
		return &position{number, id.String()}, nil
	}
	if order.kind == "integer" {
		number, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return nil, wrong
		}
		return &position{int32(number), id.String()}, nil
	}
	moment, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil, wrong
	}
	return &position{moment, id.String()}, nil
}
