package source

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type localOriginalTarget struct {
	ObjectID   string
	RootID     string
	FolderPath string
	Path       string
	Name       string
	MediaType  string
	ETag       string
	Bytes      int64
	ModifiedAt *time.Time
}

func (repository *Repository) resolveLocalOriginal(ctx context.Context, session identity.Session, bindingID,
	objectID string,
) (localOriginalTarget, error) {
	if !uuidPattern.MatchString(bindingID) || !uuidPattern.MatchString(objectID) {
		return localOriginalTarget{}, ErrInvalidInput
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return localOriginalTarget{}, fmt.Errorf("begin local source original resolution: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.validateSession(ctx, transaction, session); err != nil {
		return localOriginalTarget{}, err
	}
	var target localOriginalTarget
	err = transaction.QueryRow(ctx, `
		SELECT o.source_object_id::text, binding.root_reference, binding.local_root_path, o.path, o.name,
			COALESCE(o.media_type, ''), COALESCE(o.etag, ''), COALESCE(o.content_length, -1), o.modified_at
		FROM carlina.source_objects AS o
		JOIN carlina.source_bindings AS binding
		  ON binding.source_binding_id = o.source_binding_id AND binding.kind = 'local_readonly'
		JOIN carlina.source_selection_policies AS policy
		  ON policy.policy_id = binding.active_policy_id AND policy.source_binding_id = binding.source_binding_id
		JOIN carlina.source_selection_decisions AS decision
		  ON decision.source_object_id = o.source_object_id AND decision.policy_id = policy.policy_id
		 AND decision.source_binding_id = binding.source_binding_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = binding.library_id AND membership.user_id = $3::uuid
		JOIN carlina.users AS creator ON creator.user_id = binding.created_by
		JOIN carlina.library_memberships AS creator_membership
		  ON creator_membership.library_id = binding.library_id AND creator_membership.user_id = binding.created_by
		WHERE binding.source_binding_id = $1::uuid AND o.source_object_id = $2::uuid
		  AND binding.state = 'active' AND binding.runtime_available AND membership.state = 'active'
		  AND creator.state = 'active' AND creator_membership.state = 'active'
		  AND creator_membership.role IN ('owner', 'manager', 'contributor')
		  AND o.state = 'active' AND o.mutation_state = 'active' AND o.is_collection = false AND decision.action = 'include'`,
		bindingID, objectID, session.User.ID).Scan(
		&target.ObjectID, &target.RootID, &target.FolderPath, &target.Path, &target.Name, &target.MediaType,
		&target.ETag, &target.Bytes, &target.ModifiedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return localOriginalTarget{}, ErrNotFound
	}
	if err != nil {
		return localOriginalTarget{}, fmt.Errorf("resolve local source original: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return localOriginalTarget{}, fmt.Errorf("commit local source original resolution: %w", err)
	}
	return target, nil
}
