package sourcemutation

import (
	"strings"
	"testing"
	"time"
)

const trashTestUUID = "123e4567-e89b-42d3-a456-426614174000"

func TestTrashCursorRoundTripAndStrictValidation(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 8, 21, 10, 11, 12, 13000000, time.UTC)
	raw, err := encodeTrashCursor(strings.Repeat("a", 64), at, trashTestUUID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeTrashCursor(raw, strings.Repeat("a", 64))
	if err != nil || got == nil || got.AssetID != trashTestUUID || got.Trashed != at.Format(time.RFC3339Nano) {
		t.Fatalf("decodeTrashCursor() = %#v, %v", got, err)
	}
	for _, input := range []string{
		"%", raw + "=", strings.Repeat("a", trashMaximumCursor+1),
	} {
		if got, err := decodeTrashCursor(input, strings.Repeat("a", 64)); err == nil || got != nil {
			t.Fatalf("decodeTrashCursor(%q) = %#v, %v; want invalid", input, got, err)
		}
	}
	if got, err := decodeTrashCursor(raw, strings.Repeat("b", 64)); err == nil || got != nil {
		t.Fatalf("scope mismatch = %#v, %v; want invalid", got, err)
	}
}

func TestNormalizeTrashOptions(t *testing.T) {
	t.Parallel()
	limit, ids, err := normalizeTrashOptions(TrashOptions{LibraryIDs: []string{trashTestUUID}, Limit: 0})
	if err != nil || limit != trashDefaultLimit || len(ids) != 1 || ids[0] != trashTestUUID {
		t.Fatalf("normalize default = %d, %#v, %v", limit, ids, err)
	}
	for _, in := range []TrashOptions{
		{Limit: -1}, {Limit: trashMaximumLimit + 1}, {LibraryIDs: []string{"not-a-uuid"}},
		{LibraryIDs: []string{trashTestUUID, trashTestUUID}},
	} {
		if _, _, err := normalizeTrashOptions(in); err == nil {
			t.Fatalf("normalizeTrashOptions(%#v) accepted invalid input", in)
		}
	}
}
