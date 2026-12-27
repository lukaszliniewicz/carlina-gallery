// Package descriptions keeps what AI services have seen in photos.
//
// Each detail of a photo shows one result, the newest. What people have corrected
// is stored elsewhere, and whoever reads a result looks there first.
package descriptions

import (
	"context"
	"encoding/json"
	"fmt"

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

// Store shows these results from now on. Those before them stay, except one of the
// same entry. The caller has locked the photos, and these are their present
// versions.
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
		INSERT INTO carlina.photo_descriptions AS result (asset_id, revision_id, detail, entry_id, shown, text, tag_ids, proposed, model)
		SELECT asset_id, revision_id, detail, entry_id, TRUE, text, tag_ids, proposed, model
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
