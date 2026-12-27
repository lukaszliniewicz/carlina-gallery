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

type schema68AdversarialActor struct {
	userID    string
	sessionID string
}

type schema68AdversarialAuthority struct {
	generation int64
	id         string
	digest     string
}

type schema68RawStageOptions struct {
	requestID             string
	canonical             string
	policy                string
	actor                 schema68AdversarialActor
	expected              schema68AdversarialAuthority
	predecessorRevisionID string
	extraAuthority        bool
	misleadingTarget      bool
	insertValidationFact  bool
}

type schema68RawStageResult struct {
	commandID    string
	revisionID   string
	lifecycleID  string
	lifecycleGen int64
	authority    schema68AdversarialAuthority
}

// TestSchema68DeferredCommandProofRejectsCoherentForgings exercises the
// database boundary independently of the Go repository.  Each case starts
// from a fresh schema-68 authority, constructs all otherwise-valid stage
// facts by hand, and lets the deferred proof reject one forged property.
func TestSchema68DeferredCommandProofRejectsCoherentForgings(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 3, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	cases := []struct {
		name string
		run  func(context.Context, *pgxpool.Pool, schema68AdversarialActor, schema68AdversarialAuthority) error
	}{
		{
			name: "non-admin actor",
			run: func(ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor, expected schema68AdversarialAuthority) error {
				user, err := insertSchema68Actor(ctx, pool, "forged-user", "user", "b")
				if err != nil {
					return err
				}
				return runExpectedRawStage(ctx, pool, schema68RawStageOptions{
					requestID: "forged-non-admin",
					canonical: "https://forged-non-admin.example.test",
					policy:    "public",
					actor:     user,
					expected:  expected,
				})
			},
		},
		{
			name: "session and user mismatch",
			run: func(ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor, expected schema68AdversarialAuthority) error {
				other, err := insertSchema68Actor(ctx, pool, "mismatched-user", "user", "c")
				if err != nil {
					return err
				}
				return runExpectedRawStage(ctx, pool, schema68RawStageOptions{
					requestID: "forged-session-user",
					canonical: "https://forged-session-user.example.test",
					policy:    "public",
					actor: schema68AdversarialActor{
						userID:    admin.userID,
						sessionID: other.sessionID,
					},
					expected: expected,
				})
			},
		},
		{
			name: "stale expected authority digest",
			run: func(ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor, expected schema68AdversarialAuthority) error {
				stale := expected
				stale.digest = strings.Repeat("0", 64)
				return runExpectedRawStage(ctx, pool, schema68RawStageOptions{
					requestID: "forged-stale-authority",
					canonical: "https://forged-stale-authority.example.test",
					policy:    "public",
					actor:     admin,
					expected:  stale,
				})
			},
		},
		{
			name: "extra command-linked authority generation",
			run: func(ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor, expected schema68AdversarialAuthority) error {
				return runExpectedRawStage(ctx, pool, schema68RawStageOptions{
					requestID:      "forged-extra-generation",
					canonical:      "https://forged-extra-generation.example.test",
					policy:         "public",
					actor:          admin,
					expected:       expected,
					extraAuthority: true,
				})
			},
		},
		{
			name: "misleading target result",
			run: func(ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor, expected schema68AdversarialAuthority) error {
				return runExpectedRawStage(ctx, pool, schema68RawStageOptions{
					requestID:        "forged-target-result",
					canonical:        "https://forged-target-result.example.test",
					policy:           "public",
					actor:            admin,
					expected:         expected,
					misleadingTarget: true,
				})
			},
		},
		{
			name: "validation fact during command",
			run: func(ctx context.Context, pool *pgxpool.Pool, admin schema68AdversarialActor, expected schema68AdversarialAuthority) error {
				return runExpectedRawStage(ctx, pool, schema68RawStageOptions{
					requestID:            "forged-validation-fact",
					canonical:            "https://forged-validation-fact.example.test",
					policy:               "public",
					actor:                admin,
					expected:             expected,
					insertValidationFact: true,
				})
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			resetSchema66Fixture(t, ctx, pool)
			if err := applyMigrationsThrough(ctx, pool, 68); err != nil {
				t.Fatalf("apply schema 68: %v", err)
			}
			admin, err := insertSchema68Actor(ctx, pool, "schema68-admin", "admin", "a")
			if err != nil {
				t.Fatal(err)
			}
			expected, err := readSchema68Authority(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			before, err := schema68OriginCounts(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			requireSchema68DeferredProofRejection(t, testCase.run(ctx, pool, admin, expected))
			after, err := schema68OriginCounts(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			if before != after {
				t.Fatalf("failed forged command changed authority counts: before=%v after=%v", before, after)
			}
		})
	}
}

// TestSchema68RejectsStageLineageAndCanonicalPolicyForgeries covers the two
// stage-specific identity constraints after a valid command has established a
// prior current origin.
func TestSchema68RejectsStageLineageAndCanonicalPolicyForgeries(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 3, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	for _, testCase := range []struct {
		name string
		make func(schema68RawStageResult, schema68AdversarialAuthority) schema68RawStageOptions
	}{
		{
			name: "non-null predecessor lineage",
			make: func(prior schema68RawStageResult, expected schema68AdversarialAuthority) schema68RawStageOptions {
				return schema68RawStageOptions{
					requestID:             "forged-stage-lineage",
					canonical:             "https://forged-stage-lineage.example.test",
					policy:                "public",
					predecessorRevisionID: prior.revisionID,
					expected:              expected,
				}
			},
		},
		{
			name: "same canonical different policy",
			make: func(prior schema68RawStageResult, expected schema68AdversarialAuthority) schema68RawStageOptions {
				return schema68RawStageOptions{
					requestID: "forged-same-canonical-policy",
					canonical: "https://forged-existing.example.test",
					policy:    "private_lan",
					expected:  expected,
				}
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			resetSchema66Fixture(t, ctx, pool)
			if err := applyMigrationsThrough(ctx, pool, 68); err != nil {
				t.Fatalf("apply schema 68: %v", err)
			}
			admin, err := insertSchema68Actor(ctx, pool, "lineage-admin", "admin", "a")
			if err != nil {
				t.Fatal(err)
			}
			expected, err := readSchema68Authority(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			var prior schema68RawStageResult
			if testCase.name == "non-null predecessor lineage" {
				prior, err = runRawStage(ctx, pool, schema68RawStageOptions{
					requestID: "setup-prior-origin",
					canonical: "https://forged-prior.example.test",
					policy:    "public",
					actor:     admin,
					expected:  expected,
				})
				if err != nil {
					t.Fatalf("setup valid stage: %v", err)
				}
				expected, err = readSchema68Authority(ctx, pool)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				fixtureTx, beginErr := pool.Begin(ctx)
				if beginErr != nil {
					t.Fatal(beginErr)
				}
				if _, fixtureErr := testsupport.EnsureNextcloudOriginPin(ctx, fixtureTx, "https://forged-existing.example.test"); fixtureErr != nil {
					_ = fixtureTx.Rollback(ctx)
					t.Fatalf("seed historical pin-only definition: %v", fixtureErr)
				}
				if commitErr := fixtureTx.Commit(ctx); commitErr != nil {
					t.Fatalf("commit historical pin-only definition: %v", commitErr)
				}
			}
			before, err := schema68OriginCounts(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			options := testCase.make(prior, expected)
			options.actor = admin
			requireSchema68DeferredProofRejection(t, runExpectedRawStage(ctx, pool, options))
			after, err := schema68OriginCounts(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			if before != after {
				t.Fatalf("failed forged stage changed authority counts: before=%v after=%v", before, after)
			}
		})
	}
}

func runExpectedRawStage(ctx context.Context, pool *pgxpool.Pool, options schema68RawStageOptions) error {
	_, err := runRawStage(ctx, pool, options)
	return err
}

func requireSchema68DeferredProofRejection(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("forged command committed")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("forged command failed outside the deferred proof: %v", err)
	}
}

func runRawStage(ctx context.Context, pool *pgxpool.Pool, options schema68RawStageOptions) (schema68RawStageResult, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return schema68RawStageResult{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var result schema68RawStageResult
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&result.revisionID); err != nil {
		return result, err
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_commands(
			command,actor_user_id,actor_session_id,request_id,input_digest,
			expected_authority_generation,expected_authority_generation_id,
			expected_authority_digest,target_origin_revision_id,
			stage_canonical_origin,stage_network_policy)
		SELECT 'stage',$1::uuid,$2::uuid,$3,
			carlina.nextcloud_origin_command_digest_v1(
				'stage',$4,$5::uuid,$6,$7,$8,$9::uuid,NULL,NULL),
			$4,$5::uuid,$6,$9::uuid,$7,$8
		RETURNING command_id::text`,
		options.actor.userID, options.actor.sessionID, options.requestID,
		options.expected.generation, options.expected.id, options.expected.digest,
		options.canonical, options.policy, result.revisionID).Scan(&result.commandID); err != nil {
		return result, err
	}
	var originID string
	definitionDigest := ""
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest,command_id)
		VALUES($1,$2,carlina.nextcloud_origin_definition_digest_v1($1,$2),$3::uuid)
		RETURNING origin_id::text,definition_digest`, options.canonical, options.policy, result.commandID).Scan(&originID, &definitionDigest); err != nil {
		return result, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_revisions(origin_revision_id,origin_id,definition_digest,predecessor_origin_revision_id,provenance,command_id)
		VALUES($1::uuid,$2::uuid,$3,$4::uuid,'administrator',$5::uuid)`, result.revisionID, originID, definitionDigest, nullUUID(options.predecessorRevisionID), result.commandID); err != nil {
		return result, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_pin_witnesses(origin_revision_id,origin_id,definition_digest,canonical_origin,command_id)
		VALUES($1::uuid,$2::uuid,$3,$4,$5::uuid)`, result.revisionID, originID, definitionDigest, options.canonical, result.commandID); err != nil {
		return result, err
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions(origin_revision_id,origin_id,state,validation_state,provenance,command_id)
		VALUES($1::uuid,$2::uuid,'staged','unvalidated','administrator',$3::uuid)
		RETURNING lifecycle_revision_id::text,lifecycle_generation`, result.revisionID, originID, result.commandID).Scan(&result.lifecycleID, &result.lifecycleGen); err != nil {
		return result, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_heads(canonical_origin,origin_id,lifecycle_revision_id,lifecycle_generation,state,command_id)
		VALUES($1,$2::uuid,$3::uuid,$4,'staged',$5::uuid)`, options.canonical, originID, result.lifecycleID, result.lifecycleGen, result.commandID); err != nil {
		return result, err
	}

	var authorityDigest string
	if err := tx.QueryRow(ctx, `
		SELECT carlina.nextcloud_origin_authority_digest_v1(COALESCE(string_agg(line.canonical_origin || E'\n' || line.lifecycle_revision_id::text || E'\n' || line.state, E'\n' ORDER BY line.canonical_origin),''))
		FROM (
			SELECT canonical_origin,lifecycle_revision_id,state
			FROM carlina.nextcloud_origin_authority_memberships
			WHERE authority_generation=$1
			UNION ALL
			SELECT $2::text,$3::uuid,'staged'
		) AS line`, options.expected.generation, options.canonical, result.lifecycleID).Scan(&authorityDigest); err != nil {
		return result, err
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance,command_id)
		VALUES($1,$2,'administrator',$3::uuid)
		RETURNING authority_generation,authority_generation_id::text`, options.expected.generation, authorityDigest, result.commandID).Scan(&result.authority.generation, &result.authority.id); err != nil {
		return result, err
	}
	result.authority.digest = authorityDigest
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_authority_memberships(authority_generation,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state,command_id)
		SELECT $1::bigint,origin_id,canonical_origin,lifecycle_revision_id,lifecycle_generation,state,$2::uuid
		FROM carlina.nextcloud_origin_authority_memberships
		WHERE authority_generation=$3::bigint
		UNION ALL
		SELECT $1::bigint,$4::uuid,$5::text,$6::uuid,$7::bigint,'staged',$2::uuid`, result.authority.generation, result.commandID, options.expected.generation, originID, options.canonical, result.lifecycleID, result.lifecycleGen); err != nil {
		return result, err
	}
	if options.extraAuthority {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.nextcloud_origin_authority_generations(predecessor_authority_generation,authority_digest,provenance,command_id)
			VALUES($1,repeat('f',64),'administrator',$2::uuid)`, options.expected.generation, result.commandID); err != nil {
			return result, err
		}
	}
	targetGeneration := result.lifecycleGen
	targetState := "staged"
	if options.misleadingTarget {
		targetGeneration++
		targetState = "active"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_command_results(
			command_id,authority_generation,authority_generation_id,authority_digest,
			target_lifecycle_revision_id,target_lifecycle_generation,target_state)
		VALUES($1::uuid,$2,$3::uuid,$4,$5::uuid,$6,$7)`, result.commandID, result.authority.generation, result.authority.id, result.authority.digest, result.lifecycleID, targetGeneration, targetState); err != nil {
		return result, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,event_type,subject_type,subject_id,outcome,request_id,details)
		VALUES($1::uuid,$2::uuid,'nextcloud_origin.stage','nextcloud_origin',$3,'success',$4,
			jsonb_build_object('authority_generation',$5::bigint,'lifecycle_generation',$6::bigint,'state',$7::text))`, options.actor.userID, options.actor.sessionID, result.revisionID, options.requestID, result.authority.generation, targetGeneration, targetState); err != nil {
		return result, err
	}
	if options.insertValidationFact {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.nextcloud_origin_validation_facts(origin_revision_id,validation_kind,validation_state,proof_digest)
			VALUES($1::uuid,'login_flow_ocs_dav','succeeded',repeat('1',64))`, result.revisionID); err != nil {
			return result, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.nextcloud_origin_authority_head
		SET authority_generation=$1,authority_generation_id=$2::uuid,authority_digest=$3,command_id=$4::uuid
		WHERE singleton`, result.authority.generation, result.authority.id, result.authority.digest, result.commandID); err != nil {
		return result, err
	}
	if err := tx.Commit(ctx); err != nil {
		return result, err
	}
	return result, nil
}

func nullUUID(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func insertSchema68Actor(ctx context.Context, pool *pgxpool.Pool, username, role, tokenPrefix string) (schema68AdversarialActor, error) {
	var actor schema68AdversarialActor
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users(username,display_name,system_role)
		VALUES($1,$2,$3) RETURNING user_id::text`, username, username, role).Scan(&actor.userID); err != nil {
		return actor, err
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at)
		VALUES($1::uuid,repeat($2,64),repeat('d',64),1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours')
		RETURNING session_id::text`, actor.userID, tokenPrefix).Scan(&actor.sessionID); err != nil {
		return actor, err
	}
	return actor, nil
}

func readSchema68Authority(ctx context.Context, pool *pgxpool.Pool) (schema68AdversarialAuthority, error) {
	var authority schema68AdversarialAuthority
	err := pool.QueryRow(ctx, `SELECT authority_generation,authority_generation_id::text,authority_digest FROM carlina.nextcloud_origin_authority_head WHERE singleton`).Scan(&authority.generation, &authority.id, &authority.digest)
	return authority, err
}

type schema68OriginCountSnapshot struct {
	commands             int64
	results              int64
	definitions          int64
	revisions            int64
	pins                 int64
	lifecycleRevisions   int64
	lifecycleHeads       int64
	authorityGenerations int64
	memberships          int64
	authorityHeads       int64
	audit                int64
}

func schema68OriginCounts(ctx context.Context, pool *pgxpool.Pool) (schema68OriginCountSnapshot, error) {
	var counts schema68OriginCountSnapshot
	err := pool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM carlina.nextcloud_origin_commands),
			(SELECT count(*) FROM carlina.nextcloud_origin_command_results),
			(SELECT count(*) FROM carlina.nextcloud_origin_definitions),
			(SELECT count(*) FROM carlina.nextcloud_origin_revisions),
			(SELECT count(*) FROM carlina.nextcloud_origin_pin_witnesses),
			(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_revisions),
			(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads),
			(SELECT count(*) FROM carlina.nextcloud_origin_authority_generations),
			(SELECT count(*) FROM carlina.nextcloud_origin_authority_memberships),
			(SELECT count(*) FROM carlina.nextcloud_origin_authority_head),
			(SELECT count(*) FROM carlina.audit_events WHERE event_type LIKE 'nextcloud_origin.%')
	`).Scan(
		&counts.commands,
		&counts.results,
		&counts.definitions,
		&counts.revisions,
		&counts.pins,
		&counts.lifecycleRevisions,
		&counts.lifecycleHeads,
		&counts.authorityGenerations,
		&counts.memberships,
		&counts.authorityHeads,
		&counts.audit,
	)
	if err != nil {
		return counts, fmt.Errorf("read schema 68 counts: %w", err)
	}
	return counts, nil
}
