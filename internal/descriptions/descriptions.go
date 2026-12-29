// Package descriptions keeps what AI services have seen in photos.
//
// Each detail of a photo shows one result, the newest. What people have corrected
// is in carlina.photo_corrections, and whoever reads a result looks there first.
package descriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

// The details that a model can be asked for.
const (
	Tags      = "tags"
	Caption   = "caption"
	Text      = "text"
	Landmarks = "landmarks"
)

// Result is what a model has seen of one detail of a photo.
type Result struct {
	PhotoID string `json:"asset_id"`
	Version string `json:"revision_id"`
	Detail  string `json:"detail"`
	// Entry is the ID of the entry of the queue that has asked for it, if one has.
	Entry *string `json:"entry_id"`
	// Text has a line for each landmark. Tags do not have it. An empty text means
	// that there is nothing of this kind in the photo.
	Text string `json:"text"`
	// Tags are IDs of tags of the library, and Proposed the names of others.
	Tags     []string `json:"tag_ids"`
	Proposed []string `json:"proposed"`
	Model    string   `json:"model"`
}

// Names are the landmarks in a text.
func Names(text string) []string {
	if text == "" {
		return []string{}
	}
	return strings.Split(text, "\n")
}

// Store shows these results from now on. Those before them stay, except one of the
// same entry. The caller has locked the photos, and these are their present
// versions. Their time is that of the clock and not of the transaction, which may have
// begun before another one that had the photo first.
func Store(ctx context.Context, transaction pgx.Tx, results []Result) error {
	if len(results) == 0 {
		return nil
	}
	photos := make([]string, len(results))
	for index, result := range results {
		photos[index] = result.PhotoID
		results[index].Tags, results[index].Proposed = append([]string{}, result.Tags...), append([]string{}, result.Proposed...)
	}
	rows, err := json.Marshal(results)
	if err != nil {
		return err
	}
	for _, statement := range []string{`
		UPDATE carlina.photo_descriptions AS before SET shown = FALSE
		FROM jsonb_populate_recordset(NULL::carlina.photo_descriptions, $1) AS result
		WHERE before.asset_id = result.asset_id AND before.detail = result.detail AND before.shown`, `
		INSERT INTO carlina.photo_descriptions AS result (asset_id, revision_id, detail, entry_id, shown, text, tag_ids, proposed, model, made_at)
		SELECT asset_id, revision_id, detail, entry_id, TRUE, text, tag_ids, proposed, model, clock_timestamp()
		FROM jsonb_populate_recordset(NULL::carlina.photo_descriptions, $1)
		ON CONFLICT (asset_id, detail, entry_id) DO UPDATE SET revision_id = excluded.revision_id, shown = TRUE, text = excluded.text,
			tag_ids = excluded.tag_ids, proposed = excluded.proposed, model = excluded.model, made_at = excluded.made_at`,
	} {
		if _, err := transaction.Exec(ctx, statement, rows); err != nil {
			return fmt.Errorf("store what a model has seen: %w", err)
		}
	}
	return refresh(ctx, transaction, photos)
}

// refresh brings the tags of the photos up to date.
func refresh(ctx context.Context, transaction pgx.Tx, photos []string) error {
	// Somebody who tags one of them at this moment began with the tags from before.
	// The change of its row makes them begin again.
	if _, err := transaction.Exec(ctx, `UPDATE carlina.assets SET updated_at = clock_timestamp() WHERE asset_id = ANY($1::uuid[])`, photos); err != nil {
		return fmt.Errorf("store what a model has seen: %w", err)
	}
	return phototags.Refresh(ctx, transaction, photos)
}

// Discard takes away the results of an entry for some photos, and shows the newest
// of the others again. The caller has locked the photos.
func Discard(ctx context.Context, transaction pgx.Tx, entry string, photos []string) error {
	if _, err := transaction.Exec(ctx, `
		DELETE FROM carlina.photo_descriptions WHERE asset_id = ANY($1::uuid[]) AND entry_id = $2::uuid`, photos, entry); err != nil {
		return fmt.Errorf("discard what a model has seen: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.photo_descriptions AS result SET shown = TRUE
		FROM (
			SELECT DISTINCT ON (asset_id, detail) asset_id, detail, entry_id FROM carlina.photo_descriptions
			WHERE asset_id = ANY($1::uuid[]) ORDER BY asset_id, detail, shown DESC, made_at DESC
		) AS newest
		WHERE NOT result.shown AND result.asset_id = newest.asset_id AND result.detail = newest.detail
		  AND result.entry_id IS NOT DISTINCT FROM newest.entry_id`, photos); err != nil {
		return fmt.Errorf("show former results again: %w", err)
	}
	return refresh(ctx, transaction, photos)
}

// Settle ends a proposal of models in some photos. They get the tag of their library
// that is in tags, unless it is empty. The caller has locked the photos.
func Settle(ctx context.Context, transaction pgx.Tx, name string, tags map[string]string, photos []string) error {
	libraries, ids := make([]string, 0, len(tags)), make([]string, 0, len(tags))
	for library, tag := range tags {
		if tag != "" {
			libraries, ids = append(libraries, library), append(ids, tag)
		}
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.photo_descriptions AS result SET
			proposed = ARRAY(SELECT name FROM unnest(result.proposed) AS name WHERE lower(normalize(name, NFC)) <> lower(normalize($1, NFC))),
			tag_ids = result.tag_ids || ARRAY(
				SELECT given.tag_id FROM unnest($2::uuid[], $3::uuid[]) AS given (library_id, tag_id)
				WHERE given.library_id = asset.library_id AND given.tag_id <> ALL(result.tag_ids))
		FROM carlina.assets AS asset
		WHERE result.asset_id = ANY($4::uuid[]) AND asset.asset_id = result.asset_id
		  AND lower(normalize($1, NFC)) IN (SELECT lower(normalize(name, NFC)) FROM unnest(result.proposed) AS name)`,
		name, libraries, ids, photos); err != nil {
		return fmt.Errorf("settle a proposed tag: %w", err)
	}
	return refresh(ctx, transaction, photos)
}
