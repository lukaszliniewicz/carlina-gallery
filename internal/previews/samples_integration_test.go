//go:build integration

package previews

import (
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

func TestAPhotoWithManyDetailsIsCompared(t *testing.T) {
	f := newFixture(t)
	photo := func(name string, bytes, width int) string {
		t.Helper()
		original := f.original()
		original.Name, original.Width, original.Height = name, width, width*2/3
		added := f.AddPhoto(t, original)
		f.exec(t, `UPDATE carlina.previews SET byte_length = $2 WHERE preview_id = $1::uuid`, f.AddPreview(t, added, "medium"), bytes)
		return added.AssetID
	}
	plain, detailed, small := photo("wall.jpg", 20_000, 6000), photo("forest.jpg", 200_000, 6000), photo("old.jpg", 300_000, 1200)
	trashed := photo("trashed.jpg", 400_000, 6000)
	f.SetTrashed(t, trashed, true)
	f.AddPhoto(t, f.original()) // It has no previews yet.
	friend, stranger := f.AddMember(t, "friend", "viewer"), f.AddMember(t, "stranger", "viewer")
	f.exec(t, `UPDATE carlina.library_memberships SET location_precision = 'coarse' WHERE user_id = $1::uuid`, friend)
	f.exec(t, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, stranger)

	f.exec(t, `UPDATE carlina.asset_revisions SET camera_picture = true WHERE asset_id = $1::uuid`, detailed)
	const enough = 1 << 30
	for name, test := range map[string]struct {
		userID, assetID string
		not             []string
		memory          int64
		want            string
	}{
		"the most details":      {f.UserID, "", nil, enough, detailed},
		"another one":           {f.UserID, "", []string{detailed}, enough, plain},
		"a small one, at last":  {f.UserID, "", []string{detailed, plain}, enough, small},
		"no more":               {f.UserID, "", []string{detailed, plain, small}, enough, ""},
		"this one":              {f.UserID, plain, nil, enough, plain},
		"one in the trash":      {f.UserID, trashed, nil, enough, ""},
		"little memory":         {f.UserID, "", nil, 200 << 20, small},
		"no memory at all":      {f.UserID, "", nil, 1, small},
		"this one all the same": {f.UserID, detailed, nil, 1, detailed},
		// The files may say exactly where they were taken.
		"somebody who must not know the places": {friend, "", nil, enough, ""},
		"somebody without the library":          {stranger, "", nil, enough, ""},
	} {
		found, original, err := f.previews.PhotoToCompare(t.Context(), test.userID, test.assetID, test.not, test.memory)
		if found != test.want || errors.Is(err, ErrNotFound) != (test.want == "") || err != nil && test.want != "" {
			names := map[string]string{plain: "the wall", detailed: "the forest", small: "the small one", trashed: "the one in the trash"}
			t.Errorf("%s: %q, want %q, %v", name, names[found], names[test.want], err)
		}
		if found == detailed && (original.Width != 6000 || original.Height != 4000 || original.Bytes != 128 || original.Format != imageformat.FormatJPEG || len(original.SHA256) != 64 || !original.CameraPicture) {
			t.Errorf("%s: %+v", name, original)
		}
	}
}

// Most photos are on a drive that is not connected.
func TestAPhotoIsFoundAmongManyThatAreOutOfReach(t *testing.T) {
	f := newFixture(t)
	for range 400 {
		f.AddPreview(t, f.AddFolderPhoto(t, f.original()), "medium")
	}
	f.exec(t, `UPDATE carlina.source_bindings SET unavailable_since = now(), unavailable_reason = 'away'`)
	here := f.photo(t)
	f.AddPreview(t, here, "medium")
	for range 3 {
		if found, _, err := f.previews.PhotoToCompare(t.Context(), f.UserID, "", nil, 1<<30); err != nil || found != here.AssetID {
			t.Fatalf("found %q, want %q, %v", found, here.AssetID, err)
		}
	}
}
