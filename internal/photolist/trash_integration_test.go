//go:build integration

package photolist_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestTheTrashIsAListOfItsOwn(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := photolist.New(pool)
	kept, early, late := gallery.AddPhoto(t, testsupport.Original{Name: "kept.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "early.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "late.jpg"})
	var album string
	if err := pool.QueryRow(t.Context(), `
		WITH album AS (INSERT INTO carlina.albums (library_id, created_by, private, name) VALUES ($1::uuid, $2::uuid, false, 'All') RETURNING album_id),
		member AS (INSERT INTO carlina.album_photos SELECT album_id, asset_id, 1 FROM album, carlina.assets)
		SELECT album_id::text FROM album`, gallery.LibraryID, gallery.UserID).Scan(&album); err != nil {
		t.Fatal(err)
	}
	for photo, day := range map[testsupport.Photo]string{early: "2026-04-30", late: "2026-05-02"} {
		gallery.SetTrashed(t, photo.AssetID, true)
		testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
			if err == nil {
				_, err = tx.Exec(ctx, `UPDATE carlina.assets SET trashed_at = $2::timestamptz WHERE asset_id = $1::uuid`, photo.AssetID, day+" 12:00:00Z")
			}
			return err
		})
	}

	for text, want := range map[string][]string{
		``:                          {kept.AssetID},
		`{"album":"` + album + `"}`: {kept.AssetID},
		`{"not":{"name":"early"}}`:  {kept.AssetID},
		`{"trashed":false}`:         {kept.AssetID},
		`{"trashed":true}`:          {late.AssetID, early.AssetID},
		`{"all":[{"trashed":true},{"name":"early"}]}`: {early.AssetID},
	} {
		sort := ""
		if len(want) == 2 {
			sort = "trashed"
		}
		got := walk(t, pool, gallery.UserID, photolist.Query{Selection: selection(t, text), Sort: sort, Limit: 1})
		if !slices.Equal(ids(got), want) {
			t.Errorf("%s: %+v", text, got)
		}
		for _, photo := range got {
			if (photo.Trashed != nil) != (photo.ID != kept.AssetID) {
				t.Errorf("%s: in the trash since %v", photo.Name, photo.Trashed)
			}
		}
	}
	months, err := repository.Months(t.Context(), gallery.UserID, selection(t, `{"trashed":true}`), "trashed")
	if err != nil || len(months.Months) != 2 || months.Months[0].Month != "2026-05" || months.Months[1].Photos != 1 || months.Undated.Photos != 0 {
		t.Errorf("months %+v, %v", months, err)
	}
	if found, err := repository.Album(t.Context(), gallery.UserID, album); err != nil || found.Photos != 1 || len(found.Cover) != 1 {
		t.Errorf("album %+v, %v", found, err)
	}
	if _, err := repository.Page(t.Context(), gallery.UserID, photolist.Query{Sort: "trashed", Limit: 1}); err == nil {
		t.Error("photos outside the trash have its order")
	}

	// Everybody in the library sees the trash. Only some can take a photo out.
	for _, test := range []struct {
		userID string
		may    photolist.May
	}{{gallery.UserID, photolist.May{Trash: true}}, {gallery.AddMember(t, "viewer", "viewer"), photolist.May{}}} {
		details := detailsOf(t, pool, test.userID, late.AssetID)
		if details.May != test.may || details.Trashed == nil || details.Trashed.At.Format("2006-01-02T15:04:05Z07:00") != "2026-05-02T12:00:00Z" {
			t.Errorf("details %+v, trashed %+v", details.May, details.Trashed)
		}
	}
	other := testsupport.NewGallery(t, pool, "other").UserID
	if page := walk(t, pool, other, photolist.Query{Selection: selection(t, `{"trashed":true}`), Sort: "trashed", Limit: 5}); len(page) != 0 {
		t.Errorf("somebody else sees %+v", page)
	}
	if _, err := repository.Details(t.Context(), other, late.AssetID); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("somebody else gets the details: %v", err)
	}
}

// Whoever may not see a photo any more does not find it in the trash either.
func TestTheTrashFollowsTheRuleForPhotos(t *testing.T) {
	for name, change := range map[string]string{
		"the person has left":              `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE role = 'viewer'`,
		"the person is disabled":           `UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE username = 'viewer'`,
		"the owner of the source has left": `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE role = 'owner'`,
		"the source is disconnected":       `UPDATE carlina.source_bindings SET state = 'revoked'`,
		"the folder is not chosen":         `UPDATE carlina.source_selection_decisions SET action = 'exclude'`,
		"the photo is deleted for good":    `UPDATE carlina.assets SET state = 'purged', purged_at = now()`,
	} {
		t.Run(name, func(t *testing.T) {
			pool, gallery := openGallery(t)
			photo := gallery.AddFolderPhoto(t, testsupport.Original{Name: "secret.jpg", SHA256: strings.Repeat("a", 64)})
			preview := gallery.AddPreview(t, photo, "small")
			viewer := gallery.AddMember(t, "viewer", "viewer")
			gallery.SetTrashed(t, photo.AssetID, true)
			trash := photolist.Query{Selection: selection(t, `{"trashed":true}`), Sort: "trashed", Limit: 5}
			pictures := previews.New(pool, nil)
			if _, err := pictures.Authorize(t.Context(), viewer, preview); err != nil || len(walk(t, pool, viewer, trash)) != 1 {
				t.Fatalf("the trash does not have the photo, picture: %v", err)
			}
			testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
				if err == nil {
					_, err = tx.Exec(ctx, change)
				}
				return err
			})
			if page := walk(t, pool, viewer, trash); len(page) != 0 {
				t.Errorf("the trash has %+v", page)
			}
			if _, err := photolist.New(pool).Details(t.Context(), viewer, photo.AssetID); !errors.Is(err, photolist.ErrNotFound) {
				t.Errorf("details: %v", err)
			}
			if _, err := pictures.Authorize(t.Context(), viewer, preview); !errors.Is(err, previews.ErrNotFound) {
				t.Errorf("picture: %v", err)
			}
		})
	}
}
