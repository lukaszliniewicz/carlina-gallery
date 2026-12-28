//go:build integration

package database

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Only the newest entry of the old chain counts.
func TestMigration169KeepsWhatPeopleHaveCorrected(t *testing.T) {
	pool, err := Open(t.Context(), testpg.Empty(t), PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := applyMigrationsThrough(t.Context(), pool, 168); err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "previews")
	session := gallery.SignIn(t, gallery.UserID)
	var photos []string
	for index, reviews := range [][]string{
		{`{"caption_override": "Earlier"}`, `{"caption_override": "Our  cafe` + "\u0301" + `", "text_override": "", "landmark_override": ["Pier", "Old lighthouse"], "blocked_landmark_names": ["pier"],
			"blocked_node_ids": ["00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"]}`},
		{`{"landmark_override": [], "blocked_node_ids": null}`},
		{`{"blocked_landmark_names": ["OLD lighthouse"], "text_override": null}`},
		{`{"blocked_landmark_names": ["Somewhere else"]}`},
	} {
		photo := gallery.AddPhoto(t, testsupport.Original{Name: fmt.Sprintf("%d.jpg", index)})
		photos = append(photos, photo.AssetID)
		for generation, review := range reviews {
			// The triggers of the time ask for more than this.
			if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
				if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
					return err
				}
				if _, err := tx.Exec(t.Context(), `
					WITH entry AS (
						INSERT INTO carlina.analysis_review_revisions (review_revision_id, asset_id, revision_id, library_id, generation, user_id, session_id,
							request_key, request_digest, snapshot, created_at)
						VALUES (gen_random_uuid(), $1::uuid, $2::uuid, $3::uuid, $4::bigint, $5::uuid, $6::uuid, gen_random_uuid()::text, repeat('a', 64), $7::jsonb, '2026-01-02 03:04:05Z')
						RETURNING review_revision_id
					)
					INSERT INTO carlina.analysis_review_states (asset_id, library_id, generation, head_id)
					SELECT $1::uuid, $3::uuid, $4::bigint, review_revision_id FROM entry
					ON CONFLICT (asset_id) DO UPDATE SET generation = excluded.generation, head_id = excluded.head_id`,
					photo.AssetID, photo.RevisionID, gallery.LibraryID, generation+1, gallery.UserID, session.SessionID, review); err != nil {
					return err
				}
				_, err := tx.Exec(t.Context(), `
					INSERT INTO carlina.photo_descriptions (asset_id, revision_id, detail, shown, model, text)
					VALUES ($1::uuid, $2::uuid, 'landmarks', TRUE, 'example', E'Old Lighthouse\nNew Bridge') ON CONFLICT DO NOTHING`, photo.AssetID, photo.RevisionID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := applyMigrationsThrough(t.Context(), pool, 169); err != nil {
		t.Fatal(err)
	}
	rows, _ := pool.Query(t.Context(), `
		SELECT concat_ws(' | ', quote_nullable(caption), quote_nullable(text), quote_nullable(landmarks), hidden_tags, words,
			changed_at AT TIME ZONE 'UTC', changed_by = $1::uuid)
		FROM carlina.photo_corrections ORDER BY array_position($2::uuid[], asset_id)`, gallery.UserID, photos)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	const end = " | 2026-01-02 03:04:05 | t"
	want := []string{
		"'Our  café' | '' | 'Pier\nOld lighthouse' | {00000000-0000-4000-8000-000000000001,00000000-0000-4000-8000-000000000002} | our café pier old lighthouse" + end,
		"NULL | NULL | '' | {} |  " + end,
		"NULL | NULL | 'New Bridge' | {} |  new bridge" + end,
		"NULL | NULL | NULL | {} |  " + end,
	}
	if fmt.Sprintf("%q", got) != fmt.Sprintf("%q", want) {
		t.Errorf("got %q,\nwant %q", got, want)
	}
}
