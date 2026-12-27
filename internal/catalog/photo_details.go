package catalog

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
)

// PhotoDetails are the facts from the file of a photo for its page. What the file
// does not say has no key.
type PhotoDetails struct {
	Camera          string   `json:"camera,omitempty"`
	Lens            string   `json:"lens,omitempty"`
	FocalLengthMM   *float64 `json:"focal_length_mm,omitempty"`
	FocalLength35MM *int     `json:"focal_length_35mm,omitempty"`
	Aperture        *float64 `json:"aperture,omitempty"`
	ExposureSeconds *float64 `json:"exposure_seconds,omitempty"`
	ISO             *int     `json:"iso,omitempty"`
	Flash           *bool    `json:"flash,omitempty"`
	Software        string   `json:"software,omitempty"`
	Title           string   `json:"title,omitempty"`
	Description     string   `json:"description,omitempty"`
	Creator         string   `json:"creator,omitempty"`
	Copyright       string   `json:"copyright,omitempty"`
	AltitudeM       *float64 `json:"altitude_m,omitempty"`
	Direction       *float64 `json:"direction,omitempty"`
}

func insertPhotoDetails(ctx context.Context, transaction pgx.Tx, revisionID, libraryID string, details photodetails.Details) error {
	var altitude, direction *float64
	if details.Location != nil {
		altitude, direction = details.Location.AltitudeM, details.Location.Direction
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.photo_details (
			revision_id, library_id, camera_make, camera_model, lens, focal_length_mm, focal_length_35mm, aperture,
			exposure_seconds, iso, flash_fired, software, title, description, creator, copyright, rating, altitude_m, direction, mentions_place
		) VALUES ($1::uuid, $2::uuid, NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''), $6, $7, $8,
			$9, $10, $11, NULLIF($12, ''), NULLIF($13, ''), NULLIF($14, ''), NULLIF($15, ''), NULLIF($16, ''), $17, $18, $19, $20)`,
		revisionID, libraryID, details.CameraMake, details.CameraModel, details.Lens, details.FocalLength, details.FocalLength35mm, details.Aperture,
		details.ExposureSeconds, details.ISO, details.FlashFired, details.Software, details.Title, details.Description, details.Creator,
		details.Copyright, details.Rating, altitude, direction, details.MentionsPlace); err != nil {
		return fmt.Errorf("save photo details: %w", err)
	}
	return nil
}

// ReadPhotoDetails returns what the file of the current revision says to a member
// of the library, who has been authorized before. Altitude and direction belong
// to the place in the file. They are left out for everybody who does not see the
// exact place, and when a person has moved the photo to another one.
func ReadPhotoDetails(ctx context.Context, transaction pgx.Tx, userID, revisionID string) (PhotoDetails, error) {
	var details PhotoDetails
	var cameraMake, cameraModel string
	err := transaction.QueryRow(ctx, `
		SELECT COALESCE(camera_make, ''), COALESCE(camera_model, ''), COALESCE(lens, ''), focal_length_mm, focal_length_35mm,
			aperture, exposure_seconds, iso, flash_fired, COALESCE(software, ''), COALESCE(title, ''), COALESCE(description, ''),
			COALESCE(creator, ''), COALESCE(copyright, ''),
			CASE WHEN place.visible THEN altitude_m END, CASE WHEN place.visible THEN direction END
		FROM carlina.photo_details AS details
		CROSS JOIN LATERAL (
			SELECT EXISTS (
				SELECT FROM carlina.asset_locations AS location
				JOIN carlina.library_memberships AS membership ON membership.library_id = location.library_id
				WHERE location.revision_id = details.revision_id AND location.source = 'exif' AND location.release_policy = 'exact'
				  AND membership.user_id = $2::uuid AND membership.state = 'active' AND membership.location_precision = 'exact'
			) AS visible
		) AS place
		WHERE details.revision_id = $1::uuid`, revisionID, userID).Scan(
		&cameraMake, &cameraModel, &details.Lens, &details.FocalLengthMM, &details.FocalLength35MM,
		&details.Aperture, &details.ExposureSeconds, &details.ISO, &details.Flash, &details.Software, &details.Title, &details.Description,
		&details.Creator, &details.Copyright, &details.AltitudeM, &details.Direction)
	if errors.Is(err, pgx.ErrNoRows) {
		return PhotoDetails{}, nil
	}
	if err != nil {
		return PhotoDetails{}, fmt.Errorf("read photo details: %w", err)
	}
	details.Camera = cameraName(cameraMake, cameraModel)
	return details, nil
}

// cameraName leaves out the maker if the model names it too, as in "NIKON
// CORPORATION" and "NIKON D750".
func cameraName(maker, model string) string {
	first, _, _ := strings.Cut(maker, " ")
	if first == "" || strings.HasPrefix(strings.ToLower(model), strings.ToLower(first)) {
		return model
	}
	return strings.TrimSpace(maker + " " + model)
}

// insertPhotoKeywords files the keywords of one version of a file.
func insertPhotoKeywords(ctx context.Context, transaction pgx.Tx, revisionID, libraryID string, keywords [][]string) error {
	type keyword struct {
		ID        string   `json:"id"`
		Path      []string `json:"path"`
		Ancestors []string `json:"ancestors"`
		Given     bool     `json:"given"`
	}
	known := make(map[string]*keyword)
	for _, path := range keywords {
		ancestors := []string{}
		for length := 1; length <= len(path); length++ {
			id := fileKeywordID(libraryID, path[:length])
			if known[id] == nil {
				known[id] = &keyword{ID: id, Path: path[:length], Ancestors: slices.Clone(ancestors)}
			}
			known[id].Given = known[id].Given || length == len(path)
			ancestors = append(ancestors, id)
		}
	}
	if len(known) == 0 {
		return nil
	}
	// Two photos with the same keywords can be read at the same time. The order
	// keeps them from waiting for each other.
	if _, err := transaction.Exec(ctx, `
		WITH new AS (
			SELECT * FROM jsonb_to_recordset($3::jsonb) AS keyword (id uuid, path text[], ancestors uuid[], given boolean)
		), filed AS (
			INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors)
			SELECT id, $2::uuid, path, ancestors FROM new ORDER BY id
			ON CONFLICT (keyword_id) DO NOTHING
		)
		INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id)
		SELECT $1::uuid, id, $2::uuid FROM new WHERE given`,
		revisionID, libraryID, slices.Collect(maps.Values(known))); err != nil {
		return fmt.Errorf("save keywords of a photo: %w", err)
	}
	return nil
}

// fileKeywordID is the same for every spelling with capital and small letters.
func fileKeywordID(libraryID string, path []string) string {
	digest := sha256.Sum256([]byte(libraryID + "\x00" + strings.ToLower(strings.Join(path, "\x00"))))
	digest[6], digest[8] = digest[6]&0x0f|0x80, digest[8]&0x3f|0x80 // a UUID of version 8
	return fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}
