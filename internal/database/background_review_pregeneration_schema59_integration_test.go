//go:build integration

package database

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

type schema59Fixture struct {
	libraryID    string
	userID       string
	sessionID    string
	storeID      string
	assetID      string
	revision     string
	variantID    []string
	derivativeID []string
}

func TestMigration59BackgroundAuthorityPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := applyMigrationsThrough(ctx, p, 59); err != nil {
		t.Fatalf("apply migrations through schema 59: %v", err)
	}
	f := createSchema59Fixture(t, ctx, p)

	var maxSchedule int
	if err := p.QueryRow(ctx, `SELECT max_schedule_per_pass FROM carlina.library_background_pregeneration_profiles WHERE library_id=$1::uuid AND generation=1`, f.libraryID).Scan(&maxSchedule); err != nil {
		t.Fatal(err)
	}
	if maxSchedule != 2 {
		t.Fatalf("default max_schedule_per_pass=%d, want 2", maxSchedule)
	}
	var oldColumn int
	if err := p.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_schema='carlina' AND table_name='library_background_pregeneration_profiles' AND column_name='max_active'`).Scan(&oldColumn); err != nil {
		t.Fatal(err)
	}
	if oldColumn != 0 {
		t.Fatal("legacy max_active column still exists")
	}

	// A future library receives the exact generation-one default and head.
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// This migration-focused fixture is not exercising schema 52's separate
	// onboarding command. Suppress only its deferred library-mirror witness;
	// schema 59's future-library default trigger remains enabled and is the
	// authority under test here.
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.libraries DISABLE TRIGGER libraries_derivative_policy_mirror_valid`); err != nil {
		t.Fatal(err)
	}
	var futureID string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_store_id) VALUES($1,$2,$3::uuid,$3::uuid) RETURNING library_id::text`, "schema59-future-"+strconv.FormatInt(time.Now().UnixNano(), 36), "Schema 59 future", f.storeID).Scan(&futureID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.libraries ENABLE TRIGGER libraries_derivative_policy_mirror_valid`); err != nil {
		t.Fatal(err)
	}
	var mode string
	var recipes, formats []string
	var generation int64
	if err = tx.QueryRow(ctx, `SELECT profile.generation,profile.mode,profile.recipes,profile.formats FROM carlina.library_background_pregeneration_current head JOIN carlina.library_background_pregeneration_profiles profile ON profile.profile_id=head.profile_id WHERE head.library_id=$1::uuid`, futureID).Scan(&generation, &mode, &recipes, &formats); err != nil {
		t.Fatal(err)
	}
	if generation != 1 || mode != "selected" || fmt.Sprint(recipes) != "[catalogue dense lightbox micro]" || fmt.Sprint(formats) != "[avif jpeg]" {
		t.Fatalf("future default=(%d,%q,%v,%v)", generation, mode, recipes, formats)
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	// History and head are append-only and adjacent. A successful append needs
	// the live owner session, exact predecessor, request witness and same-tx
	// success audit.
	requestID := "schema59-profile-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	tx, err = p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var auditID, profile2 string
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'derivative_background_pregeneration.changed','library',$3,$4,jsonb_build_object('operation','replace','generation',2)) RETURNING event_id`, f.userID, f.sessionID, f.libraryID, requestID).Scan(&auditID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.library_background_pregeneration_profiles(library_id,generation,mode,recipes,formats,predecessor_profile_id,actor_user_id,actor_session_id,audit_event_id,request_id) SELECT $1::uuid,2,'off','{}'::text[],'{}'::text[],head.profile_id,$2::uuid,$3::uuid,$4,$5 FROM carlina.library_background_pregeneration_current head WHERE head.library_id=$1::uuid RETURNING profile_id::text`, f.libraryID, f.userID, f.sessionID, auditID, requestID).Scan(&profile2); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_background_pregeneration_current SET profile_id=$2::uuid,generation=2,updated_at=clock_timestamp() WHERE library_id=$1::uuid`, f.libraryID, profile2); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("valid adjacent profile publication: %v", err)
	}

	for _, test := range []struct {
		name string
		sql  string
		args []any
		code string
	}{
		{name: "profile update", sql: `UPDATE carlina.library_background_pregeneration_profiles SET recent_days=31 WHERE library_id=$1::uuid AND generation=1`, args: []any{f.libraryID}, code: "55000"},
		{name: "profile delete", sql: `DELETE FROM carlina.library_background_pregeneration_profiles WHERE library_id=$1::uuid AND generation=1`, args: []any{f.libraryID}, code: "55000"},
		{name: "head delete", sql: `DELETE FROM carlina.library_background_pregeneration_current WHERE library_id=$1::uuid`, args: []any{f.libraryID}, code: "55000"},
		{name: "head nonadjacent", sql: `UPDATE carlina.library_background_pregeneration_current SET generation=4 WHERE library_id=$1::uuid`, args: []any{f.libraryID}, code: "23514"},
		{name: "invalid numeric bound", sql: `INSERT INTO carlina.library_background_pregeneration_profiles(library_id,generation,mode,recipes,formats,max_schedule_per_pass) VALUES($1::uuid,3,'off','{}','{}',0)`, args: []any{f.libraryID}, code: "23514"},
		{name: "screen is not a recipe", sql: `INSERT INTO carlina.library_background_pregeneration_profiles(library_id,generation,mode,recipes,formats) VALUES($1::uuid,3,'selected',ARRAY['screen'],ARRAY['jpeg'])`, args: []any{f.libraryID}, code: "23514"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			_, err = tx.Exec(ctx, test.sql, test.args...)
			if err == nil {
				t.Fatalf("statement unexpectedly succeeded")
			}
			assertPostgresCode(t, err, test.code)
		})
	}

	// Profile-only and head-only publications both fail at the deferred
	// authority checkpoint; neither can mint a detached current fact.
	t.Run("profile-only publication", func(t *testing.T) {
		tx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		request := "schema59-detached-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		var auditID int64
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,'derivative_background_pregeneration.changed','library',$3,$4,jsonb_build_object('operation','replace','generation',3)) RETURNING event_id`, f.userID, f.sessionID, f.libraryID, request).Scan(&auditID); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, `INSERT INTO carlina.library_background_pregeneration_profiles(library_id,generation,mode,recipes,formats,predecessor_profile_id,actor_user_id,actor_session_id,audit_event_id,request_id) SELECT $1::uuid,3,'off','{}'::text[],'{}'::text[],head.profile_id,$2::uuid,$3::uuid,$4,$5 FROM carlina.library_background_pregeneration_current head WHERE head.library_id=$1::uuid`, f.libraryID, f.userID, f.sessionID, auditID, request)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err == nil {
			t.Fatal("detached profile unexpectedly committed")
		} else {
			assertPostgresCode(t, err, "23514")
		}
	})
	t.Run("head-only publication", func(t *testing.T) {
		tx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck
		_, err = tx.Exec(ctx, `UPDATE carlina.library_background_pregeneration_current SET generation=3 WHERE library_id=$1::uuid`, f.libraryID)
		if err == nil {
			t.Fatal("detached head unexpectedly succeeded")
		}
		assertPostgresCode(t, err, "23514")
	})

	for _, table := range []string{"library_background_pregeneration_profiles", "library_background_pregeneration_current", "library_background_pregeneration_jobs"} {
		t.Run("truncate "+table, func(t *testing.T) {
			tx, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			_, err = tx.Exec(ctx, "TRUNCATE carlina."+table+" CASCADE")
			if err == nil {
				t.Fatal("truncate unexpectedly succeeded")
			}
			assertPostgresCode(t, err, "55000")
		})
	}
}

func TestMigration59ReviewWindowAndOriginIntegrityPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	p, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if err := applyMigrationsThrough(ctx, p, 59); err != nil {
		t.Fatalf("apply migrations through schema 59: %v", err)
	}
	f := createSchema59Fixture(t, ctx, p)

	// A window generation is monotonic. Claims are bound to the current
	// generation, expire no later than the window, and are capped at three.
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var expiry time.Time
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.review_pregeneration_windows(session_id,generation,expires_at) VALUES($1::uuid,1,clock_timestamp()+interval '10 minutes') RETURNING expires_at`, f.sessionID).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.review_pregeneration_claims(session_id,derivative_id,window_generation,expires_at) VALUES($1::uuid,$2::uuid,1,$3)`, f.sessionID, f.derivativeID[index], expiry); err != nil {
			t.Fatalf("insert claim %d: %v", index, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("three valid Review claims: %v", err)
	}

	for _, test := range []struct {
		name string
		sql  string
		code string
	}{
		{name: "window generation not monotonic", sql: `UPDATE carlina.review_pregeneration_windows SET generation=1 WHERE session_id=$1::uuid`, code: "23514"},
		{name: "claim update immutable", sql: `UPDATE carlina.review_pregeneration_claims SET expires_at=expires_at WHERE session_id=$1::uuid`, code: "55000"},
		{name: "claim expiry after window", sql: `INSERT INTO carlina.review_pregeneration_claims(session_id,derivative_id,window_generation,expires_at) VALUES($1::uuid,$2::uuid,1,clock_timestamp()+interval '20 minutes')`, code: "23514"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			args := []any{f.sessionID}
			if test.name == "claim expiry after window" {
				args = append(args, f.derivativeID[3])
			}
			_, err = tx.Exec(ctx, test.sql, args...)
			if err == nil && test.name == "claim expiry after window" {
				_, err = tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`)
			}
			if err == nil {
				t.Fatal("statement unexpectedly succeeded")
			}
			assertPostgresCode(t, err, test.code)
		})
	}

	// A freshly created direct media.derivative pair may gain Review origin;
	// an old pair and a mismatched job may not. Four current pairs make the
	// three-claim bound and origin checks independent of pre-existing data.
	tx, err = p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Schema 54 deliberately requires an active executable v3 installation
	// binding for new derivatives. This migration-focused fixture has no media
	// runtime authority; suspend only that unrelated fixture guard while making
	// direct, pending rows, then restore it before testing schema 59.
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.derivatives DISABLE TRIGGER derivatives_policy_binding_scope_guard`); err != nil {
		t.Fatal(err)
	}
	var directDerivative, directJob string
	for index, variant := range f.variantID[4:] {
		var jobID, derivativeID string
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,payload) VALUES('media','media.derivative','queued','{}'::jsonb) RETURNING job_id::text`).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,source_focal_revision,job_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,1,$5::uuid) RETURNING derivative_id::text`, f.revision, f.assetID, f.libraryID, variant, jobID).Scan(&derivativeID); err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			directDerivative, directJob = derivativeID, jobID
		}
	}
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.derivatives ENABLE TRIGGER derivatives_policy_binding_scope_guard`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.review_pregeneration_origins(derivative_id,job_id) VALUES($1::uuid,$2::uuid)`, directDerivative, directJob); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatalf("valid current-xact Review origin: %v", err)
	}

	// Protection is one-way; identity and direct-job provenance remain fixed.
	if _, err = p.Exec(ctx, `UPDATE carlina.review_pregeneration_origins SET protected_at=clock_timestamp() WHERE derivative_id=$1::uuid`, directDerivative); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Exec(ctx, `UPDATE carlina.review_pregeneration_origins SET protected_at=NULL WHERE derivative_id=$1::uuid`, directDerivative); err == nil {
		t.Fatal("origin protection reversal unexpectedly succeeded")
	} else {
		assertPostgresCode(t, err, "55000")
	}

	// An origin attached to an already committed ordinary direct job is not a
	// cancellable Review origin.
	tx, err = p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var oldDirectJob string
	if err = tx.QueryRow(ctx, `SELECT job_id::text FROM carlina.derivatives WHERE derivative_id=$1::uuid`, f.derivativeID[1]).Scan(&oldDirectJob); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.review_pregeneration_origins(derivative_id,job_id) VALUES($1::uuid,$2::uuid)`, f.derivativeID[1], oldDirectJob); err == nil {
		if _, err = tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err == nil {
			t.Fatal("mismatched old origin unexpectedly succeeded")
		}
		assertPostgresCode(t, err, "23514")
	} else {
		assertPostgresCode(t, err, "23514")
	}
}

func createSchema59Fixture(t *testing.T, ctx context.Context, p *pgxpool.Pool) schema59Fixture {
	t.Helper()
	tx, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var f schema59Fixture
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.libraries DISABLE TRIGGER libraries_derivative_policy_mirror_valid`); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, "schema59-"+suffix, "Schema 59 owner").Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "schema59-store-"+suffix).Scan(&f.storeID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.libraries(library_key,name,original_store_id,derivative_store_id) VALUES($1,$2,$3::uuid,$3::uuid) RETURNING library_id::text`, "schema59-library-"+suffix, "Schema 59 library", f.storeID).Scan(&f.libraryID); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.libraries ENABLE TRIGGER libraries_derivative_policy_mirror_valid`); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,created_by) VALUES($1::uuid,$2::uuid,'owner',$2::uuid)`, f.libraryID, f.userID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'0'),repeat('a',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, f.userID, suffix).Scan(&f.sessionID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,repeat('a',64),1,'image/jpeg') RETURNING blob_id::text`, f.libraryID, f.storeID, "schema59-original-"+suffix).Scan(new(string)); err != nil {
		t.Fatal(err)
	}
	var blobID, inspectionJob string
	if err = tx.QueryRow(ctx, `SELECT blob_id::text FROM carlina.blobs WHERE library_id=$1::uuid ORDER BY created_at DESC LIMIT 1`, f.libraryID).Scan(&blobID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,result,finished_at) VALUES('media','media.inspect','succeeded','{}'::jsonb,clock_timestamp()) RETURNING job_id::text`).Scan(&inspectionJob); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, f.libraryID).Scan(&f.assetID); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,width,height,source_width,source_height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'schema59.jpg','image/jpeg',1,repeat('a',64),'ready',1,1,1,1,1,'schema59-test',clock_timestamp(),$4::uuid) RETURNING revision_id::text`, f.assetID, f.libraryID, blobID, inspectionJob).Scan(&f.revision); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, f.assetID, f.revision); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `SELECT variant_id::text FROM carlina.derivative_variants WHERE policy_id='ca710000-0000-4000-8000-000000000001' ORDER BY variant_id LIMIT 8`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var variant string
		if err = rows.Scan(&variant); err != nil {
			t.Fatal(err)
		}
		f.variantID = append(f.variantID, variant)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(f.variantID) != 8 {
		t.Fatalf("v1 variants=%d, want eight", len(f.variantID))
	}
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.derivatives DISABLE TRIGGER derivatives_policy_binding_scope_guard`); err != nil {
		t.Fatal(err)
	}
	for _, variant := range f.variantID[:4] {
		var jobID, derivativeID string
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,state,payload) VALUES('media','media.derivative','queued','{}'::jsonb) RETURNING job_id::text`).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		if err = tx.QueryRow(ctx, `INSERT INTO carlina.derivatives(revision_id,asset_id,library_id,variant_id,source_focal_revision,job_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,1,$5::uuid) RETURNING derivative_id::text`, f.revision, f.assetID, f.libraryID, variant, jobID).Scan(&derivativeID); err != nil {
			t.Fatal(err)
		}
		f.derivativeID = append(f.derivativeID, derivativeID)
	}
	if _, err = tx.Exec(ctx, `ALTER TABLE carlina.derivatives ENABLE TRIGGER derivatives_policy_binding_scope_guard`); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return f
}
