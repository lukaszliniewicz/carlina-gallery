package testsupport

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

// EnsureNextcloudOriginPin creates or reuses one exact public-policy
// Nextcloud origin revision for a PostgreSQL fixture. The caller must provide
// an open transaction; the transaction-scoped advisory lock makes concurrent
// fixture setup for the same canonical origin deterministic. The helper does
// not create lifecycle, authority, validation, legacy-runtime, or schema-16
// state and must not be used by application code.
//
// The origin argument must already be in nextcloudorigin's canonical spelling.
// A newly created revision is an immutable administrator-provenance root and
// is immediately bound to its exact public definition by a pin witness.
func EnsureNextcloudOriginPin(ctx context.Context, tx pgx.Tx, origin string) (revisionID string, retErr error) {
	canonical, err := nextcloudorigin.NormalizeCanonicalOrigin(origin)
	if err != nil || canonical != origin {
		return "", fmt.Errorf("invalid Nextcloud origin fixture pin: %w", nextcloudorigin.ErrInvalid)
	}
	if ctx == nil || tx == nil {
		return "", errors.New("nextcloud origin fixture pin requires a context and transaction")
	}
	if err := enableNextcloudOriginFixturePrivilege(ctx, tx); err != nil {
		return "", err
	}
	defer func() {
		if err := restoreNextcloudOriginFixturePrivilege(ctx, tx); err != nil {
			revisionID = ""
			retErr = fmt.Errorf("restore Nextcloud origin fixture privilege: %w", err)
		}
	}()

	// The helper intentionally locks inside the caller's transaction. A pool
	// lock would not protect the subsequent immutable definition/revision/
	// witness statements when the caller is already assembling a fixture.
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0))`, canonical); err != nil {
		return "", fmt.Errorf("lock Nextcloud origin fixture pin: %w", err)
	}

	var existingRevisionID string
	err = tx.QueryRow(ctx, `
		SELECT witness.origin_revision_id::text
		FROM carlina.nextcloud_origin_pin_witnesses AS witness
		JOIN carlina.nextcloud_origin_definitions AS definition
		  ON definition.origin_id = witness.origin_id
		 AND definition.canonical_origin = witness.canonical_origin
		JOIN carlina.nextcloud_origin_revisions AS revision
		  ON revision.origin_revision_id = witness.origin_revision_id
		 AND revision.origin_id = witness.origin_id
		 AND revision.definition_digest = witness.definition_digest
		WHERE witness.canonical_origin = $1
		  AND definition.network_policy = 'public'
		ORDER BY revision.revision_generation, witness.origin_revision_id
		LIMIT 1`, canonical).Scan(&existingRevisionID)
	if err == nil {
		return existingRevisionID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("find Nextcloud origin fixture pin: %w", err)
	}

	digest, err := nextcloudorigin.DefinitionDigest(canonical, nextcloudorigin.NetworkPublic)
	if err != nil {
		return "", fmt.Errorf("derive Nextcloud origin fixture definition: %w", err)
	}

	var originID, storedDigest string
	err = tx.QueryRow(ctx, `
		SELECT origin_id::text, definition_digest
		FROM carlina.nextcloud_origin_definitions
		WHERE canonical_origin = $1 AND network_policy = 'public'`, canonical).Scan(&originID, &storedDigest)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("find Nextcloud origin fixture definition: %w", err)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.nextcloud_origin_definitions
				(canonical_origin, network_policy, definition_digest)
			VALUES ($1, 'public', $2)
			RETURNING origin_id::text, definition_digest`, canonical, digest).Scan(&originID, &storedDigest); err != nil {
			return "", fmt.Errorf("insert Nextcloud origin fixture definition: %w", err)
		}
	}
	if storedDigest != digest {
		return "", fmt.Errorf("nextcloud origin fixture definition digest is inconsistent: %w", nextcloudorigin.ErrConflict)
	}

	var newRevisionID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_revisions
			(origin_id, definition_digest, provenance)
		VALUES ($1::uuid, $2, 'administrator')
		RETURNING origin_revision_id::text`, originID, digest).Scan(&newRevisionID); err != nil {
		return "", fmt.Errorf("insert Nextcloud origin fixture revision: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_pin_witnesses
			(origin_revision_id, origin_id, definition_digest, canonical_origin)
		VALUES ($1::uuid, $2::uuid, $3, $4)
		RETURNING origin_revision_id::text`, newRevisionID, originID, digest, canonical).Scan(&newRevisionID); err != nil {
		return "", fmt.Errorf("insert Nextcloud origin fixture pin witness: %w", err)
	}
	return newRevisionID, nil
}

// EnsureNextcloudOriginActive creates or reuses one exact public-policy
// Nextcloud origin revision with an active, validated lifecycle member in the
// current schema-66 authority. The validation fact is a deterministic,
// fixture-only proof; this helper performs no network I/O and must never be
// used by application code.
//
// The caller must provide an open transaction. A transaction-scoped global
// authority lock serializes complete successor publication, while
// EnsureNextcloudOriginPin also serializes definition/revision/witness setup
// for this canonical origin. Existing authority and lifecycle history is
// retained; only the current target lifecycle head is replaced.
func EnsureNextcloudOriginActive(ctx context.Context, tx pgx.Tx, origin string) (revisionID string, retErr error) {
	canonical, err := nextcloudorigin.NormalizeCanonicalOrigin(origin)
	if err != nil || canonical != origin {
		return "", fmt.Errorf("invalid active Nextcloud origin fixture: %w", nextcloudorigin.ErrInvalid)
	}
	if ctx == nil || tx == nil {
		return "", errors.New("active Nextcloud origin fixture requires a context and transaction")
	}
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('carlina.testsupport.nextcloud-origin.authority', 0))`); err != nil {
		return "", fmt.Errorf("lock active Nextcloud origin fixture authority: %w", err)
	}

	revisionID, err = EnsureNextcloudOriginPin(ctx, tx, canonical)
	if err != nil {
		return "", err
	}
	if err := enableNextcloudOriginFixturePrivilege(ctx, tx); err != nil {
		return "", err
	}
	defer func() {
		if err := restoreNextcloudOriginFixturePrivilege(ctx, tx); err != nil {
			revisionID = ""
			retErr = fmt.Errorf("restore active Nextcloud origin fixture privilege: %w", err)
		}
	}()

	var originID, definitionDigest string
	if err := tx.QueryRow(ctx, `
		SELECT revision.origin_id::text, revision.definition_digest
		FROM carlina.nextcloud_origin_revisions AS revision
		JOIN carlina.nextcloud_origin_pin_witnesses AS witness
		  ON witness.origin_revision_id=revision.origin_revision_id
		 AND witness.origin_id=revision.origin_id
		 AND witness.definition_digest=revision.definition_digest
		JOIN carlina.nextcloud_origin_definitions AS definition
		  ON definition.origin_id=witness.origin_id
		 AND definition.canonical_origin=witness.canonical_origin
		 AND definition.definition_digest=revision.definition_digest
		WHERE revision.origin_revision_id=$1::uuid
		  AND witness.canonical_origin=$2
		  AND definition.network_policy='public'`, revisionID, canonical).Scan(&originID, &definitionDigest); err != nil {
		return "", fmt.Errorf("read active Nextcloud origin fixture pin: %w", err)
	}

	var admitted bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.nextcloud_origin_authority_head AS authority
			JOIN carlina.nextcloud_origin_authority_generations AS generation
			  ON generation.authority_generation=authority.authority_generation
			 AND generation.authority_generation_id=authority.authority_generation_id
			 AND generation.authority_digest=authority.authority_digest
			JOIN carlina.nextcloud_origin_authority_memberships AS membership
			  ON membership.authority_generation=authority.authority_generation
			JOIN carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head
			  ON lifecycle_head.canonical_origin=membership.canonical_origin
			 AND lifecycle_head.origin_id=membership.origin_id
			 AND lifecycle_head.lifecycle_revision_id=membership.lifecycle_revision_id
			 AND lifecycle_head.lifecycle_generation=membership.lifecycle_generation
			 AND lifecycle_head.state=membership.state
			JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
			  ON lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id
			 AND lifecycle.lifecycle_generation=membership.lifecycle_generation
			 AND lifecycle.origin_id=membership.origin_id
			 AND lifecycle.state=membership.state
			JOIN carlina.nextcloud_origin_revisions AS revision
			  ON revision.origin_revision_id=lifecycle.origin_revision_id
			 AND revision.origin_id=lifecycle.origin_id
			JOIN carlina.nextcloud_origin_definitions AS definition
			  ON definition.origin_id=revision.origin_id
			 AND definition.canonical_origin=membership.canonical_origin
			 AND definition.definition_digest=revision.definition_digest
			JOIN carlina.nextcloud_origin_validation_facts AS fact
			  ON fact.validation_id=lifecycle.validation_fact_id
			 AND fact.origin_revision_id=revision.origin_revision_id
			 AND fact.validation_state=lifecycle.validation_fact_state
			WHERE authority.singleton
			  AND membership.origin_id=$1::uuid
			  AND membership.canonical_origin=$2
			  AND lifecycle.origin_revision_id=$3::uuid
			  AND definition.network_policy='public'
			  AND lifecycle.state='active'
			  AND lifecycle.validation_state='validated'
			  AND lifecycle.validation_fact_state='succeeded'
			  AND fact.validation_kind='login_flow_ocs_dav'
			  AND fact.validation_state='succeeded'
		)`, originID, canonical, revisionID).Scan(&admitted); err != nil {
		return "", fmt.Errorf("check active Nextcloud origin fixture admission: %w", err)
	}
	if admitted {
		return revisionID, nil
	}

	var predecessorLifecycleID string
	err = tx.QueryRow(ctx, `
		SELECT lifecycle_revision_id::text
		FROM carlina.nextcloud_origin_lifecycle_heads
		WHERE canonical_origin=$1`, canonical).Scan(&predecessorLifecycleID)
	if errors.Is(err, pgx.ErrNoRows) {
		predecessorLifecycleID = ""
	} else if err != nil {
		return "", fmt.Errorf("read current Nextcloud origin fixture lifecycle: %w", err)
	}

	var stagedLifecycleID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions
			(origin_revision_id, origin_id, state, validation_state,
			 predecessor_lifecycle_revision_id, provenance)
		VALUES ($1::uuid, $2::uuid, 'staged', 'unvalidated',
			NULLIF($3::text, '')::uuid, 'administrator')
		RETURNING lifecycle_revision_id::text`, revisionID, originID, predecessorLifecycleID).Scan(&stagedLifecycleID); err != nil {
		return "", fmt.Errorf("insert staged Nextcloud origin fixture lifecycle: %w", err)
	}

	proofDigest := activeNextcloudOriginFixtureProof(canonical, revisionID)
	var validationID int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_validation_facts
			(origin_revision_id, validation_kind, validation_state, proof_digest)
		VALUES ($1::uuid, 'login_flow_ocs_dav', 'succeeded', $2)
		RETURNING validation_id`, revisionID, proofDigest).Scan(&validationID); err != nil {
		return "", fmt.Errorf("insert active Nextcloud origin fixture validation: %w", err)
	}

	var activeLifecycleID string
	var activeLifecycleGeneration int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.nextcloud_origin_lifecycle_revisions
			(origin_revision_id, origin_id, state, validation_state,
			 validation_fact_id, validation_fact_state,
			 predecessor_lifecycle_revision_id, provenance)
		VALUES ($1::uuid, $2::uuid, 'active', 'validated',
			$3, 'succeeded', $4::uuid, 'administrator')
		RETURNING lifecycle_revision_id::text, lifecycle_generation`, revisionID, originID, validationID, stagedLifecycleID).Scan(&activeLifecycleID, &activeLifecycleGeneration); err != nil {
		return "", fmt.Errorf("insert active Nextcloud origin fixture lifecycle: %w", err)
	}

	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role='replica'`); err != nil {
		return "", fmt.Errorf("enable active Nextcloud origin fixture publication: %w", err)
	}
	if predecessorLifecycleID == "" {
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.nextcloud_origin_lifecycle_heads
				(canonical_origin, origin_id, lifecycle_revision_id, lifecycle_generation, state)
			VALUES ($1, $2::uuid, $3::uuid, $4, 'active')`, canonical, originID, activeLifecycleID, activeLifecycleGeneration); err != nil {
			return "", fmt.Errorf("insert active Nextcloud origin fixture lifecycle head: %w", err)
		}
	} else {
		commandTag, err := tx.Exec(ctx, `
			UPDATE carlina.nextcloud_origin_lifecycle_heads
			SET origin_id=$2::uuid, lifecycle_revision_id=$3::uuid,
			    lifecycle_generation=$4, state='active'
			WHERE canonical_origin=$1`, canonical, originID, activeLifecycleID, activeLifecycleGeneration)
		if err != nil {
			return "", fmt.Errorf("publish active Nextcloud origin fixture lifecycle head: %w", err)
		}
		if commandTag.RowsAffected() != 1 {
			return "", fmt.Errorf("publish active Nextcloud origin fixture lifecycle head affected %d rows", commandTag.RowsAffected())
		}
	}

	var currentAuthorityGeneration int64
	if err := tx.QueryRow(ctx, `
		SELECT authority_generation
		FROM carlina.nextcloud_origin_authority_head
		WHERE singleton`).Scan(&currentAuthorityGeneration); err != nil {
		return "", fmt.Errorf("read current Nextcloud origin fixture authority: %w", err)
	}

	var authorityGeneration int64
	var authorityGenerationID, authorityDigest string
	if err := tx.QueryRow(ctx, `
		WITH snapshot AS (
			SELECT COALESCE(string_agg(
				lifecycle.canonical_origin || E'\n' || lifecycle.lifecycle_revision_id::text || E'\n' || lifecycle.state,
				E'\n' ORDER BY lifecycle.canonical_origin), '') AS snapshot_lines
			FROM carlina.nextcloud_origin_lifecycle_heads AS lifecycle
		)
		INSERT INTO carlina.nextcloud_origin_authority_generations
			(predecessor_authority_generation, authority_digest, provenance)
		SELECT $1, carlina.nextcloud_origin_authority_digest_v1(snapshot_lines), 'administrator'
		FROM snapshot
		RETURNING authority_generation, authority_generation_id::text, authority_digest`, currentAuthorityGeneration).Scan(&authorityGeneration, &authorityGenerationID, &authorityDigest); err != nil {
		return "", fmt.Errorf("insert active Nextcloud origin fixture authority generation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_origin_authority_memberships
			(authority_generation, origin_id, canonical_origin,
			 lifecycle_revision_id, lifecycle_generation, state)
		SELECT $1, lifecycle.origin_id, lifecycle.canonical_origin,
		       lifecycle.lifecycle_revision_id, lifecycle.lifecycle_generation, lifecycle.state
		FROM carlina.nextcloud_origin_lifecycle_heads AS lifecycle
		ORDER BY lifecycle.canonical_origin`, authorityGeneration); err != nil {
		return "", fmt.Errorf("insert active Nextcloud origin fixture authority memberships: %w", err)
	}
	commandTag, err := tx.Exec(ctx, `
		UPDATE carlina.nextcloud_origin_authority_head
		SET authority_generation=$1, authority_generation_id=$2::uuid, authority_digest=$3
		WHERE singleton`, authorityGeneration, authorityGenerationID, authorityDigest)
	if err != nil {
		return "", fmt.Errorf("publish active Nextcloud origin fixture authority head: %w", err)
	}
	if commandTag.RowsAffected() != 1 {
		return "", fmt.Errorf("publish active Nextcloud origin fixture authority head affected %d rows", commandTag.RowsAffected())
	}
	if _, err := tx.Exec(ctx, `SET LOCAL session_replication_role='origin'`); err != nil {
		return "", fmt.Errorf("restore active Nextcloud origin fixture publication: %w", err)
	}

	var verified bool
	if err := tx.QueryRow(ctx, `
		WITH authority AS (
			SELECT head.authority_generation, head.authority_generation_id::text,
			       head.authority_digest, generation.predecessor_authority_generation
			FROM carlina.nextcloud_origin_authority_head AS head
			JOIN carlina.nextcloud_origin_authority_generations AS generation
			  ON generation.authority_generation=head.authority_generation
			 AND generation.authority_generation_id=head.authority_generation_id
			 AND generation.authority_digest=head.authority_digest
			WHERE head.singleton
		), members AS (
			SELECT membership.canonical_origin,
			       membership.origin_id,
			       membership.lifecycle_revision_id,
			       membership.lifecycle_generation,
			       membership.state,
			       lifecycle.origin_revision_id,
			       lifecycle.validation_state,
			       lifecycle.validation_fact_id,
			       lifecycle.validation_fact_state,
			       lifecycle.predecessor_lifecycle_revision_id,
			       lifecycle_head.lifecycle_revision_id AS head_lifecycle_revision_id,
			       lifecycle_head.lifecycle_generation AS head_lifecycle_generation,
			       lifecycle_head.state AS head_state
			FROM authority
			JOIN carlina.nextcloud_origin_authority_memberships AS membership
			  ON membership.authority_generation=authority.authority_generation
			JOIN carlina.nextcloud_origin_lifecycle_heads AS lifecycle_head
			  ON lifecycle_head.canonical_origin=membership.canonical_origin
			 AND lifecycle_head.origin_id=membership.origin_id
			 AND lifecycle_head.lifecycle_revision_id=membership.lifecycle_revision_id
			 AND lifecycle_head.lifecycle_generation=membership.lifecycle_generation
			 AND lifecycle_head.state=membership.state
			JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
			  ON lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id
			 AND lifecycle.lifecycle_generation=membership.lifecycle_generation
			 AND lifecycle.origin_id=membership.origin_id
			 AND lifecycle.state=membership.state
			JOIN carlina.nextcloud_origin_revisions AS revision
			  ON revision.origin_revision_id=lifecycle.origin_revision_id
			 AND revision.origin_id=lifecycle.origin_id
			JOIN carlina.nextcloud_origin_definitions AS definition
			  ON definition.origin_id=revision.origin_id
			 AND definition.canonical_origin=membership.canonical_origin
			 AND definition.definition_digest=revision.definition_digest
		), digest AS (
			SELECT COALESCE(string_agg(
				canonical_origin || E'\n' || lifecycle_revision_id::text || E'\n' || state,
				E'\n' ORDER BY canonical_origin), '') AS snapshot_lines
			FROM members
		)
		SELECT EXISTS (
			SELECT 1
			FROM authority
			WHERE authority_generation=$1
			  AND authority_generation_id=$2
			  AND authority_digest=$3
			  AND predecessor_authority_generation=$7
			  AND authority_digest=carlina.nextcloud_origin_authority_digest_v1((SELECT snapshot_lines FROM digest))
		)
		AND (SELECT count(*) FROM members)=(SELECT count(*) FROM carlina.nextcloud_origin_lifecycle_heads)
		AND (SELECT count(*) FROM members WHERE lifecycle_revision_id=head_lifecycle_revision_id
			AND lifecycle_generation=head_lifecycle_generation AND state=head_state)=(SELECT count(*) FROM members)
		AND EXISTS (
			SELECT 1
			FROM members
			JOIN carlina.nextcloud_origin_validation_facts AS fact
			  ON fact.validation_id=members.validation_fact_id
			 AND fact.origin_revision_id=members.origin_revision_id
			 AND fact.validation_state=members.validation_fact_state
			WHERE members.canonical_origin=$4
			  AND members.origin_id=$5::uuid
			  AND members.origin_revision_id=$6::uuid
			  AND members.state='active'
			  AND members.validation_state='validated'
			  AND members.validation_fact_state='succeeded'
			  AND members.predecessor_lifecycle_revision_id=$8::uuid
			  AND fact.validation_kind='login_flow_ocs_dav'
			  AND fact.validation_state='succeeded'
			  AND fact.proof_digest=$9
		)
		AND EXISTS (
			SELECT 1
			FROM carlina.nextcloud_origin_lifecycle_revisions AS staged
			WHERE staged.lifecycle_revision_id=$8::uuid
			  AND staged.origin_revision_id=$6::uuid
			  AND staged.origin_id=$5::uuid
			  AND staged.state='staged'
			  AND staged.validation_state='unvalidated'
			  AND staged.predecessor_lifecycle_revision_id IS NOT DISTINCT FROM NULLIF($10::text, '')::uuid
		)`, authorityGeneration, authorityGenerationID, authorityDigest, canonical, originID, revisionID,
		currentAuthorityGeneration, stagedLifecycleID, proofDigest, predecessorLifecycleID).Scan(&verified); err != nil {
		return "", fmt.Errorf("verify active Nextcloud origin fixture projection: %w", err)
	}
	if !verified {
		return "", fmt.Errorf("active Nextcloud origin fixture projection is inconsistent: %w", nextcloudorigin.ErrConflict)
	}
	return revisionID, nil
}

func activeNextcloudOriginFixtureProof(canonicalOrigin, originRevisionID string) string {
	sum := sha256.Sum256([]byte("carlina.testsupport.nextcloud-origin-validation.v1\n" + canonicalOrigin + "\n" + originRevisionID))
	return hex.EncodeToString(sum[:])
}
