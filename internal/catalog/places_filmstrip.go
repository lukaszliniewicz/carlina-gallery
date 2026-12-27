package catalog

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

// FilmstripItemsInTransaction hydrates a Places-proven current-revision
// frontier through the ordinary catalog projection. Places owns selection and
// ordering; catalog owns the final membership, revision, readiness, source,
// and preview checks. The API composes both services in one snapshot.
func (catalog *BrowserCatalog) FilmstripItemsInTransaction(ctx context.Context, tx pgx.Tx, actorUserID string, members []places.FilmstripMember) ([]TimelineItem, error) {
	sources := make([]TimelineItemSource, len(members))
	for index, member := range members {
		sources[index] = TimelineItemSource{AssetID: member.AssetID, RevisionID: member.RevisionID, LibraryID: member.LibraryID}
	}
	return LoadCurrentTimelineItems(ctx, tx, actorUserID, sources)
}
