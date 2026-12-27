//go:build integration

package database_test

import (
	"context"
	"regexp"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// PostgreSQL does not look into the body of a PL/pgSQL function when a table or
// a function that it uses is dropped. The error would come later, from a
// trigger in the middle of somebody's work.
func TestFunctionsNameOnlyThingsThatExist(t *testing.T) {
	ctx := context.Background()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	known := make(map[string]bool)
	rows, err := pool.Query(ctx, `
		SELECT relname FROM pg_class WHERE relnamespace='carlina'::regnamespace
		UNION SELECT proname FROM pg_proc WHERE pronamespace='carlina'::regnamespace
		UNION SELECT typname FROM pg_type WHERE typnamespace='carlina'::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		known[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	// Names with a hyphen are labels of digests, such as 'carlina.a-label/v1'.
	reference := regexp.MustCompile(`carlina\.([a-z0-9_]+)(-?)`)
	rows, err = pool.Query(ctx, `SELECT proname, prosrc FROM pg_proc WHERE pronamespace='carlina'::regnamespace`)
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for rows.Next() {
		var name, body string
		if err := rows.Scan(&name, &body); err != nil {
			t.Fatal(err)
		}
		checked++
		for _, match := range reference.FindAllStringSubmatch(body, -1) {
			if match[2] == "" && !known[match[1]] {
				t.Errorf("function %s uses carlina.%s, which does not exist", name, match[1])
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if checked == 0 {
		t.Fatal("found no functions to check")
	}
}
