package photosurfacepreferences

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizePhotoSurfacePreferenceInputs(t *testing.T) {
	actor := Actor{
		UserID:    "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA",
		SessionID: "BBBBBBBB-BBBB-4BBB-8BBB-BBBBBBBBBBBB",
		CSRFHash:  "CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC",
	}
	normalized, err := normalizeActor(actor)
	if err != nil || normalized.UserID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" || normalized.SessionID != "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" || normalized.CSRFHash != strings.ToLower(actor.CSRFHash) {
		t.Fatalf("normalized actor=%+v err=%v", normalized, err)
	}
	for _, invalid := range []Actor{
		{}, {UserID: actor.UserID}, {UserID: "not-a-uuid", SessionID: actor.SessionID, CSRFHash: actor.CSRFHash},
		{UserID: actor.UserID, SessionID: actor.SessionID},
		{UserID: actor.UserID, SessionID: actor.SessionID, CSRFHash: "not-hex"},
	} {
		if _, err := normalizeActor(invalid); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("normalizeActor(%+v) err=%v, want ErrInvalidInput", invalid, err)
		}
	}

	valid := Input{ExpectedGeneration: 0, Layout: LayoutMosaic, ThumbnailSize: ThumbnailComfortable, ShowDetails: true}
	if _, err := normalizeInput(valid); err != nil {
		t.Fatalf("normalizeInput(valid) err=%v", err)
	}
	for _, invalid := range []Input{
		{ExpectedGeneration: -1, Layout: LayoutMosaic, ThumbnailSize: ThumbnailComfortable},
		{Layout: Layout("Mosaic"), ThumbnailSize: ThumbnailComfortable},
		{Layout: LayoutMosaic, ThumbnailSize: ThumbnailSize("large")},
	} {
		if _, err := normalizeInput(invalid); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("normalizeInput(%+v) err=%v, want ErrInvalidInput", invalid, err)
		}
	}
}

func TestPhotoSurfacePreferenceDefaultsAndSnapshot(t *testing.T) {
	defaults := Defaults()
	if defaults != (Preferences{Layout: LayoutMosaic, ThumbnailSize: ThumbnailComfortable, ShowDetails: true}) {
		t.Fatalf("defaults=%+v", defaults)
	}
	snapshot := (Input{Layout: LayoutGrid, ThumbnailSize: ThumbnailSpacious}).snapshot(3)
	if snapshot != (Preferences{Generation: 3, Layout: LayoutGrid, ThumbnailSize: ThumbnailSpacious}) {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	if !sameSnapshot(snapshot, Input{Layout: LayoutGrid, ThumbnailSize: ThumbnailSpacious}) {
		t.Fatal("sameSnapshot rejected equal snapshot")
	}
}
