package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
)

func TestValidationPrimitivesAndTokenLifecycle(t *testing.T) {
	validID := "123e4567-e89b-42d3-a456-426614174000"
	if !ValidUUID(validID) || ValidUUID(strings.ToUpper(validID)) || ValidUUID("123e4567-e89b-02d3-a456-426614174000") ||
		ValidUUID("123e4567-e89b-42d3-0456-426614174000") {
		t.Fatal("UUID validation did not enforce the canonical project format")
	}
	if !ValidDigest(strings.Repeat("a", 64)) || ValidDigest(strings.Repeat("A", 64)) || ValidDigest(strings.Repeat("a", 63)) {
		t.Fatal("digest validation did not enforce 64 lowercase hexadecimal characters")
	}
	if !ValidKey("A0.key_1:part-2") || !ValidKey(strings.Repeat("k", 100)) ||
		ValidKey("") || ValidKey(strings.Repeat("k", 101)) || ValidKey("ключ") || ValidKey("has space") {
		t.Fatal("key validation did not enforce the bounded ASCII key alphabet")
	}

	raw, hash, err := NewToken()
	if err != nil {
		t.Fatalf("NewToken: %v", err)
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(raw)
	if err != nil || len(raw) != 43 || len(decoded) != 32 {
		t.Fatalf("token is not canonical base64url for 32 bytes: length=%d decoded=%d err=%v", len(raw), len(decoded), err)
	}
	actor, err := ActorForToken(raw)
	if err != nil || actor.TokenHash != hash || !ValidDigest(hash) || strings.Contains(actor.TokenHash, raw) {
		t.Fatalf("token actor does not contain the one-way hash: actor=%+v err=%v", actor, err)
	}
	if _, err := ActorForToken(raw + "="); err == nil {
		t.Fatal("padded token was accepted")
	}
	if _, err := ActorForToken(strings.Repeat("A", 42)); err == nil {
		t.Fatal("short token was accepted")
	}
	if _, err := ActorForToken(strings.Repeat("A", 42) + "!"); err == nil {
		t.Fatal("malformed token was accepted")
	}
	if _, err := ActorForToken(strings.Repeat("A", 42) + "B"); err == nil {
		t.Fatal("noncanonical base64 trailing bits were accepted")
	}
}

func TestCanonicalDigestUsesJSONAndSafeErrors(t *testing.T) {
	got, err := CanonicalDigest(map[string]any{"z": 2, "a": "x"})
	if err != nil {
		t.Fatalf("CanonicalDigest: %v", err)
	}
	wantBytes := []byte(`{"a":"x","z":2}`)
	wantHash := sha256.Sum256(wantBytes)
	if got != hex.EncodeToString(wantHash[:]) {
		t.Fatalf("digest mismatch: got %s", got)
	}
	if _, err := CanonicalDigest(failingJSON{}); err != ErrInvalidInput || strings.Contains(fmt.Sprint(err), "private marker") {
		t.Fatalf("marshal failure was not converted to a safe constant error: %v", err)
	}
}

func TestDecodeStrictRejectsUnknownDuplicateDepthAndTrailingJSON(t *testing.T) {
	type nested struct {
		Value int `json:"value"`
	}
	type request struct {
		Name  string `json:"name"`
		Child nested `json:"child"`
	}
	var decoded request
	if err := DecodeStrict([]byte(`{"name":"ok","child":{"value":3}}`), &decoded); err != nil || decoded.Child.Value != 3 {
		t.Fatalf("valid strict value failed: value=%+v err=%v", decoded, err)
	}
	for name, raw := range map[string][]byte{
		"unknown field":        []byte(`{"name":"ok","extra":true}`),
		"duplicate root key":   []byte(`{"name":"one","name":"two"}`),
		"duplicate nested key": []byte(`{"name":"ok","child":{"value":1,"value":2}}`),
		"escaped duplicate":    []byte(`{"name":"ok","\u006eame":"two"}`),
		"multiple values":      []byte(`{"name":"ok"} {"name":"again"}`),
		"invalid UTF-8":        {0x22, 0xff, 0x22},
	} {
		t.Run(name, func(t *testing.T) {
			if err := DecodeStrict(raw, &decoded); err != ErrInvalidInput {
				t.Fatalf("expected safe invalid-input error, got %v", err)
			}
		})
	}

	var arbitrary any
	depth16 := []byte(strings.Repeat("[", maxJSONDepth) + "0" + strings.Repeat("]", maxJSONDepth))
	if err := DecodeStrict(depth16, &arbitrary); err != nil {
		t.Fatalf("depth %d should be accepted: %v", maxJSONDepth, err)
	}
	depth17 := []byte(strings.Repeat("[", maxJSONDepth+1) + "0" + strings.Repeat("]", maxJSONDepth+1))
	if err := DecodeStrict(depth17, &arbitrary); err != ErrInvalidInput {
		t.Fatalf("depth above %d was accepted: %v", maxJSONDepth, err)
	}
	tooLarge := bytes.Repeat([]byte{' '}, int(MaxRequestBytes)+1)
	if err := DecodeStrict(tooLarge, &arbitrary); err != ErrInvalidInput {
		t.Fatalf("oversized JSON was accepted: %v", err)
	}
}

func TestNormalizeAccessAndRunDefaultsBoundsAndCopies(t *testing.T) {
	access, err := NormalizeAccess(AccessSpec{
		LibraryID: testUUID(901), Destination: "  remote model  ", ApproveExternal: true, AllowManaged: true,
	})
	if err != nil || access.Destination != "remote model" || access.Picture != media.PreviewMedium || access.ExpiresInSeconds != 86400 {
		t.Fatalf("access defaults or destination normalization failed: %+v err=%v", access, err)
	}
	access.SourceBindingIDs = []string{testUUID(902)}
	if _, err := NormalizeAccess(access); err != nil {
		t.Fatalf("valid source binding rejected: %v", err)
	}
	badAccess := access
	badAccess.SourceBindingIDs = []string{testUUID(902), testUUID(902)}
	if _, err := NormalizeAccess(badAccess); err == nil {
		t.Fatal("duplicate source binding accepted")
	}
	badAccess = access
	badAccess.ApproveExternal = false
	if _, err := NormalizeAccess(badAccess); err == nil {
		t.Fatal("external processing without explicit approval accepted")
	}
	badAccess = access
	badAccess.Destination = "remote\nmodel"
	if _, err := NormalizeAccess(badAccess); err == nil {
		t.Fatal("multiline destination accepted")
	}
	badAccess = access
	badAccess.AllowManaged = false
	badAccess.SourceBindingIDs = nil
	if _, err := NormalizeAccess(badAccess); err == nil {
		t.Fatal("empty source scope accepted")
	}
	for _, expiry := range []int{300, 604800} {
		bounded := AccessSpec{LibraryID: testUUID(908), Destination: "model", ApproveExternal: true, AllowManaged: true, ExpiresInSeconds: expiry}
		if _, err := NormalizeAccess(bounded); err != nil {
			t.Fatalf("inclusive expiry bound %d rejected: %v", expiry, err)
		}
	}
	bindings := make([]string, 64)
	for index := range bindings {
		bindings[index] = testUUID(1000 + index)
	}
	if _, err := NormalizeAccess(AccessSpec{LibraryID: testUUID(908), Destination: "model", ApproveExternal: true, SourceBindingIDs: bindings}); err != nil {
		t.Fatalf("maximum source scope rejected: %v", err)
	}
	bindings = append(bindings, testUUID(1100))
	if _, err := NormalizeAccess(AccessSpec{LibraryID: testUUID(908), Destination: "model", ApproveExternal: true, SourceBindingIDs: bindings}); err == nil {
		t.Fatal("more than 64 source bindings accepted")
	}

	input := CreateRunInput{RequestKey: "req:one", AssetIDs: []string{testUUID(903), testUUID(904)}, Model: "  vision-v1  "}
	run, err := NormalizeRun(input)
	if err != nil {
		t.Fatalf("NormalizeRun: %v", err)
	}
	if run.Model != "vision-v1" || run.BatchSize != 4 || run.MaxInFlight != 1 || run.LeaseSeconds != 300 ||
		!equalComponents(run.Components, []Component{Tags, Caption, OCR, Landmarks}) {
		t.Fatalf("run defaults are wrong: %+v", run)
	}
	for _, bounds := range []struct{ batch, inflight, lease int }{{1, 1, 30}, {8, 4, 900}} {
		bounded := input
		bounded.AssetIDs = append([]string(nil), input.AssetIDs...)
		bounded.Components = []Component{Tags}
		bounded.BatchSize, bounded.MaxInFlight, bounded.LeaseSeconds = bounds.batch, bounds.inflight, bounds.lease
		if _, err := NormalizeRun(bounded); err != nil {
			t.Fatalf("inclusive run bounds %+v rejected: %v", bounds, err)
		}
	}
	maxAssets := make([]string, MaxRunItems)
	for index := range maxAssets {
		maxAssets[index] = testUUID(2000 + index)
	}
	if _, err := NormalizeRun(CreateRunInput{RequestKey: "key", AssetIDs: maxAssets, Model: "model"}); err != nil {
		t.Fatalf("maximum asset selection rejected: %v", err)
	}
	if _, err := NormalizeRun(CreateRunInput{RequestKey: "key", AssetIDs: append(maxAssets, testUUID(4000)), Model: "model"}); err == nil {
		t.Fatal("more than MaxRunItems assets accepted")
	}
	if _, err := NormalizeRun(CreateRunInput{RequestKey: "key", AssetIDs: []string{testUUID(903)}, Model: strings.Repeat("m", 128), Instructions: strings.Repeat("i", 4096)}); err != nil {
		t.Fatalf("inclusive model/instruction bounds rejected: %v", err)
	}
	input.Components = []Component{OCR, Tags}
	run, err = NormalizeRun(input)
	if err != nil || !equalComponents(run.Components, []Component{Tags, OCR}) {
		t.Fatalf("run components are not canonicalized: %v %v", run.Components, err)
	}
	if len(input.AssetIDs) != len(run.AssetIDs) || input.AssetIDs[0] != run.AssetIDs[0] {
		t.Fatal("run normalization changed selection order")
	}
	input.AssetIDs[0] = testUUID(905)
	if run.AssetIDs[0] == input.AssetIDs[0] {
		t.Fatal("run normalization did not copy the asset selection")
	}

	for name, mutate := range map[string]func(*CreateRunInput){
		"duplicate asset":         func(value *CreateRunInput) { value.AssetIDs = []string{testUUID(906), testUUID(906)} },
		"duplicate component":     func(value *CreateRunInput) { value.Components = []Component{Tags, Tags} },
		"unknown component":       func(value *CreateRunInput) { value.Components = []Component{"people"} },
		"blank model":             func(value *CreateRunInput) { value.Model = " \t " },
		"model over limit":        func(value *CreateRunInput) { value.Model = strings.Repeat("m", 129) },
		"instructions over limit": func(value *CreateRunInput) { value.Instructions = strings.Repeat("i", 4097) },
		"batch below range":       func(value *CreateRunInput) { value.BatchSize = -1 },
		"batch above range":       func(value *CreateRunInput) { value.BatchSize = 9 },
		"inflight below range":    func(value *CreateRunInput) { value.MaxInFlight = -1 },
		"inflight above range":    func(value *CreateRunInput) { value.MaxInFlight = 5 },
		"lease below range":       func(value *CreateRunInput) { value.LeaseSeconds = 29 },
		"lease above range":       func(value *CreateRunInput) { value.LeaseSeconds = 901 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := CreateRunInput{RequestKey: "key", AssetIDs: []string{testUUID(907)}, Model: "model"}
			mutate(&bad)
			if _, err := NormalizeRun(bad); err == nil {
				t.Fatal("invalid run was accepted")
			}
		})
	}
	for name, mutate := range map[string]func(*AccessSpec){
		"expiry below range":     func(value *AccessSpec) { value.ExpiresInSeconds = 299 },
		"expiry above range":     func(value *AccessSpec) { value.ExpiresInSeconds = 604801 },
		"unknown picture":        func(value *AccessSpec) { value.Picture = "small" },
		"destination over limit": func(value *AccessSpec) { value.Destination = strings.Repeat("d", 129) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := AccessSpec{LibraryID: testUUID(908), Destination: "model", ApproveExternal: true, AllowManaged: true}
			mutate(&bad)
			if _, err := NormalizeAccess(bad); err == nil {
				t.Fatal("invalid access was accepted")
			}
		})
	}
}

func TestValidateReviewBoundsAndUnicodeComparison(t *testing.T) {
	caption := "  user caption\nwith a second line  "
	ocr := "こんにちは\n你好"
	landmarks := []string{"  Eiffel Tower  "}
	input := ReviewInput{
		AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "review:1",
		BlockedNodeIDs: []string{testUUID(1)}, BlockedLandmarkNames: []string{"E\u0301IFFEL TOWER"},
		CaptionOverride: &caption, TextOverride: &ocr, LandmarkOverride: &landmarks,
	}
	normalized, err := ValidateReview(input)
	if err != nil {
		t.Fatalf("valid review rejected: %v", err)
	}
	if *normalized.TextOverride != ocr || *normalized.CaptionOverride != caption || (*normalized.LandmarkOverride)[0] != "Eiffel Tower" {
		t.Fatalf("review normalization changed free text or failed to trim names: %+v", normalized)
	}
	if comparisonName(normalized.BlockedLandmarkNames[0]) != comparisonName("Éiffel tower") {
		t.Fatal("canonically equivalent, case-insensitive landmark names do not compare equally")
	}
	if _, err := ValidateReview(ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key", ExpectedGeneration: -1}); err == nil {
		t.Fatal("negative review generation accepted")
	}
	if _, err := ValidateReview(ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key", BlockedNodeIDs: []string{testUUID(1), testUUID(1)}}); err == nil {
		t.Fatal("duplicate blocked node accepted")
	}
	if _, err := ValidateReview(ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key", BlockedLandmarkNames: []string{strings.Repeat("n", 129)}}); err == nil {
		t.Fatal("oversized blocked name accepted")
	}
	badText := "bad\x00text"
	if _, err := ValidateReview(ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key", TextOverride: &badText}); err == nil {
		t.Fatal("NUL in OCR override accepted")
	}
	tooManyLandmarks := make([]string, 9)
	for index := range tooManyLandmarks {
		tooManyLandmarks[index] = fmt.Sprintf("place %d", index)
	}
	if _, err := ValidateReview(ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key", LandmarkOverride: &tooManyLandmarks}); err == nil {
		t.Fatal("more than eight human landmark names accepted")
	}
	for name, mutate := range map[string]func(*ReviewInput){
		"caption over limit": func(value *ReviewInput) {
			text := strings.Repeat("c", MaxCaptionRunes+1)
			value.CaptionOverride = &text
		},
		"text over limit": func(value *ReviewInput) { text := strings.Repeat("x", MaxTextRunes+1); value.TextOverride = &text },
		"more than 1024 blocked nodes": func(value *ReviewInput) {
			value.BlockedNodeIDs = make([]string, 1025)
			for index := range value.BlockedNodeIDs {
				value.BlockedNodeIDs[index] = testUUID(5000 + index)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key"}
			mutate(&bad)
			if _, err := ValidateReview(bad); err == nil {
				t.Fatal("out-of-bound review accepted")
			}
		})
	}
	blocked := make([]string, 64)
	for index := range blocked {
		blocked[index] = testUUID(6000 + index)
	}
	if _, err := ValidateReview(ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key", BlockedNodeIDs: blocked}); err != nil {
		t.Fatalf("maximum blocked-node set rejected: %v", err)
	}
	maximumNames := make([]string, 8)
	for index := range maximumNames {
		maximumNames[index] = fmt.Sprintf("place %d", index)
	}
	if _, err := ValidateReview(ReviewInput{AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "key", LandmarkOverride: &maximumNames}); err != nil {
		t.Fatalf("maximum landmark override rejected: %v", err)
	}
}

func TestValidateComponentsMixedResultsAndOptionalOCRStates(t *testing.T) {
	manifest := testManifest(Tags, Caption, OCR, Landmarks)
	input := map[Component]json.RawMessage{
		Tags: json.RawMessage(fmt.Sprintf(`{"status":"ok","assertions":[{"node_id":%q},{"node_id":%q,"confidence":0.8}],"proposals":[{"label":"rose","parent_node_id":%q,"evidence":"red petals"}]}`,
			testUUID(7), testUUID(8), testUUID(7))),
		Caption:   json.RawMessage(`{"status":"ok","text":"A quiet garden."}`),
		OCR:       json.RawMessage(`{"status":"ok","assessment":"partially_readable","text":"こんにちは café","languages":["ja-JP"],"truncated":true}`),
		Landmarks: json.RawMessage(`{"status":"ok","candidates":[{"name":" 東京タワー ","context":"direct"}]}`),
	}
	results, err := ValidateComponents(input, manifest)
	if err != nil {
		t.Fatalf("mixed valid result rejected: %v", err)
	}
	for _, component := range []Component{Tags, Caption, OCR, Landmarks} {
		if result := results[component]; result.Status != "ok" || result.Source != "model" || len(result.Data) == 0 {
			t.Fatalf("component %s did not publish independently: %+v", component, result)
		}
	}
	var tags TagPayload
	if err := DecodeStrict(results[Tags].Data, &tags); err != nil || len(tags.Assertions) != 1 || tags.Assertions[0].NodeID != testUUID(8) {
		t.Fatalf("broader assertion was not reduced to its more-specific child: %+v err=%v", tags, err)
	}
	var ocr OCRPayload
	if err := DecodeStrict(results[OCR].Data, &ocr); err != nil || ocr.Text != "こんにちは café" || !ocr.Truncated || ocr.Languages[0] != "ja-JP" {
		t.Fatalf("OCR text/script or explicit truncation changed: %+v err=%v", ocr, err)
	}
	var landmarks LandmarkPayload
	if err := DecodeStrict(results[Landmarks].Data, &landmarks); err != nil || landmarks.Candidates[0].Name != "東京タワー" {
		t.Fatalf("landmark normalization failed: %+v err=%v", landmarks, err)
	}

	missing, err := ValidateComponents(nil, testManifest(OCR))
	if err != nil || missing[OCR].Status != "failed" || missing[OCR].Code != "missing_component" {
		t.Fatalf("missing optional OCR did not become an independent failure: %+v err=%v", missing, err)
	}
	for name, payload := range map[string]string{
		"unreadable":                `{"status":"ok","assessment":"unreadable","text":"","languages":[],"truncated":false}`,
		"none detected":             `{"status":"ok","assessment":"none_detected","text":"","languages":[],"truncated":false}`,
		"truncated original script": `{"status":"ok","assessment":"readable","text":"文字","languages":["zh-Hant"],"truncated":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ValidateComponents(map[Component]json.RawMessage{OCR: json.RawMessage(payload)}, testManifest(OCR))
			if err != nil || got[OCR].Status != "ok" {
				t.Fatalf("valid OCR assessment rejected: result=%+v err=%v", got[OCR], err)
			}
		})
	}
	for name, payload := range map[string]string{
		"none detected cannot be truncated": `{"status":"ok","assessment":"none_detected","text":"","languages":[],"truncated":true}`,
		"readable requires text":            `{"status":"ok","assessment":"readable","text":"","languages":[],"truncated":false}`,
		"not assessed has no content":       `{"status":"not_assessed","text":"guess"}`,
		"missing required languages":        `{"status":"ok","assessment":"readable","text":"text","truncated":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ValidateComponents(map[Component]json.RawMessage{OCR: json.RawMessage(payload)}, testManifest(OCR))
			if err != nil || got[OCR].Status != "failed" || got[OCR].Code != "invalid_component" {
				t.Fatalf("invalid OCR did not fail only its component: result=%+v err=%v", got[OCR], err)
			}
		})
	}
	for _, status := range []string{"failed", "not_assessed"} {
		got, err := ValidateComponents(map[Component]json.RawMessage{OCR: json.RawMessage(fmt.Sprintf(`{"status":%q}`, status))}, testManifest(OCR))
		wantCode := "not_assessed"
		if status == "failed" {
			wantCode = "executor_failed"
		}
		if err != nil || got[OCR].Status != "failed" || got[OCR].Code != wantCode {
			t.Fatalf("explicit %s status was not represented safely: result=%+v err=%v", status, got[OCR], err)
		}
	}
}

func TestValidateComponentsRejectsUnknownDuplicateAndForgedData(t *testing.T) {
	manifest := testManifest(Tags, Caption, Landmarks)
	for name, payload := range map[string]string{
		"duplicate tag id":                 fmt.Sprintf(`{"status":"ok","assertions":[{"node_id":%q},{"node_id":%q}]}`, testUUID(8), testUUID(8)),
		"unknown tag id":                   fmt.Sprintf(`{"status":"ok","assertions":[{"node_id":%q}]}`, testUUID(999)),
		"invalid confidence":               fmt.Sprintf(`{"status":"ok","assertions":[{"node_id":%q,"confidence":1.1}]}`, testUUID(8)),
		"forged source":                    `{"status":"ok","text":"caption","source":"user"}`,
		"forged coordinates":               `{"status":"ok","candidates":[{"name":"Paris","context":"direct","latitude":48.8,"longitude":2.3}]}`,
		"duplicate JSON key":               fmt.Sprintf(`{"status":"ok","assertions":[{"node_id":%q,"confidence":0.1,"confidence":0.9}]}`, testUUID(8)),
		"missing required assertion array": `{"status":"ok"}`,
		"caption missing text":             `{"status":"ok"}`,
		"landmark missing context":         `{"status":"ok","candidates":[{"name":"Paris"}]}`,
		"duplicate normalized landmark":    `{"status":"ok","candidates":[{"name":"École","context":"direct"},{"name":"E\u0301COLE","context":"depiction"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			component := Tags
			if strings.Contains(name, "coordinates") || strings.Contains(name, "landmark") {
				component = Landmarks
			} else if name == "forged source" || name == "caption missing text" {
				component = Caption
			}
			got, err := ValidateComponents(map[Component]json.RawMessage{component: json.RawMessage(payload)}, testManifest(component))
			if err != nil || got[component].Status != "failed" || got[component].Code != "invalid_component" {
				t.Fatalf("invalid payload was not contained to its component: result=%+v err=%v", got[component], err)
			}
		})
	}
	if _, err := ValidateComponents(map[Component]json.RawMessage{"private": json.RawMessage(`{}`)}, manifest); err != ErrInvalidInput {
		t.Fatalf("unknown component should reject the whole envelope: %v", err)
	}
	if _, err := ValidateComponents(map[Component]json.RawMessage{OCR: json.RawMessage(`{}`)}, testManifest(Caption)); err != ErrInvalidInput {
		t.Fatalf("disabled component should reject the whole envelope: %v", err)
	}
	oversized := json.RawMessage(bytes.Repeat([]byte{'x'}, int(MaxRequestBytes)))
	if _, err := ValidateComponents(map[Component]json.RawMessage{Caption: oversized}, testManifest(Caption)); err != ErrInvalidInput {
		t.Fatalf("oversized transport should reject the whole envelope: %v", err)
	}
}

func TestApplyReviewMasksBranchesPreservesHumanAuthorityAndCopies(t *testing.T) {
	manifest := testManifest(Tags, Caption, OCR, Landmarks)
	tagData, _ := json.Marshal(TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: testUUID(2)}, {NodeID: testUUID(8)}, {NodeID: testUUID(5)}}})
	landmarkData, _ := json.Marshal(LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "E\u0301iffel Tower", Context: "direct", Confidence: floatPointer(0.9)}, {Name: "Colosseum", Context: "depiction"}}})
	ocrData, _ := json.Marshal(OCRPayload{Status: "ok", Assessment: "readable", Text: "old text", Languages: []string{"ja"}, Truncated: false})
	original := map[Component]ComponentResult{
		Tags:      {Status: "ok", Source: "model", Data: tagData},
		Caption:   {Status: "failed", Source: "model", Code: "executor_failed"},
		OCR:       {Status: "ok", Source: "model", Data: ocrData},
		Landmarks: {Status: "ok", Source: "model", Data: landmarkData},
	}
	caption := "Human caption"
	text := "人間が確認した文字"
	landmarkNames := []string{"Fuji"}
	input, err := ValidateReview(ReviewInput{
		AssetID: testUUID(910), RevisionID: testUUID(911), RequestKey: "review-1",
		BlockedNodeIDs: []string{testUUID(7)}, BlockedLandmarkNames: []string{"ÉIFFEL TOWER"},
		CaptionOverride: &caption, TextOverride: &text, LandmarkOverride: &landmarkNames,
	})
	if err != nil {
		t.Fatalf("review fixture invalid: %v", err)
	}
	users := []UserTag{{NodeID: testUUID(2), Label: "human media choice", Facet: "media"}}
	first := ApplyReview(manifest, original, Review{Generation: 1, Input: input}, users)
	assertReviewedComponents(t, first, text, []string{"ja"})
	if !bytes.Equal(original[Tags].Data, tagData) || !bytes.Equal(original[Landmarks].Data, landmarkData) || original[Caption].Status != "failed" {
		t.Fatal("ApplyReview mutated its model result input")
	}
	var filteredTags TagPayload
	if err := DecodeStrict(first[Tags].Data, &filteredTags); err != nil || len(filteredTags.Assertions) != 1 || filteredTags.Assertions[0].NodeID != testUUID(5) || first[Tags].Source != "model" {
		t.Fatalf("human branch/media authority was not applied narrowly: %+v result=%+v err=%v", filteredTags, first[Tags], err)
	}
	var humanLandmarks LandmarkPayload
	if err := DecodeStrict(first[Landmarks].Data, &humanLandmarks); err != nil || len(humanLandmarks.Candidates) != 1 || humanLandmarks.Candidates[0].Name != "Fuji" ||
		humanLandmarks.Candidates[0].Context != "uncertain" || humanLandmarks.Candidates[0].Confidence != nil || first[Landmarks].Source != "user" {
		t.Fatalf("human name inherited model-authored context or confidence: %+v result=%+v err=%v", humanLandmarks, first[Landmarks], err)
	}

	rerunCaption, _ := json.Marshal(CaptionPayload{Status: "ok", Text: "fresh model caption"})
	rerunOCR, _ := json.Marshal(OCRPayload{Status: "ok", Assessment: "readable", Text: "fresh model text", Languages: []string{"de"}, Truncated: false})
	rerun := map[Component]ComponentResult{
		Tags: original[Tags], Caption: {Status: "ok", Source: "model", Data: rerunCaption},
		OCR: {Status: "ok", Source: "model", Data: rerunOCR}, Landmarks: original[Landmarks],
	}
	second := ApplyReview(manifest, rerun, Review{Generation: 2, Input: input}, users)
	assertReviewedComponents(t, second, text, []string{"de"})
	if second[Tags].Source != "model" {
		t.Fatalf("review generation incorrectly confirmed unrelated model tags: %+v", second[Tags])
	}

	empty := ""
	noLandmarks := []string{}
	emptyReview := Review{Input: ReviewInput{CaptionOverride: &empty, TextOverride: &empty, LandmarkOverride: &noLandmarks}}
	suppressed := ApplyReview(manifest, rerun, emptyReview, nil)
	for _, component := range []Component{Caption, OCR} {
		if suppressed[component].Status != "suppressed" || suppressed[component].Source != "user" || len(suppressed[component].Data) != 0 {
			t.Fatalf("empty %s override did not suppress the AI value: %+v", component, suppressed[component])
		}
	}
	if suppressed[Landmarks].Source != "user" || suppressed[Landmarks].Status != "ok" {
		t.Fatalf("empty landmark override did not record an explicit empty result: %+v", suppressed[Landmarks])
	}
	var none LandmarkPayload
	if err := DecodeStrict(suppressed[Landmarks].Data, &none); err != nil || len(none.Candidates) != 0 {
		t.Fatalf("empty landmark override retained candidates: %+v err=%v", none, err)
	}
}

func TestBuildSearchTextUsesOnlyEffectiveContent(t *testing.T) {
	manifest := testManifest(Tags, Caption, OCR, Landmarks)
	manifest.Instructions = "private prompt that must not be indexed"
	tagData, _ := json.Marshal(TagPayload{Status: "ok", Assertions: []TagAssertion{{NodeID: testUUID(8)}}, Proposals: []Proposal{{Label: "hidden proposal", Evidence: "/private/original.jpg"}}})
	captionData, _ := json.Marshal(CaptionPayload{Status: "ok", Text: "A wide\nmountain"})
	ocrData, _ := json.Marshal(OCRPayload{Status: "ok", Assessment: "readable", Text: "こんにちは\n世界", Languages: []string{"ja"}, Truncated: false})
	landmarkData, _ := json.Marshal(LandmarkPayload{Status: "ok", Candidates: []Landmark{{Name: "東京タワー", Context: "direct"}}})
	text := BuildSearchText(manifest, map[Component]ComponentResult{
		Tags:      {Status: "ok", Source: "model", Data: tagData},
		Caption:   {Status: "ok", Source: "model", Data: captionData},
		OCR:       {Status: "ok", Source: "model", Data: ocrData},
		Landmarks: {Status: "ok", Source: "model", Data: landmarkData},
	}, []UserTag{{Label: "human label"}})
	want := "bird human label A wide mountain こんにちは 世界 東京タワー"
	if text != want {
		t.Fatalf("search text mismatch:\n got: %q\nwant: %q", text, want)
	}
	for _, private := range []string{"private prompt", "hidden proposal", "/private/original.jpg"} {
		if strings.Contains(text, private) {
			t.Fatalf("non-content material leaked into search text: %q", private)
		}
	}
}

func assertReviewedComponents(t *testing.T, results map[Component]ComponentResult, wantText string, wantLanguages []string) {
	t.Helper()
	if results[Caption].Status != "ok" || results[Caption].Source != "user" {
		t.Fatalf("caption override did not win after model failure/rerun: %+v", results[Caption])
	}
	var caption CaptionPayload
	if err := DecodeStrict(results[Caption].Data, &caption); err != nil || caption.Text != "Human caption" {
		t.Fatalf("caption override content mismatch: %+v err=%v", caption, err)
	}
	if results[OCR].Status != "ok" || results[OCR].Source != "user" {
		t.Fatalf("OCR override did not become human content: %+v", results[OCR])
	}
	var ocr OCRPayload
	if err := DecodeStrict(results[OCR].Data, &ocr); err != nil || ocr.Assessment != "readable" || ocr.Text != wantText || ocr.Truncated || !equalStrings(ocr.Languages, wantLanguages) {
		t.Fatalf("human OCR override or optional languages changed: %+v err=%v", ocr, err)
	}
}

func equalComponents(left, right []Component) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func testUUID(value int) string {
	return fmt.Sprintf("%08x-1111-4111-8111-%012x", value, value)
}

func testManifest(components ...Component) Manifest {
	return Manifest{Components: append([]Component(nil), components...), Nodes: []Node{
		{ID: testUUID(1), Key: "media", Label: "media", Facet: "media"},
		{ID: testUUID(2), Key: "media.photograph", Label: "photograph", Facet: "media", Ancestors: []string{testUUID(1)}},
		{ID: testUUID(3), Key: "media.artwork", Label: "artwork", Facet: "media", Ancestors: []string{testUUID(1)}},
		{ID: testUUID(4), Key: "subject", Label: "subject", Facet: "subject"},
		{ID: testUUID(5), Key: "subject.person", Label: "person", Facet: "subject", Ancestors: []string{testUUID(4)}},
		{ID: testUUID(6), Key: "subject.person.child", Label: "child", Facet: "subject", Ancestors: []string{testUUID(4), testUUID(5)}},
		{ID: testUUID(7), Key: "subject.animal", Label: "animal", Facet: "subject", Ancestors: []string{testUUID(4)}},
		{ID: testUUID(8), Key: "subject.animal.bird", Label: "bird", Facet: "subject", Ancestors: []string{testUUID(4), testUUID(7)}},
		{ID: testUUID(9), Key: "scene.indoor", Label: "indoor", Facet: "scene"},
		{ID: testUUID(10), Key: "scene.outdoor", Label: "outdoor", Facet: "scene"},
		{ID: testUUID(11), Key: "scene.daytime", Label: "daytime", Facet: "scene"},
		{ID: testUUID(12), Key: "scene.night", Label: "night", Facet: "scene"},
	}}
}

func floatPointer(value float64) *float64 { return &value }

type failingJSON struct{}

func (failingJSON) MarshalJSON() ([]byte, error) {
	return nil, errors.New("private marker must not escape")
}
