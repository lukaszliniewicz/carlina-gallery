//go:build integration

package locationauthority

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestLocationAuthorityPostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fixture := newFixture(t, ctx, pool)
	repo, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	status, err := repo.Status(ctx, fixture.owner, fixture.asset)
	if err != nil || status.Generation != 0 || status.Source == nil || status.Effective == nil || status.ReleasePolicy != ReleaseExact {
		t.Fatalf("initial status=%+v err=%v", status, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_revision_location_facts SET source_revision='rewritten-v1' WHERE revision_id=$1::uuid`, fixture.revision); err == nil {
		t.Fatal("immutable EXIF location fact accepted an update")
	}
	lat, lon := 50.1, 19.5
	set := Input{AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: 0, Operation: OperationSet, Latitude: &lat, Longitude: &lon, ReleasePolicy: ReleaseCoarse, IdempotencyKey: "location-set"}
	status, err = repo.Apply(ctx, fixture.owner, set)
	if err != nil || status.Generation != 1 || status.CoordinateMode != CoordinateModeManual || status.Manual == nil || status.Effective == nil || status.ReleasePolicy != ReleaseCoarse {
		t.Fatalf("manual set status=%+v err=%v", status, err)
	}
	if got := projection(t, ctx, pool, fixture.asset); got != "manual:coarse:19.5:50.1" {
		t.Fatalf("manual projection=%q", got)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.asset_location_authority_revisions SET release_policy='hidden' WHERE authority_revision_id=$1::uuid`, *status.CurrentAuthorityRevisionID); err == nil {
		t.Fatal("append-only location authority revision accepted an update")
	}
	replay, err := repo.Apply(ctx, fixture.owner, set)
	if err != nil || !replay.Replayed || replay.Generation != 1 {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
	badReplay := set
	badReplay.Longitude = ptr(19.6)
	if _, err := repo.Apply(ctx, fixture.owner, badReplay); !errors.Is(err, ErrReplayConflict) {
		t.Fatalf("divergent replay=%v", err)
	}
	hide := Input{AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: 1, Operation: OperationSource, ReleasePolicy: ReleaseHidden, IdempotencyKey: "location-hide"}
	status, err = repo.Apply(ctx, fixture.manager, hide)
	if err != nil || status.Generation != 2 || status.CoordinateMode != CoordinateModeSource || status.Effective == nil || status.ReleasePolicy != ReleaseHidden {
		t.Fatalf("hide=%+v err=%v", status, err)
	}
	if status.Effective.Latitude != 50 || status.Effective.Longitude != 19 {
		t.Fatalf("hidden administrative effective point=%+v", status.Effective)
	}
	if got := projection(t, ctx, pool, fixture.asset); got != "" {
		t.Fatalf("hidden projection=%q", got)
	}
	restore := Input{AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: 2, Operation: OperationRestore, RestoreAuthorityRevisionID: strings.ToUpper(*replay.CurrentAuthorityRevisionID), IdempotencyKey: "location-restore"}
	status, err = repo.Apply(ctx, fixture.owner, restore)
	if err != nil || status.Generation != 3 || status.CoordinateMode != CoordinateModeManual || status.Effective == nil || status.ReleasePolicy != ReleaseCoarse {
		t.Fatalf("restore=%+v err=%v", status, err)
	}
	if got := projection(t, ctx, pool, fixture.asset); got != "manual:coarse:19.5:50.1" {
		t.Fatalf("restored projection=%q", got)
	}
	restore.RestoreAuthorityRevisionID = strings.ToLower(restore.RestoreAuthorityRevisionID)
	replayedRestore, err := repo.Apply(ctx, fixture.owner, restore)
	if err != nil || !replayedRestore.Replayed || replayedRestore.Generation != 3 {
		t.Fatalf("canonical restore replay=%+v err=%v", replayedRestore, err)
	}
	stale := set
	stale.ExpectedGeneration = 2
	stale.IdempotencyKey = "location-stale"
	if _, err := repo.Apply(ctx, fixture.owner, stale); !errors.Is(err, ErrGeneration) {
		t.Fatalf("stale generation=%v", err)
	}
	if _, err := repo.Status(ctx, fixture.contributor, fixture.asset); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("contributor status=%v", err)
	}
	if _, err := repo.Apply(ctx, fixture.contributor, Input{AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: 3, Operation: OperationSource, ReleasePolicy: ReleaseExact, IdempotencyKey: "contributor"}); !errors.Is(err, ErrAccessDenied) {
		t.Fatalf("contributor command=%v", err)
	}

	secondRevision := readyRevision(t, ctx, pool, fixture, 2)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := PublishEXIFFact(ctx, tx, fixture.asset, fixture.library, secondRevision, "media-inspection-v1", &Point{Latitude: 51, Longitude: 20}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = repo.Status(ctx, fixture.owner, fixture.asset)
	if err != nil || status.RevisionID != secondRevision || status.Source == nil || status.Source.Latitude != 51 || status.Manual == nil || status.Effective == nil || status.Effective.Latitude != 50.1 {
		t.Fatalf("manual authority after revision replacement=%+v err=%v", status, err)
	}
	staleRevision := Input{AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: 3, Operation: OperationSource, ReleasePolicy: ReleaseExact, IdempotencyKey: "stale-revision"}
	if _, err := repo.Apply(ctx, fixture.owner, staleRevision); !errors.Is(err, ErrRevision) {
		t.Fatalf("stale revision command=%v", err)
	}
	useSuccessorSource := Input{AssetID: fixture.asset, RevisionID: secondRevision, ExpectedGeneration: 3, Operation: OperationSource, ReleasePolicy: ReleaseExact, IdempotencyKey: "successor-source"}
	status, err = repo.Apply(ctx, fixture.owner, useSuccessorSource)
	if err != nil || status.Generation != 4 || status.Effective == nil || status.Effective.Latitude != 51 || status.Effective.Longitude != 20 {
		t.Fatalf("successor source=%+v err=%v", status, err)
	}
	if got := projection(t, ctx, pool, fixture.asset); got != "exif:exact:20.0:51.0" {
		t.Fatalf("successor source projection=%q", got)
	}

	thirdRevision := readyRevision(t, ctx, pool, fixture, 3)
	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := PublishEXIFFact(ctx, tx, fixture.asset, fixture.library, thirdRevision, "media-inspection-v1", nil); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = repo.Status(ctx, fixture.owner, fixture.asset)
	if err != nil || status.RevisionID != thirdRevision || status.Source != nil || status.Effective != nil || status.Generation != 4 {
		t.Fatalf("no-GPS source successor=%+v err=%v", status, err)
	}
	if got := projection(t, ctx, pool, fixture.asset); got != "" {
		t.Fatalf("no-GPS source projection=%q", got)
	}
	manualLatitude, manualLongitude := -33.9, 151.2
	noGPSManual := Input{AssetID: fixture.asset, RevisionID: thirdRevision, ExpectedGeneration: 4, Operation: OperationSet, Latitude: &manualLatitude, Longitude: &manualLongitude, ReleasePolicy: ReleaseExact, IdempotencyKey: "no-gps-manual"}
	status, err = repo.Apply(ctx, fixture.manager, noGPSManual)
	if err != nil || status.Generation != 5 || status.Source != nil || status.Manual == nil || status.Effective == nil || status.Effective.Latitude != manualLatitude || status.Effective.Longitude != manualLongitude {
		t.Fatalf("no-GPS manual=%+v err=%v", status, err)
	}
	if got := projection(t, ctx, pool, fixture.asset); got != "manual:exact:151.2:-33.9" {
		t.Fatalf("no-GPS manual projection=%q", got)
	}
	negativeZero := math.Copysign(0, -1)
	positiveZero := float64(0)
	zeroCommand := Input{AssetID: fixture.asset, RevisionID: thirdRevision, ExpectedGeneration: 5, Operation: OperationSet, Latitude: &negativeZero, Longitude: &positiveZero, ReleasePolicy: ReleaseExact, IdempotencyKey: "canonical-zero"}
	status, err = repo.Apply(ctx, fixture.owner, zeroCommand)
	if err != nil || status.Generation != 6 || status.Effective == nil || math.Signbit(status.Effective.Latitude) {
		t.Fatalf("canonical zero command=%+v err=%v", status, err)
	}
	zeroCommand.Latitude = &positiveZero
	zeroReplay, err := repo.Apply(ctx, fixture.owner, zeroCommand)
	if err != nil || !zeroReplay.Replayed || zeroReplay.Generation != 6 {
		t.Fatalf("canonical zero replay=%+v err=%v", zeroReplay, err)
	}
	var history, audits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_location_authority_revisions WHERE asset_id=$1::uuid`, fixture.asset).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND subject_type='asset_location_authority'`, fixture.library).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if history != 6 || audits != 6 {
		t.Fatalf("history=%d audits=%d", history, audits)
	}
}

func TestLocationAuthoritySameGenerationRacePostgreSQL(t *testing.T) {
	url := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 8, ConnectTimeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fixture := newFixture(t, ctx, pool)
	repo, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	firstLatitude, firstLongitude := 40.1, 10.1
	secondLatitude, secondLongitude := 40.2, 10.2
	commands := []Input{
		{AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: 0, Operation: OperationSet, Latitude: &firstLatitude, Longitude: &firstLongitude, ReleasePolicy: ReleaseExact, IdempotencyKey: "same-generation-first"},
		{AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: 0, Operation: OperationSet, Latitude: &secondLatitude, Longitude: &secondLongitude, ReleasePolicy: ReleaseCoarse, IdempotencyKey: "same-generation-second"},
	}
	start := make(chan struct{})
	results := make(chan error, len(commands))
	for _, command := range commands {
		go func(input Input) {
			<-start
			_, applyErr := repo.Apply(ctx, fixture.owner, input)
			results <- applyErr
		}(command)
	}
	close(start)
	succeeded, conflicted := 0, 0
	for range commands {
		switch result := <-results; {
		case result == nil:
			succeeded++
		case errors.Is(result, ErrGeneration):
			conflicted++
		default:
			t.Fatalf("same-generation race returned %v", result)
		}
	}
	if succeeded != 1 || conflicted != 1 {
		t.Fatalf("same-generation race succeeded=%d conflicted=%d", succeeded, conflicted)
	}
	var history, audits int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.asset_location_authority_revisions WHERE asset_id=$1::uuid`, fixture.asset).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE library_id=$1::uuid AND subject_type='asset_location_authority'`, fixture.library).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if history != 1 || audits != 1 {
		t.Fatalf("same-generation effects history=%d audits=%d", history, audits)
	}
}

type fixture struct {
	library, blob, asset, revision string
	owner, manager, contributor    Actor
}

func newFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) fixture {
	t.Helper()
	suffix := fmt.Sprintf("location-%d", time.Now().UnixNano())
	var store, library string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, suffix).Scan(&store); err != nil {
		t.Fatal(err)
	}
	var err error
	library, err = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, suffix, "Location "+suffix, store, "", "")
	if err != nil {
		t.Fatal(err)
	}
	makeActor := func(name, role string) Actor {
		var user, session string
		csrfCharacter := map[string]string{"owner": "a", "manager": "b", "contributor": "c"}[name]
		csrf := strings.Repeat(csrfCharacter, 64)
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES($1,$2) RETURNING user_id::text`, name+suffix, name).Scan(&user); err != nil {
			t.Fatal(err)
		}
		token := sha256.Sum256([]byte(name + suffix))
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,client_label,created_at,last_seen_at,rotated_at,idle_expires_at,absolute_expires_at) VALUES($1::uuid,$2,$3,1,'location-test',clock_timestamp(),clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 hour',clock_timestamp()+interval '1 hour') RETURNING session_id::text`, user, hex.EncodeToString(token[:]), csrf).Scan(&session); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state,location_precision,membership_revision,created_by) VALUES($1::uuid,$2::uuid,$3,'active','exact',1,$2::uuid) RETURNING library_id::text`, library, user, role).Scan(new(string)); err != nil {
			t.Fatal(err)
		}
		return Actor{UserID: user, SessionID: session, CSRFHash: csrf, RequestID: "location-test"}
	}
	owner := makeActor("owner", "owner")
	manager := makeActor("manager", "manager")
	contributor := makeActor("contributor", "contributor")
	var blob, asset, job, revision string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.blobs(library_id,store_id,purpose,object_key,sha256,byte_length,media_type) VALUES($1::uuid,$2::uuid,'original',$3,repeat('1',64),10,'image/jpeg') RETURNING blob_id::text`, library, store, suffix+".jpg").Scan(&blob); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.assets(library_id) VALUES($1::uuid) RETURNING asset_id::text`, library).Scan(&asset); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,idempotency_key,max_attempts,result,finished_at) VALUES('media','media.inspect','{}','succeeded',1,$1,1,'{}',clock_timestamp()) RETURNING job_id::text`, suffix).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,source_width,source_height,width,height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,1,'location.jpg','image/jpeg',10,repeat('1',64),'ready',10,10,10,10,1,'media-inspection-v1',clock_timestamp(),$4::uuid) RETURNING revision_id::text`, asset, library, blob, job).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, asset, revision); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := PublishEXIFFact(ctx, tx, asset, library, revision, "media-inspection-v1", &Point{Latitude: 50, Longitude: 19}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return fixture{library, blob, asset, revision, owner, manager, contributor}
}

func readyRevision(t *testing.T, ctx context.Context, pool *pgxpool.Pool, fixture fixture, number int) string {
	t.Helper()
	suffix := fmt.Sprintf("location-revision-%d-%d", number, time.Now().UnixNano())
	var job, revision string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.jobs(queue,kind,payload,state,priority,idempotency_key,max_attempts,result,finished_at) VALUES('media','media.inspect','{}','succeeded',1,$1,1,'{}',clock_timestamp()) RETURNING job_id::text`, suffix).Scan(&job); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.asset_revisions(asset_id,library_id,blob_id,revision_number,source_filename,media_type,byte_length,sha256,state,source_width,source_height,width,height,orientation,inspection_version,inspected_at,inspection_job_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,'image/jpeg',10,repeat('1',64),'ready',10,10,10,10,1,'media-inspection-v1',clock_timestamp(),$6::uuid) RETURNING revision_id::text`, fixture.asset, fixture.library, fixture.blob, number, suffix+".jpg", job).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET current_revision_id=$2::uuid WHERE asset_id=$1::uuid`, fixture.asset, revision); err != nil {
		t.Fatal(err)
	}
	return revision
}
func projection(t *testing.T, ctx context.Context, pool *pgxpool.Pool, asset string) string {
	t.Helper()
	var source, policy string
	var lon, lat float64
	err := pool.QueryRow(ctx, `SELECT source,release_policy,ST_X(point),ST_Y(point) FROM carlina.asset_locations WHERE asset_id=$1::uuid`, asset).Scan(&source, &policy, &lon, &lat)
	if errors.Is(err, pgx.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%s:%s:%.1f:%.1f", source, policy, lon, lat)
}
func ptr(v float64) *float64 { return &v }
