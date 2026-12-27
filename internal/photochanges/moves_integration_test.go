//go:build integration

package photochanges_test

import (
	"slices"
	"strings"
	"testing"
	"time"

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
	if other := f.apply(f.owner, `{"rating":3}`, kept); other.RefusedTotal != 1 || other.Refused[0].Reason != photochanges.Busy {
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
