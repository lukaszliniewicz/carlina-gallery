package photolist

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

// Details are what the page of one photo shows. What is not known, or not for
// this person, has no key.
type Details struct {
	Photo Photo `json:"photo"`
	// TakenFrom is "person" for a correction, "camera", "name" or "file".
	TakenFrom string `json:"taken_from,omitempty"`
	// CameraTaken is what the camera wrote, also when a person has corrected it.
	CameraTaken *string   `json:"camera_taken,omitempty"`
	Location    *Location `json:"location,omitempty"`
	Camera      *Camera   `json:"camera,omitempty"`
	File        File      `json:"file"`
	// Caption is what a person wrote, or else what the file says.
	Caption string `json:"caption,omitempty"`
	// Description is the caption of a model.
	Description *SeenText `json:"description,omitempty"`
	// Text is what can be read in the photo. It and the landmarks are empty if a model
	// or a person has said that there are none.
	Text      *SeenText      `json:"text,omitempty"`
	Landmarks *SeenLandmarks `json:"landmarks,omitempty"`
	Tags      []Tag          `json:"tags"`
	// Faces are those that the gallery has found or somebody has marked, and that this
	// person may know about.
	Faces []PhotoFace `json:"faces,omitempty"`
	// Albums has no smart ones. They come and go by themselves.
	Albums  []AlbumName `json:"albums"`
	AddedBy string      `json:"added_by,omitempty"`
	May     May         `json:"may"`
	Trashed *Trashed    `json:"trashed,omitempty"`
}

type Trashed struct {
	At time.Time `json:"at"`
	By string    `json:"by,omitempty"`
}

type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	// Exact is false for the middle of the area.
	Exact bool `json:"exact"`
	// From is "camera" or "person".
	From string `json:"from"`
	// Place is what the name in lists stands for.
	Place *int `json:"place,omitempty"`
}

type Camera struct {
	Make            string   `json:"make,omitempty"`
	Model           string   `json:"model,omitempty"`
	Lens            string   `json:"lens,omitempty"`
	FocalLength     *float64 `json:"focal_length,omitempty"`
	FocalLength35mm *int     `json:"focal_length_35mm,omitempty"`
	Aperture        *float64 `json:"aperture,omitempty"`
	// Exposure is in seconds.
	Exposure *float64 `json:"exposure,omitempty"`
	ISO      *int     `json:"iso,omitempty"`
}

type File struct {
	Type string `json:"type"`
	Size int64  `json:"size"`
	// Source is the name of the folder that somebody has chosen.
	Source string  `json:"source,omitempty"`
	Folder *InPath `json:"folder,omitempty"`
}

// InPath is a folder with its path from the source, which is empty for the folder
// of the source itself.
type InPath struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

type SeenText struct {
	Text string `json:"text"`
	SeenBy
}

type SeenLandmarks struct {
	Names []string `json:"names"`
	SeenBy
}

// SeenBy says which model has seen something in a photo, and when. Corrected means
// that a person has said something else, which is shown, or that only a person has
// said something.
type SeenBy struct {
	Model     string     `json:"model,omitempty"`
	At        *time.Time `json:"at,omitempty"`
	Corrected bool       `json:"corrected,omitempty"`
}

type Tag struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// From is "person", "ai" or "file".
	From string `json:"from"`
}

// May says what this person can do with the photo.
type May struct {
	Change bool `json:"change"`
	// Correct is about the date and the place.
	Correct bool `json:"correct"`
	// Trash is about moving it there, or out of it again.
	Trash bool `json:"trash"`
	// Files is about giving the file another name or folder.
	Files    bool `json:"files,omitempty"`
	Download bool `json:"download"`
	// NoDownload is why the original of this photo is not for this person.
	NoDownload string `json:"no_download,omitempty"`
	// Like is about finding photos that are like it.
	Like bool `json:"like"`
}

// Details returns everything about a photo, or ErrNotFound if this person may
// not see it.
func (repository *Repository) Details(ctx context.Context, userID, id string) (Details, error) {
	if !isID(id) {
		return Details{}, ErrNotFound
	}
	details := Details{Tags: []Tag{}, Albums: []AlbumName{}}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		photos, err := Load(ctx, transaction, userID, []string{id})
		if err != nil {
			return err
		}
		if len(photos) == 0 {
			return ErrNotFound
		}
		details.Photo = photos[0]
		if err := details.read(ctx, transaction, repository, userID); err != nil {
			return fmt.Errorf("read the details of a photo: %w", err)
		}
		return nil
	})
	if err != nil {
		return Details{}, err
	}
	return details, nil
}

// read adds the rest to a photo that this person may see.
func (details *Details) read(ctx context.Context, transaction pgx.Tx, repository *Repository, userID string) error {
	var camera Camera
	var latitude, longitude *float64
	var located Location
	var folder InPath
	var source, rootID string
	var placeWithheld bool
	if err := transaction.QueryRow(ctx, `
		SELECT CASE photo.taken_from WHEN 'correction' THEN 'person' WHEN 'corrected day' THEN 'person' WHEN 'day in name' THEN 'name' WHEN 'import' THEN '' ELSE photo.taken_from END,
			to_char(revision.captured_local, 'YYYY-MM-DD"T"HH24:MI:SS'),
			ST_Y(shown.point), ST_X(shown.point), COALESCE(`+exactSQL+`, FALSE), CASE location.source WHEN 'manual' THEN 'person' ELSE 'camera' END,
			(SELECT `+placenames.ShownPlaceSQL+` FROM carlina.places AS place WHERE place.place_id = location.place_id),
			COALESCE(taken_with.camera_make, ''), COALESCE(taken_with.camera_model, ''), COALESCE(taken_with.lens, ''), taken_with.focal_length_mm,
			taken_with.focal_length_35mm, taken_with.aperture, taken_with.exposure_seconds, taken_with.iso,
			revision.media_type, revision.byte_length, COALESCE(top.path, ''), `+rootIDSQL+`, COALESCE(folder.folder_id::text, ''), COALESCE(CASE WHEN folder.in_trash AND source_binding.kind = 'nextcloud_dav' THEN rtrim(left(source_object.path, -length(source_object.name)), '/')
				ELSE replace(folder.path, '/.carlina-trash/', '/') END, ''),
			COALESCE(said.caption, taken_with.description, taken_with.title, ''),
			COALESCE((
				SELECT person.display_name FROM carlina.upload_intents AS upload JOIN carlina.users AS person ON person.user_id = upload.actor_user_id
				WHERE upload.asset_id = photo.asset_id LIMIT 1),
				(SELECT display_name FROM carlina.users WHERE user_id = source_binding.created_by), ''),
			membership.role <> 'viewer', membership.role IN ('owner', 'manager') OR membership.role = 'contributor' AND `+ownSQL+`,
			`+fixedSQL+` = '', `+fixedFileSQL+` = '', `+access.PlaceWithheldSQL+`
		FROM carlina.listed_photos AS photo
		JOIN carlina.asset_revisions AS revision ON revision.revision_id = photo.revision_id
		JOIN carlina.library_memberships AS membership ON membership.library_id = revision.library_id AND membership.user_id = $2::uuid
		LEFT JOIN carlina.asset_locations AS location ON location.revision_id = photo.revision_id AND `+notHiddenSQL+`
		LEFT JOIN LATERAL (SELECT `+shownPointSQL+` AS point) AS shown ON location.revision_id IS NOT NULL
		LEFT JOIN carlina.photo_details AS taken_with ON taken_with.revision_id = photo.revision_id
		LEFT JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = photo.asset_id
		LEFT JOIN carlina.source_objects AS source_object ON source_object.source_object_id = source_asset.source_object_id
		LEFT JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = source_asset.source_binding_id
		LEFT JOIN carlina.source_folders AS folder ON folder.folder_id = photo.folder_id
		LEFT JOIN carlina.source_folders AS top ON top.source_binding_id = folder.source_binding_id AND top.parent_id IS NULL
		LEFT JOIN carlina.photo_corrections AS said ON said.asset_id = photo.asset_id
		WHERE photo.asset_id = $1::uuid`, details.Photo.ID, userID).Scan(
		&details.TakenFrom, &details.CameraTaken, &latitude, &longitude, &located.Exact, &located.From, &located.Place,
		&camera.Make, &camera.Model, &camera.Lens, &camera.FocalLength, &camera.FocalLength35mm, &camera.Aperture, &camera.Exposure, &camera.ISO,
		&details.File.Type, &details.File.Size, &source, &rootID, &folder.ID, &folder.Path, &details.Caption,
		&details.AddedBy, &details.May.Change, &details.May.Correct, &details.May.Trash, &details.May.Files, &placeWithheld); err != nil {
		return err
	}
	if details.May.Download = !placeWithheld; placeWithheld {
		details.May.NoDownload = PlaceWithheld
	}
	search := &search{transaction: transaction, model: repository.Model, userID: userID, serverFolder: repository.ServerFolder}
	if space, libraries, err := search.byMeaning(ctx); err != nil {
		return err
	} else if len(libraries) > 0 {
		_, err := search.vectorOf(ctx, details.Photo.ID, space.ID, libraries)
		if err != nil && err != errNotPrepared {
			return err
		}
		details.May.Like = err == nil
	}
	if details.Photo.Trashed != nil {
		details.May = May{Trash: details.May.Trash}
		details.Trashed = &Trashed{At: *details.Photo.Trashed}
		if err := transaction.QueryRow(ctx, `
			SELECT COALESCE((
				SELECT person.display_name FROM carlina.source_mutation_intents AS move
				JOIN carlina.users AS person ON person.user_id = move.created_by_user_id
				WHERE move.asset_id = $1::uuid AND move.operation = 'trash' ORDER BY move.created_at DESC LIMIT 1), '')`,
			details.Photo.ID).Scan(&details.Trashed.By); err != nil {
			return err
		}
	}
	if latitude != nil && longitude != nil {
		located.Latitude, located.Longitude = *latitude, *longitude
		details.Location = &located
	}
	if camera != (Camera{}) {
		details.Camera = &camera
	}
	if folder.ID != "" {
		folder.Path = strings.Trim(strings.TrimPrefix(folder.Path, source), "/")
		details.File.Source, details.File.Folder = search.folderName(source, rootID), &folder
	}
	if err := details.readSeen(ctx, transaction); err != nil {
		return err
	}
	if err := details.readFaces(ctx, transaction, userID); err != nil {
		return err
	}
	rows, _ := transaction.Query(ctx, `
		SELECT (array_agg(tag_id::text ORDER BY tag.from_file, tag.deprecated, tag_id))[1], (array_agg(tag.name ORDER BY tag.from_file, tag.deprecated, tag_id))[1],
			CASE WHEN bool_or(given.origin = 'person') THEN 'person' WHEN bool_or(given.origin = 'ai') THEN 'ai' ELSE 'file' END
		FROM carlina.photo_tags AS given JOIN `+phototags.NamesSQL+` AS tag USING (tag_id)
		WHERE given.asset_id = $1::uuid GROUP BY tag.called ORDER BY tag.called`, details.Photo.ID)
	tags, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Tag])
	if err != nil {
		return err
	}
	rows, _ = transaction.Query(ctx, `
		SELECT album.album_id::text, album.name FROM carlina.album_photos AS member
		JOIN carlina.albums AS album USING (album_id)
		JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = $2::uuid
		WHERE member.asset_id = $1::uuid AND `+VisibleAlbumSQL+` ORDER BY lower(album.name), album.album_id`, details.Photo.ID, userID)
	albums, err := pgx.CollectRows(rows, pgx.RowToStructByPos[AlbumName])
	details.Tags, details.Albums = append(details.Tags, tags...), append(details.Albums, albums...)
	return err
}

// readSeen adds what a model has seen, with the corrections of people. The caption of
// a person does not take the place of that of a model here, because both are shown.
func (details *Details) readSeen(ctx context.Context, transaction pgx.Tx) error {
	rows, _ := transaction.Query(ctx, `
		SELECT given.detail, COALESCE(given.said, seen.text), COALESCE(seen.model, ''), seen.made_at, given.said IS NOT NULL
		FROM carlina.assets AS asset
		LEFT JOIN carlina.photo_corrections AS said ON said.asset_id = asset.asset_id
		CROSS JOIN LATERAL (VALUES ('caption', NULL), ('text', said.text), ('landmarks', said.landmarks)) AS given (detail, said)
		LEFT JOIN carlina.photo_descriptions AS seen
		  ON seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id AND seen.detail = given.detail AND seen.shown
		WHERE asset.asset_id = $1::uuid AND COALESCE(given.said, seen.text) IS NOT NULL`, details.Photo.ID)
	var detail, text string
	var by SeenBy
	_, err := pgx.ForEachRow(rows, []any{&detail, &text, &by.Model, &by.At, &by.Corrected}, func() error {
		if by.At != nil {
			by.At = new(by.At.UTC())
		}
		switch detail {
		case descriptions.Caption:
			if text != "" {
				details.Description = &SeenText{text, by}
			}
		case descriptions.Text:
			details.Text = &SeenText{text, by}
		case descriptions.Landmarks:
			details.Landmarks = &SeenLandmarks{descriptions.Names(text), by}
		}
		return nil
	})
	return err
}

// ownSQL says that the person of a "membership" has added a photo, or connected the
// folder that it is in.
const ownSQL = `COALESCE(COALESCE(
	(SELECT upload.actor_user_id FROM carlina.upload_intents AS upload WHERE upload.asset_id = photo.asset_id LIMIT 1),
	source_binding.created_by) = membership.user_id, FALSE)`

// Reasons why somebody cannot change a photo.
const (
	NotAllowed = "not_allowed"
	// NotYours is a photo that somebody else has added. Only that person and those
	// who manage the library may correct or delete it.
	NotYours = "not_yours"
	// OtherNextcloud is a photo in the Nextcloud of somebody else, which nobody else
	// can move.
	OtherNextcloud = "other_nextcloud"
	ReadOnly       = "read_only"
	// NotInTrash is a photo in the trash whose file is not there any more, because
	// Nextcloud or somebody else has deleted it.
	NotInTrash = "not_in_trash"
)

// PlaceWithheld is why somebody cannot download a photo: its file says exactly
// where it was taken, and this person may not know that.
const PlaceWithheld = "place_withheld"

// fixedSQL is why a person cannot move a photo to the trash or back, or nothing.
const fixedSQL = `CASE
	` + notTheirsSQL + `
	WHEN source_object.trash_emptied_at IS NOT NULL THEN '` + NotInTrash + `'
	WHEN source_asset.asset_id IS NULL OR ` + trashableSQL + ` THEN ''
	ELSE '` + ReadOnly + `' END`

// fixedFileSQL is why a person cannot give the file of a photo another name or folder,
// or nothing. In Nextcloud, the server says whether they may.
const fixedFileSQL = `CASE
	` + notTheirsSQL + `
	WHEN source_binding.may_change AND source_binding.state = 'active'
		AND (source_binding.kind = 'local_readonly' OR strpos(upper(source_object.permissions), 'V') > 0) THEN ''
	ELSE '` + ReadOnly + `' END`

const notTheirsSQL = `WHEN membership.role = 'viewer' THEN '` + NotAllowed + `'
	WHEN source_binding.kind = 'nextcloud_dav' AND source_binding.created_by <> membership.user_id THEN '` + OtherNextcloud + `'
	WHEN (source_asset.asset_id IS NULL OR source_binding.may_change) AND membership.role = 'contributor' AND NOT ` + ownSQL + ` THEN '` + NotYours + `'`

// trashableSQL says whether the file of a photo can go to the trash and back: in
// Nextcloud if it is the account of this person, and the server lets them do it and
// undo it; in a folder on this server if the gallery may change it.
const trashableSQL = `(source_binding.kind = 'local_readonly' AND source_binding.may_change AND source_binding.state = 'active' OR source_binding.kind = 'nextcloud_dav' AND source_binding.state = 'active' AND strpos(upper(source_object.permissions), 'D') > 0
	AND EXISTS (
		SELECT FROM carlina.connector_accounts AS account
		WHERE account.connector_account_id = source_asset.connector_account_id AND account.user_id = membership.user_id
		  AND account.state = 'active' AND account.server_url = ` + nextcloudsettings.SavedAddressSQL + `
		  AND account.capabilities #>> '{files,undelete}' = 'true'))`
