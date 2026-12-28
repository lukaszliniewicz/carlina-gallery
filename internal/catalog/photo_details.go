package catalog

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photodetails"
)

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
