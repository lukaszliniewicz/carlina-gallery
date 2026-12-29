package photochanges

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// caption is what a person writes about photos. Nil is the text from the file.
type caption struct{ text *string }

func (writing *caption) rules() rules { return rules{photos: 200, who: contributors, arrived: true} }

func (writing *caption) check() error {
	if writing.text != nil && !analysis.ValidCaption(*writing.text) {
		return photolist.InputError("this caption is too long, or has characters that cannot be shown")
	}
	return nil
}

func (writing *caption) apply(ctx context.Context, batch *batch) error {
	rows, _ := batch.Query(ctx, `
		SELECT state.asset_id::text, entry.snapshot->>'caption_override'
		FROM carlina.analysis_review_states AS state
		JOIN carlina.analysis_review_revisions AS entry ON entry.review_revision_id = state.head_id
		WHERE state.asset_id = ANY($1::uuid[])`, batch.ids())
	now := map[string]*string{}
	var id string
	var text *string
	if _, err := pgx.ForEachRow(rows, []any{&id, &text}, func() error {
		now[id] = text
		return nil
	}); err != nil {
		return err
	}
	for _, photo := range batch.photos {
		before := now[photo.ID]
		if equal(before, writing.text) {
			batch.unchanged++
			continue
		}
		undo := map[string]any{"caption": before}
		if !batch.leave(photo.ID, undo, map[string]any{"caption": writing.text}) {
			continue
		}
		if err := analysis.SetCaption(ctx, batch.Tx, analysis.HumanActor(batch.actor), batch.key, photo.Library,
			analysis.ReviewTarget{AssetID: photo.ID, RevisionID: photo.Version}, writing.text); err != nil {
			return err
		}
		batch.done(photo.ID, undo)
	}
	return nil
}
