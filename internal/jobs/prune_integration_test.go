//go:build integration

package jobs

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// A table that points to jobs and is not on the list would stop the deletion of
// finished jobs, and one without an index makes it read the table for every job.
func TestFinishedJobsAreDeletedWithAllPointersInMind(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	type pointer struct {
		Column  string
		Indexed bool
	}
	rows, err := pool.Query(t.Context(), `
		SELECT DISTINCT relation.relname || '.' || attribute.attname, EXISTS (
			SELECT FROM pg_index AS index
			WHERE index.indrelid = key.conrelid AND index.indkey[0] = key.conkey[1] AND index.indpred IS NULL
		)
		FROM pg_constraint AS key
		JOIN pg_class AS relation ON relation.oid = key.conrelid
		JOIN pg_attribute AS attribute ON attribute.attrelid = key.conrelid AND attribute.attnum = key.conkey[1]
		WHERE key.contype = 'f' AND key.confdeltype = 'a'
		  AND key.confrelid IN ('carlina.jobs'::regclass, 'carlina.job_attempts'::regclass)
		ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	pointers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[pointer])
	if err != nil {
		t.Fatal(err)
	}
	var columns []string
	for _, found := range pointers {
		columns = append(columns, found.Column)
		if !found.Indexed {
			t.Errorf("%s has no index", found.Column)
		}
	}
	// RESTRICT stops a deletion too.
	var restricted int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_constraint
		WHERE contype = 'f' AND confdeltype = 'r' AND confrelid = 'carlina.jobs'::regclass`).Scan(&restricted); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(columns, references) || restricted != 0 {
		t.Errorf("columns that point to jobs = %q and %d restricted, want %q", columns, restricted, references)
	}
	// The query itself has to be valid.
	repository, err := New(pool, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.DeleteFinished(t.Context(), "media.preview", 1); err != nil {
		t.Fatal(err)
	}
}
