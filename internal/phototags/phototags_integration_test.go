//go:build integration

package phototags_test

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The lists read one table of tags. Whatever happens to a photo, the table says
// what its sources say.
func TestPhotoTagsFollowEveryChange(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	gallery := testsupport.NewGallery(t, pool, "photos")
	photo := gallery.AddPhoto(t, testsupport.Original{Name: "a.jpg"})
	person := gallery.SignIn(t, gallery.UserID)

	ids := map[string]string{}
	rows, _ := pool.Query(t.Context(), `SELECT node_key, node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id = $1::uuid`, gallery.LibraryID)
	var key, id string
	if _, err := pgx.ForEachRow(rows, []any{&key, &id}, func() error {
		ids[key] = id
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	named := func(keys []string) []string {
		t.Helper()
		found := make([]string, len(keys))
		for index, key := range keys {
			if found[index] = ids[key]; found[index] == "" {
				t.Fatalf("there is no tag %s", key)
			}
		}
		return found
	}
	has := func(when string, want map[string]string) {
		t.Helper()
		testsupport.CheckPhotoTags(t, pool)
		got := map[string]string{}
		rows, _ := pool.Query(t.Context(), `
			SELECT node_key, origin FROM carlina.photo_tags JOIN carlina.taxonomy_stable_nodes ON node_id = tag_id WHERE asset_id = $1::uuid`, photo.AssetID)
		var key, origin string
		if _, err := pgx.ForEachRow(rows, []any{&key, &origin}, func() error {
			got[key] = origin
			return nil
		}); err != nil || !maps.Equal(got, want) {
			t.Errorf("%s: tags are %v, want %v, %v", when, got, want, err)
		}
	}
	gives := func(keys ...string) {
		t.Helper()
		if err := testsupport.GiveTags(t.Context(), pool, person.UserID, person.SessionID, photo.AssetID, named(keys)...); err != nil {
			t.Fatal(err)
		}
	}
	hides := func(keys ...string) {
		t.Helper()
		testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
				INSERT INTO carlina.photo_corrections (asset_id, hidden_tags, changed_by) VALUES ($1::uuid, $2::uuid[], $3::uuid)
				ON CONFLICT (asset_id) DO UPDATE SET hidden_tags = excluded.hidden_tags`, photo.AssetID, named(keys), person.UserID); err != nil {
				return err
			}
			return phototags.Refresh(ctx, tx, []string{photo.AssetID})
		})
	}
	finds := func(selection string, want bool) {
		t.Helper()
		chosen, err := photolist.ParseSelection(selection)
		if err != nil {
			t.Fatal(err)
		}
		page, err := photolist.New(pool).Page(t.Context(), gallery.UserID, photolist.Query{Selection: chosen, Limit: 5})
		if err != nil || (len(page.Photos) == 1) != want {
			t.Errorf("%s finds %d photos, %v", selection, len(page.Photos), err)
		}
	}

	gives("subject.food")
	has("a tag of a person", map[string]string{"subject.food": "person"})
	testsupport.Change(t, pool, func(ctx context.Context, tx pgx.Tx) error {
		return descriptions.Store(ctx, tx, []descriptions.Result{{PhotoID: photo.AssetID, Version: photo.RevisionID, Model: "example",
			Detail: descriptions.Tags, Tags: named([]string{"subject.food", "subject.animal", "media.photograph"})}})
	})
	has("the same tag from both", map[string]string{"subject.food": "person", "subject.animal": "ai", "media.photograph": "ai"})
	gives("media.painting")
	has("another medium of a person", map[string]string{"subject.food": "ai", "subject.animal": "ai", "media.painting": "person"})
	for selection, want := range map[string]bool{
		`{"tag":%q,"from":"ai"}`: true, `{"tag":%q,"from":"people"}`: false, `{"tag":%q}`: true,
	} {
		finds(fmt.Sprintf(selection, ids["subject.food"]), want)
		finds(fmt.Sprintf(selection, ids["media.painting"]), want != (selection != `{"tag":%q}`))
	}
	finds(fmt.Sprintf(`{"tag":%q,"from":"ai","below":true}`, ids["subject"]), true)
	hides("subject.animal")
	has("a hidden tag", map[string]string{"subject.food": "ai", "media.painting": "person"})

	// Whoever hides a tag hides what is below it, also after the tag has moved.
	hides("subject")
	has("a hidden branch", map[string]string{"media.painting": "person"})
	taxonomy, err := tags.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := tags.Actor{UserID: person.UserID, SessionID: person.SessionID, CSRFHash: person.CSRFHash, RequestID: "move"}
	if _, err := taxonomy.ApplyTaxonomy(t.Context(), actor, tags.TaxonomyInput{LibraryID: gallery.LibraryID, ExpectedGeneration: 1,
		Operation: tags.TaxonomyMove, NodeID: ids["subject.animal"], ParentNodeID: ids["scene"], IdempotencyKey: "move"}); err != nil {
		t.Fatal(err)
	}
	has("a tag that has left the branch", map[string]string{"media.painting": "person", "subject.animal": "ai"})
	hides()
	gives("subject.plant")
	has("nothing hidden", map[string]string{"subject.food": "ai", "subject.animal": "ai", "media.photograph": "ai", "subject.plant": "person"})
}
