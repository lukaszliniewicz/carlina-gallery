//go:build integration

package mapruntime

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

func TestMapRuntimeGenesisMigrationPhasesPostgreSQL(t *testing.T) {
	url := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 1, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	migrations, err := database.LoadMigrations()
	if err != nil || len(migrations) == 0 {
		t.Fatalf("LoadMigrations(): %v", err)
	}
	latestVersion := migrations[len(migrations)-1].Version

	initialInput := DocumentInput{Profile: ProfileOpenVector, OpenVector: testOpenVector()}
	phaseOrder := make([]string, 0, 2)
	expectFreshMapSchema := true
	phases := func(input DocumentInput) []database.MigrationPhase {
		return []database.MigrationPhase{
			{Version: 16, Apply: func(phaseCtx context.Context, tx pgx.Tx) error {
				phaseOrder = append(phaseOrder, "source")
				var mapAuthorityExists bool
				if err := tx.QueryRow(phaseCtx, `SELECT to_regclass('carlina.map_runtime_head') IS NOT NULL`).Scan(&mapAuthorityExists); err != nil {
					return err
				}
				if expectFreshMapSchema && mapAuthorityExists {
					return fmt.Errorf("map authority exists before schema 72")
				}
				return sourceconfig.InitializeEmptyIfFreshTx(phaseCtx, tx)
			}},
			{Version: 72, Apply: func(phaseCtx context.Context, tx pgx.Tx) error {
				phaseOrder = append(phaseOrder, "map")
				var mapAuthorityExists bool
				if err := tx.QueryRow(phaseCtx, `SELECT to_regclass('carlina.map_runtime_head') IS NOT NULL`).Scan(&mapAuthorityExists); err != nil {
					return err
				}
				if !mapAuthorityExists {
					return fmt.Errorf("map authority is unavailable after schema 72")
				}
				_, err := SynchronizeInitialTx(phaseCtx, tx, input)
				return err
			}},
		}
	}

	run, err := database.ApplyMigrationsWithPhases(ctx, pool, phases(initialInput))
	if err != nil {
		t.Fatalf("fresh phased migration = %v", err)
	}
	if run.Status != "ok" || run.CurrentVersion != latestVersion || run.LatestVersion != latestVersion {
		t.Fatalf("fresh migration run = %#v", run)
	}
	if got, want := phaseOrder, []string{"source", "map"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fresh phase order = %#v, want %#v", got, want)
	}
	var sourceInitialized bool
	var sourceGeneration int64
	var sourceOrigin *string
	if err := pool.QueryRow(ctx, `SELECT nextcloud_authority_initialized,nextcloud_runtime_generation,nextcloud_runtime_origin FROM carlina.installation WHERE singleton`).Scan(&sourceInitialized, &sourceGeneration, &sourceOrigin); err != nil {
		t.Fatal(err)
	}
	if !sourceInitialized || sourceGeneration != 0 || sourceOrigin != nil {
		t.Fatalf("fresh source authority = initialized:%v generation:%d origin:%v", sourceInitialized, sourceGeneration, sourceOrigin)
	}
	var documentCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.map_runtime_documents`).Scan(&documentCount); err != nil {
		t.Fatal(err)
	}
	if documentCount != 1 {
		t.Fatalf("fresh map document count = %d, want 1", documentCount)
	}
	expectFreshMapSchema = false
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	public, err := repository.CurrentPublic(ctx)
	if err != nil || !public.Enabled || public.Profile != ProfileOpenVector || !reflect.DeepEqual(public.OpenVector, initialInput.OpenVector) {
		t.Fatalf("fresh public authority = %#v, %v; want exact %#v", public, err, initialInput.OpenVector)
	}

	phaseOrder = phaseOrder[:0]
	replay, err := database.ApplyMigrationsWithPhases(ctx, pool, phases(initialInput))
	if err != nil {
		t.Fatalf("exact migration replay = %v", err)
	}
	if replay.Status != "ok" || replay.CurrentVersion != latestVersion || replay.LatestVersion != latestVersion || len(replay.Applied) != 0 {
		t.Fatalf("exact migration replay = %#v", replay)
	}
	if got, want := phaseOrder, []string{"source", "map"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("replay phase order = %#v, want %#v", got, want)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.map_runtime_documents`).Scan(&documentCount); err != nil {
		t.Fatal(err)
	}
	if documentCount != 1 {
		t.Fatalf("replay map document count = %d, want 1", documentCount)
	}
	if _, err := synchronizeInitial(ctx, pool, DocumentInput{Profile: ProfileDisabled}); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched generation-one input = %v, want conflict", err)
	}

	actor := mapRuntimeActor(t, ctx, pool)
	successorInput := DocumentInput{Profile: ProfileOpenVector, OpenVector: testOtherOpenVector()}
	successor, err := repository.Stage(ctx, actor, successorInput, "phase-successor-stage")
	if err != nil {
		t.Fatal(err)
	}
	validation, err := repository.PublishValidation(ctx, actor, ValidationInput{
		DocumentID: successor.DocumentID, ValidatorScopeDigest: ValidatorScopeDigest("phase-successor"), State: "succeeded",
	}, "phase-successor-validate")
	if err != nil {
		t.Fatal(err)
	}
	active, err := repository.Activate(ctx, actor, ActivateInput{
		ExpectedGeneration: 1, DocumentID: successor.DocumentID, ValidationID: validation.ValidationID, IdempotencyKey: "phase-successor-activate",
	})
	if err != nil || active.ActivationGeneration != 2 {
		t.Fatalf("validated successor activation = %#v, %v", active, err)
	}
	public, err = repository.CurrentPublic(ctx)
	if err != nil || !public.Enabled || public.Profile != ProfileOpenVector || !reflect.DeepEqual(public.OpenVector, successorInput.OpenVector) {
		t.Fatalf("successor public authority = %#v, %v; want exact %#v", public, err, successorInput.OpenVector)
	}

	phaseOrder = phaseOrder[:0]
	replay, err = database.ApplyMigrationsWithPhases(ctx, pool, phases(DocumentInput{Profile: ProfileDisabled}))
	if err != nil {
		t.Fatalf("post-successor migration replay = %v", err)
	}
	if replay.Status != "ok" || replay.CurrentVersion != latestVersion || replay.LatestVersion != latestVersion || len(replay.Applied) != 0 {
		t.Fatalf("post-successor migration replay = %#v", replay)
	}
	if got, want := phaseOrder, []string{"source", "map"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("post-successor phase order = %#v, want %#v", got, want)
	}
	profileReplay, err := synchronizeInitial(ctx, pool, DocumentInput{Profile: ProfileDisabled})
	if err != nil || profileReplay.ActivationGeneration != 2 || profileReplay.Document.DocumentID != successor.DocumentID {
		t.Fatalf("post-successor replay = %#v, %v", profileReplay, err)
	}
	public, err = repository.CurrentPublic(ctx)
	if err != nil || !public.Enabled || !reflect.DeepEqual(public.OpenVector, successorInput.OpenVector) {
		t.Fatalf("post-successor public authority = %#v, %v; initial input was adopted", public, err)
	}
}

func synchronizeInitial(ctx context.Context, pool *pgxpool.Pool, input DocumentInput) (Snapshot, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return Snapshot{}, err
	}
	defer rollback(tx)
	snapshot, err := SynchronizeInitialTx(ctx, tx, input)
	if err != nil {
		return Snapshot{}, err
	}
	return snapshot, tx.Commit(ctx)
}

func TestMapRuntimeAuthorityPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, test := range []struct {
		url  string
		want bool
	}{
		{"https://[2001:db8::1]:8443/credits?x=1#map", true},
		{"https://user@example.test/", false},
		{"https://example.test/credits?q=has space", false},
		{"https://mäps.example.test/", false},
		{"https://[2001:db8::zz]/", false},
	} {
		var got bool
		if err := pool.QueryRow(ctx, `SELECT carlina.map_runtime_https_attribution_url_v1($1)`, test.url).Scan(&got); err != nil || got != test.want {
			t.Fatalf("map_runtime_https_attribution_url_v1(%q) = %v, %v; want %v", test.url, got, err, test.want)
		}
	}
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	assertPostgreSQLDocumentDigestParity(t, ctx, pool, DocumentInput{Profile: ProfileDisabled})
	minZoom, maxZoom := math.Nextafter(1, 2), math.Nextafter(18, 0)
	assertPostgreSQLDocumentDigestParity(t, ctx, pool, DocumentInput{Profile: ProfileOpenVector, OpenVector: &config.OpenVectorMapConfig{
		StylePath: "/maps/parity/style.json", Attribution: "Parity map", AttributionURL: "https://maps.example.test/attribution?x=1#map",
		Center: [2]float64{math.Nextafter(19.1234567890123, 20), math.Nextafter(50.0000000000001, 51)}, InitialZoom: math.Nextafter(6, 7),
		Bounds: &[4]float64{math.Nextafter(10, 11), math.Nextafter(40, 41), math.Nextafter(21, 20), math.Nextafter(56, 55)}, MinZoom: &minZoom, MaxZoom: &maxZoom,
	}})

	genesis, err := synchronizeInitial(ctx, pool, DocumentInput{Profile: ProfileDisabled})
	if err != nil || genesis.ActivationGeneration != 1 || genesis.Document.Profile != ProfileDisabled {
		t.Fatalf("synchronizeInitial(disabled) = %#v, %v", genesis, err)
	}
	if replay, err := synchronizeInitial(ctx, pool, DocumentInput{Profile: ProfileDisabled}); err != nil || replay.Document.DocumentID != genesis.Document.DocumentID {
		t.Fatalf("synchronizeInitial(replay) = %#v, %v", replay, err)
	}
	if _, err := synchronizeInitial(ctx, pool, DocumentInput{Profile: ProfileOpenVector, OpenVector: testOpenVector()}); !errors.Is(err, ErrConflict) {
		t.Fatalf("synchronizeInitial(mismatched genesis) = %v, want conflict", err)
	}
	if genesis.Validation.ValidationID != 0 {
		t.Fatalf("genesis invented ordinary validation %#v", genesis.Validation)
	}
	// The generation-one genesis exception is structural, not a reusable
	// validation bypass for a later authority publication.
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_activations(activation_generation,document_id,document_version,document_digest,command_id) VALUES(2,$1::uuid,1,$2,gen_random_uuid())`, genesis.Document.DocumentID, genesis.Document.DocumentDigest)
		return err
	})
	public, err := repository.PublicConfig(ctx)
	if err != nil || public.Enabled || public.Profile != ProfileDisabled {
		t.Fatalf("disabled PublicConfig = %#v, %v", public, err)
	}
	actor := mapRuntimeActor(t, ctx, pool)
	document, err := repository.Stage(ctx, actor, DocumentInput{Profile: ProfileOpenVector, OpenVector: testOpenVector()}, "stage-open")
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := repository.Stage(ctx, actor, DocumentInput{Profile: ProfileOpenVector, OpenVector: testOpenVector()}, "stage-open"); err != nil || replay.DocumentID != document.DocumentID {
		t.Fatalf("stage replay = %#v, %v", replay, err)
	}
	failed, err := repository.PublishValidation(ctx, actor, ValidationInput{DocumentID: document.DocumentID, ValidatorScopeDigest: ValidatorScopeDigest("same-origin", "failed"), State: "failed"}, "validate-failed")
	if err != nil || failed.State != "failed" {
		t.Fatalf("failed validation = %#v, %v", failed, err)
	}
	if _, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 1, DocumentID: document.DocumentID, ValidationID: failed.ValidationID, IdempotencyKey: "activate-failed"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("activate failed validation = %v, want conflict", err)
	}
	valid, err := repository.RecordValidation(ctx, actor, ValidationInput{DocumentID: document.DocumentID, ValidatorScopeDigest: ValidatorScopeDigest("same-origin", "/maps/open/style.json"), State: "succeeded"}, "validate-ok")
	if err != nil {
		t.Fatal(err)
	}
	validationReplay, found, err := repository.ReplayValidation(ctx, actor, document.DocumentID, "validate-ok")
	if err != nil || !found || validationReplay.ValidationID != valid.ValidationID || validationReplay.ObservationDigest != valid.ObservationDigest {
		t.Fatalf("ReplayValidation = %#v, %t, %v", validationReplay, found, err)
	}
	if _, found, err := repository.ReplayValidation(ctx, actor, document.DocumentID, "validate-not-found"); err != nil || found {
		t.Fatalf("ReplayValidation(not found) = %t, %v", found, err)
	}
	if _, _, err := repository.ReplayValidation(ctx, actor, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "validate-ok"); !errors.Is(err, ErrConflict) {
		t.Fatalf("ReplayValidation(reused key) = %v, want conflict", err)
	}
	active, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 1, DocumentID: document.DocumentID, ValidationID: valid.ValidationID, IdempotencyKey: "activate-open"})
	if err != nil || active.ActivationGeneration != 2 {
		t.Fatalf("Activate = %#v, %v", active, err)
	}
	if replay, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 1, DocumentID: document.DocumentID, ValidationID: valid.ValidationID, IdempotencyKey: "activate-open"}); err != nil || replay.ActivationGeneration != 2 {
		t.Fatalf("activate replay = %#v, %v", replay, err)
	}
	assertImmediateAuditAppendRejected(t, ctx, pool, actor, document, valid, "stage")
	assertImmediateAuditAppendRejected(t, ctx, pool, actor, document, valid, "validate")
	assertImmediateAuditAppendRejected(t, ctx, pool, actor, document, valid, "activate")
	public, err = repository.CurrentPublic(ctx)
	if err != nil || !public.Enabled || public.OpenVector == nil || public.OpenVector.StylePath != "/maps/open/style.json" {
		t.Fatalf("open PublicConfig = %#v, %v", public, err)
	}
	if _, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 1, DocumentID: document.DocumentID, ValidationID: valid.ValidationID, IdempotencyKey: "activate-stale"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale activation = %v, want conflict", err)
	}

	assertMapRuntimeSQLState(t, ctx, pool, "55000", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE carlina.map_runtime_documents SET attribution='forged' WHERE document_id=$1::uuid`, document.DocumentID)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "55000", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE carlina.map_runtime_head SET activation_generation=3 WHERE singleton`)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "55000", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM carlina.map_runtime_head WHERE singleton`)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "55000", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_head(singleton) VALUES(false)`)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "55000", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `TRUNCATE carlina.map_runtime_head`)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest) VALUES(gen_random_uuid(),'disabled',repeat('a',64))`)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,center_longitude,center_latitude,initial_zoom) VALUES(gen_random_uuid(),'open-vector',repeat('a',64),'/maps/../forged.json','Forged',19,50,5)`)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,center_longitude,center_latitude,initial_zoom) VALUES(gen_random_uuid(),'open-vector',carlina.map_runtime_document_digest_v1('open-vector','/maps/','Forged',NULL,19,50,5,NULL,NULL,NULL,NULL,NULL,NULL),'/maps/','Forged',19,50,5)`)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,center_longitude,center_latitude,initial_zoom) VALUES(gen_random_uuid(),'open-vector',carlina.map_runtime_document_digest_v1('open-vector','/maps/forged.json',$1,NULL,19,50,5,NULL,NULL,NULL,NULL,NULL,NULL),'/maps/forged.json',$1,19,50,5)`, "\ufeffForged")
		return err
	})
	for _, attribution := range []string{"\u00a0Forged", "Forged\u2007map", "Forged\u202f"} {
		attribution := attribution
		assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,center_longitude,center_latitude,initial_zoom) VALUES(gen_random_uuid(),'open-vector',carlina.map_runtime_document_digest_v1('open-vector','/maps/forged.json',$1,NULL,19,50,5,NULL,NULL,NULL,NULL,NULL,NULL),'/maps/forged.json',$1,19,50,5)`, attribution)
			return err
		})
	}
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,attribution_url,center_longitude,center_latitude,initial_zoom) VALUES(gen_random_uuid(),'open-vector',carlina.map_runtime_document_digest_v1('open-vector','/maps/forged.json','Forged','https://user@example.test/',19,50,5,NULL,NULL,NULL,NULL,NULL,NULL),'/maps/forged.json','Forged','https://user@example.test/',19,50,5)`)
		return err
	})
	for _, url := range []string{"https://mäps.example.test/", "https://[2001:db8::zz]/", "https://example.test/open\u00a0credits"} {
		url := url
		assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,attribution_url,center_longitude,center_latitude,initial_zoom) VALUES(gen_random_uuid(),'open-vector',carlina.map_runtime_document_digest_v1('open-vector','/maps/forged.json','Forged',$1,19,50,5,NULL,NULL,NULL,NULL,NULL,NULL),'/maps/forged.json','Forged',$1,19,50,5)`, url)
			return err
		})
	}
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO carlina.map_runtime_validations(document_id,document_version,document_digest,validation_contract,validation_state,validator_scope_digest,observation_digest) VALUES($1::uuid,1,$2,'map-profile-validator-v1','succeeded',repeat('a',64),repeat('b',64))`, document.DocumentID, document.DocumentDigest)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			WITH ids AS (SELECT gen_random_uuid() AS document_id,gen_random_uuid() AS command_id), audit AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				SELECT $1::uuid,$2::uuid,'map_runtime.document_staged','installation_map_runtime',document_id::text,'success','forged-stage-extra','{}'::jsonb FROM ids RETURNING event_id
			), extra AS (
				INSERT INTO carlina.audit_events(actor_user_id,event_type,subject_type,subject_id,outcome,details) VALUES($1::uuid,'map_runtime.document_staged','installation_map_runtime','extra-stage','success','{}'::jsonb)
			), document_row AS (
				INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,center_longitude,center_latitude,initial_zoom,created_by,actor_session_id,audit_event_id,command_id)
				SELECT ids.document_id,'open-vector',carlina.map_runtime_document_digest_v1('open-vector','/maps/forged-stage.json','Forged stage',NULL,19,50,5,NULL,NULL,NULL,NULL,NULL,NULL),'/maps/forged-stage.json','Forged stage',19,50,5,$1::uuid,$2::uuid,audit.event_id,ids.command_id FROM ids,audit RETURNING document_id
			)
			INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,audit_event_id)
			SELECT ids.command_id,'stage',$1::uuid,$2::uuid,'forged-stage-extra','forged-stage-extra',repeat('a',64),document_row.document_id,audit.event_id FROM ids,audit,document_row`, actor.UserID, actor.SessionID)
		return err
	})
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			WITH ids AS (SELECT gen_random_uuid() AS command_id), audit AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				VALUES($1::uuid,$2::uuid,'map_runtime.validation_published','installation_map_runtime',$3,'success','forged-validation-extra','{}'::jsonb) RETURNING event_id
			), extra AS (
				INSERT INTO carlina.audit_events(actor_user_id,event_type,subject_type,subject_id,outcome,details) VALUES($1::uuid,'map_runtime.validation_published','installation_map_runtime','extra-validation','success','{}'::jsonb)
			), validation AS (
				INSERT INTO carlina.map_runtime_validations(document_id,document_version,document_digest,validation_contract,validation_state,validator_scope_digest,observation_digest,created_by,actor_session_id,audit_event_id,command_id)
				SELECT $3::uuid,1,$4,'map-profile-validator-v1','failed',repeat('c',64),carlina.map_runtime_validation_digest_v1($4,'map-profile-validator-v1',repeat('c',64),'failed'),$1::uuid,$2::uuid,audit.event_id,ids.command_id FROM audit,ids RETURNING validation_id
			)
			INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,validation_id,audit_event_id)
			SELECT ids.command_id,'validate',$1::uuid,$2::uuid,'forged-validation-extra','forged-validation-extra',repeat('a',64),$3::uuid,validation.validation_id,audit.event_id FROM ids,audit,validation`, actor.UserID, actor.SessionID, document.DocumentID, document.DocumentDigest)
		return err
	})
	// A copied command, audit, and validation cannot publish a future head by
	// itself. The deferred activation proof requires the exact same-transaction
	// head update and rejects the forged partial publication.
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			WITH audit AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				VALUES($1::uuid,$2::uuid,'map_runtime.activated','installation_map_runtime',$3,'success','forged-map-activation','{}'::jsonb)
				RETURNING event_id
			), command AS (
				INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,validation_id,expected_generation,result_generation,audit_event_id)
				SELECT gen_random_uuid(),'activate',$1::uuid,$2::uuid,'forged-map-activation','forged-map-activation',repeat('a',64),$3::uuid,$4,2,3,event_id FROM audit
				RETURNING command_id,audit_event_id
			)
			INSERT INTO carlina.map_runtime_activations(activation_generation,document_id,document_version,document_digest,validation_id,validation_state,validation_contract,validator_scope_digest,observation_digest,command_id,audit_event_id)
			SELECT 3,$3::uuid,1,$5,$4,'succeeded','map-profile-validator-v1',$6,$7,command_id,audit_event_id FROM command`,
			actor.UserID, actor.SessionID, document.DocumentID, valid.ValidationID, document.DocumentDigest, valid.ValidatorScopeDigest, valid.ObservationDigest)
		return err
	})
	// Extra same-transaction authority-adjacent facts are forbidden as well;
	// this keeps a future activation's proof single-purpose and replay-safe.
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			WITH audit AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				VALUES($1::uuid,$2::uuid,'map_runtime.activated','installation_map_runtime',$3,'success','forged-map-extra','{}'::jsonb)
				RETURNING event_id
			), extra AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				VALUES($1::uuid,$2::uuid,'map_runtime.document_staged','installation_map_runtime',$3,'success','forged-map-extra-2','{}'::jsonb)
			), command AS (
				INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,validation_id,expected_generation,result_generation,audit_event_id)
				SELECT gen_random_uuid(),'activate',$1::uuid,$2::uuid,'forged-map-extra','forged-map-extra',repeat('a',64),$3::uuid,$4,2,3,event_id FROM audit
				RETURNING command_id,audit_event_id
			), activation AS (
				INSERT INTO carlina.map_runtime_activations(activation_generation,document_id,document_version,document_digest,validation_id,validation_state,validation_contract,validator_scope_digest,observation_digest,command_id,audit_event_id)
				SELECT 3,$3::uuid,1,$5,$4,'succeeded','map-profile-validator-v1',$6,$7,command_id,audit_event_id FROM command
				RETURNING command_id
			)
			UPDATE carlina.map_runtime_head SET activation_generation=3,document_id=$3::uuid,document_version=1,document_digest=$5,validation_id=$4,validator_scope_digest=$6,observation_digest=$7,command_id=(SELECT command_id FROM activation) WHERE singleton`,
			actor.UserID, actor.SessionID, document.DocumentID, valid.ValidationID, document.DocumentDigest, valid.ValidatorScopeDigest, valid.ObservationDigest)
		return err
	})
	if replay, err := synchronizeInitial(ctx, pool, DocumentInput{Profile: ProfileDisabled}); err != nil || replay.ActivationGeneration != 2 || replay.Document.DocumentID != document.DocumentID {
		t.Fatalf("synchronizeInitial(after successor) = %#v, %v", replay, err)
	}

	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for _, key := range []string{"race-a", "race-b"} {
		wait.Add(1)
		go func(key string) {
			defer wait.Done()
			<-start
			_, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 2, DocumentID: document.DocumentID, ValidationID: valid.ValidationID, IdempotencyKey: key})
			results <- err
		}(key)
	}
	close(start)
	wait.Wait()
	close(results)
	succeeded, conflicted := 0, 0
	for err := range results {
		if err == nil {
			succeeded++
		} else if errors.Is(err, ErrConflict) {
			conflicted++
		} else {
			t.Fatalf("concurrent activate = %v", err)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("activation race = success:%d conflict:%d", succeeded, conflicted)
	}
	if replay, err := repository.Activate(ctx, actor, ActivateInput{ExpectedGeneration: 1, DocumentID: document.DocumentID, ValidationID: valid.ValidationID, IdempotencyKey: "activate-open"}); err != nil || replay.ActivationGeneration != 2 || replay.Document.DocumentID != document.DocumentID {
		t.Fatalf("historical activation replay = %#v, %v", replay, err)
	}
	status, err := repository.Status(ctx, actor)
	if err != nil || status.State != "active" || status.ActivationGeneration != 3 || status.DocumentID != document.DocumentID || status.Profile != ProfileOpenVector || status.ValidationID != valid.ValidationID || status.ValidationState != "succeeded" || status.CanActivate {
		t.Fatalf("Status = %#v, %v", status, err)
	}
	candidate, err := repository.Stage(ctx, actor, DocumentInput{Profile: ProfileOpenVector, OpenVector: testOtherOpenVector()}, "stage-candidate")
	if err != nil {
		t.Fatal(err)
	}
	validationDocument, err := repository.DocumentForValidation(ctx, actor, candidate.DocumentID)
	if err != nil || validationDocument.DocumentID != candidate.DocumentID || validationDocument.OpenVector == nil || validationDocument.OpenVector.StylePath != candidate.OpenVector.StylePath {
		t.Fatalf("DocumentForValidation = %#v, %v", validationDocument, err)
	}
	candidateValidation, err := repository.PublishValidation(ctx, actor, ValidationInput{DocumentID: candidate.DocumentID, ValidatorScopeDigest: ValidatorScopeDigest("same-origin", "/maps/other/style.json"), State: "succeeded"}, "validate-candidate")
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := repository.Candidates(ctx, actor)
	if err != nil || len(candidates) != 1 || candidates[0].DocumentID != candidate.DocumentID || candidates[0].ValidationID != candidateValidation.ValidationID || !candidates[0].ActivationAllowed {
		t.Fatalf("Candidates = %#v, %v", candidates, err)
	}
	administratorStatus, err := repository.AdministratorStatus(ctx, actor)
	if err != nil || administratorStatus.Status.ActivationGeneration != 3 || !administratorStatus.Status.CanActivate || len(administratorStatus.Candidates) != 1 || administratorStatus.Candidates[0].DocumentID != candidate.DocumentID {
		t.Fatalf("AdministratorStatus = %#v, %v", administratorStatus, err)
	}
	status, err = repository.Status(ctx, actor)
	if err != nil || !status.CanActivate {
		t.Fatalf("Status(candidate available) = %#v, %v", status, err)
	}
	if _, err := repository.PublishValidation(ctx, actor, ValidationInput{DocumentID: candidate.DocumentID, ValidatorScopeDigest: ValidatorScopeDigest("same-origin", "candidate-recheck-failed"), State: "failed"}, "validate-candidate-failed"); err != nil {
		t.Fatal(err)
	}
	candidates, err = repository.Candidates(ctx, actor)
	if err != nil || len(candidates) != 1 || candidates[0].ActivationAllowed || candidates[0].ValidationState != "failed" {
		t.Fatalf("Candidates(later failure) = %#v, %v", candidates, err)
	}
}

func testOpenVector() *config.OpenVectorMapConfig {
	return &config.OpenVectorMapConfig{StylePath: "/maps/open/style.json", Attribution: "Open map", Center: [2]float64{19.5, 50.1}, InitialZoom: 5}
}
func testOtherOpenVector() *config.OpenVectorMapConfig {
	return &config.OpenVectorMapConfig{StylePath: "/maps/other/style.json", Attribution: "Other map", Center: [2]float64{18.5, 51.1}, InitialZoom: 6}
}
func mapRuntimeActor(t *testing.T, ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) Actor {
	t.Helper()
	suffix := fmt.Sprintf("%x", time.Now().UnixNano())
	var user, session string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES($1,$2,'admin') RETURNING user_id::text`, "map"+suffix[:12], "Map runtime").Scan(&user); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,lpad(md5($2),64,'a'),lpad(md5($2),64,'b'),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, user, suffix).Scan(&session); err != nil {
		t.Fatal(err)
	}
	return Actor{UserID: user, SessionID: session, RequestID: "map-runtime-test"}
}
func assertMapRuntimeSQLState(t *testing.T, ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, want string, operation func(pgx.Tx) error) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err = operation(tx); err == nil {
		err = tx.Commit(ctx)
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != want {
		t.Fatalf("SQLSTATE=%v, want %s", err, want)
	}
}

func assertPostgreSQLDocumentDigestParity(t *testing.T, ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, input DocumentInput) {
	t.Helper()
	want, err := DocumentDigest(input)
	if err != nil {
		t.Fatal(err)
	}
	values := make([]any, 13)
	values[0] = input.Profile
	if input.OpenVector != nil {
		profile := input.OpenVector
		values[1], values[2], values[3] = profile.StylePath, profile.Attribution, nullString(profile.AttributionURL)
		values[4], values[5], values[6] = profile.Center[0], profile.Center[1], profile.InitialZoom
		if profile.Bounds != nil {
			values[7], values[8], values[9], values[10] = profile.Bounds[0], profile.Bounds[1], profile.Bounds[2], profile.Bounds[3]
		}
		if profile.MinZoom != nil {
			values[11] = *profile.MinZoom
		}
		if profile.MaxZoom != nil {
			values[12] = *profile.MaxZoom
		}
	}
	for _, digits := range []string{"0", "1", "3"} {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL extra_float_digits=`+digits); err != nil {
			tx.Rollback(ctx)
			t.Fatal(err)
		}
		var got string
		err = tx.QueryRow(ctx, `SELECT carlina.map_runtime_document_digest_v1($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, values...).Scan(&got)
		if commitErr := tx.Commit(ctx); err == nil {
			err = commitErr
		}
		if err != nil || got != want {
			t.Fatalf("PostgreSQL document digest (extra_float_digits=%s) = %q, %v; want %q", digits, got, err, want)
		}
	}
}

// SET CONSTRAINTS IMMEDIATE must not create a window to append another audit
// after the complete deferred proof has already been checked.
func assertImmediateAuditAppendRejected(t *testing.T, ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, actor Actor, document Document, validation Validation, kind string) {
	t.Helper()
	assertMapRuntimeSQLState(t, ctx, pool, "23514", func(tx pgx.Tx) error {
		switch kind {
		case "stage":
			_, err := tx.Exec(ctx, `WITH ids AS (SELECT gen_random_uuid() AS document_id,gen_random_uuid() AS command_id), audit AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				SELECT $1::uuid,$2::uuid,'map_runtime.document_staged','installation_map_runtime',document_id::text,'success','immediate-stage','{}'::jsonb FROM ids RETURNING event_id
			), doc AS (
				INSERT INTO carlina.map_runtime_documents(document_id,profile,document_digest,style_path,attribution,center_longitude,center_latitude,initial_zoom,created_by,actor_session_id,audit_event_id,command_id)
				SELECT document_id,'open-vector',carlina.map_runtime_document_digest_v1('open-vector','/maps/immediate-stage.json','Immediate stage',NULL,19,50,5,NULL,NULL,NULL,NULL,NULL,NULL),'/maps/immediate-stage.json','Immediate stage',19,50,5,$1::uuid,$2::uuid,event_id,command_id FROM ids,audit RETURNING document_id
			) INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,audit_event_id)
			SELECT command_id,'stage',$1::uuid,$2::uuid,'immediate-stage','immediate-stage',repeat('a',64),doc.document_id,event_id FROM ids,audit,doc`, actor.UserID, actor.SessionID)
			if err != nil {
				return err
			}
		case "validate":
			_, err := tx.Exec(ctx, `WITH ids AS (SELECT gen_random_uuid() AS command_id), audit AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				VALUES($1::uuid,$2::uuid,'map_runtime.validation_published','installation_map_runtime',$3,'success','immediate-validate','{}'::jsonb) RETURNING event_id
			), validation AS (
				INSERT INTO carlina.map_runtime_validations(document_id,document_version,document_digest,validation_contract,validation_state,validator_scope_digest,observation_digest,created_by,actor_session_id,audit_event_id,command_id)
				SELECT $3::uuid,1,$4,'map-profile-validator-v1','failed',repeat('d',64),carlina.map_runtime_validation_digest_v1($4,'map-profile-validator-v1',repeat('d',64),'failed'),$1::uuid,$2::uuid,event_id,command_id FROM ids,audit RETURNING validation_id
			) INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,validation_id,audit_event_id)
			SELECT command_id,'validate',$1::uuid,$2::uuid,'immediate-validate','immediate-validate',repeat('a',64),$3::uuid,validation_id,event_id FROM ids,audit,validation`, actor.UserID, actor.SessionID, document.DocumentID, document.DocumentDigest)
			if err != nil {
				return err
			}
		case "activate":
			_, err := tx.Exec(ctx, `WITH audit AS (
				INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
				VALUES($1::uuid,$2::uuid,'map_runtime.activated','installation_map_runtime',$3,'success','immediate-activate','{}'::jsonb) RETURNING event_id
			), command AS (
				INSERT INTO carlina.map_runtime_commands(command_id,command,actor_user_id,actor_session_id,request_id,idempotency_key,input_digest,document_id,validation_id,expected_generation,result_generation,audit_event_id)
				SELECT gen_random_uuid(),'activate',$1::uuid,$2::uuid,'immediate-activate','immediate-activate',repeat('a',64),$3::uuid,$4,2,3,event_id FROM audit RETURNING command_id,audit_event_id
			), activation AS (
				INSERT INTO carlina.map_runtime_activations(activation_generation,document_id,document_version,document_digest,validation_id,validation_state,validation_contract,validator_scope_digest,observation_digest,command_id,audit_event_id)
				SELECT 3,$3::uuid,1,$5,$4,'succeeded','map-profile-validator-v1',$6,$7,command_id,audit_event_id FROM command RETURNING command_id
			) UPDATE carlina.map_runtime_head SET activation_generation=3,document_id=$3::uuid,document_version=1,document_digest=$5,validation_id=$4,validator_scope_digest=$6,observation_digest=$7,command_id=(SELECT command_id FROM activation) WHERE singleton`, actor.UserID, actor.SessionID, document.DocumentID, validation.ValidationID, document.DocumentDigest, validation.ValidatorScopeDigest, validation.ObservationDigest)
			if err != nil {
				return err
			}
		default:
			t.Fatalf("unknown immediate audit case %q", kind)
		}
		if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,event_type,subject_type,subject_id,outcome,details) VALUES($1::uuid,'map_runtime.extra','installation_map_runtime','extra','success','{}'::jsonb)`, actor.UserID)
		return err
	})
}
