//go:build integration

package photochanges_test

import (
	"slices"
	"strings"
	"testing"
	"time"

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
	// Nobody moves the file, and a change does not wait for ever.
	if other := f.apply(f.owner, `{"caption":"Back"}`, kept); other.RefusedTotal != 1 || other.Refused[0].Reason != photochanges.Busy {
		t.Errorf("a photo on its way back is changed: %+v", other)
	}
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
}

// Somebody who has just restored photos goes on working with them, while a worker
// still has to move the files.
func TestPhotosOnTheirWayBackCanBeChanged(t *testing.T) {
	f := open(t)
	ids, _ := f.differentPhotos()
	album, err := albums.NewRepository(f.pool).Create(t.Context(), albums.Actor{UserID: f.UserID}, albums.New{Name: "Holiday", Library: f.LibraryID})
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
		`{"add_to_album":"` + album + `"}`,
	} {
		change(now, ids...)
	}
	change(`{"favourite":true}`, ids[:2]...) // the third one has a heart already
	change(`{"rating":2}`, ids...)
	change(`{"remove_tags":["Wind"]}`, ids[0])
	change(`{"remove_from_album":"`+album+`"}`, ids[0])
	change(`{"favourite":false}`, ids[0])
	if number := f.query(`SELECT count(*)::text FROM carlina.assets WHERE state = 'restore_pending'`); number != "4" {
		t.Errorf("%s photos are on their way back", number)
	}
	before := f.everything(ids...)
	moveAll(ids)
	onlyTheStateIsDifferent("back from the trash", before)

	// The database takes these only for a photo that has arrived, so they wait.
	photo := ids[3]
	for _, later := range []string{`{"library_favourite":false}`, `{"caption":"Back again"}`, `{"remove_tags":["Boat"]}`} {
		change(`{"trash":true}`, photo)
		moveAll(ids[:1])
		change(`{"restore":true}`, photo)
		before := f.everything(photo)
		job, finished := f.claimMove(), make(chan error)
		go func() {
			time.Sleep(400 * time.Millisecond)
			finished <- f.moves.ProcessSourceMutation(t.Context(), job)
		}()
		result := f.apply(f.owner, later, photo)
		if err := <-finished; err != nil || result.Changed != 1 || result.RefusedTotal != 0 {
			t.Errorf("%s: %+v, %v", later, result, err)
		}
		f.takeBack(f.owner, result.Undo)
		onlyTheStateIsDifferent(later+" taken back", before)
	}
}
