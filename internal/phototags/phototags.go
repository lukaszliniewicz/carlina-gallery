// Package phototags keeps carlina.photo_tags, the one table that says which tags
// a photo has now. Lists and filters read nothing else.
//
// Where the tags come from is stored elsewhere, and the view
// carlina.photo_tags_now puts it together: what people have tagged, what an AI
// service has seen in the present version of the file, and what the file itself
// says, without the tags that a person has removed from the photo.
package phototags

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// NamesSQL has the tags that people and AI services use, and the keywords of files.
// For people, all tags that are "called" the same are one tag, wherever they come
// from. A tag that is a part of another one has its name. The groups of tags, such as
// "Subject", have a depth of 0.
const NamesSQL = `(
	SELECT library_id, node_id AS tag_id, label AS name, lower(normalize(label, NFC)) AS called, cardinality(ancestors) AS depth, ancestors, deprecated, FALSE AS from_file
	FROM carlina.active_tags
	UNION ALL
	SELECT library_id, keyword_id, path[cardinality(path)], lower(normalize(path[cardinality(path)], NFC)), cardinality(path), ancestors, FALSE, TRUE
	FROM carlina.file_keywords)`

// Refresh brings the table up to date for the given photos. Whoever changes one of
// the sources calls it in the same transaction, and after another version of a
// file has become the current one. It writes only what is different.
func Refresh(ctx context.Context, transaction pgx.Tx, assetIDs []string) error {
	// If somebody has taken a tag away from a photo, it matters what is below that tag.
	// The tags of its library stay where they are until the end of the transaction.
	if _, err := transaction.Exec(ctx, `
		SELECT FROM carlina.taxonomy_states WHERE library_id IN (
			SELECT asset.library_id FROM carlina.photo_corrections AS said JOIN carlina.assets AS asset USING (asset_id)
			WHERE said.asset_id = ANY($1::uuid[]) AND said.hidden_tags <> '{}')
		ORDER BY library_id FOR SHARE`, assetIDs); err != nil {
		return fmt.Errorf("hold the tags of a library: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		WITH now AS MATERIALIZED (
			SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now WHERE asset_id = ANY($1::uuid[])
		), gone AS (
			DELETE FROM carlina.photo_tags AS tag
			WHERE tag.asset_id = ANY($1::uuid[])
			  AND NOT EXISTS (SELECT FROM now WHERE now.asset_id = tag.asset_id AND now.tag_id = tag.tag_id)
		)
		INSERT INTO carlina.photo_tags AS tag (asset_id, tag_id, origin)
		SELECT now.asset_id, now.tag_id, now.origin FROM now
		WHERE NOT EXISTS (
			SELECT FROM carlina.photo_tags AS present
			WHERE present.asset_id = now.asset_id AND present.tag_id = now.tag_id AND present.origin = now.origin)
		ON CONFLICT (asset_id, tag_id) DO UPDATE SET origin = excluded.origin`, assetIDs); err != nil {
		return fmt.Errorf("refresh the tags of photos: %w", err)
	}
	return nil
}
