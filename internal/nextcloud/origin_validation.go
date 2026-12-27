package nextcloud

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

var (
	ErrOriginValidationConflict    = errors.New("nextcloud origin validation conflicts with current state")
	ErrOriginValidationUnavailable = errors.New("nextcloud origin validation is unavailable")
)

const originValidationCleanupAttempts = 3

const originValidationLocalWriteTimeout = 5 * time.Second

const originValidationExpiryBatch = 100

type OriginValidationStartState string

const (
	OriginValidationStartIssued     OriginValidationStartState = "issued"
	OriginValidationStartInProgress OriginValidationStartState = "in_progress"
	OriginValidationStartTerminal   OriginValidationStartState = "terminal"
)

type OriginValidationStart struct {
	AttemptID     string
	BrowserSecret string
	LoginURL      string
	ExpiresAt     time.Time
	State         OriginValidationStartState
	Replayed      bool
}

type OriginValidationPollState string

const (
	OriginValidationPollPending     OriginValidationPollState = "pending"
	OriginValidationPollCompleted   OriginValidationPollState = "completed"
	OriginValidationPollCancelled   OriginValidationPollState = "cancelled"
	OriginValidationPollUnavailable OriginValidationPollState = "unavailable"
)

type OriginValidationPollResult struct {
	State     OriginValidationPollState
	Succeeded bool
}

type OriginValidationStore interface {
	FindNextcloudOriginValidationAttemptByRequest(context.Context, nextcloudorigin.Actor) (identity.OriginValidationAttempt, bool, error)
	ReadNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, string) (identity.OriginValidationAttempt, error)
	ReserveNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence) (identity.OriginValidationAttemptReservation, error)
	AttachNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, identity.OriginValidationPollEnvelope) error
	AcquireNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, string) (identity.AcquiredOriginValidationPoll, error)
	ReleaseNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, string) error
	PersistNextcloudOriginValidationCleanup(context.Context, nextcloudorigin.Actor, string, string, identity.OriginValidationCleanupInput) (string, error)
	ResolveNextcloudOriginValidationCleanup(context.Context, string, string, string) (identity.ValidationCleanupClaim, error)
	CompleteNextcloudOriginValidationCleanup(context.Context, identity.ValidationCleanupAuthority, string) error
	RecordNextcloudOriginValidationCleanupFailure(context.Context, identity.ValidationCleanupAuthority, string, string) error
	NextcloudOriginValidationCleanupDeleted(context.Context, identity.ValidationCleanupAuthority) (bool, error)
	FinishNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, string, bool, string) error
	RecordNextcloudOriginValidationPublication(context.Context, nextcloudorigin.Actor, string, bool) error
	CancelNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, string) error
	AbandonNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string) error
	ExpireNextcloudOriginValidationAttempts(context.Context, int) (int, error)
}

type OriginValidationPublisher interface {
	PublishValidation(context.Context, nextcloudorigin.Actor, nextcloudorigin.ExpectedAuthority, nextcloudorigin.ValidationInput) (nextcloudorigin.AdministratorStatus, error)
}

type candidateValidationGate interface {
	Resolve(context.Context, string) (nextcloudorigin.CandidateFence, error)
	Bind(context.Context, nextcloudorigin.CandidateFence) (*CandidateBinding, error)
}

// OriginValidationCoordinator owns only the temporary administrator validation
// protocol. It never activates an origin, changes schema 16, creates a normal
// connector, or makes a staged client available to ordinary runtime callers.
type OriginValidationCoordinator struct {
	store       OriginValidationStore
	publisher   OriginValidationPublisher
	candidates  candidateValidationGate
	cleanupGate validationCleanupBinder
	logger      *slog.Logger
	slots       chan struct{}
}

func NewOriginValidationCoordinator(store OriginValidationStore, publisher OriginValidationPublisher, candidates candidateValidationGate, cleanupGate validationCleanupBinder, logger *slog.Logger, remoteConcurrency int) (*OriginValidationCoordinator, error) {
	if store == nil || publisher == nil || candidates == nil || cleanupGate == nil || remoteConcurrency < 1 || remoteConcurrency > 8 {
		return nil, ErrOriginValidationUnavailable
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &OriginValidationCoordinator{store: store, publisher: publisher, candidates: candidates, cleanupGate: cleanupGate, logger: logger, slots: make(chan struct{}, remoteConcurrency)}, nil
}

func (coordinator *OriginValidationCoordinator) Start(ctx context.Context, actor nextcloudorigin.Actor, expected nextcloudorigin.ExpectedAuthority, revisionID string) (OriginValidationStart, error) {
	if coordinator == nil || ctx == nil {
		return OriginValidationStart{}, ErrOriginValidationUnavailable
	}
	if existing, found, err := coordinator.store.FindNextcloudOriginValidationAttemptByRequest(ctx, actor); err != nil {
		return OriginValidationStart{}, mapOriginValidationError(err)
	} else if found {
		if existing.Candidate.OriginRevisionID != revisionID || candidateExpected(existing.Candidate) != expected {
			return OriginValidationStart{}, ErrOriginValidationConflict
		}
		return replayedOriginValidationStart(existing), nil
	}

	candidate, err := coordinator.candidates.Resolve(ctx, revisionID)
	if err != nil || candidateExpected(candidate) != expected {
		return OriginValidationStart{}, ErrOriginValidationConflict
	}
	reservation, err := coordinator.store.ReserveNextcloudOriginValidationAttempt(ctx, actor, candidate)
	if err != nil {
		return OriginValidationStart{}, mapOriginValidationError(err)
	}
	if reservation.Attempt.Replayed {
		return replayedOriginValidationStart(reservation.Attempt), nil
	}
	binding, err := coordinator.candidates.Bind(ctx, candidate)
	if err != nil {
		coordinator.abandon(ctx, actor, candidate, reservation.Attempt.ID)
		return OriginValidationStart{}, ErrOriginValidationUnavailable
	}
	defer binding.Close() //nolint:errcheck
	if err = coordinator.acquire(ctx); err != nil {
		coordinator.abandon(ctx, actor, candidate, reservation.Attempt.ID)
		return OriginValidationStart{}, err
	}
	remote, remoteErr := binding.StartFlow(ctx)
	coordinator.release()
	if remoteErr != nil {
		coordinator.abandon(ctx, actor, candidate, reservation.Attempt.ID)
		return OriginValidationStart{}, ErrOriginValidationUnavailable
	}
	defer clearBytes(remote.PollToken)
	if err = coordinator.store.AttachNextcloudOriginValidationAttempt(ctx, actor, candidate, reservation.Attempt.ID, identity.OriginValidationPollEnvelope{PollURL: remote.PollURL, PollToken: remote.PollToken}); err != nil {
		coordinator.abandon(ctx, actor, candidate, reservation.Attempt.ID)
		return OriginValidationStart{}, mapOriginValidationError(err)
	}
	return OriginValidationStart{
		AttemptID: reservation.Attempt.ID, BrowserSecret: reservation.BrowserSecret,
		LoginURL: remote.LoginURL, ExpiresAt: reservation.Attempt.ExpiresAt,
		State: OriginValidationStartIssued,
	}, nil
}

func (coordinator *OriginValidationCoordinator) Poll(ctx context.Context, actor nextcloudorigin.Actor, originRevisionID, attemptID, browserSecret string) (OriginValidationPollResult, error) {
	if coordinator == nil || ctx == nil {
		return OriginValidationPollResult{}, ErrOriginValidationUnavailable
	}
	attempt, err := coordinator.store.ReadNextcloudOriginValidationAttempt(ctx, actor, attemptID)
	if err != nil {
		return OriginValidationPollResult{}, mapOriginValidationError(err)
	}
	if attempt.Candidate.OriginRevisionID != originRevisionID {
		return OriginValidationPollResult{}, ErrOriginValidationConflict
	}
	publicationActor := actor
	publicationActor.RequestID = attempt.RequestID
	switch attempt.State {
	case identity.OriginValidationPublishedSucceeded:
		return OriginValidationPollResult{State: OriginValidationPollCompleted, Succeeded: true}, nil
	case identity.OriginValidationPublishedFailed:
		return OriginValidationPollResult{State: OriginValidationPollCompleted}, nil
	case identity.OriginValidationReadySucceeded:
		return coordinator.publish(ctx, publicationActor, attempt, true)
	case identity.OriginValidationReadyFailed:
		return coordinator.publish(ctx, publicationActor, attempt, false)
	case identity.OriginValidationCancelled, identity.OriginValidationExpired:
		return OriginValidationPollResult{State: OriginValidationPollCancelled}, nil
	case identity.OriginValidationAbandoned, identity.OriginValidationStarting:
		return OriginValidationPollResult{State: OriginValidationPollUnavailable}, nil
	case identity.OriginValidationPending:
		// Continue below.
	default:
		return OriginValidationPollResult{}, ErrOriginValidationUnavailable
	}

	// Acquire the remote slot before creating the durable claim. Otherwise a
	// saturated semaphore could leave a valid claim idle until it expires,
	// allowing another poller to start the same remote flow concurrently.
	if err = coordinator.acquire(ctx); err != nil {
		return OriginValidationPollResult{}, err
	}
	remoteHeld := true
	releaseRemote := func() {
		if remoteHeld {
			coordinator.release()
			remoteHeld = false
		}
	}
	defer releaseRemote()
	poll, err := coordinator.store.AcquireNextcloudOriginValidationAttempt(ctx, actor, attempt.Candidate, attempt.ID, browserSecret)
	if err != nil {
		return OriginValidationPollResult{}, mapOriginValidationError(err)
	}
	defer clearBytes(poll.PollToken)
	binding, err := coordinator.candidates.Bind(ctx, attempt.Candidate)
	if err != nil {
		releaseRemote()
		coordinator.abandon(ctx, actor, attempt.Candidate, attempt.ID)
		return OriginValidationPollResult{State: OriginValidationPollUnavailable}, nil
	}
	defer binding.Close() //nolint:errcheck
	credentials, pollErr := binding.Poll(ctx, poll.PollURL, poll.PollToken)
	if errors.Is(pollErr, ErrPending) {
		releaseRemote()
		coordinator.releasePoll(ctx, actor, attempt, poll.ClaimID)
		return OriginValidationPollResult{State: OriginValidationPollPending}, nil
	}
	if pollErr != nil {
		releaseRemote()
		if !terminalProtocolError(pollErr) {
			coordinator.releasePoll(ctx, actor, attempt, poll.ClaimID)
			return OriginValidationPollResult{}, ErrOriginValidationUnavailable
		}
		return coordinator.finishAndPublish(ctx, publicationActor, attempt, poll.ClaimID, false, "")
	}
	defer clearBytes(credentials.AppPassword)

	cleanupID, cleanupErr := coordinator.persistCleanup(ctx, actor, attempt.ID, poll.ClaimID, credentials)
	if cleanupErr != nil {
		releaseRemote()
		coordinator.bestEffortUnjournaledDelete(ctx, binding, actor, attempt, credentials, cleanupErr)
		return OriginValidationPollResult{State: OriginValidationPollUnavailable}, nil
	}
	cleanupContext, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
	cleanupClaim, resolveErr := coordinator.store.ResolveNextcloudOriginValidationCleanup(cleanupContext, attempt.ID, cleanupID, poll.ClaimID)
	cleanupCancel()
	if resolveErr != nil {
		coordinator.reconcileKnownValidationCleanup(ctx, attempt, cleanupID, credentials)
		coordinator.abandon(ctx, actor, attempt.Candidate, attempt.ID)
		return OriginValidationPollResult{State: OriginValidationPollUnavailable}, nil
	}
	defer clearBytes(cleanupClaim.AppPassword)
	var account Account
	account, verifyErr := binding.VerifyAccount(ctx, credentials)
	if !coordinator.deleteValidationCleanupHeld(ctx, cleanupClaim) {
		// The encrypted cleanup remains durable and retryable.  A validation
		// result must never be published while the temporary credential's
		// remote deletion has an unknown outcome.
		coordinator.abandon(ctx, actor, attempt.Candidate, attempt.ID)
		return OriginValidationPollResult{State: OriginValidationPollUnavailable}, nil
	}

	if verifyErr != nil && !terminalProtocolError(verifyErr) {
		// Transport, timeout, and unavailable/5xx failures do not constitute
		// durable negative identity evidence.  Cleanup has completed, but the
		// attempt itself must not publish a failed validation fact.
		coordinator.abandon(ctx, actor, attempt.Candidate, attempt.ID)
		return OriginValidationPollResult{State: OriginValidationPollUnavailable}, nil
	}
	if verifyErr != nil || account.ServerURL != attempt.Candidate.CanonicalOrigin || credentials.Server != attempt.Candidate.CanonicalOrigin {
		releaseRemote()
		return coordinator.finishAndPublish(ctx, publicationActor, attempt, poll.ClaimID, false, "")
	}
	proof, err := newOriginValidationProof()
	if err != nil {
		releaseRemote()
		coordinator.abandon(ctx, actor, attempt.Candidate, attempt.ID)
		return OriginValidationPollResult{}, ErrOriginValidationUnavailable
	}
	releaseRemote()
	return coordinator.finishAndPublish(ctx, publicationActor, attempt, poll.ClaimID, true, proof)
}

func (coordinator *OriginValidationCoordinator) Cancel(ctx context.Context, actor nextcloudorigin.Actor, originRevisionID, attemptID, browserSecret string) error {
	if coordinator == nil || ctx == nil {
		return ErrOriginValidationUnavailable
	}
	attempt, err := coordinator.store.ReadNextcloudOriginValidationAttempt(ctx, actor, attemptID)
	if err != nil {
		return mapOriginValidationError(err)
	}
	if attempt.Candidate.OriginRevisionID != originRevisionID {
		return ErrOriginValidationConflict
	}
	if err = coordinator.store.CancelNextcloudOriginValidationAttempt(ctx, actor, attempt.Candidate, attemptID, browserSecret); err != nil {
		return mapOriginValidationError(err)
	}
	return nil
}

// RunExpiration clears abandoned browser-flow material without creating a
// remote call or a schema-69 validation fact. Application wiring owns the
// goroutine and supplies the existing bounded Nextcloud cleanup interval.
func (coordinator *OriginValidationCoordinator) RunExpiration(ctx context.Context, interval time.Duration) {
	if coordinator == nil || ctx == nil {
		return
	}
	if interval < 15*time.Second {
		interval = time.Minute
	}
	coordinator.expireOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			coordinator.expireOnce(ctx)
		}
	}
}

func (coordinator *OriginValidationCoordinator) expireOnce(ctx context.Context) {
	writeContext, cancel := context.WithTimeout(ctx, originValidationLocalWriteTimeout)
	defer cancel()
	count, err := coordinator.store.ExpireNextcloudOriginValidationAttempts(writeContext, originValidationExpiryBatch)
	if err != nil {
		coordinator.logger.Warn("expire staged-origin validation attempts", "error", err)
	} else if count > 0 {
		coordinator.logger.Info("expired staged-origin validation attempts", "count", count)
	}
}

func (coordinator *OriginValidationCoordinator) finishAndPublish(ctx context.Context, actor nextcloudorigin.Actor, attempt identity.OriginValidationAttempt, claimID string, succeeded bool, proof string) (OriginValidationPollResult, error) {
	if err := coordinator.store.FinishNextcloudOriginValidationAttempt(ctx, actor, attempt.Candidate, attempt.ID, claimID, succeeded, proof); err != nil {
		return OriginValidationPollResult{State: OriginValidationPollUnavailable}, nil
	}
	attempt.State = identity.OriginValidationReadyFailed
	attempt.ProofDigest = ""
	if succeeded {
		attempt.State = identity.OriginValidationReadySucceeded
		attempt.ProofDigest = proof
	}
	return coordinator.publish(ctx, actor, attempt, succeeded)
}

func (coordinator *OriginValidationCoordinator) publish(ctx context.Context, actor nextcloudorigin.Actor, attempt identity.OriginValidationAttempt, succeeded bool) (OriginValidationPollResult, error) {
	outcome := nextcloudorigin.ValidationOutcomeFailed
	if succeeded {
		outcome = nextcloudorigin.ValidationSucceeded
	}
	_, err := coordinator.publisher.PublishValidation(ctx, actor, candidateExpected(attempt.Candidate), nextcloudorigin.ValidationInput{
		OriginRevisionID: attempt.Candidate.OriginRevisionID, ExpectedLifecycleGeneration: attempt.Candidate.LifecycleGeneration,
		ExpectedLifecycleState: nextcloudorigin.LifecycleStaged, Outcome: outcome, ProofDigest: attempt.ProofDigest,
	})
	if err != nil {
		if errors.Is(err, nextcloudorigin.ErrConflict) {
			coordinator.abandon(ctx, actor, attempt.Candidate, attempt.ID)
		}
		return OriginValidationPollResult{}, ErrOriginValidationUnavailable
	}
	if err = coordinator.store.RecordNextcloudOriginValidationPublication(ctx, actor, attempt.ID, succeeded); err != nil {
		return OriginValidationPollResult{}, ErrOriginValidationUnavailable
	}
	return OriginValidationPollResult{State: OriginValidationPollCompleted, Succeeded: succeeded}, nil
}

func (coordinator *OriginValidationCoordinator) persistCleanup(ctx context.Context, actor nextcloudorigin.Actor, attemptID, claimID string, credentials Credentials) (string, error) {
	var cleanupID string
	var err error
	for range originValidationCleanupAttempts {
		writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
		cleanupID, err = coordinator.store.PersistNextcloudOriginValidationCleanup(writeContext, actor, attemptID, claimID, identity.OriginValidationCleanupInput{LoginName: credentials.LoginName, AppPassword: credentials.AppPassword})
		cancel()
		if err == nil {
			return cleanupID, nil
		}
	}
	return "", err
}

func (coordinator *OriginValidationCoordinator) bestEffortUnjournaledDelete(ctx context.Context, binding *CandidateBinding, actor nextcloudorigin.Actor, attempt identity.OriginValidationAttempt, credentials Credentials, journalErr error) {
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	deleteErr := coordinator.deleteAppPassword(cleanupContext, binding, credentials)
	cancel()
	coordinator.abandon(ctx, actor, attempt.Candidate, attempt.ID)
	if deleteErr != nil {
		coordinator.logger.Error("staged-origin app password could not be journaled or deleted", "attempt_id", attempt.ID, "journal_failed", journalErr != nil, "delete_failed", true)
	}
}

// deleteAppPassword serializes every temporary app-password DELETE through
// the same bounded remote semaphore as StartFlow, Poll, and VerifyAccount.
// Its context covers both semaphore acquisition and the remote request, so a
// cancelled or exhausted cleanup window leaves the encrypted cleanup journal
// durable (or the attempt abandoned when no journal exists).
func (coordinator *OriginValidationCoordinator) deleteAppPassword(ctx context.Context, binding *CandidateBinding, credentials Credentials) error {
	if err := coordinator.acquire(ctx); err != nil {
		return err
	}
	defer coordinator.release()
	return coordinator.deleteAppPasswordHeld(ctx, binding, credentials)
}

// deleteAppPasswordHeld performs a DELETE while the caller owns the shared
// semaphore. Poll uses this form to retain the slot across the complete
// claimed Poll/VerifyAccount/cleanup sequence, preventing lease expiry while
// waiting for a second semaphore acquisition.
func (coordinator *OriginValidationCoordinator) deleteAppPasswordHeld(ctx context.Context, binding *CandidateBinding, credentials Credentials) error {
	return binding.DeleteAppPassword(ctx, credentials.LoginName, credentials.AppPassword)
}

func (coordinator *OriginValidationCoordinator) deleteValidationCleanupHeld(ctx context.Context, claim identity.ValidationCleanupClaim) bool {
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	binding, bindErr := coordinator.cleanupGate.Bind(cleanupContext, claim)
	clearBytes(claim.AppPassword)
	if bindErr != nil || binding == nil {
		if binding != nil {
			_ = binding.Close()
		}
		cancel()
		if coordinator.reconcileValidationCleanupDeleted(ctx, claim.Authority) {
			return true
		}
		coordinator.recordValidationCleanupFailure(ctx, claim, "remote_delete_failed")
		return false
	}
	deleteErr := binding.Delete(cleanupContext)
	_ = binding.Close()
	cancel()
	if deleteErr != nil {
		if coordinator.reconcileValidationCleanupDeleted(ctx, claim.Authority) {
			return true
		}
		coordinator.recordValidationCleanupFailure(ctx, claim, "remote_delete_failed")
		return false
	}
	return coordinator.completeValidationCleanup(ctx, claim)
}

func (coordinator *OriginValidationCoordinator) reconcileKnownValidationCleanup(ctx context.Context, attempt identity.OriginValidationAttempt, cleanupID string, credentials Credentials) {
	digest := sha256.Sum256(credentials.AppPassword)
	authority := identity.ValidationCleanupAuthority{
		CleanupID: cleanupID, AttemptID: attempt.ID, LoginName: credentials.LoginName,
		SecretHash: hex.EncodeToString(digest[:]), Candidate: attempt.Candidate,
	}
	// This read only recognizes the exact obligation just persisted by this
	// poll. A failed resolution never falls back to candidate-authority DELETE.
	_, _ = coordinator.validationCleanupDeleted(ctx, authority)
}

func (coordinator *OriginValidationCoordinator) validationCleanupDeleted(ctx context.Context, authority identity.ValidationCleanupAuthority) (bool, error) {
	readContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
	defer cancel()
	return coordinator.store.NextcloudOriginValidationCleanupDeleted(readContext, authority)
}

func (coordinator *OriginValidationCoordinator) reconcileValidationCleanupDeleted(ctx context.Context, authority identity.ValidationCleanupAuthority) bool {
	deleted, err := coordinator.validationCleanupDeleted(ctx, authority)
	return err == nil && deleted
}

func (coordinator *OriginValidationCoordinator) recordValidationCleanupFailure(ctx context.Context, claim identity.ValidationCleanupClaim, code string) {
	writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
	defer cancel()
	_ = coordinator.store.RecordNextcloudOriginValidationCleanupFailure(writeContext, claim.Authority, claim.ClaimID, code)
}

func (coordinator *OriginValidationCoordinator) completeValidationCleanup(ctx context.Context, claim identity.ValidationCleanupClaim) bool {
	for range originValidationCleanupAttempts {
		writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
		err := coordinator.store.CompleteNextcloudOriginValidationCleanup(writeContext, claim.Authority, claim.ClaimID)
		cancel()
		if err == nil || coordinator.reconcileValidationCleanupDeleted(ctx, claim.Authority) {
			return true
		}
	}
	return coordinator.reconcileValidationCleanupDeleted(ctx, claim.Authority)
}

func (coordinator *OriginValidationCoordinator) releasePoll(ctx context.Context, actor nextcloudorigin.Actor, attempt identity.OriginValidationAttempt, claimID string) {
	writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
	defer cancel()
	if err := coordinator.store.ReleaseNextcloudOriginValidationAttempt(writeContext, actor, attempt.Candidate, attempt.ID, claimID); err != nil {
		coordinator.logger.Warn("release staged-origin validation poll", "attempt_id", attempt.ID, "error", err)
	}
}

func (coordinator *OriginValidationCoordinator) abandon(ctx context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence, attemptID string) {
	writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
	defer cancel()
	if err := coordinator.store.AbandonNextcloudOriginValidationAttempt(writeContext, actor, candidate, attemptID); err != nil {
		coordinator.logger.Warn("abandon staged-origin validation attempt", "attempt_id", attemptID, "error", err)
	}
}

func (coordinator *OriginValidationCoordinator) acquire(ctx context.Context) error {
	select {
	case coordinator.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ErrOriginValidationUnavailable
	}
}

func (coordinator *OriginValidationCoordinator) release() { <-coordinator.slots }

func candidateExpected(candidate nextcloudorigin.CandidateFence) nextcloudorigin.ExpectedAuthority {
	return nextcloudorigin.ExpectedAuthority{Generation: candidate.AuthorityGeneration, GenerationID: candidate.AuthorityGenerationID, Digest: candidate.AuthorityDigest}
}

func replayedOriginValidationStart(attempt identity.OriginValidationAttempt) OriginValidationStart {
	state := OriginValidationStartTerminal
	if attempt.State == identity.OriginValidationStarting || attempt.State == identity.OriginValidationPending {
		state = OriginValidationStartInProgress
	}
	return OriginValidationStart{AttemptID: attempt.ID, ExpiresAt: attempt.ExpiresAt, State: state, Replayed: true}
}

func newOriginValidationProof() (string, error) {
	var value [32]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(value[:]), nil
}

func mapOriginValidationError(err error) error {
	if errors.Is(err, identity.ErrInvalidInput) || errors.Is(err, identity.ErrConflict) || errors.Is(err, nextcloudorigin.ErrConflict) {
		return ErrOriginValidationConflict
	}
	return ErrOriginValidationUnavailable
}
