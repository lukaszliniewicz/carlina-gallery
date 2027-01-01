package search

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// readPermissions returns what the model may have now, in one library or in all of
// them: photos of libraries whose search is on, as far as their folder rules and the
// consents for a provider outside the house allow it.
func readPermissions(ctx context.Context, database querier, spaceID, libraryID string) (consents.Parts, error) {
	var providerID string
	err := database.QueryRow(ctx, `SELECT provider_id::text FROM carlina.embedding_spaces WHERE space_id = $1::uuid`, spaceID).Scan(&providerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read whose model a search model is: %w", err)
	}
	return permissionsOf(ctx, database, providerID, libraryID)
}

// permissionsOf is readPermissions for a provider, whatever its models are.
func permissionsOf(ctx context.Context, database querier, providerID, libraryID string) (consents.Parts, error) {
	rows, _ := database.Query(ctx, `
		SELECT setting.library_id::text FROM carlina.library_search AS setting
		JOIN carlina.users AS person ON person.user_id = setting.changed_by AND person.state = 'active'
		LEFT JOIN carlina.library_memberships AS member
		  ON member.library_id = setting.library_id AND member.user_id = person.user_id AND member.state = 'active'
		WHERE setting.enabled AND (person.system_role = 'admin' OR member.role IN ('owner', 'manager'))
		  AND ($1 = '' OR setting.library_id = NULLIF($1, '')::uuid)`, libraryID)
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read which libraries a search model works for: %w", err)
	}
	return consents.Allowed(ctx, database, providerID, source.ProcessingEmbedding, libraries)
}

// librariesToAllow counts the libraries with search whose searches the model may not
// have, or not all photos that were allowed once. Their search would lose photos if the
// model answered now.
func librariesToAllow(ctx context.Context, database querier, spaceID string, allowed consents.Parts) (int, error) {
	var providerID string
	var libraries []string
	if err := database.QueryRow(ctx, `
		SELECT space.provider_id::text, ARRAY(SELECT library_id::text FROM carlina.library_search WHERE enabled)
		FROM carlina.embedding_spaces AS space WHERE space.space_id = $1::uuid`, spaceID).Scan(&providerID, &libraries); err != nil {
		return 0, fmt.Errorf("look for libraries that have not allowed a search model: %w", err)
	}
	given, err := consents.Given(ctx, database, providerID, libraries)
	if err != nil {
		return 0, err
	}
	searched, err := consents.ForSearches(ctx, database, providerID, libraries)
	if err != nil {
		return 0, err
	}
	all := map[string]bool{}
	for _, part := range allowed {
		all[part.LibraryID+part.SourceID] = true
	}
	missing := map[string]bool{}
	for _, library := range libraries {
		if !slices.Contains(searched, library) {
			missing[library] = true
		}
	}
	for _, part := range given {
		if !all[part.LibraryID+part.SourceID] {
			missing[part.LibraryID] = true
		}
	}
	return len(missing), nil
}
