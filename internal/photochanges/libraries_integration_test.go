//go:build integration

package photochanges_test

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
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
	if result.Changed != 1 || !slices.Equal(result.Refused, []photochanges.Refusal{{ID: there, Reason: photochanges.NotAllowed}}) {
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

	album, err := albums.NewRepository(f.pool).Create(t.Context(), f.UserID, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	if result := f.apply(f.owner, `{"add_to_album":"`+album+`"}`, both...); result.Changed != 1 || !slices.Equal(result.Refused, []photochanges.Refusal{{ID: there, Reason: photochanges.NotAllowed}}) {
		t.Errorf("an album is of one library: %+v", result)
	}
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
		`{"add_tags":["Sea"]}`, `{"add_tags":["sea"]}`, `{"remove_tags":["Sea"]}`, `{"library_favourite":true}`, `{"library_favourite":false}`,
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
