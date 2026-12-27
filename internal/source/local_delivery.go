package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// localOriginalSpoolGovernor keeps Carlina-owned local-source copies within
// a small, observable process budget. A reservation covers the entire time a
// verified spool remains readable by HTTP, not merely the copy: otherwise a
// slow client could accumulate unbounded unlinked files.
type localOriginalSpoolGovernor struct {
	mu       sync.Mutex
	changed  chan struct{}
	active   int
	reserved int64
	maximum  int
}

func newLocalOriginalSpoolGovernor(maximum int) *localOriginalSpoolGovernor {
	return &localOriginalSpoolGovernor{changed: make(chan struct{}), maximum: maximum}
}

// reserve waits until the copies, this one included, fit in capacity bytes.
func (governor *localOriginalSpoolGovernor) reserve(ctx context.Context, bytes, capacity int64) (func(), error) {
	if governor == nil {
		return func() {}, nil
	}
	if bytes < 1 || bytes > capacity {
		return nil, ErrTooLarge
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		governor.mu.Lock()
		if governor.active < governor.maximum && governor.reserved <= capacity-bytes {
			governor.active++
			governor.reserved += bytes
			governor.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					governor.mu.Lock()
					governor.active--
					governor.reserved -= bytes
					close(governor.changed)
					governor.changed = make(chan struct{})
					governor.mu.Unlock()
				})
			}, nil
		}
		changed := governor.changed
		governor.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// localOriginalSpool is an unlinked managed file that releases exactly one
// governor reservation when HTTP closes its response body.
type localOriginalSpool struct {
	*os.File
	release func()
	once    sync.Once
}

func (spool *localOriginalSpool) Close() error {
	if spool == nil {
		return nil
	}
	var closeErr error
	spool.once.Do(func() {
		if spool.File != nil {
			closeErr = spool.File.Close()
		}
		if spool.release != nil {
			spool.release()
		}
	})
	return closeErr
}

// openLocalOriginal opens only the statx-pinned file represented by the
// active inventory row. The root ID and fingerprint originate in the binding;
// no request or queued job can choose a host path.
func (coordinator *Coordinator) openLocalOriginal(ctx context.Context, session identity.Session, bindingID,
	objectID string, input OriginalRequest,
) (Original, error) {
	target, err := coordinator.repository.resolveLocalOriginal(ctx, session, bindingID, objectID)
	if err != nil {
		return Original{}, err
	}
	if target.Bytes < 1 || !validLocalOpaqueETag(target.ETag) || !imageformat.IsCanonicalMediaType(target.MediaType) {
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
	if err := ctx.Err(); err != nil {
		return Original{}, err
	}
	if coordinator.localRoots == nil {
		return Original{}, ErrNotFound
	}
	// Apply the generic source delivery timeout before opening a descriptor or
	// creating a managed spool. Local roots never block on a network request,
	// but hashing/copying a large regular file must still have a caller-visible
	// deadline and must stop before it commits HTTP headers.
	deliveryContext, cancelDelivery := context.WithTimeout(ctx, coordinator.originalTimeout)
	defer cancelDelivery()
	root, ok := coordinator.localRoots.Root(target.RootID)
	if !ok || root.Fingerprint != target.RootFingerprint {
		return Original{}, ErrNotFound
	}
	reader := localBindingReader{roots: coordinator.localRoots, rootID: target.RootID}
	release, err := coordinator.reserveLocalOriginalSpool(deliveryContext, target.Bytes, largest)
	if err != nil {
		return Original{}, localDeliveryError(err)
	}
	reserved := true
	defer func() {
		if reserved {
			release()
		}
	}()
	response, err := reader.Open(deliveryContext, pinnedReadRequest{Method: input.Method, Path: target.Path,
		ExternalID: target.ExternalID, ExpectedETag: target.ETag, ExpectedBytes: target.Bytes})
	if err != nil {
		return Original{}, localDeliveryError(err)
	}
	if response.ExternalID != target.ExternalID || response.ETag != target.ETag || response.Bytes != target.Bytes {
		_ = response.Body.Close()
		return Original{}, ErrChanged
	}

	// A descriptor may be replaced or changed after it was opened.  Unlike the
	// cache worker, HTTP cannot retract bytes after it commits headers, so copy
	// the exact bounded descriptor into Carlina-owned storage and validate
	// Close before exposing even an ETag or Content-Range.
	spooledFile, err := coordinator.spoolVerifiedLocalOriginal(deliveryContext, response.Body, target.Bytes, target.ETag)
	if err != nil {
		return Original{}, localDeliveryError(err)
	}
	spooled := &localOriginalSpool{File: spooledFile, release: release}
	reserved = false
	if input.Method == http.MethodHead {
		if err := spooled.Close(); err != nil {
			return Original{}, localDeliveryError(err)
		}
		return Original{
			ObjectID: target.ObjectID, Name: target.Name, MediaType: target.MediaType,
			StatusCode: http.StatusOK, ContentLength: target.Bytes, TotalLength: target.Bytes,
			ETag: target.ETag, ModifiedAt: target.ModifiedAt, Body: io.NopCloser(bytes.NewReader(nil)),
		}, nil
	}

	status, contentLength, contentRange := http.StatusOK, target.Bytes, ""
	if normalizedRange != "" {
		start, end, err := localRangeBounds(normalizedRange)
		if err != nil {
			_ = spooled.Close()
			return Original{}, ErrConflict
		}
		if _, err := spooled.Seek(start, io.SeekStart); err != nil {
			_ = spooled.Close()
			return Original{}, localDeliveryError(err)
		}
		status, contentLength = http.StatusPartialContent, end-start+1
		contentRange = fmt.Sprintf("bytes %d-%d/%d", start, end, target.Bytes)
		return Original{
			ObjectID: target.ObjectID, Name: target.Name, MediaType: target.MediaType,
			StatusCode: status, ContentLength: contentLength, TotalLength: target.Bytes,
			ContentRange: contentRange, ETag: target.ETag, ModifiedAt: target.ModifiedAt,
			Body: &limitedLocalReadCloser{ReadCloser: spooled, reader: io.LimitReader(spooled, contentLength)},
		}, nil
	}
	return Original{
		ObjectID: target.ObjectID, Name: target.Name, MediaType: target.MediaType,
		StatusCode: status, ContentLength: contentLength, TotalLength: target.Bytes,
		ContentRange: contentRange, ETag: target.ETag, ModifiedAt: target.ModifiedAt, Body: spooled,
	}, nil
}

func (coordinator *Coordinator) reserveLocalOriginalSpool(ctx context.Context, bytes, capacity int64) (func(), error) {
	if coordinator == nil || coordinator.localOriginalSpools == nil {
		return nil, ErrConflict
	}
	return coordinator.localOriginalSpools.reserve(ctx, bytes, capacity)
}

func (coordinator *Coordinator) spoolVerifiedLocalOriginal(ctx context.Context, source io.ReadCloser,
	expectedBytes int64, expectedETag string,
) (*os.File, error) {
	if source == nil || expectedBytes < 1 || strings.TrimSpace(coordinator.localOriginalSpoolDirectory) == "" {
		if source != nil {
			_ = source.Close()
		}
		return nil, ErrConflict
	}
	if err := ctx.Err(); err != nil {
		_ = source.Close()
		return nil, err
	}
	if strings.TrimSpace(expectedETag) != "" && !validLocalOpaqueETag(expectedETag) {
		_ = source.Close()
		return nil, ErrChanged
	}
	// The delivery context is installed by openLocalOriginal before this point.
	// Keep the helper defensive for focused callers and fail before temp-file
	// creation when that deadline/cancellation has already fired.
	if err := ctx.Err(); err != nil {
		_ = source.Close()
		return nil, err
	}
	temporary, err := os.CreateTemp(coordinator.localOriginalSpoolDirectory, ".carlina-source-original-")
	if err != nil {
		_ = source.Close()
		return nil, fmt.Errorf("create verified local source spool: %w", err)
	}
	name := temporary.Name()
	cleanup := func() {
		_ = temporary.Close()
		_ = os.Remove(name)
	}
	if err := temporary.Chmod(0o600); err != nil {
		_ = source.Close()
		cleanup()
		return nil, fmt.Errorf("secure verified local source spool: %w", err)
	}
	// A separately read (never staged) extra byte proves that the object is
	// still exactly its discovered length. The managed spool therefore never
	// exceeds the governor's exact aggregate reservation.
	// The loop checks the delivery context between every bounded read/write;
	// confined regular files cannot block indefinitely on a device or FIFO.
	written, copyErr := copyVerifiedLocalSpool(ctx, temporary, source, expectedBytes)
	closeErr := source.Close()
	if copyErr != nil || closeErr != nil || written != expectedBytes {
		cleanup()
		if copyErr != nil {
			return nil, copyErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		return nil, ErrChanged
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return nil, err
	}
	if _, err := temporary.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, fmt.Errorf("rewind verified local source spool: %w", err)
	}
	// The descriptor remains usable after unlink on supported Unix platforms;
	// no verified private-media copy is left visible in the managed directory.
	if err := os.Remove(name); err != nil {
		cleanup()
		return nil, fmt.Errorf("unlink verified local source spool: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = temporary.Close()
		return nil, err
	}
	return temporary, nil
}

func copyVerifiedLocalSpool(ctx context.Context, destination io.Writer, source io.Reader, expectedBytes int64) (int64, error) {
	if destination == nil || source == nil || expectedBytes < 1 {
		return 0, ErrConflict
	}
	buffer := make([]byte, 128<<10)
	var written int64
	for written < expectedBytes {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		limit := int64(len(buffer))
		if remaining := expectedBytes - written; remaining < limit {
			limit = remaining
		}
		count, readErr := source.Read(buffer[:limit])
		if count > 0 {
			if err := ctx.Err(); err != nil {
				return written, err
			}
			writtenCount, writeErr := destination.Write(buffer[:count])
			written += int64(writtenCount)
			if writeErr != nil {
				return written, writeErr
			}
			if writtenCount != count {
				return written, io.ErrShortWrite
			}
		}
		if errors.Is(readErr, io.EOF) {
			if err := ctx.Err(); err != nil {
				return written, err
			}
			return written, nil
		}
		if readErr != nil {
			return written, readErr
		}
		if count == 0 {
			return written, io.ErrNoProgress
		}
	}
	if err := ctx.Err(); err != nil {
		return written, err
	}
	var extra [1]byte
	count, readErr := source.Read(extra[:])
	if err := ctx.Err(); err != nil {
		return written, err
	}
	if count > 0 {
		return written + int64(count), nil
	}
	if errors.Is(readErr, io.EOF) {
		return written, nil
	}
	if readErr != nil {
		return written, readErr
	}
	return written, io.ErrNoProgress
}

type limitedLocalReadCloser struct {
	io.ReadCloser
	reader io.Reader
}

func (reader *limitedLocalReadCloser) Read(buffer []byte) (int, error) {
	return reader.reader.Read(buffer)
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

// openLocalMaterializationTarget opens the exact descriptor represented by
// an already-authorized local source materialization target.
func (coordinator *Coordinator) openLocalMaterializationTarget(ctx context.Context,
	target materializationTarget,
) (MaterializationOriginal, error) {
	if target.Bytes < 1 || !validLocalOpaqueETag(target.ETag) || !materializableMediaType(target.MediaType) {
		return MaterializationOriginal{}, ErrConflict
	}
	if largest, err := coordinator.largestFile(ctx); err != nil {
		return MaterializationOriginal{}, err
	} else if target.Bytes > largest {
		return MaterializationOriginal{}, ErrTooLarge
	}
	if coordinator.localRoots == nil {
		return MaterializationOriginal{}, ErrNotFound
	}
	root, ok := coordinator.localRoots.Root(target.RootID)
	if !ok || root.Fingerprint != target.RootFingerprint {
		return MaterializationOriginal{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return MaterializationOriginal{}, err
	}
	reader := localBindingReader{roots: coordinator.localRoots, rootID: target.RootID}
	response, err := reader.Open(ctx, pinnedReadRequest{Method: http.MethodGet, Path: target.Path,
		ExternalID: target.ExternalID, ExpectedETag: target.ETag, ExpectedBytes: target.Bytes})
	if err != nil {
		return MaterializationOriginal{}, localDeliveryError(err)
	}
	if response.ExternalID != target.ExternalID || response.ETag != target.ETag || response.Bytes != target.Bytes {
		_ = response.Body.Close()
		return MaterializationOriginal{}, ErrChanged
	}
	return MaterializationOriginal{
		MaterializationID: target.MaterializationID, SourceObjectID: target.SourceObjectID,
		AssetID: target.AssetID, LibraryID: target.LibraryID, BackendKey: target.BackendKey,
		Name: target.Name, MediaType: target.MediaType, ETag: target.ETag, Bytes: target.Bytes,
		SourceModifiedAt: target.ModifiedAt, Body: response.Body,
	}, nil
}
