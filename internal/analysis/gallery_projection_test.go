package analysis

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

func projectionTestHead(component Component, data any) galleryComponentHead {
	return galleryComponentHead{Component: component, Generation: 1, Result: ComponentResult{Status: "ok", Source: "model", Data: jsonBytes(data)}, Origin: ComponentProvenance{RunID: "00000000-0000-4000-8000-000000000001", Model: "synthetic-v1", Executor: "passive", PublishedAt: time.Unix(1, 0).UTC(), TaxonomyVersionID: "00000000-0000-4000-8000-000000000002", Picture: media.PreviewMedium}}
}

func TestGalleryProjectionEffectiveSearchTextAndRawTags(t *testing.T) {
	id := "00000000-0000-4000-8000-000000000003"
	tag := projectionTestHead(Tags, TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: id}}, Proposals: []Proposal{{Label: "unapproved proposal"}}})
	tag.Manifest.Nodes = []Node{{ID: id, Label: "old taxonomy label"}}
	caption := projectionTestHead(Caption, CaptionPayload{Status: "ok", Text: "obsoletecaption"})
	ocr := projectionTestHead(OCR, OCRPayload{Status: "ok", Assessment: "readable", Text: "obsoleteocr", Languages: []string{"en"}})
	landmark := projectionTestHead(Landmarks, LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "Blocked place", Context: "direct"}, {Name: "Visible place", Context: "direct"}}})
	replacement, empty := "human corrected caption", ""
	review := Review{Generation: 2, Input: ReviewInput{CaptionOverride: &replacement, TextOverride: &empty, BlockedNodeIDs: []string{id}, BlockedLandmarkNames: []string{"Blocked place"}}}
	p, e := buildGalleryProjection([]galleryComponentHead{tag, caption, ocr, landmark}, review)
	if e != nil {
		t.Fatal(e)
	}
	if p.Text != "human corrected caption Visible place" {
		t.Fatalf("effective text=%q", p.Text)
	}
	if len(p.ModelTagIDs) != 1 || p.ModelTagIDs[0] != id || p.Provenance[Caption].RunID != caption.Origin.RunID || p.Generations[OCR] != 1 {
		t.Fatal("raw tags or independent provenance lost")
	}
	if e = filterGalleryModelTags(p.Components, nil); e != nil {
		t.Fatal(e)
	}
	var payload TagPayload
	if json.Unmarshal(p.Components[Tags].Data, &payload) != nil || len(payload.Assertions) != 0 || len(payload.Proposals) != 0 {
		t.Fatal("masked tag/proposal leaked")
	}
}

func TestGalleryProjectionManualOnlyAndWitnessValidation(t *testing.T) {
	text := "manual OCR"
	p, e := buildGalleryProjection(nil, Review{Input: ReviewInput{TextOverride: &text}})
	if e != nil || p.Text != text || len(p.Generations) != 0 || len(p.Provenance) != 0 {
		t.Fatalf("manual projection=%+v error=%v", p, e)
	}
	h := projectionTestHead(Caption, CaptionPayload{Status: "ok", Text: "current"})
	for _, mutate := range []func(*galleryComponentHead){func(h *galleryComponentHead) { h.Generation = 0 }, func(h *galleryComponentHead) { h.Origin.Executor = "invented" }, func(h *galleryComponentHead) { h.Origin.RunID = "bad" }, func(h *galleryComponentHead) { h.Result.Source = "user" }, func(h *galleryComponentHead) { h.Component = "unknown" }} {
		bad := h
		mutate(&bad)
		if _, e = buildGalleryProjection([]galleryComponentHead{bad}, Review{}); e == nil {
			t.Fatal("invalid head accepted")
		}
	}
	if _, e = buildGalleryProjection([]galleryComponentHead{h, h}, Review{}); e == nil {
		t.Fatal("duplicate head accepted")
	}
}

func TestGalleryProjectionCurrentModelTagsOnly(t *testing.T) {
	modelID, userID := "00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004"
	result := projectionTestHead(Tags, TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: modelID}, {NodeID: userID}}, Proposals: []Proposal{{Label: "secret proposal"}}})
	components := map[Component]ComponentResult{Tags: result.Result}
	if e := filterGalleryModelTags(components, []GalleryAnalysisTag{{NodeID: modelID, Source: "model"}, {NodeID: userID, Source: "user"}}); e != nil {
		t.Fatal(e)
	}
	var payload TagPayload
	if json.Unmarshal(components[Tags].Data, &payload) != nil || len(payload.Assertions) != 1 || payload.Assertions[0].NodeID != modelID || strings.Contains(string(components[Tags].Data), "proposal") {
		t.Fatal("current tag source precedence lost")
	}
}

func TestGalleryProjectionSearchNormalizationPreservesPayload(t *testing.T) {
	text := "Cafe\u0301"
	head := projectionTestHead(Caption, CaptionPayload{Status: "ok", Text: text})
	p, e := buildGalleryProjection([]galleryComponentHead{head}, Review{})
	if e != nil || p.Text != "Café" {
		t.Fatalf("normalized search=%q err=%v", p.Text, e)
	}
	var caption CaptionPayload
	if json.Unmarshal(p.Components[Caption].Data, &caption) != nil || caption.Text != text {
		t.Fatal("search normalization changed source payload")
	}
}

func TestGalleryProjectionExplicitEmptyLandmarksSurviveReviewRoundTrip(t *testing.T) {
	empty := []string{}
	input, e := ValidateReview(ReviewInput{AssetID: "00000000-0000-4000-8000-000000000001", RevisionID: "00000000-0000-4000-8000-000000000002", RequestKey: "clear-landmarks", LandmarkOverride: &empty})
	if e != nil {
		t.Fatal(e)
	}
	encoded, e := json.Marshal(input)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(string(encoded), `"landmark_override":[]`) {
		t.Fatalf("explicit clear serialized incorrectly: %s", encoded)
	}
	var restored ReviewInput
	if e = json.Unmarshal(encoded, &restored); e != nil {
		t.Fatal(e)
	}
	if restored.LandmarkOverride == nil || *restored.LandmarkOverride == nil || len(*restored.LandmarkOverride) != 0 {
		t.Fatal("explicit empty landmark override did not survive round trip")
	}
	original := map[Component]ComponentResult{Landmarks: projectionTestHead(Landmarks, LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "Previous landmark", Context: "direct"}}}).Result}
	effective := ApplyReview(Manifest{}, original, Review{Generation: 1, Input: restored}, nil)
	var landmarks LandmarkPayload
	if json.Unmarshal(effective[Landmarks].Data, &landmarks) != nil || effective[Landmarks].Source != "user" || landmarks.Candidates == nil || len(landmarks.Candidates) != 0 {
		t.Fatal("explicit clear lost human precedence")
	}
	if text := BuildSearchText(Manifest{}, effective, nil); text != "" {
		t.Fatalf("cleared landmark remained searchable: %q", text)
	}
	inherited := ApplyReview(Manifest{}, original, Review{}, nil)
	if inherited[Landmarks].Source != "model" || BuildSearchText(Manifest{}, inherited, nil) != "Previous landmark" {
		t.Fatal("nil landmark override stopped inheriting")
	}
}
