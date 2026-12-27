package albums

import (
	"strings"
	"testing"
)

func TestNormalizeCommandShapesAndStableDigest(t *testing.T) {
	library := "10000000-0000-4000-8000-000000000036"
	album := "10000000-0000-4000-8000-000000000037"
	asset := "10000000-0000-4000-8000-000000000038"
	revision := "10000000-0000-4000-8000-000000000039"
	created, err := normalInput(Input{LibraryID: library, Operation: Create, Name: " Summer ", IdempotencyKey: "create"})
	if err != nil || created.Name != "Summer" || created.ExpectedGeneration != 0 {
		t.Fatalf("create normalization = %#v, %v", created, err)
	}
	if _, err := normalInput(Input{LibraryID: library, Operation: Create, AlbumID: album, Name: "Summer", IdempotencyKey: "create"}); err == nil {
		t.Fatal("create with caller-provided album id was accepted")
	}
	added, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 4, Operation: Add, IdempotencyKey: "add"})
	if err != nil {
		t.Fatal(err)
	}
	changed := added
	changed.ExpectedGeneration++
	if digestInput(added) == digestInput(changed) {
		t.Fatal("command digest did not bind generation")
	}
	if _, err := normalInput(Input{LibraryID: library, AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 4, Operation: Add, IdempotencyKey: "scoped-add"}); err == nil {
		t.Fatal("album-ID command accepted a caller-declared library scope")
	}
	covered, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 4, Operation: SetCover, IdempotencyKey: "cover"})
	if err != nil || covered.Operation != SetCover {
		t.Fatalf("set-cover normalization = %#v, %v", covered, err)
	}
	cleared, err := normalInput(Input{AlbumID: album, ExpectedGeneration: 5, Operation: ClearCover, IdempotencyKey: "clear-cover"})
	if err != nil || cleared.Operation != ClearCover {
		t.Fatalf("clear-cover normalization = %#v, %v", cleared, err)
	}
	if _, err := normalInput(Input{AlbumID: album, AssetID: asset, ExpectedGeneration: 5, Operation: ClearCover, IdempotencyKey: "bad-clear-cover"}); err == nil {
		t.Fatal("clear-cover with asset input was accepted")
	}
	captioned, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 6, ExpectedCaptionGeneration: 0, Operation: SetCaption, Caption: "  Cafe\u0301  ", IdempotencyKey: "caption"})
	if err != nil || captioned.Caption != "Café" || captioned.ExpectedCaptionGeneration != 0 {
		t.Fatalf("set-caption normalization = %#v, %v", captioned, err)
	}
	if digestInput(captioned) == digestInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 6, ExpectedCaptionGeneration: 1, Operation: SetCaption, Caption: "Café", IdempotencyKey: "caption"}) {
		t.Fatal("caption command digest did not bind caption generation")
	}
	if _, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 6, ExpectedCaptionGeneration: 0, Operation: SetCaption, Caption: "line\nfeed", IdempotencyKey: "bad-caption"}); err == nil {
		t.Fatal("control-character caption was accepted")
	}
	clearedCaption, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 7, ExpectedCaptionGeneration: 1, Operation: ClearCaption, IdempotencyKey: "clear-caption"})
	if err != nil || clearedCaption.Operation != ClearCaption {
		t.Fatalf("clear-caption normalization = %#v, %v", clearedCaption, err)
	}
	if _, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 7, ExpectedCaptionGeneration: 0, Operation: ClearCaption, IdempotencyKey: "bad-clear-caption"}); err == nil {
		t.Fatal("clear-caption without a possible head was accepted")
	}
	restoredCaption, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, RestoreCaptionRevisionID: revision, ExpectedGeneration: 8, ExpectedCaptionGeneration: 2, Operation: RestoreCaption, IdempotencyKey: "restore-caption"})
	if err != nil || restoredCaption.Operation != RestoreCaption {
		t.Fatalf("restore-caption normalization = %#v, %v", restoredCaption, err)
	}
	if _, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 8, ExpectedCaptionGeneration: 2, Operation: RestoreCaption, IdempotencyKey: "bad-restore-caption"}); err == nil {
		t.Fatal("restore-caption without target was accepted")
	}
	moved, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 9, Operation: MoveMember, BeforeOrdinal: 4, IdempotencyKey: "move-member"})
	if err != nil || moved.BeforeOrdinal != 4 {
		t.Fatalf("move-member normalization = %#v, %v", moved, err)
	}
	changedMove := moved
	changedMove.BeforeOrdinal = 5
	if digestInput(moved) == digestInput(changedMove) {
		t.Fatal("move command digest did not bind destination ordinal")
	}
	if _, err := normalInput(Input{AlbumID: album, AssetID: asset, RevisionID: revision, ExpectedGeneration: 9, Operation: MoveMember, BeforeOrdinal: -1, IdempotencyKey: "bad-move-member"}); err == nil {
		t.Fatal("negative move destination ordinal was accepted")
	}
}

func TestOrderRankCursorBound(t *testing.T) {
	if !validRank("-123.456") || validRank("-") || validRank("1e4") {
		t.Fatal("rank validation did not enforce canonical bounded decimal syntax")
	}
	tooWide := "1" + strings.Repeat("0", 64)
	if validRank(tooWide) {
		t.Fatal("rank with over-bound integer precision was accepted")
	}
	integer := strings.Repeat("9", 64)
	fraction := strings.Repeat("8", 64)
	for _, rank := range []string{integer + "." + fraction, "-" + integer + "." + fraction} {
		if !validRank(rank) {
			t.Fatalf("boundary rank %q was rejected", rank)
		}
		cursor := encodeItemCursor(itemCursor{Version: itemCursorVersion, AlbumID: "10000000-0000-4000-8000-000000000037", Generation: 9, Rank: rank, Ordinal: 4})
		decoded, err := decodeItemCursor(cursor)
		if err != nil || decoded.Rank != rank || decoded.Ordinal != 4 {
			t.Fatalf("boundary rank cursor round trip = %#v, %v", decoded, err)
		}
	}
	if validRank("-"+strings.Repeat("9", 65)) || validRank("1."+strings.Repeat("0", 65)) {
		t.Fatal("rank with over-bound signed precision was accepted")
	}
}

func TestAlbumCursorBindsLibraryProjectionGeneration(t *testing.T) {
	cursor := encodeCursor(albumCursor{Version: cursorVersion, LibraryID: "10000000-0000-4000-8000-000000000036", Generation: 9, Name: "Summer", ID: "10000000-0000-4000-8000-000000000037"})
	decoded, err := decodeCursor(cursor)
	if err != nil || decoded.Generation != 9 || decoded.Name != "Summer" {
		t.Fatalf("cursor round trip = %#v, %v", decoded, err)
	}
}
