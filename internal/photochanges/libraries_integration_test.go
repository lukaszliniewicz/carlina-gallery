//go:build integration

package photochanges_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// A person can have two libraries, each with its own tags and its own albums.
func TestPhotosOfTwoLibraries(t *testing.T) {
	f := open(t)
	second := testsupport.NewGallery(t, f.pool, "second")
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by) VALUES ($1::uuid, $2::uuid, 'contributor', $2::uuid)`, second.LibraryID, f.UserID)
	here, there := f.AddPhoto(t, testsupport.Original{Name: "here.jpg"}).AssetID, second.AddPhoto(t, testsupport.Original{Name: "there.jpg"}).AssetID
	both := []string{here, there}

	// A contributor cannot add to the tags of the library.
	result := f.apply(f.owner, `{"add_tags":["Sea"]}`, both...)
	if result.Changed != 1 || !slices.Equal(result.Refused, []photochanges.Refusal{{ID: there, Reason: photochanges.NewTag}}) {
		t.Fatalf("a new tag: %+v", result)
	}
	f.apply(photochanges.Actor(second.SignIn(t, second.UserID)), `{"add_tags":["sea"]}`, there)
	tag := f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = 'Sea'`)
	if result := f.apply(f.owner, `{"remove_tags":["`+tag+`"]}`, both...); result.Changed != 2 {
		t.Errorf("a tag stands for its name in the other library: %+v", result)
	}
	if result := f.apply(f.owner, `{"add_tags":["`+tag+`"]}`, both...); result.Changed != 2 || len(result.Undo) != 2 {
		t.Errorf("each library has its own tag: %+v", result)
	}

	album, err := albums.NewRepository(f.pool).Create(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	if result := f.apply(f.owner, `{"add_to_album":"`+album+`"}`, both...); result.Changed != 1 || !slices.Equal(result.Refused, []photochanges.Refusal{{ID: there, Reason: photochanges.OtherLibrary}}) {
		t.Errorf("an album is of one library: %+v", result)
	}
}

// Photos come into a smart album by themselves. If its conditions name something
// that is gone, nobody can say any more which photos it means.
func TestTheSelectionOfASmartAlbum(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "a.jpg"}).AssetID
	f.AddPhoto(t, testsupport.Original{Name: "b.jpg"})
	repository := albums.NewRepository(f.pool)
	ordinary, err := repository.Create(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	f.apply(f.owner, `{"add_to_album":"`+ordinary+`"}`, photo)
	smart, err := repository.Create(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, albums.New{Name: "The rest", Library: f.LibraryID, Selection: json.RawMessage(`{"not":{"album":"` + ordinary + `"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{`{"add_to_album":"` + smart + `"}`, `{"remove_from_album":"` + smart + `"}`} {
		if _, err := f.try(f.owner, change, photo); !isInput(err) {
			t.Errorf("%s: %v", change, err)
		}
	}
	mark := func(photos int) (photochanges.Result, error) {
		change, err := photochanges.Parse([]byte(`{"favourite":true}`))
		if err != nil {
			t.Fatal(err)
		}
		which := photolist.Which{Selection: json.RawMessage(`{"album":"` + smart + `"}`), Expected: &photos}
		return f.service.Apply(t.Context(), f.owner, which, change, func(photochanges.Progress) {})
	}
	if result, err := mark(1); err != nil || result.Changed != 1 {
		t.Errorf("%+v, %v", result, err)
	}
	if err := repository.Delete(t.Context(), albums.Actor{UserID: f.UserID, SessionID: f.owner.SessionID}, ordinary); err != nil {
		t.Fatal(err)
	}
	if result, err := mark(2); !isInput(err) {
		t.Errorf("its condition is gone: %+v, %v", result, err)
	}
}

func isInput(err error) bool {
	_, isInput := errors.AsType[photolist.InputError](err)
	return isInput
}

// A photo has one tag for what it is: a photo, a drawing and so on.
func TestATagThatExcludesOthersReplacesThem(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "photo.jpg"}).AssetID
	rows := strings.Split(f.query(`
		SELECT string_agg(label, ',' ORDER BY label) FROM carlina.active_tags WHERE facet = 'media' AND cardinality(ancestors) = 1`), ",")
	first, other := rows[0], rows[1]
	f.apply(f.owner, `{"add_tags":["`+first+`","Sea"]}`, photo)
	before := f.everything()
	result := f.apply(f.owner, `{"add_tags":["`+other+`","Wind"]}`, photo)
	if now := f.everything()[photo]; strings.Contains(now, first) || !strings.Contains(now, other) || !strings.Contains(now, "Sea") {
		t.Errorf("now it is\n%s", now)
	}
	f.takeBack(f.owner, result.Undo)
	f.sameAs("taken back", before)
}

func TestTagsWithTheLettersOfEveryLanguage(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "photo.jpg"}).AssetID
	if result := f.apply(f.owner, `{"add_tags":["Mąka","Męka","東京","Łódź"," łódź ","💥"]}`, photo); result.Changed != 1 {
		t.Fatalf("%+v", result)
	}
	if own := f.query(`
		SELECT string_agg(tag.label, ' ' ORDER BY tag.label COLLATE "C") FROM carlina.photo_tags JOIN carlina.active_tags AS tag ON tag.node_id = tag_id`); own != "Mąka Męka Łódź 東京 💥" {
		t.Errorf("tags %s", own)
	}
}

// Several people change the same photos at the same moment. Everybody gets an
// answer, and the numbers of all together are right.
func TestChangesAtTheSameTime(t *testing.T) {
	f := open(t)
	var ids []string
	for number := range 30 {
		ids = append(ids, f.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(number, ".jpg")}).AssetID)
	}
	backwards := slices.Clone(ids)
	slices.Reverse(backwards)
	manager := photochanges.Actor(f.SignIn(t, f.AddMember(t, "manager", "manager")))
	var group sync.WaitGroup
	for _, change := range []string{
		`{"add_tags":["Sea"]}`, `{"add_tags":["sea"]}`, `{"remove_tags":["Sea"]}`, `{"favourite":true}`, `{"favourite":false}`,
		`{"taken":{"shift_minutes":60}}`, `{"taken":{"at":"2001-01-01"}}`, `{"location":{"latitude":50,"longitude":20}}`, `{"caption":"Text"}`, `{"trash":true}`, `{"restore":true}`,
	} {
		for actor, photos := range map[photochanges.Actor][]string{f.owner: ids, manager: backwards} {
			group.Go(func() {
				result, err := f.try(actor, change, photos...)
				if err != nil || result.Changed+result.Unchanged+result.RefusedTotal != len(ids) {
					t.Errorf("%s: %+v, %v", change, result, err)
				}
			})
		}
	}
	group.Wait()
	testsupport.CheckPhotoTags(t, f.pool)
}

// Somebody takes a tag away while a model gives the photo the same one. The change
// has to wait for the photo before it reads the tags, or the tag would come back.
func TestAModelTagsAPhotoThatSomebodyIsChanging(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "a.jpg"})
	f.apply(f.owner, `{"add_tags":["Sea"]}`, photo.AssetID)
	tag := func(label string) string {
		return f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = $1`, label)
	}
	// The person has given the photo one of them already, so the other one makes sure
	// that the table of tags is written.
	seen := []descriptions.Result{{PhotoID: photo.AssetID, Version: photo.RevisionID, Model: "example", Detail: descriptions.Tags, Tags: []string{tag("Sea"), tag("Animals")}}}
	holder, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(t.Context()) //nolint:errcheck
	if _, err := holder.Exec(t.Context(), `LOCK TABLE carlina.photo_tags IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	waiting := func(want string) {
		t.Helper()
		for range 250 {
			if f.query(`SELECT count(*)::text FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == want {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("there are never %s writers waiting", want)
	}
	described, changed := make(chan error, 1), make(chan error, 1)
	go func() {
		described <- pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), `SELECT FROM carlina.assets WHERE asset_id = $1::uuid FOR UPDATE`, photo.AssetID); err != nil {
				return err
			}
			return descriptions.Store(t.Context(), tx, seen)
		})
	}()
	waiting("1")
	go func() {
		_, err := f.try(f.owner, `{"remove_tags":["Sea"]}`, photo.AssetID)
		changed <- err
	}()
	waiting("2")
	if err := holder.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(<-described, <-changed); err != nil {
		t.Fatal(err)
	}
	if left := f.query(`SELECT string_agg(label || ' ' || origin, ', ') FROM carlina.photo_tags JOIN carlina.active_tags ON node_id = tag_id`); left != "Animals ai" {
		t.Errorf("the photo has %s", left)
	}
	testsupport.CheckPhotoTags(t, f.pool)
}

// People, an AI service and the file can all say "Sea". For everybody who looks at
// the photo this is one tag.
func TestTagsOfOneNameAreOneTag(t *testing.T) {
	f := open(t)
	var ids []string
	for number := range 4 {
		photo := f.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(number, ".jpg")})
		ids = append(ids, photo.AssetID)
		if number > 0 {
			testsupport.Exec(t, f.pool, `
				WITH keyword AS (
					INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors) VALUES (md5('SEA')::uuid, $1::uuid, '{SEA}', '{}')
					ON CONFLICT (keyword_id) DO UPDATE SET path = EXCLUDED.path RETURNING keyword_id
				)
				INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id) SELECT $2::uuid, keyword_id, $1::uuid FROM keyword`, f.LibraryID, photo.RevisionID)
		}
	}
	f.apply(f.owner, `{"add_tags":["Sea"]}`, ids[0])
	tag, keyword := f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = 'Sea'`), f.query(`SELECT keyword_id::text FROM carlina.file_keywords`)
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, shown, model, tag_ids)
		SELECT asset_id, current_revision_id, 'tags', TRUE, 'example', ARRAY[$2::uuid] FROM carlina.assets WHERE asset_id = $1::uuid`, ids[1], tag)
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.photo_tags (asset_id, tag_id, origin) SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now ON CONFLICT DO NOTHING`)

	lists := photolist.New(f.pool)
	is := func(photo, want string) {
		t.Helper()
		details, err := lists.Details(t.Context(), f.UserID, photo)
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(details.Tags); got != want {
			t.Errorf("the photo has %s, want %s", got, want)
		}
	}
	is(ids[0], "[{"+tag+" Sea person}]")
	is(ids[1], "[{"+tag+" Sea ai}]")
	is(ids[2], "[{"+keyword+" SEA file}]")
	for _, id := range []string{tag, keyword} {
		selection, err := photolist.ParseSelection(`{"tag":"` + id + `"}`)
		if err != nil {
			t.Fatal(err)
		}
		if page, err := lists.Page(t.Context(), f.UserID, photolist.Query{Selection: selection, Limit: 10}); err != nil || len(page.Photos) != 4 {
			t.Errorf("%s finds %+v, %v", id, page.Photos, err)
		}
	}
	summary, err := lists.Summary(t.Context(), f.UserID, photolist.Which{Photos: ids})
	if err != nil || fmt.Sprint(summary.Tags) != "[{"+tag+" Sea 4}]" {
		t.Errorf("summary %+v, %v", summary.Tags, err)
	}

	before := f.everything()
	if result := f.apply(f.owner, `{"add_tags":["`+keyword+`","sea"]}`, ids...); result.Unchanged != 4 {
		t.Errorf("each of them has the tag: %+v", result)
	}
	for _, name := range []string{tag, keyword, "sea"} {
		result := f.apply(f.owner, `{"remove_tags":["`+name+`"]}`, ids...)
		if result.Changed != 4 {
			t.Errorf("remove %s: %+v", name, result)
		}
		for _, photo := range ids {
			is(photo, "[]")
		}
		f.takeBack(f.owner, result.Undo)
		f.sameAs("remove "+name+" taken back", before)
	}
	// Whoever wants the tag of a file for another photo gives it one of their own.
	other := f.AddPhoto(t, testsupport.Original{Name: "other.jpg"}).AssetID
	f.apply(f.owner, `{"add_tags":["`+keyword+`"]}`, other)
	is(other, "[{"+tag+" Sea person}]")
}

// waiting waits until so many transactions wait for others.
func (f *fixture) waiting(t *testing.T, want int) {
	t.Helper()
	got := 0
	for range 500 {
		if err := f.pool.QueryRow(t.Context(), `
			SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%d transactions wait for others, want %d", got, want)
}

// Whoever changes the tags of photos holds their membership first, and the tags of the
// library last. Whoever changes those must not have them while waiting for the membership.
func TestTheTagsOfALibraryAndThoseOfPhotosChangeAtOnce(t *testing.T) {
	f := open(t)
	list, err := tags.NewRepository(f.pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := list.TaxonomyStatus(t.Context(), tags.Actor(f.owner), f.LibraryID)
	if err != nil {
		t.Fatal(err)
	}
	animals := f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = 'Animals'`)
	photos, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer photos.Rollback(t.Context()) //nolint:errcheck
	if _, err := photos.Exec(t.Context(), `
		SELECT FROM carlina.library_memberships WHERE library_id = $1::uuid AND user_id = $2::uuid FOR SHARE`, f.LibraryID, f.UserID); err != nil {
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	go func() {
		_, err := list.ApplyTaxonomy(t.Context(), tags.Actor(f.owner), tags.TaxonomyInput{LibraryID: f.LibraryID,
			Operation: tags.TaxonomyCreate, ParentNodeID: animals, Label: "Owls", ExpectedGeneration: status.Generation, IdempotencyKey: "owls"})
		changed <- err
	}()
	f.waiting(t, 1)
	if _, err := photos.Exec(t.Context(), `
		SELECT FROM carlina.taxonomy_states WHERE library_id = $1::uuid FOR SHARE NOWAIT`, f.LibraryID); err != nil {
		t.Errorf("the two wait for each other: %v", err)
	}
	if err := photos.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-changed; err != nil {
		t.Error(err)
	}
}

// Whether a tag of a model counts depends on what is above it, if somebody has taken
// that away from the photo. A model describes the photo while the tag moves there or
// away from there. Whoever comes second has to see what the first one has done. If the
// photo had the tag before, both write about it, and must not wait for each other.
func TestATagMovesWhileAModelDescribesThePhoto(t *testing.T) {
	for _, order := range []struct {
		first string
		known bool
	}{{"model", false}, {"model", true}, {"move", false}, {"move", true}} {
		t.Run(fmt.Sprintf("%s first, known %t", order.first, order.known), func(t *testing.T) {
			f := open(t)
			list, err := tags.NewRepository(f.pool)
			if err != nil {
				t.Fatal(err)
			}
			change := func(input tags.TaxonomyInput) error {
				status, err := list.TaxonomyStatus(t.Context(), tags.Actor(f.owner), f.LibraryID)
				if err != nil {
					return err
				}
				input.LibraryID, input.ExpectedGeneration, input.IdempotencyKey = f.LibraryID, status.Generation, fmt.Sprint(status.Generation)
				_, err = list.ApplyTaxonomy(t.Context(), tags.Actor(f.owner), input)
				return err
			}
			group := f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = 'Animals'`)
			tag := func(name, above string) string {
				t.Helper()
				if err := change(tags.TaxonomyInput{Operation: tags.TaxonomyCreate, ParentNodeID: above, Label: name}); err != nil {
					t.Fatal(err)
				}
				return f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = $1`, name)
			}
			birds := tag("Birds", group)
			from, to, want := group, birds, "Cats ai"
			if order.first == "move" {
				from, to, want = birds, group, "Cats ai, Owls ai"
			}
			owls, cats := tag("Owls", from), tag("Cats", group)

			photo := f.AddPhoto(t, testsupport.Original{Name: "a.jpg"})
			describe := func(tx pgx.Tx, seen ...string) error {
				photos, err := photochanges.Lock(t.Context(), tx, f.owner, false, []string{photo.AssetID})
				if err != nil || len(photos) != 1 {
					return fmt.Errorf("%d photos are locked: %w", len(photos), err)
				}
				return descriptions.Store(t.Context(), tx, []descriptions.Result{
					{PhotoID: photo.AssetID, Version: photo.RevisionID, Model: "example", Detail: descriptions.Tags, Tags: seen}})
			}
			before := []string{birds}
			if order.known {
				before = append(before, owls)
			}
			if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return describe(tx, before...) }); err != nil {
				t.Fatal(err)
			}
			f.apply(f.owner, `{"remove_tags":["Birds"]}`, photo.AssetID)

			moved, described := make(chan error, 1), make(chan error, 1)
			move := func() {
				moved <- change(tags.TaxonomyInput{Operation: tags.TaxonomyMove, NodeID: owls, ParentNodeID: to})
			}
			holder, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback(t.Context()) //nolint:errcheck
			if order.first == "model" {
				if err := describe(holder, birds, owls, cats); err != nil {
					t.Fatal(err)
				}
				described <- nil
				go move()
				f.waiting(t, 1)
			} else {
				if _, err := holder.Exec(t.Context(), `LOCK TABLE carlina.photo_tags IN SHARE MODE`); err != nil {
					t.Fatal(err)
				}
				go move()
				f.waiting(t, 1)
				go func() {
					described <- pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return describe(tx, birds, owls, cats) })
				}()
				f.waiting(t, 2)
			}
			if err := holder.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(<-moved, <-described); err != nil {
				t.Fatal(err)
			}
			if left := f.query(`SELECT string_agg(label || ' ' || origin, ', ' ORDER BY label) FROM carlina.photo_tags JOIN carlina.active_tags ON node_id = tag_id`); left != want {
				t.Errorf("the photo has %s, want %s", left, want)
			}
			testsupport.CheckPhotoTags(t, f.pool)
		})
	}
}
