package search

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// A permission lets a model have the uploaded photos of a library, or those of
// one source. The numbers grow with every change of the source, its folders and
// its rules for search. Two permissions are therefore equal only if nothing has
// changed in between, not even back and forth.
type permission struct {
	LibraryID  string
	SourceID   string // empty for uploaded photos
	Authority  int64
	Selection  int64
	Processing int64
	PolicyID   string // the rules for search, if the source has any
}

type permissions []permission

// lists returns the libraries whose uploaded photos are allowed, and the sources.
func (all permissions) lists() (uploads, sources []string) {
	uploads, sources = []string{}, []string{}
	for _, one := range all {
		if one.SourceID == "" {
			uploads = append(uploads, one.LibraryID)
		} else {
			sources = append(sources, one.SourceID)
		}
	}
	return uploads, sources
}

// liveSource is true for a source that is connected and still in the hands of
// somebody who belongs to the library.
const liveSource = `binding.state = 'active' AND binding.authority_revision > 0
	AND binding.selection_generation > 0 AND binding.active_policy_id IS NOT NULL
	AND (binding.kind = 'local_readonly' AND EXISTS (
			SELECT FROM carlina.users AS creator
			JOIN carlina.library_memberships AS member ON member.user_id = creator.user_id
			WHERE creator.user_id = binding.created_by AND creator.state = 'active' AND member.library_id = binding.library_id
			  AND member.state = 'active' AND member.role IN ('owner', 'manager', 'contributor'))
		OR binding.kind = 'nextcloud_dav' AND EXISTS (
			SELECT FROM carlina.source_grants AS source_grant
			JOIN carlina.connector_accounts AS connector ON connector.connector_account_id = source_grant.connector_account_id
			JOIN carlina.users AS owner ON owner.user_id = connector.user_id
			JOIN carlina.library_memberships AS member ON member.user_id = owner.user_id AND member.library_id = source_grant.library_id
			WHERE source_grant.source_grant_id = binding.nextcloud_source_grant_id AND source_grant.library_id = binding.library_id
			  AND source_grant.state = 'active' AND connector.state = 'active' AND owner.state = 'active' AND member.state = 'active'
			  AND EXISTS (
				SELECT FROM carlina.connector_credentials AS credential
				WHERE credential.connector_account_id = connector.connector_account_id
				  AND credential.secret_kind = 'app_password' AND credential.state = 'active')))`

// approver joins somebody who may send photos of a library out of the house: an
// owner or a manager who is a member, being an administrator is not enough.
const approver = `carlina.library_memberships AS approver
	JOIN carlina.users AS person ON person.user_id = approver.user_id AND person.state = 'active'
	  AND approver.state = 'active' AND approver.role IN ('owner', 'manager')`

// approverOfSource is true if the approver may also decide about a source:
// folders on the server belong to the owner of the library, a Nextcloud to the
// person whose account it is.
const approverOfSource = `(binding.kind = 'local_readonly' AND approver.role = 'owner'
	OR binding.kind = 'nextcloud_dav' AND EXISTS (
		SELECT FROM carlina.source_grants AS source_grant
		JOIN carlina.connector_accounts AS connector ON connector.connector_account_id = source_grant.connector_account_id
		WHERE source_grant.source_grant_id = binding.nextcloud_source_grant_id AND connector.user_id = approver.user_id))`

// readPermissions returns what the model may have now, in one library or in all
// of them. This is the only place that decides it. A model in the house needs
// nothing but a library whose search is on, a model outside also needs an
// approval that nothing has overtaken.
func readPermissions(ctx context.Context, database querier, spaceID, libraryID string) (permissions, error) {
	rows, err := database.Query(ctx, `
		WITH library AS (
			SELECT setting.library_id, provider.requires_disclosure AS external
			FROM carlina.library_search AS setting
			JOIN carlina.users AS person ON person.user_id = setting.changed_by AND person.state = 'active'
			LEFT JOIN carlina.library_memberships AS member
			  ON member.library_id = setting.library_id AND member.user_id = person.user_id AND member.state = 'active'
			JOIN carlina.embedding_spaces AS space ON space.space_id = $1::uuid
			JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
			WHERE setting.enabled AND (person.system_role = 'admin' OR member.role IN ('owner', 'manager'))
			  AND ($2 = '' OR setting.library_id = NULLIF($2, '')::uuid)
		), approval AS (
			SELECT approval.*, approver.user_id, approver.role
			FROM carlina.search_approvals AS approval
			JOIN carlina.embedding_spaces AS space ON space.space_id = approval.space_id
			JOIN carlina.embedding_provider_profiles AS provider
			  ON provider.provider_id = space.provider_id AND provider.config_digest = approval.provider_config_digest
			JOIN (`+approver+`) ON approver.library_id = approval.library_id AND approver.user_id = approval.approved_by
			WHERE approval.space_id = $1::uuid
		)
		SELECT library.library_id::text, '', 0::bigint, 0::bigint, 0::bigint, ''
		FROM library
		WHERE NOT external OR EXISTS (
			SELECT FROM approval WHERE approval.library_id = library.library_id AND approval.source_binding_id IS NULL)
		UNION ALL
		SELECT library.library_id::text, binding.source_binding_id::text, binding.authority_revision, binding.selection_generation,
			COALESCE(rules.generation, 0), COALESCE(rules.active_policy_id::text, '')
		FROM library
		JOIN carlina.source_bindings AS binding ON binding.library_id = library.library_id
		LEFT JOIN carlina.source_processing_bindings AS rules
		  ON rules.source_binding_id = binding.source_binding_id AND rules.purpose = 'embedding'
		WHERE `+liveSource+` AND (NOT external OR EXISTS (
			SELECT FROM approval AS approver
			WHERE approver.library_id = library.library_id AND approver.source_binding_id = binding.source_binding_id
			  AND approver.authority_revision = binding.authority_revision
			  AND approver.selection_generation = binding.selection_generation
			  AND approver.processing_generation = COALESCE(rules.generation, 0)
			  AND `+approverOfSource+`))`, spaceID, libraryID)
	if err != nil {
		return nil, fmt.Errorf("read what a search model may have: %w", err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[permission])
	if err != nil {
		return nil, fmt.Errorf("read what a search model may have: %w", err)
	}
	return all, nil
}

// librariesToAllow counts the libraries with search whose photos the model may
// not have, or not all that were allowed once. Their search would lose photos if
// the model answered now.
func librariesToAllow(ctx context.Context, database querier, spaceID string, given permissions) (int, error) {
	rows, err := database.Query(ctx, `
		SELECT setting.library_id::text, approval.library_id IS NOT NULL, COALESCE(approval.source_binding_id::text, '')
		FROM carlina.library_search AS setting
		LEFT JOIN carlina.search_approvals AS approval ON approval.library_id = setting.library_id AND approval.space_id = $1::uuid
		  AND (approval.source_binding_id IS NULL OR EXISTS (
			SELECT FROM carlina.source_bindings AS binding
			WHERE binding.source_binding_id = approval.source_binding_id AND `+liveSource+`))
		WHERE setting.enabled`, spaceID)
	if err != nil {
		return 0, fmt.Errorf("look for libraries that have not allowed a search model: %w", err)
	}
	allowed, all := map[string]bool{}, map[string]bool{}
	for _, one := range given {
		allowed[one.LibraryID] = true
		all[one.LibraryID+one.SourceID] = true
	}
	missing := map[string]bool{}
	var libraryID, sourceID string
	var approved bool
	if _, err := pgx.ForEachRow(rows, []any{&libraryID, &approved, &sourceID}, func() error {
		if !allowed[libraryID] || approved && !all[libraryID+sourceID] {
			missing[libraryID] = true
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("look for libraries that have not allowed a search model: %w", err)
	}
	return len(missing), nil
}
