//go:build integration

package albums_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// stateOf returns everything about an album, or nothing if there is none.
func stateOf(t *testing.T, pool *pgxpool.Pool, id string) (text string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `
		SELECT COALESCE((SELECT to_jsonb(album)::text || (
			SELECT COALESCE(string_agg(asset_id::text, ' ' ORDER BY position, asset_id), '') FROM carlina.album_photos WHERE album_id = album.album_id)
		FROM carlina.albums AS album WHERE album_id = $1::uuid), '')`, id).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

// latest returns the last change of any program, or nothing.
func latest(t *testing.T, pool *pgxpool.Pool, userID string) (what string, entry changelog.Entry) {
	t.Helper()
	log := changelist.New(pool)
	page, err := log.Page(t.Context(), changelog.Actor{UserID: userID}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Changes) == 0 {
		return "", changelog.Entry{}
	}
	var change struct{ What, Name string }
	if err := json.Unmarshal(page.Changes[0].Change, &change); err != nil {
		t.Fatal(err)
	}
	if entry, err = log.Find(t.Context(), changelog.Actor{UserID: userID}, page.Changes[0].ID); err != nil && !errors.Is(err, changelog.ErrChangedSince) {
		t.Fatal(err)
	}
	return change.What + " " + change.Name, entry
}

func TestAPersonTakesBackWhatAProgramHasDoneWithAlbums(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := albums.NewRepository(pool)
	owner := person(t, pool, gallery.UserID)
	program := albums.Actor{UserID: gallery.UserID, ProgramID: gallery.ConnectProgram(t, gallery.UserID, "Claude").SessionID}
	var photos []testsupport.Photo
	for index := range 5 {
		photos = append(photos, date(t, pool, gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(index, ".jpg")}), fmt.Sprintf("2024-07-0%d", 5-index)))
	}
	id := create(t, pool, gallery.UserID, albums.New{Name: "Holiday", Library: gallery.LibraryID, Private: true}, photos...)
	trees := create(t, pool, gallery.UserID, smart("Trees", gallery.LibraryID, `{"taken":"2024"}`))
	inOrder := create(t, pool, gallery.UserID, albums.New{Name: "In order", Library: gallery.LibraryID}, photos[4], photos[3], photos[2])
	text := func(text string) *string { return &text }
	no := false

	for _, test := range []struct {
		album, want string
		change      func(id string) error
	}{
		{id, "changed Sea", func(id string) error {
			return repository.Change(t.Context(), program, id, albums.Change{Name: text("Sea"), Description: text("At the sea")})
		}},
		{id, "changed Holiday", func(id string) error {
			return repository.Change(t.Context(), program, id, albums.Change{Private: &no})
		}},
		{id, "changed Holiday", func(id string) error {
			return repository.Change(t.Context(), program, id, albums.Change{Order: text("hand"), Cover: &photos[2].AssetID})
		}},
		// Nobody sees a difference in this one.
		{inOrder, "changed In order", func(id string) error {
			return repository.Change(t.Context(), program, id, albums.Change{Order: text("hand")})
		}},
		{id, "changed Holiday", func(id string) error {
			return repository.Move(t.Context(), program, id, []string{photos[4].AssetID, photos[1].AssetID}, photos[0].AssetID)
		}},
		{id, "deleted Holiday", func(id string) error { return repository.Delete(t.Context(), program, id) }},
		{trees, "changed Bushes", func(id string) error {
			return repository.Change(t.Context(), program, id, albums.Change{Name: text("Bushes")})
		}},
		{trees, "deleted Trees", func(id string) error { return repository.Delete(t.Context(), program, id) }},
	} {
		before := stateOf(t, pool, test.album)
		if err := test.change(test.album); err != nil {
			t.Fatalf("%s: %v", test.want, err)
		}
		if stateOf(t, pool, test.album) == before {
			t.Errorf("%s: nothing has changed", test.want)
		}
		what, entry := latest(t, pool, gallery.UserID)
		if what != test.want {
			t.Errorf("the log says %q, want %q", what, test.want)
		}
		if err := repository.TakeBack(t.Context(), owner, entry); err != nil {
			t.Errorf("%s: %v", test.want, err)
		}
		if after := stateOf(t, pool, test.album); after != before {
			t.Errorf("%s: the album is\n%s\nand was\n%s", test.want, after, before)
		}
		if err := repository.TakeBack(t.Context(), owner, entry); !errors.Is(err, changelog.ErrChangedSince) || stateOf(t, pool, test.album) != before {
			t.Errorf("%s twice: %v", test.want, err)
		}
	}

	created, err := repository.Create(t.Context(), program, albums.New{Name: "New"})
	if err != nil {
		t.Fatal(err)
	}
	what, entry := latest(t, pool, gallery.UserID)
	if err := repository.TakeBack(t.Context(), owner, entry); err != nil || what != "created New" || stateOf(t, pool, created) != "" {
		t.Errorf("%s: %v", what, err)
	}

	entries := func() (number int) {
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.change_log`).Scan(&number); err != nil {
			t.Fatal(err)
		}
		return number
	}
	before := entries()
	if err := errors.Join(
		repository.Change(t.Context(), program, id, albums.Change{Name: text("Holiday")}),
		repository.Change(t.Context(), owner, id, albums.Change{Name: text("Ours")}),
	); err != nil || entries() != before {
		t.Errorf("without a change, or by a person: %v, %d entries more", err, entries()-before)
	}
}

func TestWhatAPersonHasDoneWithAnAlbumSinceStays(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := albums.NewRepository(pool)
	owner := person(t, pool, gallery.UserID)
	program := albums.Actor{UserID: gallery.UserID, ProgramID: gallery.ConnectProgram(t, gallery.UserID, "Claude").SessionID}
	photos := []testsupport.Photo{gallery.AddPhoto(t, testsupport.Original{Name: "a.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "b.jpg"}), gallery.AddPhoto(t, testsupport.Original{Name: "c.jpg"})}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	back := func(what string, want error) {
		t.Helper()
		_, entry := latest(t, pool, gallery.UserID)
		if err := repository.TakeBack(t.Context(), owner, entry); !errors.Is(err, want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	text := func(text string) *string { return &text }

	id := create(t, pool, gallery.UserID, albums.New{Name: "Holiday", Library: gallery.LibraryID}, photos...)
	check(repository.Change(t.Context(), program, id, albums.Change{Name: text("Sea"), Description: text("At the sea")}))
	check(repository.Change(t.Context(), owner, id, albums.Change{Name: text("Our sea")}))
	back("another name", nil)
	if album := albumOf(t, pool, gallery.UserID, id); album.Name != "Our sea" || album.Description != "" {
		t.Errorf("the album is %q, %q", album.Name, album.Description)
	}

	// Two requests to take it back, and between them the person likes the name after all.
	check(repository.Change(t.Context(), program, id, albums.Change{Name: text("Beach")}))
	_, entry := latest(t, pool, gallery.UserID)
	check(repository.TakeBack(t.Context(), owner, entry))
	check(repository.Change(t.Context(), owner, id, albums.Change{Name: text("Beach")}))
	if err := repository.TakeBack(t.Context(), owner, entry); !errors.Is(err, changelog.ErrChangedSince) || albumOf(t, pool, gallery.UserID, id).Name != "Beach" {
		t.Errorf("a second request: %v", err)
	}

	check(repository.Move(t.Context(), program, id, []string{photos[2].AssetID}, photos[0].AssetID))
	check(repository.Move(t.Context(), owner, id, []string{photos[1].AssetID}, photos[2].AssetID))
	before := stateOf(t, pool, id)
	back("another order", changelog.ErrChangedSince)
	if stateOf(t, pool, id) != before {
		t.Error("the order of the person is gone")
	}

	check(repository.Change(t.Context(), program, id, albums.Change{Cover: &photos[0].AssetID}))
	check(repository.Delete(t.Context(), owner, id))
	back("no album any more", changelog.ErrChangedSince)

	id, err := repository.Create(t.Context(), program, albums.New{Name: "New", Library: gallery.LibraryID})
	check(err)
	testsupport.Exec(t, pool, `INSERT INTO carlina.album_photos (album_id, asset_id, position) VALUES ($1::uuid, $2::uuid, 1)`, id, photos[0].AssetID)
	back("a new album with photos", changelog.ErrChangedSince)
	if album := albumOf(t, pool, gallery.UserID, id); album.Photos != 1 {
		t.Errorf("the album has %d photos", album.Photos)
	}

	// The cover and a photo have gone since then, and the person may not change albums
	// of the library any more.
	check(repository.Change(t.Context(), owner, id, albums.Change{Cover: &photos[0].AssetID}))
	check(repository.Delete(t.Context(), program, id))
	testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, gallery.AddMember(t, "another", "owner"))
	testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, gallery.UserID)
	back("as a viewer", albums.ErrNotAllowed)
	if stateOf(t, pool, id) != "" {
		t.Error("a viewer has brought an album back")
	}
}

// Somebody can sign out, or disconnect a program, while an album is about to change.
func TestNobodyChangesAnAlbumAfterTheirSession(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := albums.NewRepository(pool)
	program := albums.Actor{UserID: gallery.UserID, ProgramID: gallery.ConnectProgram(t, gallery.UserID, "Claude").SessionID}
	photo := gallery.AddPhoto(t, testsupport.Original{})
	id := create(t, pool, gallery.UserID, albums.New{Name: "Holiday", Library: gallery.LibraryID}, photo)
	name := "Sea"
	if err := repository.Change(t.Context(), program, id, albums.Change{Name: &name}); err != nil {
		t.Fatal(err)
	}
	_, entry := latest(t, pool, gallery.UserID)
	before := stateOf(t, pool, id)
	try := func(who string, actor albums.Actor, want error) {
		t.Helper()
		other := "Other"
		_, created := repository.Create(t.Context(), actor, albums.New{Name: "New", Library: gallery.LibraryID})
		for what, err := range map[string]error{
			"create": created, "change": repository.Change(t.Context(), actor, id, albums.Change{Name: &other}),
			"move": repository.Move(t.Context(), actor, id, []string{photo.AssetID}, ""), "delete": repository.Delete(t.Context(), actor, id),
			"take back": repository.TakeBack(t.Context(), actor, entry),
		} {
			if !errors.Is(err, want) {
				t.Errorf("%s, %s: %v", who, what, err)
			}
		}
	}
	owner, ben := person(t, pool, gallery.UserID), gallery.AddMember(t, "ben", "owner")
	try("the program of somebody else", albums.Actor{UserID: ben, ProgramID: program.ProgramID}, changelog.ErrEnded)
	try("a browser as a program", albums.Actor{UserID: gallery.UserID, ProgramID: owner.SessionID}, changelog.ErrEnded)
	try("the session of somebody else", albums.Actor{UserID: ben, SessionID: owner.SessionID}, access.ErrSignedOut)
	try("nobody's session", albums.Actor{UserID: gallery.UserID}, access.ErrSignedOut)
	testsupport.Exec(t, pool, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'logout' WHERE session_id = $1::uuid`, owner.SessionID)
	try("somebody who has signed out", owner, access.ErrSignedOut)
	testsupport.Exec(t, pool, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'disconnected' WHERE session_id = $1::uuid`, program.ProgramID)
	try("a program that is disconnected", program, changelog.ErrEnded)
	if stateOf(t, pool, id) != before || len(albumsNamed(t, pool, gallery.UserID, "New")) != 0 {
		t.Error("something has changed")
	}
}

func albumsNamed(t *testing.T, pool *pgxpool.Pool, userID, name string) (found []photolist.Album) {
	t.Helper()
	all, err := photolist.New(pool).Albums(t.Context(), userID)
	if err != nil {
		t.Fatal(err)
	}
	for _, album := range all {
		if strings.EqualFold(album.Name, name) {
			found = append(found, album)
		}
	}
	return found
}

func TestWhoHasSeveralLibrariesNamesOne(t *testing.T) {
	pool, gallery := openGallery(t)
	other := testsupport.NewGallery(t, pool, "others")
	testsupport.Exec(t, pool, `INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by) VALUES ($1::uuid, $2::uuid, 'contributor', $2::uuid)`, other.LibraryID, gallery.UserID)
	_, err := albums.NewRepository(pool).Create(t.Context(), person(t, pool, gallery.UserID), albums.New{Name: "New"})
	if !isInput(err) || !strings.Contains(err.Error(), gallery.LibraryID) || !strings.Contains(err.Error(), other.LibraryID) {
		t.Errorf("without a library: %v", err)
	}
}
