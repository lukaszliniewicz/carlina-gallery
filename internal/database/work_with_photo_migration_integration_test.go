//go:build integration

package database

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Tags and changed descriptions that were filed under an older version of a
// file come back, and nothing of their history is lost.
func TestMigration127JoinsTheHistoriesOfAllVersions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := Open(ctx, testpg.Empty(t), PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(ctx, pool, 126); err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "work-with-photo")
	person := gallery.SignIn(t, gallery.UserID)
	original := func(letter string) testsupport.Original {
		return testsupport.Original{ObjectKey: "originals/" + letter, SHA256: strings.Repeat(letter, 64), Bytes: 1, Width: 1, Height: 1}
	}
	first := gallery.AddPhoto(t, original("a"))
	second := gallery.ReplaceOriginal(t, first.AssetID, original("b"))
	gallery.ReplaceOriginal(t, first.AssetID, original("c"))

	// Two changes to the first version and two to the second. One used a key again,
	// and the other one has the ID of the first entry in its key. The third version
	// starts with nothing. The triggers of that time want whole commands, which this
	// test does not need.
	id := func(number int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", number) }
	chosen := "merged:" + id(1)
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		for number, change := range []struct {
			revisionID, key string
			generation      int
		}{{first.RevisionID, "one", 1}, {first.RevisionID, "two", 2}, {second.RevisionID, "one", 1}, {second.RevisionID, chosen, 2}} {
			if _, err := tx.Exec(ctx, `
				WITH tagged AS (
					INSERT INTO carlina.user_tag_revisions (user_tag_revision_id, asset_id, revision_id, library_id, generation, operation, taxonomy_version_id,
						taxonomy_generation, created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
					SELECT $9::uuid, $1::uuid, $2::uuid, library_id, $4, 'set', active_taxonomy_version_id, generation,
						$5::uuid, $6::uuid, 'test', $3, repeat('a', 64)
					FROM carlina.taxonomy_states WHERE library_id = $7::uuid
					RETURNING user_tag_revision_id
				), changed AS (
					INSERT INTO carlina.analysis_review_revisions (review_revision_id, asset_id, revision_id, library_id, generation,
						user_id, session_id, request_key, request_digest, snapshot)
					VALUES ($9::uuid, $1::uuid, $2::uuid, $7::uuid, $4, $5::uuid, $6::uuid, $3, repeat('a', 64),
						jsonb_build_object('caption_override', E' Caption\n' || $8::integer, 'landmark_override', jsonb_build_array('Lighthouse')))
					RETURNING review_revision_id
				), tags AS (
					INSERT INTO carlina.user_tag_states AS state (asset_id, revision_id, library_id, generation, head_user_tag_revision_id, active_user_tag_revision_id)
					SELECT $1::uuid, $2::uuid, $7::uuid, $4, user_tag_revision_id, user_tag_revision_id FROM tagged
					ON CONFLICT (asset_id, revision_id) DO UPDATE SET generation = excluded.generation,
						head_user_tag_revision_id = excluded.head_user_tag_revision_id, active_user_tag_revision_id = excluded.active_user_tag_revision_id
				)
				INSERT INTO carlina.analysis_review_states AS state (asset_id, revision_id, library_id, generation, head_id)
				SELECT $1::uuid, $2::uuid, $7::uuid, $4, review_revision_id FROM changed
				ON CONFLICT (asset_id, revision_id) DO UPDATE SET generation = excluded.generation, head_id = excluded.head_id`,
				first.AssetID, change.revisionID, change.key, change.generation, person.UserID, person.SessionID, gallery.LibraryID, number+1, id(number+1)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}

	var tagHistory, tagKeys, reviewKeys, words string
	if err := pool.QueryRow(ctx, `
		SELECT string_agg(entry.generation || CASE WHEN previous.generation IS NULL THEN '' ELSE '>' || previous.generation END
				|| CASE WHEN entry.user_tag_revision_id = state.active_user_tag_revision_id THEN ' active' ELSE '' END, ', ' ORDER BY entry.generation),
			string_agg(regexp_replace(entry.idempotency_key, ':.*', ''), ', ' ORDER BY entry.generation) || max(entry.idempotency_key) FILTER (WHERE entry.generation = 4)
		FROM carlina.user_tag_revisions AS entry
		JOIN carlina.user_tag_states AS state ON state.asset_id = entry.asset_id AND state.generation = 4
		LEFT JOIN carlina.user_tag_revisions AS previous ON previous.user_tag_revision_id = entry.supersedes_revision_id
		WHERE entry.asset_id = $1::uuid`, first.AssetID).Scan(&tagHistory, &tagKeys); err != nil {
		t.Fatal(err)
	}
	if tagHistory != "1, 2>1, 3>2, 4>3 active" || tagKeys != "merged, two, one, merged"+chosen {
		t.Errorf("history of the tags = %q with the keys %q", tagHistory, tagKeys)
	}
	if err := pool.QueryRow(ctx, `
		SELECT string_agg(regexp_replace(entry.request_key, ':.*', ''), ', ' ORDER BY entry.generation) || max(entry.request_key) FILTER (WHERE entry.generation = 4), min(state.search_text)
		FROM carlina.analysis_review_revisions AS entry
		JOIN carlina.analysis_review_states AS state ON state.asset_id = entry.asset_id AND state.generation = 4
		WHERE entry.asset_id = $1::uuid`, first.AssetID).Scan(&reviewKeys, &words); err != nil {
		t.Fatal(err)
	}
	if reviewKeys != "merged, two, one, merged"+chosen || words != "Caption 4 Lighthouse" {
		t.Errorf("history of the description has the keys %q and the words %q", reviewKeys, words)
	}
}
