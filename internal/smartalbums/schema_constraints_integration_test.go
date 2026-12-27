//go:build integration

package smartalbums

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestSmartAlbumSchemaConstraintsAndPublicationFences(t *testing.T) {
	fixture := openSmartAlbumFixture(t)
	ctx := context.Background()
	repository, err := NewRepository(fixture.Pool)
	if err != nil {
		t.Fatal(err)
	}
	created, err := repository.Apply(ctx, fixture.Owner, Input{LibraryID: fixture.Library, Operation: Create, Name: "SQL constraints", Expression: Expression{FilenameTerms: []string{"photo"}, Sort: SortCaptureOldest}, IdempotencyKey: "smart-sql-create"})
	if err != nil {
		t.Fatal(err)
	}

	assertSmartAlbumSQLState(t, ctx, fixture, "23514", `INSERT INTO carlina.smart_albums(library_id) VALUES($1::uuid)`, fixture.Library)
	assertSmartAlbumSQLState(t, ctx, fixture, "23503", `INSERT INTO carlina.smart_album_revisions(smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,exact_tag_node_ids,tag_branch_node_ids,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,2,'rename',$3::uuid,'Bad provenance',false,1,$4::text[],$5::uuid[],$6::uuid[],'capture_oldest',$7::uuid,$8::uuid,'smart-bad-provenance','smart-bad-provenance',$9)`, created.Album.ID, fixture.Library, created.Album.HeadRevisionID, []string{"photo"}, []string{}, []string{}, fixture.ViewerID, fixture.Owner.SessionID, strings.Repeat("a", 64))

	invalids := []struct {
		name  string
		query string
		args  []any
	}{
		{name: "noncanonical term", query: `INSERT INTO carlina.smart_album_revisions(smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,exact_tag_node_ids,tag_branch_node_ids,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,2,'rename',$3::uuid,'Noncanonical term',false,1,$4::text[],$5::uuid[],$6::uuid[],'capture_oldest',$7::uuid,$8::uuid,'smart-noncanonical-term','smart-noncanonical-term',$9)`, args: []any{created.Album.ID, fixture.Library, created.Album.HeadRevisionID, []string{" Photo"}, []string{}, []string{}, fixture.Owner.UserID, fixture.Owner.SessionID, strings.Repeat("b", 64)}},
		{name: "tag cap", query: `INSERT INTO carlina.smart_album_revisions(smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,exact_tag_node_ids,tag_branch_node_ids,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,2,'rename',$3::uuid,'Tag cap',false,1,$4::text[],$5::uuid[],$6::uuid[],'capture_oldest',$7::uuid,$8::uuid,'smart-tag-cap','smart-tag-cap',$9)`, args: []any{created.Album.ID, fixture.Library, created.Album.HeadRevisionID, []string{"photo"}, smartAlbumUUIDs(9), []string{}, fixture.Owner.UserID, fixture.Owner.SessionID, strings.Repeat("c", 64)}},
		{name: "invalid range", query: `INSERT INTO carlina.smart_album_revisions(smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,capture_after,capture_before,exact_tag_node_ids,tag_branch_node_ids,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,2,'rename',$3::uuid,'Invalid range',false,1,$4::text[],'2026-08-02T00:00:00Z','2026-08-01T00:00:00Z',$5::uuid[],$6::uuid[],'capture_oldest',$7::uuid,$8::uuid,'smart-invalid-range','smart-invalid-range',$9)`, args: []any{created.Album.ID, fixture.Library, created.Album.HeadRevisionID, []string{"photo"}, []string{}, []string{}, fixture.Owner.UserID, fixture.Owner.SessionID, strings.Repeat("d", 64)}},
		{name: "invalid sort", query: `INSERT INTO carlina.smart_album_revisions(smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,exact_tag_node_ids,tag_branch_node_ids,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,2,'rename',$3::uuid,'Invalid sort',false,1,$4::text[],$5::uuid[],$6::uuid[],'random',$7::uuid,$8::uuid,'smart-invalid-sort','smart-invalid-sort',$9)`, args: []any{created.Album.ID, fixture.Library, created.Album.HeadRevisionID, []string{"photo"}, []string{}, []string{}, fixture.Owner.UserID, fixture.Owner.SessionID, strings.Repeat("e", 64)}},
		{name: "default all", query: `INSERT INTO carlina.smart_album_revisions(smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,exact_tag_node_ids,tag_branch_node_ids,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,2,'rename',$3::uuid,'Default all',false,1,$4::text[],$5::uuid[],$6::uuid[],'capture_newest',$7::uuid,$8::uuid,'smart-default-all','smart-default-all',$9)`, args: []any{created.Album.ID, fixture.Library, created.Album.HeadRevisionID, []string{}, []string{}, []string{}, fixture.Owner.UserID, fixture.Owner.SessionID, strings.Repeat("f", 64)}},
	}
	for _, invalid := range invalids {
		t.Run(invalid.name, func(t *testing.T) { assertSmartAlbumSQLState(t, ctx, fixture, "23514", invalid.query, invalid.args...) })
	}

	// A complete, adjacent revision cannot be left unlinked from the current
	// state head. This is a deferred publication invariant, not an application
	// convention.
	assertSmartAlbumSQLState(t, ctx, fixture, "23514", smartAlbumRevisionInsertSQL(), smartAlbumRevisionArgs(created, fixture, 2, "rename", "Unlinked", created.Album.Expression, fixture.Owner, "smart-unlinked")...)
	assertSmartAlbumSQLState(t, ctx, fixture, "23514", `UPDATE carlina.smart_album_states SET generation=0 WHERE smart_album_id=$1::uuid`, created.Album.ID)
	assertSmartAlbumSQLState(t, ctx, fixture, "55000", `DELETE FROM carlina.smart_album_library_projection_states WHERE library_id=$1::uuid`, fixture.Library)

	// Advance a valid head and state without advancing its library epoch. The
	// exact missing-epoch trigger must reject the transaction at commit.
	assertSmartAlbumMissingEpoch(t, ctx, fixture, created)
	assertSmartAlbumMillisecondChecks(t, ctx, fixture)
}

func assertSmartAlbumMillisecondChecks(t *testing.T, ctx context.Context, fixture smartAlbumFixture) {
	t.Helper()
	for _, test := range []struct {
		name       string
		constraint string
		query      string
		args       []any
	}{
		{
			name:       "revision",
			constraint: "smart_album_revisions_capture_millisecond",
			query: `INSERT INTO carlina.smart_album_revisions(smart_album_id,library_id,generation,operation,name,archived,expression_version,filename_terms,capture_after,exact_tag_node_ids,tag_branch_node_ids,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256)
				VALUES(gen_random_uuid(),$1::uuid,1,'create','Millisecond check',false,1,ARRAY['photo'],'2026-01-01T00:00:00.123456Z',ARRAY[]::uuid[],ARRAY[]::uuid[],'capture_oldest',$2::uuid,$3::uuid,'smart-sub-ms-revision','smart-sub-ms-revision',repeat('a',64))`,
			args: []any{fixture.Library, fixture.Owner.UserID, fixture.Owner.SessionID},
		},
		{
			name:       "state",
			constraint: "smart_album_states_capture_millisecond",
			query: `INSERT INTO carlina.smart_album_states(smart_album_id,library_id,generation,head_smart_album_revision_id,name,archived,expression_version,filename_terms,capture_after,exact_tag_node_ids,tag_branch_node_ids,sort)
				VALUES(gen_random_uuid(),$1::uuid,1,gen_random_uuid(),'Millisecond check',false,1,ARRAY['photo'],'2026-01-01T00:00:00.123456Z',ARRAY[]::uuid[],ARRAY[]::uuid[],'capture_oldest')`,
			args: []any{fixture.Library},
		},
	} {
		t.Run("sub-millisecond_"+test.name, func(t *testing.T) {
			tx, err := fixture.Pool.BeginTx(ctx, pgx.TxOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			// Disable trigger/FK noise only inside this disposable transaction so
			// the exact immediate CHECK, rather than another publication guard,
			// is what the assertion exercises.
			if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
				t.Fatal(err)
			}
			_, err = tx.Exec(ctx, test.query, test.args...)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != test.constraint {
				t.Fatalf("sub-millisecond %s error=%v, want 23514/%s", test.name, err, test.constraint)
			}
		})
	}
}

func assertSmartAlbumMissingEpoch(t *testing.T, ctx context.Context, fixture smartAlbumFixture, created Status) {
	t.Helper()
	tx, err := fixture.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var generation int64
	var name string
	if err := tx.QueryRow(ctx, `SELECT generation,name FROM carlina.smart_album_states WHERE smart_album_id=$1::uuid FOR UPDATE`, created.Album.ID).Scan(&generation, &name); err != nil {
		t.Fatal(err)
	}
	newRevision := "00000000-0000-4000-8000-0000000000aa"
	args := smartAlbumRevisionArgs(created, fixture, generation+1, Rename, name+" advanced", created.Album.Expression, fixture.Owner, "smart-missing-epoch")
	args[0] = newRevision
	args[5] = created.Album.HeadRevisionID
	if _, err := tx.Exec(ctx, smartAlbumRevisionInsertSQL(), args...); err != nil {
		assertSmartAlbumCode(t, err, "23514")
		return
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.smart_album_states SET generation=$2,head_smart_album_revision_id=$3::uuid,name=$4 WHERE smart_album_id=$1::uuid`, created.Album.ID, generation+1, newRevision, name+" advanced"); err != nil {
		assertSmartAlbumCode(t, err, "23514")
		return
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatal("state head advanced without projection epoch")
	} else {
		assertSmartAlbumCode(t, err, "23514")
	}
}

func smartAlbumRevisionInsertSQL() string {
	return `INSERT INTO carlina.smart_album_revisions(smart_album_revision_id,smart_album_id,library_id,generation,operation,predecessor_revision_id,name,archived,expression_version,filename_terms,capture_after,capture_before,exact_tag_node_ids,tag_branch_node_ids,static_album_id,sort,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6::uuid,$7,false,1,$8::text[],$9,$10,$11::uuid[],$12::uuid[],$13::uuid,$14,$15::uuid,$16::uuid,$17,$18,$19)`
}

func smartAlbumRevisionArgs(created Status, fixture smartAlbumFixture, generation int64, operation Operation, name string, expression Expression, actor Actor, key string) []any {
	digest := sha256.Sum256([]byte(key))
	return []any{
		"00000000-0000-4000-8000-0000000000ab", created.Album.ID, fixture.Library, generation, operation, created.Album.HeadRevisionID, name,
		databaseStringArray(expression.FilenameTerms), nullableTime(expression.CaptureAfter), nullableTime(expression.CaptureBefore), databaseStringArray(expression.ExactTagNodeIDs), databaseStringArray(expression.TagBranchNodeIDs), nullUUID(expression.StaticAlbumID), expression.Sort,
		actor.UserID, actor.SessionID, "smart-" + key, key, hex.EncodeToString(digest[:]),
	}
}

func smartAlbumUUIDs(count int) []string {
	values := make([]string, count)
	for index := range values {
		values[index] = fmt.Sprintf("00000000-0000-4000-8000-%012x", index+1)
	}
	return values
}

func assertSmartAlbumSQLState(t *testing.T, ctx context.Context, fixture smartAlbumFixture, code, query string, args ...any) {
	t.Helper()
	tx, err := fixture.Pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		assertSmartAlbumCode(t, err, code)
		return
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatalf("invalid smart-album SQL committed: %s", query)
	} else {
		assertSmartAlbumCode(t, err, code)
	}
}

func assertSmartAlbumCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("SQL error = %v, want SQLSTATE %s", err, code)
	}
}
