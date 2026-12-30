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
	for _, text := range []string{``, `{"trashed":false}`, `{"any":[{"trashed":true},{"name":"kept"}]}`} {
		if _, err := repository.Page(t.Context(), gallery.UserID, photolist.Query{Selection: selection(t, text), Sort: "trashed", Limit: 1}); err == nil {
			t.Errorf("%q: photos outside the trash have its order", text)
		}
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

// The deletion can fail, so the photo is there until the file is gone.
func TestAPhotoIsInTheTrashUntilItIsDeletedForGood(t *testing.T) {
	pool, gallery := openGallery(t)
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "last.jpg"})
	gallery.SetTrashed(t, photo.AssetID, true)
	testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		for _, statement := range []string{
			`SET LOCAL session_replication_role = replica`, `UPDATE carlina.assets SET state = 'purge_pending'`, `UPDATE carlina.blobs SET state = 'purge_pending'`,
		} {
			if _, err := tx.Exec(ctx, statement); err != nil {
				return err
			}
		}
		return nil
	})
	testsupport.Relist(t, pool, photo.AssetID)
	trash := selection(t, `{"trashed":true}`)
	months, err := photolist.New(pool).Months(t.Context(), gallery.UserID, trash, "trashed")
	if err != nil || len(months.Months) != 1 || months.Months[0].Photos != 1 {
		t.Errorf("months %+v, %v", months, err)
	}
	if page := walk(t, pool, gallery.UserID, photolist.Query{Selection: trash, Sort: "trashed", Limit: 5}); !slices.Equal(ids(page), []string{photo.AssetID}) {
		t.Errorf("the trash has %+v", page)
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

// Nextcloud answers after the person has gone on. What went wrong is there for the
// one who moved the photo, until somebody moves it again.
func TestWhatBecameOfMovedPhotos(t *testing.T) {
	pool, gallery := openGallery(t)
	repository := photolist.New(pool)
	other := gallery.AddMember(t, "other", "contributor")
	sessions := map[string]testsupport.Session{gallery.UserID: gallery.SignIn(t, gallery.UserID), other: gallery.SignIn(t, other)}
	// moved writes what a finished move leaves behind. Without a failure it goes on.
	moved := func(photo testsupport.Photo, userID, operation, failure string, daysAgo int) string {
		t.Helper()
		state := map[string]string{"trash": "trash_pending", "restore": "restore_pending", "trash failed": "active", "restore failed": "trashed"}
		now := state[operation]
		if failure != "" {
			now = state[operation+" failed"]
		}
		testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				WITH move AS (
					INSERT INTO carlina.source_mutation_intents (asset_id, library_id, observed_revision_id, execution_generation, operation, target_kind,
						created_by_user_id, created_by_session_id, request_id, created_at)
					VALUES ($1::uuid, $2::uuid, $3::uuid, 1, $4, 'managed_original', $5::uuid, $6::uuid, 'test', now() - make_interval(days => $9))
					RETURNING mutation_id
				), event AS (
					INSERT INTO carlina.asset_lifecycle_events (asset_id, library_id, mutation_id, generation, operation, transition, from_state, to_state,
						observed_revision_id, failure_code, created_at)
					SELECT $1::uuid, $2::uuid, mutation_id, 2, $4, 'rolled_back', $4 || '_pending', $7, $3::uuid, $8, now() - make_interval(days => $9)
					FROM move WHERE $8 <> ''
				)
				UPDATE carlina.assets SET state = $7, lifecycle_mutation_id = (SELECT mutation_id FROM move), trashed_at = CASE WHEN $7 <> 'active' THEN now() END
				WHERE asset_id = $1::uuid`, photo.AssetID, gallery.LibraryID, photo.RevisionID, operation, userID, sessions[userID].SessionID, now, failure, daysAgo)
			return err
		})
		testsupport.Relist(t, pool, photo.AssetID)
		return photo.AssetID
	}
	move := func(name, userID, operation, failure string, daysAgo int) string {
		t.Helper()
		return moved(gallery.AddPhoto(t, testsupport.Original{Name: name}), userID, operation, failure, daysAgo)
	}
	move("on its way.jpg", gallery.UserID, "trash", "", 0)
	move("on its way back.jpg", gallery.UserID, "restore", "", 0)
	move("of somebody else.jpg", other, "trash", "source.refused", 0)
	move("taken back.jpg", gallery.UserID, "trash", "source.cancelled", 0)
	move("long ago.jpg", gallery.UserID, "trash", "source.refused", 8)
	move("refused.jpg", gallery.UserID, "trash", "source.refused", 1)
	move("busy.jpg", gallery.UserID, "restore", "source.busy", 2)
	move("no right.jpg", gallery.UserID, "trash", "source.authority_lost", 3)
	unknown := move("unknown.jpg", gallery.UserID, "trash", "source.outcome_unknown", 4)
	move("no trash.jpg", gallery.UserID, "trash", "source.no_trash", 5)
	move("broken.jpg", gallery.UserID, "trash", "source.execution_failed", 6)

	expect := func(what string, pending int, want ...string) {
		t.Helper()
		moves, err := repository.Moves(t.Context(), gallery.UserID)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, problem := range moves.Problems {
			got = append(got, problem.Photo.Name+" "+problem.Tried+" "+problem.Reason)
		}
		if moves.Pending != pending || !slices.Equal(got, want) {
			t.Errorf("%s: %d pending, %q, want %d, %q", what, moves.Pending, got, pending, want)
		}
	}
	all := []string{"refused.jpg trash refused", "busy.jpg restore busy", "no right.jpg trash not_allowed", "unknown.jpg trash unknown", "no trash.jpg trash no_trash", "broken.jpg trash failed"}
	expect("everything", 2, all...)
	// The photo is moved once more, and this time it arrives.
	testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE carlina.assets SET lifecycle_mutation_id = gen_random_uuid() WHERE asset_id = $1::uuid`, unknown)
		}
		return err
	})
	expect("moved again", 2, slices.Delete(slices.Clone(all), 3, 4)...)
	// Many newer ones of a source that is gone by now do not take the place of those.
	for range 100 {
		moved(gallery.AddFolderPhoto(t, testsupport.Original{Name: "gone.jpg"}), gallery.UserID, "trash", "source.refused", 0)
	}
	testsupport.Exec(t, pool, `UPDATE carlina.source_bindings SET state = 'revoked'`)
	expect("a source is gone", 2, slices.Delete(slices.Clone(all), 3, 4)...)
	testsupport.Exec(t, pool, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, gallery.UserID)
	expect("the person has left", 0)
}
