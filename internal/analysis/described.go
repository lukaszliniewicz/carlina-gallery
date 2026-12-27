package analysis

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"

	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
)

// detailOf is what the queue calls a component.
var detailOf = map[Component]string{
	Tags: descriptions.Tags, Caption: descriptions.Caption, OCR: descriptions.Text, Landmarks: descriptions.Landmarks,
}

// described is a successful result as the lists and the queue read it.
func described(component Component, result ComponentResult) (descriptions.Result, error) {
	out := descriptions.Result{Detail: detailOf[component]}
	var e error
	switch component {
	case Tags:
		var tags TagPayload
		e = DecodeStrict(result.Data, &tags)
		for _, tag := range tags.Assertions {
			out.Tags = append(out.Tags, tag.NodeID)
		}
		for _, tag := range tags.Proposals {
			out.Proposed = append(out.Proposed, norm.NFC.String(tag.Label))
		}
	case Caption:
		var caption CaptionPayload
		e = DecodeStrict(result.Data, &caption)
		out.Text = caption.Text
	case OCR:
		var text OCRPayload
		e = DecodeStrict(result.Data, &text)
		out.Text = text.Text
	case Landmarks:
		var landmarks LandmarkPayload
		e = DecodeStrict(result.Data, &landmarks)
		names := make([]string, len(landmarks.Candidates))
		for index, landmark := range landmarks.Candidates {
			names[index] = landmark.Name
		}
		out.Text = strings.Join(names, "\n")
	}
	if e != nil {
		return out, ErrConflict
	}
	out.Text = norm.NFC.String(out.Text)
	return out, nil
}

// addQueueResults puts what the queue shows for this version of the file in place
// of older results. The queue does not know some things that they have.
func addQueueResults(ctx context.Context, tx pgx.Tx, target ReviewTarget, components map[Component]ComponentResult, provenance map[Component]ComponentProvenance) error {
	rows, _ := tx.Query(ctx, `SELECT detail, text, tag_ids::text[], model, made_at FROM carlina.photo_descriptions
		WHERE asset_id = $1::uuid AND revision_id = $2::uuid AND shown AND entry_id IS NOT NULL`, target.AssetID, target.RevisionID)
	var detail, text, model string
	var tags []string
	var madeAt time.Time
	_, e := pgx.ForEachRow(rows, []any{&detail, &text, &tags, &model, &madeAt}, func() error {
		var component Component
		var payload any
		switch detail {
		case descriptions.Tags:
			assertions := make([]TagAssertion, len(tags))
			for index, tag := range tags {
				assertions[index].NodeID = tag
			}
			component, payload = Tags, TagPayload{Status: "ok", Assertions: assertions}
		case descriptions.Caption:
			component, payload = Caption, CaptionPayload{Status: "ok", Text: text}
		case descriptions.Text:
			assessment := "readable"
			if text == "" {
				assessment = "none_detected"
			}
			component, payload = OCR, OCRPayload{Status: "ok", Assessment: assessment, Text: text, Languages: []string{}}
		case descriptions.Landmarks:
			candidates := []Landmark{}
			for name := range strings.Lines(text) {
				candidates = append(candidates, Landmark{Name: strings.TrimSuffix(name, "\n"), Context: "uncertain"})
			}
			component, payload = Landmarks, LandmarkPayload{Status: "ok", Candidates: candidates}
		}
		components[component] = ComponentResult{Status: "ok", Source: "model", Data: jsonBytes(payload)}
		provenance[component] = ComponentProvenance{Model: model, PublishedAt: madeAt}
		return nil
	})
	return safeDB(e)
}
