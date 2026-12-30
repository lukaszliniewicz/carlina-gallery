package albums

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// state is what people have decided about an album.
type state struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Private     bool      `json:"private"`
	Order       string    `json:"order"`
	Arranged    bool      `json:"arranged"`
	Cover       string    `json:"cover"`
	Selection   *string   `json:"selection"`
	Library     string    `json:"library"`
	CreatedBy   string    `json:"created_by"`
	Created     time.Time `json:"created"`
	// photos are in the order by hand, if somebody has asked for them. The log keeps them
	// as the photos of the step.
	photos []string
}

// wayBack is what the log knows about an album before and after a change. One of the
// two is missing if the program has created the album, or deleted it.
type wayBack struct {
	Album  string `json:"album"`
	Before *state `json:"before"`
	After  *state `json:"after"`
}

// read returns nothing for an album that is gone. An album can have very many photos, so
// they are only read if they matter.
func read(ctx context.Context, transaction pgx.Tx, id string, photos bool) (*state, error) {
	var album state
	err := transaction.QueryRow(ctx, `
		SELECT name, description, private, photo_order, arranged, COALESCE(cover_id::text, ''), selection::text,
			library_id::text, created_by::text, created_at,
			CASE WHEN $2 THEN ARRAY(SELECT asset_id::text FROM carlina.album_photos WHERE album_id = album.album_id ORDER BY position, asset_id) END
		FROM carlina.albums AS album WHERE album_id = $1::uuid`, id, photos).Scan(
		&album.Name, &album.Description, &album.Private, &album.Order, &album.Arranged, &album.Cover, &album.Selection,
		&album.Library, &album.CreatedBy, &album.Created, &album.photos)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	album.Created = album.Created.UTC()
	return &album, err
}

// log writes down what a program has made of an album. For a person it does nothing.
// photos says that before has the photos.
func log(ctx context.Context, transaction pgx.Tx, actor Actor, id string, before *state, photos bool) error {
	if actor.ProgramID == "" {
		return nil
	}
	after, err := read(ctx, transaction, id, photos)
	if err != nil {
		return err
	}
	var what, name string
	var step changelog.Step
	switch {
	case before == nil:
		what, name = "created", after.Name
	case after == nil:
		what, name, step.Photos = "deleted", before.Name, before.photos
	case reflect.DeepEqual(before, after):
		return nil
	default:
		what, name = "changed", after.Name
		if before.Arranged != after.Arranged || !slices.Equal(before.photos, after.photos) {
			step.Photos, step.LeftAs = before.photos, []int64{changelog.Hash(after.photos)}
		}
	}
	if step.Photos == nil {
		step.Photos = []string{}
	}
	if step.Change, err = json.Marshal(wayBack{id, before, after}); err != nil {
		return err
	}
	return changelog.Write(ctx, transaction, actor, changelog.Entry{
		About: changelog.Album, Change: map[string]string{"what": what, "name": name}, Undo: []changelog.Step{step},
	})
}

// TakeBack undoes what a program has done with an album. What somebody has changed
// since then stays. If nothing else is left, it returns changelog.ErrChangedSince.
func (repository *Repository) TakeBack(ctx context.Context, actor Actor, entry changelog.Entry) error {
	step := entry.Undo[0]
	var back wayBack
	if err := json.Unmarshal(step.Change, &back); err != nil {
		return fmt.Errorf("read how to take back a change of an album: %w", err)
	}
	return failed("take back a change of an album", repository.begin(ctx, actor, func(transaction pgx.Tx) error {
		var err error
		if back.After == nil {
			err = restore(ctx, transaction, actor.UserID, back.Album, *back.Before, step.Photos)
		} else {
			err = back.undo(ctx, transaction, actor.UserID, step)
		}
		if err != nil {
			return err
		}
		return changelog.DoneOnce(ctx, transaction, entry)
	}))
}

// undo gives an album back what the program has changed, or removes a new one.
func (back wayBack) undo(ctx context.Context, transaction pgx.Tx, userID string, step changelog.Step) error {
	album, err := lock(ctx, transaction, userID, back.Album)
	if errors.Is(err, photolist.ErrNotFound) {
		return changelog.ErrChangedSince
	}
	if err != nil {
		return err
	}
	now, err := read(ctx, transaction, back.Album, len(step.LeftAs) > 0)
	if err != nil {
		return err
	}
	if back.Before == nil {
		if changelog.Hash(now) != changelog.Hash(back.After) {
			return changelog.ErrChangedSince
		}
		removed, err := transaction.Exec(ctx, `
			DELETE FROM carlina.albums AS album WHERE album_id = $1::uuid
			  AND NOT EXISTS (SELECT FROM carlina.album_photos WHERE album_id = album.album_id)`, back.Album)
		if err == nil && removed.RowsAffected() == 0 {
			err = changelog.ErrChangedSince
		}
		return err
	}
	before, after, next := back.Before, back.After, *now
	arranged := len(step.LeftAs) > 0 && step.LeftAs[0] == changelog.Hash(now.photos)
	if arranged {
		next.Arranged = before.Arranged
	}
	different := []bool{
		arranged,
		earlier(&next.Name, before.Name, after.Name),
		earlier(&next.Description, before.Description, after.Description),
		earlier(&next.Private, before.Private, after.Private),
		earlier(&next.Order, before.Order, after.Order),
		earlier(&next.Cover, before.Cover, after.Cover),
	}
	if !slices.Contains(different, true) {
		return changelog.ErrChangedSince
	}
	if next.Private != now.Private {
		if err := mayHide(ctx, transaction, userID, back.Album, album, next.Private); err != nil {
			return err
		}
	}
	if arranged {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.album_photos AS member SET position = placed.position
			FROM unnest($2::uuid[]) WITH ORDINALITY AS placed (asset_id, position)
			WHERE member.album_id = $1::uuid AND member.asset_id = placed.asset_id`, back.Album, step.Photos); err != nil {
			return err
		}
	}
	return next.write(ctx, transaction, back.Album)
}

// earlier gives a value back what it was before a program has changed it, unless
// somebody has changed it again. It says whether the value is different now.
func earlier[Value comparable](value *Value, before, after Value) bool {
	if before == after || *value != after {
		return false
	}
	*value = before
	return true
}

// restore brings back an album that a program has deleted, with the photos that are
// still there.
func restore(ctx context.Context, transaction pgx.Tx, userID, id string, album state, photos []string) error {
	if err := mayCreate(ctx, transaction, userID, album.Library, album.Private); err != nil {
		return err
	}
	inserted, err := transaction.Exec(ctx, `
		INSERT INTO carlina.albums (album_id, library_id, created_by, private, name, selection, created_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6::text::jsonb, $7) ON CONFLICT DO NOTHING`,
		id, album.Library, album.CreatedBy, album.Private, album.Name, album.Selection, album.Created)
	if err != nil {
		return err
	}
	if inserted.RowsAffected() == 0 {
		return changelog.ErrChangedSince
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.album_photos (album_id, asset_id, position)
		SELECT $1::uuid, asset.asset_id, given.position FROM unnest($2::uuid[]) WITH ORDINALITY AS given (asset_id, position)
		JOIN carlina.assets AS asset ON asset.asset_id = given.asset_id AND asset.library_id = $3::uuid`, id, photos, album.Library); err != nil {
		return err
	}
	return album.write(ctx, transaction, id)
}

// write leaves out a cover that is not in the album any more.
func (album state) write(ctx context.Context, transaction pgx.Tx, id string) error {
	_, err := transaction.Exec(ctx, `
		UPDATE carlina.albums SET name = $2, description = $3, private = $4, photo_order = $5, arranged = $6,
			cover_id = (SELECT asset_id FROM carlina.album_photos WHERE album_id = $1::uuid AND asset_id = NULLIF($7, '')::uuid)
		WHERE album_id = $1::uuid`, id, album.Name, album.Description, album.Private, album.Order, album.Arranged, album.Cover)
	return err
}
