package source

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestProcessingPurposeContract(t *testing.T) {
	t.Parallel()
	for _, value := range []string{string(ProcessingEmbedding), string(ProcessingVisualAnalysis)} {
		if !ValidProcessingPurpose(value) {
			t.Errorf("purpose %q rejected", value)
		}
	}
	for _, value := range []string{"", "Embedding", "embedding ", "analysis", "general"} {
		if ValidProcessingPurpose(value) {
			t.Errorf("purpose %q accepted", value)
		}
	}
}

func TestProcessingActivationRequiresExactlyOneModeAndGeneration(t *testing.T) {
	t.Parallel()
	const policyID = "00000000-0000-4000-8000-000000000001"
	for _, input := range []ActivateProcessingSelectionInput{
		{}, {PolicyID: policyID, FollowGeneral: true}, {FollowGeneral: true, ExpectedGeneration: -1}, {PolicyID: "invalid"},
	} {
		if _, err := normalizeProcessingActivation(input); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("input %+v: %v", input, err)
		}
	}
	for _, input := range []ActivateProcessingSelectionInput{{FollowGeneral: true}, {PolicyID: policyID, ExpectedGeneration: 3}} {
		if _, err := normalizeProcessingActivation(input); err != nil {
			t.Errorf("input %+v: %v", input, err)
		}
	}
}

func TestProcessingIntersectionOrderedRulesAndCase(t *testing.T) {
	t.Parallel()
	compiled := mustCompileSelection(t, SelectionDefinition{Name: "Processing", DefaultAction: SelectionExclude, CaseMode: SelectionCaseFolded,
		Rules: []SelectionRule{
			{Action: SelectionInclude, Matcher: SelectionMatchPrefix, Pattern: "/Trips"},
			{Action: SelectionExclude, Matcher: SelectionMatchGlob, Pattern: "/**/*.raw"},
			{Action: SelectionInclude, Matcher: SelectionMatchExact, Pattern: "/Trips/keep.raw"},
		}})
	for _, test := range []struct {
		path                        string
		general, purpose, effective bool
	}{
		{"/trips/a.jpg", true, true, true}, {"/TRIPS/a.raw", true, false, false},
		{"/Trips/keep.raw", true, true, true}, {"/Trips/keep.raw", false, true, false},
		{"/Private/a.jpg", true, false, false},
	} {
		got, err := processingDecision(compiled, test.path, test.general)
		if err != nil || got.GeneralIncluded != test.general || got.PurposeIncluded != test.purpose || got.Included != test.effective {
			t.Errorf("path %q: %+v, %v", test.path, got, err)
		}
		if got.Included != (got.Action == SelectionInclude) {
			t.Errorf("action disagrees with intersection: %+v", got)
		}
	}
}

func TestProcessingStoredDefinitionFailsClosed(t *testing.T) {
	t.Parallel()
	compiled := mustCompileSelection(t, SelectionDefinition{Name: "Canonical", DefaultAction: SelectionInclude, CaseMode: SelectionCaseSensitive})
	encoded, err := json.Marshal(compiled.Definition())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compileProcessingDefinition(encoded, compiled.Digest()); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		body   []byte
		digest string
	}{
		{encoded, strings.Repeat("0", 64)}, {[]byte(`{"name":"bad"}`), compiled.Digest()},
		{[]byte(`{"name":"Canonical","default_action":"INCLUDE","case_mode":"sensitive","rules":null}`), compiled.Digest()},
		{[]byte(`{"name":"Canonical","default_action":"include","case_mode":"sensitive","rules":null,"unknown":true}`), compiled.Digest()},
		{[]byte(strings.Repeat(" ", maximumProcessingDefinitionBytes+1)), compiled.Digest()},
	} {
		if _, err := compileProcessingDefinition(test.body, test.digest); !errors.Is(err, ErrConflict) {
			t.Errorf("malformed stored fact error=%v", err)
		}
	}
}

func TestProcessingPathsUseSelectedLocalAndDAVRoots(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		authorization  selectionAuthorization
		absolute, want string
	}{
		{selectionAuthorization{Kind: "local_readonly", LocalRootPath: "/chosen"}, "/chosen/Trips/a.jpg", "/Trips/a.jpg"},
		{selectionAuthorization{Kind: "nextcloud_dav", RootPath: "/Photos"}, "/Photos/Trips/a.jpg", "/Trips/a.jpg"},
	} {
		got, err := selectionRelativePath(test.authorization, test.absolute)
		if err != nil || got != test.want {
			t.Errorf("root relative result=%q error=%v", got, err)
		}
		if _, err := selectionRelativePath(test.authorization, "/outside/a.jpg"); err == nil {
			t.Error("outside path accepted")
		}
	}
}
