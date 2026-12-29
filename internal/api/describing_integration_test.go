//go:build integration

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// addPhotos adds some with pictures that say which photo they are of.
func (gallery *realGallery) addPhotos(t testing.TB, count int) (photos []testsupport.Photo) {
	t.Helper()
	for index := range count {
		name := fmt.Sprintf("%04d.jpg", index)
		photo := gallery.AddPhoto(t, testsupport.Original{Name: name, Width: 60, Height: 40})
		var preview string
		testsupport.Change(t, gallery.pool, func(ctx context.Context, tx pgx.Tx) (err error) {
			preview, err = testsupport.InsertPreview(ctx, tx, photo.RevisionID, "medium", "picture of "+name)
			return err
		})
		testsupport.WritePreviewFile(t, gallery.folder, preview, "picture of "+name)
		photos = append(photos, photo)
	}
	return photos
}

// orderOf asks for the captions of some photos, or of all.
func orderOf(name string, photos []testsupport.Photo, expected int) string {
	selection := map[string]any{}
	if photos != nil {
		ids := []string{}
		for _, photo := range photos {
			ids = append(ids, photo.AssetID)
		}
		selection["photos"] = ids
	}
	text, _ := json.Marshal(map[string]any{"name": name, "selection": selection, "details": []string{"caption"}, "writer": "programs", "language": "en",
		"facts": []string{}, "size": "medium", "expected": expected})
	return string(text)
}

// describe puts photos into the queue in the name of the person.
func (gallery *realGallery) describe(t testing.TB, name string, photos []testsupport.Photo, expected int) (entry string) {
	t.Helper()
	var made struct{ ID string }
	response := gallery.send("", http.MethodPost, "/api/v1/queue", orderOf(name, photos, expected))
	if err := json.Unmarshal(response.Body.Bytes(), &made); err != nil || made.ID == "" {
		t.Fatalf("an entry: %d %s", response.Code, response.Body)
	}
	return made.ID
}

func (gallery *realGallery) query(t testing.TB, statement string) (text string) {
	t.Helper()
	if err := gallery.pool.QueryRow(t.Context(), statement).Scan(&text); err != nil {
		t.Fatal(err)
	}
	return text
}

const (
	statesOfPhotos = `SELECT string_agg(state || ' ' || photos, ', ' ORDER BY state) FROM (SELECT state, count(*) AS photos FROM carlina.queue_photos GROUP BY state) AS counted`
	timeIsOver     = `UPDATE carlina.queue_photos SET claimed_until = now() - interval '1 second' WHERE state = 'claimed'`
)

// seen are the results of a model that says what is in each picture.
func seen(pictures [][]byte) []any {
	results := make([]any, len(pictures))
	for index, picture := range pictures {
		results[index] = map[string]any{"number": index + 1, "caption": string(picture)}
	}
	return results
}

func TestProgramsDescribePhotosTogether(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeDescribe)
	photos := gallery.addPhotos(t, 60)
	gallery.describe(t, "Trip", photos, len(photos))
	var mutex sync.Mutex
	given := map[string]int{}
	left := map[string]any{} // what the one that stops has in its hands
	work := func(t *testing.T, name string, batches int) {
		_, key := gallery.connect(t, name, identity.ScopeDescribe)
		session := connect(t, gallery.handler, key)
		text, pictures, failed := use(t, session, "next_photos", map[string]any{"model": name, "photos": 5})
		for ; ; batches-- {
			for strings.Contains(text, "No photo is ready now.") { // others are taking the last ones at this moment
				text, pictures, failed = use(t, session, "next_photos", map[string]any{"model": name, "photos": 5})
			}
			if len(pictures) == 0 {
				break
			}
			mutex.Lock()
			for _, picture := range pictures {
				given[string(picture)]++
			}
			mutex.Unlock()
			input := map[string]any{"claim": claimIn(t, text), "results": seen(pictures), "next": 5}
			if batches == 0 {
				left = input
				return
			}
			text, pictures, failed = use(t, session, "submit_results", input)
			if failed || !strings.HasPrefix(text, fmt.Sprintf("%d stored.\n", len(input["results"].([]any)))) {
				t.Fatalf("%s: %s", name, text)
			}
		}
		if failed || !strings.Contains(text, "No photo is waiting for you.") {
			t.Errorf("%s ends with %s", name, text)
		}
	}
	work(t, "stopping", 1)
	t.Run("at the same time", func(t *testing.T) {
		for _, name := range []string{"one", "two", "three"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				work(t, name, -1)
			})
		}
	})
	if states := gallery.query(t, statesOfPhotos); states != "claimed 5, done 55" {
		t.Fatalf("after three have finished: %s", states)
	}
	if status := gallery.send("", http.MethodGet, "/api/v1/queue", "").Body.String(); !strings.Contains(status, `"working":[{"model":"stopping","program":"stopping","photos":5}]`) {
		t.Errorf("the page does not say who works: %s", status)
	}
	testsupport.Exec(t, gallery.pool, timeIsOver)
	work(t, "later", -1)
	if states := gallery.query(t, statesOfPhotos); states != "done 60" {
		t.Errorf("at the end: %s", states)
	}
	twice := 0
	for picture, times := range given {
		if times == 2 {
			twice++
		} else if times != 1 {
			t.Errorf("%s was given to %d programs", picture, times)
		}
	}
	if len(given) != 60 || twice != 5 {
		t.Errorf("the programs got %d photos, and %d of them twice", len(given), twice)
	}

	_, key := gallery.connect(t, "stopping", identity.ScopeDescribe)
	left["next"] = 0
	if text, _, _ := use(t, connect(t, gallery.handler, key), "submit_results", left); strings.Count(text, "not yours any more") != 5 {
		t.Errorf("after others have done the work: %s", text)
	}
	if wrong := gallery.query(t, `
		SELECT concat(count(*), ' ', count(*) FILTER (WHERE seen.text = 'picture of ' || photo.name), ' ', count(*) FILTER (WHERE seen.model = 'stopping'))
		FROM carlina.photo_descriptions AS seen JOIN carlina.listed_photos AS photo USING (asset_id)`); wrong != "60 60 5" {
		t.Errorf("results, those of the right photo, and those of the one that has stopped: %s", wrong)
	}
}

func TestResultsComeTwiceOrLate(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeDescribe)
	photos := gallery.addPhotos(t, 3)
	gallery.describe(t, "Trip", photos, 3)
	session := connect(t, gallery.handler, gallery.key)
	text, pictures, _ := use(t, session, "next_photos", map[string]any{"model": "flash", "photos": 2})
	testsupport.Exec(t, gallery.pool, timeIsOver) // and nobody else has asked
	input := map[string]any{"claim": claimIn(t, text), "results": seen(pictures), "next": 1}
	text, first, _ := use(t, session, "submit_results", input)
	if !strings.HasPrefix(text, "2 stored.\n") || len(first) != 1 {
		t.Errorf("late, with %d pictures: %s", len(first), text)
	}
	// The answer got lost, and the program says the same again.
	if text, _, _ = use(t, session, "submit_results", input); !strings.HasPrefix(text, "2 stored.\n") {
		t.Errorf("twice: %s", text)
	}
	if states := gallery.query(t, statesOfPhotos) + gallery.query(t, `SELECT ', results ' || count(*) FROM carlina.photo_descriptions`); states != "claimed 1, done 2, results 2" {
		t.Errorf("the queue has %s", states)
	}
}

func TestAKeyEndsWhileAModelLooks(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeDescribe)
	gallery.describe(t, "Trip", gallery.addPhotos(t, 3), 3)
	program, key := gallery.connect(t, "Tagger", identity.ScopeDescribe)
	next := func(key string) work {
		t.Helper()
		var batch work
		response := gallery.send(key, http.MethodPost, "/api/v1/queue/claims", `{"model":"flash","photos":8,"minutes":30}`)
		if err := json.Unmarshal(response.Body.Bytes(), &batch); err != nil || response.Code != http.StatusOK {
			t.Fatalf("a claim: %d %s", response.Code, response.Body)
		}
		return batch
	}
	batch := next(key)
	if len(batch.Photos) != 3 || !strings.HasPrefix(string(batch.Photos[0].Picture), "picture of ") {
		t.Fatalf("the program gets %+v", batch)
	}
	if response := gallery.send("", http.MethodDelete, "/api/v1/account/programs/"+program, ""); response.Code != http.StatusNoContent {
		t.Fatalf("disconnect: %d %s", response.Code, response.Body)
	}
	for method, asked := range map[string][2]string{
		http.MethodPost: {"/results", `{"results":[{"number":1,"caption":"Too late"}]}`}, http.MethodPatch: {"", `{"minutes":60}`},
	} {
		if response := gallery.send(key, method, "/api/v1/queue/claims/"+batch.Claim+asked[0], asked[1]); response.Code != http.StatusUnauthorized {
			t.Errorf("%s without a key: %d %s", method, response.Code, response.Body)
		}
	}
	if results := gallery.query(t, `SELECT count(*)::text FROM carlina.photo_descriptions`); results != "0" {
		t.Errorf("%s results have come in", results)
	}
	if more := next(gallery.key); len(more.Photos) != 0 {
		t.Errorf("another program gets %d photos before the time is over", len(more.Photos))
	}
	testsupport.Exec(t, gallery.pool, timeIsOver)
	if more := next(gallery.key); len(more.Photos) != 3 {
		t.Errorf("another program gets %d photos", len(more.Photos))
	}
}

// Whatever the person must not see any more, no model gets to see or describes.
func TestPhotosGoAwayWhileAModelLooks(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeDescribe)
	photos := append(gallery.addPhotos(t, 3), gallery.inFolder)
	gallery.describe(t, "Trip", photos, 4)
	session := connect(t, gallery.handler, gallery.key)
	text, pictures, _ := use(t, session, "next_photos", map[string]any{"model": "flash"})
	numbers := map[string]int{}
	for index, picture := range pictures {
		numbers[string(picture)] = index + 1
	}
	if len(numbers) != 4 {
		t.Fatalf("%d pictures: %s", len(pictures), text)
	}
	gallery.SetTrashed(t, photos[0].AssetID, true)
	gallery.ReplaceOriginal(t, photos[1].AssetID, testsupport.Original{Name: "0001.jpg", SHA256: strings.Repeat("c", 64), Width: 60, Height: 40})
	gallery.WithdrawFolder(t)
	text, pictures, _ = use(t, session, "submit_results", map[string]any{"claim": claimIn(t, text), "results": seen(pictures)})
	for _, want := range []string{
		"1 stored.", fmt.Sprintf("Photo %d: not in reach any more.", numbers["picture of 0000.jpg"]),
		fmt.Sprintf("Photo %d: will come again later.", numbers["picture of 0001.jpg"]), fmt.Sprintf("Photo %d: not in reach any more.", numbers["medium"]),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing in %s", want, text)
		}
	}
	if len(pictures) != 0 {
		t.Errorf("the model gets %q", pictures)
	}
	if stored := gallery.query(t, `SELECT string_agg(text, ', ') FROM carlina.photo_descriptions`); stored != "picture of 0002.jpg" {
		t.Errorf("stored: %s", stored)
	}

	// Photos that wait go away as well.
	more := gallery.addPhotos(t, 3)
	gallery.describe(t, "More", more, 3)
	gallery.SetTrashed(t, more[0].AssetID, true)
	if _, pictures, _ := use(t, session, "next_photos", map[string]any{"model": "flash"}); len(pictures) != 2 || slices.Contains([]string{string(pictures[0]), string(pictures[1])}, "picture of 0000.jpg") {
		t.Errorf("the model gets %q", pictures)
	}
	for _, role := range []string{"viewer", "nobody"} {
		if role == "viewer" {
			testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, gallery.manager)
		} else {
			testsupport.Exec(t, gallery.pool, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`, gallery.manager)
		}
		testsupport.Exec(t, gallery.pool, timeIsOver)
		if text, pictures, failed := use(t, session, "next_photos", map[string]any{"model": "flash"}); !failed || len(pictures) != 0 {
			t.Errorf("as %s, the model gets %q, %s", role, pictures, text)
		}
	}
}

// A key without the right to the list of tags must not find a way around it.
func TestTheQueueMakesNewTagsOnlyWithTheRightTo(t *testing.T) {
	gallery := newRealGallery(t, identity.ScopeQueue)
	testsupport.Exec(t, gallery.pool, `
		INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, text, tag_ids, proposed, model, shown)
		SELECT asset_id, current_revision_id, 'tags', '', '{}', '{kite}', 'flash', TRUE FROM carlina.assets WHERE asset_id = $1::uuid`, gallery.own.AssetID)
	_, more := gallery.connect(t, "More", identity.ScopeQueue, identity.ScopeTagList)
	const tags = `SELECT count(*)::text FROM carlina.active_tags WHERE label IN ('kite', 'Lighthouse')`
	for _, as := range []string{`"new"`, `{"tag":"Lighthouse"}`} {
		response := gallery.send(gallery.key, http.MethodPost, "/api/v1/queue/tags", `{"name":"kite","as":`+as+`}`)
		if made := gallery.query(t, tags); response.Code != http.StatusBadRequest || made != "0" {
			t.Errorf("%s: %d %s, %s new tags", as, response.Code, response.Body, made)
		}
	}
	if response := gallery.send(more, http.MethodPost, "/api/v1/queue/tags", `{"name":"kite","as":"\u006eew"}`); response.Code != http.StatusNoContent || gallery.query(t, tags) != "1" {
		t.Errorf("with the right to: %d %s", response.Code, response.Body)
	}
}
