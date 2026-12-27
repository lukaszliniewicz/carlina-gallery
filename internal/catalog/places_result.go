package catalog

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
)

// TimelinePlacesResultInTransaction composes a resolved opaque Places result
// with normal Timeline filters. The fixed library scope cannot be widened and
// Folder/source context is intentionally excluded from v2.
func (catalog *BrowserCatalog) TimelinePlacesResultInTransaction(ctx context.Context, tx pgx.Tx, scope places.TimelineScope, options TimelineOptions) (TimelinePage, error) {
	if tx == nil || scope.ResultID == "" || scope.UserID == "" || len(scope.LibraryIDs) == 0 || scope.SelectorDigest == "" {
		return TimelinePage{}, ErrAccessDenied
	}
	if len(options.LibraryIDs) != 0 || options.SourceKind != "" || options.SourceID != "" || (options.Folder != "" && options.Folder != "/") || strings.EqualFold(strings.TrimSpace(options.Location), "absent") || options.Expression != nil || options.Filter.HasAnyPredicates() {
		return TimelinePage{}, ErrAccessDenied
	}
	options.LibraryIDs = append([]string(nil), scope.LibraryIDs...)
	if scope.Selector.Scalar != nil {
		options.Filter = *scope.Selector.Scalar
	} else if scope.Selector.Expression != nil {
		options.Expression = scope.Selector.Expression
	} else {
		return TimelinePage{}, ErrAccessDenied
	}
	options.Sort = scope.Selector.Sort
	// The private result join already proves a current releasable location.
	// Clear the public present predicate so Timeline does not repeat a second
	// per-asset asset_locations probe across the same frontier.
	options.Location = ""
	internal, err := NewTimelineInternalScope("places-result-v2", scope.ResultID, scope.SelectorDigest, scope.CursorDigest)
	if err != nil {
		return TimelinePage{}, fmt.Errorf("construct places result cursor scope: %w", err)
	}
	location, err := NewTimelineLocationResultScope(scope.ResultID)
	if err != nil {
		return TimelinePage{}, err
	}
	page, err := catalog.TimelineInTransactionWithLocationResult(ctx, tx, scope.UserID, options, internal, location)
	if err != nil {
		return TimelinePage{}, err
	}
	// A selector may omit presentation ordering, but Timeline resolves that
	// omission to its capture-newest default. Project only the closed effective
	// value; selector details and its digest remain private to the scope.
	page.Sort = scope.Selector.Sort
	if page.Sort == "" {
		page.Sort = timelineSortCaptureNewest
	}
	return page, nil
}
