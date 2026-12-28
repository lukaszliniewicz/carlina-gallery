//go:build integration

package testlibrary_test

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testlibrary"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// The library is written with the triggers of the database off. That also turns
// foreign keys off, so they are checked here.
func TestLibraryFitsTogether(t *testing.T) {
	library := testlibrary.New(t, 2000)
	library.AddFaces(t)
	rows, err := library.Pool.Query(t.Context(), `
		SELECT conrelid::regclass::text, confrelid::regclass::text, pg_get_constraintdef(oid),
			(SELECT string_agg(format('child.%I = parent.%I', a.attname, b.attname), ' AND ')
			 FROM unnest(conkey, confkey) AS pair (here, there)
			 JOIN pg_attribute AS a ON a.attrelid = conrelid AND a.attnum = here
			 JOIN pg_attribute AS b ON b.attrelid = confrelid AND b.attnum = there),
			(SELECT string_agg(format('child.%I IS NOT NULL', a.attname), ' AND ')
			 FROM unnest(conkey) AS here JOIN pg_attribute AS a ON a.attrelid = conrelid AND a.attnum = here)
		FROM pg_constraint WHERE contype = 'f' AND connamespace = 'carlina'::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ Child, Parent, Definition, Same, Complete string }
	keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[key])
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		var lost int
		if err := library.Pool.QueryRow(t.Context(), fmt.Sprintf(
			`SELECT count(*) FROM %s AS child WHERE %s AND NOT EXISTS (SELECT FROM %s AS parent WHERE %s)`,
			key.Child, key.Complete, key.Parent, key.Same)).Scan(&lost); err != nil {
			t.Fatal(err)
		}
		if lost != 0 {
			t.Errorf("%d rows of %s have no %s: %s", lost, key.Child, key.Parent, key.Definition)
		}
	}
	for table, least := range map[string]int{
		"assets": 2000, "source_objects": 1900, "source_folders": 90, "asset_locations": 600, "previews": 4400, "user_tag_states": 700, "photo_tags": 700,
		"album_photos": 100, "asset_preference_states": 200, "faces": 2500, "people": 500, "exemplars": 1000, "people_pairs": 10,
	} {
		var count int
		if err := library.Pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.`+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count < least {
			t.Errorf("%s has %d rows, want at least %d", table, count, least)
		}
	}
	testsupport.CheckPhotoTags(t, library.Pool)
	var astray int
	if err := library.Pool.QueryRow(t.Context(), `
		SELECT count(*) FROM carlina.source_objects AS file
		JOIN carlina.source_bindings AS source USING (source_binding_id)
		JOIN carlina.source_selection_decisions AS decision USING (source_object_id)
		LEFT JOIN carlina.source_folders AS folder USING (folder_id)
		WHERE file.path <> coalesce(source.local_root_path, source.root_reference) || decision.normalized_path
			OR file.path IS DISTINCT FROM folder.path || '/' || file.name`).Scan(&astray); err != nil || astray != 0 {
		t.Errorf("%d files are not where their source is, %v", astray, err)
	}
	var owner string
	if err := library.Pool.QueryRow(t.Context(), `SELECT display_name FROM carlina.users WHERE user_id = $1::uuid`,
		testlibrary.ID("person", 2)).Scan(&owner); err != nil || owner != "Ben" {
		t.Errorf("the second person is %q, %v", owner, err)
	}
}
