package photolist

import (
	"context"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"
)

const maximumFiles = 100

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Files finds the photos of a library that have one of these files, and returns their
// IDs by the SHA-256 of the file. It leaves out what the person does not see, and what
// is in the trash.
func (repository *Repository) Files(ctx context.Context, userID, libraryID string, hashes []string) (map[string]string, error) {
	if !isID(libraryID) {
		return nil, InputError("the library has no valid ID")
	}
	if len(hashes) > maximumFiles {
		return nil, InputError(fmt.Sprintf("these are more than %d files", maximumFiles))
	}
	for _, hash := range hashes {
		if !sha256Pattern.MatchString(hash) {
			return nil, InputError("a SHA-256 has 64 digits from 0 to 9 and a to f")
		}
	}
	photos := map[string]string{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		// With all stores and purposes, there is an index for the files.
		rows, _ := transaction.Query(ctx, `
			SELECT DISTINCT ON (revision.sha256) revision.sha256::text, asset.asset_id::text
			FROM carlina.blobs AS file
			JOIN carlina.asset_revisions AS one_of_them ON one_of_them.blob_id = file.blob_id
			JOIN carlina.listed_photos AS photo ON photo.asset_id = one_of_them.asset_id AND photo.trashed_at IS NULL
			`+shownSQL+`
			WHERE file.library_id = $2::uuid AND file.store_id = ANY(ARRAY(SELECT store_id FROM carlina.stores))
			  AND file.purpose IN ('original', 'cache', 'source') AND file.sha256 = ANY($3::char(64)[]) AND revision.sha256 = file.sha256 AND `+visibleSQL+`
			ORDER BY revision.sha256, asset.created_at, asset.asset_id`, userID, libraryID, hashes)
		var hash, id string
		_, err := pgx.ForEachRow(rows, []any{&hash, &id}, func() error {
			photos[hash] = id
			return nil
		})
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("find the photos of files: %w", err)
	}
	return photos, nil
}
