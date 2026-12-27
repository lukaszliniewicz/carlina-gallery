//go:build integration

package nextcloudorigin

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// This is intentionally small but exercises the production command path with
// a fresh schema, including the deferred command/audit validators.
func TestAdministratorStagePauseResumeAgainstPostgreSQL(t *testing.T) {
	url := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 1, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err = database.ApplyMigrationsWithPhase(ctx, p, 16, func(phaseCtx context.Context, tx pgx.Tx) error {
		return sourceconfig.InitializeEmptyIfFreshTx(phaseCtx, tx)
	}); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	var actor Actor
	if err = p.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES('origin.admin','Origin admin','admin') RETURNING user_id::text`).Scan(&actor.UserID); err != nil {
		t.Fatal(err)
	}
	actor.RequestID = "origin-stage-1"
	if err = p.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('a',64),repeat('b',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, actor.UserID).Scan(&actor.SessionID); err != nil {
		t.Fatal(err)
	}
	r := NewRepository(p)
	before, err := r.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := r.Stage(ctx, actor, before.Authority, StageInput{CanonicalOrigin: "https://stage.example.test", NetworkPolicy: NetworkPublic})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if staged.Authority.Generation != before.Authority.Generation+1 || len(staged.Origins) != 1 || staged.Origins[0].State != LifecycleStaged || staged.Origins[0].ValidationState != ValidationUnvalidated {
		t.Fatalf("staged status = %+v", staged)
	}
	if _, err = r.Stage(ctx, actor, before.Authority, StageInput{CanonicalOrigin: "https://stage.example.test", NetworkPolicy: NetworkPublic}); err != nil {
		t.Fatalf("exact replay: %v", err)
	}
	actor.RequestID = "origin-stage-1"
	if _, err = r.Stage(ctx, actor, staged.Authority, StageInput{CanonicalOrigin: "https://other.example.test", NetworkPolicy: NetworkPublic}); !errors.Is(err, ErrConflict) {
		t.Fatalf("replay mismatch = %v", err)
	}
	actor.RequestID = "origin-pause-1"
	paused, err := r.Pause(ctx, actor, staged.Authority, LifecycleInput{OriginRevisionID: staged.Origins[0].OriginRevisionID, ExpectedLifecycleGeneration: staged.Origins[0].LifecycleGeneration, ExpectedLifecycleState: LifecycleStaged})
	if err != nil {
		t.Fatalf("pause: %v", err)
	}
	if _, err = ResolvePinned(ctx, p, staged.Origins[0].OriginRevisionID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("paused resolve = %v", err)
	}
	actor.RequestID = "origin-stage-1"
	historical, err := r.Stage(ctx, actor, before.Authority, StageInput{CanonicalOrigin: "https://stage.example.test", NetworkPolicy: NetworkPublic})
	if err != nil {
		t.Fatalf("historical stage replay after pause: %v", err)
	}
	if historical.Authority != staged.Authority || len(historical.Origins) != 1 || historical.Origins[0].State != LifecycleStaged {
		t.Fatalf("historical stage replay after pause = %+v, want original generation %d/staged", historical, staged.Authority.Generation)
	}
	actor.RequestID = "origin-stage-1"
	if _, err = r.Stage(ctx, actor, paused.Authority, StageInput{CanonicalOrigin: "https://other.example.test", NetworkPolicy: NetworkPublic}); !errors.Is(err, ErrConflict) {
		t.Fatalf("historical replay mismatch after pause = %v", err)
	}
	actor.RequestID = "origin-resume-rejected"
	if _, err = r.Resume(ctx, actor, paused.Authority, LifecycleInput{OriginRevisionID: staged.Origins[0].OriginRevisionID, ExpectedLifecycleGeneration: paused.Origins[0].LifecycleGeneration, ExpectedLifecycleState: LifecyclePaused}); !errors.Is(err, ErrConflict) {
		t.Fatalf("unvalidated resume = %v", err)
	}
	var commandCount, auditCount int
	if err = p.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.nextcloud_origin_commands),(SELECT count(*) FROM carlina.audit_events WHERE subject_type='nextcloud_origin')`).Scan(&commandCount, &auditCount); err != nil || commandCount != 2 || auditCount != 2 {
		t.Fatalf("command/audit counts = %d/%d, %v", commandCount, auditCount, err)
	}
}

func TestAdministratorValidationAndActivationAgainstPostgreSQL(t *testing.T) {
	url := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := database.Open(ctx, url, database.PoolSettings{MaxConnections: 1, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if _, err = database.ApplyMigrationsWithPhase(ctx, p, 16, func(phaseCtx context.Context, tx pgx.Tx) error {
		return sourceconfig.InitializeEmptyIfFreshTx(phaseCtx, tx)
	}); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	var actor Actor
	if err = p.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name,system_role) VALUES('validation.admin','Validation admin','admin') RETURNING user_id::text`).Scan(&actor.UserID); err != nil {
		t.Fatal(err)
	}
	if err = p.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('a',64),repeat('b',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, actor.UserID).Scan(&actor.SessionID); err != nil {
		t.Fatal(err)
	}
	r := NewRepository(p)
	actor.RequestID = "validation-stage"
	before, err := r.AdministratorStatus(ctx, actor)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := r.Stage(ctx, actor, before.Authority, StageInput{CanonicalOrigin: "https://validate.example.test", NetworkPolicy: NetworkPublic})
	if err != nil {
		t.Fatal(err)
	}
	target := staged.Origins[0]
	if _, err = ResolvePinned(ctx, p, target.OriginRevisionID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("staged runtime resolve = %v", err)
	}
	candidate, err := ResolveCandidate(ctx, p, target.OriginRevisionID)
	if err != nil {
		t.Fatalf("candidate = %v", err)
	}
	if candidate.ValidationState != ValidationUnvalidated || candidate.ValidationID != 0 {
		t.Fatalf("candidate = %+v", candidate)
	}
	actor.RequestID = "validation-success"
	proof := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	validated, err := r.PublishValidation(ctx, actor, staged.Authority, ValidationInput{OriginRevisionID: target.OriginRevisionID, ExpectedLifecycleGeneration: target.LifecycleGeneration, ExpectedLifecycleState: LifecycleStaged, Outcome: ValidationSucceeded, ProofDigest: proof})
	if err != nil {
		t.Fatalf("publish validation: %v", err)
	}
	if validated.Origins[0].State != LifecycleStaged || validated.Origins[0].ValidationState != ValidationValidated {
		t.Fatalf("validated = %+v", validated)
	}
	if _, err = ResolvePinned(ctx, p, target.OriginRevisionID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("validated staged runtime resolve = %v", err)
	}
	if _, err = ResolveCandidate(ctx, p, target.OriginRevisionID); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("validated candidate resolve = %v", err)
	}
	actor.RequestID = "validation-activate"
	active, err := r.Activate(ctx, actor, validated.Authority, ActivationInput{OriginRevisionID: target.OriginRevisionID, ExpectedLifecycleGeneration: validated.Origins[0].LifecycleGeneration, ExpectedLifecycleState: LifecycleStaged})
	if err != nil {
		t.Fatalf("activate: %v", err)
	}
	if active.Origins[0].State != LifecycleActive || active.Origins[0].ValidationState != ValidationValidated {
		t.Fatalf("active = %+v", active)
	}
	var selectionID, pinnedOriginID, installationSelectionID string
	if err = p.QueryRow(ctx, `SELECT revision_id::text,origin_revision_id::text FROM carlina.nextcloud_runtime_revisions ORDER BY generation DESC LIMIT 1`).Scan(&selectionID, &pinnedOriginID); err != nil {
		t.Fatal(err)
	}
	if selectionID == target.OriginRevisionID || pinnedOriginID != target.OriginRevisionID {
		t.Fatalf("runtime selection/pin = %q/%q, want distinct selection and exact candidate", selectionID, pinnedOriginID)
	}
	if err = p.QueryRow(ctx, `SELECT nextcloud_runtime_revision_id::text FROM carlina.installation WHERE singleton`).Scan(&installationSelectionID); err != nil || installationSelectionID != selectionID {
		t.Fatalf("installation selection = %q, %v; want %q", installationSelectionID, err, selectionID)
	}
	runtime, err := sourceconfig.ReadActive(ctx, p)
	if err != nil || !runtime.Active || runtime.SelectionRevisionID != selectionID || runtime.OriginRevisionID != target.OriginRevisionID {
		t.Fatalf("ReadActive() = %#v, %v", runtime, err)
	}
	// A routine standalone migration replay runs the same schema-16 phase
	// under MaxConnections=1. After schema 71, selection is validated through
	// the exact origin witness rather than the immutable bootstrap allowlist.
	if _, err = database.ApplyMigrationsWithPhase(ctx, p, 16, sourceconfig.InitializeEmptyIfFreshTx); err != nil {
		t.Fatalf("public migration replay after Settings activation: %v", err)
	}
	replayedRuntime, err := sourceconfig.ReadActive(ctx, p)
	if err != nil || replayedRuntime != runtime {
		t.Fatalf("ReadActive() after public migration replay = %#v, %v; want %#v", replayedRuntime, err, runtime)
	}
	// Setup's post-migration authority synchronization carries its sealed
	// bootstrap history, not the selected runtime origin. It must preserve the
	// exact newer pin rather than URL-matching it back to that history.
	if err = sourceconfig.SynchronizeInitial(ctx, p, []string{}); err != nil {
		t.Fatalf("setup authority replay after Settings activation: %v", err)
	}
	setupReplayedRuntime, err := sourceconfig.ReadActive(ctx, p)
	if err != nil || setupReplayedRuntime != runtime {
		t.Fatalf("ReadActive() after setup authority replay = %#v, %v; want %#v", setupReplayedRuntime, err, runtime)
	}
	// A selected origin may be paused without invalidating its immutable runtime
	// pin. Maintenance/migration replay must preserve that exact paused member.
	actor.RequestID = "validation-pause-selected"
	paused, err := r.Pause(ctx, actor, active.Authority, LifecycleInput{OriginRevisionID: target.OriginRevisionID, ExpectedLifecycleGeneration: active.Origins[0].LifecycleGeneration, ExpectedLifecycleState: LifecycleActive})
	if err != nil {
		t.Fatalf("pause selected origin: %v", err)
	}
	if _, err = database.ApplyMigrationsWithPhase(ctx, p, 16, sourceconfig.InitializeEmptyIfFreshTx); err != nil {
		t.Fatalf("public migration replay while selected origin paused: %v", err)
	}
	if err = sourceconfig.SynchronizeInitial(ctx, p, []string{}); err != nil {
		t.Fatalf("setup authority replay while selected origin paused: %v", err)
	}
	actor.RequestID = "validation-resume-selected"
	active, err = r.Resume(ctx, actor, paused.Authority, LifecycleInput{OriginRevisionID: target.OriginRevisionID, ExpectedLifecycleGeneration: paused.Origins[0].LifecycleGeneration, ExpectedLifecycleState: LifecyclePaused})
	if err != nil {
		t.Fatalf("resume selected origin: %v", err)
	}
	if _, err = ResolvePinned(ctx, p, target.OriginRevisionID); err != nil {
		t.Fatalf("active runtime resolve: %v", err)
	}
	actor.RequestID = "validation-activate-active-input"
	if _, err = r.Activate(ctx, actor, active.Authority, ActivationInput{OriginRevisionID: target.OriginRevisionID, ExpectedLifecycleGeneration: active.Origins[0].LifecycleGeneration, ExpectedLifecycleState: LifecycleActive}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("active activation input = %v, want invalid", err)
	}
	actor.RequestID = "validation-retire-current"
	if _, err = r.Retire(ctx, actor, active.Authority, LifecycleInput{OriginRevisionID: target.OriginRevisionID, ExpectedLifecycleGeneration: active.Origins[0].LifecycleGeneration, ExpectedLifecycleState: LifecycleActive}); !errors.Is(err, ErrConflict) {
		t.Fatalf("retire current = %v, want conflict", err)
	}

	// A second staged candidate has no durable dependency and is not selected,
	// so retirement is a normal audited publication rather than a hidden
	// retargeting of the runtime selection.
	actor.RequestID = "validation-stage-retire"
	withRetireCandidate, err := r.Stage(ctx, actor, active.Authority, StageInput{CanonicalOrigin: "https://retire.example.test", NetworkPolicy: NetworkPublic})
	if err != nil {
		t.Fatalf("stage retirement candidate: %v", err)
	}
	var retirementCandidate AdministratorOrigin
	for _, origin := range withRetireCandidate.Origins {
		if origin.OriginRevisionID != target.OriginRevisionID {
			retirementCandidate = origin
			break
		}
	}
	if retirementCandidate.OriginRevisionID == "" || retirementCandidate.Dependencies.Blocked() {
		t.Fatalf("retirement candidate = %+v", retirementCandidate)
	}

	// A syntactically valid retire command without its required lifecycle,
	// authority, result and audit publication must fail its deferred proof.
	fakeRetire, err := p.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var fakeCommandID string
	err = fakeRetire.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_commands(
			command,actor_user_id,actor_session_id,request_id,input_digest,
			expected_authority_generation,expected_authority_generation_id,expected_authority_digest,
			target_origin_revision_id,previous_lifecycle_generation,previous_lifecycle_state
		)
		SELECT 'retire',$1::uuid,$2::uuid,'raw-incomplete-retire',
			carlina.nextcloud_origin_command_digest_v1('retire',h.authority_generation,h.authority_generation_id,h.authority_digest,NULL,NULL,$3::uuid,$4,'staged'),
			h.authority_generation,h.authority_generation_id,h.authority_digest,$3::uuid,$4,'staged'
		FROM carlina.nextcloud_origin_authority_head AS h WHERE h.singleton
		RETURNING command_id::text`, actor.UserID, actor.SessionID, retirementCandidate.OriginRevisionID, retirementCandidate.LifecycleGeneration).Scan(&fakeCommandID)
	if err != nil {
		_ = fakeRetire.Rollback(ctx)
		t.Fatalf("fabricate retire command: %v", err)
	}
	if err = fakeRetire.Commit(ctx); err == nil {
		t.Fatalf("incomplete retire command %s unexpectedly committed", fakeCommandID)
	}

	// The retirement itself is otherwise valid. A hostile same-transaction
	// validation fact carrying the retire command ID must still poison the
	// publication rather than escaping through schema-69's fact dispatcher.
	if _, err = p.Exec(ctx, `
		CREATE FUNCTION carlina.test_smuggle_retire_validation_fact() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.command='retire' THEN
				INSERT INTO carlina.nextcloud_origin_validation_facts(origin_revision_id,validation_kind,validation_state,proof_digest,command_id)
				VALUES(NEW.target_origin_revision_id,'login_flow_ocs_dav','succeeded',repeat('f',64),NEW.command_id);
			END IF;
			RETURN NEW;
		END;
		$$;
		CREATE TRIGGER test_smuggle_retire_validation_fact
		AFTER INSERT ON carlina.nextcloud_origin_commands
		FOR EACH ROW EXECUTE FUNCTION carlina.test_smuggle_retire_validation_fact()`); err != nil {
		t.Fatalf("install retirement fact smuggler: %v", err)
	}
	actor.RequestID = "validation-retire-smuggled"
	if _, err = r.Retire(ctx, actor, withRetireCandidate.Authority, LifecycleInput{OriginRevisionID: retirementCandidate.OriginRevisionID, ExpectedLifecycleGeneration: retirementCandidate.LifecycleGeneration, ExpectedLifecycleState: LifecycleStaged}); err == nil {
		t.Fatal("retirement with smuggled validation fact unexpectedly committed")
	}
	if _, err = p.Exec(ctx, `DROP TRIGGER test_smuggle_retire_validation_fact ON carlina.nextcloud_origin_commands; DROP FUNCTION carlina.test_smuggle_retire_validation_fact()`); err != nil {
		t.Fatalf("remove retirement fact smuggler: %v", err)
	}

	actor.RequestID = "validation-retire-non-current"
	retired, err := r.Retire(ctx, actor, withRetireCandidate.Authority, LifecycleInput{OriginRevisionID: retirementCandidate.OriginRevisionID, ExpectedLifecycleGeneration: retirementCandidate.LifecycleGeneration, ExpectedLifecycleState: LifecycleStaged})
	if err != nil {
		t.Fatalf("retire dependency-free non-current candidate: %v", err)
	}
	var foundRetired bool
	for _, origin := range retired.Origins {
		if origin.OriginRevisionID == retirementCandidate.OriginRevisionID {
			foundRetired = origin.State == LifecycleRetired
		}
	}
	if !foundRetired {
		t.Fatalf("retired status = %+v", retired)
	}

	for name, statement := range map[string]string{
		"null pin":      `INSERT INTO carlina.nextcloud_runtime_revisions(origin,origin_revision_id) VALUES ('https://validate.example.test',NULL)`,
		"arbitrary pin": `INSERT INTO carlina.nextcloud_runtime_revisions(origin,origin_revision_id) VALUES ('https://validate.example.test','00000000-0000-0000-0000-000000000001')`,
		"raw pointer":   `UPDATE carlina.installation SET nextcloud_runtime_revision_id=NULL WHERE singleton`,
	} {
		if _, err = p.Exec(ctx, statement); err == nil {
			t.Fatalf("%s forgery unexpectedly committed", name)
		}
	}
}
