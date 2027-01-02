//go:build integration

package albums_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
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

// person is somebody in a browser.
func person(t *testing.T, pool *pgxpool.Pool, userID string) albums.Actor {
	t.Helper()
	return albums.Actor{UserID: userID, SessionID: testsupport.SignedIn(t, pool, userID)}
}

func create(t *testing.T, pool *pgxpool.Pool, userID string, album albums.New, photos ...testsupport.Photo) string {
	t.Helper()
	id, err := albums.NewRepository(pool).Create(t.Context(), person(t, pool, userID), album)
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

	// An order by hand begins with the one on the page, and is still there after a
	// while by date.
	byHand, byDate := "hand", "date"
	sorted := func(order string) {
		t.Helper()
		if err := repository.Change(t.Context(), person(t, pool, gallery.UserID), id, albums.Change{Order: &order}); err != nil {
			t.Fatal(err)
		}
	}
	testsupport.Exec(t, pool, `UPDATE carlina.album_photos SET position = 5 - position WHERE album_id = $1::uuid`, id)
	sorted(byHand)
	if got := names(inOrder()); got != "a b c d" {
		t.Errorf("an order by hand begins with %s", got)
	}
	if err := repository.Move(t.Context(), person(t, pool, gallery.UserID), id, []string{photos[3].AssetID}, photos[0].AssetID); err != nil {
		t.Fatal(err)
	}
	sorted(byDate)
	sorted(byHand)
	if got := names(inOrder()); got != "d a b c" {
		t.Errorf("an order by hand after one by date: %s", got)
	}
	sorted(byDate)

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
		if err := repository.Move(t.Context(), person(t, pool, gallery.UserID), id, ids, before); err != nil {
			t.Fatal(err)
		}
		if got := names(inOrder()); got != move.want {
			t.Errorf("after %+v: %s", move, got)
		}
	}

	name, description, order := "Lakes", "A week\nin July", "hand"
	if err := errors.Join(
		repository.Change(t.Context(), person(t, pool, gallery.UserID), id, albums.Change{Name: &name, Description: &description, Order: &order}),
		repository.Change(t.Context(), person(t, pool, gallery.UserID), id, albums.Change{Cover: &photos[1].AssetID}),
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
	if err := repository.Delete(t.Context(), person(t, pool, gallery.UserID), id); err != nil {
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
		if test.userID == disabled {
			want = access.ErrSignedOut
		}
		for what, err := range map[string]error{
			"change": repository.Change(t.Context(), person(t, pool, test.userID), test.album, albums.Change{Name: &name}),
			"move":   repository.Move(t.Context(), person(t, pool, test.userID), test.album, []string{photo.AssetID}, ""),
			"cover":  repository.Change(t.Context(), person(t, pool, test.userID), test.album, albums.Change{Cover: &photo.AssetID}),
		} {
			if !errors.Is(err, want) {
				t.Errorf("%s, %s: %v, want %v", test.who, what, err, want)
			}
		}
		if test.may != change {
			if err := repository.Delete(t.Context(), person(t, pool, test.userID), test.album); !errors.Is(err, want) {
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
		"a disabled person":         {disabled, albums.New{Name: "New", Library: gallery.LibraryID, Private: true}, access.ErrSignedOut},
		"without any library":       {former, albums.New{Name: "New", Private: true}, photolist.ErrNotFound},
		"in the only library":       {viewer, albums.New{Name: "New", Private: true}, nil},
	} {
		if _, err := repository.Create(t.Context(), person(t, pool, test.userID), test.album); !errors.Is(err, test.want) {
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
		return repository.Change(t.Context(), person(t, pool, userID), id, albums.Change{Private: &private})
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
	if err := repository.Change(t.Context(), person(t, pool, gallery.UserID), both, albums.Change{Cover: &hidden.AssetID}); err != nil {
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
		"cover":    repository.Change(t.Context(), person(t, pool, gallery.UserID), secret, albums.Change{Cover: &hidden.AssetID}),
		"in front": repository.Move(t.Context(), person(t, pool, gallery.UserID), both, []string{kept.AssetID}, hidden.AssetID),
	} {
		if _, isInput := errors.AsType[photolist.InputError](err); !isInput {
			t.Errorf("%s: %v", what, err)
		}
	}
	// Whoever still knows the ID of such a photo cannot give it another place.
	if err := repository.Move(t.Context(), person(t, pool, gallery.UserID), both, []string{hidden.AssetID}, ""); err != nil {
		t.Fatal(err)
	}
	var first string
	if err := pool.QueryRow(t.Context(), `
		SELECT asset_id::text FROM carlina.album_photos WHERE album_id = $1::uuid ORDER BY position LIMIT 1`, both).Scan(&first); err != nil || first != hidden.AssetID {
		t.Errorf("a photo that cannot be seen has another place, %v", err)
	}
}

func TestAlbumsRefuseWhatMakesNoSense(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := albums.NewRepository(pool)
	photo, outside := gallery.AddPhoto(t, testsupport.Original{}), gallery.AddPhoto(t, testsupport.Original{})
	id := create(t, pool, gallery.UserID, albums.New{Name: "Holiday", Library: gallery.LibraryID}, photo)
	text := func(text string) *string { return &text }
	create := func(name string) error {
		_, err := repository.Create(t.Context(), person(t, pool, gallery.UserID), albums.New{Name: name, Library: gallery.LibraryID})
		return err
	}
	change := func(change albums.Change) error {
		return repository.Change(t.Context(), person(t, pool, gallery.UserID), id, change)
	}
	for what, err := range map[string]error{
		"no name":              create(" "),
		"a long name":          create(strings.Repeat("ł", 161)),
		"control characters":   create("a\x00b"),
		"an empty name":        change(albums.Change{Name: text("")}),
		"a long description":   change(albums.Change{Description: text(strings.Repeat("a", 2001))}),
		"an unknown order":     change(albums.Change{Order: text("name")}),
		"a cover from outside": change(albums.Change{Cover: &outside.AssetID}),
		"a cover without ID":   change(albums.Change{Cover: text("cover")}),
		"in front of itself":   repository.Move(t.Context(), person(t, pool, gallery.UserID), id, []string{photo.AssetID}, photo.AssetID),
		"in front of nothing":  repository.Move(t.Context(), person(t, pool, gallery.UserID), id, []string{photo.AssetID}, outside.AssetID),
	} {
		if _, isInput := errors.AsType[photolist.InputError](err); !isInput {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := errors.Join(create(strings.Repeat("ł", 160)), change(albums.Change{Description: text(strings.Repeat("ł", 2000)), Cover: text("")})); err != nil {
		t.Error(err)
	}
}

func isInput(err error) bool {
	_, isInput := errors.AsType[photolist.InputError](err)
	return isInput
}

func smart(name, library, selection string) albums.New {
	return albums.New{Name: name, Library: library, Selection: json.RawMessage(selection)}
}

func TestASmartAlbumFindsItsPhotos(t *testing.T) {
	pool, gallery := openGallery(t)
	repository, lists := albums.NewRepository(pool), photolist.New(pool)
	other := testsupport.NewGallery(t, pool, "other")
	testsupport.Exec(t, pool, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by) VALUES ($1::uuid, $2::uuid, 'contributor', $2::uuid)`, other.LibraryID, gallery.UserID)
	add := func(gallery *testsupport.Gallery, name, day string) testsupport.Photo {
		return date(t, pool, gallery.AddPhoto(t, testsupport.Original{Name: name + ".jpg"}), day)
	}
	add(gallery, "a", "2023-12-31")
	b := add(gallery, "b", "2024-07-01")
	add(gallery, "c", "2024-07-05")
	add(other, "elsewhere", "2024-07-06")
	id := create(t, pool, gallery.UserID, smart("Year", gallery.LibraryID, `{"taken":"2024"}`))
	is := func(id, cover, from, until string) {
		t.Helper()
		album := albumOf(t, pool, gallery.UserID, id)
		if !album.Smart || names(album.Cover) != cover || album.Photos != len(album.Cover) || *album.From != from || *album.Until != until || album.Order != "date" {
			t.Errorf("album = %+v", album)
		}
		if page, err := lists.Page(t.Context(), gallery.UserID, photolist.Query{Selection: chosen(t, `{"album":"`+id+`"}`), Limit: 10}); err != nil || names(page.Photos) != cover {
			t.Errorf("its page has %s, %v", names(page.Photos), err)
		}
	}
	is(id, "c b", "2024-07-01", "2024-07-05")
	add(gallery, "d", "2024-08-01")
	is(id, "d c b", "2024-07-01", "2024-08-01")
	if album := albumOf(t, pool, gallery.UserID, id); string(album.Selection) != `{"taken": "2024"}` || len(album.Fills) != 1 || album.Fills[0].Label != "2024" {
		t.Errorf("its selection is %s, called %+v", album.Selection, album.Fills)
	}
	inner := create(t, pool, gallery.UserID, smart("July", gallery.LibraryID, `{"all":[{"album":"`+id+`"},{"taken":"2024-07"}]}`))
	is(inner, "c b", "2024-07-01", "2024-07-05")
	ordinary := create(t, pool, gallery.UserID, albums.New{Name: "Ordinary", Library: gallery.LibraryID}, b)
	var order []string
	all, err := lists.Albums(t.Context(), gallery.UserID)
	for _, album := range all {
		order = append(order, album.Name)
	}
	if err != nil || strings.Join(order, " ") != "Year July Ordinary" {
		t.Errorf("the albums are %v, %v", order, err)
	}

	hand, day := "hand", "date"
	for what, err := range map[string]error{
		"an order by hand": repository.Change(t.Context(), person(t, pool, gallery.UserID), id, albums.Change{Order: &hand}),
		"a cover":          repository.Change(t.Context(), person(t, pool, gallery.UserID), id, albums.Change{Cover: &b.AssetID}),
		"another place":    repository.Move(t.Context(), person(t, pool, gallery.UserID), id, []string{b.AssetID}, ""),
		"a page by hand": func() error {
			_, err := lists.Page(t.Context(), gallery.UserID, photolist.Query{Selection: chosen(t, `{"album":"`+id+`"}`), Sort: "album", Limit: 10})
			return err
		}(),
	} {
		if !isInput(err) {
			t.Errorf("%s: %v", what, err)
		}
	}
	name, private := "The year", true
	if err := repository.Change(t.Context(), person(t, pool, gallery.UserID), inner, albums.Change{Name: &name, Order: &day, Private: &private}); err != nil {
		t.Error(err)
	}

	// Its condition is about an album that is gone.
	rest := create(t, pool, gallery.UserID, smart("Rest", gallery.LibraryID, `{"album":"`+ordinary+`"}`))
	if err := repository.Delete(t.Context(), person(t, pool, gallery.UserID), ordinary); err != nil {
		t.Fatal(err)
	}
	page, err := lists.Page(t.Context(), gallery.UserID, photolist.Query{Selection: chosen(t, `{"album":"`+rest+`"}`), Limit: 10})
	if err != nil || len(page.Photos) != 0 || len(page.Missing) != 1 || page.Missing[0]["album"] != ordinary {
		t.Errorf("%d photos, missing %v, %v", len(page.Photos), page.Missing, err)
	}
	if album := albumOf(t, pool, gallery.UserID, rest); album.Photos != 0 || !album.Smart {
		t.Errorf("album = %+v", album)
	}
}

func chosen(t *testing.T, text string) photolist.Selection {
	t.Helper()
	selection, err := photolist.ParseSelection(text)
	if err != nil {
		t.Fatal(err)
	}
	return selection
}

func TestWhatASmartAlbumCannotBeMadeOf(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := albums.NewRepository(pool)
	viewer := gallery.AddMember(t, "vera", "viewer")
	photo := gallery.AddPhoto(t, testsupport.Original{})
	private := create(t, pool, gallery.UserID, albums.New{Name: "Private", Library: gallery.LibraryID, Private: true}, photo)
	theirs := create(t, pool, viewer, albums.New{Name: "Theirs", Library: gallery.LibraryID, Private: true}, photo)
	shared := false
	for selection, privately := range map[string]bool{
		`{"favourite":"mine"}`:                   true,
		`{"not":{"any":[{"favourite":"mine"}]}}`: true,
		`{"rating":{"min":3}}`:                   true,
		`{"not":{"has":"album"}}`:                true,
		`{"album":"` + private + `"}`:            true,
		`{"album":"` + theirs + `"}`:             false,
		`{"album":"` + gallery.LibraryID + `"}`:  false,
		`{"tag":"` + gallery.LibraryID + `"}`:    false,
		`{"trashed":true}`:                       false,
		`{"all":[{"trashed":false}]}`:            false,
		`{"colour":"red"}`:                       false,
		`null`:                                   false,
		`"2024"`:                                 false,
	} {
		album := smart("Album", gallery.LibraryID, selection)
		if _, err := repository.Create(t.Context(), person(t, pool, gallery.UserID), album); !isInput(err) {
			t.Errorf("%s for the library: %v", selection, err)
		}
		album.Private = true
		id, err := repository.Create(t.Context(), person(t, pool, gallery.UserID), album)
		if privately != (err == nil) || !privately && !isInput(err) {
			t.Errorf("%s for oneself: %v", selection, err)
		}
		if privately {
			if err := repository.Change(t.Context(), person(t, pool, gallery.UserID), id, albums.Change{Private: &shared}); !isInput(err) {
				t.Errorf("%s is shared: %v", selection, err)
			}
		}
	}

	// Others would lose the photos of an album that they see.
	sea := create(t, pool, gallery.UserID, albums.New{Name: "Sea", Library: gallery.LibraryID}, photo)
	own := smart("Mine", gallery.LibraryID, `{"album":"`+sea+`"}`)
	own.Private = true
	create(t, pool, gallery.UserID, own)
	hide := func(private bool) error {
		return repository.Change(t.Context(), person(t, pool, gallery.UserID), sea, albums.Change{Private: &private})
	}
	if err := errors.Join(hide(true), hide(false)); err != nil {
		t.Errorf("an album that only a private one is made from: %v", err)
	}
	create(t, pool, gallery.UserID, smart("Photos with that name", gallery.LibraryID, `{"name":"`+sea+`"}`))
	if err := errors.Join(hide(true), hide(false)); err != nil {
		t.Errorf("an album whose number is a word that another one looks for: %v", err)
	}
	made := create(t, pool, gallery.UserID, smart("Not the sea", gallery.LibraryID, `{"all":[{"type":"jpg"},{"not":{"album":"`+strings.ToUpper(sea)+`"}}]}`))
	if err := hide(true); !errors.Is(err, albums.ErrNeeded) || albumOf(t, pool, gallery.UserID, sea).Private {
		t.Errorf("an album that one for the library is made from: %v", err)
	}
	if err := errors.Join(repository.Delete(t.Context(), person(t, pool, gallery.UserID), made), hide(true)); err != nil {
		t.Errorf("after that one is gone: %v", err)
	}

	// Albums of albums that would never come to an end.
	id := create(t, pool, gallery.UserID, smart("All", gallery.LibraryID, `{"all":[]}`))
	twice := func(id string) string { return `{"any":[{"album":"` + id + `"},{"album":"` + id + `"}]}` }
	for level := 1; ; level++ {
		next, err := repository.Create(t.Context(), person(t, pool, gallery.UserID), smart("More", gallery.LibraryID, twice(id)))
		if err != nil {
			if !isInput(err) || level != 5 {
				t.Errorf("level %d: %v", level, err)
			}
			break
		}
		id = next
	}
	if album := albumOf(t, pool, gallery.UserID, id); album.Photos != 1 {
		t.Errorf("album = %+v", album)
	}
}

// A smart album has the photos that the person who looks at it may see. Whoever
// may not change it does not get its conditions.
func TestASmartAlbumTellsNothingAboutHiddenPhotos(t *testing.T) {
	pool, gallery := openGallery(t)
	lists := photolist.New(pool)
	viewer, contributor := gallery.AddMember(t, "vera", "viewer"), gallery.AddMember(t, "carla", "contributor")
	date(t, pool, gallery.AddPhoto(t, testsupport.Original{Name: "kept.jpg"}), "2020-01-01")
	date(t, pool, gallery.AddFolderPhoto(t, testsupport.Original{Name: "hidden.jpg", SHA256: strings.Repeat("a", 64)}), "2024-07-05")
	both := create(t, pool, gallery.UserID, smart("Both", gallery.LibraryID, `{"all":[]}`))
	secret := create(t, pool, gallery.UserID, smart("Secret", gallery.LibraryID, `{"name":"hidden"}`))
	if album := albumOf(t, pool, viewer, both); album.Photos != 2 || !album.Smart || album.Selection != nil || album.Fills != nil {
		t.Errorf("before: %+v", album)
	}
	if album := albumOf(t, pool, contributor, secret); album.Photos != 1 || album.Selection == nil {
		t.Errorf("before: %+v", album)
	}
	gallery.WithdrawFolder(t)
	if album := albumOf(t, pool, viewer, both); album.Photos != 1 || *album.Until != "2020-01-01" || names(album.Cover) != "kept" {
		t.Errorf("after: %+v", album)
	}
	if all, err := lists.Albums(t.Context(), viewer); err != nil || len(all) != 1 {
		t.Errorf("a viewer gets %+v, %v", all, err)
	}
	if _, err := lists.Album(t.Context(), viewer, secret); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("an album with only hidden photos: %v", err)
	}
}
