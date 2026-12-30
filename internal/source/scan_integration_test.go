//go:build integration

package source_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// move renames a file or folder in either source.
func (g *gallery) move(t *testing.T, from, to string) {
	t.Helper()
	if remote, found := strings.CutPrefix(from, "cloud:"); found {
		g.cloud.Move(cloudFolder+"/"+remote, cloudFolder+"/"+strings.TrimPrefix(to, "cloud:"))
		return
	}
	target := filepath.Join(g.folder, filepath.FromSlash(to))
	if err := errors.Join(os.MkdirAll(filepath.Dir(target), 0o700), os.Rename(filepath.Join(g.folder, filepath.FromSlash(from)), target)); err != nil {
		t.Fatal(err)
	}
}

func (g *gallery) remove(t *testing.T, name string) {
	t.Helper()
	if remote, found := strings.CutPrefix(name, "cloud:"); found {
		g.cloud.Remove(cloudFolder + "/" + remote)
		return
	}
	if err := os.RemoveAll(filepath.Join(g.folder, filepath.FromSlash(name))); err != nil {
		t.Fatal(err)
	}
}

func inBothSources(t *testing.T, test func(t *testing.T, g *gallery, where string)) {
	t.Helper()
	for name, where := range map[string]string{"server": "", "Nextcloud": "cloud:"} {
		t.Run(name, func(t *testing.T) { test(t, newGallery(t), where) })
	}
}

func (g *gallery) wantIdentities(t *testing.T, when string, want map[string]string) {
	t.Helper()
	if got := g.identities(t); !maps.Equal(got, want) {
		t.Fatalf("%s: the photos are %v, want %v", when, got, want)
	}
}

func TestAPhotoStaysTheSameWhereverItGoes(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		for index, name := range []string{"a.jpg", "b.jpg", "trip/c.jpg", "trip/day/d.jpg", "e.jpg"} {
			g.save(t, where+name, name, index)
		}
		g.work(t)
		first := g.identities(t)
		versions := number(t, g, `SELECT count(*) FROM carlina.asset_revisions`)

		g.move(t, where+"a.jpg", where+"x")
		g.move(t, where+"b.jpg", where+"a.jpg")
		g.move(t, where+"x", where+"b.jpg")
		g.move(t, where+"trip", where+"album/2024")
		g.move(t, where+"e.jpg", where+"album/2024/day/f.jpg")
		g.scan(t)
		want := map[string]string{where + "a.jpg": first[where+"b.jpg"], where + "b.jpg": first[where+"a.jpg"],
			where + "album/2024/c.jpg": first[where+"trip/c.jpg"], where + "album/2024/day/d.jpg": first[where+"trip/day/d.jpg"],
			where + "album/2024/day/f.jpg": first[where+"e.jpg"]}
		g.wantIdentities(t, "after moving everything", want)
		g.wantPhotos(t, map[string]string{where + "a.jpg": "b.jpg", where + "b.jpg": "a.jpg", where + "album/2024/c.jpg": "trip/c.jpg",
			where + "album/2024/day/d.jpg": "trip/day/d.jpg", where + "album/2024/day/f.jpg": "e.jpg"})
		if after := number(t, g, `SELECT count(*) FROM carlina.asset_revisions`); after != versions {
			t.Fatalf("moving made %d new versions", after-versions)
		}
		if left := number(t, g, `SELECT count(*) FROM carlina.source_folders WHERE path LIKE '%/trip%'`); left != 0 {
			t.Fatalf("%d folders are still known at their old place", left)
		}
	})
}

// Many programs save by writing another file. That one is the same photo, but
// only if the first one has not merely moved: a camera begins again with the
// same names.
func TestAnotherFileUnderTheSameName(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		for index, name := range []string{"m/edited.jpg", "m/before.jpg", "m/after.jpg", "m/copied.jpg", "m/deleted.jpg"} {
			g.save(t, where+name, name, index)
		}
		g.work(t)
		first := g.identities(t)

		g.remove(t, where+"m/edited.jpg")
		g.save(t, where+"m/edited.jpg", "edited", 10)
		// These two go to folders that a scan looks at before and after.
		g.move(t, where+"m/before.jpg", where+"a/before.jpg")
		g.save(t, where+"m/before.jpg", "another photo", 11)
		g.move(t, where+"m/after.jpg", where+"z/after.jpg")
		g.save(t, where+"m/after.jpg", "yet another photo", 12)
		g.remove(t, where+"m/copied.jpg")
		g.save(t, where+"m/copied.jpg", "m/copied.jpg", 3)
		g.remove(t, where+"m/deleted.jpg")
		g.scan(t)
		got := g.identities(t)
		for name, photo := range map[string]string{"m/edited.jpg": "m/edited.jpg", "a/before.jpg": "m/before.jpg",
			"z/after.jpg": "m/after.jpg", "m/copied.jpg": "m/copied.jpg"} {
			if got[where+name] != first[where+photo] {
				t.Errorf("%s is not the photo that was %s", name, photo)
			}
		}
		for _, name := range []string{"m/before.jpg", "m/after.jpg"} {
			if got[where+name] == "" || slices.Contains(slices.Collect(maps.Values(first)), got[where+name]) {
				t.Errorf("%s is no photo of its own: %v", name, got)
			}
		}
		if len(got) != 6 {
			t.Errorf("the photos are %v", got)
		}
		g.work(t)
		g.wantPhotos(t, map[string]string{where + "m/edited.jpg": "edited", where + "a/before.jpg": "m/before.jpg", where + "m/before.jpg": "another photo",
			where + "z/after.jpg": "m/after.jpg", where + "m/after.jpg": "yet another photo", where + "m/copied.jpg": "m/copied.jpg"})

		// A backup brings the deleted photo back, but not another one.
		g.save(t, where+"m/deleted.jpg", "m/deleted.jpg", 4)
		g.scan(t)
		if got := g.identities(t); got[where+"m/deleted.jpg"] != first[where+"m/deleted.jpg"] {
			t.Error("a photo from a backup is another one")
		}
		g.remove(t, where+"m/deleted.jpg")
		g.scan(t)
		g.save(t, where+"m/deleted.jpg", "something else", 20)
		g.scan(t)
		if got := g.identities(t); got[where+"m/deleted.jpg"] == first[where+"m/deleted.jpg"] || got[where+"m/deleted.jpg"] == "" {
			t.Error("another photo took the place of a deleted one")
		}
	})
}

// A whole library is copied to another drive, which numbers its files anew.
func TestALibraryOnAnotherDrive(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.save(t, "folder/b.jpg", "b", 1)
	g.work(t)
	first := g.identities(t)
	fetched := number(t, g, `SELECT count(*) FROM carlina.jobs`)
	if err := os.Rename(g.folder, g.folder+"-old"); err != nil {
		t.Fatal(err)
	}
	g.save(t, "folder/b.jpg", "b", 1)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	g.wantAvailable(t, g.server)
	g.wantIdentities(t, "on another drive", first)
	g.wantPhotos(t, map[string]string{"a.jpg": "a", "folder/b.jpg": "b"})
	if after := number(t, g, `SELECT count(*) FROM carlina.jobs`); after != fetched {
		t.Fatalf("the photos were fetched again: %d jobs instead of %d", after, fetched)
	}
}

// folders gives the IDs of the folders below the chosen one that are there, by their places.
// Each photo has to be in the folder of its path.
func (g *gallery) folders(t *testing.T, where string) map[string]string {
	t.Helper()
	sourceID := g.server
	if where != "" {
		sourceID = g.nextcloud
	}
	rows, err := g.pool.Query(t.Context(), `
		SELECT path, folder_id::text FROM carlina.source_folders
		WHERE source_binding_id = $1::uuid AND parent_id IS NOT NULL AND absent_since IS NULL`, sourceID)
	if err != nil {
		t.Fatal(err)
	}
	folders := make(map[string]string)
	var place, id string
	if _, err := pgx.ForEachRow(rows, []any{&place, &id}, func() error {
		name := strings.TrimPrefix(strings.TrimPrefix(place, cloudFolder), "/")
		if folders[name] != "" {
			t.Errorf("two folders are at %s", name)
		}
		folders[name] = id
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if elsewhere := number(t, g, `
		SELECT count(*) FROM carlina.source_objects AS file LEFT JOIN carlina.source_folders AS folder USING (folder_id)
		WHERE file.state = 'active' AND file.path IS DISTINCT FROM rtrim(folder.path, '/') || '/' || file.name`); elsewhere != 0 {
		t.Errorf("%d photos are not in the folder of their path", elsewhere)
	}
	return folders
}

// chosenBy gives the names of the photos in a folder and below it, as an album has them.
func (g *gallery) chosenBy(t *testing.T, folder string) []string {
	t.Helper()
	selection, err := photolist.ParseSelection(`{"folder":"` + folder + `","subfolders":true}`)
	if err != nil {
		t.Fatal(err)
	}
	page, err := photolist.New(g.pool).Page(t.Context(), g.session.User.ID, photolist.Query{Selection: selection, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, photo := range page.Photos {
		names = append(names, g.nameOf(t, photo.ID))
	}
	slices.Sort(names)
	return names
}

func (g *gallery) nameOf(t *testing.T, photo string) (name string) {
	t.Helper()
	if err := g.pool.QueryRow(t.Context(), `
		SELECT file.name FROM carlina.source_objects AS file JOIN carlina.source_assets USING (source_object_id) WHERE asset_id = $1::uuid`, photo).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

// onEveryDisk is inBothSources, and also for a disk that knows its files only by their
// names. save knows where the files belong.
func onEveryDisk(t *testing.T, test func(t *testing.T, g *gallery, where string, save func(name string, age int))) {
	t.Helper()
	for disk, where := range map[string]string{"server": "", "only names": "", "Nextcloud": "cloud:"} {
		t.Run(disk, func(t *testing.T) {
			g := newGallery(t)
			test(t, g, where, func(name string, age int) {
				t.Helper()
				g.save(t, where+name, name, age)
				if disk != "only names" {
					return
				}
				if err := os.Link(filepath.Join(g.folder, name), filepath.Join(t.TempDir(), "another-name")); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// A backup is restored, or everything is copied to a new disk. Each folder has another
// identity then, but its address and the albums that show it still work.
func TestAFolderAtTheSamePlaceStaysTheSame(t *testing.T) {
	files := []string{"trip/a.jpg", "trip/day/b.jpg", "trip/day/late/c.jpg", "trip/night/d.jpg", "other/e.jpg"}
	for name, again := range map[string][]string{"one folder": {"trip"}, "a folder in it": {"trip/day"}, "everything": {"trip", "other"}} {
		t.Run(name, func(t *testing.T) {
			onEveryDisk(t, func(t *testing.T, g *gallery, where string, save func(string, int)) {
				for age, file := range files {
					save(file, age)
				}
				g.work(t)
				folders, photos := g.folders(t, where), g.identities(t)
				for _, folder := range again {
					if where != "" {
						g.remove(t, where+folder)
					} else if err := os.Rename(filepath.Join(g.folder, folder), filepath.Join(t.TempDir(), "old")); err != nil {
						t.Fatal(err) // The old one stays on the disk, so that no other folder gets its number.
					}
					for age, file := range files {
						if strings.HasPrefix(file, folder+"/") {
							save(file, age)
						}
					}
				}
				before := number(t, g, `SELECT count(*) FROM carlina.source_folders`)
				g.work(t)
				if after := number(t, g, `SELECT count(*) FROM carlina.source_folders`); after != before {
					t.Errorf("%d folders are known, before %d", after, before)
				}
				if got := g.folders(t, where); !maps.Equal(got, folders) {
					t.Errorf("the folders are %v, before %v", got, folders)
				}
				g.wantIdentities(t, "after that", photos)
				if got, want := g.chosenBy(t, folders["trip"]), []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg"}; !slices.Equal(got, want) {
					t.Errorf("an album of the folder has %v, want %v", got, want)
				}
			})
		})
	}
}

// A folder has moved, and there is another one at its place. The first one stays the same,
// no matter whether a scan sees it before or after that.
func TestAFolderThatHasMovedAndLeftItsPlace(t *testing.T) {
	for _, target := range []string{"trip-2024", "a/trip", "z/trip"} {
		t.Run(target, func(t *testing.T) {
			onEveryDisk(t, func(t *testing.T, g *gallery, where string, save func(string, int)) {
				for age, name := range []string{"trip/a.jpg", "trip/day/b.jpg", "a/x.jpg", "z/y.jpg", "deleted/z.jpg", "comes/c.jpg"} {
					save(name, age)
				}
				g.work(t)
				before := g.folders(t, where)
				g.move(t, where+"trip", where+target)
				save("trip/new.jpg", 10)
				// Here the gallery knows the other one already.
				g.remove(t, where+"deleted")
				g.move(t, where+"comes", where+"deleted")
				g.work(t)
				after := g.folders(t, where)
				if after[target] != before["trip"] || after[target+"/day"] != before["trip/day"] || after["deleted"] != before["comes"] {
					t.Errorf("the folders are %v, before %v", after, before)
				}
				if after["trip"] == "" || slices.Contains(slices.Collect(maps.Values(before)), after["trip"]) {
					t.Error("the new folder is not one of its own")
				}
				for folder, want := range map[string][]string{before["trip"]: {"a.jpg", "b.jpg"}, after["trip"]: {"new.jpg"}, before["comes"]: {"c.jpg"}} {
					if got := g.chosenBy(t, folder); !slices.Equal(got, want) {
						t.Errorf("an album of a folder has %v, want %v", got, want)
					}
				}
			})
		})
	}
}

// Somebody puts a folder into another one with the same name, for example because there are
// more trips now.
func TestAFolderInAnotherOneWithItsName(t *testing.T) {
	onEveryDisk(t, func(t *testing.T, g *gallery, where string, save func(string, int)) {
		save("trip/a.jpg", 0)
		save("trip/day/b.jpg", 1)
		g.work(t)
		before := g.folders(t, where)
		g.move(t, where+"trip", where+"for a moment")
		save("trip/new.jpg", 2)
		g.move(t, where+"for a moment", where+"trip/2024")
		g.work(t)
		after := g.folders(t, where)
		if after["trip/2024"] != before["trip"] || after["trip/2024/day"] != before["trip/day"] || after["trip"] == "" || after["trip"] == before["trip"] {
			t.Errorf("the folders are %v, before %v", after, before)
		}
		if got, want := g.chosenBy(t, before["trip"]), []string{"a.jpg", "b.jpg"}; !slices.Equal(got, want) {
			t.Errorf("an album of the folder has %v, want %v", got, want)
		}
	})
}

func TestAnUnchangedLibraryCostsNothing(t *testing.T) {
	g := newGallery(t)
	for index, name := range []string{"a.jpg", "folder/b.jpg", "folder/note.txt", "folder/inside/c.jpg"} {
		g.save(t, name, name, index)
		g.save(t, "cloud:"+name, name, index)
	}
	g.work(t)
	before := g.rows(t)
	g.cloud.Requests()
	g.scan(t)
	if after := g.rows(t); after != before {
		t.Fatalf("a scan without changes wrote something:\n%s\ninstead of\n%s", after, before)
	}
	if requests := g.cloud.Requests(); !slices.Equal(requests, []string{"stat " + cloudFolder}) {
		t.Fatalf("a scan without changes asked for %v", requests)
	}
	g.save(t, "cloud:folder/inside/d.jpg", "d", 5)
	g.scan(t)
	if requests := g.cloud.Requests(); !slices.Equal(requests, []string{"stat " + cloudFolder, "list " + cloudFolder,
		"list " + cloudFolder + "/folder", "list " + cloudFolder + "/folder/inside"}) {
		t.Fatalf("a scan for one new photo asked for %v", requests)
	}
}

// The place of a drive that is not there is an empty folder, or one with
// something else in it.
func TestAnUnpluggedOrExchangedDrive(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		for index, name := range []string{"DCIM/IMG_1.jpg", "DCIM/IMG_2.jpg", "top.jpg"} {
			g.save(t, where+name, name, index)
		}
		g.work(t)
		before, first := g.rows(t), g.identities(t)
		sourceID, away := g.server, g.folder+"-away"
		unplug := func() error { return errors.Join(os.Rename(g.folder, away), os.Mkdir(g.folder, 0o700)) }
		plug := func() error { return errors.Join(os.RemoveAll(g.folder), os.Rename(away, g.folder)) }
		if where != "" {
			sourceID = g.nextcloud
			unplug = func() error { g.cloud.Move(cloudFolder, "/away"); g.cloud.Mkdir(cloudFolder); return nil }
			plug = func() error { g.cloud.Remove(cloudFolder); g.cloud.Move("/away", cloudFolder); return nil }
		}
		wantNothingChanged := func(when string) {
			t.Helper()
			if after := g.rows(t); after != before {
				t.Fatalf("%s, something was written:\n%s\ninstead of\n%s", when, after, before)
			}
		}

		if err := unplug(); err != nil {
			t.Fatal(err)
		}
		g.scan(t)
		g.wantUnavailable(t, sourceID, "folder_empty")
		wantNothingChanged("while the drive was away")
		since := g.status(t, sourceID).Unavailable.Since

		// Another card of the same camera has the same names.
		g.save(t, where+"DCIM/IMG_1.jpg", "a photo of somebody else", 100)
		g.save(t, where+"DCIM/IMG_3.jpg", "DCIM/IMG_3.jpg", 101)
		g.scan(t)
		g.wantUnavailable(t, sourceID, "other_folder")
		wantNothingChanged("with another drive in its place")
		if now := g.status(t, sourceID).Unavailable.Since; !now.Equal(since) {
			t.Fatalf("the drive is away since %s, not %s", since, now)
		}
		g.wantPhotos(t, map[string]string{where + "DCIM/IMG_1.jpg": "DCIM/IMG_1.jpg", where + "DCIM/IMG_2.jpg": "DCIM/IMG_2.jpg", where + "top.jpg": "top.jpg"})

		if err := plug(); err != nil {
			t.Fatal(err)
		}
		g.scan(t)
		g.wantAvailable(t, sourceID)
		g.wantIdentities(t, "with the drive again", first)

		// Somebody really deletes everything. It is provably the same folder.
		g.remove(t, where+"DCIM")
		g.remove(t, where+"top.jpg")
		g.scan(t)
		g.wantAvailable(t, sourceID)
		g.wantIdentities(t, "after deleting everything", map[string]string{})
	})
}

// A folder that cannot be read keeps its photos and does not hold up the others.
func TestAFolderThatCannotBeRead(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		sourceID := g.server
		lock := func(locked bool) {
			mode := os.FileMode(0o700)
			if locked {
				mode = 0
			}
			if err := os.Chmod(filepath.Join(g.folder, "locked"), mode); err != nil {
				t.Fatal(err)
			}
		}
		if where != "" {
			sourceID = g.nextcloud
			lock = func(locked bool) {
				g.cloud.Fault = nil
				if locked {
					g.cloud.Fault = func(_, path string) error {
						if strings.HasPrefix(path, cloudFolder+"/locked") {
							return nextcloud.ErrDAVForbidden
						}
						return nil
					}
				}
			}
		} else if os.Geteuid() == 0 {
			t.Skip("root may read everything")
		}
		g.save(t, where+"locked/a.jpg", "a", 0)
		g.save(t, where+"open/b.jpg", "b", 1)
		g.work(t)
		first := g.identities(t)
		g.save(t, where+"locked/new.jpg", "new", 2)
		g.save(t, where+"open/c.jpg", "c", 3)
		lock(true)
		t.Cleanup(func() { lock(false) })
		g.work(t)
		g.wantAvailable(t, sourceID)
		g.wantPhotos(t, map[string]string{where + "locked/a.jpg": "a", where + "open/b.jpg": "b", where + "open/c.jpg": "c"})
		if left := number(t, g, `SELECT count(*) FROM carlina.source_folders WHERE skipped @> '[{"reason": "not_permitted", "count": 1}]'`); left != 1 {
			t.Fatalf("%d folders were left out, want 1", left)
		}
		lock(false)
		g.scan(t)
		got := g.identities(t)
		if len(got) != 4 || got[where+"locked/a.jpg"] != first[where+"locked/a.jpg"] {
			t.Fatalf("the photos are %v", got)
		}
		if left := number(t, g, `SELECT count(*) FROM carlina.source_folders WHERE skipped <> '[]'`); left != 0 {
			t.Fatalf("%d folders still seem to be left out", left)
		}
	})
}

func TestNextcloudDoesNotAnswer(t *testing.T) {
	for reason, fault := range map[string]error{
		"not_reachable":    errors.New("502 Bad Gateway"),
		"password_refused": nextcloud.ErrUnauthorized,
		"not_found":        nextcloud.ErrDAVNotFound,
		"not_permitted":    nextcloud.ErrDAVForbidden,
	} {
		t.Run(reason, func(t *testing.T) {
			g := newGallery(t)
			g.save(t, "cloud:folder/a.jpg", "a", 0)
			g.save(t, "cloud:b.jpg", "b", 1)
			g.work(t)
			before := g.rows(t)
			g.cloud.Fault = func(string, string) error { return fault }
			g.scan(t)
			g.wantUnavailable(t, g.nextcloud, reason)
			g.wantAvailable(t, g.server)
			if after := g.rows(t); after != before {
				t.Fatal("something was written about photos that nobody has looked at")
			}
			g.wantPhotos(t, map[string]string{"cloud:folder/a.jpg": "a", "cloud:b.jpg": "b"})
			var wait, longWait time.Duration
			const untilNext = `SELECT next_scan_at - clock_timestamp() FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`
			if err := g.pool.QueryRow(t.Context(), untilNext, g.nextcloud).Scan(&wait); err != nil {
				t.Fatal(err)
			}
			g.exec(t, `UPDATE carlina.source_bindings SET unavailable_since = unavailable_since - interval '1 day' WHERE source_binding_id = $1::uuid`, g.nextcloud)
			g.scan(t)
			if err := g.pool.QueryRow(t.Context(), untilNext, g.nextcloud).Scan(&longWait); err != nil {
				t.Fatal(err)
			}
			if wait < 50*time.Second || wait > time.Minute || longWait < 14*time.Minute || longWait > 15*time.Minute {
				t.Fatalf("the next scan comes after %s, and after a day in %s", wait, longWait)
			}

			g.cloud.Fault = nil
			g.cloud.Requests()
			if reason == "password_refused" {
				// Nobody asks Nextcloud again with this password.
				g.scan(t)
				if requests := g.cloud.Requests(); len(requests) != 0 {
					t.Fatalf("Nextcloud was asked again: %v", requests)
				}
				g.exec(t, `UPDATE carlina.connector_accounts SET state = 'active'`)
			} else {
				g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp()`)
			}
			if err := g.sources.RunScans(t.Context(), time.Millisecond, true, io.Discard); err != nil {
				t.Fatal(err)
			}
			g.wantAvailable(t, g.nextcloud)
		})
	}
}

// Somebody saves another password while Nextcloud refuses the old one.
func TestARefusedPasswordThatWasReplaced(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.cloud.Fault = func(string, string) error {
		g.exec(t, `UPDATE carlina.connector_accounts SET updated_at = clock_timestamp()`)
		g.cloud.Fault = nil
		return nextcloud.ErrUnauthorized
	}
	g.scan(t)
	g.wantAvailable(t, g.nextcloud)
	if len(g.identities(t)) != 1 {
		t.Fatal("the photo was not found with the new password")
	}
}

// Some storage behind Nextcloud does not report changes.
func TestTheWeeklyCheckFindsWhatNextcloudDidNotNotice(t *testing.T) {
	g := newGallery(t)
	g.cloud.KeepETags = true
	g.save(t, "cloud:folder/a.jpg", "a", 0)
	g.scan(t)
	count := func() int { return len(g.identities(t)) }
	g.save(t, "cloud:folder/b.jpg", "b", 1)
	g.scan(t)
	if count() != 1 {
		t.Fatal("this server reports changes after all")
	}
	g.exec(t, `UPDATE carlina.source_bindings SET full_check_at = full_check_at - interval '8 days'`)
	g.scan(t)
	if count() != 2 {
		t.Fatal("the weekly check did not find the photo")
	}
	g.save(t, "cloud:folder/c.jpg", "c", 2)
	if err := g.sources.LookNow(t.Context(), g.session, g.nextcloud); err != nil {
		t.Fatal(err)
	}
	if err := g.sources.RunScans(t.Context(), time.Millisecond, true, io.Discard); err != nil {
		t.Fatal(err)
	}
	if count() != 3 {
		t.Fatal("asking for a scan did not find the photo")
	}
}

// An answer can be well formed, with the right ETag, and yet leave something out:
// a proxy or Nextcloud has a fault, or storage behind it is just coming up. So a
// photo is gone only if two answers agree.
func TestAnAnswerThatLeavesSomethingOut(t *testing.T) {
	const folder = cloudFolder + "/folder"
	for what, hidden := range map[string]string{"half of the photos": folder + "/a", "a folder": folder + "/inside", "an upload": folder + "/new"} {
		t.Run(what, func(t *testing.T) {
			g := newGallery(t)
			for index, name := range []string{"a1.jpg", "a2.jpg", "b1.jpg", "b2.jpg", "inside/c.jpg", "inside/deep/d.jpg"} {
				g.save(t, "cloud:folder/"+name, name, index)
			}
			if what != "an upload" { // into a folder that no scan has seen
				g.scan(t)
			}
			g.save(t, "cloud:folder/new.jpg", "new", 9)
			g.recordUpload(t, "/folder", "new.jpg")
			first := g.identities(t)
			g.cloud.Requests()

			answers := 0
			g.cloud.Fault = func(request, name string) error {
				if request == "list" && name == folder {
					answers++
				}
				return nil
			}
			g.cloud.LeaveOut = func(name string) bool { return answers == 1 && strings.HasPrefix(name, hidden) }
			g.scan(t)
			after := g.identities(t)
			if len(after) != 7 {
				t.Fatalf("the photos are %v, want all seven", after)
			}
			for name, photo := range first {
				if after[name] != photo {
					t.Fatalf("%s is not the photo that it was", name)
				}
			}
			if answers != 2 {
				t.Fatalf("Nextcloud was asked %d times for the folder, want twice", answers)
			}
			g.cloud.Requests()
			g.scan(t)
			if requests := g.cloud.Requests(); !slices.Equal(requests, []string{"stat " + cloudFolder}) {
				t.Fatalf("the next scan asked for %v", requests)
			}
		})
	}
}

// An interrupted scan had noticed that a photo is not where it was, but had not
// looked for it everywhere. The next scan is overtaken by it.
func TestAnInterruptedScanConfirmsNothing(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:folder/b.jpg", "b", 1)
	g.scan(t)
	first := g.identities(t)
	g.move(t, "cloud:a.jpg", "cloud:folder/a.jpg")
	g.exec(t, `UPDATE carlina.source_objects SET absent_since = clock_timestamp() WHERE name = 'a.jpg'`)
	g.cloud.Fault = func(request, name string) error {
		if count := len(g.identities(t)); count != 2 {
			t.Errorf("there are %d photos before %s %s, want 2", count, request, name)
		}
		if request == "list" && name == cloudFolder+"/folder" {
			g.move(t, "cloud:folder", "cloud:elsewhere")
		}
		return nil
	}
	g.scan(t)
	g.wantIdentities(t, "after the scans", map[string]string{
		"cloud:elsewhere/a.jpg": first["cloud:a.jpg"], "cloud:elsewhere/b.jpg": first["cloud:folder/b.jpg"]})
}

// An interrupted scan has left a folder that is still to be listed. Meanwhile the
// one above it has moved, and perhaps others are at their old places.
func TestAFolderThatMovesBeforeItsTurn(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("replaced=%t", replaced), func(t *testing.T) {
			g := newGallery(t)
			g.save(t, "cloud:trip/day/a.jpg", "a", 0)
			g.scan(t)
			photo := g.identities(t)["cloud:trip/day/a.jpg"]
			g.exec(t, `UPDATE carlina.source_folders SET listed_etag = NULL WHERE path LIKE '%/trip/day'`)
			g.move(t, "cloud:trip", "cloud:voyage")
			want := []string{"cloud:voyage/day/a.jpg"}
			if replaced {
				g.save(t, "cloud:trip/day/b.jpg", "b", 1)
				want = []string{"cloud:trip/day/b.jpg", "cloud:voyage/day/a.jpg"}
			}
			g.scan(t)
			photos := g.identities(t)
			if got := slices.Sorted(maps.Keys(photos)); !slices.Equal(got, want) {
				t.Fatalf("the photos are %v, want %v", got, want)
			}
			if photos["cloud:voyage/day/a.jpg"] != photo {
				t.Fatal("the photo that has moved is another one now")
			}
		})
	}
}

// A new file waits until it is clear whether it replaces the photo that was at
// its place. That one is gone in the same scan, together with its folder.
func TestAFileInTheNewFolderOfAGonePhoto(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		g.save(t, where+"trip/a.jpg", "a", 0)
		g.save(t, where+"b.jpg", "b", 1)
		g.scan(t)
		g.remove(t, where+"trip")
		g.exec(t, `UPDATE carlina.source_folders SET absent_since = '2026-01-01' WHERE path LIKE '%/trip'`)
		g.save(t, where+"trip/a.jpg", "another one", 2)
		g.scan(t)
		if got, want := slices.Sorted(maps.Keys(g.identities(t))), []string{where + "b.jpg", where + "trip/a.jpg"}; !slices.Equal(got, want) {
			t.Fatalf("the photos are %v, want %v", got, want)
		}
	})
}

// The second look at a folder misses another photo, which is found elsewhere. So
// it takes a third look until the first one is gone, but that is taken at once.
func TestOnePhotoIsGoneAndAnotherOneHasMoved(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		for index, name := range []string{"deleted.jpg", "moved.jpg", "folder/other.jpg"} {
			g.save(t, where+name, name, index)
		}
		g.scan(t)
		first := g.identities(t)
		g.remove(t, where+"deleted.jpg")
		g.exec(t, `UPDATE carlina.source_objects SET absent_since = '2026-01-01' WHERE name = 'deleted.jpg'`)
		g.move(t, where+"moved.jpg", where+"folder/moved.jpg")
		g.scan(t)
		g.wantIdentities(t, "after the scans", map[string]string{
			where + "folder/moved.jpg": first[where+"moved.jpg"], where + "folder/other.jpg": first[where+"folder/other.jpg"]})
	})
}

// The gallery knows an upload at once, also in a folder that no scan has seen.
func TestAnUploadIntoAFolderThatCannotBeRead(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:folder/new.jpg", "new", 0)
	g.recordUpload(t, "/folder", "new.jpg")
	first := g.identities(t)
	g.cloud.Fault = func(request, name string) error {
		if request == "list" && name == cloudFolder+"/folder" {
			return nextcloud.ErrDAVForbidden
		}
		return nil
	}
	g.scan(t)
	g.scan(t)
	g.wantIdentities(t, "while the folder cannot be read", first)
	g.cloud.Fault = nil
	g.scan(t)
	g.wantIdentities(t, "when it can be read again", first)
	g.remove(t, "cloud:folder/new.jpg")
	g.scan(t)
	g.wantIdentities(t, "after deleting it", map[string]string{})
}

// An import finds out that a file is not as expected while a scan lists its folder. What
// the scan reads can be from before that.
func TestARequestForAnotherLookDuringAListing(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:folder/a.jpg", "a", 0)
	g.scan(t)
	g.save(t, "cloud:folder/b.jpg", "b", 1)
	listed := 0
	g.cloud.Fault = func(request, name string) error {
		if request == "list" && name == cloudFolder+"/folder" {
			if listed++; listed == 1 {
				g.exec(t, `UPDATE carlina.source_folders SET listed_etag = `+sourcemutation.LookAgainSQL+` WHERE path = '`+name+`'`)
				g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp()`)
			}
		}
		return nil
	}
	g.scan(t)
	g.scan(t)
	if listed != 2 {
		t.Fatalf("the folder was listed %d times, want 2", listed)
	}
}

// A file that is being copied is empty for a moment, for example.
func TestAPhotoThatIsThereButCannotBeReadIsNotGone(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		g.save(t, where+"folder/a.jpg", "a", 0)
		g.save(t, where+"folder/b.jpg", "b", 1)
		g.scan(t)
		first := g.identities(t)
		// The scan before did not find it.
		g.exec(t, `UPDATE carlina.source_objects SET absent_since = clock_timestamp() - interval '1 hour' WHERE name = 'a.jpg'`)
		if where != "" {
			g.cloud.Put(cloudFolder+"/folder/a.jpg", nil, photoTime)
		} else if err := os.Truncate(filepath.Join(g.folder, "folder", "a.jpg"), 0); err != nil {
			t.Fatal(err)
		}
		g.scan(t)
		g.wantIdentities(t, "while it is empty", first)
		g.save(t, where+"folder/a.jpg", "a", 0)
		g.scan(t)
		g.wantIdentities(t, "when it can be read again", first)
		g.remove(t, where+"folder/a.jpg")
		g.scan(t)
		delete(first, where+"folder/a.jpg")
		g.wantIdentities(t, "after deleting it", first)
	})
}

func TestAnUploadThatNoScanCanRead(t *testing.T) {
	for _, unread := range []string{"/folder/new.jpg", "/folder"} {
		t.Run(unread, func(t *testing.T) {
			g := newGallery(t)
			g.save(t, "cloud:folder/new.jpg", "new", 0)
			g.recordUpload(t, "/folder", "new.jpg")
			first := g.identities(t)
			g.cloud.Unreadable = func(name string) bool { return name == cloudFolder+unread }
			g.scan(t)
			g.scan(t)
			g.wantIdentities(t, "while it cannot be read", first)
			g.cloud.Unreadable = nil
			g.exec(t, `UPDATE carlina.source_bindings SET full_check_at = NULL`)
			g.scan(t)
			g.wantIdentities(t, "when it can be read again", first)
			g.remove(t, "cloud:folder/new.jpg")
			g.scan(t)
			g.wantIdentities(t, "after deleting it", map[string]string{})
		})
	}
}

// All photos on a drive got another description, so none of them is as it was. The
// gallery cannot tell that from another drive, but a person can.
func TestADriveOnWhichEverythingWasEdited(t *testing.T) {
	g := newGallery(t)
	g.cloud.Mount(cloudFolder)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.work(t)
	first := g.identities(t)
	g.save(t, "cloud:a.jpg", "a with a description", 1)
	g.scan(t)
	g.wantUnavailable(t, g.nextcloud, "other_folder")
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.nextcloud, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.CreateGrant(t.Context(), g.session, source.CreateGrantInput{
		ConnectorAccountID: g.account, LibraryID: g.library, RootPath: cloudFolder}, "test"); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.wantAvailable(t, g.nextcloud)
	g.wantIdentities(t, "connected again", first)
	g.wantPhotos(t, map[string]string{"cloud:a.jpg": "a with a description"})
}

// A person uploads into a folder that the gallery shows, and not to a path.
func TestAFolderOfTheGalleryTakesUploads(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:trip/day/b.jpg", "b", 1)
	g.scan(t)
	destinations, err := g.sources.ListNextcloudUploadDestinations(t.Context(), g.session)
	if err != nil || len(destinations) != 1 || destinations[0].FolderName != path.Base(cloudFolder) {
		t.Fatalf("the places for uploads are %+v, %v", destinations, err)
	}
	others := map[string]identity.Session{"": g.person(t, "somebody", "user", ""), "manager": g.person(t, "manager", "user", "manager")}
	for folder, below := range map[string]string{cloudFolder: "/", cloudFolder + "/trip": "/trip", cloudFolder + "/trip/day": "/trip/day"} {
		var id string
		if err := g.pool.QueryRow(t.Context(), `SELECT folder_id::text FROM carlina.source_folders WHERE path = $1`, folder).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if (id == destinations[0].FolderID) != (folder == cloudFolder) {
			t.Fatalf("%s is %s, and the chosen folder is %s", folder, id, destinations[0].FolderID)
		}
		target, err := g.sources.UploadFolder(t.Context(), g.session, g.library, id)
		if want := (source.UploadTargetInput{DestinationID: "nextcloud_dav:" + g.nextcloud, RelativeChild: below}); err != nil || target != want {
			t.Fatalf("%s is %+v, %v, want %+v", folder, target, err, want)
		}
		if _, err := g.sources.UploadFolder(t.Context(), g.session, id, id); !errors.Is(err, source.ErrNotFound) {
			t.Fatalf("%s in another library: %v", folder, err)
		}
		for role, session := range others {
			if _, err := g.sources.UploadFolder(t.Context(), session, g.library, id); !errors.Is(err, source.ErrNotFound) {
				t.Fatalf("%s for somebody else, %q in the library: %v", folder, role, err)
			}
		}
	}
	g.exec(t, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = '`+g.session.User.ID+`'`)
	if _, err := g.sources.UploadFolder(t.Context(), g.session, g.library, destinations[0].FolderID); !errors.Is(err, source.ErrNotFound) {
		t.Fatalf("for somebody who only looks: %v", err)
	}
}

// Nobody has seen the photo in its folder, and nobody can look there any more.
func TestAnUploadWhoseFolderIsDeleted(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:trip/a.jpg", "a", 0)
	g.save(t, "cloud:day/b.jpg", "b", 1)
	g.scan(t)
	g.move(t, "cloud:day", "cloud:trip/day")
	g.save(t, "cloud:trip/day/new.jpg", "new", 2)
	g.recordUpload(t, "/trip/day", "new.jpg")
	g.remove(t, "cloud:trip")
	g.scan(t)
	g.wantIdentities(t, "after the scans", map[string]string{})
}

func TestWhatIsDeletedInNextcloudGoesAfterTwoAnswers(t *testing.T) {
	const folder = cloudFolder + "/folder"
	for _, deleted := range []string{"a.jpg", "inside"} {
		t.Run(deleted, func(t *testing.T) {
			g := newGallery(t)
			for index, name := range []string{"a.jpg", "b.jpg", "inside/c.jpg", "inside/deep/d.jpg"} {
				g.save(t, "cloud:folder/"+name, name, index)
			}
			g.scan(t)
			g.remove(t, "cloud:folder/"+deleted)
			var active []int // whenever Nextcloud is asked for the folder
			g.cloud.Fault = func(request, name string) error {
				if request == "list" && name == folder {
					active = append(active, len(g.identities(t)))
				}
				return nil
			}
			g.cloud.Requests()
			g.scan(t)
			if !slices.Equal(active, []int{4, 4}) {
				t.Fatalf("there were %v photos when Nextcloud was asked for the folder, want 4 both times", active)
			}
			if requests, want := g.cloud.Requests(), []string{"stat " + cloudFolder, "list " + cloudFolder, "list " + folder,
				"stat " + cloudFolder, "list " + folder}; !slices.Equal(requests, want) {
				t.Fatalf("the scans asked for %v, want %v", requests, want)
			}
			for name := range g.identities(t) {
				if strings.HasPrefix(name, "cloud:folder/"+deleted) {
					t.Fatalf("%s is still there", name)
				}
			}
			g.scan(t)
			if requests := g.cloud.Requests(); !slices.Equal(requests, []string{"stat " + cloudFolder}) {
				t.Fatalf("the next scan asked for %v", requests)
			}
		})
	}
}

// Nextcloud does not list external storage that is out of reach, or shows an
// empty folder.
func TestExternalStorageInsideAChosenFolder(t *testing.T) {
	g := newGallery(t)
	g.cloud.Mount(cloudFolder + "/disk")
	g.save(t, "cloud:disk/a.jpg", "a", 0)
	g.save(t, "cloud:disk/folder/b.jpg", "b", 1)
	g.save(t, "cloud:c.jpg", "c", 2)
	g.scan(t)
	first := g.identities(t)
	connect := g.cloud.Remove(cloudFolder + "/disk")
	g.scan(t)
	g.wantIdentities(t, "without the disk", first)
	if left := number(t, g, `SELECT count(*) FROM carlina.source_folders WHERE skipped = '[{"reason": "storage_away", "count": 1, "examples": ["disk"]}]'`); left != 1 {
		t.Fatalf("%d folders say that the disk is away, want 1", left)
	}
	connect()
	fill := []func(){g.cloud.Remove(cloudFolder + "/disk/a.jpg"), g.cloud.Remove(cloudFolder + "/disk/folder")}
	g.scan(t)
	g.wantIdentities(t, "with an empty disk", first)
	for _, restore := range fill {
		restore()
	}
	g.scan(t)
	g.wantIdentities(t, "with the disk again", first)
	// A folder on the disk is a folder like any other.
	g.remove(t, "cloud:disk/folder")
	g.scan(t)
	delete(first, "cloud:disk/folder/b.jpg")
	g.wantIdentities(t, "after deleting a folder", first)
}

// One source does not wait for another, and fetching photos does not wait for a
// scan.
func TestASlowScanHoldsUpNothingElse(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:folder/b.jpg", "b", 0)
	g.save(t, "c.jpg", "c", 0)
	arrived, goOn := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(goOn) })
	defer release()
	g.cloud.Fault = func(request, path string) error {
		if request == "list" && path == cloudFolder+"/folder" {
			close(arrived)
			<-goOn
		}
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- g.sources.RunScans(t.Context(), time.Millisecond, true, io.Discard) }()
	<-arrived
	for g.status(t, g.server).CheckedAt == nil {
		time.Sleep(5 * time.Millisecond)
	}
	if status := g.status(t, g.nextcloud); status.Checking == nil || status.CheckedAt != nil {
		t.Fatalf("a scan that is under way looks like %+v", status)
	}
	g.fetch(t)
	g.read(t)
	g.wantPhotos(t, map[string]string{"cloud:a.jpg": "a", "c.jpg": "c"})
	// A second worker leaves the source to the first one, and does not ask for it all
	// the time.
	second, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	g.cloud.Requests()
	var complaints strings.Builder
	if err := g.sources.RunScans(second, time.Millisecond, true, &complaints); err != nil || second.Err() != nil ||
		len(g.cloud.Requests()) != 0 || complaints.Len() > 0 {
		t.Fatalf("a second worker scanned the same source: %v, %v %s", err, second.Err(), &complaints)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	g.wantAvailable(t, g.nextcloud)
}

func TestWhenSourcesAreScanned(t *testing.T) {
	g := newGallery(t)
	run := func() (scanned int) {
		t.Helper()
		g.exec(t, `UPDATE carlina.source_bindings SET scan_started_at = scan_started_at - interval '2 hours'`)
		if err := g.sources.RunScans(t.Context(), time.Millisecond, true, io.Discard); err != nil {
			t.Fatal(err)
		}
		return number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE scan_started_at > clock_timestamp() - interval '1 hour'`)
	}
	if scanned := run(); scanned != 2 {
		t.Fatalf("%d new sources were scanned, want 2", scanned)
	}
	if scanned := run(); scanned != 0 {
		t.Fatalf("%d sources were scanned again at once", scanned)
	}
	// The administrator chooses a shorter interval than the one that was planned.
	g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() + interval '7 days', scan_finished_at = clock_timestamp() - interval '2 hours'`)
	g.exec(t, `INSERT INTO carlina.settings (topic, value) VALUES ('importing', '{"rescan_minutes": 240}')
		ON CONFLICT (topic) DO UPDATE SET value = EXCLUDED.value`)
	if scanned := run(); scanned != 0 {
		t.Fatalf("%d sources were scanned before their time", scanned)
	}
	g.exec(t, `UPDATE carlina.settings SET value = '{"rescan_minutes": 60}' WHERE topic = 'importing'`)
	if scanned := run(); scanned != 2 {
		t.Fatalf("%d sources were scanned after a shorter interval, want 2", scanned)
	}
	if err := g.sources.LookNow(t.Context(), g.session, g.server); err != nil {
		t.Fatal(err)
	}
	if scanned := run(); scanned != 1 {
		t.Fatalf("%d sources were scanned after somebody asked for one", scanned)
	}
	// Whoever may not add photos any more does not have their folders read.
	g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp()`)
	g.exec(t, `UPDATE carlina.library_memberships SET role = 'viewer'`)
	if scanned := run(); scanned != 0 {
		t.Fatalf("%d sources of a viewer were scanned", scanned)
	}
}

// What the gallery leaves out has a reason, so that people need not wonder.
func TestWhatIsLeftOut(t *testing.T) {
	g := newGallery(t)
	for index, name := range []string{"photo.jpg", "a.txt", "b.txt", "c.txt", "d.txt", "folder/e.mp4"} {
		g.save(t, name, name, index)
	}
	if err := os.Symlink("photo.jpg", filepath.Join(g.folder, "link.jpg")); err != nil {
		t.Fatal(err)
	}
	g.scan(t)
	if folders := number(t, g, `SELECT count(*) FROM carlina.source_folders WHERE path = '/' AND skipped = '[
		{"reason": "link", "count": 1, "examples": ["link.jpg"]},
		{"reason": "unsupported", "count": 4, "examples": ["a.txt", "b.txt", "c.txt"]}]'`); folders != 1 {
		t.Fatal("the chosen folder does not say what it leaves out")
	}
}

// The size limit is for importing. The file is known in any case.
func TestAPhotoOverTheSizeLimitIsKnown(t *testing.T) {
	g := newGallery(t)
	if err := testsupport.SaveImportLimits(t.Context(), g.pool, 20, 1<<20); err != nil {
		t.Fatal(err)
	}
	g.save(t, "large.jpg", strings.Repeat("x", 100), 0)
	g.work(t)
	if len(g.identities(t)) != 1 || len(g.photos(t)) != 0 {
		t.Fatalf("the photos are %v and %v", g.identities(t), g.photos(t))
	}
}

// Somebody disconnects a source and connects it again. Its photos are the same.
// A folder that is removed and added again has the same photos, with their albums and
// tags. Its former rules do not come back by themselves.
func TestASourceThatIsConnectedAgain(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		sourceID := g.server
		if where != "" {
			sourceID = g.nextcloud
		}
		again := func(rules ...source.SelectionRule) {
			t.Helper()
			if err := g.sources.RevokeBinding(t.Context(), g.session, sourceID, "test"); err != nil {
				t.Fatal(err)
			}
			g.scan(t)
			g.wantPhotos(t, map[string]string{})
			var selection *source.SelectionDefinition
			if len(rules) > 0 {
				selection = &source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: "sensitive", Rules: rules}
			}
			var added string
			if where == "" {
				result, err := g.sources.CreateLocalBinding(t.Context(), g.session,
					source.CreateLocalBindingInput{LibraryID: g.library, RootID: "photos", RootPath: "/", Selection: selection}, "test")
				if err != nil {
					t.Fatal(err)
				}
				added = result.Binding.ID
			} else {
				result, err := g.sources.CreateGrant(t.Context(), g.session,
					source.CreateGrantInput{ConnectorAccountID: g.account, LibraryID: g.library, RootPath: cloudFolder, Selection: selection}, "test")
				if err != nil {
					t.Fatal(err)
				}
				added = result.Grant.ID
			}
			if added != sourceID {
				t.Fatalf("the folder %s is now %s", sourceID, added)
			}
			g.scan(t)
		}
		g.save(t, where+"folder/a.jpg", "a", 0)
		g.save(t, where+"camera/b.jpg", "b", 0)
		g.work(t)
		first := g.identities(t)
		all := map[string]string{where + "folder/a.jpg": "a", where + "camera/b.jpg": "b"}

		again()
		g.wantIdentities(t, "added again", first)
		g.wantPhotos(t, all)
		again(source.SelectionRule{Action: source.SelectionExclude, Matcher: "prefix", Pattern: "/camera"})
		g.wantPhotos(t, map[string]string{where + "folder/a.jpg": "a"})
		again()
		g.wantPhotos(t, all)
	})
}

// Somebody says what stays out while they add a folder. Nothing of that is ever
// imported, not even for a moment.
func TestAFolderThatIsAddedWithRules(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		g.save(t, where+"new/a.jpg", "a", 0)
		g.save(t, where+"new/camera/b.jpg", "b", 0)
		sourceID := g.server
		if where != "" {
			sourceID = g.nextcloud
		}
		if err := g.sources.RevokeBinding(t.Context(), g.session, sourceID, "test"); err != nil {
			t.Fatal(err)
		}
		add := func(rules ...source.SelectionRule) error {
			selection := &source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: "sensitive", Rules: rules}
			if where == "" {
				_, err := g.sources.CreateLocalBinding(t.Context(), g.session, source.CreateLocalBindingInput{
					LibraryID: g.library, RootID: "photos", RootPath: "/new", Selection: selection}, "test")
				return err
			}
			_, err := g.sources.CreateGrant(t.Context(), g.session, source.CreateGrantInput{
				ConnectorAccountID: g.account, LibraryID: g.library, RootPath: cloudFolder + "/new", Selection: selection}, "test")
			return err
		}
		if err := add(source.SelectionRule{Action: source.SelectionExclude, Matcher: "regex", Pattern: "("}); !errors.Is(err, source.ErrInvalidInput) {
			t.Fatalf("a rule that makes no sense was answered with %v", err)
		}
		if added := number(t, g, `SELECT count(*) FROM carlina.source_bindings WHERE state = 'active'`); added != 1 {
			t.Fatal("the folder was added without its rules")
		}
		if err := add(source.SelectionRule{Action: source.SelectionExclude, Matcher: "prefix", Pattern: "/camera"}); err != nil {
			t.Fatal(err)
		}
		g.work(t)
		g.wantPhotos(t, map[string]string{where + "new/a.jpg": "a"})
		if imported := number(t, g, `SELECT count(*) FROM carlina.assets`); imported != 1 {
			t.Fatalf("%d photos were imported", imported)
		}
	})
}

// The rules also hold for photos that are known from before.
func TestAFolderThatIsConnectedAgainWithRules(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:camera/b.jpg", "b", 0)
	g.work(t)
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.nextcloud, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.CreateGrant(t.Context(), g.session, source.CreateGrantInput{
		ConnectorAccountID: g.account, LibraryID: g.library, RootPath: cloudFolder,
		Selection: &source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: "sensitive",
			Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: "prefix", Pattern: "/camera"}}},
	}, "test"); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"cloud:a.jpg": "a"})
}

// Whoever only adds photos can leave folders out while they add one of their own, and add
// it again later. What is in the library after that is for others to say.
func TestAContributorAddsAFolderWithRules(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.save(t, "cloud:camera/b.jpg", "b", 0)
	g.work(t)
	g.exec(t, `UPDATE carlina.library_memberships SET role = 'contributor' WHERE library_id = $1::uuid AND user_id = $2::uuid`, g.library, g.session.User.ID)
	without := source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: "sensitive",
		Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: "prefix", Pattern: "/camera"}}}
	for _, test := range []struct {
		selection *source.SelectionDefinition
		want      map[string]string
	}{
		{&without, map[string]string{"cloud:a.jpg": "a"}},
		{nil, map[string]string{"cloud:a.jpg": "a", "cloud:camera/b.jpg": "b"}},
	} {
		if err := g.sources.RevokeBinding(t.Context(), g.session, g.nextcloud, "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := g.sources.CreateGrant(t.Context(), g.session, source.CreateGrantInput{
			ConnectorAccountID: g.account, LibraryID: g.library, RootPath: cloudFolder, Selection: test.selection}, "test"); err != nil {
			t.Fatal(err)
		}
		g.work(t)
		g.wantPhotos(t, test.want)
	}
	if _, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.nextcloud, source.CreateSelectionPolicyInput{Definition: without}, "test"); !errors.Is(err, source.ErrForbidden) {
		t.Errorf("a contributor chooses other folders later: %v", err)
	}
}

// Somebody else can use a Nextcloud account after it was disconnected. Until then it
// is taken, and what the one had stays theirs.
func TestANextcloudAccountForTheNextPerson(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:a.jpg", "a", 0)
	g.work(t)
	next := g.person(t, "next", "user", "contributor")
	connect := func(who identity.Session) (string, error) {
		t.Helper()
		return source.SignInForTest(t, g.pool, g.people, who)
	}
	disconnect := func(who identity.Session, accountID string) {
		t.Helper()
		if err := g.people.RevokeNextcloudConnector(t.Context(), who, accountID, "test"); err != nil {
			t.Fatal(err)
		}
	}
	addFolder := func(who identity.Session, accountID string) error {
		_, err := g.sources.CreateGrant(t.Context(), who, source.CreateGrantInput{
			ConnectorAccountID: accountID, LibraryID: g.library, RootPath: cloudFolder}, "test")
		return err
	}
	if _, err := connect(next); !errors.Is(err, identity.ErrConflict) {
		t.Fatalf("an account that somebody uses was connected by somebody else: %v", err)
	}
	g.wantPhotos(t, map[string]string{"cloud:a.jpg": "a"})

	disconnect(g.session, g.account)
	g.wantPhotos(t, map[string]string{})
	account, err := connect(next)
	if err != nil || account == g.account {
		t.Fatalf("the next person got the account %s, %v", account, err)
	}
	if err := addFolder(next, g.account); err == nil {
		t.Error("the next person can use the account of the one before")
	}
	g.wantPhotos(t, map[string]string{})
	if err := addFolder(next, account); err != nil {
		t.Fatal(err)
	}
	g.work(t)
	g.wantPhotos(t, map[string]string{"cloud:a.jpg": "a"})
	if _, err := connect(g.session); !errors.Is(err, identity.ErrConflict) {
		t.Fatalf("the first person took the account back: %v", err)
	}
	g.wantPhotos(t, map[string]string{"cloud:a.jpg": "a"})

	disconnect(next, account)
	if again, err := connect(g.session); err != nil || again != g.account {
		t.Fatalf("the first person got the account %s, %v, want %s", again, err, g.account)
	}
}

// Somebody deletes some files in Nextcloud, uploads others with their names and replaces
// these as well, all before the next scan. The uploaded photos were the last ones there.
func TestUploadsAreReplacedBeforeAScan(t *testing.T) {
	g := newGallery(t)
	names := []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg", "e.jpg", "f.jpg", "g.jpg", "h.jpg"}
	for _, name := range names {
		g.save(t, "cloud:folder/"+name, "first", 1)
	}
	g.scan(t)
	uploaded := map[string]string{}
	for _, name := range names {
		g.remove(t, "cloud:folder/"+name)
		g.save(t, "cloud:folder/"+name, "uploaded", 2)
		uploaded[cloudFolder+"/folder/"+name] = g.recordUpload(t, "/folder", name)
		g.remove(t, "cloud:folder/"+name)
		g.save(t, "cloud:folder/"+name, "written again", 3)
	}
	g.scan(t)
	rows, _ := g.pool.Query(t.Context(), `
		SELECT path, source_object_id::text FROM carlina.source_objects WHERE source_binding_id = $1::uuid AND state = 'active'`, g.nextcloud)
	found := map[string]string{}
	var place, id string
	if _, err := pgx.ForEachRow(rows, []any{&place, &id}, func() error { found[place] = id; return nil }); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(found, uploaded) {
		t.Errorf("the photos are %v, want those that were uploaded: %v", found, uploaded)
	}
}
