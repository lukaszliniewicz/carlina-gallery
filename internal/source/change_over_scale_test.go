//go:build integration && scale && linux

package source_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

type scaleQueryKind int

const (
	scaleNoMarker scaleQueryKind = iota
	scaleBindingLocked
	scaleCommit
)

type scaleTimer struct {
	mu            sync.Mutex
	armed         bool
	active        bool
	locked        bool
	start         time.Time
	end           time.Time
	kinds         map[*pgx.Conn]scaleQueryKind
	bindingLocked chan struct{}
}

func (timer *scaleTimer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	timer.mu.Lock()
	defer timer.mu.Unlock()
	kind := scaleNoMarker
	switch {
	case timer.armed && len(data.Args) >= 2 && strings.Contains(fmt.Sprint(data.Args[0]), "carlina.nextcloud.connector:"):
		timer.armed = false
		timer.active = true
		timer.start = time.Now()
	case timer.active && !timer.locked && strings.Contains(data.SQL, "FOR SHARE OF person, membership"):
		timer.locked = true
		close(timer.bindingLocked)
	case timer.active && strings.EqualFold(strings.TrimSpace(data.SQL), "commit"):
		kind = scaleCommit
	}
	if timer.kinds == nil {
		timer.kinds = map[*pgx.Conn]scaleQueryKind{}
	}
	timer.kinds[conn] = kind
	return ctx
}

func (timer *scaleTimer) TraceQueryEnd(_ context.Context, conn *pgx.Conn, _ pgx.TraceQueryEndData) {
	timer.mu.Lock()
	defer timer.mu.Unlock()
	if timer.kinds[conn] == scaleCommit {
		timer.end = time.Now()
	}
	delete(timer.kinds, conn)
}

// It runs with scripts/test-db.sh -tags=integration,scale.
func TestChangeOverOf100000Files(t *testing.T) {
	timer := &scaleTimer{bindingLocked: make(chan struct{})}
	config, err := pgxpool.ParseConfig(testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = timer
	config.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	g := newGalleryIn(t, pool)
	readyForChangeOver(t, g)

	const files = 100_000
	rootID := "00000000-0000-4000-8000-000000000101"
	if err := pgx.BeginFunc(t.Context(), g.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		statements := []struct {
			sql  string
			args []any
		}{
			{`INSERT INTO carlina.source_folders (folder_id, source_binding_id, external_id, path, etag, listed_etag)
			 VALUES ('` + rootID + `', $1::uuid, 'fileid:scale-root', '/Photos', '"root"', '"root"')`, []any{g.nextcloud}},
			{`INSERT INTO carlina.source_folders (folder_id, source_binding_id, parent_id, external_id, path, etag, listed_etag)
			 SELECT md5('co-folder ' || n)::uuid, $1::uuid, '` + rootID + `'::uuid,
				'fileid:co-folder-' || n, '/Photos/folder-' || lpad(n::text, 3, '0'), '"folder-' || n || '"', '"folder-' || n || '"'
			 FROM generate_series(1, 100) AS n`, []any{g.nextcloud}},
			{`INSERT INTO carlina.source_objects (
				source_object_id, source_binding_id, source_grant_id, connector_account_id, library_id, folder_id,
				external_id, identity_kind, path, name, etag, media_type, content_length, modified_at
			 ) SELECT md5('co-object ' || n)::uuid, $1::uuid, $1::uuid, $2::uuid, $3::uuid,
				md5('co-folder ' || ((n - 1) % 100 + 1))::uuid,
				'fileid:' || n, 'fileid',
				'/Photos/folder-' || lpad(((n - 1) % 100 + 1)::text, 3, '0') || '/file-' || lpad(n::text, 6, '0') || '.jpg',
				'file-' || lpad(n::text, 6, '0') || '.jpg', '"etag-' || n || '"', 'image/jpeg',
				4000000 + n, timestamptz '2024-01-01 00:00:00+00' + n * interval '1 second'
			 FROM generate_series(1, $4) AS n`, []any{g.nextcloud, g.account, g.library, files}},
			{`UPDATE carlina.source_objects SET handled_version = version WHERE source_binding_id = $1::uuid`, []any{g.nextcloud}},
			{`INSERT INTO carlina.assets (asset_id, library_id)
			 SELECT md5('co-asset ' || n)::uuid, $1::uuid FROM generate_series(1, $2) AS n`, []any{g.library, files}},
			{`INSERT INTO carlina.source_assets (source_object_id, source_binding_id, source_grant_id, connector_account_id, library_id, asset_id)
			 SELECT md5('co-object ' || n)::uuid, $1::uuid, $1::uuid, $3::uuid, $2::uuid, md5('co-asset ' || n)::uuid
			 FROM generate_series(1, $4) AS n`, []any{g.nextcloud, g.library, g.account, files}},
			{`INSERT INTO carlina.source_selection_decisions (
				source_object_id, policy_id, source_binding_id, normalized_path, action
			 ) SELECT md5('co-object ' || n)::uuid, binding.active_policy_id, $1::uuid,
				'/folder-' || lpad(((n - 1) % 100 + 1)::text, 3, '0') || '/file-' || lpad(n::text, 6, '0') || '.jpg', 'include'
			 FROM generate_series(1, $2) AS n CROSS JOIN carlina.source_bindings AS binding
			 WHERE binding.source_binding_id = $1::uuid`, []any{g.nextcloud, files}},
		}
		for _, statement := range statements {
			if _, err := tx.Exec(t.Context(), statement.sql, statement.args...); err != nil {
				return fmt.Errorf("%w\n%s", err, statement.sql)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.pool.Exec(t.Context(), `ANALYZE carlina.source_objects, carlina.source_folders, carlina.source_assets,
		carlina.source_selection_decisions, carlina.assets`); err != nil {
		t.Fatal(err)
	}

	// The comparison opens up to 1,000 files. Make them exist, as sparse files.
	rows, err := g.pool.Query(t.Context(), `
		WITH files AS (
			SELECT path, content_length, modified_at,
				row_number() OVER (ORDER BY path, source_object_id) - 1 AS number,
				count(*) OVER () AS total
			FROM carlina.source_objects
			WHERE source_binding_id = $1::uuid AND state = 'active' AND mutation_state = 'active'
		)
		SELECT path, content_length, modified_at FROM files
		WHERE total <= $2 OR number = 0 OR (number * $2 / total) <> ((number - 1) * $2 / total)
		ORDER BY number LIMIT $2`, g.nextcloud, 1000)
	if err != nil {
		t.Fatal(err)
	}
	type sample struct {
		Path       string
		Bytes      int64
		ModifiedAt time.Time
	}
	samples, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sample])
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 1000 {
		t.Fatalf("compared files = %d, want 1000", len(samples))
	}
	for _, one := range samples {
		place := filepath.Join(g.folder, filepath.FromSlash(strings.TrimPrefix(one.Path, "/Photos")))
		if err := os.MkdirAll(filepath.Dir(place), 0o700); err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(place, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(one.Bytes); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(place, one.ModifiedAt, one.ModifiedAt); err != nil {
			t.Fatal(err)
		}
	}

	timer.mu.Lock()
	timer.armed = true
	timer.mu.Unlock()
	type outcome struct {
		look    source.ChangeOverLook
		binding source.Binding
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		look, binding, err := g.sources.ChangeOver(t.Context(), g.session, g.nextcloud,
			source.ChangeOverInput{RootID: "photos", Path: "/"}, "change-over-scale")
		done <- outcome{look, binding, err}
	}()
	select {
	case <-timer.bindingLocked:
	case result := <-done:
		t.Fatalf("change-over ended before locking its source: %+v", result)
	}
	type probeResult struct {
		wait time.Duration
		err  error
	}
	waiting := make(chan probeResult, 1)
	go func() {
		started := time.Now()
		tx, err := g.pool.Begin(t.Context())
		if err == nil {
			_, err = tx.Exec(t.Context(), `SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE`, g.nextcloud)
			_ = tx.Rollback(t.Context())
		}
		waiting <- probeResult{time.Since(started), err}
	}()
	readStarted := time.Now()
	var kindDuring string
	if err := g.pool.QueryRow(t.Context(), `SELECT kind FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, g.nextcloud).Scan(&kindDuring); err != nil {
		t.Fatal(err)
	}
	readDuration := time.Since(readStarted)
	result := <-done
	probe := <-waiting
	if result.err != nil {
		t.Fatalf("change-over: %v (look %+v)", result.err, result.look)
	}
	if probe.err != nil {
		t.Fatalf("source lock probe: %v", probe.err)
	}
	if result.look != (source.ChangeOverLook{LookedAt: 1000, Same: 1000}) {
		t.Fatalf("look = %+v", result.look)
	}
	if kindDuring != "nextcloud_dav" {
		t.Fatalf("a read during the transaction saw %q, want the old source", kindDuring)
	}
	timer.mu.Lock()
	transactionDuration := timer.end.Sub(timer.start)
	timer.mu.Unlock()
	if transactionDuration <= 0 {
		t.Fatal("the transaction was not timed")
	}
	t.Logf("change-over of %d files: transaction %v; read during it %v; waiting for the source lock %v",
		files, transactionDuration, readDuration, probe.wait)
	var invalid int
	if err := g.pool.QueryRow(t.Context(), `
		SELECT count(*) FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND (identity_kind <> 'local_statx' OR source_grant_id IS NOT NULL OR path LIKE '/Photos/%')`,
		g.nextcloud).Scan(&invalid); err != nil || invalid != 0 {
		t.Fatalf("files not rewritten: %d, %v", invalid, err)
	}
	var photos int
	if err := g.pool.QueryRow(t.Context(), `SELECT count(*) FROM carlina.source_assets
		WHERE source_binding_id = $1::uuid AND source_grant_id IS NULL AND connector_account_id IS NULL`, g.nextcloud).Scan(&photos); err != nil || photos != files {
		t.Fatalf("photos without Nextcloud provenance = %d, %v", photos, err)
	}
}
