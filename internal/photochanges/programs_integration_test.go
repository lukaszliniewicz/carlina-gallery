//go:build integration

package photochanges_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// undo takes back a change of a program, as the page does for its person.
func (f *fixture) undo(id string) (photochanges.Result, error) {
	f.Helper()
	change, err := changelist.New(f.pool).Find(f.Context(), changelog.Actor{UserID: f.UserID}, id)
	if err != nil {
		return photochanges.Result{}, err
	}
	return f.service.TakeBack(f.Context(), f.owner, change, func(photochanges.Progress) {})
}

// logged returns the only entry of the log with some ID.
func (f *fixture) logged(id string) changelist.Change {
	f.Helper()
	page, err := changelist.New(f.pool).Page(f.Context(), changelog.Actor{UserID: f.UserID}, "")
	if err != nil {
		f.Fatal(err)
	}
	index := slices.IndexFunc(page.Changes, func(change changelist.Change) bool { return change.ID == id })
	if index < 0 {
		f.Fatalf("%q is not in the log", id)
	}
	return page.Changes[index]
}

func TestAPersonTakesBackWhatAProgramHasChanged(t *testing.T) {
	f := open(t)
	ids, tag := f.differentPhotos()
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	album, err := albums.NewRepository(f.pool).Create(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	f.apply(f.owner, `{"add_to_album":"`+album+`"}`, ids[3], ids[1], ids[2])
	for _, change := range []string{
		`{"favourite":true}`, `{"rating":5}`, `{"rating":null}`,
		`{"add_tags":["Dog"]}`, `{"add_tags":["` + tag["Sea"] + `","Wind","Boat"]}`, `{"remove_tags":["sea"]}`, `{"remove_tags":["` + tag["Dog"] + `","Boat"]}`,
		`{"add_to_album":"` + album + `"}`, `{"remove_from_album":"` + album + `"}`,
		`{"taken":{"at":"2001-02-03T04:05"}}`, `{"taken":{"at":"2001-02-03","offset":60}}`, `{"taken":{"shift_minutes":-90}}`, `{"taken":{"shift_minutes":2880}}`, `{"taken":null}`,
		`{"location":{"latitude":50.1,"longitude":20.123456789}}`, `{"location":{"place":11}}`, `{"location":{"none":true}}`, `{"location":null}`,
		`{"caption":"Sea <3 & sun"}`, `{"caption":null}`, `{"text":""}`, `{"text":null}`, `{"landmarks":["Tower","Bridge"]}`, `{"landmarks":[]}`, `{"landmarks":null}`,
		`{"trash":true}`,
	} {
		before := f.everything(ids...)
		result := f.apply(program, change, ids...)
		if result.ID == "" || result.Undo != nil || result.Changed == 0 {
			t.Errorf("%s: %+v", change, result)
			continue
		}
		entry := f.logged(result.ID)
		var asked, noted any
		if err := errors.Join(json.Unmarshal([]byte(change), &asked), json.Unmarshal(entry.Change, &noted)); err != nil || fmt.Sprint(asked) != fmt.Sprint(noted) {
			t.Errorf("%s is %s in the log", change, entry.Change)
		}
		if entry.Program.Name != "Claude" || entry.Photos != result.Changed || entry.Undo != "possible" || len(entry.Sample) != min(3, result.Changed) {
			t.Errorf("%s: %+v", change, entry)
		}
		if back, err := f.undo(result.ID); err != nil || back.Changed != result.Changed || back.RefusedTotal != 0 || back.ID != "" {
			t.Errorf("%s taken back: %+v, %v", change, back, err)
		}
		f.sameAs(change+" taken back", before)
		if entry := f.logged(result.ID); entry.Undo != "done" {
			t.Errorf("%s: the undo is %s", change, entry.Undo)
		}
		if _, err := f.undo(result.ID); !errors.Is(err, changelog.ErrChangedSince) {
			t.Errorf("%s taken back twice: %v", change, err)
		}
	}
	testsupport.CheckPhotoTags(t, f.pool)
}

// Somebody has changed one of the photos after the program. That stays, and the
// others are as they were.
func TestWhatAPersonHasChangedSinceStays(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	repository := albums.NewRepository(f.pool)
	album, err := repository.Create(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	for index, test := range []struct {
		// before is what the person has done before the program, and since what they do
		// afterwards.
		before, change, since string
		// newer says that the photo is refused. Otherwise there is nothing to take back.
		newer bool
	}{
		{`{"rating":2}`, `{"rating":5}`, `{"rating":3}`, true},
		{`{"favourite":false}`, `{"favourite":true}`, `{"favourite":false}`, false},
		{`{"caption":"Sea"}`, `{"caption":"A beach"}`, `{"caption":"Our beach"}`, true},
		{`{"caption":null}`, `{"caption":"A beach"}`, `{"caption":""}`, true},
		{`{"text":null}`, `{"text":"Fish market"}`, `{"text":""}`, true},
		{`{"landmarks":["Tower"]}`, `{"landmarks":["Tower","Bridge"]}`, `{"landmarks":["Bridge"]}`, true},
		{`{"taken":null}`, `{"taken":{"at":"2001-02-03T04:05"}}`, `{"taken":{"at":"2001-02-03T04:06"}}`, true},
		{`{"taken":null}`, `{"taken":{"at":"2001-02-03T04:05"}}`, `{"taken":{"at":"2001-02-03T04:05","offset":60}}`, true},
		{`{"taken":{"at":"2001-02-03T04:05"}}`, `{"taken":{"shift_minutes":60}}`, `{"taken":{"at":"1999-01-01"}}`, true},
		{`{"location":{"latitude":1,"longitude":2}}`, `{"location":{"latitude":3,"longitude":4}}`, `{"location":{"none":true}}`, true},
		{`{"location":null}`, `{"location":{"none":true}}`, `{"location":{"latitude":3,"longitude":4}}`, true},
		{`{"add_tags":["Sea"]}`, `{"add_tags":["Dog","Boat"]}`, `{"remove_tags":["Dog","Boat"]}`, false},
		{`{"add_tags":["Sea"]}`, `{"remove_tags":["Sea"]}`, `{"add_tags":["Sea"]}`, false},
		{`{"add_to_album":"` + album + `"}`, `{"remove_from_album":"` + album + `"}`, `{"add_to_album":"` + album + `"}`, false},
	} {
		var ids []string
		for number := range 3 {
			ids = append(ids, f.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(index, " ", number, ".jpg")}).AssetID)
		}
		f.apply(f.owner, test.before, ids...)
		before := f.everything(ids[:2]...)
		done := f.apply(program, test.change, ids...)
		f.apply(f.owner, test.since, ids[2])
		since := f.everything(ids[2])
		result, err := f.undo(done.ID)
		refused := 0
		if test.newer {
			refused = 1
		}
		if err != nil || result.Changed != 2 || result.RefusedTotal != refused || result.Unchanged != 1-refused {
			t.Errorf("%s: %+v, %v", test.change, result, err)
		}
		if test.newer && (len(result.Refused) != 1 || result.Refused[0] != photochanges.Refusal{ID: ids[2], Reason: photochanges.ChangedSince}) {
			t.Errorf("%s: %+v", test.change, result.Refused)
		}
		f.sameAs(test.change+" without a change since then", before)
		f.sameAs(test.change+", and then "+test.since, since)

		// If that is so for all of them, nothing happens, and the way back stays.
		done = f.apply(program, test.change, ids[:2]...)
		f.apply(f.owner, test.since, ids[:2]...)
		since = f.everything(ids...)
		_, err = f.undo(done.ID)
		if want := map[bool]string{true: "possible", false: "done"}[test.newer]; test.newer != errors.Is(err, changelog.ErrChangedSince) || f.logged(done.ID).Undo != want {
			t.Errorf("%s, and then all of them %s: %v", test.change, test.since, err)
		}
		f.sameAs(test.change+", and then all of them "+test.since, since)
	}

	photo := f.AddPhoto(t, testsupport.Original{}).AssetID
	added := f.apply(program, `{"add_to_album":"`+album+`"}`, photo)
	if err := repository.Delete(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, album); err != nil {
		t.Fatal(err)
	}
	if _, err := f.undo(added.ID); !errors.Is(err, changelog.ErrChangedSince) {
		t.Errorf("the album is gone: %v", err)
	}
}

// Somebody clicks twice, or goes on with an undo that ended half-way. What the person has
// chosen in between can look like what the program has made, and stays.
func TestNothingIsTakenBackTwice(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	one, two := f.AddPhoto(t, testsupport.Original{Name: "one.jpg"}).AssetID, f.AddPhoto(t, testsupport.Original{Name: "two.jpg"}).AssetID
	find := func(id string) changelog.Entry {
		t.Helper()
		change, err := changelist.New(f.pool).Find(t.Context(), changelog.Actor{UserID: f.UserID}, id)
		if err != nil {
			t.Fatal(err)
		}
		return change
	}

	change := find(f.apply(program, `{"favourite":true}`, one, two).ID)
	if _, err := f.service.TakeBack(t.Context(), f.owner, change, func(photochanges.Progress) {}); err != nil {
		t.Fatal(err)
	}
	f.apply(f.owner, `{"favourite":true}`, one)
	chosen := f.everything(one, two)
	if back, err := f.service.TakeBack(t.Context(), f.owner, change, func(photochanges.Progress) {}); !errors.Is(err, changelog.ErrChangedSince) {
		t.Errorf("the second of two requests: %+v, %v", back, err)
	}
	f.sameAs("the second of two requests", chosen)

	f.apply(f.owner, `{"add_tags":["Sea"]}`, one, two)
	f.apply(f.owner, `{"add_tags":["Dog"]}`, two)
	before := f.everything(two)
	removed := f.apply(program, `{"remove_tags":["Sea","Dog"]}`, one, two)
	if change = find(removed.ID); len(change.Undo) != 2 || !slices.Equal(change.Undo[0].Photos, []string{one}) {
		t.Fatalf("the steps are %+v", change.Undo)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	half, err := f.service.TakeBack(ctx, f.owner, change, func(progress photochanges.Progress) {
		if progress.Changed {
			stop()
		}
	})
	if err != nil || half.Changed != 1 || half.RefusedTotal != 1 || f.logged(removed.ID).Undo != "possible" {
		t.Fatalf("half of it: %+v, %v", half, err)
	}
	f.apply(f.owner, `{"remove_tags":["Sea"]}`, one)
	chosen = f.everything(one)
	if rest, err := f.undo(removed.ID); err != nil || rest.Changed != 1 || rest.Unchanged != 0 || f.logged(removed.ID).Undo != "done" {
		t.Errorf("the rest: %+v, %v", rest, err)
	}
	f.sameAs("the rest", before)
	f.sameAs("what was taken back already", chosen)
}

// A program works on the same photos several times. The latest change goes first.
func TestSeveralChangesLeadBackOneAfterTheOther(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	photo := f.AddPhoto(t, testsupport.Original{}).AssetID
	states := []map[string]string{f.everything(photo)}
	var changes []string
	for _, change := range []string{`{"taken":{"at":"2001-02-03T04:05"}}`, `{"taken":{"shift_minutes":60}}`, `{"taken":{"shift_minutes":60}}`, `{"taken":{"at":"2001-02-03"}}`} {
		changes = append(changes, f.apply(program, change, photo).ID)
		states = append(states, f.everything(photo))
	}
	if _, err := f.undo(changes[1]); !errors.Is(err, changelog.ErrChangedSince) {
		t.Errorf("one in the middle: %v", err)
	}
	for index, id := range slices.Backward(changes) {
		if _, err := f.undo(id); err != nil {
			t.Errorf("number %d: %v", index, err)
		}
		f.sameAs(fmt.Sprint("without number ", index), states[index])
	}
}

// A photo has one tag for what it is. The program chooses another one. Then the
// person chooses a third one for one of the photos, and none for the last.
func TestAProgramReplacesATagThatExcludesOthers(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	kinds := strings.Split(f.query(`
		SELECT string_agg(label, ',' ORDER BY label) FROM carlina.active_tags WHERE facet = 'media' AND cardinality(ancestors) = 1`), ",")
	one, other, last := f.AddPhoto(t, testsupport.Original{Name: "one.jpg"}).AssetID, f.AddPhoto(t, testsupport.Original{Name: "other.jpg"}).AssetID,
		f.AddPhoto(t, testsupport.Original{Name: "last.jpg"}).AssetID
	f.apply(f.owner, `{"add_tags":["`+kinds[0]+`"]}`, one, other, last)
	before := f.everything(one)
	result := f.apply(program, `{"add_tags":["`+kinds[1]+`"]}`, one, other, last)
	f.apply(f.owner, `{"add_tags":["`+kinds[2]+`"]}`, other)
	f.apply(f.owner, `{"remove_tags":["`+kinds[1]+`"]}`, last)
	since := f.everything(other, last)
	if back, err := f.undo(result.ID); err != nil || back.Changed != 1 {
		t.Errorf("taken back: %+v, %v", back, err)
	}
	f.sameAs("only the program has chosen", before)
	f.sameAs("the person has chosen since", since)

	result = f.apply(program, `{"remove_tags":["`+kinds[0]+`","`+kinds[2]+`"]}`, one, other)
	f.apply(f.owner, `{"add_tags":["`+kinds[1]+`"]}`, other)
	since = f.everything(other)
	if back, err := f.undo(result.ID); err != nil || back.Changed != 1 {
		t.Errorf("a tag that the program has removed: %+v, %v", back, err)
	}
	f.sameAs("only the program has removed one", before)
	f.sameAs("the person has chosen another one since", since)
}

// An AI service has seen the same as a program since then.
func TestATagOfAnAIServiceStays(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	f.apply(f.owner, `{"add_tags":["Sea"]}`, f.AddPhoto(t, testsupport.Original{Name: "other.jpg"}).AssetID)
	photo := f.AddPhoto(t, testsupport.Original{}).AssetID
	added := f.apply(program, `{"add_tags":["Sea"]}`, photo)
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, shown, model, tag_ids)
		SELECT asset_id, current_revision_id, 'tags', TRUE, 'example', ARRAY(SELECT node_id FROM carlina.active_tags WHERE label = 'Sea')
		FROM carlina.assets WHERE asset_id = $1::uuid`, photo)
	if _, err := f.undo(added.ID); err != nil {
		t.Fatal(err)
	}
	if now := f.everything(photo)[photo]; !strings.Contains(now, "tags Sea of ai") || !strings.Contains(now, "own \n") || !strings.Contains(now, "hidden \n") {
		t.Errorf("the photo is\n%s", now)
	}
}

// The file of a photo has got a keyword since then that is called like the tag.
func TestAKeywordOfTheFileStays(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	photo := f.AddPhoto(t, testsupport.Original{})
	added := f.apply(program, `{"add_tags":["Sea"]}`, photo.AssetID)
	testsupport.Exec(t, f.pool, `
		WITH keyword AS (
			INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors) VALUES (md5('SEA')::uuid, $1::uuid, '{SEA}', '{}') RETURNING keyword_id
		)
		INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id) SELECT $2::uuid, keyword_id, $1::uuid FROM keyword`, f.LibraryID, photo.RevisionID)
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.photo_tags (asset_id, tag_id, origin) SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now ON CONFLICT DO NOTHING`)
	if _, err := f.undo(added.ID); err != nil {
		t.Fatal(err)
	}
	if now := f.everything(photo.AssetID)[photo.AssetID]; !strings.Contains(now, "tags SEA of file") || !strings.Contains(now, "own \n") || !strings.Contains(now, "hidden \n") {
		t.Errorf("the photo is\n%s", now)
	}
}

// There is no change without an entry, and no entry without a change, also if
// something goes wrong between two batches.
func TestAChangeAndItsEntryBelongTogether(t *testing.T) {
	f := open(t)
	program := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Claude"))
	var ids []string
	for number := range 60 { // the trash takes 50 at a time
		ids = append(ids, f.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(number, ".jpg")}).AssetID)
	}
	entries := func() string { return f.query(`SELECT count(*)::text FROM carlina.change_log`) }
	before := f.everything(ids...)
	testsupport.Exec(t, f.pool, `ALTER TABLE carlina.change_log_undo ADD CONSTRAINT broken CHECK (step < 0)`)
	for _, change := range []string{`{"rating":5}`, `{"trash":true}`} {
		if result, err := f.try(program, change, ids...); err == nil {
			t.Errorf("%s without an entry: %+v", change, result)
		}
	}
	f.sameAs("no entry was possible", before)
	if entries() != "0" {
		t.Error("the log has a change that has not happened")
	}
	testsupport.Exec(t, f.pool, `ALTER TABLE carlina.change_log_undo DROP CONSTRAINT broken`)

	if result := f.apply(program, `{"rating":null}`, ids...); result.ID != "" || result.Unchanged != 60 || entries() != "0" {
		t.Errorf("nothing has changed: %+v, %s entries", result, entries())
	}

	// Somebody takes the key back after the first batch.
	change, err := photochanges.Parse([]byte(`{"trash":true}`))
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.service.Apply(t.Context(), program, photolist.Which{Photos: ids}, change, func(progress photochanges.Progress) {
		if progress.Changed {
			testsupport.Exec(t, f.pool, `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'disconnected' WHERE session_id = $1::uuid`, program.SessionID)
		}
	})
	if err != nil || result.Changed != 50 || result.RefusedTotal != 10 || result.Refused[0].Reason != photochanges.Busy {
		t.Fatalf("the key has ended: %+v, %v", result, err)
	}
	if entry := f.logged(result.ID); entry.Photos != 50 || entry.Refused != 10 || entry.Undo != "possible" {
		t.Errorf("the entry is %+v", entry)
	}
	if _, err := f.try(program, `{"rating":5}`, ids...); !errors.Is(err, photochanges.ErrSignedOut) || entries() != "1" {
		t.Errorf("without a key: %v, %s entries", err, entries())
	}
	half, err := changelist.New(f.pool).Find(t.Context(), changelog.Actor{UserID: f.UserID}, result.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.TakeBack(t.Context(), program, half, func(photochanges.Progress) {}); !errors.Is(err, photochanges.ErrSignedOut) {
		t.Errorf("an undo without a key: %v", err)
	}
	if back, err := f.undo(result.ID); err != nil || back.Changed != 50 {
		t.Errorf("taken back: %+v, %v", back, err)
	}
	f.sameAs("the trash taken back", before)

	// The process ends after the first batch of an undo. Somebody goes on with the rest.
	other := photochanges.Actor(f.ConnectProgram(t, f.UserID, "Another"))
	trashed := f.apply(other, `{"trash":true}`, ids...)
	half, err = changelist.New(f.pool).Find(t.Context(), changelog.Actor{UserID: f.UserID}, trashed.ID)
	if err != nil || len(half.Undo) != 2 {
		t.Fatalf("%d steps, %v", len(half.Undo), err)
	}
	f.apply(f.owner, `{"restore":true}`, half.Undo[0].Photos...)
	if back, err := f.undo(trashed.ID); err != nil || back.Changed != 10 || back.Unchanged != 50 || f.logged(trashed.ID).Undo != "done" {
		t.Errorf("the rest: %+v, %v", back, err)
	}
	f.sameAs("the trash taken back in two parts", before)
}
