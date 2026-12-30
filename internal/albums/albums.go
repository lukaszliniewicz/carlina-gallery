// Package albums changes albums. The contributors of a library change its albums.
// A private one is only there for the person who created it.
//
// Package photolist reads them, because what is in an album depends on who asks.
package albums

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// Actor is who changes an album. What a program does gets into the changelog.
type Actor = changelog.Actor

// ErrNotAllowed is the answer to a person who may only look at an album.
var ErrNotAllowed = errors.New("this person may not change the album")

// ErrNeeded is the answer to a person who wants to have an album for themselves
// while one for the library is made from it.
var ErrNeeded = errors.New("an album for the library is made from this one")

// errSmart is about photos that somebody wants to arrange in a smart album.
const errSmart = photolist.InputError("a smart album finds and arranges its photos by itself")

const (
	maximumName = 160
	maximumText = 2000
)

type New struct {
	Name string `json:"name"`
	// Library can be missing if the person has only one.
	Library string `json:"library"`
	Private bool   `json:"private"`
	// Selection makes a smart album, which has the photos that it finds.
	Selection json.RawMessage `json:"selection"`
}

// A Change has what is to become different.
type Change struct {
	Name        *string
	Description *string
	// Order is "date" or "hand".
	Order *string
	// Private is for the person who created the album.
	Private *bool
	// Cover is a photo of the album, or nothing for the newest one.
	Cover *string
}

type Repository struct{ pool *pgxpool.Pool }

func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool} }

// Create adds an album without photos, or a smart one, and returns its ID. Everybody can have albums of
// their own in a library whose photos they see.
func (repository *Repository) Create(ctx context.Context, actor Actor, album New) (id string, err error) {
	name, err := text(album.Name, maximumName)
	if err != nil || name == "" {
		return "", photolist.InputError("an album needs a name of at most 160 letters")
	}
	if album.Library != "" && !isID(album.Library) {
		return "", photolist.ErrNotFound
	}
	err = repository.begin(ctx, actor, func(transaction pgx.Tx) error {
		if album.Library == "" {
			if album.Library, err = onlyLibrary(ctx, transaction, actor.UserID); err != nil {
				return err
			}
		}
		if err := mayCreate(ctx, transaction, actor.UserID, album.Library, album.Private); err != nil {
			return err
		}
		if album.Selection != nil {
			if err := photolist.CheckSmartAlbum(ctx, transaction, actor.UserID, album.Library, string(album.Selection), album.Private); err != nil {
				return err
			}
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.albums (library_id, created_by, private, name, selection)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5::text::jsonb) RETURNING album_id::text`,
			album.Library, actor.UserID, album.Private, name, album.Selection).Scan(&id); err != nil {
			return err
		}
		return log(ctx, transaction, actor, id, nil, false)
	})
	return id, failed("create an album", err)
}

// onlyLibrary returns the library of a person, or an error that names them all.
func onlyLibrary(ctx context.Context, transaction pgx.Tx, userID string) (string, error) {
	rows, _ := transaction.Query(ctx, `
		SELECT library.library_id::text, library.name FROM carlina.libraries AS library JOIN carlina.library_memberships AS membership USING (library_id)
		WHERE membership.user_id = $1::uuid AND membership.state = 'active' ORDER BY library.name, library.library_id`, userID)
	type library struct{ ID, Name string }
	libraries, err := pgx.CollectRows(rows, pgx.RowToStructByPos[library])
	if err != nil {
		return "", err
	}
	switch len(libraries) {
	case 0:
		return "", photolist.ErrNotFound
	case 1:
		return libraries[0].ID, nil
	}
	var names strings.Builder
	for _, library := range libraries {
		fmt.Fprintf(&names, " %q is %s.", library.Name, library.ID)
	}
	return "", photolist.InputError("say in which library, with its ID." + names.String())
}

func mayCreate(ctx context.Context, transaction pgx.Tx, userID, library string, private bool) error {
	var role string
	if err := transaction.QueryRow(ctx, `
		SELECT membership.role FROM carlina.library_memberships AS membership JOIN carlina.users AS person USING (user_id)
		WHERE membership.library_id = $1::uuid AND membership.user_id = $2::uuid AND membership.state = 'active' AND person.state = 'active'
		FOR SHARE`, library, userID).Scan(&role); err != nil {
		return missing(err)
	}
	if role == "viewer" && !private {
		return ErrNotAllowed
	}
	return nil
}

func (repository *Repository) Change(ctx context.Context, actor Actor, id string, change Change) error {
	for given, maximum := range map[*string]int{change.Name: maximumName, change.Description: maximumText} {
		if given == nil {
			continue
		}
		var err error
		if *given, err = text(*given, maximum); err != nil {
			return err
		}
	}
	if change.Name != nil && *change.Name == "" {
		return photolist.InputError("an album needs a name")
	}
	if change.Order != nil && *change.Order != "date" && *change.Order != "hand" {
		return photolist.InputError(`the order of an album is "date" or "hand"`)
	}
	// Only the first time in the order by hand, the photos get new places.
	places := change.Order != nil && *change.Order == "hand"
	return repository.change(ctx, actor, id, places, func(transaction pgx.Tx, album locked) error {
		if album.Selection != nil && (change.Order != nil && *change.Order == "hand" || change.Cover != nil && *change.Cover != "") {
			return errSmart
		}
		if change.Private != nil {
			if err := mayHide(ctx, transaction, actor.UserID, id, album, *change.Private); err != nil {
				return err
			}
		}
		if change.Cover != nil && *change.Cover != "" {
			if err := inAlbum(ctx, transaction, actor.UserID, id, *change.Cover); err != nil {
				return err
			}
		}
		if places {
			// The first time, nothing moves on the page.
			if _, err := transaction.Exec(ctx, `
				WITH album AS (
					UPDATE carlina.albums SET arranged = TRUE WHERE album_id = $1::uuid AND NOT arranged RETURNING album_id
				), placed AS (
					SELECT member.album_id, member.asset_id, row_number() OVER (ORDER BY `+photolist.OldestFirstSQL+`, member.asset_id) AS position
					FROM album JOIN carlina.album_photos AS member USING (album_id) LEFT JOIN carlina.listed_photos AS photo USING (asset_id)
				)
				UPDATE carlina.album_photos AS member SET position = placed.position FROM placed
				WHERE member.album_id = placed.album_id AND member.asset_id = placed.asset_id`, id); err != nil {
				return err
			}
		}
		_, err := transaction.Exec(ctx, `
			UPDATE carlina.albums SET name = COALESCE($2, name), description = COALESCE($3, description),
				photo_order = COALESCE($4, photo_order), private = COALESCE($5, private),
				cover_id = CASE WHEN $6::text IS NULL THEN cover_id ELSE NULLIF($6, '')::uuid END
			WHERE album_id = $1::uuid`, id, change.Name, change.Description, change.Order, change.Private, change.Cover)
		return err
	})
}

// mayHide says whether a person may share an album, or take it back for themselves.
func mayHide(ctx context.Context, transaction pgx.Tx, userID, id string, album locked, private bool) error {
	var may bool
	if err := transaction.QueryRow(ctx, `
		SELECT `+photolist.MayHideAlbumSQL+` FROM carlina.albums AS album
		JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = $2::uuid
		WHERE album.album_id = $1::uuid`, id, userID).Scan(&may); err != nil {
		return err
	}
	if !may {
		return ErrNotAllowed
	}
	if private {
		var needed bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM carlina.albums CROSS JOIN LATERAL jsonb_path_query(selection, '$.**.album') AS used
				WHERE library_id = $2::uuid AND NOT private AND album_id <> $1::uuid AND (used #>> '{}')::uuid = $1::uuid)`,
			id, album.Library).Scan(&needed); err != nil {
			return err
		}
		if needed {
			return ErrNeeded
		}
	}
	if album.Selection == nil {
		return nil
	}
	return photolist.CheckSmartAlbum(ctx, transaction, userID, album.Library, *album.Selection, private)
}

// Delete removes an album. Its photos stay. If a program does it, the changelog can
// bring the album back.
func (repository *Repository) Delete(ctx context.Context, actor Actor, id string) error {
	return repository.change(ctx, actor, id, true, func(transaction pgx.Tx, _ locked) error {
		_, err := transaction.Exec(ctx, `DELETE FROM carlina.albums WHERE album_id = $1::uuid`, id)
		return err
	})
}

// Move puts photos in front of another one, or at the end, in the given order.
// Photos that are not in the album, or that the person does not see, are left out.
func (repository *Repository) Move(ctx context.Context, actor Actor, id string, photoIDs []string, before string) error {
	for _, photoID := range photoIDs {
		if !isID(photoID) {
			return photolist.InputError("a photo to move has no valid ID")
		}
	}
	if slices.Contains(photoIDs, before) {
		return photolist.InputError("a photo cannot be moved in front of itself")
	}
	return repository.change(ctx, actor, id, true, func(transaction pgx.Tx, album locked) error {
		if album.Selection != nil {
			return errSmart
		}
		if before != "" {
			if err := inAlbum(ctx, transaction, actor.UserID, id, before); err != nil {
				return err
			}
		}
		origins, err := photolist.Origins(ctx, transaction, actor.UserID)
		if err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `
			WITH arranged AS (
				UPDATE carlina.albums SET arranged = TRUE WHERE album_id = $1::uuid AND NOT arranged
			), moved AS (
				SELECT asset_id, min(given.place) AS place FROM unnest($2::uuid[]) WITH ORDINALITY AS given (asset_id, place)
				JOIN carlina.listed_photos AS photo USING (asset_id)
				WHERE photo.origin_id = ANY($4::uuid[]) AND photo.trashed_at IS NULL GROUP BY asset_id
			), target AS (
				SELECT COALESCE((SELECT position FROM carlina.album_photos WHERE album_id = $1::uuid AND asset_id = NULLIF($3, '')::uuid), 2147483647) AS position
			), placed AS (
				SELECT member.asset_id, row_number() OVER (
					ORDER BY CASE WHEN moved.asset_id IS NULL THEN member.position ELSE target.position END, moved.place NULLS LAST, member.asset_id) AS position
				FROM target, carlina.album_photos AS member LEFT JOIN moved USING (asset_id) WHERE member.album_id = $1::uuid
			)
			UPDATE carlina.album_photos AS member SET position = placed.position FROM placed
			WHERE member.album_id = $1::uuid AND member.asset_id = placed.asset_id AND member.position <> placed.position`, id, photoIDs, before, origins)
		return err
	})
}

// change does something with an album, and writes it down if a program does it. photos
// says that the photos of the album, or their order, can change.
func (repository *Repository) change(ctx context.Context, actor Actor, id string, photos bool, change func(pgx.Tx, locked) error) error {
	return failed("change an album", repository.begin(ctx, actor, func(transaction pgx.Tx) error {
		album, err := lock(ctx, transaction, actor.UserID, id)
		if err != nil {
			return err
		}
		if actor.ProgramID == "" {
			return change(transaction, album)
		}
		before, err := read(ctx, transaction, id, photos)
		if err != nil {
			return err
		}
		if err := change(transaction, album); err != nil {
			return err
		}
		return log(ctx, transaction, actor, id, before, photos)
	}))
}

// begin does something in one transaction. The person is signed in until its end.
func (repository *Repository) begin(ctx context.Context, actor Actor, do func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := changelog.Hold(ctx, transaction, actor); err != nil {
			return err
		}
		return do(transaction)
	})
}

// locked is an album that nobody else changes until the end of the transaction.
type locked struct {
	Library string
	// Selection is that of a smart album.
	Selection *string
}

// Lock makes sure that a person may put photos into an album, or take them out,
// until the end of the transaction. It returns the library of the album.
func Lock(ctx context.Context, transaction pgx.Tx, userID, id string) (libraryID string, err error) {
	album, err := lock(ctx, transaction, userID, id)
	if err == nil && album.Selection != nil {
		err = errSmart
	}
	return album.Library, err
}

func lock(ctx context.Context, transaction pgx.Tx, userID, id string) (album locked, err error) {
	if !isID(id) {
		return locked{}, photolist.ErrNotFound
	}
	var allowed bool
	if err := transaction.QueryRow(ctx, `
		SELECT album.library_id::text, album.selection::text, `+photolist.MayChangeAlbumSQL+`
		FROM carlina.albums AS album
		JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id
		JOIN carlina.users AS person ON person.user_id = membership.user_id
		WHERE album.album_id = $1::uuid AND membership.user_id = $2::uuid AND membership.state = 'active' AND person.state = 'active'
		  AND `+photolist.VisibleAlbumSQL+`
		FOR UPDATE OF album FOR SHARE OF membership, person`, id, userID).Scan(&album.Library, &album.Selection, &allowed); err != nil {
		return locked{}, missing(err)
	}
	if !allowed {
		return locked{}, ErrNotAllowed
	}
	return album, nil
}

// inAlbum makes sure that a photo is in an album, and that the person sees it.
func inAlbum(ctx context.Context, transaction pgx.Tx, userID, id, photoID string) error {
	var found bool
	if isID(photoID) {
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM carlina.album_photos WHERE album_id = $1::uuid AND asset_id = $2::uuid)`, id, photoID).Scan(&found); err != nil {
			return err
		}
	}
	if found {
		photos, err := photolist.Load(ctx, transaction, userID, []string{photoID})
		if err != nil {
			return err
		}
		found = len(photos) == 1
	}
	if !found {
		return photolist.InputError("this photo is not in the album")
	}
	return nil
}

func isID(text string) bool { return new(pgtype.UUID).Scan(text) == nil }

// text tidies up what a person has written.
func text(given string, maximum int) (string, error) {
	given = norm.NFC.String(strings.TrimSpace(given))
	if len([]rune(given)) > maximum {
		return "", photolist.InputError(fmt.Sprintf("the text is longer than %d letters", maximum))
	}
	if strings.ContainsFunc(given, func(letter rune) bool { return unicode.IsControl(letter) && letter != '\n' }) {
		return "", photolist.InputError("the text has characters that cannot be shown")
	}
	return given, nil
}

func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return photolist.ErrNotFound
	}
	return err
}

// failed says what went wrong, except for answers that a person gets to see.
func failed(what string, err error) error {
	if _, isInput := errors.AsType[photolist.InputError](err); err == nil || isInput || errors.Is(err, photolist.ErrNotFound) || errors.Is(err, ErrNotAllowed) || errors.Is(err, ErrNeeded) {
		return err
	}
	return fmt.Errorf("%s: %w", what, err)
}
