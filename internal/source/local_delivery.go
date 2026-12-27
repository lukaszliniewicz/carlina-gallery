package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// openLocalOriginal opens a file of the inventory if it is still the one that
// was listed. The body ends early if the file changes on the way.
func (coordinator *Coordinator) openLocalOriginal(ctx context.Context, session identity.Session, bindingID,
	objectID string, input OriginalRequest,
) (Original, error) {
	target, err := coordinator.repository.resolveLocalOriginal(ctx, session, bindingID, objectID)
	if err != nil {
		return Original{}, err
	}
	if target.Bytes < 1 || target.ETag == "" || !imageformat.IsCanonicalMediaType(target.MediaType) {
		return Original{}, ErrConflict
	}
	largest, err := coordinator.largestFile(ctx)
	if err != nil {
		return Original{}, err
	}
	if target.Bytes > largest {
		return Original{}, ErrTooLarge
	}
	normalizedRange, err := normalizeByteRange(input.Range, target.Bytes)
	if err != nil {
		return Original{}, err
	}
	input.IfRange = strings.TrimSpace(input.IfRange)
	if len(input.IfRange) > 1024 || strings.ContainsAny(input.IfRange, "\r\n") {
		return Original{}, ErrInvalidInput
	}
	if input.IfRange != "" && input.IfRange != target.ETag {
		normalizedRange = ""
	}
	file, err := coordinator.localRoots.openFile(target.RootID, target.FolderPath, target.Path,
		localPin{ETag: target.ETag, Size: target.Bytes, ModifiedAt: target.ModifiedAt})
	if err != nil {
		return Original{}, localDeliveryError(err)
	}
	original := Original{
		ObjectID: target.ObjectID, Name: target.Name, MediaType: target.MediaType,
		StatusCode: http.StatusOK, ContentLength: target.Bytes, TotalLength: target.Bytes,
		ETag: target.ETag, ModifiedAt: target.ModifiedAt, Body: file,
	}
	if input.Method == http.MethodHead {
		_ = file.Close()
		original.Body = http.NoBody
		return original, nil
	}
	if normalizedRange != "" {
		start, end, err := localRangeBounds(normalizedRange)
		if err == nil {
			err = file.section(start, end-start+1)
		}
		if err != nil {
			_ = file.Close()
			return Original{}, localDeliveryError(err)
		}
		original.StatusCode, original.ContentLength = http.StatusPartialContent, end-start+1
		original.ContentRange = fmt.Sprintf("bytes %d-%d/%d", start, end, target.Bytes)
	}
	return original, nil
}

func localRangeBounds(value string) (int64, int64, error) {
	parts := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(parts) != 2 {
		return 0, 0, ErrInvalidRange
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, err
	}
	end, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || start < 0 || end < start {
		return 0, 0, ErrInvalidRange
	}
	return start, end, nil
}

func localDeliveryError(err error) error {
	switch {
	case errors.Is(err, ErrChanged):
		return ErrChanged
	case errors.Is(err, ErrTooLarge):
		return ErrTooLarge
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrLocalPath), errors.Is(err, ErrLocalUnsafe),
		errors.Is(err, ErrLocalUnsupported):
		return ErrNotFound
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		return fmt.Errorf("%w: local source delivery failed", ErrRemote)
	}
}

func (coordinator *Coordinator) openLocalMaterialization(ctx context.Context, lease jobs.Lease,
	materializationID string,
) (MaterializationOriginal, error) {
	target, err := coordinator.repository.loadLocalMaterializationTarget(ctx, lease, materializationID)
	if err != nil {
		return MaterializationOriginal{}, err
	}
	if coordinator.sourceInputAdmission != nil {
		if err := coordinator.sourceInputAdmission.Admit(ctx, lease, target.BackendKey, target.Bytes); err != nil {
			return MaterializationOriginal{}, err
		}
	}
	return coordinator.openLocalMaterializationTarget(ctx, target)
}

// openLocalMaterializationTarget opens the file of an import that is already
// authorised. Reading fails if the file changes on the way.
func (coordinator *Coordinator) openLocalMaterializationTarget(ctx context.Context,
	target materializationTarget,
) (MaterializationOriginal, error) {
	if target.Bytes < 1 || target.ETag == "" || !materializableMediaType(target.MediaType) {
		return MaterializationOriginal{}, ErrConflict
	}
	if largest, err := coordinator.largestFile(ctx); err != nil {
		return MaterializationOriginal{}, err
	} else if target.Bytes > largest {
		return MaterializationOriginal{}, ErrTooLarge
	}
	file, err := coordinator.localRoots.openFile(target.RootID, target.FolderPath, target.Path,
		localPin{ETag: target.ETag, Size: target.Bytes, ModifiedAt: target.ModifiedAt})
	if err != nil {
		return MaterializationOriginal{}, localDeliveryError(err)
	}
	return MaterializationOriginal{
		MaterializationID: target.MaterializationID, SourceObjectID: target.SourceObjectID,
		AssetID: target.AssetID, LibraryID: target.LibraryID, BackendKey: target.BackendKey,
		Name: target.Name, MediaType: target.MediaType, Version: target.Version, Bytes: target.Bytes,
		Body: file,
	}, nil
}
