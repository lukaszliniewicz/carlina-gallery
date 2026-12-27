//go:build integration

package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Schema 69 makes validation and activation local publication commands.  This
// file deliberately assembles their rows with raw SQL, so a test can never
// pass merely because the repository constructed a valid transaction for us.
// Every rejected case is required to fail at the dedicated deferred-integrity
// boundary and to roll back every row belonging to that transaction.

type schema69RawValidationOptions struct {
	actor                schema68AdversarialActor
	expected             schema68AdversarialAuthority
	requestID            string
	commandTargetID      string
	bodyTargetID         string
	previousGeneration   int64
	previousState        string
	outcome              string
	commandProof         string
	inputDigest          string
	factState            string
	factProof            string
	factProofSet         bool
	extraValidationFact  bool
	invalidPredecessorID string
	resultState          string
	resultGeneration     int64
	resultLifecycleID    string
	misleadingAuthority  bool
	extraAuthority       bool
	extraMembership      bool
	auditEvent           string
	auditRequestID       string
	auditSubjectID       string
	auditState           string
	auditGeneration      int64
}

type schema69RawActivationOptions struct {
	actor                schema68AdversarialActor
	expected             schema68AdversarialAuthority
	requestID            string
	commandTargetID      string
	bodyTargetID         string
	previousGeneration   int64
	previousState        string
	expectedValidationID int64
	insertValidationFact bool
	resultState          string
	resultGeneration     int64
	resultLifecycleID    string
	extraAuthority       bool
	extraMembership      bool
	auditEvent           string
	auditRequestID       string
	auditSubjectID       string
	auditState           string
	auditGeneration      int64
}

type schema69RawLifecycle struct {
	revisionID      string
	originID        string
	lifecycleID     string
	lifecycleGen    int64
	state           string
	validationState string
	validationID    *int64
}

type schema69RawScenario struct {
	admin    schema68AdversarialActor
	expected schema68AdversarialAuthority
	target   schema69RawLifecycle
	other    schema69RawLifecycle
}

func TestSchema69RejectsRawValidationForgingsAtDeferredBoundary(t *testing.T) {
	pool, ctx := openSchema69RawTest(t)

	cases := []struct {
		name  string
		setup func(*testing.T, context.Context, *pgxpool.Pool) schema69RawScenario
		forge func(schema69RawScenario) schema69RawValidationOptions
	}{
		{
			name: "unauthorized actor and session mismatch",
			setup: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69RawScenario {
				s := setupSchema69Staged(t, ctx, pool)
				other, err := insertSchema68Actor(ctx, pool, "schema69-user", "user", "b")
				if err != nil {
					t.Fatal(err)
				}
				s.admin.sessionID = other.sessionID
				return s
			},
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				return schema69ValidValidation(s, "schema69-unauthorized", strings.Repeat("a", 64))
			},
		},
		{
			name:  "stale expected authority",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				s.expected.digest = strings.Repeat("0", 64)
				return schema69ValidValidation(s, "schema69-stale-authority", strings.Repeat("b", 64))
			},
		},
		{
			name:  "stale expected lifecycle",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				o := schema69ValidValidation(s, "schema69-stale-lifecycle", strings.Repeat("c", 64))
				o.previousGeneration = s.target.lifecycleGen + 1
				return o
			},
		},
		{
			name: "validate target differs from fact and lifecycle result",
			setup: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69RawScenario {
				s := setupSchema69Staged(t, ctx, pool)
				s.other = stageSecondSchema69Origin(t, ctx, pool, s.admin)
				s.expected = readSchema68AuthorityOrFatal(t, ctx, pool)
				return s
			},
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				second := s.other
				o := schema69ValidValidation(s, "schema69-target-mismatch", strings.Repeat("d", 64))
				o.bodyTargetID = second.revisionID
				return o
			},
		},
		{
			name:  "validate fact state differs from command",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				o := schema69ValidValidation(s, "schema69-fact-state", strings.Repeat("e", 64))
				o.factState = "failed"
				o.factProof = ""
				o.factProofSet = true
				return o
			},
		},
		{
			name:  "false succeeded proof digest",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				o := schema69ValidValidation(s, "schema69-false-proof", strings.Repeat("f", 64))
				o.factProof = strings.Repeat("1", 64)
				o.factProofSet = true
				return o
			},
		},
		{
			name:  "extra command-linked validation fact",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				o := schema69ValidValidation(s, "schema69-extra-fact", strings.Repeat("3", 64))
				o.extraValidationFact = true
				return o
			},
		},
		{
			name:  "extra command-linked authority generation",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				o := schema69ValidValidation(s, "schema69-extra-generation", strings.Repeat("4", 64))
				o.extraAuthority = true
				return o
			},
		},
		{
			name:  "extra command-linked authority member",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				o := schema69ValidValidation(s, "schema69-extra-member", strings.Repeat("5", 64))
				o.extraMembership = true
				return o
			},
		},
		{
			name: "invalid lifecycle predecessor",
			setup: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69RawScenario {
				s := setupSchema69Staged(t, ctx, pool)
				s.other = stageSecondSchema69Origin(t, ctx, pool, s.admin)
				s.expected = readSchema68AuthorityOrFatal(t, ctx, pool)
				second := s.other
				// Make the other origin's current lifecycle a paused generation,
				// so its predecessor cannot satisfy the target's exact fence.
				pauseSchema69Origin(t, ctx, pool, s.admin, s.expected, second)
				s.expected = readSchema68AuthorityOrFatal(t, ctx, pool)
				s.other = readSchema69LifecycleOrFatal(t, ctx, pool, s.other.revisionID)
				return s
			},
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				other := s.other
				o := schema69ValidValidation(s, "schema69-bad-predecessor", strings.Repeat("7", 64))
				o.invalidPredecessorID = other.lifecycleID
				return o
			},
		},
		{
			name:  "misleading audit and result",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawValidationOptions {
				o := schema69ValidValidation(s, "schema69-misleading-audit", strings.Repeat("8", 64))
				o.resultState = "active"
				o.auditState = "active"
				return o
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			s := testCase.setup(t, ctx, pool)
			before := readSchema69OriginCountsOrFatal(t, ctx, pool)
			err := runSchema69RawValidation(ctx, pool, testCase.forge(s))
			requireSchema69DeferredProofRejection(t, err)
			after := readSchema69OriginCountsOrFatal(t, ctx, pool)
			if before != after {
				t.Fatalf("rejected validation changed durable counts: before=%+v after=%+v", before, after)
			}
		})
	}
}

func TestSchema69RejectsRawActivationForgingsAtDeferredBoundary(t *testing.T) {
	pool, ctx := openSchema69RawTest(t)

	cases := []struct {
		name  string
		setup func(*testing.T, context.Context, *pgxpool.Pool) schema69RawScenario
		forge func(schema69RawScenario) schema69RawActivationOptions
	}{
		{
			name:  "activation from unvalidated",
			setup: setupSchema69Staged,
			forge: func(s schema69RawScenario) schema69RawActivationOptions {
				return schema69ValidActivation(s, "schema69-activate-unvalidated", true)
			},
		},
		{
			name: "activation from validation_failed",
			setup: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69RawScenario {
				s := setupSchema69Staged(t, ctx, pool)
				runSchema69ValidValidationOrFatal(t, ctx, pool, s, "schema69-seed-failed", "")
				s.expected = readSchema68AuthorityOrFatal(t, ctx, pool)
				s.target = readSchema69LifecycleOrFatal(t, ctx, pool, s.target.revisionID)
				return s
			},
			forge: func(s schema69RawScenario) schema69RawActivationOptions {
				return schema69ValidActivation(s, "schema69-activate-failed", true)
			},
		},
		{
			name: "activation from paused",
			setup: func(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69RawScenario {
				s := setupSchema69Validated(t, ctx, pool, "schema69-seed-validated", strings.Repeat("9", 64))
				pauseSchema69Origin(t, ctx, pool, s.admin, s.expected, s.target)
				s.expected = readSchema68AuthorityOrFatal(t, ctx, pool)
				s.target = readSchema69LifecycleOrFatal(t, ctx, pool, s.target.revisionID)
				return s
			},
			forge: func(s schema69RawScenario) schema69RawActivationOptions {
				o := schema69ValidActivation(s, "schema69-activate-paused", false)
				// The v2 command shape requires staged.  The deferred lifecycle
				// proof must still reject the actual paused predecessor.
				o.previousState = "staged"
				return o
			},
		},
		{
			name:  "activation from bootstrap",
			setup: setupSchema69Bootstrap,
			forge: func(s schema69RawScenario) schema69RawActivationOptions {
				return schema69ValidActivation(s, "schema69-activate-bootstrap", true)
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			s := testCase.setup(t, ctx, pool)
			before := readSchema69OriginCountsOrFatal(t, ctx, pool)
			err := runSchema69RawActivation(ctx, pool, testCase.forge(s))
			requireSchema69DeferredProofRejection(t, err)
			after := readSchema69OriginCountsOrFatal(t, ctx, pool)
			if before != after {
				t.Fatalf("rejected activation changed durable counts: before=%+v after=%+v", before, after)
			}
		})
	}
}

func openSchema69RawTest(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	url := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	t.Cleanup(cancel)
	pool, err := Open(ctx, url, PoolSettings{MaxConnections: 3, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}

func setupSchema69Staged(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69RawScenario {
	t.Helper()
	resetSchema66Fixture(t, ctx, pool)
	if err := applyMigrationsThrough(ctx, pool, 69); err != nil {
		t.Fatalf("apply schema 69: %v", err)
	}
	admin, err := insertSchema68Actor(ctx, pool, "schema69-admin", "admin", "a")
	if err != nil {
		t.Fatal(err)
	}
	expected := readSchema68AuthorityOrFatal(t, ctx, pool)
	staged, err := runRawStage(ctx, pool, schema68RawStageOptions{
		requestID: "schema69-stage",
		canonical: "https://schema69-stage.example.test",
		policy:    "public",
		actor:     admin,
		expected:  expected,
	})
	if err != nil {
		t.Fatalf("raw stage setup: %v", err)
	}
	return schema69RawScenario{admin: admin, expected: readSchema68AuthorityOrFatal(t, ctx, pool), target: readSchema69LifecycleOrFatal(t, ctx, pool, staged.revisionID)}
}

func setupSchema69Validated(t *testing.T, ctx context.Context, pool *pgxpool.Pool, requestID, proof string) schema69RawScenario {
	t.Helper()
	return setupSchema69ValidatedFromScenario(t, ctx, pool, setupSchema69Staged(t, ctx, pool), requestID, proof)
}

func setupSchema69ValidatedFromScenario(t *testing.T, ctx context.Context, pool *pgxpool.Pool, s schema69RawScenario, requestID, proof string) schema69RawScenario {
	t.Helper()
	runSchema69ValidValidationOrFatal(t, ctx, pool, s, requestID, proof)
	s.expected = readSchema68AuthorityOrFatal(t, ctx, pool)
	s.target = readSchema69LifecycleOrFatal(t, ctx, pool, s.target.revisionID)
	return s
}

func setupSchema69Bootstrap(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69RawScenario {
	t.Helper()
	resetSchema66Fixture(t, ctx, pool)
	const origin = "https://schema69-bootstrap.example.test"
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES($1,1)`, origin); err != nil {
		t.Fatal(err)
	}
	var revisionID, generation string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES($1) RETURNING revision_id::text,generation`, origin).Scan(&revisionID, &generation); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin=$3 WHERE singleton`, revisionID, generation, origin); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(ctx, pool, 69); err != nil {
		t.Fatalf("apply schema 69 over bootstrap: %v", err)
	}
	admin, err := insertSchema68Actor(ctx, pool, "schema69-bootstrap-admin", "admin", "b")
	if err != nil {
		t.Fatal(err)
	}
	return schema69RawScenario{admin: admin, expected: readSchema68AuthorityOrFatal(t, ctx, pool), target: readSchema69LifecycleOrFatal(t, ctx, pool, revisionID)}
}

func schema69ValidValidation(s schema69RawScenario, requestID, proof string) schema69RawValidationOptions {
	return schema69RawValidationOptions{
		actor:              s.admin,
		expected:           s.expected,
		requestID:          requestID,
		commandTargetID:    s.target.revisionID,
		bodyTargetID:       s.target.revisionID,
		previousGeneration: s.target.lifecycleGen,
		previousState:      s.target.state,
		outcome:            "succeeded",
		commandProof:       proof,
		factState:          "succeeded",
	}
}

func schema69ValidActivation(s schema69RawScenario, requestID string, insertFact bool) schema69RawActivationOptions {
	o := schema69RawActivationOptions{
		actor:                s.admin,
		expected:             s.expected,
		requestID:            requestID,
		commandTargetID:      s.target.revisionID,
		bodyTargetID:         s.target.revisionID,
		previousGeneration:   s.target.lifecycleGen,
		previousState:        "staged",
		expectedValidationID: 0,
		insertValidationFact: insertFact,
	}
	if s.target.validationID != nil {
		o.expectedValidationID = *s.target.validationID
	}
	return o
}

func runSchema69ValidValidationOrFatal(t *testing.T, ctx context.Context, pool *pgxpool.Pool, s schema69RawScenario, requestID, proof string) {
	t.Helper()
	if err := runSchema69RawValidation(ctx, pool, schema69ValidValidation(s, requestID, proof)); err != nil {
		t.Fatalf("seed raw validation: %v", err)
	}
}

func stageSecondSchema69Origin(t *testing.T, ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor) schema69RawLifecycle {
	t.Helper()
	expected := readSchema68AuthorityOrFatal(t, ctx, pool)
	staged, err := runRawStage(ctx, pool, schema68RawStageOptions{
		requestID: "schema69-stage-second",
		canonical: "https://schema69-second.example.test",
		policy:    "private_lan",
		actor:     admin,
		expected:  expected,
	})
	if err != nil {
		t.Fatalf("raw second stage setup: %v", err)
	}
	return readSchema69LifecycleOrFatal(t, ctx, pool, staged.revisionID)
}

func pauseSchema69Origin(t *testing.T, ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor, expected schema68AdversarialAuthority, target schema69RawLifecycle) {
	t.Helper()
	// This is a schema-69 historical fixture. Build a valid pause command with
	// raw SQL so the adversarial assertions do not silently depend on the
	// current repository schema or its implementation.
	requestID := "schema69-pause-" + target.revisionID[:8]
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		t.Fatalf("pause setup begin schema-69 transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var commandID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_commands(
			command,actor_user_id,actor_session_id,request_id,input_digest,
			expected_authority_generation,expected_authority_generation_id,expected_authority_digest,
			target_origin_revision_id,stage_canonical_origin,stage_network_policy,
			previous_lifecycle_generation,previous_lifecycle_state)
		VALUES(
			'pause',$1::uuid,$2::uuid,$3::text,
			carlina.nextcloud_origin_command_digest_v1(
				'pause',$4::bigint,$5::uuid,$6::character(64),NULL::text,NULL::text,
				$7::uuid,$8::bigint,$9::text),
			$4::bigint,$5::uuid,$6::character(64),$7::uuid,NULL,NULL,$8::bigint,$9::text)
		RETURNING command_id::text`, admin.userID, admin.sessionID, requestID,
		expected.generation, expected.id, expected.digest, target.revisionID, target.lifecycleGen, target.state).Scan(&commandID); err != nil {
		t.Fatalf("pause setup insert schema-69 command: %v", err)
	}

	var lifecycleID string
	var lifecycleGeneration int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(
			origin_revision_id,origin_id,state,validation_state,validation_fact_id,
			validation_fact_state,predecessor_lifecycle_revision_id,provenance,command_id)
		SELECT predecessor.origin_revision_id,predecessor.origin_id,'paused',
		       predecessor.validation_state,predecessor.validation_fact_id,predecessor.validation_fact_state,
		       predecessor.lifecycle_revision_id,'administrator',$1::uuid
		FROM carlina.nextcloud_origin_lifecycle_revisions AS predecessor
		JOIN carlina.nextcloud_origin_lifecycle_heads AS head
		  ON head.origin_id=predecessor.origin_id
		 AND head.lifecycle_revision_id=predecessor.lifecycle_revision_id
		 AND head.lifecycle_generation=predecessor.lifecycle_generation
		 AND head.state=predecessor.state
		WHERE predecessor.lifecycle_revision_id=$2::uuid
		  AND predecessor.lifecycle_generation=$3::bigint
		  AND predecessor.state=$4::text
		RETURNING lifecycle_revision_id::text,lifecycle_generation`, commandID, target.lifecycleID, target.lifecycleGen, target.state).Scan(&lifecycleID, &lifecycleGeneration); err != nil {
		t.Fatalf("pause setup insert schema-69 lifecycle successor: %v", err)
	}
	updated, err := tx.Exec(ctx, `
		UPDATE carlina.nextcloud_origin_lifecycle_heads
		SET lifecycle_revision_id=$1::uuid,lifecycle_generation=$2::bigint,state='paused',command_id=$3::uuid
		WHERE origin_id=$4::uuid AND lifecycle_revision_id=$5::uuid
		  AND lifecycle_generation=$6::bigint AND state=$7::text`,
		lifecycleID, lifecycleGeneration, commandID, target.originID, target.lifecycleID, target.lifecycleGen, target.state)
	if err != nil {
		t.Fatalf("pause setup update schema-69 lifecycle head: %v", err)
	}
	if updated.RowsAffected() != 1 {
		t.Fatalf("pause setup updated %d schema-69 lifecycle heads, want exactly one", updated.RowsAffected())
	}
	if err := schema69PublishAuthority(ctx, tx, commandID, expected, false, false, false, lifecycleID, lifecycleGeneration, "paused"); err != nil {
		t.Fatalf("pause setup publish schema-69 authority: %v", err)
	}
	if err := insertSchema69Audit(ctx, tx, commandID, admin, requestID, target.revisionID,
		"nextcloud_origin.pause", requestID, target.revisionID, "paused", lifecycleGeneration); err != nil {
		t.Fatalf("pause setup insert schema-69 audit: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("pause setup commit schema-69 command: %v", err)
	}
}

func readSchema68AuthorityOrFatal(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema68AdversarialAuthority {
	t.Helper()
	value, err := readSchema68Authority(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func readSchema69LifecycleOrFatal(t *testing.T, ctx context.Context, pool *pgxpool.Pool, revisionID string) schema69RawLifecycle {
	t.Helper()
	value, err := readSchema69Lifecycle(ctx, pool, revisionID)
	if err != nil {
		t.Fatalf("read lifecycle %s: %v", revisionID, err)
	}
	return value
}

func readSchema69Lifecycle(ctx context.Context, pool *pgxpool.Pool, revisionID string) (schema69RawLifecycle, error) {
	var value schema69RawLifecycle
	var validationID *int64
	err := pool.QueryRow(ctx, `
		SELECT revision.origin_revision_id::text, revision.origin_id::text,
		       head.lifecycle_revision_id::text, head.lifecycle_generation, head.state,
		       lifecycle.validation_state, lifecycle.validation_fact_id
		FROM carlina.nextcloud_origin_revisions AS revision
		JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=revision.origin_id
		JOIN carlina.nextcloud_origin_lifecycle_heads AS head ON head.canonical_origin=definition.canonical_origin
		JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
		  ON lifecycle.lifecycle_revision_id=head.lifecycle_revision_id
		 AND lifecycle.lifecycle_generation=head.lifecycle_generation
		 AND lifecycle.origin_id=head.origin_id
		 AND lifecycle.state=head.state
		WHERE revision.origin_revision_id=$1::uuid`, revisionID).Scan(
		&value.revisionID, &value.originID, &value.lifecycleID, &value.lifecycleGen,
		&value.state, &value.validationState, &validationID)
	value.validationID = validationID
	return value, err
}

// The helper intentionally re-reads by canonical order; all schema-69
// scenarios use a fresh staged first origin and an optional second origin.
func runSchema69RawValidation(ctx context.Context, pool *pgxpool.Pool, options schema69RawValidationOptions) (retErr error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	commandTarget := options.commandTargetID
	if commandTarget == "" {
		commandTarget = options.bodyTargetID
	}
	bodyTarget := options.bodyTargetID
	if bodyTarget == "" {
		bodyTarget = commandTarget
	}
	body, err := readSchema69LifecycleTx(ctx, tx, bodyTarget)
	if err != nil {
		return err
	}
	previousGeneration := options.previousGeneration
	if previousGeneration == 0 {
		previousGeneration = body.lifecycleGen
	}
	previousState := options.previousState
	if previousState == "" {
		previousState = body.state
	}
	outcome := options.outcome
	if outcome == "" {
		outcome = "succeeded"
	}
	commandProof := options.commandProof
	if outcome == "succeeded" && commandProof == "" {
		commandProof = strings.Repeat("a", 64)
	}
	inputDigest := options.inputDigest
	if inputDigest == "" {
		if err := tx.QueryRow(ctx, `SELECT carlina.nextcloud_origin_command_digest_v2($1::text,$2::bigint,$3::uuid,$4::character(64),$5::uuid,$6::bigint,$7::text,$8::text,$9::character(64))`, "validate", options.expected.generation, options.expected.id, options.expected.digest, commandTarget, previousGeneration, previousState, outcome, nullString(commandProof)).Scan(&inputDigest); err != nil {
			return fmt.Errorf("validation digest: %w", err)
		}
	}
	var commandID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_commands(
			command,actor_user_id,actor_session_id,request_id,input_digest,input_version,
			expected_authority_generation,expected_authority_generation_id,expected_authority_digest,
			target_origin_revision_id,previous_lifecycle_generation,previous_lifecycle_state,
			validation_outcome,validation_proof_digest)
		VALUES('validate',$1::uuid,$2::uuid,$3::text,$4::character(64),2,$5::bigint,$6::uuid,$7::character(64),$8::uuid,$9::bigint,$10::text,$11::text,NULLIF($12::text,''))
		RETURNING command_id::text`, options.actor.userID, options.actor.sessionID, options.requestID, inputDigest,
		options.expected.generation, options.expected.id, options.expected.digest, commandTarget,
		previousGeneration, previousState, outcome, commandProof).Scan(&commandID); err != nil {
		return fmt.Errorf("validation command: %w", err)
	}
	factState := options.factState
	if factState == "" {
		factState = outcome
	}
	factProof := options.factProof
	if !options.factProofSet {
		if factState == "succeeded" {
			factProof = commandProof
		} else {
			factProof = ""
		}
	}
	factTarget := bodyTarget
	var validationID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_validation_facts(origin_revision_id,validation_kind,validation_state,proof_digest,command_id)
		VALUES($1::uuid,'login_flow_ocs_dav',$2::text,NULLIF($3::text,''),$4::uuid)
		RETURNING validation_id`, factTarget, factState, factProof, commandID).Scan(&validationID); err != nil {
		return fmt.Errorf("validation fact: %w", err)
	}
	if options.extraValidationFact {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.nextcloud_origin_validation_facts(origin_revision_id,validation_kind,validation_state,proof_digest,command_id)
			VALUES($1::uuid,'login_flow_ocs_dav',$2::text,NULLIF($3::text,''),$4::uuid)`, factTarget, factState, factProof, commandID); err != nil {
			return err
		}
	}
	lifecycleValidation := "validated"
	if factState == "failed" {
		lifecycleValidation = "validation_failed"
	}
	predecessorID := options.invalidPredecessorID
	if predecessorID == "" {
		predecessorID = body.lifecycleID
	}
	var lifecycleID string
	var lifecycleGen int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(
			origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,
			predecessor_lifecycle_revision_id,provenance,command_id)
		SELECT origin_revision_id,origin_id,'staged',$2::text,$3::bigint,$4::text,$5::uuid,'administrator',$6::uuid
		FROM carlina.nextcloud_origin_lifecycle_revisions
		WHERE lifecycle_revision_id=$1::uuid
		RETURNING lifecycle_revision_id::text,lifecycle_generation`, body.lifecycleID, lifecycleValidation, validationID, factState, predecessorID, commandID).Scan(&lifecycleID, &lifecycleGen); err != nil {
		return fmt.Errorf("validation lifecycle: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_origin_lifecycle_heads SET lifecycle_revision_id=$1::uuid,lifecycle_generation=$2,state='staged',command_id=$3::uuid WHERE origin_id=$4::uuid`, lifecycleID, lifecycleGen, commandID, body.originID); err != nil {
		return fmt.Errorf("validation lifecycle head: %w", err)
	}
	resultState := options.resultState
	if resultState == "" {
		resultState = "staged"
	}
	resultGeneration := options.resultGeneration
	if resultGeneration == 0 {
		resultGeneration = lifecycleGen
	}
	resultLifecycleID := options.resultLifecycleID
	if resultLifecycleID == "" {
		resultLifecycleID = lifecycleID
	}
	if err := schema69PublishAuthority(ctx, tx, commandID, options.expected, options.extraAuthority, options.extraMembership, options.misleadingAuthority, resultLifecycleID, resultGeneration, resultState); err != nil {
		return fmt.Errorf("validation authority: %w", err)
	}
	if err := insertSchema69Audit(ctx, tx, commandID, options.actor, options.requestID, commandTarget, options.auditEvent, options.auditRequestID, options.auditSubjectID, options.auditState, options.auditGeneration); err != nil {
		return fmt.Errorf("validation audit: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("validation commit: %w", err)
	}
	return nil
}

func runSchema69RawActivation(ctx context.Context, pool *pgxpool.Pool, options schema69RawActivationOptions) (retErr error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	commandTarget := options.commandTargetID
	if commandTarget == "" {
		commandTarget = options.bodyTargetID
	}
	bodyTarget := options.bodyTargetID
	if bodyTarget == "" {
		bodyTarget = commandTarget
	}
	body, err := readSchema69LifecycleTx(ctx, tx, bodyTarget)
	if err != nil {
		return err
	}
	previousGeneration := options.previousGeneration
	if previousGeneration == 0 {
		previousGeneration = body.lifecycleGen
	}
	previousState := options.previousState
	if previousState == "" {
		previousState = "staged"
	}
	validationID := options.expectedValidationID
	if validationID == 0 && !options.insertValidationFact && body.validationID != nil {
		validationID = *body.validationID
	}
	if options.insertValidationFact {
		// Reserve the identity explicitly so the raw command can carry the
		// server-derived proof column before its command-linked fact exists.
		if err := tx.QueryRow(ctx, `SELECT nextval(pg_get_serial_sequence('carlina.nextcloud_origin_validation_facts','validation_id'))`).Scan(&validationID); err != nil {
			return err
		}
	}
	inputDigest := ""
	if err := tx.QueryRow(ctx, `SELECT carlina.nextcloud_origin_command_digest_v2('activate'::text,$1::bigint,$2::uuid,$3::character(64),$4::uuid,$5::bigint,$6::text,''::text,''::character(64))`, options.expected.generation, options.expected.id, options.expected.digest, commandTarget, previousGeneration, previousState).Scan(&inputDigest); err != nil {
		return err
	}
	var commandID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_commands(
			command,actor_user_id,actor_session_id,request_id,input_digest,input_version,
			expected_authority_generation,expected_authority_generation_id,expected_authority_digest,
			target_origin_revision_id,previous_lifecycle_generation,previous_lifecycle_state,expected_validation_id)
		VALUES('activate',$1::uuid,$2::uuid,$3,$4,2,$5,$6::uuid,$7,$8::uuid,$9,$10,$11)
		RETURNING command_id::text`, options.actor.userID, options.actor.sessionID, options.requestID, inputDigest,
		options.expected.generation, options.expected.id, options.expected.digest, commandTarget,
		previousGeneration, previousState, validationID).Scan(&commandID); err != nil {
		return err
	}
	if options.insertValidationFact {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.nextcloud_origin_validation_facts(validation_id,origin_revision_id,validation_kind,validation_state,proof_digest,command_id)
			OVERRIDING SYSTEM VALUE
			VALUES($1,$2::uuid,'login_flow_ocs_dav','succeeded',repeat('9',64),$3::uuid)
			RETURNING validation_id`, validationID, bodyTarget, commandID).Scan(&validationID); err != nil {
			return err
		}
	}
	if validationID == 0 {
		return errors.New("activation setup has no validation fact")
	}
	var lifecycleID string
	var lifecycleGen int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(
			origin_revision_id,origin_id,state,validation_state,validation_fact_id,validation_fact_state,
			predecessor_lifecycle_revision_id,provenance,command_id)
		SELECT origin_revision_id,origin_id,'active','validated',$2,'succeeded',lifecycle_revision_id,'administrator',$3::uuid
		FROM carlina.nextcloud_origin_lifecycle_revisions WHERE lifecycle_revision_id=$1::uuid
		RETURNING lifecycle_revision_id::text,lifecycle_generation`, body.lifecycleID, validationID, commandID).Scan(&lifecycleID, &lifecycleGen); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_origin_lifecycle_heads SET lifecycle_revision_id=$1::uuid,lifecycle_generation=$2,state='active',command_id=$3::uuid WHERE origin_id=$4::uuid`, lifecycleID, lifecycleGen, commandID, body.originID); err != nil {
		return err
	}
	resultState := options.resultState
	if resultState == "" {
		resultState = "active"
	}
	resultGeneration := options.resultGeneration
	if resultGeneration == 0 {
		resultGeneration = lifecycleGen
	}
	resultLifecycleID := options.resultLifecycleID
	if resultLifecycleID == "" {
		resultLifecycleID = lifecycleID
	}
	if err := schema69PublishAuthority(ctx, tx, commandID, options.expected, options.extraAuthority, options.extraMembership, false, resultLifecycleID, resultGeneration, resultState); err != nil {
		return err
	}
	if err := insertSchema69Audit(ctx, tx, commandID, options.actor, options.requestID, commandTarget, options.auditEvent, options.auditRequestID, options.auditSubjectID, options.auditState, options.auditGeneration); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func readSchema69LifecycleTx(ctx context.Context, tx pgx.Tx, revisionID string) (schema69RawLifecycle, error) {
	var value schema69RawLifecycle
	err := tx.QueryRow(ctx, `
		SELECT revision.origin_revision_id::text,revision.origin_id::text,
		       head.lifecycle_revision_id::text,head.lifecycle_generation,head.state,
		       lifecycle.validation_state,lifecycle.validation_fact_id
		FROM carlina.nextcloud_origin_revisions AS revision
		JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=revision.origin_id
		JOIN carlina.nextcloud_origin_lifecycle_heads AS head ON head.canonical_origin=definition.canonical_origin
		JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
		  ON lifecycle.lifecycle_revision_id=head.lifecycle_revision_id
		 AND lifecycle.lifecycle_generation=head.lifecycle_generation
		 AND lifecycle.origin_id=head.origin_id
		 AND lifecycle.state=head.state
		WHERE revision.origin_revision_id=$1::uuid`, revisionID).Scan(
		&value.revisionID, &value.originID, &value.lifecycleID, &value.lifecycleGen,
		&value.state, &value.validationState, &value.validationID)
	return value, err
}

func schema69PublishAuthority(ctx context.Context, tx pgx.Tx, commandID string, expected schema68AdversarialAuthority, extraAuthority, extraMembership, misleadingAuthority bool, resultLifecycleID string, resultGeneration int64, resultState string) error {
	var digest string
	if err := tx.QueryRow(ctx, `
		SELECT carlina.nextcloud_origin_authority_digest_v1(COALESCE(string_agg(
			head.canonical_origin || E'\n' || head.lifecycle_revision_id::text || E'\n' || head.state,
			E'\n' ORDER BY head.canonical_origin),''))
		FROM carlina.nextcloud_origin_lifecycle_heads AS head`).Scan(&digest); err != nil {
		return err
	}
	var generation int64
	var generationID string
	if err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance,command_id) VALUES($1,$2,'administrator',$3::uuid) RETURNING authority_generation,authority_generation_id::text`, expected.generation, digest, commandID).Scan(&generation, &generationID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state,command_id)
		SELECT $1,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state,$2::uuid
		FROM carlina.nextcloud_origin_lifecycle_heads`, generation, commandID); err != nil {
		return err
	}
	if extraMembership {
		var extraRevisionID, extraOriginID string
		if _, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, "https://schema69-extra-member.example.test"); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT revision.origin_revision_id::text,revision.origin_id::text FROM carlina.nextcloud_origin_revisions AS revision JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=revision.origin_id WHERE definition.canonical_origin='https://schema69-extra-member.example.test' ORDER BY revision.revision_generation DESC LIMIT 1`).Scan(&extraRevisionID, &extraOriginID); err != nil {
			return err
		}
		var extraLifecycleID string
		var extraLifecycleGeneration int64
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,provenance) VALUES($1::uuid,$2::uuid,'staged','unvalidated','administrator') RETURNING lifecycle_revision_id::text,lifecycle_generation`, extraRevisionID, extraOriginID).Scan(&extraLifecycleID, &extraLifecycleGeneration); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state,command_id) VALUES($1,$2::uuid,'https://schema69-extra-member.example.test',$3::uuid,$4,'staged',$5::uuid)`, generation, extraOriginID, extraLifecycleID, extraLifecycleGeneration, commandID); err != nil {
			return err
		}
	}
	resultGenerationID, resultDigest := generationID, digest
	resultAuthorityGeneration := generation
	if misleadingAuthority || extraAuthority {
		var alternateID string
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance,command_id) VALUES($1,repeat('e',64),'administrator',$2::uuid) RETURNING authority_generation,authority_generation_id::text`, expected.generation, commandID).Scan(&resultAuthorityGeneration, &alternateID); err != nil {
			return err
		}
		if misleadingAuthority {
			resultGenerationID, resultDigest = alternateID, strings.Repeat("e", 64)
		} else {
			resultAuthorityGeneration = generation
		}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_command_results(command_id,authority_generation,authority_generation_id,authority_digest,target_lifecycle_revision_id,target_lifecycle_generation,target_state)
		VALUES($1::uuid,$2::bigint,$3::uuid,$4::character(64),$5::uuid,$6::bigint,$7::text)`, commandID, resultAuthorityGeneration, resultGenerationID, resultDigest, resultLifecycleID, resultGeneration, resultState); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_origin_authority_head SET authority_generation=$1,authority_generation_id=$2::uuid,authority_digest=$3,command_id=$4::uuid WHERE singleton`, generation, generationID, digest, commandID); err != nil {
		return err
	}
	return nil
}

func insertSchema69Audit(ctx context.Context, tx pgx.Tx, commandID string, actor schema68AdversarialActor, requestID, targetID, event, auditRequestID, auditSubjectID, state string, generation int64) error {
	if event == "" {
		event = "nextcloud_origin.validate"
	}
	if auditRequestID == "" {
		auditRequestID = requestID
	}
	if auditSubjectID == "" {
		auditSubjectID = targetID
	}
	if state == "" {
		state = "staged"
	}
	if generation == 0 {
		var err error
		if err = tx.QueryRow(ctx, `SELECT target_lifecycle_generation FROM carlina.nextcloud_origin_command_results WHERE command_id=$1::uuid`, commandID).Scan(&generation); err != nil {
			return err
		}
	}
	var authorityGeneration int64
	if err := tx.QueryRow(ctx, `SELECT authority_generation FROM carlina.nextcloud_origin_command_results WHERE command_id=$1::uuid`, commandID).Scan(&authorityGeneration); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
		VALUES($1::uuid,$2::uuid,$3::text,'nextcloud_origin',$4::text,'success',$5::text,jsonb_build_object('authority_generation',$6::bigint,'lifecycle_generation',$7::bigint,'state',$8::text))`, actor.userID, actor.sessionID, event, auditSubjectID, auditRequestID, authorityGeneration, generation, state)
	return err
}

func nullString(value string) any {
	if value == "" {
		return nil
	}
	return value
}

type schema69OriginCountSnapshot struct {
	commands, results, validationFacts, definitions, revisions, pins                             int64
	lifecycleRevisions, lifecycleHeads, authorityGenerations, memberships, authorityHeads, audit int64
}

func readSchema69OriginCountsOrFatal(t *testing.T, ctx context.Context, pool *pgxpool.Pool) schema69OriginCountSnapshot {
	t.Helper()
	var counts schema69OriginCountSnapshot
	err := pool.QueryRow(ctx, `
		SELECT
		 (SELECT count(*) FROM carlina.nextcloud_origin_commands),
		 (SELECT count(*) FROM carlina.nextcloud_origin_command_results),
		 (SELECT count(*) FROM carlina.nextcloud_origin_validation_facts),
		 (SELECT count(*) FROM carlina.nextcloud_origin_definitions),
		 (SELECT count(*) FROM carlina.nextcloud_origin_revisions),
		 (SELECT count(*) FROM carlina.nextcloud_origin_pin_witnesses),
		 (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions),
		 (SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads),
		 (SELECT count(*) FROM carlina.nextcloud_origin_authority_generations),
		 (SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships),
		 (SELECT count(*) FROM carlina.nextcloud_origin_authority_head),
		 (SELECT count(*) FROM carlina.audit_events WHERE event_type LIKE 'nextcloud_origin.%')`).Scan(
		&counts.commands, &counts.results, &counts.validationFacts, &counts.definitions,
		&counts.revisions, &counts.pins, &counts.lifecycleRevisions, &counts.lifecycleHeads,
		&counts.authorityGenerations, &counts.memberships, &counts.authorityHeads, &counts.audit)
	if err != nil {
		t.Fatal(err)
	}
	return counts
}

func requireSchema69DeferredProofRejection(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("forged schema-69 command committed")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("forged schema-69 command failed outside deferred integrity proof: %v", err)
	}
}
