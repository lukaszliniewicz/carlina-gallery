package nextcloud

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

var ErrRemoteUnavailable = errors.New("Nextcloud is unavailable")

const (
	defaultRemoteConcurrency = 8
	cleanupBatchSize         = 100
	cleanupTimeout           = 30 * time.Second
	cleanupRecordTimeout     = 5 * time.Second
	// An old server may be gone for good. The attempts take about half an hour.
	oldServerAttempts = 5
)

// Store is the persistence boundary used by the protocol coordinator.
type Store interface {
	CreateNextcloudFlow(context.Context, *identity.Session, identity.NextcloudServer, string, string, []byte, string) (identity.NextcloudFlow, string, error)
	CancelNextcloudFlow(context.Context, *identity.Session, string, string, string) error
	AcquireNextcloudFlow(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error)
	FailNextcloudFlow(context.Context, identity.NextcloudPoll, string, string) error
	CompleteNextcloudFlow(context.Context, identity.NextcloudServer, identity.NextcloudPoll, identity.NextcloudAccountInput, []byte, string, string) (identity.ConnectorAccount, *identity.IssuedSession, error)
	ListConnectorAccounts(context.Context, string) ([]identity.ConnectorAccount, error)
	RevokeNextcloudConnector(context.Context, identity.Session, string, string) error
	LoadRetiredNextcloudCredentials(context.Context, string, int) ([]identity.RetiredConnectorCredential, error)
	HasRetiredNextcloudCredentials(context.Context, string) (bool, error)
	MarkRetiredNextcloudCredentialRevoked(context.Context, string) error
	RecordRetiredNextcloudCredentialFailure(context.Context, string) error
	EnqueueNextcloudCredentialCleanup(context.Context, string, bool, string, []byte, string) error
	LoadPendingNextcloudCredentialCleanups(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error)
	MarkNextcloudCredentialCleanupComplete(context.Context, string) error
	RecordNextcloudCredentialCleanupFailure(context.Context, string, string) error
	AbandonNextcloudCredentialCleanup(context.Context, string) error
}

type protocolClient interface {
	StartFlow(context.Context) (RemoteFlow, error)
	Poll(context.Context, string, []byte) (Credentials, error)
	VerifyAccount(context.Context, Credentials) (Account, error)
	DeleteAppPassword(context.Context, string, []byte) error
}

// connection is a Connection whose client can be replaced in tests.
type connection struct {
	identity.NextcloudServer
	client     protocolClient
	ownNetwork bool
}

type connector interface {
	Connect(context.Context) (connection, error)
	ConnectAccount(context.Context, string) (connection, error)
	DeletePassword(context.Context, nextcloudsettings.Server, string, []byte) error
	Test(context.Context, nextcloudsettings.Server) (string, error)
}

type serverConnector struct{ *Servers }

func (connector serverConnector) Connect(ctx context.Context) (connection, error) {
	return asConnection(connector.Servers.Connect(ctx))
}

func (connector serverConnector) ConnectAccount(ctx context.Context, accountURL string) (connection, error) {
	return asConnection(connector.Servers.ConnectAccount(ctx, accountURL))
}

func asConnection(made *Connection, err error) (connection, error) {
	if err != nil {
		return connection{}, err
	}
	return connection{NextcloudServer: made, client: made.Client, ownNetwork: made.server.OwnNetwork}, nil
}

// Service is the connector contract consumed by the HTTP layer.
type Service interface {
	StartFlow(context.Context, *identity.Session, string) (FlowStart, error)
	CancelFlow(context.Context, *identity.Session, string, string, string) error
	PollFlow(context.Context, *identity.Session, string, string, string, string) (PollResult, error)
	ListConnectors(context.Context, string) ([]identity.ConnectorAccount, error)
	Disconnect(context.Context, identity.Session, string, string) (DisconnectResult, error)
	TestServer(context.Context, nextcloudsettings.Server) (string, error)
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
	store   Store
	servers connector
	logger  *slog.Logger
	slots   chan struct{}
}

func NewCoordinator(store Store, servers *Servers, logger *slog.Logger, remoteConcurrency int) (*Coordinator, error) {
	if servers == nil {
		return nil, fmt.Errorf("Nextcloud coordinator requires a server")
	}
	return newCoordinator(store, serverConnector{servers}, logger, remoteConcurrency)
}

func newCoordinator(store Store, servers connector, logger *slog.Logger, remoteConcurrency int) (*Coordinator, error) {
	if store == nil || servers == nil {
		return nil, fmt.Errorf("Nextcloud coordinator requires store and server")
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
	return &Coordinator{store: store, servers: servers, logger: logger, slots: make(chan struct{}, remoteConcurrency)}, nil
}

func (coordinator *Coordinator) StartFlow(ctx context.Context, session *identity.Session,
	requestID string) (FlowStart, error) {
	server, err := coordinator.servers.Connect(ctx)
	if err != nil {
		return FlowStart{}, err
	}
	if err := coordinator.acquire(ctx); err != nil {
		return FlowStart{}, err
	}
	remote, err := server.client.StartFlow(ctx)
	coordinator.release()
	if err != nil {
		return FlowStart{}, fmt.Errorf("%w: start Nextcloud flow: %w", ErrRemoteUnavailable, err)
	}
	defer clearBytes(remote.PollToken)
	flow, browserSecret, err := coordinator.store.CreateNextcloudFlow(ctx, session, server,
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

	server, err := coordinator.servers.ConnectAccount(ctx, poll.ExpectedServerURL)
	if err != nil {
		return PollResult{}, err
	}
	if err := coordinator.acquire(ctx); err != nil {
		return PollResult{}, err
	}
	credentials, pollErr := server.client.Poll(ctx, poll.PollURL, poll.PollToken)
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
			coordinator.failFlow(ctx, poll, "remote_poll_rejected", requestID)
		}
		return PollResult{}, fmt.Errorf("%w: poll Nextcloud flow: %w", ErrRemoteUnavailable, pollErr)
	}
	account, verifyErr := server.client.VerifyAccount(ctx, credentials)
	coordinator.release()
	if verifyErr != nil {
		coordinator.disposeCredential(ctx, server, credentials, "verification_failed", requestID)
		coordinator.failFlow(ctx, poll, "remote_verification_failed", requestID)
		return PollResult{}, fmt.Errorf("%w: verify Nextcloud account: %w", ErrRemoteUnavailable, verifyErr)
	}

	if account.ServerURL != server.URL() || credentials.Server != server.URL() {
		coordinator.disposeCredential(ctx, server, credentials, "server_mismatch", requestID)
		coordinator.failFlow(ctx, poll, "remote_verification_failed", requestID)
		return PollResult{}, ErrRemoteUnavailable
	}
	connector, issued, err := coordinator.store.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
		ServerURL: account.ServerURL, UserID: account.UserID, LoginName: account.LoginName,
		DisplayName: account.DisplayName, Email: account.Email, Capabilities: account.Capabilities,
	}, credentials.AppPassword, clientLabel, requestID)
	if err != nil {
		coordinator.disposeCredential(ctx, server, credentials, "persistence_failed", requestID)
		coordinator.failFlow(ctx, poll, "local_completion_failed", requestID)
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
	_, _, err := coordinator.cleanupRetired(cleanupContext, connectorID, cleanupBatchSize)
	cancel()
	left := true
	if err == nil {
		// An earlier password can still wait for its next attempt.
		checkContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupRecordTimeout)
		defer cancel()
		left, err = coordinator.store.HasRetiredNextcloudCredentials(checkContext, connectorID)
	}
	if err != nil {
		coordinator.logger.Warn("Nextcloud disconnect cleanup deferred",
			"request_id", requestID, "connector_id", connectorID, "error", err)
		left = true
	}
	return DisconnectResult{RemoteCleanupPending: left}, nil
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
	if _, err := coordinator.servers.Connect(cleanupContext); errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		return
	}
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
		server, err := coordinator.servers.ConnectAccount(ctx, credential.ServerURL)
		if err != nil {
			failures++
			continue
		}
		if err := coordinator.acquire(ctx); err != nil {
			return len(credentials), failures + 1, err
		}
		deleteErr := server.client.DeleteAppPassword(ctx, credential.LoginName, credential.AppPassword)
		coordinator.release()
		if deleteErr != nil {
			failures++
			if errors.Is(ctx.Err(), context.Canceled) {
				break // The process stops, which says nothing about the server.
			}
			coordinator.recordRetiredFailure(ctx, credential.CredentialID)
			continue
		}
		if err := coordinator.store.MarkRetiredNextcloudCredentialRevoked(ctx, credential.CredentialID); err != nil {
			failures++
			coordinator.logger.Warn("record Nextcloud credential deletion",
				"credential_id", credential.CredentialID, "error", err)
		}
	}
	return len(credentials), failures, nil
}

// recordRetiredFailure also counts an attempt that has used up the time of its
// pass.
func (coordinator *Coordinator) recordRetiredFailure(ctx context.Context, credentialID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupRecordTimeout)
	defer cancel()
	if err := coordinator.store.RecordRetiredNextcloudCredentialFailure(ctx, credentialID); err != nil {
		coordinator.logger.Warn("record that a Nextcloud credential was not deleted", "credential_id", credentialID, "error", err)
	}
}

func (coordinator *Coordinator) disposeCredential(ctx context.Context, server connection, credentials Credentials, reason,
	requestID string) {
	cleanupContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := coordinator.acquire(cleanupContext); err != nil {
		coordinator.enqueueCredentialCleanup(cleanupContext, server, credentials, reason, requestID, err)
		return
	}
	err := server.client.DeleteAppPassword(cleanupContext, credentials.LoginName, credentials.AppPassword)
	coordinator.release()
	if err == nil {
		return
	}
	coordinator.enqueueCredentialCleanup(cleanupContext, server, credentials, reason, requestID, err)
}

func (coordinator *Coordinator) enqueueCredentialCleanup(ctx context.Context, server connection, credentials Credentials, reason,
	requestID string, deleteErr error) {
	if enqueueErr := coordinator.store.EnqueueNextcloudCredentialCleanup(ctx, server.URL(), server.ownNetwork,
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
	attempted, failures := 0, 0
	for _, cleanup := range cleanups {
		if ctx.Err() != nil {
			break
		}
		if err := coordinator.acquire(ctx); err != nil {
			return attempted, failures + 1, err
		}
		deleteErr := coordinator.servers.DeletePassword(ctx, nextcloudsettings.Server{
			URL: cleanup.ServerURL, OwnNetwork: cleanup.OwnNetwork,
		}, cleanup.LoginName, cleanup.AppPassword)
		coordinator.release()
		if deleteErr != nil && (errors.Is(ctx.Err(), context.Canceled) || errors.Is(deleteErr, nextcloudsettings.ErrSwitchedOff)) {
			break // The process stops or Nextcloud is off, which says nothing about the server.
		}
		attempted++
		if !coordinator.recordCleanup(ctx, cleanup, deleteErr == nil) {
			failures++
		}
	}
	return attempted, failures, nil
}

// recordCleanup stores how an attempt ended, also when it has used up the time
// of its pass. It reports whether the password is deleted for good.
func (coordinator *Coordinator) recordCleanup(ctx context.Context,
	cleanup identity.PendingNextcloudCredentialCleanup, deleted bool) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupRecordTimeout)
	defer cancel()
	if deleted {
		err := coordinator.store.MarkNextcloudCredentialCleanupComplete(ctx, cleanup.CleanupID)
		if err != nil {
			coordinator.logger.Warn("record unpersisted Nextcloud credential deletion",
				"cleanup_id", cleanup.CleanupID, "error", err)
		}
		return err == nil
	}
	if cleanup.AttemptCount+1 >= oldServerAttempts && coordinator.isOldServer(ctx, cleanup.ServerURL) {
		err := coordinator.store.AbandonNextcloudCredentialCleanup(ctx, cleanup.CleanupID)
		coordinator.logger.Warn("gave up deleting an app password from the old Nextcloud address",
			"cleanup_id", cleanup.CleanupID, "error", err)
	} else if err := coordinator.store.RecordNextcloudCredentialCleanupFailure(ctx, cleanup.CleanupID, "remote_delete_failed"); err != nil {
		coordinator.logger.Warn("record unpersisted Nextcloud cleanup failure",
			"cleanup_id", cleanup.CleanupID, "error", err)
	}
	return false
}

func (coordinator *Coordinator) failFlow(ctx context.Context, poll identity.NextcloudPoll, code, requestID string) {
	if err := coordinator.store.FailNextcloudFlow(ctx, poll, code, requestID); err != nil && !errors.Is(err, identity.ErrConflict) {
		coordinator.logger.Warn("record Nextcloud flow failure", "request_id", requestID, "error", err)
	}
}

// TestServer returns the version of the Nextcloud at an address, before an
// administrator saves it.
func (coordinator *Coordinator) TestServer(ctx context.Context, server nextcloudsettings.Server) (string, error) {
	if err := coordinator.acquire(ctx); err != nil {
		return "", err
	}
	defer coordinator.release()
	return coordinator.servers.Test(ctx, server)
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

// isOldServer looks at the setting again, because somebody can save the old
// address once more while passwords are being deleted.
func (coordinator *Coordinator) isOldServer(ctx context.Context, address string) bool {
	saved, err := coordinator.servers.Connect(ctx)
	return err == nil && saved.URL() != address
}

func clearPending(cleanups []identity.PendingNextcloudCredentialCleanup) {
	for index := range cleanups {
		clearBytes(cleanups[index].AppPassword)
	}
}
