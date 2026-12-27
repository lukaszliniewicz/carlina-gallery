package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type sourceOriginalAuthorizer interface {
	AuthorizeSourceOriginal(context.Context, string, string, string, catalog.ByteRange) (catalog.SourceOriginalAuthorization, bool, error)
}

func openGalleryOriginal(request *http.Request, dependencies Dependencies, session identity.Session,
	revisionID string, requestedRange catalog.ByteRange) (catalog.Delivery, error) {
	assetID := request.PathValue("assetID")
	if authorizer, ok := dependencies.Gallery.(sourceOriginalAuthorizer); ok {
		authorization, external, err := authorizer.AuthorizeSourceOriginal(request.Context(),
			session.User.ID, assetID, revisionID, requestedRange)
		if err != nil {
			return catalog.Delivery{}, err
		}
		if external {
			if dependencies.Sources == nil || dependencies.Identity == nil {
				return catalog.Delivery{}, catalog.ErrNotFound
			}
			original, err := dependencies.Sources.OpenOriginal(request.Context(), session,
				authorization.SourceID, authorization.ObjectID, source.OriginalRequest{
					Method: request.Method, Range: request.Header.Get("Range"),
				})
			if err != nil {
				// Provider paths, responses and credentials never enter gallery logs.
				if errors.Is(err, source.ErrNotFound) || errors.Is(err, source.ErrForbidden) ||
					errors.Is(err, source.ErrChanged) || errors.Is(err, source.ErrConflict) {
					return catalog.Delivery{}, catalog.ErrNotFound
				}
				return catalog.Delivery{}, fmt.Errorf("authorized source original could not be opened")
			}
			delivery := authorization.Delivery
			valid := original.Body != nil && original.ETag == authorization.ETag &&
				original.Name == delivery.Filename && original.MediaType == delivery.MediaType &&
				original.TotalLength == delivery.Bytes && original.ContentLength == delivery.Length &&
				sameSourceOriginalTime(original.ModifiedAt, authorization.SourceModifiedAt)
			if requestedRange.Present {
				valid = valid && original.StatusCode == http.StatusPartialContent && original.ContentRange ==
					fmt.Sprintf("bytes %d-%d/%d", delivery.Offset, delivery.Offset+delivery.Length-1, delivery.Bytes)
			} else {
				valid = valid && original.StatusCode == http.StatusOK && original.ContentRange == ""
			}
			// Do not hold catalog transactions across network work. Recheck the
			// exact revision and live authority before any response headers/bytes.
			current, stillExternal, recheckErr := authorizer.AuthorizeSourceOriginal(request.Context(),
				session.User.ID, assetID, authorization.RevisionID, requestedRange)
			valid = valid && recheckErr == nil && stillExternal && current.SourceID == authorization.SourceID &&
				current.ObjectID == authorization.ObjectID && current.ETag == authorization.ETag &&
				current.Delivery.SHA256 == delivery.SHA256 && current.Delivery.Bytes == delivery.Bytes &&
				current.Delivery.Filename == delivery.Filename && current.Delivery.MediaType == delivery.MediaType &&
				sameSourceOriginalTime(current.SourceModifiedAt, authorization.SourceModifiedAt)
			// Opening a remote original can outlast the browser's live session.
			// Re-resolve this request's cookie before releasing any source bytes.
			currentSession, sessionErr := resolveOptionalSession(request, dependencies)
			valid = valid && sessionErr == nil && currentSession.ID == session.ID &&
				currentSession.User.ID == session.User.ID
			if !valid {
				if original.Body != nil {
					_ = original.Body.Close()
				}
				return catalog.Delivery{}, catalog.ErrNotFound
			}
			delivery.Reader = original.Body
			return delivery, nil
		}
	}
	if revisionID != "" {
		return dependencies.Gallery.OpenOriginalRevision(request.Context(), session.User.ID, assetID, revisionID, requestedRange)
	}
	return dependencies.Gallery.OpenOriginal(request.Context(), session.User.ID, assetID, requestedRange)
}

func sameSourceOriginalTime(first, second *time.Time) bool {
	if first == nil || second == nil {
		return first == nil && second == nil
	}
	return first.Equal(*second)
}
