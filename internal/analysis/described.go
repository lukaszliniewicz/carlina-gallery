package analysis

import (
	"strings"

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
