//go:build integration

package database

import (
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// oldDates is a library of version 137 in the time zone of Warsaw, with one photo
// for each way in which a date came about.
const oldDates = `
SET LOCAL session_replication_role = replica;
INSERT INTO carlina.users (user_id, display_name) VALUES (md5('user')::uuid, 'Somebody');
INSERT INTO carlina.stores (store_id, backend_key, kind) VALUES (md5('store')::uuid, 'dates', 'local');
INSERT INTO carlina.libraries (library_id, library_key, name, original_store_id) VALUES (md5('library')::uuid, 'dates', 'Dates', md5('store')::uuid);
INSERT INTO carlina.sessions (session_id, user_id, token_hash, csrf_hash, auth_revision, idle_expires_at, absolute_expires_at)
VALUES (md5('session')::uuid, md5('user')::uuid, repeat('a', 64), repeat('b', 64), 1, now() + interval '1 hour', now() + interval '1 hour');

CREATE TEMP TABLE photo ON COMMIT DROP AS
SELECT md5(name)::uuid AS id, * FROM (VALUES
    ('1 zone of the library', timestamptz '2024-07-01 10:00Z', timestamp '2024-07-01 12:00', NULL::smallint, NULL::timestamptz),
    ('2 offset',              '2024-07-01 06:30Z',             '2024-07-01 12:00',           330,            '2024-07-05 00:00Z'),
    ('3 corrected',           '2024-07-01 06:30Z',             '2024-07-01 12:00',           330,            NULL),
    ('4 only a moment',       '2010-06-01 22:30Z',             NULL,                         NULL,           NULL),
    ('5 name',                NULL,                            NULL,                         NULL,           '2024-07-05 00:00Z'),
    ('6 file',                NULL,                            NULL,                         NULL,           '2024-01-31 23:30Z')
) AS given (name, moment, clock, minutes, modified);
INSERT INTO carlina.assets (asset_id, library_id, current_revision_id) SELECT id, md5('library')::uuid, id FROM photo;
INSERT INTO carlina.blobs (blob_id, library_id, store_id, purpose, object_key, sha256, byte_length, media_type)
SELECT id, md5('library')::uuid, md5('store')::uuid, 'original', name, repeat(md5(name), 2), 1, 'image/jpeg' FROM photo;
INSERT INTO carlina.jobs (job_id, queue, kind, state, finished_at) SELECT id, 'media', 'media.inspect', 'succeeded', now() FROM photo;
INSERT INTO carlina.asset_revisions (revision_id, asset_id, library_id, blob_id, revision_number, source_filename, source_modified_at, media_type,
    byte_length, sha256, state, width, height, source_width, source_height, orientation, inspection_version, inspected_at, inspection_job_id,
    captured_at, captured_local, captured_offset_minutes)
SELECT id, id, md5('library')::uuid, id, 1, name, modified, 'image/jpeg', 1, repeat(md5(name), 2), 'ready', 1, 1, 1, 1, 1, 'test', now(), id,
    CASE WHEN name <> '1 zone of the library' THEN moment END, clock, minutes
FROM photo;

INSERT INTO carlina.asset_revision_date_facts (revision_id, asset_id, library_id, source, rule_version, status, confidence, captured_local, precision)
SELECT id, id, md5('library')::uuid, 'exif', 'exif-original-v1', 'unresolved_local', 'camera_reported', clock, NULL FROM photo WHERE name LIKE '1%'
UNION ALL
SELECT id, id, md5('library')::uuid, 'filename', 'filename-date-v1', 'unresolved_local', 'filename_structured', '2020-01-02', 'day' FROM photo WHERE name LIKE '5%';
INSERT INTO carlina.capture_timezone_policy_revisions (policy_revision_id, library_id, generation, canonical_zone, tzdata_version, resolver_version,
    created_by_user_id, created_by_session_id, request_id, interpretation_scope)
VALUES (md5('policy')::uuid, md5('library')::uuid, 1, 'Europe/Warsaw', '2026a', 'go-v1', md5('user')::uuid, md5('session')::uuid, 'test', 'exif-filename-v2');
INSERT INTO carlina.capture_timezone_policy_states (library_id, generation, active_policy_revision_id) VALUES (md5('library')::uuid, 1, md5('policy')::uuid);
INSERT INTO carlina.capture_timezone_policy_results (policy_revision_id, fact_revision_id, asset_id, library_id, source, rule_version, status, captured_local, resolved_at, offset_seconds)
SELECT md5('policy')::uuid, id, id, md5('library')::uuid, 'exif', 'exif-original-v1', 'resolved', clock, moment, 7200 FROM photo WHERE name LIKE '1%';
INSERT INTO carlina.capture_date_correction_revisions (correction_revision_id, asset_id, library_id, generation, operation, observed_revision_id,
    captured_local, resolved_at, offset_minutes, created_by_user_id, created_by_session_id, request_id, idempotency_key, command_sha256)
SELECT id, id, md5('library')::uuid, 1, 'set', id, '1999-12-31 23:59', '2000-01-01 04:59Z', -300, md5('user')::uuid, md5('session')::uuid, 'test', 'test', repeat('c', 64)
FROM photo WHERE name LIKE '3%';
INSERT INTO carlina.capture_date_correction_states (asset_id, library_id, generation, head_correction_revision_id, active_correction_revision_id)
SELECT id, md5('library')::uuid, 1, id, id FROM photo WHERE name LIKE '3%';`

func TestOldDatesKeepTheClockThatPeopleSaw(t *testing.T) {
	url := testpg.Empty(t)
	testpg.InstallExtensions(t, url)
	pool, err := Open(t.Context(), url, PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := applyMigrationsThrough(t.Context(), pool, 137); err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		_, err := tx.Conn().PgConn().Exec(t.Context(), oldDates).ReadAll()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(t.Context(), pool, 139); err != nil {
		t.Fatal(err)
	}
	if listed, err := photos.Repair(t.Context(), pool); err != nil || listed != 6 {
		t.Fatalf("listed %d photos, %v", listed, err)
	}
	rows, _ := pool.Query(t.Context(), `
		SELECT concat_ws(' ', name || ':', taken_at, taken_offset, taken_from) FROM carlina.listed_photos ORDER BY name`)
	dates, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{
		"1 zone of the library: 2024-07-01 12:00:00 camera",
		"2 offset: 2024-07-01 12:00:00 330 camera",
		"3 corrected: 1999-12-31 23:59:00 -300 correction",
		"4 only a moment: 2010-06-02 00:30:00 camera",
		"5 name: 2020-01-02 00:00:00 day in name",
		"6 file: 2024-02-01 00:30:00 60 file",
	}; !slices.Equal(dates, want) {
		t.Errorf("dates = %q, want %q", dates, want)
	}
}
