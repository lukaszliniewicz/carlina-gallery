//go:build integration && linux

package source_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// purge asks the questions for deleting a photo for good, and answers them.
func (g *changing) purge(photo string) error {
	g.Helper()
	const token = "c3Jm"
	g.exec(g.T, `UPDATE carlina.sessions SET csrf_hash = $2 WHERE session_id = $1::uuid`, g.session.ID, sha256Hex(token))
	actor := managedpurge.Actor{UserID: g.session.User.ID, SessionID: g.session.ID, CSRFHash: sha256Hex(token), RequestID: "test"}
	input := managedpurge.ConfirmationInput{AssetID: photo}
	if err := g.pool.QueryRow(g.Context(), `
		SELECT photo.current_revision_id::text, photo.lifecycle_generation, rule.generation, hold.generation
		FROM carlina.assets AS photo JOIN carlina.retention_library_policy_states AS rule USING (library_id)
		JOIN carlina.asset_retention_hold_states AS hold USING (asset_id) WHERE photo.asset_id = $1::uuid`, photo).Scan(
		&input.ExpectedRevisionID, &input.ExpectedLifecycleGeneration, &input.ExpectedPolicyGeneration, &input.ExpectedHoldGeneration); err != nil {
		g.Fatal(err)
	}
	confirmation, err := g.purges.CreateConfirmation(g.Context(), actor, input)
	if err != nil {
		return err
	}
	_, err = g.purges.Apply(g.Context(), actor, managedpurge.CommandInput{AssetID: photo, ConfirmationToken: confirmation.Token,
		Acknowledgement: "PURGE", IdempotencyKey: base64.RawURLEncoding.EncodeToString([]byte(confirmation.Token))[:20]})
	return err
}

// trashed moves a photo to the trash, thirty-one days ago.
func (g *changing) trashed(photo string) {
	g.Helper()
	g.move(photo, sourcemutation.Trash)
	g.longInTrash(photo)
}

func (g *changing) longInTrash(photo string) {
	g.Helper()
	g.force(`UPDATE carlina.assets SET trashed_at = clock_timestamp() - interval '31 days' WHERE asset_id = $1::uuid`, photo)
	if err := pgx.BeginFunc(g.Context(), g.pool, func(tx pgx.Tx) error { return photos.Refresh(g.Context(), tx, []string{photo}) }); err != nil {
		g.Fatal(err)
	}
}

// force changes what the triggers of the database keep as it is.
func (g *changing) force(query string, arguments ...any) {
	g.Helper()
	if err := pgx.BeginFunc(g.Context(), g.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(g.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err := tx.Exec(g.Context(), query, arguments...)
		return err
	}); err != nil {
		g.Fatal(err)
	}
}

func TestDeletingAPhotoOfAFolderForGood(t *testing.T) {
	g := newChanging(t)
	for _, name := range []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg"} {
		g.save(t, name, name, 0)
	}
	g.work(t)
	a, b, c, d := g.photo("a.jpg"), g.photo("b.jpg"), g.photo("c.jpg"), g.photo("d.jpg")

	// The questions and limits are those of every photo.
	refused := func(what, photo string) {
		t.Helper()
		if err := g.purge(photo); !errors.Is(err, managedpurge.ErrNotEligible) && !errors.Is(err, managedpurge.ErrNotFound) {
			t.Errorf("%s: %v", what, err)
		}
	}
	refused("a photo that is not in the trash", a)
	g.move(a, sourcemutation.Trash)
	refused("a photo that has just come into the trash", a)
	g.move(a, sourcemutation.Restore)
	for _, photo := range []string{a, b, c, d} {
		g.trashed(photo)
	}
	g.exec(t, `UPDATE carlina.source_bindings SET may_change = FALSE`)
	refused("a folder that may not change", a)
	g.allow()
	role := func(role string) {
		g.exec(t, `UPDATE carlina.library_memberships SET role = $2 WHERE user_id = $1::uuid`, g.session.User.ID, role)
	}
	owner := g.text(`SELECT role FROM carlina.library_memberships WHERE user_id = $1::uuid`, g.session.User.ID)
	role("manager")
	refused("somebody who is not the owner", a)
	role(cmp.Or(owner, "owner"))
	all := map[string]string{trash + "a.jpg": "a.jpg", trash + "b.jpg": "b.jpg", trash + "c.jpg": "c.jpg", trash + "d.jpg": "d.jpg"}
	g.wantFiles(all)

	if err := g.purge(a); err != nil {
		t.Fatal(err)
	}
	g.wantFiles(all) // only the worker does it
	g.moveAll()
	delete(all, trash+"a.jpg")
	g.wantFiles(all)
	g.wantState(a, "purged completed")

	// Somebody has taken one out by hand, and it is a new photo from now on. Another
	// one has made place for a file that has nothing to do with it.
	g.rename(trash+"b.jpg", "b.jpg")
	g.save(t, "other", "somebody else's", 3)
	g.rename("other", trash+"c.jpg")
	for _, photo := range []string{b, c} {
		if err := g.purge(photo); err != nil {
			t.Fatal(err)
		}
	}
	g.scan(t)
	g.moveAll()
	g.wantFiles(map[string]string{"b.jpg": "b.jpg", trash + "c.jpg": "somebody else's", trash + "d.jpg": "d.jpg"})
	g.wantState(b, "purged completed")
	g.wantState(c, "trashed completed")
	g.work(t)
	g.wantPhotos(t, map[string]string{"b.jpg": "b.jpg"})

	// While the drive is away, nobody can say that the file is gone. The photo stays in
	// the trash, and somebody can try again.
	for _, place := range []bool{false, true} {
		if err := g.purge(d); err != nil {
			t.Fatal(err)
		}
		g.takeAway(place)
		g.moveAll()
		g.bringBack()
		g.wantState(d, "trashed completed")
	}
	if err := g.purge(d); err != nil {
		t.Fatal(err)
	}
	// This worker dies after it has deleted the file.
	g.later(t)
	job, found, err := g.queue.ClaimKind(t.Context(), "source", managedpurge.JobKind, "dying")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	ctx, stop := context.WithCancel(t.Context())
	g.purger.Folders = dyingPurge{g.sources, stop}
	if err := g.purger.ProcessManagedPurge(ctx, job); err == nil {
		t.Fatal("the worker did not die")
	}
	g.purger.Folders = g.sources
	g.wantState(d, "purge_pending completed")
	g.exec(t, `UPDATE carlina.jobs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE state = 'running'`)
	g.moveAll()
	g.wantState(d, "purged completed")
	g.wantFiles(map[string]string{"b.jpg": "b.jpg", trash + "c.jpg": "somebody else's"})
}

// If all photos of a folder are in its trash, only they say whether it is the folder.
// Another drive can have a trash too, and what is not there is not gone.
func TestAnotherDriveWithATrash(t *testing.T) {
	g := newChanging(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	photo := g.photo("a.jpg")
	g.trashed(photo)
	for _, other := range []string{"", "other.jpg"} {
		if err := g.purge(photo); err != nil {
			t.Fatal(err)
		}
		g.takeAway(true)
		if err := os.Mkdir(filepath.Join(g.folder, trash), 0o700); err != nil {
			t.Fatal(err)
		}
		if other != "" {
			g.save(t, other, other, 1)
		}
		g.scan(t)
		g.wantUnavailable(t, g.server, "other_folder")
		g.moveAll()
		g.wantState(photo, "trashed completed")
		g.wantEmptied(photo, false)
		if err := os.RemoveAll(g.folder); err != nil {
			t.Fatal(err)
		}
		g.bringBack()
	}

	// Everything is on a new drive.
	g.takeAway(true)
	if err := os.Rename(filepath.Join(g.folder+"-elsewhere", trash), filepath.Join(g.folder, trash)); err != nil {
		t.Fatal(err)
	}
	g.scan(t)
	g.wantAvailable(t, g.server)
	g.wantEmptied(photo, false)
	if err := g.purge(photo); err != nil {
		t.Fatal(err)
	}
	g.moveAll()
	g.wantState(photo, "purged completed")
	g.wantFiles(map[string]string{})
}

type dyingPurge struct {
	managedpurge.Folders
	stop context.CancelFunc
}

type dyingFile struct {
	managedpurge.FileInTrash
	stop context.CancelFunc
}

func (folders dyingPurge) OpenInTrash(ctx context.Context, sourceID, path string) (managedpurge.FileInTrash, error) {
	file, err := folders.Folders.OpenInTrash(ctx, sourceID, path)
	return dyingFile{file, folders.stop}, err
}

func (file dyingFile) Delete() error {
	defer file.stop()
	return file.FileInTrash.Delete()
}

// What is in a file decides whether it is the photo. Its time and size can be those of
// another photo, and new ones after the folder was copied.
func TestOnlyThePhotoItselfIsDeletedForGood(t *testing.T) {
	for name, test := range map[string]struct {
		content string
		age     int
		isPhoto bool
	}{
		"the folder is on a new disk":   {"a", 0, true},
		"the times were not copied":     {"a", 7, true},
		"a photo from the same second":  {"x", 0, false},
		"somebody has edited the photo": {"edited", 7, false},
	} {
		t.Run(name, func(t *testing.T) {
			g := newChanging(t)
			g.save(t, "a.jpg", "a", 0)
			g.save(t, "b.jpg", "b", 0)
			g.work(t)
			photo := g.photo("a.jpg")
			g.trashed(photo)
			g.save(t, "copy", test.content, test.age)
			g.rename("copy", trash+"a.jpg")
			if err := g.purge(photo); err != nil {
				t.Fatal(err)
			}
			g.moveAll()
			if !test.isPhoto {
				g.wantState(photo, "trashed completed")
				g.wantFiles(map[string]string{trash + "a.jpg": test.content, "b.jpg": "b"})
				g.wantEmptied(photo, true)
				if answer := g.text(`SELECT state || ' ' || failure_code FROM carlina.managed_purge_intents`); answer != "rolled_back file_changed" {
					t.Errorf("the answer is %s", answer)
				}
				// Somebody has looked at the file and deleted it.
				if err := os.Remove(filepath.Join(g.folder, trash, "a.jpg")); err != nil {
					t.Fatal(err)
				}
				if err := g.purge(photo); err != nil {
					t.Fatal(err)
				}
				g.moveAll()
			}
			g.wantState(photo, "purged completed")
			g.wantFiles(map[string]string{"b.jpg": "b"})
		})
	}
}

// Whoever has lost the right by the time the worker comes deletes nothing.
func TestNothingIsDeletedForGoodWithoutTheRight(t *testing.T) {
	for name, change := range map[string]string{
		"the session has ended":         `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'test'`,
		"the person is no owner":        `UPDATE carlina.library_memberships SET role = 'manager'`,
		"the folder may not change":     `UPDATE carlina.source_bindings SET may_change = FALSE`,
		"the gallery deletes no photos": `UPDATE carlina.retention_library_policy_states SET eligibility_enabled = FALSE`,
	} {
		t.Run(name, func(t *testing.T) {
			g := newChanging(t)
			g.save(t, "a.jpg", "a", 0)
			g.work(t)
			photo := g.photo("a.jpg")
			g.trashed(photo)
			if err := g.purge(photo); err != nil {
				t.Fatal(err)
			}
			g.force(change)
			g.moveAll()
			g.wantState(photo, "trashed completed")
			g.wantFiles(map[string]string{trash + "a.jpg": "a"})
		})
	}
}
