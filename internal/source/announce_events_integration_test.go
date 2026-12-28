//go:build integration && linux

package source_test

import (
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

type waitedChange struct {
	From, To string
	IsFolder bool
}

// listenToChanges attaches a Nextcloud listener and the hook to the local source.
func (g *uploading) listenToChanges(t *testing.T) (nextcloud, hook string) {
	t.Helper()
	if err := g.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.change_listeners (source_binding_id, connector_account_id, nextcloud_path)
		VALUES ($1::uuid, $2::uuid, '/Cloud') RETURNING listener_id::text`, g.server, g.account).Scan(&nextcloud); err != nil {
		t.Fatal(err)
	}
	if err := g.pool.QueryRow(t.Context(), `
		INSERT INTO carlina.change_listeners (secret_nonce, secret_ciphertext)
		VALUES (decode('00', 'hex'), decode('00', 'hex')) RETURNING listener_id::text`).Scan(&hook); err != nil {
		t.Fatal(err)
	}
	return nextcloud, hook
}

func (g *uploading) waited(t *testing.T, listener string) []waitedChange {
	t.Helper()
	rows, err := g.pool.Query(t.Context(), `
		SELECT COALESCE(from_path, ''), COALESCE(to_path, ''), is_folder
		FROM carlina.unheard_changes WHERE listener_id = $1::uuid ORDER BY change_id`, listener)
	if err != nil {
		t.Fatal(err)
	}
	var changes []waitedChange
	var change waitedChange
	if _, err := pgx.ForEachRow(rows, []any{&change.From, &change.To, &change.IsFolder}, func() error {
		changes = append(changes, change)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.pool.Exec(t.Context(), `DELETE FROM carlina.unheard_changes WHERE listener_id = $1::uuid`, listener); err != nil {
		t.Fatal(err)
	}
	return changes
}

// TestEveryChangeTellsThoseWhoListen does each change of a folder on this server
// and looks at what is waiting for both kinds of listener.
func TestEveryChangeTellsThoseWhoListen(t *testing.T) {
	g := newUploading(t)
	g.save(t, "in/a.jpg", "a", 0)
	g.save(t, "to/c.jpg", "c", 1)
	g.work(t)
	nextcloud, hook := g.listenToChanges(t)
	expect := func(what string, want ...waitedChange) {
		t.Helper()
		for name, listener := range map[string]string{"Nextcloud": nextcloud, "hook": hook} {
			got := g.waited(t, listener)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s, %s: waits %+v, want %+v", what, name, got, want)
			}
		}
	}

	g.made(g.sources.MakeFolder(t.Context(), g.session, g.at(""), "New", "test"))
	expect("a new folder", waitedChange{To: "/New", IsFolder: true})

	photo := g.photo("in/a.jpg")
	renamed := g.filed(`{"rename":{"name":"beach"}}`, 1, 0, map[string]string{}, photo)
	expect("a renamed photo", waitedChange{From: "/in/a.jpg", To: "/in/beach.jpg"})
	g.takenBack(renamed.ID, 1)
	expect("an undo of a rename", waitedChange{From: "/in/beach.jpg", To: "/in/a.jpg"})

	g.filed(to(g.at("New")), 1, 0, map[string]string{}, photo)
	expect("a photo moved to another folder", waitedChange{From: "/in/a.jpg", To: "/New/a.jpg"})

	g.move(photo, sourcemutation.Trash)
	expect("a photo in the trash", waitedChange{From: "/New/a.jpg", To: "/.carlina-trash/New/a.jpg"})
	g.move(photo, sourcemutation.Restore)
	expect("a photo back from the trash", waitedChange{From: "/.carlina-trash/New/a.jpg", To: "/New/a.jpg"})

	changedFolder := g.made(g.changeFolder(g.at("New"), "Renamed", ""))
	expect("a renamed folder", waitedChange{From: "/New", To: "/Renamed", IsFolder: true})
	if err := g.undo(changedFolder.Change); err != nil {
		t.Fatal(err)
	}
	expect("an undo of a folder rename", waitedChange{From: "/Renamed", To: "/New", IsFolder: true})

	temp := g.made(g.sources.MakeFolder(t.Context(), g.session, g.at(""), "Temp", "test"))
	expect("another new folder", waitedChange{To: "/Temp", IsFolder: true})
	if err := g.undo(temp.Change); err != nil {
		t.Fatal(err)
	}
	expect("a removed folder", waitedChange{From: "/Temp", IsFolder: true})

	gone := g.made(g.sources.MakeFolder(t.Context(), g.session, g.at(""), "Gone", "test"))
	expect("a folder that will go to the trash", waitedChange{To: "/Gone", IsFolder: true})
	trashed, err := g.trashFolder(gone.Folder, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	expect("a folder in the trash", waitedChange{From: "/Gone", To: "/.carlina-trash/Gone", IsFolder: true})
	if err := g.undo(trashed.Change); err != nil {
		t.Fatal(err)
	}
	expect("a folder back from the trash", waitedChange{From: "/.carlina-trash/Gone", To: "/Gone", IsFolder: true})

	g.mustUpload("/", "up.jpg", "upload-one", "up")
	expect("an upload", waitedChange{To: "/up.jpg"})

	g.move(photo, sourcemutation.Trash)
	expect("a photo in the trash again", waitedChange{From: "/New/a.jpg", To: "/.carlina-trash/New/a.jpg"})
	g.longInTrash(photo)
	if err := g.purge(photo); err != nil {
		t.Fatal(err)
	}
	g.moveAll()
	expect("a photo deleted for good", waitedChange{From: "/.carlina-trash/New/a.jpg"})
}
