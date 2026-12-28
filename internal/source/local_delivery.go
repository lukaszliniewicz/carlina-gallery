package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// openLocalOriginal opens a file of the inventory if it is still the one that
// was listed. The body ends early if the file changes on the way.
func (coordinator *Coordinator) openLocalOriginal(target originalTarget, method, normalizedRange string) (Original, error) {
	file, err := coordinator.localRoots.openFile(target.RootReference, target.FolderPath, target.Path, target.ETag)
	if err != nil {
		return Original{}, localDeliveryError(err)
	}
	return localOriginalAnswer(target, file, method, normalizedRange)
}

// localOriginalAnswer answers with an open local file under the identity that
// the source knows.
func localOriginalAnswer(target originalTarget, file *localFile, method, normalizedRange string) (Original, error) {
	original := Original{
		ObjectID: target.ObjectID, Name: target.Name, MediaType: target.MediaType,
		StatusCode: http.StatusOK, ContentLength: target.Bytes, TotalLength: target.Bytes,
		ETag: target.ETag, ModifiedAt: target.ModifiedAt, Body: file,
	}
	if method == http.MethodHead {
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
		return fmt.Errorf("%w: %w", ErrRemote, err)
	}
}
