//go:build integration

package photochanges_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func (f *fixture) claimMove() jobs.Job {
	f.Helper()
	job, found, err := f.jobs.ClaimKind(f.Context(), "source", "source.mutation", "test")
	if err != nil || !found {
		f.Fatalf("no move is waiting: %v", err)
	}
	return job
}

func TestTheTrashAndTheWayBack(t *testing.T) {
	f := open(t)
	kept := f.AddPhoto(t, testsupport.Original{Name: "kept.jpg"}).AssetID
	folder := f.AddFolderPhoto(t, testsupport.Original{Name: "folder.jpg", SHA256: strings.Repeat("a", 64)}).AssetID
	is := func(want string) {
		t.Helper()
		if state := f.query(`SELECT state FROM carlina.assets WHERE asset_id = $1::uuid`, kept); state != want {
			t.Fatalf("the photo is %s, want %s", state, want)
		}
	}

	result := f.apply(f.owner, `{"trash":true}`, kept, folder)
	if result.Changed != 1 || !result.Pending || !slices.Equal(result.Refused, []photochanges.Refusal{{ID: folder, Reason: photochanges.ReadOnly}}) {
		t.Fatalf("%+v", result)
	}
	if again := f.apply(f.owner, `{"trash":true}`, kept); again.Unchanged != 1 || again.Pending {
		t.Errorf("twice: %+v", again)
	}
	if other := f.apply(f.owner, `{"rating":3}`, kept); other.RefusedTotal != 1 || other.Refused[0].Reason != photochanges.Gone {
		t.Errorf("a photo in the trash is changed: %+v", other)
	}

	// A worker has begun, so the way back waits for it.
	job := f.claimMove()
	finished := make(chan error)
	go func() {
		time.Sleep(600 * time.Millisecond)
		finished <- f.moves.ProcessSourceMutation(t.Context(), job)
	}()
	back := f.apply(f.owner, string(result.Undo[0].Change), result.Undo[0].Photos...)
	if err := <-finished; err != nil || back.Changed != 1 || !back.Pending {
		t.Fatalf("the way back: %+v, %v", back, err)
	}
	is("restore_pending")
	if err := f.moves.ProcessSourceMutation(t.Context(), f.claimMove()); err != nil {
		t.Fatal(err)
	}
	is("active")

	// This worker does not come to an end.
	f.apply(f.owner, `{"trash":true}`, kept)
	f.claimMove()
	if busy := f.apply(f.owner, `{"restore":true}`, kept); busy.Changed != 0 || busy.Undo != nil || !slices.Equal(busy.Refused, []photochanges.Refusal{{ID: kept, Reason: photochanges.Busy}}) {
		t.Errorf("busy: %+v", busy)
	}
	is("trash_pending")

	// Whoever wants a photo back while it is being deleted for good is told that it is gone.
	f.SetTrashed(t, kept, true)
	testsupport.Change(t, f.pool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE carlina.assets SET state = 'purge_pending' WHERE asset_id = $1::uuid`, kept)
		}
		return err
	})
	if late := f.apply(f.owner, `{"restore":true}`, kept); !slices.Equal(late.Refused, []photochanges.Refusal{{ID: kept, Reason: photochanges.Gone}}) {
		t.Errorf("being deleted for good: %+v", late)
	}
}

// An administrator can let the gallery change a folder. Then its photos are like those
// that the gallery keeps, but a contributor may only delete what they have added.
func TestPhotosInAFolderThatMayChange(t *testing.T) {
	f := open(t)
	photo := f.AddFolderPhoto(t, testsupport.Original{Name: "folder.jpg", SHA256: strings.Repeat("a", 64)}).AssetID
	f.query(`UPDATE carlina.source_bindings SET may_change = TRUE RETURNING ''`)
	contributor := photochanges.Actor(f.SignIn(t, f.AddMember(t, "contributor", "contributor")))
	manager := photochanges.Actor(f.SignIn(t, f.AddMember(t, "manager", "manager")))
	if result := f.apply(contributor, `{"trash":true}`, photo); !slices.Equal(result.Refused, []photochanges.Refusal{{ID: photo, Reason: photochanges.NotYours}}) {
		t.Errorf("a contributor deletes the photo of somebody else: %+v", result)
	}
	result := f.apply(manager, `{"trash":true}`, photo)
	if result.Changed != 1 || !result.Pending {
		t.Fatalf("a manager: %+v", result)
	}
	// No worker has begun, so the file has not moved.
	if back := f.apply(manager, string(result.Undo[0].Change), result.Undo[0].Photos...); back.Changed != 1 || back.Pending {
		t.Errorf("the way back: %+v", back)
	}
	if state := f.query(`SELECT photo.state || ' ' || file.mutation_state FROM carlina.assets AS photo, carlina.source_objects AS file`); state != "active active" {
		t.Errorf("the photo and its file are %s", state)
	}
	if again := f.apply(manager, `{"trash":true}`, photo); again.Changed != 1 {
		t.Errorf("once more: %+v", again)
	}
}

// Somebody who has just restored photos goes on working with them, while a worker
// still has to move the files.
func TestPhotosOnTheirWayBackCanBeChanged(t *testing.T) {
	f := open(t)
	ids, _ := f.differentPhotos()
	album, err := albums.NewRepository(f.pool).Create(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	change := func(change string, photos ...string) {
		t.Helper()
		if result := f.apply(f.owner, change, photos...); result.Changed != len(photos) {
			t.Errorf("%s: %+v", change, result)
		}
	}
	moveAll := func(photos []string) {
		t.Helper()
		for range photos {
			if err := f.moves.ProcessSourceMutation(t.Context(), f.claimMove()); err != nil {
				t.Fatal(err)
			}
		}
	}
	onlyTheStateIsDifferent := func(what string, before map[string]string) {
		t.Helper()
		for id, text := range before {
			before[id] = strings.Replace(text, "restore_pending", "active", 1)
		}
		f.sameAs(what, before)
	}

	change(`{"trash":true}`, ids...)
	moveAll(ids)
	change(`{"restore":true}`, ids...)
	for _, now := range []string{
		`{"add_tags":["Wind"]}`, `{"taken":{"at":"2001-02-03T04:05"}}`, `{"taken":{"shift_minutes":60}}`, `{"location":{"latitude":50,"longitude":20}}`,
		`{"add_to_album":"` + album + `"}`, `{"caption":"Back again"}`, `{"text":"Ahoy, sailor"}`, `{"landmarks":["Bridge"]}`,
	} {
		change(now, ids...)
	}
	change(`{"favourite":true}`, ids[:2]...) // the third one has a heart already
	change(`{"rating":2}`, ids...)
	change(`{"remove_tags":["Wind"]}`, ids[0])
	change(`{"remove_tags":["Boat"]}`, ids[1], ids[3])
	change(`{"remove_from_album":"`+album+`"}`, ids[0])
	change(`{"favourite":false}`, ids[0])
	if number := f.query(`SELECT count(*)::text FROM carlina.assets WHERE state = 'restore_pending'`); number != "4" {
		t.Errorf("%s photos are on their way back", number)
	}
	before := f.everything(ids...)
	moveAll(ids)
	onlyTheStateIsDifferent("back from the trash", before)
}
