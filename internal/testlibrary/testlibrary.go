// Package testlibrary fills a test database with the photos of an invented
// family: people, folders, dates, places, tags, albums and a trash, as many
// photos as a test wants. It shows how a query behaves in a grown gallery.
//
// "make dev-seed PHOTOS=100000" puts the same library into the development
// gallery, with pictures.
package testlibrary

import (
	"context"
	"crypto/md5"
	_ "embed"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

//go:embed library.sql
var script string

//go:embed vectors.sql
var vectors string

//go:embed faces.sql
var faces string

// CSRFHash belongs to the session of every person.
const CSRFHash = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// Library is a filled database that is dropped after the test.
type Library struct {
	Pool *pgxpool.Pool
	url  string
}

// New needs a few seconds, and a minute and a half for 100,000 photos.
func New(t testing.TB, size int) *Library {
	t.Helper()
	library := &Library{url: testdb.URL(t)}
	pool, err := database.Open(t.Context(), library.url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	library.Pool = pool
	if err := run(t.Context(), library.url, script, size); err != nil {
		t.Fatalf("fill the library: %v", err)
	}
	if _, err := photos.Repair(t.Context(), pool); err != nil {
		t.Fatalf("list the photos of the library: %v", err)
	}
	library.Tidy(t)
	return library
}

// Tidy makes the tables ready for a count of pages. VACUUM leaves pages for later while
// PostgreSQL looks at some other table by itself, so this repeats it until few are left.
func (library *Library) Tidy(t testing.TB) {
	t.Helper()
	statement := `VACUUM ANALYZE`
	for range 60 {
		if _, err := library.Pool.Exec(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
		rows, _ := library.Pool.Query(t.Context(), `
			SELECT oid::regclass::text FROM pg_class
			WHERE relkind = 'r' AND relnamespace = 'carlina'::regnamespace AND relpages > 50 AND relallvisible < 0.97 * relpages`)
		untidy, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		if len(untidy) == 0 {
			return
		}
		statement = `VACUUM ` + strings.Join(untidy, ", ")
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("tables cannot be tidied: %s", statement)
}

// AddVectors lets a search model know all photos, with 768 numbers for each.
func (library *Library) AddVectors(t testing.TB) {
	t.Helper()
	if err := run(t.Context(), library.url, vectors, 0); err != nil {
		t.Fatalf("add vectors to the library: %v", err)
	}
}

// AddFaces puts people into the photos.
func (library *Library) AddFaces(t testing.TB) {
	t.Helper()
	if err := run(t.Context(), library.url, faces, 0); err != nil {
		t.Fatalf("add faces to the library: %v", err)
	}
}

// AddPlaces tells the photos where they are, which takes some seconds.
func (library *Library) AddPlaces(t testing.TB) {
	t.Helper()
	if err := placenames.Fill(t.Context(), library.Pool); err != nil {
		t.Fatal(err)
	}
	library.Tidy(t)
}

// run uses a connection of its own, because a script leaves settings and
// functions behind.
func run(ctx context.Context, url, script string, size int) error {
	connection, err := pgx.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer connection.Close(ctx) //nolint:errcheck
	if _, err := connection.Exec(ctx, `SELECT set_config('library.photos', $1, false)`, fmt.Sprint(size)); err != nil {
		return err
	}
	if _, err := connection.PgConn().Exec(ctx, script).ReadAll(); err != nil {
		return err
	}
	_, err = connection.Exec(ctx, `VACUUM ANALYZE`)
	return err
}

// ID returns the ID of the n-th thing of a kind, counted from 1. The kinds are
// in library.sql, for example "person", "session", "library", "photo" and "album".
func ID(kind string, n int) string {
	id := md5.Sum(fmt.Appendf(nil, "%s %d", kind, n)) //nolint:gosec // only has to be the same every time
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x0f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
}
