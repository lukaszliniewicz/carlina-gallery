//go:build integration

package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

func TestSchema68RejectsDirectNextcloudOriginAuthorityWritesAgainstPostgreSQL(t *testing.T) {
	url := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := Open(ctx, url, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	resetSchema66Fixture(t, ctx, p)
	if err = applyMigrationsThrough(ctx, p, 68); err != nil {
		t.Fatalf("apply schema 68: %v", err)
	}
	if _, err = p.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest) VALUES('https://forged-command.example.test','public',carlina.nextcloud_origin_definition_digest_v1('https://forged-command.example.test','public'))`); err == nil {
		t.Fatal("direct uncommanded definition insert succeeded")
	}
	if _, err = p.Exec(ctx, `UPDATE carlina.nextcloud_origin_authority_head SET authority_digest=repeat('0',64) WHERE singleton`); err == nil {
		t.Fatal("direct uncommanded authority update succeeded")
	}
	var membershipUpdateGuard bool
	if err = p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_trigger WHERE tgrelid='carlina.nextcloud_origin_authority_memberships'::regclass AND tgname='nextcloud_origin_authority_memberships_reject_update' AND NOT tgisinternal)`).Scan(&membershipUpdateGuard); err != nil || !membershipUpdateGuard {
		t.Fatalf("existing membership update guard disappeared: %v", err)
	}
}

func TestSchema68PausesAndResumesExactBootstrapOriginAgainstPostgreSQL(t *testing.T) {
	url := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := Open(ctx, url, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	resetSchema66Fixture(t, ctx, p)
	const origin = "https://bootstrap-pause.example.test"
	if _, err = p.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES($1,1)`, origin); err != nil {
		t.Fatal(err)
	}
	var revisionID string
	var runtimeGeneration int64
	if err = p.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES($1) RETURNING revision_id::text,generation`, origin).Scan(&revisionID, &runtimeGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err = p.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin=$3 WHERE singleton`, revisionID, runtimeGeneration, origin); err != nil {
		t.Fatal(err)
	}
	if err = applyMigrationsThrough(ctx, p, 68); err != nil {
		t.Fatalf("apply schema 68 over bootstrap authority: %v", err)
	}
	// The schema-68 migration assertion above remains version-specific. The
	// repository lifecycle calls below qualify current-version behavior and
	// therefore need the complete current database contract.
	if _, err = ApplyMigrationsWithPhases(ctx, p, nil); err != nil {
		t.Fatalf("advance bootstrap repository fixture to current schema: %v", err)
	}

	actor := nextcloudorigin.Actor{RequestID: "bootstrap-status"}
	if err = p.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES('bootstrap.admin','Bootstrap admin','admin') RETURNING user_id::text`).Scan(&actor.UserID); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('c',64),repeat('d',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, actor.UserID).Scan(&actor.SessionID); err != nil {
		t.Fatal(err)
	}
	repository := nextcloudorigin.NewRepository(p)
	before, err := repository.AdministratorStatus(ctx, actor)
	if err != nil || len(before.Origins) != 1 || before.Origins[0].OriginRevisionID != revisionID || before.Origins[0].State != nextcloudorigin.LifecycleActive || before.Origins[0].ValidationState != nextcloudorigin.ValidationBootstrap {
		t.Fatalf("bootstrap status = %+v, %v", before, err)
	}
	actor.RequestID = "bootstrap-pause"
	paused, err := repository.Pause(ctx, actor, before.Authority, nextcloudorigin.LifecycleInput{
		OriginRevisionID:            revisionID,
		ExpectedLifecycleGeneration: before.Origins[0].LifecycleGeneration,
		ExpectedLifecycleState:      nextcloudorigin.LifecycleActive,
	})
	if err != nil {
		t.Fatalf("pause bootstrap: %v", err)
	}
	snapshot, err := nextcloudorigin.ReadSnapshot(ctx, p)
	if err != nil || len(snapshot.Origins) != 1 || snapshot.Origins[0].State != nextcloudorigin.LifecyclePaused || snapshot.Origins[0].ValidationState != nextcloudorigin.ValidationBootstrap {
		t.Fatalf("paused bootstrap snapshot = %+v, %v", snapshot, err)
	}
	if _, err = nextcloudorigin.ResolvePinned(ctx, p, revisionID); !errors.Is(err, nextcloudorigin.ErrUnavailable) {
		t.Fatalf("paused bootstrap resolve = %v", err)
	}
	actor.RequestID = "bootstrap-resume"
	resumed, err := repository.Resume(ctx, actor, paused.Authority, nextcloudorigin.LifecycleInput{
		OriginRevisionID:            revisionID,
		ExpectedLifecycleGeneration: paused.Origins[0].LifecycleGeneration,
		ExpectedLifecycleState:      nextcloudorigin.LifecyclePaused,
	})
	if err != nil {
		t.Fatalf("resume bootstrap: %v", err)
	}
	if resumed.Origins[0].State != nextcloudorigin.LifecycleActive || resumed.Origins[0].ValidationState != nextcloudorigin.ValidationBootstrap {
		t.Fatalf("resumed bootstrap status = %+v", resumed)
	}
	if _, err = nextcloudorigin.ResolvePinned(ctx, p, revisionID); err != nil {
		t.Fatalf("resumed bootstrap resolve: %v", err)
	}
}
