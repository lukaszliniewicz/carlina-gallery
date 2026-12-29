//go:build integration

package photochanges_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type fixture struct {
	*testing.T
	*testsupport.Gallery
	pool    *pgxpool.Pool
	jobs    *jobs.Repository
	moves   *sourcemutation.Repository
	service *photochanges.Service
	owner   photochanges.Actor
}

func open(t *testing.T) *fixture {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	moves, err := sourcemutation.NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	tagRepository, err := tags.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "photos")
	return &fixture{
		T: t, Gallery: gallery, pool: pool, jobs: jobRepository, moves: moves, owner: photochanges.Actor(gallery.SignIn(t, gallery.UserID)),
		service: photochanges.New(pool, photolist.New(pool), moves, tagRepository, slog.New(slog.NewTextHandler(io.Discard, nil))),
	}
}

func (f *fixture) try(actor photochanges.Actor, change string, photos ...string) (photochanges.Result, error) {
	f.Helper()
	parsed, err := photochanges.Parse([]byte(change))
	if err != nil {
		f.Fatalf("%s: %v", change, err)
	}
	return f.service.Apply(f.Context(), actor, photolist.Which{Photos: photos}, parsed, func(photochanges.Progress) {})
}

func (f *fixture) apply(actor photochanges.Actor, change string, photos ...string) photochanges.Result {
	f.Helper()
	result, err := f.try(actor, change, photos...)
	if err != nil {
		f.Fatalf("%s: %v", change, err)
	}
	return result
}

// query returns the only value of the only row.
func (f *fixture) query(statement string, arguments ...any) (value string) {
	f.Helper()
	if err := f.pool.QueryRow(f.Context(), statement, arguments...).Scan(&value); err != nil {
		f.Fatalf("%s: %v", statement, err)
	}
	return value
}

// everything returns all that people can change about each photo.
func (f *fixture) everything(ids ...string) map[string]string {
	f.Helper()
	rows, _ := f.pool.Query(f.Context(), `
		SELECT asset.asset_id::text, concat_ws(E'\n',
			asset.state,
			'marks ' || COALESCE((SELECT string_agg(concat_ws(' ', scope_user_id, favorite, rating), ',' ORDER BY scope_user_id)
				FROM carlina.asset_preference_states WHERE asset_id = asset.asset_id AND (favorite OR rating IS NOT NULL)), ''),
			'library ' || COALESCE((SELECT concat_ws(' ', favorite, rating) FROM carlina.library_asset_preference_states
				WHERE asset_id = asset.asset_id AND (favorite OR rating IS NOT NULL)), ''),
			'tags ' || COALESCE((SELECT string_agg(COALESCE(tag.label, keyword.path[1]) || ' of ' || given.origin, ', ' ORDER BY tag.label, keyword.path)
				FROM carlina.photo_tags AS given LEFT JOIN carlina.active_tags AS tag ON tag.node_id = given.tag_id
				LEFT JOIN carlina.file_keywords AS keyword ON keyword.keyword_id = given.tag_id WHERE given.asset_id = asset.asset_id), ''),
			'own ' || COALESCE((SELECT string_agg(tag.label, ', ' ORDER BY tag.label) FROM carlina.user_tag_states AS state
				JOIN carlina.user_tag_revision_members AS member ON member.user_tag_revision_id = state.active_user_tag_revision_id
				JOIN carlina.active_tags AS tag ON tag.node_id = member.node_id WHERE state.asset_id = asset.asset_id), ''),
			'hidden ' || COALESCE((SELECT string_agg(id, ' ' ORDER BY id) FROM jsonb_array_elements_text(NULLIF(review.snapshot->'blocked_node_ids', 'null')) AS id), ''),
			'caption ' || quote_nullable(review.snapshot->>'caption_override'),
			'date ' || concat_ws(' ', photo.taken_at, photo.taken_offset, photo.taken_from),
			'place ' || concat_ws(' ', COALESCE(place.coordinate_mode, 'source'), ST_AsText(place.manual_point), COALESCE(place.release_policy, 'exact'),
				'shown', (SELECT concat_ws(' ', ST_AsText(point), release_policy, source) FROM carlina.asset_locations WHERE revision_id = asset.current_revision_id)),
			'albums ' || COALESCE((SELECT string_agg(concat_ws(' ', album.name, member.position, CASE WHEN album.cover_id = asset.asset_id THEN 'cover' END), ', ' ORDER BY album.name)
				FROM carlina.album_photos AS member JOIN carlina.albums AS album USING (album_id) WHERE member.asset_id = asset.asset_id), ''))
		FROM carlina.assets AS asset
		LEFT JOIN carlina.listed_photos AS photo ON photo.asset_id = asset.asset_id
		LEFT JOIN carlina.analysis_review_states AS review_state ON review_state.asset_id = asset.asset_id
		LEFT JOIN carlina.analysis_review_revisions AS review ON review.review_revision_id = review_state.head_id
		LEFT JOIN carlina.asset_location_authority_states AS place_state ON place_state.asset_id = asset.asset_id
		LEFT JOIN carlina.asset_location_authority_revisions AS place ON place.authority_revision_id = place_state.head_authority_revision_id
		WHERE cardinality($1::uuid[]) = 0 OR asset.asset_id = ANY($1::uuid[])`, append([]string{}, ids...))
	all := map[string]string{}
	var id, text string
	if _, err := pgx.ForEachRow(rows, []any{&id, &text}, func() error {
		all[id] = text
		return nil
	}); err != nil {
		f.Fatal(err)
	}
	return all
}

func (f *fixture) sameAs(what string, want map[string]string) {
	f.Helper()
	for id, now := range f.everything(slices.Collect(maps.Keys(want))...) {
		if now != want[id] {
			f.Errorf("%s: photo %s is\n%s\nand was\n%s", what, id, now, want[id])
		}
	}
}

// takeBack sends an undo as the page does, and returns what takes that back.
func (f *fixture) takeBack(actor photochanges.Actor, undo []photochanges.Undo) (redo []photochanges.Undo) {
	f.Helper()
	for _, undo := range undo {
		result := f.apply(actor, string(undo.Change), undo.Photos...)
		if result.Changed != len(undo.Photos) {
			f.Errorf("%s of %d photos: %+v", undo.Change, len(undo.Photos), result)
		}
		redo = append(result.Undo, redo...)
	}
	return redo
}

// Four photos are as different as they can be: nobody has touched the first, the
// second has everything from the file and an AI service, a person has worked on
// the third, and the fourth has both.
func (f *fixture) differentPhotos() (ids []string, tag map[string]string) {
	f.Helper()
	testsupport.Exec(f, f.pool, `
		INSERT INTO carlina.places (place_id, name, other_names, search, country, region_id, population, position)
		VALUES (1, 'Pomorskie', '{}', 'pomorskie', 'PL', 1, 0, NULL), (11, 'Hel', '{}', 'hel', 'PL', 1, 3000, ST_MakePoint(18.80, 54.60)::geography)`)
	for index, name := range []string{"a.jpg", "b.jpg", "c.jpg", "IMG-20200102-WA0001.jpg"} {
		photo := f.AddPhoto(f, testsupport.Original{Name: name})
		ids = append(ids, photo.AssetID)
		if index != 1 && index != 3 {
			continue
		}
		testsupport.Exec(f, f.pool, `
			WITH keyword AS (
				INSERT INTO carlina.file_keywords (keyword_id, library_id, path, ancestors) VALUES (md5('Boat')::uuid, $1::uuid, '{Boat}', '{}')
				ON CONFLICT (keyword_id) DO UPDATE SET path = EXCLUDED.path RETURNING keyword_id
			), given AS (
				INSERT INTO carlina.revision_keywords (revision_id, keyword_id, library_id) SELECT $2::uuid, keyword_id, $1::uuid FROM keyword
			), dated AS (
				UPDATE carlina.asset_revisions SET captured_local = CASE $4::integer WHEN 1 THEN '2024-07-19 14:03:07.25'::timestamp END,
					captured_offset_minutes = CASE $4::integer WHEN 1 THEN 120 END, name_date = '2020-01-02', name_date_is_day = TRUE
				WHERE revision_id = $2::uuid
			)
			INSERT INTO carlina.asset_revision_location_facts (revision_id, asset_id, library_id, source_revision, point)
			VALUES ($2::uuid, $3::uuid, $1::uuid, 'exif.v1', ST_SetSRID(ST_MakePoint(18.65, 54.35), 4326))`, f.LibraryID, photo.RevisionID, photo.AssetID, index)
		testsupport.Exec(f, f.pool, `
			INSERT INTO carlina.asset_locations (revision_id, asset_id, library_id, source, source_revision, point, place_id)
			SELECT revision_id, asset_id, library_id, 'exif', 'exif-location-v1', point, 11 FROM carlina.asset_revision_location_facts WHERE revision_id = $1::uuid`, photo.RevisionID)
	}
	f.apply(f.owner, `{"add_tags":["Sea","Dog","Sunset"]}`, ids[2], ids[3])
	tag = map[string]string{"Boat": f.query(`SELECT keyword_id::text FROM carlina.file_keywords`)}
	for _, label := range []string{"Sea", "Dog", "Sunset"} {
		tag[label] = f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = $1`, label)
	}
	testsupport.Exec(f, f.pool, `
		INSERT INTO carlina.asset_analysis_projections (asset_id, revision_id, library_id, generation, component_generations, review_generation, components, model_tag_node_ids, provenance, search_text)
		SELECT asset_id, current_revision_id, library_id, 1, '{}', 0, '{}', ARRAY(SELECT node_id FROM carlina.active_tags WHERE label IN ('Sea', 'Dog') ORDER BY node_id), '{}', ''
		FROM carlina.assets WHERE asset_id = ANY($1::uuid[])`, []string{ids[1], ids[3]})
	testsupport.Exec(f, f.pool, `
		INSERT INTO carlina.photo_tags (asset_id, tag_id, origin) SELECT asset_id, tag_id, origin FROM carlina.photo_tags_now
		ON CONFLICT (asset_id, tag_id) DO UPDATE SET origin = EXCLUDED.origin`)
	f.apply(f.owner, `{"remove_tags":["Dog"]}`, ids[3])
	f.apply(f.owner, `{"favourite":true}`, ids[2])
	f.apply(f.owner, `{"rating":4}`, ids[2], ids[3])
	f.apply(f.owner, `{"library_favourite":true}`, ids[3])
	f.apply(f.owner, `{"caption":"Before the storm"}`, ids[2])
	f.apply(f.owner, `{"taken":{"at":"1999-12-31T23:59:30","offset":-300}}`, ids[2])
	f.apply(f.owner, `{"location":{"latitude":54.123456789,"longitude":-18.5}}`, ids[2])
	return ids, tag
}

func TestEveryChangeLeadsBack(t *testing.T) {
	f := open(t)
	ids, tag := f.differentPhotos()
	album, err := albums.NewRepository(f.pool).Create(t.Context(), f.UserID, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	f.apply(f.owner, `{"add_to_album":"`+album+`"}`, ids[3], ids[1], ids[2])
	cover := ids[1]
	if err := albums.NewRepository(f.pool).Change(t.Context(), f.UserID, album, albums.Change{Cover: &cover}); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		change             string
		changed, unchanged int
		// has is in what one of the photos is afterwards.
		has string
	}{
		{`{"favourite":true}`, 3, 1, "marks " + f.UserID + " t 4"},
		{`{"favourite":false}`, 1, 3, ""},
		{`{"library_favourite":true}`, 3, 1, "library t"},
		{`{"rating":5}`, 4, 0, " 5"},
		{`{"rating":4}`, 2, 2, " 4"},
		{`{"rating":null}`, 2, 2, ""},
		{`{"add_tags":["Dog"]}`, 2, 2, "Dog of person"},
		{`{"add_tags":["` + tag["Sea"] + `","Wind","Boat"]}`, 4, 0, "own Boat, Sea, Wind"},
		{`{"remove_tags":["sea"]}`, 3, 1, "hidden " + tag["Sea"]},
		{`{"remove_tags":["` + tag["Dog"] + `","Boat","Sunset"]}`, 3, 1, ""},
		{`{"remove_tags":["Nobody has this"]}`, 0, 4, ""},
		{`{"add_to_album":"` + album + `"}`, 1, 3, "Holiday 4"},
		{`{"remove_from_album":"` + album + `"}`, 3, 1, ""},
		{`{"taken":{"at":"2001-02-03T04:05"}}`, 4, 0, "date 2001-02-03 04:05:00 correction"},
		{`{"taken":{"at":"1999-12-31T23:59:30","offset":-300}}`, 3, 1, "date 1999-12-31 23:59:30 -300 correction"},
		{`{"taken":{"at":"2001-02-03"}}`, 4, 0, "date 2001-02-03 00:00:00 corrected day"},
		{`{"taken":{"at":"2001-02-03","offset":60}}`, 4, 0, "date 2001-02-03 00:00:00 60 corrected day"},
		{`{"taken":{"shift_minutes":-90}}`, 2, 2, "date 2024-07-19 12:33:07.25 120 correction"},
		{`{"taken":{"shift_minutes":2880}}`, 3, 1, "date 2020-01-04 00:00:00 corrected day"},
		{`{"taken":null}`, 1, 3, ""},
		{`{"location":{"latitude":50,"longitude":20}}`, 4, 0, "shown POINT(20 50) exact manual"},
		{`{"location":{"place":11}}`, 4, 0, "shown POINT(18.8 54.6) exact manual"},
		{`{"location":{"none":true}}`, 4, 0, "place source hidden shown"},
		{`{"location":null}`, 1, 3, ""},
		{`{"caption":""}`, 2, 0, "caption ''"},
		{`{"caption":"Sea"}`, 2, 0, "caption 'Sea'"},
		{`{"caption":null}`, 1, 1, ""},
		{`{"trash":true}`, 4, 0, "trash_pending"},
	} {
		photos := ids
		if strings.Contains(test.change, "caption") {
			// A caption asks again what the AI service has said, which is nothing here.
			photos = []string{ids[0], ids[2]}
		}
		before := f.everything(photos...)
		result := f.apply(f.owner, test.change, photos...)
		if result.Changed != test.changed || result.Unchanged != test.unchanged || result.RefusedTotal != 0 || result.Pending != (test.change == `{"trash":true}`) {
			t.Errorf("%s: %+v", test.change, result)
		}
		after := f.everything(photos...)
		different := 0
		for id := range after {
			if after[id] != before[id] {
				different++
			}
		}
		if different != test.changed || !strings.Contains(strings.Join(slices.Collect(maps.Values(after)), "\n"), test.has) {
			t.Errorf("%s: %d photos are different, %q", test.change, different, after)
		}
		redo := f.takeBack(f.owner, result.Undo)
		f.sameAs(test.change+" taken back", before)
		if test.change == `{"trash":true}` {
			continue // The way back has ended the move, and nothing is left to do again.
		}
		undo := f.takeBack(f.owner, redo)
		f.sameAs(test.change+" done again", after)
		f.takeBack(f.owner, undo)
		f.sameAs(test.change+" taken back again", before)
	}
	testsupport.CheckPhotoTags(t, f.pool)
}

func TestAnUndoIsOnlyForWhatHasChanged(t *testing.T) {
	f := open(t)
	var ids []string
	for number := range 10 {
		ids = append(ids, f.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(number, ".jpg")}).AssetID)
	}
	f.apply(f.owner, `{"add_tags":["Sea"]}`, ids[:3]...)
	result := f.apply(f.owner, `{"add_tags":["Sea"]}`, append(ids, ids[0])...)
	if result.Changed != 7 || result.Unchanged != 3 || len(result.Undo) != 1 || !slices.Equal(result.Undo[0].Photos, ids[3:]) {
		t.Errorf("add a tag: %+v", result)
	}
	f.apply(f.owner, `{"rating":1}`, ids[:2]...)
	f.apply(f.owner, `{"rating":3}`, ids[2:5]...)
	undo := map[string]int{}
	for _, entry := range f.apply(f.owner, `{"rating":5}`, ids...).Undo {
		undo[string(entry.Change)] = len(entry.Photos)
	}
	if want := map[string]int{`{"rating":1}`: 2, `{"rating":3}`: 3, `{"rating":null}`: 5}; !maps.Equal(undo, want) {
		t.Errorf("undo %v, want %v", undo, want)
	}

	// The marks of others stay.
	ben := photochanges.Actor(f.SignIn(t, f.AddMember(t, "ben", "viewer")))
	before := f.query(`SELECT count(*)::text FROM carlina.asset_preference_states WHERE rating = 5`)
	if result := f.apply(ben, `{"rating":2}`, ids...); result.Changed != 10 {
		t.Errorf("a viewer has marks too: %+v", result)
	}
	if after := f.query(`SELECT count(*)::text FROM carlina.asset_preference_states WHERE rating = 5`); after != before {
		t.Errorf("%s photos have five stars, %s before", after, before)
	}
}

func TestASelectionHasToBeWhatThePersonSaw(t *testing.T) {
	f := open(t)
	for number := range 5 {
		f.AddPhoto(t, testsupport.Original{Name: fmt.Sprint(number, ".jpg")})
	}
	parsed, err := photochanges.Parse([]byte(`{"favourite":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var last photochanges.Progress
	expect := func(number int) (photochanges.Result, error) {
		return f.service.Apply(t.Context(), f.owner, photolist.Which{Selection: json.RawMessage(`{"all":[]}`), Expected: &number}, parsed,
			func(progress photochanges.Progress) { last = progress })
	}
	if _, err := expect(4); !errors.Is(err, photolist.OtherNumber(5)) {
		t.Errorf("another number: %v", err)
	}
	if marked := f.query(`SELECT count(*)::text FROM carlina.asset_preference_states`); marked != "0" {
		t.Errorf("%s photos have changed", marked)
	}
	if last.Of != 0 {
		t.Errorf("something has happened: %+v", last)
	}
	if result, err := expect(5); err != nil || result.Changed != 5 || last != (photochanges.Progress{Done: 5, Of: 5, Changed: true}) {
		t.Errorf("%+v, %v, at last %+v", result, err, last)
	}
}

// Each kind of change with the roles that may make it, and one that is refused.
// why a member may not do what the owner may do with a photo that the owner has added.
func why(change, role string) string {
	switch {
	case role == "viewer":
		return photochanges.NotAllowed
	case strings.Contains(change, "add_tags"):
		return photochanges.NewTag
	}
	return photochanges.NotYours
}

func TestWhoMayChangeWhat(t *testing.T) {
	f := open(t)
	actors := map[string]photochanges.Actor{"owner": f.owner}
	for _, role := range []string{"manager", "contributor", "viewer"} {
		actors[role] = photochanges.Actor(f.SignIn(t, f.AddMember(t, role, role)))
	}
	photo := f.AddUpload(t, testsupport.Session(f.owner), testsupport.Original{Name: "photo.jpg"}).AssetID
	album, err := albums.NewRepository(f.pool).Create(t.Context(), f.UserID, albums.New{Name: "Holiday", Library: f.LibraryID})
	if err != nil {
		t.Fatal(err)
	}
	f.apply(f.owner, `{"add_tags":["Known"]}`, photo)
	f.apply(f.owner, `{"remove_tags":["Known"]}`, photo)
	all := []string{"owner", "manager", "contributor", "viewer"}
	for change, may := range map[string][]string{
		`{"favourite":true}`:                          all,
		`{"rating":3}`:                                all,
		`{"library_favourite":true}`:                  all[:3],
		`{"add_tags":["Known"]}`:                      all[:3],
		`{"add_tags":["New of the ROLE"]}`:            all[:2],
		`{"caption":"Text"}`:                          all[:3],
		`{"taken":{"at":"2001-02-03T04:05"}}`:         all[:2],
		`{"location":{"latitude":50,"longitude":20}}`: all[:2],
		`{"trash":true}`:                              all[:2],
		`{"add_to_album":"` + album + `"}`:            all[:3],
	} {
		for role, actor := range actors {
			change := strings.Replace(change, "ROLE", role, 1)
			before := f.everything(photo)
			result, err := f.try(actor, change, photo)
			if slices.Contains(may, role) {
				if err != nil || result.Changed != 1 {
					t.Errorf("%s by the %s: %+v, %v", change, role, result, err)
				}
				f.takeBack(actor, result.Undo)
			} else if reason := why(change, role); !(errors.Is(err, albums.ErrNotAllowed) && strings.Contains(change, "album")) &&
				(err != nil || !slices.Equal(result.Refused, []photochanges.Refusal{{ID: photo, Reason: reason}}) || result.RefusedTotal != 1 || result.Undo != nil) {
				t.Errorf("%s by the %s: %+v, %v, want %s", change, role, result, err, reason)
			}
			f.sameAs(change+" by the "+role, before)
		}
	}

	// People may correct and delete what they have added themselves.
	contributor := actors["contributor"]
	own := f.AddUpload(t, testsupport.Session(contributor), testsupport.Original{Name: "own.jpg"}).AssetID
	for _, change := range []string{`{"taken":{"at":"2001-02-03T04:05"}}`, `{"location":{"latitude":50,"longitude":20}}`, `{"trash":true}`} {
		before := f.everything(own)
		result := f.apply(contributor, change, own)
		if result.Changed != 1 {
			t.Errorf("%s with an own photo: %+v", change, result)
		}
		f.takeBack(contributor, result.Undo)
		f.sameAs(change+" with an own photo", before)
	}
	repository := photolist.New(f.pool)
	for id, may := range map[string]photolist.May{photo: {Change: true, Download: true}, own: {Change: true, Correct: true, Trash: true, Download: true}} {
		if details, err := repository.Details(t.Context(), contributor.UserID, id); err != nil || details.May != may {
			t.Errorf("a contributor may, according to the details: %+v, %v, want %+v", details.May, err, may)
		}
	}

	// Whoever only gets rounded positions would read the exact one in the undo.
	testsupport.Exec(t, f.pool, `UPDATE carlina.library_memberships SET location_precision = 'coarse' WHERE role = 'manager'`)
	if result := f.apply(actors["manager"], `{"location":null}`, photo); result.RefusedTotal != 1 || result.Refused[0].Reason != photochanges.NotAllowed {
		t.Errorf("a manager with rounded positions: %+v", result)
	}
}

// A photo that a person may not see is gone for them, like one that never was.
func TestNobodyChangesWhatTheyDoNotSee(t *testing.T) {
	for name, lose := range map[string]string{
		"the person has left":              `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE role = 'manager'`,
		"the owner of the source has left": `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE role = 'owner'`,
		"the source is disconnected":       `UPDATE carlina.source_bindings SET state = 'revoked'`,
		"the folder is not chosen":         `UPDATE carlina.source_selection_decisions SET action = 'exclude'`,
		"nobody has ever seen it":          ``,
	} {
		t.Run(name, func(t *testing.T) {
			f := open(t)
			photo := f.AddFolderPhoto(t, testsupport.Original{Name: "secret.jpg", SHA256: strings.Repeat("a", 64)}).AssetID
			f.apply(f.owner, `{"add_tags":["Secret"]}`, photo)
			tag := f.query(`SELECT node_id::text FROM carlina.active_tags WHERE label = 'Secret'`)
			manager := photochanges.Actor(f.SignIn(t, f.AddMember(t, "manager", "manager")))
			asked := photo
			if lose == "" {
				asked = "00000000-0000-4000-8000-000000000001"
			} else {
				testsupport.Change(t, f.pool, func(ctx context.Context, tx pgx.Tx) error {
					_, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
					if err == nil {
						_, err = tx.Exec(ctx, lose)
					}
					return err
				})
			}
			before := f.everything()
			for _, change := range []string{
				`{"favourite":true}`, `{"library_favourite":true}`, `{"rating":3}`, `{"add_tags":["New"]}`, `{"remove_tags":["Secret"]}`, `{"caption":"Text"}`,
				`{"taken":{"at":"2001-02-03T04:05"}}`, `{"location":{"none":true}}`, `{"trash":true}`, `{"restore":true}`,
			} {
				if result := f.apply(manager, change, asked); result.RefusedTotal != 1 || result.Refused[0] != (photochanges.Refusal{ID: asked, Reason: photochanges.Gone}) {
					t.Errorf("%s: %+v", change, result)
				}
			}
			f.sameAs(name, before)
			if created := f.query(`SELECT count(*)::text FROM carlina.active_tags WHERE label = 'New'`); created != "0" {
				t.Error("there is a new tag for photos that the person does not see")
			}
			if name == "the person has left" {
				if _, err := f.try(manager, `{"remove_tags":["`+tag+`"]}`, asked); !errors.Is(err, photolist.ErrNotFound) {
					t.Errorf("a tag of a library that the person has left: %v", err)
				}
			}
		})
	}
}

func TestAnEndedSessionChangesNothing(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "photo.jpg"}).AssetID
	stranger := f.owner
	stranger.UserID = f.AddMember(t, "ben", "owner")
	testsupport.Exec(t, f.pool, `UPDATE carlina.sessions SET revoked_at = now(), revocation_reason = 'logout'`)
	for who, actor := range map[string]photochanges.Actor{"signed out": f.owner, "with the session of somebody else": stranger} {
		for _, change := range []string{`{"favourite":true}`, `{"trash":true}`} {
			if _, err := f.try(actor, change, photo); !errors.Is(err, photochanges.ErrSignedOut) {
				t.Errorf("%s, %s: %v", who, change, err)
			}
		}
	}
}

// Somebody loses their rights at the moment in which they change a photo. The
// change waits for that, and then nothing happens.
func TestRightsThatEndMeanwhile(t *testing.T) {
	for name, end := range map[string]string{
		"the session":        `UPDATE carlina.sessions SET revoked_at = now(), revocation_reason = 'logout' WHERE user_id = $1::uuid`,
		"the membership":     `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = now() WHERE user_id = $1::uuid`,
		"the right to write": `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`,
	} {
		t.Run(name, func(t *testing.T) {
			f := open(t)
			photo := f.AddPhoto(t, testsupport.Original{Name: "photo.jpg"}).AssetID
			manager := photochanges.Actor(f.SignIn(t, f.AddMember(t, "manager", "manager")))
			f.apply(f.owner, `{"add_tags":["Sea"]}`, photo)
			before := f.everything()
			ending, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer ending.Rollback(t.Context()) //nolint:errcheck
			if _, err := ending.Exec(t.Context(), end, manager.UserID); err != nil {
				t.Fatal(err)
			}
			changes := []string{`{"library_favourite":true}`, `{"remove_tags":["Sea"]}`, `{"taken":{"at":"2001-02-03"}}`, `{"location":{"none":true}}`, `{"trash":true}`}
			var group sync.WaitGroup
			for _, change := range changes {
				group.Go(func() {
					result, err := f.try(manager, change, photo)
					if signedOut := errors.Is(err, photochanges.ErrSignedOut); signedOut != (name == "the session") || !signedOut && (err != nil || result.RefusedTotal != 1) {
						t.Errorf("%s: %+v, %v", change, result, err)
					}
				})
			}
			waiting := ""
			for start := time.Now(); waiting != fmt.Sprint(len(changes)) && time.Since(start) < 10*time.Second; time.Sleep(20 * time.Millisecond) {
				waiting = f.query(`SELECT count(*)::text FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`)
			}
			if waiting != fmt.Sprint(len(changes)) {
				t.Errorf("%s changes wait", waiting)
			}
			if err := ending.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			group.Wait()
			f.sameAs("the rights have ended", before)
		})
	}
}

// What people have done to a photo stays in its history, whatever a statement says.
func TestTheHistoryOfAPhotoStays(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "photo.jpg"}).AssetID
	for _, change := range []string{
		`{"favourite":true}`, `{"library_favourite":true}`, `{"add_tags":["Sea"]}`, `{"taken":{"at":"2001-02-03"}}`, `{"location":{"latitude":50,"longitude":20}}`,
	} {
		f.apply(f.owner, change, photo)
	}
	before := f.everything()
	for _, statement := range []string{
		`UPDATE carlina.asset_preference_revisions SET favorite = FALSE`,
		`DELETE FROM carlina.asset_preference_revisions`,
		`UPDATE carlina.asset_preference_states SET favorite = FALSE`,
		`UPDATE carlina.asset_preference_states SET generation = 2`,
		`DELETE FROM carlina.asset_preference_states`,
		`UPDATE carlina.library_asset_preference_revisions SET favorite = FALSE`,
		`DELETE FROM carlina.library_asset_preference_revisions`,
		`UPDATE carlina.library_asset_preference_states SET favorite = FALSE`,
		`UPDATE carlina.library_asset_preference_states SET generation = 2`,
		`DELETE FROM carlina.library_asset_preference_states`,
		`UPDATE carlina.capture_date_correction_revisions SET captured_local = '2002-02-03'`,
		`DELETE FROM carlina.capture_date_correction_revisions`,
		`UPDATE carlina.capture_date_correction_states SET generation = 2`,
		`UPDATE carlina.capture_date_correction_states SET active_correction_revision_id = NULL`,
		`UPDATE carlina.asset_location_authority_revisions SET release_policy = 'hidden'`,
		`DELETE FROM carlina.asset_location_authority_revisions`,
		`UPDATE carlina.asset_location_authority_states SET generation = 2`,
		`UPDATE carlina.user_tag_revisions SET request_id = 'other'`,
		`DELETE FROM carlina.user_tag_revisions`,
		`DELETE FROM carlina.user_tag_revision_members`,
		`INSERT INTO carlina.user_tag_revision_members (user_tag_revision_id, asset_id, library_id, node_id)
		SELECT user_tag_revision_id, asset_id, library_id, (SELECT node_id FROM carlina.active_tags WHERE label = 'animal') FROM carlina.user_tag_revisions`,
		`DELETE FROM carlina.user_tag_states`,
	} {
		if _, err := f.pool.Exec(t.Context(), statement); err == nil {
			t.Errorf("the database has let this through: %s", statement)
		}
	}
	f.sameAs("the history", before)
}

// Stars in the file count until somebody gives the photo others. The heart of the
// library has nothing to do with them.
func TestTheStarsOfAFile(t *testing.T) {
	f := open(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "photo.jpg"})
	testsupport.Exec(t, f.pool, `INSERT INTO carlina.photo_details (revision_id, library_id, rating) VALUES ($1::uuid, $2::uuid, 4)`, photo.RevisionID, f.LibraryID)
	stars := func(after string, want int) {
		t.Helper()
		page, err := photolist.New(f.pool).Page(t.Context(), f.UserID, photolist.Query{Limit: 10})
		if err != nil || len(page.Photos) != 1 || page.Photos[0].Rating != want {
			t.Errorf("after %s: %+v, %v, want %d stars", after, page.Photos, err, want)
		}
	}
	stars("nothing", 4)
	f.takeBack(f.owner, f.apply(f.owner, `{"library_favourite":true}`, photo.AssetID).Undo)
	stars("a heart that was taken back", 4)
	f.apply(f.owner, `{"rating":2}`, photo.AssetID)
	stars("two stars", 2)
	f.apply(f.owner, `{"rating":null}`, photo.AssetID)
	stars("no stars", 4)
}
