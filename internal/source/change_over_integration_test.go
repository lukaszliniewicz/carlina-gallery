//go:build integration && linux

package source_test

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

// readyForChangeOver removes the gallery's own local source of the folder, so
// the Nextcloud folder can be changed over into it.
func readyForChangeOver(t *testing.T, g *gallery) {
	t.Helper()
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
}

func putLocal(t *testing.T, g *gallery, name, content string, age int, fraction time.Duration) {
	t.Helper()
	place := filepath.Join(g.folder, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(place), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(place, []byte(jpegHeader+content), 0o600); err != nil {
		t.Fatal(err)
	}
	modified := photoTime.Add(time.Duration(age)*time.Minute + fraction)
	if err := os.Chtimes(place, modified, modified); err != nil {
		t.Fatal(err)
	}
}

func changeOverCall(t *testing.T, g *gallery) (source.ChangeOverLook, source.Binding, error) {
	t.Helper()
	return g.sources.ChangeOver(t.Context(), g.session, g.nextcloud,
		source.ChangeOverInput{RootID: "photos", Path: "/"}, "change-over")
}

func mustChangeOver(t *testing.T, g *gallery) source.Binding {
	t.Helper()
	look, binding, err := changeOverCall(t, g)
	if err != nil {
		t.Fatalf("change over: %v (look %+v)", err, look)
	}
	return binding
}

func assetByFile(t *testing.T, g *gallery) map[string]string {
	t.Helper()
	rows, err := g.pool.Query(t.Context(), `
		SELECT file.name, asset.asset_id::text
		FROM carlina.source_assets AS attached
		JOIN carlina.source_objects AS file USING (source_object_id)
		JOIN carlina.assets AS asset ON asset.asset_id = attached.asset_id
		WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND file.mutation_state = 'active'
		ORDER BY file.name`, g.nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	var name, asset string
	if _, err := pgx.ForEachRow(rows, []any{&name, &asset}, func() error {
		found[name] = asset
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return found
}

func TestChangeOverKeepsPhotosAndTheirDetails(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:folder/b.jpg", "b", 1)
	putLocal(t, g, "a.jpg", "a", 0, 123456789*time.Nanosecond)
	putLocal(t, g, "folder/b.jpg", "b", 1, 234567891*time.Nanosecond)
	g.work(t)

	before := assetByFile(t, g)
	if len(before) != 2 {
		t.Fatalf("photos before = %v", before)
	}
	importsBefore := number(t, g, `SELECT count(*) FROM carlina.source_materializations`)
	originalsBefore := number(t, g, `SELECT count(*) FROM carlina.asset_revisions`)
	albumID, err := albums.NewRepository(g.pool).Create(t.Context(), albums.Actor{UserID: g.session.User.ID, SessionID: g.session.ID},
		albums.New{Name: "Trip", Library: g.library})
	if err != nil {
		t.Fatal(err)
	}
	tagRepository, err := tags.NewRepository(g.pool)
	if err != nil {
		t.Fatal(err)
	}
	changes := photochanges.New(g.pool, photolist.New(g.pool), nil, tagRepository, slog.New(slog.NewTextHandler(io.Discard, nil)))
	actor := photochanges.Actor{UserID: g.session.User.ID, SessionID: g.session.ID, CSRFHash: g.session.CSRFHash, RequestID: "test"}
	for _, want := range []struct{ what, photo string }{
		{`{"favourite":true}`, before["a.jpg"]},
		{`{"add_tags":["Holiday"]}`, before["a.jpg"]},
		{`{"add_to_album":"` + albumID + `"}`, before["a.jpg"]},
		{`{"caption":"By the sea"}`, before["a.jpg"]},
	} {
		parsed, err := photochanges.Parse([]byte(want.what))
		if err != nil {
			t.Fatal(err)
		}
		result, err := changes.Apply(t.Context(), actor, photolist.Which{Photos: []string{want.photo}}, parsed, func(photochanges.Progress) {})
		if err != nil || result.Changed != 1 {
			t.Fatalf("%s: changed=%d err=%v", want.what, result.Changed, err)
		}
	}
	if _, err := previewsOf(g).TopUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.read(t)
	if previewsBefore := number(t, g, `SELECT count(*) FROM carlina.previews`); previewsBefore == 0 {
		t.Fatal("the test has no previews before the change-over")
	}

	look, binding, err := setDiskCopy(t, g, g.session, "photos", "/", true)
	if err != nil {
		t.Fatal(err)
	}
	if look != (source.ChangeOverLook{LookedAt: 2, Same: 2}) {
		t.Fatalf("the comparison = %+v", look)
	}
	if got := binding.Kind; got != "" {
		t.Fatalf("the comparison returned a binding of kind %q", got)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE kind = 'nextcloud_dav' AND state = 'active'`); count != 1 {
		t.Fatal("the comparison changed the source")
	}

	binding = mustChangeOver(t, g)
	if binding.Kind != "local_readonly" || binding.MayChange || binding.RootReference != "photos" ||
		binding.RootPath != "/" || binding.ID != g.nextcloud {
		t.Fatalf("binding after change-over = %+v", binding)
	}
	if look, binding, err = changeOverCall(t, g); !errors.Is(err, source.ErrConflict) || binding.ID != "" || look.LookedAt != 0 {
		t.Fatalf("a second change-over = %+v, %+v, %v", look, binding, err)
	}
	g.cloud.Requests()
	g.work(t)
	if requests := g.cloud.Requests(); len(requests) != 0 {
		t.Fatalf("Nextcloud was asked after change-over: %v", requests)
	}
	after := assetByFile(t, g)
	if len(after) != len(before) {
		t.Fatalf("photos after = %v, before = %v", after, before)
	}
	for name, photo := range before {
		if after[name] != photo {
			t.Errorf("photo %s is now %s, want %s", name, after[name], photo)
		}
	}
	if importsAfter := number(t, g, `SELECT count(*) FROM carlina.source_materializations`); importsAfter != importsBefore {
		t.Fatalf("imports changed from %d to %d", importsBefore, importsAfter)
	}
	if revisionsAfter := number(t, g, `SELECT count(*) FROM carlina.asset_revisions`); revisionsAfter != originalsBefore {
		t.Fatalf("there are %d photo versions, want %d", revisionsAfter, originalsBefore)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.previews WHERE revision_id IN (
		SELECT current_revision_id FROM carlina.assets WHERE asset_id = $1::uuid)`, before["a.jpg"]); count == 0 {
		t.Fatal("the preview was lost")
	}
	for _, check := range []struct {
		what, query string
		twoArgs     bool
	}{
		{"the favourite", `SELECT count(*) FROM carlina.asset_preference_states WHERE asset_id = $1::uuid AND favorite`, false},
		{"the tag", `SELECT count(*) FROM carlina.photo_tags AS tagged JOIN carlina.assets AS photo ON photo.asset_id = tagged.asset_id JOIN carlina.active_tags AS tag ON tag.library_id = photo.library_id AND tag.node_id = tagged.tag_id WHERE tagged.asset_id = $1::uuid AND tag.label = 'Holiday' AND tagged.origin = 'person'`, false},
		{"the album", `SELECT count(*) FROM carlina.album_photos WHERE asset_id = $1::uuid AND album_id = $2::uuid`, true},
		{"the correction", `SELECT count(*) FROM carlina.photo_corrections WHERE asset_id = $1::uuid AND caption = 'By the sea'`, false},
	} {
		arguments := []any{before["a.jpg"]}
		if check.twoArgs {
			arguments = append(arguments, albumID)
		}
		if count := number(t, g, check.query, arguments...); count == 0 {
			t.Errorf("%s was lost", check.what)
		}
	}
	// The stored time is local now, with its fraction of a second.
	var stored time.Time
	if err := g.pool.QueryRow(t.Context(), `SELECT modified_at FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND name = 'a.jpg'`,
		g.nextcloud).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored.Nanosecond() == 0 {
		t.Fatalf("the local fraction of a second was lost: %v", stored)
	}
	if waiting := number(t, g, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid
		AND handled_version IS DISTINCT FROM version AND state = 'active' AND mutation_state = 'active'`, g.nextcloud); waiting != 0 {
		t.Fatalf("%d files wait to be imported after the first scan", waiting)
	}
	// The Nextcloud account stays connected and its grant is history now.
	if count := number(t, g, `SELECT count(*) FROM carlina.connector_accounts WHERE connector_account_id = $1::uuid AND state = 'active'`, g.account); count != 1 {
		t.Fatal("the Nextcloud account was disconnected")
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_grants WHERE source_grant_id = $1::uuid AND state = 'revoked' AND changed_over_at IS NOT NULL`, g.nextcloud); count != 1 {
		t.Fatal("the old grant is not marked as changed over")
	}
}

func TestChangeOverOneFileDiffersAndOneIsMissing(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:b.jpg", "b", 0)
	g.save(t, "cloud:c.jpg", "c", 0)
	putLocal(t, g, "a.jpg", "a", 0, 0)
	putLocal(t, g, "b.jpg", "b changed", 1, 0)
	g.work(t)
	before := assetByFile(t, g)
	if len(before) != 3 {
		t.Fatalf("photos before = %v", before)
	}

	look, _, err := changeOverCall(t, g)
	if err == nil || !errors.Is(err, source.ErrNotTheSame) {
		t.Fatalf("change-over with a missing and a different file = %+v, %v", look, err)
	}
	if look.LookedAt != 3 || look.Missing != 1 || look.Different != 1 || look.Same != 1 {
		t.Fatalf("compare = %+v", look)
	}
	if got := assetByFile(t, g); len(got) != 3 {
		t.Fatal("a refused change-over changed the photos")
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE kind = 'nextcloud_dav' AND state = 'active'`); count != 1 {
		t.Fatal("a refused change-over changed the source")
	}

	// One in a hundred may be missing or different. Two of two hundred is just within it.
	g2 := newGallery(t)
	readyForChangeOver(t, g2)
	want := map[string]string{}
	for index := 0; index < 200; index++ {
		name := fmt.Sprintf("photo%03d.jpg", index)
		content := fmt.Sprintf("content-%03d", index)
		if index == 100 {
			continue // gone from the disk
		}
		if index == 150 {
			content = "edited"
			putLocal(t, g2, name, content, index, 0)
			g2.save(t, "cloud:"+name, fmt.Sprintf("content-%03d", index), index)
			want[name] = content
			continue
		}
		g2.save(t, "cloud:"+name, content, index)
		putLocal(t, g2, name, content, index, 0)
		want[name] = content
	}
	// The missing one is still on Nextcloud.
	g2.save(t, "cloud:photo100.jpg", "content-100", 100)
	g2.work(t)
	before2 := assetByFile(t, g2)
	if len(before2) != 200 {
		t.Fatalf("photos before = %d", len(before2))
	}
	importsBefore := number(t, g2, `SELECT count(*) FROM carlina.source_materializations`)
	look2, _, err := changeOverCall(t, g2)
	if err != nil {
		t.Fatalf("two differences in 200 files: %+v, %v", look2, err)
	}
	if look2 != (source.ChangeOverLook{LookedAt: 200, Same: 198, Missing: 1, Different: 1}) {
		t.Fatalf("compare of 200 files = %+v", look2)
	}
	g2.work(t)
	after2 := assetByFile(t, g2)
	if len(after2) != 199 {
		t.Fatalf("photos after = %d, want 199", len(after2))
	}
	for name, photo := range before2 {
		if name == "photo100.jpg" {
			if _, there := after2[name]; there {
				t.Error("the missing photo is still in the list")
			}
			if state := number(t, g2, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND name = 'photo100.jpg' AND state = 'missing'`, g2.nextcloud); state != 1 {
				t.Error("the missing file is not recorded as missing")
			}
			continue
		}
		if after2[name] != photo {
			t.Errorf("photo %s is now %s, want %s", name, after2[name], photo)
		}
	}
	// Only the different file was imported again.
	if count := number(t, g2, `SELECT count(*) FROM carlina.source_materializations AS import JOIN carlina.source_objects AS file USING (source_object_id) WHERE file.name = 'photo150.jpg'`); count != 2 {
		t.Errorf("the different file has %d imports, want 2", count)
	}
	if count := number(t, g2, `SELECT count(*) FROM carlina.source_materializations AS import JOIN carlina.source_objects AS file USING (source_object_id) WHERE file.name = 'photo001.jpg'`); count != 1 {
		t.Errorf("an unchanged file has %d imports, want 1", count)
	}
	if count := number(t, g2, `SELECT count(*) FROM carlina.source_materializations`); count != importsBefore+1 {
		t.Errorf("imports changed from %d to %d, want one more", importsBefore, count)
	}
	g2.wantPhotos(t, want)
}

func TestChangeOverRefusesFoldersThatAreNotTheSame(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g, "other.jpg", "a", 0, 0)
	g.work(t)
	look, _, err := changeOverCall(t, g)
	if !errors.Is(err, source.ErrNotTheSame) || look.Missing != 1 || look.LookedAt != 1 {
		t.Fatalf("wrong folder = %+v, %v", look, err)
	}
	// Comparing without changing anything still says what it found.
	look, binding, err := setDiskCopy(t, g, g.session, "photos", "/", true)
	if err != nil || look.LookedAt != 1 || look.Missing != 1 || binding.ID != "" {
		t.Fatalf("the comparison on a wrong folder = %+v, %+v, %v", look, binding, err)
	}
	// Something that is not a readable file counts as missing.
	g2 := newGallery(t)
	readyForChangeOver(t, g2)
	g2.save(t, "cloud:a.jpg", "a", 0)
	g2.save(t, "cloud:b.jpg", "b", 0)
	putLocal(t, g2, "a.jpg", "a", 0, 0)
	if err := os.Mkdir(filepath.Join(g2.folder, "b.jpg"), 0o700); err != nil {
		t.Fatal(err)
	}
	g2.work(t)
	look, _, err = setDiskCopy(t, g2, g2.session, "photos", "/", true)
	if err != nil || look.LookedAt != 2 || look.Missing != 1 || look.Different != 0 || look.Same != 1 {
		t.Fatalf("unreadable file = %+v, %v", look, err)
	}
	// An empty source cannot be compared.
	g3 := newGallery(t)
	readyForChangeOver(t, g3)
	if _, _, err := changeOverCall(t, g3); !errors.Is(err, source.ErrNothingToCompare) {
		t.Fatalf("empty source = %v", err)
	}
}

func TestChangeOverNeedsAdministratorOwnerAndOwnAccount(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g, "a.jpg", "a", 0, 0)
	g.work(t)
	other := g.person(t, "other", "admin", "owner")
	manager := g.person(t, "manager", "admin", "manager")
	member := g.person(t, "member", "user", "owner")
	contributor := g.person(t, "contributor", "admin", "contributor")
	for name, session := range map[string]identity.Session{
		"another administrator who is not the owner of the Nextcloud": other,
		"a manager of the library":                                    manager,
		"an owner who is not an administrator":                        member,
		"a contributor who is an administrator":                       contributor,
	} {
		if _, _, err := g.sources.ChangeOver(t.Context(), session, g.nextcloud,
			source.ChangeOverInput{RootID: "photos", Path: "/"}, "test"); !errors.Is(err, source.ErrForbidden) {
			t.Errorf("%s: %v, want forbidden", name, err)
		}
	}
	// Somebody else's Nextcloud, by changing the account owner.
	if err := pgx.BeginFunc(t.Context(), g.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(t.Context(), `UPDATE carlina.external_identities SET user_id = $2::uuid
			WHERE identity_id = (SELECT external_identity_id FROM carlina.connector_accounts WHERE connector_account_id = $1::uuid)`, g.account, other.User.ID); err != nil {
			return err
		}
		_, err := tx.Exec(t.Context(), `UPDATE carlina.connector_accounts SET user_id = $2::uuid WHERE connector_account_id = $1::uuid`, g.account, other.User.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := changeOverCall(t, g); !errors.Is(err, source.ErrForbidden) {
		t.Fatalf("somebody else's Nextcloud = %v", err)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE kind = 'nextcloud_dav' AND state = 'active'`); count != 1 {
		t.Fatal("a refused change-over changed the source")
	}
}

func TestChangeOverRefusesOpenWorkAndTrashWithRestorableFiles(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	g.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g, "a.jpg", "a", 0, 0)
	g.work(t)
	var fileID string
	if err := g.pool.QueryRow(t.Context(), `SELECT source_object_id::text FROM carlina.source_objects WHERE source_binding_id = $1::uuid`, g.nextcloud).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	// An open move.
	var moveID string
	if err := g.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.file_moves (source_binding_id, kind, from_paths, to_paths, via_paths, marks, user_id, session_id, request_id, until)
		VALUES ($1::uuid, 'files', ARRAY['/Photos/a.jpg'], ARRAY['/Photos/b.jpg'], ARRAY[''], ARRAY['x'], $2::uuid, $3::uuid, 'test', clock_timestamp() + interval '1 hour')
		RETURNING move_id::text`, g.nextcloud, g.session.User.ID, g.session.ID).Scan(&moveID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := changeOverCall(t, g); !errors.Is(err, source.ErrStillBusy) {
		t.Fatalf("open move = %v", err)
	}
	g.exec(t, `DELETE FROM carlina.file_moves WHERE move_id = $1::uuid`, moveID)
	// A file still in the Nextcloud trash.
	g.setTrashed(t, fileID, true)
	if _, _, err := changeOverCall(t, g); !errors.Is(err, source.ErrTrashNotEmpty) {
		t.Fatalf("trash with a file = %v", err)
	}
	g.setTrashed(t, fileID, false)
	// A folder in the trash.
	g.exec(t, `UPDATE carlina.source_folders SET in_trash = TRUE WHERE source_binding_id = $1::uuid AND parent_id IS NULL`, g.nextcloud)
	if _, _, err := changeOverCall(t, g); !errors.Is(err, source.ErrTrashNotEmpty) {
		t.Fatalf("folder in the trash = %v", err)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE kind = 'nextcloud_dav' AND state = 'active'`); count != 1 {
		t.Fatal("a refused change-over changed the source")
	}
}

func TestChangeOverUnusableNames(t *testing.T) {
	g := newGallery(t)
	readyForChangeOver(t, g)
	// Valid files and one active file whose directory cannot be local.
	g.save(t, "cloud:good.jpg", "good", 0)
	g.save(t, "cloud:.carlina-trash/hidden.jpg", "hidden", 1)
	putLocal(t, g, "good.jpg", "good", 0, 0)
	putLocal(t, g, ".carlina-trash/hidden.jpg", "hidden", 1, 0)
	// A gone file with an unusable name does not count.
	g.exec(t, `INSERT INTO carlina.source_objects (
		source_binding_id, source_grant_id, connector_account_id, library_id,
		external_id, identity_kind, path, name, state, missing_at)
		VALUES ($1::uuid, $1::uuid, (SELECT connector_account_id FROM carlina.source_grants WHERE source_grant_id = $1::uuid),
		$2::uuid, 'fileid:gone', 'fileid', '/Photos/gone\name.jpg', 'gone\name.jpg', 'missing', clock_timestamp())`,
		g.nextcloud, g.library)
	// An emptied-trash file with an unusable name does not count either.
	g.exec(t, `INSERT INTO carlina.source_objects (
		source_binding_id, source_grant_id, connector_account_id, library_id,
		external_id, identity_kind, path, name, state, mutation_state, trash_emptied_at)
		VALUES ($1::uuid, $1::uuid, (SELECT connector_account_id FROM carlina.source_grants WHERE source_grant_id = $1::uuid),
		$2::uuid, 'fileid:trashed', 'fileid', '/Photos/trashed\name.jpg', 'trashed\name.jpg', 'active', 'trashed', clock_timestamp())`,
		g.nextcloud, g.library)
	g.work(t)
	// The compare sample does not include missing or trashed files.
	look, _, err := setDiskCopy(t, g, g.session, "photos", "/", true)
	if err != nil || look.LookedAt != 2 || look.Same != 2 {
		t.Fatalf("the comparison = %+v, %v", look, err)
	}
	var unusable *source.UnusableNamesError
	if _, _, err := changeOverCall(t, g); !errors.As(err, &unusable) || unusable.Files != 1 {
		t.Fatalf("unusable names = %v, want one file", err)
	}
	if count := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE kind = 'nextcloud_dav' AND state = 'active'`); count != 1 {
		t.Fatal("a refused change-over changed the source")
	}
}

func TestChangeOverTrashedPhotoEmptiedByNextcloud(t *testing.T) {
	g := newChanging(t)
	g.source = g.nextcloud
	g.exec(t, `UPDATE carlina.connector_accounts SET capabilities = '{"files": {"undelete": true}}'`)
	readyForChangeOver(t, g.gallery)
	g.gallery.save(t, "cloud:a.jpg", "a", 0)
	g.gallery.save(t, "cloud:b.jpg", "b", 1)
	putLocal(t, g.gallery, "b.jpg", "b", 1, 0)
	g.work(t)
	photo := g.photo("a.jpg")
	other := g.photo("b.jpg")
	g.move(photo, sourcemutation.Trash)
	g.longInTrash(photo)
	g.cloud.EmptyTrash()
	g.checkTrash()
	g.wantEmptied(photo, true)

	mustChangeOver(t, g.gallery)
	g.work(t)
	// The photo looks as before: in the gallery trash, cannot be restored, may be deleted.
	var mutationState, fileState, trashPath, trashETag, externalID string
	var emptied time.Time
	if err := g.pool.QueryRow(t.Context(), `
		SELECT mutation_state, state, COALESCE(trash_path, ''), COALESCE(etag, ''), external_id, trash_emptied_at
		FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND name = 'a.jpg'`, g.nextcloud).Scan(
		&mutationState, &fileState, &trashPath, &trashETag, &externalID, &emptied); err != nil {
		t.Fatal(err)
	}
	if mutationState != "trashed" || fileState != "active" || !strings.HasPrefix(trashPath, "/.carlina-trash/") ||
		trashETag == "" || externalID == "" || emptied.IsZero() {
		t.Fatalf("emptied trash shape = state %s/%s trash_path %q etag %q id %q emptied %v",
			mutationState, fileState, trashPath, trashETag, externalID, emptied)
	}
	if got := assetByFile(t, g.gallery); got["b.jpg"] != other || got["a.jpg"] != "" {
		t.Fatalf("photos after change-over = %v", got)
	}
	if binding, err := g.sources.SetMayChange(t.Context(), g.session, g.nextcloud, true, "test"); err != nil || !binding.MayChange {
		t.Fatalf("allow changes = %+v, %v", binding, err)
	}
	// Deleting it for good works, without a file in the trash.
	if err := g.purge(photo); err != nil {
		t.Fatalf("purge = %v", err)
	}
	g.moveAll()
	var assetState string
	if err := g.pool.QueryRow(t.Context(), `SELECT state FROM carlina.assets WHERE asset_id = $1::uuid`, photo).Scan(&assetState); err != nil {
		t.Fatal(err)
	}
	if assetState != "purged" {
		t.Fatalf("the photo is %s, want purged", assetState)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND name = 'a.jpg' AND state = 'missing' AND trash_path IS NULL AND external_id = 'gone:' || source_object_id::text`, g.nextcloud); count != 1 {
		t.Fatal("the purged file is not marked gone")
	}
	if _, err := os.Stat(filepath.Join(g.folder, "a.jpg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purging created or touched a file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(g.folder, "b.jpg")); err != nil {
		t.Fatalf("the other file on the disk was touched: %v", err)
	}
}

func TestChangeOverOldScanWritesNothing(t *testing.T) {
	g := newChanging(t)
	g.source = g.nextcloud
	readyForChangeOver(t, g.gallery)
	g.gallery.save(t, "cloud:a.jpg", "a", 0)
	putLocal(t, g.gallery, "a.jpg", "a", 0, 0)
	g.work(t)
	var before string
	var changeErr error
	g.duringScan(g.nextcloud, 3, func() {
		look, _, err := changeOverCall(t, g.gallery)
		if err != nil {
			changeErr = fmt.Errorf("change over: %w (look %+v)", err, look)
			return
		}
		// Keep the automatic runner from starting a new scan after the old one ends.
		g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() + interval '1 hour' WHERE source_binding_id = $1::uuid`, g.nextcloud)
		before = g.text(`
			SELECT concat(
				(SELECT string_agg(concat(file.xmin, file), E'\n' ORDER BY source_object_id) FROM carlina.source_objects AS file), E'\n',
				(SELECT string_agg(concat(folder.xmin, folder), E'\n' ORDER BY folder_id) FROM carlina.source_folders AS folder), E'\n',
				(SELECT count(*)::text FROM carlina.jobs))
			FROM carlina.source_bindings`)
	})
	g.scan(t)
	if changeErr != nil {
		t.Fatal(changeErr)
	}
	if after := g.text(`
		SELECT concat(
			(SELECT string_agg(concat(file.xmin, file), E'\n' ORDER BY source_object_id) FROM carlina.source_objects AS file), E'\n',
			(SELECT string_agg(concat(folder.xmin, folder), E'\n' ORDER BY folder_id) FROM carlina.source_folders AS folder), E'\n',
			(SELECT count(*)::text FROM carlina.jobs))
		FROM carlina.source_bindings`); after != before {
		t.Fatalf("the old scan wrote after the change-over:\n%s\ninstead of\n%s", after, before)
	}
	if count := number(t, g.gallery, `SELECT count(*) FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND identity_kind = 'local_statx' AND source_grant_id IS NULL`, g.nextcloud); count != 1 {
		t.Fatal("the old scan wrote over the changed source")
	}
}

// Such files are known by their path from the beginning, and so is a folder on a drive that
// gives everything other numbers after a restart.
func TestChangeOverOfFilesThatAreKnownByTheirPath(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *gallery){
		"a drive whose numbers do not last": func(t *testing.T, _ *gallery) { source.NumbersDoNotLast(t) },
		"a file with two names": func(t *testing.T, g *gallery) {
			if err := os.Link(filepath.Join(g.folder, "a.jpg"), filepath.Join(t.TempDir(), "other.jpg")); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGallery(t)
			readyForChangeOver(t, g)
			for index, file := range []string{"a", "b"} {
				g.save(t, "cloud:"+file+".jpg", file, index)
				putLocal(t, g, file+".jpg", file, index, 100*time.Millisecond) // Nextcloud knows only the second.
			}
			g.work(t)
			prepare(t, g)
			before := assetByFile(t, g)
			mustChangeOver(t, g)
			g.work(t)
			if after := assetByFile(t, g); !maps.Equal(after, before) {
				t.Errorf("photos = %v, want %v", after, before)
			}
			if count := number(t, g, `SELECT count(*) FROM carlina.source_materializations`); count != 2 {
				t.Errorf("the two files were read %d times", count)
			}
			g.save(t, "a.jpg", "another", 5)
			g.work(t)
			g.wantPhotos(t, map[string]string{"a.jpg": "another", "b.jpg": "b"})
		})
	}
}
