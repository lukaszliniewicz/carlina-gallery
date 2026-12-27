package catalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// SourceInputOptions bounds aggregate temporary bytes as well as each source.
// The budget is registered durably on first use; a conflicting configuration
// requires a deliberate current-version development rebuild.
type SourceInputOptions struct {
	MaximumBytes int64
	BudgetBytes  int64
	ObjectLimit  int
	IdleSeconds  int
}

// SourceInputMaterializer owns temporary acquisition and cleanup. Durable
// content witnesses are published independently of reservation-specific bytes.
type SourceInputMaterializer struct {
	repository *Repository
	store      *storage.LocalStore
	options    SourceInputOptions
}

func NewSourceInputMaterializer(repository *Repository, store *storage.LocalStore,
	options SourceInputOptions) (*SourceInputMaterializer, error) {
	if repository == nil || store == nil {
		return nil, fmt.Errorf("source input materializer requires catalog and local storage")
	}
	if options.MaximumBytes == 0 {
		options.MaximumBytes = DefaultMaximumOriginalBytes
	}
	if options.BudgetBytes == 0 {
		options.BudgetBytes = 4 << 30
	}
	if options.ObjectLimit == 0 {
		options.ObjectLimit = 16
	}
	if options.IdleSeconds == 0 {
		options.IdleSeconds = 30
	}
	if options.MaximumBytes < 1 || options.BudgetBytes < options.MaximumBytes ||
		options.BudgetBytes > 1<<40 || options.ObjectLimit < 1 || options.ObjectLimit > 256 ||
		options.IdleSeconds < 1 || options.IdleSeconds > 600 {
		return nil, ErrInvalidSourceInput
	}
	return &SourceInputMaterializer{repository: repository, store: store, options: options}, nil
}

// Admit is called by the source-owned coordinator after resolving authority
// and before opening bytes. Local opening performs a complete identity hash,
// so admission cannot be postponed until staging. The later stage retrieves
// this same producer lease's reservation idempotently.
func (materializer *SourceInputMaterializer) Admit(ctx context.Context, lease jobs.Lease,
	backendKey string, bytes int64) error {
	_, err := materializer.reserve(ctx, lease, backendKey, bytes)
	return err
}

func (materializer *SourceInputMaterializer) reserve(ctx context.Context, lease jobs.Lease,
	backendKey string, bytes int64) (SourceInputReservation, error) {
	if backendKey != materializer.store.BackendKey() {
		return SourceInputReservation{}, ErrStoreMismatch
	}
	if bytes < 1 || bytes > materializer.options.MaximumBytes {
		return SourceInputReservation{}, storage.ErrObjectTooLarge
	}
	if err := materializer.repository.ConfigureSourceInputBudget(ctx, backendKey,
		materializer.options.BudgetBytes, materializer.options.ObjectLimit, materializer.options.IdleSeconds); err != nil {
		return SourceInputReservation{}, err
	}
	return materializer.repository.ReserveSourceInput(ctx, lease, backendKey, bytes)
}

// Cache preserves the source-worker acquisition interface, but creates a logical
// source witness and a finite input, rather than a durable original cache.
func (materializer *SourceInputMaterializer) Cache(ctx context.Context, lease jobs.Lease,
	request SourceCacheRequest, source io.ReadCloser) (SourceCacheResult, error) {
	reservation, digest, err := materializer.prepare(ctx, lease, request, "", source)
	if err != nil {
		return SourceCacheResult{}, err
	}
	request, err = normalizeSourceCacheRequest(request)
	if err != nil {
		return SourceCacheResult{}, err
	}
	key, err := storage.SourceWitnessKey(request.LibraryID, digest)
	if err != nil {
		return SourceCacheResult{}, err
	}
	commitContext, finishCommit := observability.Start(ctx, observability.SourceCommit)
	result, err := materializer.repository.AttachPreparedSource(commitContext, lease, PreparedSource{
		CachedSource: CachedSource{SourceCacheRequest: request, ObjectKey: key, SHA256: digest},
		Reservation:  reservation,
	})
	finishCommit(observability.OutcomeForError(err))
	return result, err
}

// Reacquire restores only the physical input for the exact existing revision.
// A differing checksum never changes immutable content or creates a revision.
func (materializer *SourceInputMaterializer) Reacquire(ctx context.Context, lease jobs.Lease,
	request SourceInputRequest, source io.ReadCloser) error {
	if !digestPattern.MatchString(request.SHA256) {
		if source != nil {
			_ = source.Close()
		}
		return ErrInvalidSourceInput
	}
	reservation, _, err := materializer.prepare(ctx, lease, request.SourceCacheRequest, request.SHA256, source)
	if err != nil {
		return err
	}
	commitContext, finishCommit := observability.Start(ctx, observability.SourceCommit)
	err = materializer.repository.PublishReacquiredSourceInput(commitContext, lease, request, reservation)
	finishCommit(observability.OutcomeForError(err))
	return err
}

func (materializer *SourceInputMaterializer) prepare(ctx context.Context, lease jobs.Lease,
	request SourceCacheRequest, expectedDigest string, source io.ReadCloser) (SourceInputReservation, string, error) {
	if source == nil {
		return SourceInputReservation{}, "", fmt.Errorf("source input stream is nil")
	}
	closed := false
	defer func() {
		if !closed {
			_ = source.Close()
		}
	}()
	request, err := normalizeSourceCacheRequest(request)
	if err != nil {
		return SourceInputReservation{}, "", err
	}
	if expectedDigest != "" && !digestPattern.MatchString(expectedDigest) {
		return SourceInputReservation{}, "", ErrInvalidSourceInput
	}
	reservation, err := materializer.reserve(ctx, lease, request.BackendKey, request.Bytes)
	if err != nil {
		return SourceInputReservation{}, "", err
	}
	// Admission precedes any full-body read. A failed or killed producer remains
	// charged until exact reservation cleanup acknowledges physical deletion.
	stageContext, finishStage := observability.Start(ctx, observability.SourceStage)
	staged, stageErr := materializer.store.StageSourceInput(stageContext, reservation.InputID, source, request.Bytes)
	finishStage(observability.OutcomeForError(stageErr))
	if stageErr == nil {
		observability.AddBytes(stageContext, observability.SourceStage, staged.Bytes)
	}
	closeErr := source.Close()
	closed = true
	if stageErr != nil {
		if errors.Is(stageErr, storage.ErrObjectTooLarge) {
			return SourceInputReservation{}, "", ErrSourceVersionChanged
		}
		return SourceInputReservation{}, "", fmt.Errorf("stage temporary source input: %w", stageErr)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = materializer.store.Abort(cleanup, staged)
	}()
	if closeErr != nil {
		return SourceInputReservation{}, "", fmt.Errorf("close temporary source input: %w", closeErr)
	}
	if staged.Bytes != request.Bytes || (expectedDigest != "" && staged.SHA256 != expectedDigest) {
		return SourceInputReservation{}, "", ErrSourceVersionChanged
	}
	header, err := materializer.store.ReadStagedPrefix(ctx, staged, stagedHeaderBytes)
	if err != nil {
		return SourceInputReservation{}, "", fmt.Errorf("read temporary source input header: %w", err)
	}
	descriptor, ok := imageformat.FromMediaType(request.MediaType)
	if !ok {
		return SourceInputReservation{}, "", ErrInvalidMedia
	}
	if err := validateMediaHeader(descriptor.Format, header); err != nil {
		return SourceInputReservation{}, "", fmt.Errorf("%w: %v", ErrInvalidMedia, err)
	}
	commitContext, finishCommit := observability.Start(ctx, observability.SourceCommit)
	_, commitErr := materializer.store.CommitSourceInput(commitContext, reservation.InputID, staged)
	finishCommit(observability.OutcomeForError(commitErr))
	if commitErr != nil {
		return SourceInputReservation{}, "", fmt.Errorf("commit temporary source input: %w", commitErr)
	}
	return reservation, staged.SHA256, nil
}

// Reclaim deletes at most sixteen exact reservation namespaces. A failure
// leaves its quota charged and is retried through the durable claim; it cannot
// touch managed originals, derivatives or another acquisition's bytes.
// A failed filesystem batch falls back once over these same claims, so one
// malformed input cannot pin healthy peers. Every acknowledgment still follows
// its own successful durable cleanup and the existing completion fences.
func (materializer *SourceInputMaterializer) Reclaim(ctx context.Context) (reclaimedCount int, resultErr error) {
	ctx, finish := observability.Start(ctx, observability.InputReclaim)
	defer func() { finish(observability.OutcomeForError(resultErr)) }()

	claims, err := materializer.repository.ClaimSourceInputReclamation(ctx, materializer.store.BackendKey(), 16)
	if errors.Is(err, ErrSourceInputUnavailable) {
		return 0, nil // No source budget has been registered yet.
	}
	if err != nil {
		return 0, err
	}
	validClaims := make([]SourceInputReclaim, 0, len(claims))
	inputIDs := make([]string, 0, len(claims))
	failed := false
	for _, claim := range claims {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if claim.BackendKey != materializer.store.BackendKey() {
			failed = true
			continue
		}
		validClaims = append(validClaims, claim)
		inputIDs = append(inputIDs, claim.InputID)
	}
	var batchErr error
	if len(inputIDs) > 0 {
		batchErr = materializer.store.DeleteSourceInputs(ctx, inputIDs)
	}
	reclaimedCount = 0
	for _, claim := range validClaims {
		if ctx.Err() != nil {
			return reclaimedCount, ctx.Err()
		}
		if batchErr != nil {
			if err := materializer.store.DeleteSourceInput(ctx, claim.InputID); err != nil {
				if ctx.Err() != nil {
					return reclaimedCount, ctx.Err()
				}
				failed = true
				continue
			}
		}
		if err := materializer.repository.CompleteSourceInputReclamation(ctx, claim); err != nil {
			failed = true
			continue
		}
		reclaimedCount++
	}
	if failed {
		return reclaimedCount, fmt.Errorf("temporary source input cleanup is incomplete")
	}
	return reclaimedCount, nil
}
