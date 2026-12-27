package smartalbums

import (
	"strings"
	"testing"
	"time"
)

func TestNormalizeExpressionCanonicalizesV1Predicate(t *testing.T) {
	localAfter := time.Date(2026, 8, 21, 12, 0, 0, 0, time.FixedZone("CEST", 2*60*60))
	localBefore := localAfter.Add(24 * time.Hour)
	expression, err := normalizeExpression(Expression{
		FilenameTerms:    []string{"Zoo", "café", "zoo"},
		CaptureAfter:     &localAfter,
		CaptureBefore:    &localBefore,
		ExactTagNodeIDs:  []string{"00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"},
		TagBranchNodeIDs: []string{"00000000-0000-4000-8000-000000000003"},
		Sort:             SortCaptureOldest,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(expression.FilenameTerms, ","), "café,zoo"; got != want {
		t.Fatalf("filename terms = %q, want %q", got, want)
	}
	if got, want := strings.Join(expression.ExactTagNodeIDs, ","), "00000000-0000-4000-8000-000000000001,00000000-0000-4000-8000-000000000002"; got != want {
		t.Fatalf("exact tags = %q, want %q", got, want)
	}
	if expression.CaptureAfter == nil || !expression.CaptureAfter.Equal(localAfter.UTC()) || expression.CaptureBefore == nil || !expression.CaptureBefore.Equal(localBefore.UTC()) {
		t.Fatalf("capture range was not canonical UTC: %+v", expression)
	}
}

func TestNormalizeExpressionRejectsUnsafeOrUnboundedShapes(t *testing.T) {
	validTag := "00000000-0000-4000-8000-000000000001"
	cases := []struct {
		name string
		in   Expression
	}{
		{name: "saved all photos", in: Expression{}},
		{name: "invalid sort", in: Expression{Sort: "random", FilenameTerms: []string{"photo"}}},
		{name: "too many terms", in: Expression{FilenameTerms: []string{"one", "two", "tre", "four", "five"}}},
		{name: "v1 phrase term", in: Expression{FilenameTerms: []string{"family photos"}, Sort: SortCaptureOldest}},
		{name: "too many tags", in: Expression{ExactTagNodeIDs: []string{validTag, "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000005", "00000000-0000-4000-8000-000000000006", "00000000-0000-4000-8000-000000000007", "00000000-0000-4000-8000-000000000008", "00000000-0000-4000-8000-000000000009"}, Sort: SortCaptureOldest}},
		{name: "sub-millisecond capture bound", in: Expression{CaptureAfter: timePointer(time.Date(2026, 8, 21, 0, 0, 0, 123456000, time.UTC)), Sort: SortCaptureOldest}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := normalizeExpression(test.in); err != ErrInvalidInput {
				t.Fatalf("normalizeExpression(%+v) error = %v, want ErrInvalidInput", test.in, err)
			}
		})
	}

	after := time.Date(2026, 8, 21, 0, 0, 0, 0, time.UTC)
	before := after
	if _, err := normalizeExpression(Expression{CaptureAfter: &after, CaptureBefore: &before, Sort: SortCaptureOldest}); err != ErrInvalidInput {
		t.Fatalf("equal capture bounds error = %v, want ErrInvalidInput", err)
	}
	canonical, err := normalizeExpression(Expression{ExactTagNodeIDs: []string{validTag}, TagBranchNodeIDs: []string{validTag}, Sort: SortCaptureOldest})
	if err != nil || len(canonical.ExactTagNodeIDs) != 1 || len(canonical.TagBranchNodeIDs) != 0 {
		t.Fatalf("overlapping tag predicates = %+v, %v; want exact-only canonical form", canonical, err)
	}
}

func timePointer(value time.Time) *time.Time { return &value }

func TestNormalizeInputCommandShapesAndDigestCanonicality(t *testing.T) {
	const libraryID = "00000000-0000-4000-8000-000000000001"
	const albumID = "00000000-0000-4000-8000-000000000002"
	const revisionID = "00000000-0000-4000-8000-000000000003"
	create, err := normalizeInput(Input{
		LibraryID: libraryID,
		Name:      "  My smart album  ",
		Operation: Create,
		Expression: Expression{
			FilenameTerms: []string{"Zoo", "zoo", "café"},
		},
		IdempotencyKey: " create-1 ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if create.Name != "My smart album" || create.IdempotencyKey != "create-1" || create.Expression.Sort != SortCaptureNewest {
		t.Fatalf("normalized create = %+v", create)
	}
	if digestInput(create) != digestInput(Input{
		LibraryID: libraryID,
		Name:      "My smart album",
		Operation: Create,
		Expression: Expression{
			FilenameTerms: []string{"café", "zoo"},
			Sort:          SortCaptureNewest,
		},
		IdempotencyKey: "create-1",
	}) {
		t.Fatal("equivalent canonical commands produced different digests")
	}

	if _, err := normalizeInput(Input{LibraryID: libraryID, Operation: Create, Name: "all", Expression: Expression{}, IdempotencyKey: "create-all"}); err != ErrInvalidInput {
		t.Fatalf("default-all create error = %v, want ErrInvalidInput", err)
	}
	if _, err := normalizeInput(Input{SmartAlbumID: albumID, ExpectedGeneration: 2, Operation: Rename, Name: "New", Expression: Expression{Sort: SortCaptureOldest}, IdempotencyKey: "rename"}); err != ErrInvalidInput {
		t.Fatalf("rename with expression error = %v, want ErrInvalidInput", err)
	}
	if _, err := normalizeInput(Input{SmartAlbumID: albumID, ExpectedGeneration: 2, Operation: RestoreExpression, RestoreRevisionID: revisionID, IdempotencyKey: "restore"}); err != nil {
		t.Fatalf("valid restore shape error = %v", err)
	}
	if _, err := normalizeInput(Input{SmartAlbumID: albumID, ExpectedGeneration: 2, Operation: UpdateExpression, Expression: Expression{FilenameTerms: []string{"photo"}}, IdempotencyKey: "update"}); err != nil {
		t.Fatalf("valid update shape error = %v", err)
	}
}

func TestSmartAlbumCursorStrictness(t *testing.T) {
	state := cursorState{
		Version:    cursorVersion,
		LibraryID:  "00000000-0000-4000-8000-000000000001",
		Generation: 4,
		Archived:   false,
		Name:       "A smart album",
		ID:         "00000000-0000-4000-8000-000000000002",
	}
	encoded := encodeCursor(state)
	decoded, err := decodeCursor(encoded)
	if err != nil || decoded != state {
		t.Fatalf("round-trip cursor = %+v, %v; want %+v", decoded, err, state)
	}
	for _, invalid := range []cursorState{
		{Version: "smart-album-v0", LibraryID: state.LibraryID, Generation: state.Generation, Name: state.Name, ID: state.ID},
		{Version: cursorVersion, LibraryID: state.LibraryID, Generation: -1, Name: state.Name, ID: state.ID},
		{Version: cursorVersion, LibraryID: state.LibraryID, Generation: state.Generation, Name: "", ID: state.ID},
		{Version: cursorVersion, LibraryID: state.LibraryID, Generation: state.Generation, Name: state.Name, ID: "not-an-id"},
	} {
		if _, err := decodeCursor(encodeCursor(invalid)); err != ErrCursor {
			t.Fatalf("decodeCursor(%+v) error = %v, want ErrCursor", invalid, err)
		}
	}
	if _, err := decodeCursor(encoded + "x"); err != ErrCursor {
		t.Fatalf("trailing cursor data error = %v, want ErrCursor", err)
	}
}
