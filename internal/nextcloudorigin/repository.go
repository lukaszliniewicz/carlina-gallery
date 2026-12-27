package nextcloudorigin

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ReadSnapshot reads one complete dormant authority generation.  It never
// consults, changes, or competes with schema 16's runtime pointer.
func ReadSnapshot(ctx context.Context, pool *pgxpool.Pool) (Snapshot, error) {
	if ctx == nil || pool == nil {
		return Snapshot{}, ErrUnavailable
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Snapshot{}, ErrUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var snapshot Snapshot
	if err := tx.QueryRow(ctx, `
		SELECT head.authority_generation, head.authority_generation_id::text, head.authority_digest
		FROM carlina.nextcloud_origin_authority_head AS head
		WHERE head.singleton`).Scan(&snapshot.AuthorityGeneration, &snapshot.AuthorityGenerationID, &snapshot.Digest); err != nil {
		return Snapshot{}, databaseReadError(err)
	}
	snapshot.Generation = strconv.FormatInt(snapshot.AuthorityGeneration, 10)
	if snapshot.AuthorityGeneration < 1 || !uuidShape(snapshot.AuthorityGenerationID) || !digestShape(snapshot.Digest) {
		return Snapshot{}, ErrConflict
	}
	rows, err := tx.Query(ctx, `
		SELECT definition.origin_id::text, revision.origin_revision_id::text,
		       definition.canonical_origin, definition.network_policy,
		       membership.state, lifecycle.validation_state, definition.definition_digest, revision.definition_digest,
		       lifecycle.lifecycle_revision_id::text, lifecycle.lifecycle_generation,
		       lifecycle.validation_fact_id::text, lifecycle.validation_fact_state,
		       fact.validation_id::text, fact.validation_state
		FROM carlina.nextcloud_origin_authority_memberships AS membership
		JOIN carlina.nextcloud_origin_definitions AS definition
		  ON definition.origin_id=membership.origin_id AND definition.canonical_origin=membership.canonical_origin
		JOIN carlina.nextcloud_origin_lifecycle_revisions AS lifecycle
		  ON lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id
		 AND lifecycle.lifecycle_generation=membership.lifecycle_generation
		 AND lifecycle.origin_id=membership.origin_id AND lifecycle.state=membership.state
		JOIN carlina.nextcloud_origin_revisions AS revision
		  ON revision.origin_revision_id=lifecycle.origin_revision_id AND revision.origin_id=definition.origin_id
		LEFT JOIN carlina.nextcloud_origin_validation_facts AS fact
		  ON fact.validation_id=lifecycle.validation_fact_id AND fact.origin_revision_id=revision.origin_revision_id
		 AND fact.validation_state=lifecycle.validation_fact_state
		WHERE membership.authority_generation=$1::bigint
		ORDER BY definition.canonical_origin`, snapshot.AuthorityGeneration)
	if err != nil {
		return Snapshot{}, ErrUnavailable
	}
	defer rows.Close()
	members := make(map[string]struct{})
	for rows.Next() {
		var origin Origin
		var policy, state, validationState, revisionDigest string
		var lifecycleFactID, lifecycleFactState, factID, factState *string
		if err := rows.Scan(&origin.ID, &origin.RevisionID, &origin.CanonicalOrigin, &policy, &state,
			&validationState, &origin.DefinitionDigest, &revisionDigest, &origin.LifecycleRevisionID, &origin.LifecycleGeneration,
			&lifecycleFactID, &lifecycleFactState, &factID, &factState); err != nil {
			return Snapshot{}, databaseReadError(err)
		}
		parsedPolicy, policyErr := parseNetworkPolicy(policy)
		origin.NetworkPolicy = parsedPolicy
		origin.State = LifecycleState(state)
		origin.ValidationState = ValidationState(validationState)
		if policyErr != nil || !uuidShape(origin.ID) || !uuidShape(origin.RevisionID) ||
			!uuidShape(origin.LifecycleRevisionID) || origin.LifecycleGeneration < 1 || revisionDigest != origin.DefinitionDigest ||
			!validLifecycleBinding(origin.State, origin.ValidationState, lifecycleFactID, lifecycleFactState, factID, factState) {
			return Snapshot{}, ErrConflict
		}
		members[origin.ID] = struct{}{}
		snapshot.Origins = append(snapshot.Origins, origin)
	}
	if err := rows.Err(); err != nil {
		return Snapshot{}, databaseReadError(err)
	}
	var currentCount, matchingCount int
	if err := tx.QueryRow(ctx, `
		SELECT count(*), count(membership.origin_id)
		FROM carlina.nextcloud_origin_lifecycle_heads AS lifecycle
		LEFT JOIN carlina.nextcloud_origin_authority_memberships AS membership
		  ON membership.authority_generation=$1::bigint AND membership.canonical_origin=lifecycle.canonical_origin
		 AND membership.origin_id=lifecycle.origin_id
		 AND membership.lifecycle_revision_id=lifecycle.lifecycle_revision_id
		 AND membership.lifecycle_generation=lifecycle.lifecycle_generation AND membership.state=lifecycle.state`, snapshot.AuthorityGeneration).Scan(&currentCount, &matchingCount); err != nil {
		return Snapshot{}, databaseReadError(err)
	}
	if currentCount != len(snapshot.Origins) || matchingCount != currentCount || len(members) != len(snapshot.Origins) {
		return Snapshot{}, ErrConflict
	}
	computedDigest, err := authorityDigest(snapshot.Origins)
	if err != nil || !strings.EqualFold(computedDigest, snapshot.Digest) {
		return Snapshot{}, ErrConflict
	}
	if err := tx.Commit(ctx); err != nil {
		return Snapshot{}, ErrUnavailable
	}
	return snapshot, nil
}

func validLifecycleBinding(state LifecycleState, validation ValidationState, lifecycleFactID, lifecycleFactState, factID, factState *string) bool {
	if state != LifecycleStaged && state != LifecycleActive && state != LifecyclePaused && state != LifecycleRetired {
		return false
	}
	paired := lifecycleFactID != nil && lifecycleFactState != nil
	if (lifecycleFactID == nil) != (lifecycleFactState == nil) || (factID == nil) != (factState == nil) {
		return false
	}
	switch validation {
	case ValidationBootstrap:
		// Schema 68 permits the exact imported bootstrap authority to be
		// paused and later resumed without inventing a validation fact. A
		// paused member remains structurally readable but ResolvePinned still
		// rejects every non-active lifecycle before admission.
		return !paired
	case ValidationUnvalidated:
		return !paired && state != LifecycleActive
	case ValidationFailed:
		return paired && *lifecycleFactState == "failed" && *factID == *lifecycleFactID && *factState == "failed" && state != LifecycleActive
	case ValidationValidated:
		return paired && *lifecycleFactState == "succeeded" && *factID == *lifecycleFactID && *factState == "succeeded"
	default:
		return false
	}
}

func digestShape(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return false
		}
	}
	return true
}

// ResolvePinned acquires exactly one current authority member for a durable
// origin-revision pin. It makes no network call and commits its short,
// repeatable-read, read-only transaction before returning the fence.
//
// A future validated active lifecycle is admitted. The one temporary exception
// is schema 66's migration bootstrap member when it remains exactly the
// current schema-16 selected runtime revision and canonical origin; this is an
// admission exception only and never upgrades or relabels it as validated.
func ResolvePinned(ctx context.Context, pool *pgxpool.Pool, originRevisionID string) (Fence, error) {
	if ctx == nil || pool == nil {
		return Fence{}, ErrUnavailable
	}
	if !uuidShape(originRevisionID) {
		return Fence{}, ErrInvalid
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Fence{}, ErrUnavailable
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	var fence Fence
	var policy, state, validationState, revisionDigest string
	var lifecycleFactID, lifecycleFactState, factID, factState *string
	var bootstrapSelected bool
	err = tx.QueryRow(ctx, `
		SELECT definition.origin_id::text,
		       revision.origin_revision_id::text,
		       lifecycle.lifecycle_revision_id::text,
		       lifecycle.lifecycle_generation,
		       authority.authority_generation,
		       authority.authority_generation_id::text,
		       authority.authority_digest,
		       definition.definition_digest,
		       definition.canonical_origin,
		       definition.network_policy,
		       lifecycle.state,
		       lifecycle.validation_state,
		       revision.definition_digest,
		       lifecycle.validation_fact_id::text,
		       lifecycle.validation_fact_state,
		       fact.validation_id::text,
		       fact.validation_state,
		       CASE WHEN lifecycle.validation_state='unvalidated_bootstrap'
		                   AND installation.nextcloud_runtime_generation > 0
		                   AND legacy_revision.origin_revision_id=revision.origin_revision_id
		                   AND installation.nextcloud_runtime_origin=definition.canonical_origin
		                   AND legacy_revision.revision_id=installation.nextcloud_runtime_revision_id
		                   AND legacy_revision.generation=installation.nextcloud_runtime_generation
		                   AND legacy_revision.origin=installation.nextcloud_runtime_origin
		            THEN true ELSE false END
		FROM carlina.nextcloud_origin_authority_head AS authority
		JOIN carlina.nextcloud_origin_authority_generations AS generation
		  ON generation.authority_generation=authority.authority_generation
		 AND generation.authority_generation_id=authority.authority_generation_id
		 AND generation.authority_digest=authority.authority_digest
		JOIN carlina.nextcloud_origin_authority_memberships AS membership
		  ON membership.authority_generation=authority.authority_generation
		JOIN carlina.nextcloud_origin_lifecycle_heads AS current_lifecycle
		  ON current_lifecycle.canonical_origin=membership.canonical_origin
		 AND current_lifecycle.origin_id=membership.origin_id
		 AND current_lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id
		 AND current_lifecycle.lifecycle_generation=membership.lifecycle_generation
		 AND current_lifecycle.state=membership.state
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
		LEFT JOIN carlina.nextcloud_origin_validation_facts AS fact
		  ON fact.validation_id=lifecycle.validation_fact_id
		 AND fact.origin_revision_id=revision.origin_revision_id
		 AND fact.validation_state=lifecycle.validation_fact_state
		JOIN carlina.installation AS installation ON installation.singleton
		LEFT JOIN carlina.nextcloud_runtime_revisions AS legacy_revision
		  ON legacy_revision.revision_id=installation.nextcloud_runtime_revision_id
		WHERE lifecycle.origin_revision_id=$1::uuid`, originRevisionID).Scan(
		&fence.OriginID, &fence.OriginRevisionID, &fence.LifecycleRevisionID, &fence.LifecycleGeneration,
		&fence.AuthorityGeneration, &fence.AuthorityGenerationID, &fence.AuthorityDigest,
		&fence.DefinitionDigest, &fence.CanonicalOrigin, &policy, &state, &validationState, &revisionDigest,
		&lifecycleFactID, &lifecycleFactState, &factID, &factState, &bootstrapSelected,
	)
	if err != nil {
		return Fence{}, databaseReadError(err)
	}
	fence.NetworkPolicy = NetworkPolicy(policy)
	fence.State = LifecycleState(state)
	fence.ValidationState = ValidationState(validationState)
	// A structurally sound paused/staged authority is deliberately not a usable
	// remote-operation fence. Keep that closed distinction as unavailable rather
	// than misreporting malformed immutable authority.
	if fence.State != LifecycleActive {
		return Fence{}, ErrUnavailable
	}
	if !validFence(fence) || revisionDigest != fence.DefinitionDigest ||
		!validLifecycleBinding(fence.State, fence.ValidationState, lifecycleFactID, lifecycleFactState, factID, factState) {
		return Fence{}, ErrConflict
	}
	if !admittedFence(fence, bootstrapSelected) {
		return Fence{}, ErrUnavailable
	}
	if err := tx.Commit(ctx); err != nil {
		return Fence{}, ErrUnavailable
	}
	return fence, nil
}

// Revalidate proves, inside a caller-owned publication transaction, that an
// earlier ResolvePinned fence is still the exact current authority tuple. It
// takes FOR SHARE on the singleton authority head and retains that lock until
// the caller commits or rolls back. A guarded lifecycle/authority transition
// must take its later update lock on the same row, so it cannot commit after
// this final check but before publication. Callers acquire this authority lock
// before any later connector or source locks. Revalidate is intentionally one
// local query: no remote I/O, transaction creation, retry, or authority
// adoption happens here.
func Revalidate(ctx context.Context, transaction pgx.Tx, fence Fence) error {
	if ctx == nil || transaction == nil || !validFence(fence) {
		return ErrInvalid
	}
	var current bool
	err := transaction.QueryRow(ctx, `
		WITH locked_authority AS MATERIALIZED (
			SELECT authority.authority_generation,
			       authority.authority_generation_id,
			       authority.authority_digest
			FROM carlina.nextcloud_origin_authority_head AS authority
			WHERE authority.singleton
			FOR SHARE
		)
		SELECT EXISTS (
			SELECT 1
			FROM locked_authority AS authority
			JOIN carlina.nextcloud_origin_authority_generations AS generation
			  ON generation.authority_generation=authority.authority_generation
			 AND generation.authority_generation_id=authority.authority_generation_id
			 AND generation.authority_digest=authority.authority_digest
			JOIN carlina.nextcloud_origin_authority_memberships AS membership
			  ON membership.authority_generation=authority.authority_generation
			JOIN carlina.nextcloud_origin_lifecycle_heads AS current_lifecycle
			  ON current_lifecycle.canonical_origin=membership.canonical_origin
			 AND current_lifecycle.origin_id=membership.origin_id
			 AND current_lifecycle.lifecycle_revision_id=membership.lifecycle_revision_id
			 AND current_lifecycle.lifecycle_generation=membership.lifecycle_generation
			 AND current_lifecycle.state=membership.state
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
			LEFT JOIN carlina.nextcloud_origin_validation_facts AS fact
			  ON fact.validation_id=lifecycle.validation_fact_id
			 AND fact.origin_revision_id=revision.origin_revision_id
			 AND fact.validation_state=lifecycle.validation_fact_state
			JOIN carlina.installation AS installation ON installation.singleton
			LEFT JOIN carlina.nextcloud_runtime_revisions AS legacy_revision
			  ON legacy_revision.revision_id=installation.nextcloud_runtime_revision_id
			WHERE authority.authority_generation=$1::bigint
			  AND authority.authority_generation_id=$2::uuid
			  AND authority.authority_digest=$3
			  AND membership.origin_id=$4::uuid
			  AND lifecycle.origin_revision_id=$5::uuid
			  AND lifecycle.lifecycle_revision_id=$6::uuid
			  AND lifecycle.lifecycle_generation=$7::bigint
			  AND definition.definition_digest=$8
			  AND definition.canonical_origin=$9
			  AND definition.network_policy=$10
			  AND lifecycle.state=$11
			  AND lifecycle.validation_state=$12
			  AND revision.definition_digest=definition.definition_digest
			  AND (
				(lifecycle.validation_state='validated'
				 AND lifecycle.validation_fact_id IS NOT NULL
				 AND lifecycle.validation_fact_state='succeeded'
				 AND fact.validation_id=lifecycle.validation_fact_id
				 AND fact.validation_state='succeeded')
				OR
				(lifecycle.validation_state='unvalidated_bootstrap'
				 AND lifecycle.validation_fact_id IS NULL
				 AND lifecycle.validation_fact_state IS NULL
				 AND installation.nextcloud_runtime_generation > 0
				 AND legacy_revision.origin_revision_id=revision.origin_revision_id
				 AND installation.nextcloud_runtime_origin=definition.canonical_origin
				 AND legacy_revision.revision_id=installation.nextcloud_runtime_revision_id
				 AND legacy_revision.generation=installation.nextcloud_runtime_generation
				 AND legacy_revision.origin=installation.nextcloud_runtime_origin)
			  )
		)`, fence.AuthorityGeneration, fence.AuthorityGenerationID, fence.AuthorityDigest,
		fence.OriginID, fence.OriginRevisionID, fence.LifecycleRevisionID, fence.LifecycleGeneration,
		fence.DefinitionDigest, fence.CanonicalOrigin, string(fence.NetworkPolicy), string(fence.State), string(fence.ValidationState),
	).Scan(&current)
	if err != nil {
		// The cause stays in the chain, so a caller can repeat a cancelled transaction.
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if !current {
		return ErrUnavailable
	}
	return nil
}

func admittedFence(fence Fence, bootstrapSelected bool) bool {
	return fence.State == LifecycleActive && (fence.ValidationState == ValidationValidated ||
		(fence.ValidationState == ValidationBootstrap && bootstrapSelected))
}

func databaseReadError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnavailable
	}
	return ErrUnavailable
}
