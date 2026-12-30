//go:build linux

package source

import (
	"context"
	"maps"
	"path"
	"slices"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// foldingDrive is the top of a drive that takes "beach" and "Beach" for the same name. It
// has contents by names. After some moves nobody can reach it any more.
type foldingDrive struct {
	changingSource
	files map[string]string
	moves int
}

func (drive *foldingDrive) named(place string) string {
	for name := range drive.files {
		if sameName(name, path.Base(place)) {
			return name
		}
	}
	return ""
}

func (drive *foldingDrive) Names(context.Context, string) ([]string, error) {
	return slices.Collect(maps.Keys(drive.files)), nil
}

func (drive *foldingDrive) At(_ context.Context, place string) (LocalEntry, error) {
	name := drive.named(place)
	if name == "" {
		return LocalEntry{}, ErrNotFound
	}
	return LocalEntry{Path: place, Name: path.Base(place), ETag: drive.files[name]}, nil
}

func (drive *foldingDrive) Move(_ context.Context, from, to, _ string) error {
	if drive.moves--; drive.moves < 0 {
		return context.DeadlineExceeded
	}
	if drive.named(to) != "" {
		return sourcemutation.ErrTaken
	}
	name := drive.named(from)
	drive.files[path.Base(to)] = drive.files[name]
	delete(drive.files, name)
	return nil
}

func TestANameThatADriveTakesForTheSame(t *testing.T) {
	t.Parallel()
	before := map[string]string{"beach.jpg": "a", "beach.xmp": "b", "Beach (2).jpg": "c"}
	after := map[string]string{"Beach.jpg": "a", "Beach.xmp": "b", "Beach (2).jpg": "c"}
	for moves := range 5 {
		drive := &foldingDrive{files: maps.Clone(before), moves: moves}
		move := &fileMove{}
		for from, to := range map[string]string{"/beach.jpg": "/Beach.jpg", "/beach.xmp": "/Beach.xmp"} {
			via, err := checkFree(t.Context(), drive, from, to)
			if want := map[string]string{"/beach.jpg": "/Beach (3).jpg", "/beach.xmp": "/Beach (2).xmp"}[from]; err != nil || via != want {
				t.Fatalf("from %s to %s it goes through %q, %v, want %q", from, to, via, err, want)
			}
			move.Parts = append(move.Parts, movedPart{From: from, To: to, Via: via, Mark: before[path.Base(from)]})
		}
		err := move.run(t.Context(), drive)
		drive.moves = 100
		if settled := move.settle(t.Context(), drive, err); settled != nil || (err == nil) != (moves == 4) {
			t.Fatalf("after %d moves: %v, %v", moves, err, settled)
		}
		if want := map[bool]map[string]string{true: after, false: before}[moves == 4]; !maps.Equal(drive.files, want) || move.arrived() != (moves == 4) {
			t.Errorf("after %d moves the drive has %v, want %v", moves, drive.files, want)
		}
	}
	if _, err := checkFree(t.Context(), &foldingDrive{files: before}, "/other.jpg", "/BEACH.jpg"); err != sourcemutation.ErrTaken { //nolint:errorlint
		t.Errorf("the name of another file: %v", err)
	}
}
