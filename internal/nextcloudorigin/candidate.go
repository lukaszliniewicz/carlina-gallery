package nextcloudorigin

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ResolveCandidate obtains an exact staged validation target. It is separate
// from ResolvePinned so a staged origin can never accidentally become usable
// by a normal Nextcloud runtime path.
func ResolveCandidate(ctx context.Context, pool *pgxpool.Pool, originRevisionID string) (CandidateFence, error) {
	if ctx == nil || pool == nil {
		return CandidateFence{}, ErrUnavailable
	}
	if !uuidShape(originRevisionID) {
		return CandidateFence{}, ErrInvalid
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return CandidateFence{}, ErrUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	candidate, err := readCandidate(ctx, tx, originRevisionID, false)
	if err != nil {
		return CandidateFence{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return CandidateFence{}, ErrUnavailable
	}
	return candidate, nil
}

// RevalidateCandidate holds a shared authority lock through the caller's
// publication transaction. It proves the candidate has not been paused,
// replaced, validated, or otherwise drifted while remote work occurred.
func RevalidateCandidate(ctx context.Context, tx pgx.Tx, candidate CandidateFence) error {
	if ctx == nil || tx == nil || !validCandidate(candidate) {
		return ErrInvalid
	}
	current, err := readCandidate(ctx, tx, candidate.OriginRevisionID, true)
	if err != nil {
		return err
	}
	if current != candidate {
		return ErrUnavailable
	}
	return nil
}

func readCandidate(ctx context.Context, tx pgx.Tx, originRevisionID string, lock bool) (CandidateFence, error) {
	lockClause := ""
	if lock {
		lockClause = " FOR SHARE OF authority"
	}
	var out CandidateFence
	var policy, state, validation, revisionDigest string
	var validationID *int64
	err := tx.QueryRow(ctx, `
		SELECT definition.origin_id::text, revision.origin_revision_id::text,
		       lifecycle.lifecycle_revision_id::text, lifecycle.lifecycle_generation,
		       authority.authority_generation, authority.authority_generation_id::text, authority.authority_digest,
		       definition.definition_digest, definition.canonical_origin, definition.network_policy,
		       lifecycle.state, lifecycle.validation_state, revision.definition_digest, lifecycle.validation_fact_id
		FROM carlina.nextcloud_origin_authority_head AS authority
		JOIN carlina.nextcloud_origin_authority_generations AS generation
		  ON generation.authority_generation=authority.authority_generation
		 AND generation.authority_generation_id=authority.authority_generation_id
		 AND generation.authority_digest=authority.authority_digest
		JOIN carlina.nextcloud_origin_authority_memberships AS membership ON membership.authority_generation=authority.authority_generation
		JOIN carlina.nextcloud_origin_lifecycle_heads AS current_lifecycle
		  ON current_lifecycle.canonical_origin=membership.canonical_origin AND current_lifecycle.origin_id=membership.origin_id
		 AND current_lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id AND current_lifecycle.lifecycle_generation=membership.lifecycle_generation AND current_lifecycle.state=membership.state
		JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
		  ON lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id AND lifecycle.lifecycle_generation=membership.lifecycle_generation
		 AND lifecycle.origin_id=membership.origin_id AND lifecycle.state=membership.state
		JOIN carlina.nextcloud_origin_revisions AS revision ON revision.origin_revision_id=lifecycle.origin_revision_id AND revision.origin_id=lifecycle.origin_id
		JOIN carlina.nextcloud_origin_definitions AS definition ON definition.origin_id=revision.origin_id AND definition.canonical_origin=membership.canonical_origin
		LEFT JOIN carlina.nextcloud_origin_validation_facts AS fact
		  ON fact.validation_id=lifecycle.validation_fact_id AND fact.origin_revision_id=revision.origin_revision_id AND fact.validation_state=lifecycle.validation_fact_state
		WHERE lifecycle.origin_revision_id=$1::uuid
		  AND lifecycle.state='staged'
		  AND ((lifecycle.validation_state='unvalidated' AND lifecycle.validation_fact_id IS NULL)
		    OR (lifecycle.validation_state='validation_failed' AND lifecycle.validation_fact_state='failed' AND fact.validation_id=lifecycle.validation_fact_id))`+lockClause,
		originRevisionID).Scan(&out.OriginID, &out.OriginRevisionID, &out.LifecycleRevisionID, &out.LifecycleGeneration,
		&out.AuthorityGeneration, &out.AuthorityGenerationID, &out.AuthorityDigest, &out.DefinitionDigest,
		&out.CanonicalOrigin, &policy, &state, &validation, &revisionDigest, &validationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return CandidateFence{}, ErrUnavailable
	}
	if err != nil {
		// The cause stays in the chain, so a caller can repeat a cancelled transaction.
		return CandidateFence{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	out.NetworkPolicy, out.State, out.ValidationState = NetworkPolicy(policy), LifecycleState(state), ValidationState(validation)
	if validationID != nil {
		out.ValidationID = *validationID
	}
	if revisionDigest != out.DefinitionDigest || !validCandidate(out) {
		return CandidateFence{}, ErrConflict
	}
	return out, nil
}

func validCandidate(candidate CandidateFence) bool {
	f := candidate.Fence
	if !uuidShape(f.OriginID) || !uuidShape(f.OriginRevisionID) || !uuidShape(f.LifecycleRevisionID) || !uuidShape(f.AuthorityGenerationID) ||
		f.LifecycleGeneration < 1 || f.AuthorityGeneration < 1 || !digestShape(f.AuthorityDigest) || !digestShape(f.DefinitionDigest) ||
		!ValidCanonicalOrigin(f.CanonicalOrigin) || (f.NetworkPolicy != NetworkPublic && f.NetworkPolicy != NetworkPrivateLAN) || f.State != LifecycleStaged {
		return false
	}
	d, err := DefinitionDigest(f.CanonicalOrigin, f.NetworkPolicy)
	if err != nil || d != f.DefinitionDigest {
		return false
	}
	return (f.ValidationState == ValidationUnvalidated && candidate.ValidationID == 0) || (f.ValidationState == ValidationFailed && candidate.ValidationID > 0)
}
