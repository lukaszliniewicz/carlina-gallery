//go:build integration

package changelist_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestTheLogHasPagesAndForgets(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	gallery := testsupport.NewGallery(t, pool, "photos")
	program := changelog.Actor{UserID: gallery.UserID, ProgramID: gallery.ConnectProgram(t, gallery.UserID, "Claude").SessionID}
	photo := gallery.AddPhoto(t, testsupport.Original{}).AssetID
	log := changelist.New(pool)
	for number := range 120 {
		if err := pgx.BeginFunc(t.Context(), pool, func(transaction pgx.Tx) error {
			return changelog.Write(t.Context(), transaction, program, changelog.Entry{
				About: changelog.Photos, Change: map[string]int{"rating": number}, Photos: []string{photo},
				Undo: []changelog.Step{{Photos: []string{photo}, LeftAs: []int64{-1}, Change: json.RawMessage(`{"rating":null}`)}},
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Several at the same moment are still in one order.
	testsupport.Exec(t, pool, `UPDATE carlina.change_log SET at = date_trunc('hour', at) WHERE (change->>'rating')::integer BETWEEN 30 AND 90`)
	seen := map[string]bool{}
	var pages []int
	before := ""
	for range 5 {
		page, err := log.Page(t.Context(), changelog.Actor{UserID: gallery.UserID}, before)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, len(page.Changes))
		for _, change := range page.Changes {
			seen[string(change.Change)] = true
		}
		if before = page.Next; before == "" {
			break
		}
	}
	if fmt.Sprint(pages) != "[50 50 20]" || len(seen) != 120 {
		t.Errorf("pages of %v with %d changes", pages, len(seen))
	}
	if _, err := log.Page(t.Context(), program, "yesterday"); err == nil {
		t.Error("a page after nothing")
	}

	page, err := log.Page(t.Context(), program, "")
	if err != nil {
		t.Fatal(err)
	}
	old, kept := page.Changes[0].ID, page.Changes[1].ID
	testsupport.Exec(t, pool, `UPDATE carlina.change_log SET at = now() - CASE WHEN change_id = $1::uuid THEN interval '89 days' ELSE interval '91 days' END`, kept)
	if err := log.Forget(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Find(t.Context(), program, old); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("after 91 days: %v", err)
	}
	if entry, err := log.Find(t.Context(), program, kept); err != nil || len(entry.Undo) != 1 || entry.Undo[0].LeftAs[0] != -1 || !strings.Contains(string(entry.Undo[0].Change), "null") {
		t.Errorf("after 89 days: %+v, %v", entry, err)
	}
	var steps int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.change_log_undo`).Scan(&steps); err != nil || steps != 1 {
		t.Errorf("%d steps are left, %v", steps, err)
	}
}
