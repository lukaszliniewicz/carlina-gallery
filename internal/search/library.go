package search

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

// LibrarySearch is what the people who manage a library see of its search.
type LibrarySearch struct {
	Enabled bool `json:"enabled"`
	// Paused means that the person who switched search on no longer manages the
	// library. New photos wait until somebody else switches it on.
	Paused bool `json:"paused"`
	// Models holds the model that answers searches, and after it the one that is
	// to replace it.
	Models []LibraryModel `json:"models"`
}

type LibraryModel struct {
	SpaceID  string `json:"space_id"`
	Name     string `json:"name"`
	External bool   `json:"external"`
	Works    bool   `json:"works"`
	Progress
	// Approvals is what an external model may have, the uploaded photos first.
	Approvals []Approval `json:"approvals"`
}

// Progress counts photos. A photo whose preview cannot be made is in none of the
// numbers.
type Progress struct {
	Ready   int `json:"ready"`
	Waiting int `json:"waiting"`
	Failed  int `json:"failed"`
}

// Approval is the answer to whether an external model may have the uploaded
// photos of a library, or those of a source.
type Approval struct {
	SourceID string `json:"source_id"` // empty for uploaded photos
	Allowed  bool   `json:"allowed"`
	// Outdated means that it was allowed, but the provider, the source or its
	// folders have changed since.
	Outdated bool `json:"outdated"`
	// Yours says whether the person who asks can decide about it.
	Yours bool `json:"yours"`
}

// Actor is a signed-in person who changes the search of a library.
type Actor struct {
	UserID    string
	RequestID string
}

// visibilityCheckLimit is up to how many waiting photos are counted without
// those whose source is withdrawn. For a whole library that would take seconds.
const visibilityCheckLimit = 5000

// maximumApprovedSources limits one approval.
const maximumApprovedSources = 256

// Library returns the search settings of a library and how far the models are.
func (repository *Repository) Library(ctx context.Context, userID, libraryID string) (LibrarySearch, error) {
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(libraryID) {
		return LibrarySearch{}, ErrInvalidInput
	}
	var result LibrarySearch
	err := pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		if err := authorizeLibraryManagement(ctx, transaction, userID, libraryID); err != nil {
			return err
		}
		err := transaction.QueryRow(ctx, `
			SELECT setting.enabled, setting.enabled AND NOT EXISTS (
				SELECT FROM carlina.users AS person
				LEFT JOIN carlina.library_memberships AS member
				  ON member.user_id = person.user_id AND member.library_id = setting.library_id AND member.state = 'active'
				WHERE person.user_id = setting.changed_by AND person.state = 'active'
				  AND (person.system_role = 'admin' OR member.role IN ('owner', 'manager')))
			FROM carlina.library_search AS setting WHERE setting.library_id = $1::uuid`, libraryID).Scan(&result.Enabled, &result.Paused)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("read the search settings of a library: %w", err)
		}
		spaces, err := modelsInUse(ctx, transaction)
		if err != nil {
			return err
		}
		result.Models = make([]LibraryModel, len(spaces))
		for index, space := range spaces {
			model := LibraryModel{SpaceID: space.ID, Name: space.ProviderName, External: space.External, Works: space.State == "active", Approvals: []Approval{}}
			allowed, err := readPermissions(ctx, transaction, space.ID, libraryID)
			if err != nil {
				return err
			}
			if result.Enabled {
				if model.Progress, err = progress(ctx, transaction, space.ID, libraryID, allowed); err != nil {
					return err
				}
			}
			if space.External {
				if model.Approvals, err = readApprovals(ctx, transaction, space.ID, libraryID, userID, allowed); err != nil {
					return err
				}
			}
			result.Models[index] = model
		}
		return nil
	})
	return result, err
}

// progress counts the photos of one library, or of all that have search.
func progress(ctx context.Context, database querier, spaceID, libraryID string, allowed permissions) (Progress, error) {
	uploads, sources := allowed.lists()
	const inLibrary = `library_id IN (SELECT library_id FROM carlina.library_search WHERE enabled AND ($4 = '' OR library_id = NULLIF($4, '')::uuid))`
	const waiting = unknownPhoto + ` AND ` + notGivenUp + ` AND (picture.preview_id IS NOT NULL OR NOT ` + previews.FailedSQL + `)`
	var result Progress
	err := database.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE vector.embedding IS NOT NULL),
			count(*) FILTER (WHERE `+waiting+`),
			count(*) FILTER (WHERE `+unknownPhoto+` AND NOT `+notGivenUp+`)`+photosOfModel+` AND asset.`+inLibrary,
		spaceID, uploads, sources, libraryID).Scan(&result.Ready, &result.Waiting, &result.Failed)
	if err == nil && result.Waiting > 0 && result.Waiting <= visibilityCheckLimit {
		err = database.QueryRow(ctx, `
			SELECT count(*) FROM (SELECT asset.asset_id, asset.library_id, revision.blob_id`+photosOfModel+` AND asset.`+inLibrary+` AND `+waiting+`) AS asset
			WHERE `+visible, spaceID, uploads, sources, libraryID).Scan(&result.Waiting)
	}
	if err != nil {
		return Progress{}, fmt.Errorf("count the photos that a search model knows: %w", err)
	}
	return result, nil
}

func readApprovals(ctx context.Context, database querier, spaceID, libraryID, userID string, allowed permissions) ([]Approval, error) {
	rows, err := database.Query(ctx, `
		WITH approver AS (
			SELECT approver.user_id, approver.role FROM `+approver+` WHERE approver.library_id = $2::uuid AND approver.user_id = $3::uuid
		)
		SELECT '' AS source_id, false, approval.library_id IS NOT NULL, EXISTS (SELECT FROM approver), timestamptz '-infinity' AS added
		FROM (VALUES (1)) AS uploads
		LEFT JOIN carlina.search_approvals AS approval
		  ON approval.library_id = $2::uuid AND approval.space_id = $1::uuid AND approval.source_binding_id IS NULL
		UNION ALL
		SELECT binding.source_binding_id::text, false, approval.library_id IS NOT NULL,
			EXISTS (SELECT FROM approver WHERE `+approverOfSource+`), binding.created_at
		FROM carlina.source_bindings AS binding
		LEFT JOIN carlina.search_approvals AS approval
		  ON approval.library_id = binding.library_id AND approval.space_id = $1::uuid AND approval.source_binding_id = binding.source_binding_id
		WHERE binding.library_id = $2::uuid AND `+liveSource+`
		ORDER BY added, source_id`, spaceID, libraryID, userID)
	if err != nil {
		return nil, fmt.Errorf("read what a library allows a search model: %w", err)
	}
	approvals := []Approval{}
	var approval Approval
	if _, err := pgx.ForEachRow(rows, []any{&approval.SourceID, &approval.Allowed, &approval.Outdated, &approval.Yours, nil}, func() error {
		approval.Allowed = slices.ContainsFunc(allowed, func(one permission) bool { return one.SourceID == approval.SourceID })
		approval.Outdated = approval.Outdated && !approval.Allowed
		approvals = append(approvals, approval)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read what a library allows a search model: %w", err)
	}
	return approvals, nil
}

// SetLibrary switches search on or off for a library. Its vectors stay, so
// switching it on again costs nothing.
func (repository *Repository) SetLibrary(ctx context.Context, actor Actor, libraryID string, enabled bool) error {
	return repository.changeLibrary(ctx, actor, libraryID, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.library_search SET enabled = $2, changed_by = $3::uuid, changed_at = clock_timestamp()
			WHERE library_id = $1::uuid`, libraryID, enabled, actor.UserID); err != nil {
			return fmt.Errorf("switch search of a library: %w", err)
		}
		return insertAudit(ctx, transaction, actor.UserID, libraryID, "search.library_changed", "library", libraryID, actor.RequestID,
			map[string]any{"enabled": enabled})
	})
}

// Allow replaces what the actor lets an external model have: the uploaded photos
// and those of some sources. Sources that others decide about are left alone.
func (repository *Repository) Allow(ctx context.Context, actor Actor, libraryID, spaceID string, uploaded bool, sourceIDs []string) error {
	if !uuidPattern.MatchString(spaceID) || len(sourceIDs) > maximumApprovedSources ||
		slices.ContainsFunc(sourceIDs, func(id string) bool { return !uuidPattern.MatchString(id) }) {
		return ErrInvalidInput
	}
	return repository.changeLibrary(ctx, actor, libraryID, func(transaction pgx.Tx) error {
		// The sources come before the provider, as for the worker.
		if _, err := transaction.Exec(ctx, `
			SELECT FROM carlina.source_bindings WHERE library_id = $1::uuid ORDER BY source_binding_id FOR SHARE`, libraryID); err != nil {
			return fmt.Errorf("lock the sources of a library: %w", err)
		}
		models, err := modelsInUse(ctx, transaction)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(models, func(model Space) bool { return model.ID == spaceID && model.External }) {
			return ErrConflict
		}
		current, err := readApprovals(ctx, transaction, spaceID, libraryID, actor.UserID, nil)
		if err != nil {
			return err
		}
		mine := []string{}
		for _, one := range current {
			if one.Yours && one.SourceID != "" {
				mine = append(mine, one.SourceID)
			}
		}
		if !current[0].Yours || slices.ContainsFunc(sourceIDs, func(id string) bool { return !slices.Contains(mine, id) }) {
			return ErrForbidden
		}
		if _, err := transaction.Exec(ctx, `
			DELETE FROM carlina.search_approvals AS approval
			WHERE library_id = $1::uuid AND space_id = $2::uuid AND (source_binding_id IS NULL OR source_binding_id = ANY($3::uuid[])
				OR NOT EXISTS (SELECT FROM carlina.source_bindings AS binding
					WHERE binding.source_binding_id = approval.source_binding_id AND `+liveSource+`))`, libraryID, spaceID, mine); err != nil {
			return fmt.Errorf("replace what a library allows a search model: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.search_approvals (library_id, space_id, source_binding_id, provider_config_digest,
				authority_revision, selection_generation, processing_generation, approved_by)
			SELECT $1::uuid, space.space_id, allowed.source_binding_id, provider.config_digest,
				allowed.authority_revision, allowed.selection_generation, allowed.processing_generation, $5::uuid
			FROM carlina.embedding_spaces AS space
			JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_id = space.provider_id
			CROSS JOIN (
				SELECT NULL::uuid AS source_binding_id, 0::bigint AS authority_revision, 0::bigint AS selection_generation, 0::bigint AS processing_generation
				WHERE $3::boolean
				UNION ALL
				SELECT binding.source_binding_id, binding.authority_revision, binding.selection_generation, COALESCE(rules.generation, 0)
				FROM carlina.source_bindings AS binding
				LEFT JOIN carlina.source_processing_bindings AS rules
				  ON rules.source_binding_id = binding.source_binding_id AND rules.purpose = 'embedding'
				WHERE binding.source_binding_id = ANY($4::uuid[])
			) AS allowed
			WHERE space.space_id = $2::uuid`, libraryID, spaceID, uploaded, sourceIDs, actor.UserID); err != nil {
			return fmt.Errorf("save what a library allows a search model: %w", err)
		}
		return insertAudit(ctx, transaction, actor.UserID, libraryID, "search.external_model_allowed", "search_model", spaceID, actor.RequestID,
			map[string]any{"uploaded": uploaded, "sources": len(sourceIDs)})
	})
}

// RetryFailed gives the photos of a library that the models gave up on another
// chance.
func (repository *Repository) RetryFailed(ctx context.Context, actor Actor, libraryID string) error {
	return repository.changeLibrary(ctx, actor, libraryID, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.photo_vectors AS vector SET attempts = 0, retry_at = clock_timestamp()
			FROM carlina.assets AS asset
			WHERE asset.library_id = $1::uuid AND vector.revision_id = asset.current_revision_id
			  AND vector.failure IS NOT NULL AND vector.retry_at IS NULL`, libraryID); err != nil {
			return fmt.Errorf("try failed photos of a library again: %w", err)
		}
		return nil
	})
}

// changeLibrary checks the actor and locks the settings of the library. The
// worker waits for that before it sends or stores anything of the library.
func (repository *Repository) changeLibrary(ctx context.Context, actor Actor, libraryID string, change func(pgx.Tx) error) error {
	if !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(libraryID) || len(actor.RequestID) > 128 {
		return ErrInvalidInput
	}
	return pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(ctx, `SELECT FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
			return fmt.Errorf("lock the search models: %w", err)
		}
		if err := authorizeLibraryManagement(ctx, transaction, actor.UserID, libraryID); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.library_search (library_id, enabled, changed_by) VALUES ($1::uuid, false, $2::uuid)
			ON CONFLICT (library_id) DO NOTHING`, libraryID, actor.UserID); err != nil {
			return fmt.Errorf("prepare the search settings of a library: %w", err)
		}
		if _, err := transaction.Exec(ctx, `
			SELECT FROM carlina.library_search WHERE library_id = $1::uuid FOR UPDATE`, libraryID); err != nil {
			return fmt.Errorf("lock the search settings of a library: %w", err)
		}
		return change(transaction)
	})
}
