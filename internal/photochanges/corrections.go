package photochanges

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// correction is what a person says in place of a model or the file. Nil is what
// those say again, and an empty text that there is nothing of this kind in the photo.
type correction struct {
	// detail is the caption, the text or the landmarks. The change and the column of
	// carlina.photo_corrections have the same name.
	detail string
	// text has a line for each landmark.
	text *string
}

const maximumLandmarks = 8

// longest is how many letters a person can write, for one landmark or for all of a
// text. A model can write no more.
var longest = map[string]int{descriptions.Caption: 2048, descriptions.Text: 8192, descriptions.Landmarks: 160}

func (writing *correction) rules() rules { return rules{photos: 1000, who: contributors} }

func (writing *correction) UnmarshalJSON(text []byte) error {
	if writing.detail != descriptions.Landmarks {
		return strict(text, &writing.text)
	}
	var names *[]string
	if err := strict(text, &names); err != nil || names == nil {
		return err
	}
	lines := []string{}
	for _, name := range *names {
		if name = strings.Join(strings.Fields(name), " "); name != "" && !slices.Contains(lines, name) {
			lines = append(lines, name)
		}
		if len(lines) > maximumLandmarks {
			break // check refuses these, however many follow
		}
	}
	writing.text = new(strings.Join(lines, "\n"))
	return nil
}

func (writing *correction) check() error {
	if writing.text == nil {
		return nil
	}
	// This can make a text longer, and what is saved has to pass this check again on
	// the way back.
	writing.text = new(norm.NFC.String(*writing.text))
	parts := []string{*writing.text}
	if writing.detail == descriptions.Landmarks {
		if parts = descriptions.Names(*writing.text); len(parts) > maximumLandmarks {
			return photolist.InputError(fmt.Sprintf("a photo has at most %d landmarks", maximumLandmarks))
		}
	}
	for _, part := range parts {
		if utf8.RuneCountInString(part) > longest[writing.detail] || strings.ContainsRune(part, 0) {
			return photolist.InputError(fmt.Sprintf("%q is longer than %d letters, or has some that cannot be shown", writing.detail, longest[writing.detail]))
		}
	}
	return nil
}

// change is the change after which a photo has this text.
func (writing *correction) change(text *string) map[string]any {
	if text != nil && writing.detail == descriptions.Landmarks {
		return map[string]any{writing.detail: descriptions.Names(*text)}
	}
	return map[string]any{writing.detail: text}
}

func (writing *correction) apply(ctx context.Context, batch *batch) error {
	rows, _ := batch.Query(ctx, `
		SELECT asset_id::text, `+writing.detail+` FROM carlina.photo_corrections WHERE asset_id = ANY($1::uuid[])`, batch.ids())
	now := map[string]*string{}
	var id string
	var text *string
	if _, err := pgx.ForEachRow(rows, []any{&id, &text}, func() error {
		now[id] = text
		return nil
	}); err != nil {
		return err
	}
	var ids []string
	for _, photo := range batch.photos {
		before := now[photo.ID]
		if equal(before, writing.text) {
			batch.unchanged++
			continue
		}
		undo := writing.change(before)
		if !batch.leave(photo.ID, undo, writing.change(writing.text)) {
			continue
		}
		ids = append(ids, photo.ID)
		batch.done(photo.ID, undo)
	}
	return batch.correct(ctx, writing.detail, "text", ids, slices.Repeat([]*string{writing.text}, len(ids)))
}

// correct writes one column of the corrections, with a value for each photo.
func (batch *batch) correct(ctx context.Context, column, kind string, ids []string, values []*string) error {
	_, err := batch.Exec(ctx, `
		INSERT INTO carlina.photo_corrections (asset_id, `+column+`, changed_by)
		SELECT asset_id, value::`+kind+`, $3::uuid FROM unnest($1::uuid[], $2::text[]) AS given (asset_id, value)
		ON CONFLICT (asset_id) DO UPDATE SET `+column+` = excluded.`+column+`, changed_at = excluded.changed_at, changed_by = excluded.changed_by`,
		ids, values, batch.actor.UserID)
	return err
}
