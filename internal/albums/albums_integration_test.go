//go:build integration

package albums_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func openGallery(t *testing.T) (*pgxpool.Pool, *testsupport.Gallery) {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, testsupport.NewGallery(t, pool, "albums")
}

func create(t *testing.T, pool *pgxpool.Pool, userID string, album albums.New, photos ...testsupport.Photo) string {
	t.Helper()
	id, err := albums.NewRepository(pool).Create(t.Context(), userID, album)
	if err != nil {
		t.Fatal(err)
	}
	for index, photo := range photos {
		testsupport.Exec(t, pool, `INSERT INTO carlina.album_photos (album_id, asset_id, position) VALUES ($1::uuid, $2::uuid, $3)`, id, photo.AssetID, index+1)
	}
	return id
}

func albumOf(t *testing.T, pool *pgxpool.Pool, userID, id string) photolist.Album {
	t.Helper()
	album, err := photolist.New(pool).Album(t.Context(), userID, id)
	if err != nil {
		t.Fatal(err)
	}
	return album
}

// date says when the camera took a photo.
func date(t *testing.T, pool *pgxpool.Pool, photo testsupport.Photo, day string) testsupport.Photo {
	t.Helper()
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = $2::text::timestamp WHERE asset_id = $1::uuid`, photo.AssetID, day)
	testsupport.Relist(t, pool, photo.AssetID)
	return photo
}

func names(photos []photolist.Photo) string {
	names := make([]string, len(photos))
	for index, photo := range photos {
		names[index] = strings.TrimSuffix(photo.Name, ".jpg")
	}
	return strings.Join(names, " ")
}

func TestAnAlbumHasItsOwnOrderAndCover(t *testing.T) {
	pool, gallery := openGallery(t)
	repository, lists := albums.NewRepository(pool), photolist.New(pool)
	var photos []testsupport.Photo
	for index, name := range []string{"a", "b", "c", "d", "e"} {
		photos = append(photos, date(t, pool, gallery.AddPhoto(t, testsupport.Original{Name: name + ".jpg"}), fmt.Sprintf("2024-07-0%d", index+1)))
	}
	id := create(t, pool, gallery.UserID, albums.New{Name: "  Holiday ", Library: gallery.LibraryID}, photos[:4]...)
	inOrder := func() []photolist.Photo {
		t.Helper()
		selection, err := photolist.ParseSelection(`{"album":"` + id + `"}`)
		if err != nil {
			t.Fatal(err)
		}
		var photos []photolist.Photo
		query := photolist.Query{Selection: selection, Sort: "album", Limit: 2}
		for {
			page, err := lists.Page(t.Context(), gallery.UserID, query)
			if err != nil {
				t.Fatal(err)
			}
			photos = append(photos, page.Photos...)
			if page.Next == nil {
				return photos
			}
			query.After = *page.Next
		}
	}
	album := albumOf(t, pool, gallery.UserID, id)
	if album.Name != "Holiday" || album.Photos != 4 || album.From == nil || *album.From != "2024-07-01" || *album.Until != "2024-07-04" ||
		album.Order != "date" || album.Private || !album.May.Change || !album.May.Hide || names(album.Cover) != "d c b" {
		t.Errorf("album = %+v", album)
	}

	for _, move := range []struct {
		photos []int
		before int
		want   string
	}{
		{[]int{3, 1}, 0, "d b a c"},
		{[]int{3}, -1, "b a c d"},
		{[]int{4, 0, 0}, 1, "a b c d"}, // the first is not in the album
	} {
		var ids []string
		for _, index := range move.photos {
			ids = append(ids, photos[index].AssetID)
		}
		before := ""
		if move.before >= 0 {
			before = photos[move.before].AssetID
		}
		if err := repository.Move(t.Context(), gallery.UserID, id, ids, before); err != nil {
			t.Fatal(err)
		}
		if got := names(inOrder()); got != move.want {
			t.Errorf("after %+v: %s", move, got)
		}
	}

	name, description, order := "Lakes", "A week\nin July", "hand"
	if err := errors.Join(
		repository.Change(t.Context(), gallery.UserID, id, albums.Change{Name: &name, Description: &description, Order: &order}),
		repository.Change(t.Context(), gallery.UserID, id, albums.Change{Cover: &photos[1].AssetID}),
	); err != nil {
		t.Fatal(err)
	}
	album = albumOf(t, pool, gallery.UserID, id)
	if album.Name != name || album.Description != description || album.Order != order || names(album.Cover) != "b d c" {
		t.Errorf("album = %+v", album)
	}

	testsupport.Exec(t, pool, `DELETE FROM carlina.album_photos WHERE asset_id = $1::uuid`, photos[1].AssetID)
	if album = albumOf(t, pool, gallery.UserID, id); names(album.Cover) != "d c a" {
		t.Errorf("without its cover: %s", names(album.Cover))
	}
	if err := repository.Delete(t.Context(), gallery.UserID, id); err != nil {
		t.Fatal(err)
	}
	if _, err := lists.Album(t.Context(), gallery.UserID, id); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("a deleted album: %v", err)
	}
	if page, err := lists.Page(t.Context(), gallery.UserID, photolist.Query{Limit: 10}); err != nil || len(page.Photos) != 5 {
		t.Errorf("%d photos are left, %v", len(page.Photos), err)
	}
}

func TestWhoSeesAndChangesAnAlbum(t *testing.T) {
	pool, gallery := openGallery(t)
	repository, lists := albums.NewRepository(pool), photolist.New(pool)
	photo := gallery.AddPhoto(t, testsupport.Original{})
	contributor, viewer := gallery.AddMember(t, "carla", "contributor"), gallery.AddMember(t, "vera", "viewer")
	former, disabled := gallery.AddMember(t, "former", "contributor"), gallery.AddMember(t, "disabled", "contributor")
	shared := create(t, pool, contributor, albums.New{Name: "Shared", Library: gallery.LibraryID}, photo)
	private := create(t, pool, viewer, albums.New{Name: "Mine", Library: gallery.LibraryID, Private: true}, photo)
	theirs := create(t, pool, former, albums.New{Name: "Theirs", Library: gallery.LibraryID, Private: true}, photo)
	disabledAlbum := create(t, pool, disabled, albums.New{Name: "Disabled", Library: gallery.LibraryID, Private: true}, photo)
	testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, former)
	testsupport.Exec(t, pool, `UPDATE carlina.users SET state = 'disabled', disabled_at = now() WHERE user_id = $1::uuid`, disabled)

	name := "Another name"
	const nothing, look, change = 0, 1, 2
	for _, test := range []struct {
		who, userID, album string
		may                int
	}{
		{"the owner of the library", gallery.UserID, shared, change},
		{"a contributor", contributor, shared, change},
		{"a viewer", viewer, shared, look},
		{"a former member", former, shared, nothing},
		{"a disabled person", disabled, shared, nothing},
		{"a viewer with an own album", viewer, private, change},
		{"the owner of the library, private", gallery.UserID, private, nothing},
		{"a contributor, private", contributor, private, nothing},
		{"a former member with an own album", former, theirs, nothing},
		{"a disabled person with an own album", disabled, disabledAlbum, nothing},
	} {
		all, err := lists.Albums(t.Context(), test.userID)
		if err != nil {
			t.Fatal(err)
		}
		listed := slices.ContainsFunc(all, func(album photolist.Album) bool { return album.ID == test.album })
		album, err := lists.Album(t.Context(), test.userID, test.album)
		if listed != (test.may > nothing) || (err == nil) != listed || !listed && !errors.Is(err, photolist.ErrNotFound) || album.May.Change != (test.may == change) {
			t.Errorf("%s: listed %t, %+v, %v", test.who, listed, album, err)
		}
		selection, err := photolist.ParseSelection(`{"album":"` + test.album + `"}`)
		if err != nil {
			t.Fatal(err)
		}
		page, err := lists.Page(t.Context(), test.userID, photolist.Query{Selection: selection, Sort: "album", Limit: 10})
		if err != nil || (len(page.Photos) == 1) != listed || (len(page.Missing) == 0) != listed {
			t.Errorf("%s: %d photos, missing %v, %v", test.who, len(page.Photos), page.Missing, err)
		}
		if details, err := lists.Details(t.Context(), test.userID, photo.AssetID); err == nil &&
			slices.ContainsFunc(details.Albums, func(album photolist.AlbumName) bool { return album.ID == test.album }) != listed {
			t.Errorf("%s: albums of the photo are %v", test.who, details.Albums)
		}
		want := []error{photolist.ErrNotFound, albums.ErrNotAllowed, nil}[test.may]
		for what, err := range map[string]error{
			"change": repository.Change(t.Context(), test.userID, test.album, albums.Change{Name: &name}),
			"move":   repository.Move(t.Context(), test.userID, test.album, []string{photo.AssetID}, ""),
			"cover":  repository.Change(t.Context(), test.userID, test.album, albums.Change{Cover: &photo.AssetID}),
		} {
			if !errors.Is(err, want) {
				t.Errorf("%s, %s: %v, want %v", test.who, what, err, want)
			}
		}
		if test.may != change {
			if err := repository.Delete(t.Context(), test.userID, test.album); !errors.Is(err, want) {
				t.Errorf("%s, delete: %v, want %v", test.who, err, want)
			}
		}
	}
	for who, test := range map[string]struct {
		userID string
		album  albums.New
		want   error
	}{
		"a viewer, for the library": {viewer, albums.New{Name: "New", Library: gallery.LibraryID}, albums.ErrNotAllowed},
		"a former member":           {former, albums.New{Name: "New", Library: gallery.LibraryID, Private: true}, photolist.ErrNotFound},
		"a disabled person":         {disabled, albums.New{Name: "New", Library: gallery.LibraryID, Private: true}, photolist.ErrNotFound},
		"no library":                {viewer, albums.New{Name: "New", Private: true}, photolist.ErrNotFound},
	} {
		if _, err := repository.Create(t.Context(), test.userID, test.album); !errors.Is(err, test.want) {
			t.Errorf("%s: %v", who, err)
		}
	}
}

func TestOnlyItsCreatorSharesAnAlbumAndTakesItBack(t *testing.T) {
	pool, gallery := openGallery(t)
	repository, lists := albums.NewRepository(pool), photolist.New(pool)
	photo := gallery.AddPhoto(t, testsupport.Original{})
	carla, colin, vera := gallery.AddMember(t, "carla", "contributor"), gallery.AddMember(t, "colin", "contributor"), gallery.AddMember(t, "vera", "viewer")
	id := create(t, pool, carla, albums.New{Name: "Holiday", Library: gallery.LibraryID, Private: true}, photo)
	own := create(t, pool, vera, albums.New{Name: "Mine", Library: gallery.LibraryID, Private: true}, photo)
	hide := func(userID, id string, private bool) error {
		return repository.Change(t.Context(), userID, id, albums.Change{Private: &private})
	}
	seenBy := func(userID, id string) bool {
		_, err := lists.Album(t.Context(), userID, id)
		if err != nil && !errors.Is(err, photolist.ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	if err := hide(colin, id, false); !errors.Is(err, photolist.ErrNotFound) || seenBy(colin, id) {
		t.Errorf("somebody else shares a private album: %v", err)
	}
	if err := hide(carla, id, false); err != nil || !seenBy(colin, id) || !seenBy(vera, id) {
		t.Errorf("sharing: %v", err)
	}
	for who, userID := range map[string]string{"a contributor": colin, "the owner of the library": gallery.UserID} {
		if album := albumOf(t, pool, userID, id); !album.May.Change || album.May.Hide {
			t.Errorf("%s may %+v", who, album.May)
		}
		if err := hide(userID, id, true); !errors.Is(err, albums.ErrNotAllowed) {
			t.Errorf("%s hides an album: %v", who, err)
		}
	}
	if !albumOf(t, pool, carla, id).May.Hide {
		t.Error("its creator may not take the album back")
	}
	if err := hide(carla, id, true); err != nil || seenBy(gallery.UserID, id) || !seenBy(carla, id) {
		t.Errorf("taking it back: %v", err)
	}
	// Who may not make an album for the library may not share one with it either.
	if err := hide(vera, own, false); !errors.Is(err, albums.ErrNotAllowed) || albumOf(t, pool, vera, own).May != (photolist.MayWithAlbum{Change: true}) {
		t.Errorf("a viewer shares an album: %v", err)
	}
	if err := hide(carla, id, false); err != nil {
		t.Fatal(err)
	}
	testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, carla)
	if !seenBy(colin, id) || seenBy(carla, id) {
		t.Error("a shared album does not stay with the library when its creator leaves")
	}
}

// The name, the number, the dates and the cover say something about photos.
func TestAnAlbumTellsNothingAboutHiddenPhotos(t *testing.T) {
	pool, gallery := openGallery(t)
	repository, lists := albums.NewRepository(pool), photolist.New(pool)
	kept := date(t, pool, gallery.AddPhoto(t, testsupport.Original{Name: "kept.jpg"}), "2020-01-01")
	hidden := date(t, pool, gallery.AddFolderPhoto(t, testsupport.Original{Name: "hidden.jpg", SHA256: strings.Repeat("a", 64)}), "2024-07-05")
	viewer := gallery.AddMember(t, "vera", "viewer")
	both := create(t, pool, gallery.UserID, albums.New{Name: "Both", Library: gallery.LibraryID}, hidden, kept)
	secret := create(t, pool, gallery.UserID, albums.New{Name: "Secret", Library: gallery.LibraryID}, hidden)
	if err := repository.Change(t.Context(), gallery.UserID, both, albums.Change{Cover: &hidden.AssetID}); err != nil {
		t.Fatal(err)
	}
	if album := albumOf(t, pool, viewer, both); album.Photos != 2 || *album.Until != "2024-07-05" || album.Cover[0].ID != hidden.AssetID {
		t.Fatalf("before: %+v", album)
	}
	gallery.WithdrawFolder(t)
	if album := albumOf(t, pool, viewer, both); album.Photos != 1 || *album.From != "2020-01-01" || *album.Until != "2020-01-01" || names(album.Cover) != "kept" {
		t.Errorf("after: %+v", album)
	}
	if all, err := lists.Albums(t.Context(), viewer); err != nil || len(all) != 1 {
		t.Errorf("a viewer gets %+v, %v", all, err)
	}
	if _, err := lists.Album(t.Context(), viewer, secret); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("an album with only hidden photos: %v", err)
	}
	for what, err := range map[string]error{
		"cover":    repository.Change(t.Context(), gallery.UserID, secret, albums.Change{Cover: &hidden.AssetID}),
		"in front": repository.Move(t.Context(), gallery.UserID, both, []string{kept.AssetID}, hidden.AssetID),
	} {
		if _, isInput := errors.AsType[photolist.InputError](err); !isInput {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestAlbumsRefuseWhatMakesNoSense(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := albums.NewRepository(pool)
	photo, outside := gallery.AddPhoto(t, testsupport.Original{}), gallery.AddPhoto(t, testsupport.Original{})
	id := create(t, pool, gallery.UserID, albums.New{Name: "Holiday", Library: gallery.LibraryID}, photo)
	text := func(text string) *string { return &text }
	create := func(name string) error {
		_, err := repository.Create(t.Context(), gallery.UserID, albums.New{Name: name, Library: gallery.LibraryID})
		return err
	}
	change := func(change albums.Change) error { return repository.Change(t.Context(), gallery.UserID, id, change) }
	for what, err := range map[string]error{
		"no name":              create(" "),
		"a long name":          create(strings.Repeat("ł", 161)),
		"control characters":   create("a\x00b"),
		"an empty name":        change(albums.Change{Name: text("")}),
		"a long description":   change(albums.Change{Description: text(strings.Repeat("a", 2001))}),
		"an unknown order":     change(albums.Change{Order: text("name")}),
		"a cover from outside": change(albums.Change{Cover: &outside.AssetID}),
		"a cover without ID":   change(albums.Change{Cover: text("cover")}),
		"in front of itself":   repository.Move(t.Context(), gallery.UserID, id, []string{photo.AssetID}, photo.AssetID),
		"in front of nothing":  repository.Move(t.Context(), gallery.UserID, id, []string{photo.AssetID}, outside.AssetID),
	} {
		if _, isInput := errors.AsType[photolist.InputError](err); !isInput {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := errors.Join(create(strings.Repeat("ł", 160)), change(albums.Change{Description: text(strings.Repeat("ł", 2000)), Cover: text("")})); err != nil {
		t.Error(err)
	}
}
