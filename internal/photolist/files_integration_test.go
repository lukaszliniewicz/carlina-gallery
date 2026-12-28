//go:build integration

package photolist_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestFilesThatAreThereAlready(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := photolist.New(pool)
	hash := func(letter string) string { return strings.Repeat(letter, 64) }
	own := gallery.AddPhoto(t, testsupport.Original{SHA256: hash("a")}).AssetID
	inFolder := gallery.AddFolderPhoto(t, testsupport.Original{SHA256: hash("b")}).AssetID
	trashed := gallery.AddPhoto(t, testsupport.Original{SHA256: hash("c")}).AssetID
	gallery.SetTrashed(t, trashed, true)
	replaced := gallery.AddPhoto(t, testsupport.Original{SHA256: hash("d")}).AssetID
	gallery.ReplaceOriginal(t, replaced, testsupport.Original{SHA256: hash("e")})
	other := testsupport.NewGallery(t, pool, "other")
	foreign := other.AddPhoto(t, testsupport.Original{SHA256: hash("f")}).AssetID
	viewer := gallery.AddMember(t, "viewer", "viewer")

	all := []string{hash("a"), hash("b"), hash("c"), hash("d"), hash("e"), hash("f"), hash("0"), hash("a")}
	check := func(name, userID, libraryID string, want ...string) {
		t.Helper()
		found, err := repository.Files(t.Context(), userID, libraryID, all)
		var got []string
		for hash, id := range found {
			got = append(got, hash[:1]+" "+id)
		}
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %q, %v, want %q", name, got, err, want)
		}
	}
	check("the owner", gallery.UserID, gallery.LibraryID, "a "+own, "b "+inFolder, "e "+replaced)
	check("a viewer", viewer, gallery.LibraryID, "a "+own, "b "+inFolder, "e "+replaced)
	check("somebody else", other.UserID, gallery.LibraryID)
	check("the owner of the other library", other.UserID, other.LibraryID, "f "+foreign)
	if found, err := repository.Files(t.Context(), gallery.UserID, gallery.LibraryID, []string{hash("d")}); err != nil || len(found) != 0 {
		t.Errorf("a file that the photo had before: %v, %v", found, err)
	}
	gallery.WithdrawFolder(t)
	check("without the folder", gallery.UserID, gallery.LibraryID, "a "+own, "e "+replaced)

	for want, ask := range map[string]struct {
		library string
		hashes  []string
	}{
		"no valid ID": {"x", all}, "has 64 digits": {gallery.LibraryID, []string{hash("A")}}, "more than 100 files": {gallery.LibraryID, slices.Repeat(all, 13)},
	} {
		if _, err := repository.Files(t.Context(), gallery.UserID, ask.library, ask.hashes); err == nil || !strings.Contains(fmt.Sprint(err), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
}
