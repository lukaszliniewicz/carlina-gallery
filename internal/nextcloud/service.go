package nextcloud

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

var ErrRemoteUnavailable = errors.New("Nextcloud is unavailable")

const (
	defaultRemoteConcurrency = 8
	cleanupBatchSize         = 100
	cleanupTimeout           = 30 * time.Second
)

// Store is the persistence boundary used by the protocol coordinator.
type Store interface {
	CreateNextcloudFlow(context.Context, *identity.Session, nextcloudorigin.Fence, string, string, string, []byte, string) (identity.NextcloudFlow, string, error)
	CancelNextcloudFlow(context.Context, *identity.Session, string, string, string) error
	AcquireNextcloudFlow(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error)
	FailNextcloudFlow(context.Context, nextcloudorigin.Fence, identity.NextcloudPoll, string, string) error
	CompleteNextcloudFlow(context.Context, nextcloudorigin.Fence, identity.NextcloudPoll, identity.NextcloudAccountInput, []byte, string, string) (identity.ConnectorAccount, *identity.IssuedSession, error)
	ListConnectorAccounts(context.Context, string) ([]identity.ConnectorAccount, error)
	RevokeNextcloudConnector(context.Context, identity.Session, string, string) error
	LoadRetiredNextcloudCredentials(context.Context, string, int) ([]identity.RetiredConnectorCredential, error)
	MarkRetiredNextcloudCredentialRevoked(context.Context, nextcloudorigin.Fence, string) error
	EnqueueNextcloudCredentialCleanup(context.Context, string, string, string, []byte, string) error
	LoadPendingNextcloudCredentialCleanups(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error)
	MarkNextcloudCredentialCleanupComplete(context.Context, nextcloudorigin.Fence, string) error
	RecordNextcloudCredentialCleanupFailure(context.Context, nextcloudorigin.Fence, string, string) error
	AcquireNextcloudOriginValidationCleanup(context.Context, string, string) (identity.ValidationCleanupClaim, error)
	RevalidateNextcloudOriginValidationCleanup(context.Context, identity.ValidationCleanupAuthority, string) error
	CompleteNextcloudOriginValidationCleanup(context.Context, identity.ValidationCleanupAuthority, string) error
	RecordNextcloudOriginValidationCleanupFailure(context.Context, identity.ValidationCleanupAuthority, string, string) error
	NextcloudOriginValidationCleanupDeleted(context.Context, identity.ValidationCleanupAuthority) (bool, error)
}

type protocolClient interface {
	ServerURL() string
	StartFlow(context.Context) (RemoteFlow, error)
	Poll(context.Context, string, []byte) (Credentials, error)
	VerifyAccount(context.Context, Credentials) (Account, error)
	DeleteAppPassword(context.Context, string, []byte) error
}

type boundProtocol struct {
	client protocolClient
	fence  nextcloudorigin.Fence
}

type originBinder interface {
	BindDefault(context.Context) (boundProtocol, error)
	BindPinned(context.Context, string) (boundProtocol, error)
}

type originGateBinder struct{ gate *OriginGate }

func (binder originGateBinder) BindDefault(ctx context.Context) (boundProtocol, error) {
	binding, err := binder.gate.BindDefault(ctx)
	if err != nil {
		return boundProtocol{}, err
	}
	return boundProtocol{client: binding.Client, fence: binding.Fence}, nil
}

func (binder originGateBinder) BindPinned(ctx context.Context, revisionID string) (boundProtocol, error) {
	binding, err := binder.gate.BindPinned(ctx, revisionID)
	if err != nil {
		return boundProtocol{}, err
	}
	return boundProtocol{client: binding.Client, fence: binding.Fence}, nil
}

// Service is the connector contract consumed by the HTTP layer.
type Service interface {
	StartFlow(context.Context, *identity.Session, string) (FlowStart, error)
	CancelFlow(context.Context, *identity.Session, string, string, string) error
	PollFlow(context.Context, *identity.Session, string, string, string, string) (PollResult, error)
	ListConnectors(context.Context, string) ([]identity.ConnectorAccount, error)
	Disconnect(context.Context, identity.Session, string, string) (DisconnectResult, error)
}

type FlowStart struct {
	Flow          identity.NextcloudFlow `json:"flow"`
	BrowserSecret string                 `json:"browser_secret"`
}

type PollResult struct {
	Pending   bool
	Connector identity.ConnectorAccount
	Session   *identity.IssuedSession
}

type DisconnectResult struct {
	RemoteCleanupPending bool `json:"remote_cleanup_pending"`
}

// Coordinator owns the one-time Login Flow v2 sequence. The browser only
// receives an unguessable Carlina flow secret and never sees the poll token or
// resulting Nextcloud app password.
type Coordinator struct {
	store       Store
	origins     originBinder
	cleanupGate validationCleanupBinder
	logger      *slog.Logger
	slots       chan struct{}
}

func NewCoordinator(store Store, gate *OriginGate, cleanupGate validationCleanupBinder, logger *slog.Logger, remoteConcurrency int) (*Coordinator, error) {
	if gate == nil {
		return nil, fmt.Errorf("Nextcloud coordinator requires an origin gate")
	}
	return newCoordinator(store, originGateBinder{gate: gate}, cleanupGate, logger, remoteConcurrency)
}

func newCoordinator(store Store, origins originBinder, cleanupGate validationCleanupBinder, logger *slog.Logger, remoteConcurrency int) (*Coordinator, error) {
	if store == nil || origins == nil || cleanupGate == nil {
		return nil, fmt.Errorf("Nextcloud coordinator requires store, origin authority, and validation cleanup authority")
	}
	if remoteConcurrency == 0 {
		remoteConcurrency = defaultRemoteConcurrency
	}
	if remoteConcurrency < 1 || remoteConcurrency > 64 {
		return nil, fmt.Errorf("Nextcloud remote concurrency must be between 1 and 64")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Coordinator{store: store, origins: origins, cleanupGate: cleanupGate, logger: logger, slots: make(chan struct{}, remoteConcurrency)}, nil
}

func (coordinator *Coordinator) StartFlow(ctx context.Context, session *identity.Session,
	requestID string) (FlowStart, error) {
	binding, err := coordinator.origins.BindDefault(ctx)
	if err != nil {
		return FlowStart{}, ErrRemoteUnavailable
	}
	if err := coordinator.acquire(ctx); err != nil {
		return FlowStart{}, err
	}
	remote, err := binding.client.StartFlow(ctx)
	coordinator.release()
	if err != nil {
		return FlowStart{}, fmt.Errorf("%w: start pinned Nextcloud flow: %w", ErrRemoteUnavailable, err)
	}
	defer clearBytes(remote.PollToken)
	flow, browserSecret, err := coordinator.store.CreateNextcloudFlow(ctx, session, binding.fence, binding.client.ServerURL(),
		remote.LoginURL, remote.PollURL, remote.PollToken, requestID)
	if err != nil {
		return FlowStart{}, err
	}
	return FlowStart{Flow: flow, BrowserSecret: browserSecret}, nil
}

func (coordinator *Coordinator) CancelFlow(ctx context.Context, session *identity.Session, flowID,
	browserSecret, requestID string) error {
	return coordinator.store.CancelNextcloudFlow(ctx, session, flowID, browserSecret, requestID)
}

func (coordinator *Coordinator) PollFlow(ctx context.Context, session *identity.Session, flowID,
	browserSecret, clientLabel, requestID string) (PollResult, error) {
	poll, err := coordinator.store.AcquireNextcloudFlow(ctx, session, flowID, browserSecret)
	if err != nil {
		return PollResult{}, err
	}
	defer clearBytes(poll.PollToken)

	binding, err := coordinator.origins.BindPinned(ctx, poll.OriginRevisionID)
	if err != nil || binding.client.ServerURL() != poll.ExpectedServerURL {
		return PollResult{}, ErrRemoteUnavailable
	}
	if err := coordinator.acquire(ctx); err != nil {
		return PollResult{}, err
	}
	credentials, pollErr := binding.client.Poll(ctx, poll.PollURL, poll.PollToken)
	if pollErr == nil {
		defer clearBytes(credentials.AppPassword)
	}
	if errors.Is(pollErr, ErrPending) {
		coordinator.release()
		return PollResult{Pending: true}, nil
	}
	if pollErr != nil {
		coordinator.release()
		if terminalProtocolError(pollErr) {
			coordinator.failFlow(ctx, binding.fence, poll, "remote_poll_rejected", requestID)
		}
		return PollResult{}, fmt.Errorf("%w: poll pinned Nextcloud flow: %w", ErrRemoteUnavailable, pollErr)
	}
	account, verifyErr := binding.client.VerifyAccount(ctx, credentials)
	coordinator.release()
	if verifyErr != nil {
		coordinator.disposeCredential(ctx, binding, credentials, "verification_failed", requestID)
		coordinator.failFlow(ctx, binding.fence, poll, "remote_verification_failed", requestID)
		return PollResult{}, fmt.Errorf("%w: verify Nextcloud account: %w", ErrRemoteUnavailable, verifyErr)
	}

	if account.ServerURL != binding.fence.CanonicalOrigin || credentials.Server != binding.fence.CanonicalOrigin {
		coordinator.disposeCredential(ctx, binding, credentials, "origin_mismatch", requestID)
		coordinator.failFlow(ctx, binding.fence, poll, "remote_verification_failed", requestID)
		return PollResult{}, ErrRemoteUnavailable
	}
	connector, issued, err := coordinator.store.CompleteNextcloudFlow(ctx, binding.fence, poll, identity.NextcloudAccountInput{
		ServerURL: account.ServerURL, UserID: account.UserID, LoginName: account.LoginName,
		DisplayName: account.DisplayName, Email: account.Email, Capabilities: account.Capabilities,
	}, credentials.AppPassword, clientLabel, requestID)
	if err != nil {
		coordinator.disposeCredential(ctx, binding, credentials, "persistence_failed", requestID)
		coordinator.failFlow(ctx, binding.fence, poll, "local_completion_failed", requestID)
		return PollResult{}, err
	}

	// A Login Flow creates a fresh app password. Superseded passwords remain
	// encrypted until remote deletion succeeds, so a crash never turns them
	// into an untracked credential.
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	_, cleanupFailures, cleanupErr := coordinator.cleanupRetired(cleanupContext, connector.ID, cleanupBatchSize)
	cancel()
	if cleanupErr != nil || cleanupFailures > 0 {
		coordinator.logger.Warn("Nextcloud credential rotation cleanup deferred",
			"request_id", requestID, "connector_id", connector.ID, "error", cleanupErr)
	}
	return PollResult{Connector: connector, Session: issued}, nil
}

func (coordinator *Coordinator) ListConnectors(ctx context.Context, userID string) ([]identity.ConnectorAccount, error) {
	return coordinator.store.ListConnectorAccounts(ctx, userID)
}

func (coordinator *Coordinator) Disconnect(ctx context.Context, session identity.Session, connectorID,
	requestID string) (DisconnectResult, error) {
	if err := coordinator.store.RevokeNextcloudConnector(ctx, session, connectorID, requestID); err != nil {
		return DisconnectResult{}, err
	}
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	_, failures, err := coordinator.cleanupRetired(cleanupContext, connectorID, cleanupBatchSize)
	cancel()
	if err != nil {
		coordinator.logger.Warn("Nextcloud disconnect cleanup deferred",
			"request_id", requestID, "connector_id", connectorID, "error", err)
		return DisconnectResult{RemoteCleanupPending: true}, nil
	}
	return DisconnectResult{RemoteCleanupPending: failures > 0}, nil
}

// RunCredentialCleanup retries credentials left superseded by rotation,
// disconnect, or a process interruption. It stops promptly with ctx.
func (coordinator *Coordinator) RunCredentialCleanup(ctx context.Context, interval time.Duration) {
	if interval < time.Minute {
		interval = 5 * time.Minute
	}
	coordinator.runCleanupPass(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			coordinator.runCleanupPass(ctx)
		}
	}
}

func (coordinator *Coordinator) runCleanupPass(ctx context.Context) {
	cleanupContext, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	attempted, failures, err := coordinator.cleanupRetired(cleanupContext, "", cleanupBatchSize)
	if err != nil {
		coordinator.logger.Warn("Nextcloud retired credential cleanup failed", "error", err)
		return
	}
	if failures > 0 {
		coordinator.logger.Warn("Nextcloud retired credential cleanup deferred",
			"attempted", attempted, "failures", failures)
	} else if attempted > 0 {
		coordinator.logger.Info("Nextcloud retired credentials deleted", "count", attempted)
	}
	pendingAttempted, pendingFailures, pendingErr := coordinator.cleanupPending(cleanupContext, cleanupBatchSize)
	if pendingErr != nil {
		coordinator.logger.Warn("Nextcloud unpersisted credential cleanup failed", "error", pendingErr)
		return
	}
	if pendingFailures > 0 {
		coordinator.logger.Warn("Nextcloud unpersisted credential cleanup deferred",
			"attempted", pendingAttempted, "failures", pendingFailures)
	} else if pendingAttempted > 0 {
		coordinator.logger.Info("Nextcloud unpersisted credentials deleted", "count", pendingAttempted)
	}
}

func (coordinator *Coordinator) cleanupRetired(ctx context.Context, connectorID string, limit int) (int, int, error) {
	credentials, err := coordinator.store.LoadRetiredNextcloudCredentials(ctx, connectorID, limit)
	if err != nil {
		return 0, 0, err
	}
	defer clearRetired(credentials)
	failures := 0
	for _, credential := range credentials {
		binding, bindErr := coordinator.origins.BindPinned(ctx, credential.OriginRevisionID)
		if bindErr != nil || binding.client.ServerURL() != credential.ServerURL {
			failures++
			continue
		}
		if err := coordinator.acquire(ctx); err != nil {
			return len(credentials), failures + 1, err
		}
		deleteErr := binding.client.DeleteAppPassword(ctx, credential.LoginName, credential.AppPassword)
		coordinator.release()
		if deleteErr != nil {
			failures++
			continue
		}
		if err := coordinator.store.MarkRetiredNextcloudCredentialRevoked(ctx, binding.fence, credential.CredentialID); err != nil {
			failures++
			coordinator.logger.Warn("record Nextcloud credential deletion",
				"credential_id", credential.CredentialID, "error", err)
		}
	}
	return len(credentials), failures, nil
}

func (coordinator *Coordinator) disposeCredential(ctx context.Context, binding boundProtocol, credentials Credentials, reason,
	requestID string) {
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := coordinator.acquire(cleanupContext); err != nil {
		coordinator.enqueueCredentialCleanup(cleanupContext, binding.fence, credentials, reason, requestID, err)
		return
	}
	err := binding.client.DeleteAppPassword(cleanupContext, credentials.LoginName, credentials.AppPassword)
	coordinator.release()
	if err == nil {
		return
	}
	coordinator.enqueueCredentialCleanup(cleanupContext, binding.fence, credentials, reason, requestID, err)
}

func (coordinator *Coordinator) enqueueCredentialCleanup(ctx context.Context, fence nextcloudorigin.Fence, credentials Credentials, reason,
	requestID string, deleteErr error) {
	if enqueueErr := coordinator.store.EnqueueNextcloudCredentialCleanup(ctx, fence.OriginRevisionID, credentials.Server,
		credentials.LoginName, credentials.AppPassword, reason); enqueueErr != nil {
		coordinator.logger.Error("retain unpersisted Nextcloud credential for deletion",
			"request_id", requestID, "reason", reason, "delete_error", deleteErr, "enqueue_error", enqueueErr)
		return
	}
	coordinator.logger.Warn("queued unpersisted Nextcloud credential deletion",
		"request_id", requestID, "reason", reason, "error", deleteErr)
}

func (coordinator *Coordinator) cleanupPending(ctx context.Context, limit int) (int, int, error) {
	cleanups, err := coordinator.store.LoadPendingNextcloudCredentialCleanups(ctx, limit)
	if err != nil {
		return 0, 0, err
	}
	defer clearPending(cleanups)
	failures := 0
	for _, cleanup := range cleanups {
		switch cleanup.CleanupScope {
		case identity.NextcloudCleanupScopeOriginValidation:
			clearBytes(cleanup.AppPassword)
			if cleanup.OriginValidationAttemptID == "" {
				failures++
				continue
			}
			if err := coordinator.cleanupValidationCredential(ctx, cleanup); err != nil {
				failures++
			}
			continue
		case identity.NextcloudCleanupScopeConnector:
			if cleanup.OriginValidationAttemptID != "" {
				failures++
				continue
			}
		default:
			failures++
			continue
		}
		binding, bindErr := coordinator.origins.BindPinned(ctx, cleanup.OriginRevisionID)
		if bindErr != nil {
			failures++
			continue
		}
		if binding.client.ServerURL() != cleanup.ServerURL {
			failures++
			_ = coordinator.store.RecordNextcloudCredentialCleanupFailure(ctx, binding.fence, cleanup.CleanupID, "server_mismatch")
			continue
		}
		if err := coordinator.acquire(ctx); err != nil {
			return len(cleanups), failures + 1, err
		}
		deleteErr := binding.client.DeleteAppPassword(ctx, cleanup.LoginName, cleanup.AppPassword)
		coordinator.release()
		if deleteErr != nil {
			failures++
			if err := coordinator.store.RecordNextcloudCredentialCleanupFailure(ctx, binding.fence, cleanup.CleanupID,
				"remote_delete_failed"); err != nil {
				coordinator.logger.Warn("record unpersisted Nextcloud cleanup failure",
					"cleanup_id", cleanup.CleanupID, "error", err)
			}
			continue
		}
		if err := coordinator.store.MarkNextcloudCredentialCleanupComplete(ctx, binding.fence, cleanup.CleanupID); err != nil {
			failures++
			coordinator.logger.Warn("record unpersisted Nextcloud credential deletion",
				"cleanup_id", cleanup.CleanupID, "error", err)
		}
	}
	return len(cleanups), failures, nil
}

func (coordinator *Coordinator) cleanupValidationCredential(ctx context.Context, cleanup identity.PendingNextcloudCredentialCleanup) error {
	if err := coordinator.acquire(ctx); err != nil {
		return err
	}
	claim, err := coordinator.store.AcquireNextcloudOriginValidationCleanup(ctx, cleanup.OriginValidationAttemptID, cleanup.CleanupID)
	if err != nil {
		coordinator.release()
		if errors.Is(err, identity.ErrConflict) {
			return nil
		}
		return err
	}
	defer clearBytes(claim.AppPassword)
	if claim.Authority.CleanupID != cleanup.CleanupID || claim.Authority.AttemptID != cleanup.OriginValidationAttemptID {
		coordinator.release()
		return identity.ErrConflict
	}
	binding, bindErr := coordinator.cleanupGate.Bind(ctx, claim)
	clearBytes(claim.AppPassword)
	if bindErr != nil || binding == nil {
		if binding != nil {
			_ = binding.Close()
		}
		coordinator.release()
		if coordinator.reconcileValidationCleanupDeleted(ctx, claim.Authority) {
			return nil
		}
		coordinator.recordValidationCleanupFailure(ctx, claim, "remote_delete_failed")
		return identity.ErrConflict
	}
	deleteErr := binding.Delete(ctx)
	_ = binding.Close()
	coordinator.release()
	if deleteErr != nil {
		if coordinator.reconcileValidationCleanupDeleted(ctx, claim.Authority) {
			return nil
		}
		coordinator.recordValidationCleanupFailure(ctx, claim, "remote_delete_failed")
		return identity.ErrConflict
	}
	if coordinator.completeValidationCleanup(ctx, claim) {
		return nil
	}
	return identity.ErrConflict
}

func (coordinator *Coordinator) reconcileValidationCleanupDeleted(ctx context.Context, authority identity.ValidationCleanupAuthority) bool {
	readContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
	defer cancel()
	deleted, err := coordinator.store.NextcloudOriginValidationCleanupDeleted(readContext, authority)
	return err == nil && deleted
}

func (coordinator *Coordinator) recordValidationCleanupFailure(ctx context.Context, claim identity.ValidationCleanupClaim, code string) {
	writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), originValidationLocalWriteTimeout)
	defer cancel()
	_ = coordinator.store.RecordNextcloudOriginValidationCleanupFailure(writeContext, claim.Authority, claim.ClaimID, code)
}

func (coordinator *Coordinator) completeValidationCleanup(ctx context.Context, claim identity.ValidationCleanupClaim) bool {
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

func (coordinator *Coordinator) failFlow(ctx context.Context, fence nextcloudorigin.Fence, poll identity.NextcloudPoll, code, requestID string) {
	if err := coordinator.store.FailNextcloudFlow(ctx, fence, poll, code, requestID); err != nil && !errors.Is(err, identity.ErrConflict) {
		coordinator.logger.Warn("record Nextcloud flow failure", "request_id", requestID, "error", err)
	}
}

func (coordinator *Coordinator) acquire(ctx context.Context) error {
	select {
	case coordinator.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (coordinator *Coordinator) release() {
	<-coordinator.slots
}

func terminalProtocolError(err error) bool {
	return errors.Is(err, ErrInvalidResponse) || errors.Is(err, ErrUnexpectedServer) || errors.Is(err, ErrUnauthorized)
}

func clearBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func clearRetired(credentials []identity.RetiredConnectorCredential) {
	for index := range credentials {
		clearBytes(credentials[index].AppPassword)
	}
}

func clearPending(cleanups []identity.PendingNextcloudCredentialCleanup) {
	for index := range cleanups {
		clearBytes(cleanups[index].AppPassword)
	}
}
