package nextcloud

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestCoordinatorStartAndPendingPollKeepRemoteSecretsServerSide(t *testing.T) {
	t.Parallel()
	pollToken := []byte("01234567890123456789012345678901")
	client := &fakeProtocol{serverURL: "https://cloud.example.test", remoteFlow: RemoteFlow{
		LoginURL: "https://cloud.example.test/login", PollURL: "https://cloud.example.test/poll", PollToken: pollToken,
	}, pollErr: ErrPending}
	store := &fakeStore{}
	store.create = func(_ context.Context, _ *identity.Session, server, loginURL, pollURL string,
		token []byte, _ string) (identity.NextcloudFlow, string, error) {
		if server != client.serverURL || loginURL != client.remoteFlow.LoginURL || pollURL != client.remoteFlow.PollURL ||
			string(token) != "01234567890123456789012345678901" {
			t.Fatalf("unexpected persisted flow input")
		}
		return identity.NextcloudFlow{ID: testFlowID, Intent: identity.NextcloudFlowIntentLogin,
			LoginURL: loginURL, ExpiresAt: time.Now().Add(time.Minute)}, testBrowserSecret, nil
	}
	acquiredToken := []byte("abcdefghijklmnopqrstuvwxyzABCDEF")
	store.acquire = func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error) {
		return identity.NextcloudPoll{FlowID: testFlowID, Intent: identity.NextcloudFlowIntentLogin,
			PollURL: client.remoteFlow.PollURL, PollToken: acquiredToken}, nil
	}
	coordinator := newTestCoordinator(t, store, client)
	started, err := coordinator.StartFlow(context.Background(), nil, "request")
	if err != nil || started.Flow.ID != testFlowID || started.BrowserSecret != testBrowserSecret {
		t.Fatalf("StartFlow() = %+v, %v", started, err)
	}
	if !allZero(pollToken) {
		t.Fatal("remote poll token was not cleared after persistence")
	}
	result, err := coordinator.PollFlow(context.Background(), nil, testFlowID, testBrowserSecret, "test", "request")
	if err != nil || !result.Pending {
		t.Fatalf("PollFlow() = %+v, %v", result, err)
	}
	if !allZero(acquiredToken) {
		t.Fatal("decrypted poll token was not cleared")
	}
}

func TestCoordinatorCancelsFlowWithoutRemoteCall(t *testing.T) {
	t.Parallel()
	store := &fakeStore{}
	cancelled := false
	store.cancel = func(_ context.Context, session *identity.Session, flowID, browserSecret, requestID string) error {
		cancelled = session == nil && flowID == testFlowID && browserSecret == testBrowserSecret && requestID == "request"
		return nil
	}
	client := &fakeProtocol{serverURL: "https://cloud.example.test"}
	coordinator := newTestCoordinator(t, store, client)
	if err := coordinator.CancelFlow(context.Background(), nil, testFlowID, testBrowserSecret, "request"); err != nil || !cancelled {
		t.Fatalf("CancelFlow() error=%v cancelled=%t", err, cancelled)
	}
	if client.deleted != 0 {
		t.Fatalf("CancelFlow() contacted remote delete %d times", client.deleted)
	}
}

func TestCoordinatorBindsDefaultThenExactFlowPin(t *testing.T) {
	t.Parallel()
	client := &fakeProtocol{serverURL: "https://cloud.example.test", remoteFlow: RemoteFlow{
		LoginURL: "https://cloud.example.test/login", PollURL: "https://cloud.example.test/poll",
		PollToken: []byte("01234567890123456789012345678901"),
	}, pollErr: ErrPending}
	binder := &recordingOriginBinder{client: client, defaultID: "00000000-0000-4000-8000-000000000010"}
	store := &fakeStore{}
	store.create = func(_ context.Context, _ *identity.Session, server, loginURL, pollURL string, token []byte, _ string) (identity.NextcloudFlow, string, error) {
		return identity.NextcloudFlow{ID: testFlowID, Intent: identity.NextcloudFlowIntentLogin, LoginURL: loginURL}, testBrowserSecret, nil
	}
	store.acquire = func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error) {
		return identity.NextcloudPoll{FlowID: testFlowID, Intent: identity.NextcloudFlowIntentLogin,
			OriginRevisionID: "00000000-0000-4000-8000-000000000011", ExpectedServerURL: client.serverURL,
			PollURL: client.serverURL + "/poll", PollToken: []byte("abcdefghijklmnopqrstuvwxyzABCDEF")}, nil
	}
	coordinator, err := newCoordinator(store, binder, fakeValidationCleanupBinder{}, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.StartFlow(context.Background(), nil, "request"); err != nil {
		t.Fatalf("StartFlow() = %v", err)
	}
	result, err := coordinator.PollFlow(context.Background(), nil, testFlowID, testBrowserSecret, "browser", "request")
	if err != nil || !result.Pending {
		t.Fatalf("PollFlow() = %+v, %v", result, err)
	}
	if got, want := binder.defaultCalls, 1; got != want {
		t.Fatalf("default binds = %d, want %d", got, want)
	}
	if got, want := binder.pinned, []string{"00000000-0000-4000-8000-000000000011"}; len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("pinned binds = %v, want %v", got, want)
	}
}

func TestCoordinatorCompletesAndCleansCredentialRotation(t *testing.T) {
	t.Parallel()
	newPassword := []byte("new-nextcloud-app-password")
	retiredPassword := []byte("retired-nextcloud-app-password")
	client := &fakeProtocol{
		serverURL:   "https://cloud.example.test",
		credentials: Credentials{Server: "https://cloud.example.test", LoginName: "nc-user", AppPassword: newPassword},
		account: Account{ServerURL: "https://cloud.example.test", UserID: "canonical-user", LoginName: "nc-user",
			DisplayName: "NC User", Capabilities: map[string]any{"version": map[string]any{"major": 34}}},
	}
	store := &fakeStore{}
	store.acquire = successfulAcquire(client.serverURL)
	store.complete = func(_ context.Context, _ identity.NextcloudPoll, input identity.NextcloudAccountInput,
		password []byte, _, _ string) (identity.ConnectorAccount, *identity.IssuedSession, error) {
		if input.UserID != "canonical-user" || string(password) != "new-nextcloud-app-password" {
			t.Fatalf("unexpected completion input: %+v", input)
		}
		return identity.ConnectorAccount{ID: testConnectorID, ServerURL: client.serverURL, State: "active"}, nil, nil
	}
	store.retired = func(_ context.Context, connectorID string, _ int) ([]identity.RetiredConnectorCredential, error) {
		if connectorID != testConnectorID {
			t.Fatalf("cleanup connector = %q", connectorID)
		}
		return []identity.RetiredConnectorCredential{{
			CredentialID: testCredentialID, ConnectorID: testConnectorID, ServerURL: client.serverURL,
			LoginName: "nc-user", AppPassword: retiredPassword,
		}}, nil
	}
	store.markRevoked = func(_ context.Context, credentialID string) error {
		if credentialID != testCredentialID {
			t.Fatalf("marked credential = %q", credentialID)
		}
		store.marked++
		return nil
	}
	coordinator := newTestCoordinator(t, store, client)
	result, err := coordinator.PollFlow(context.Background(), nil, testFlowID, testBrowserSecret, "browser", "request")
	if err != nil || result.Pending || result.Connector.ID != testConnectorID {
		t.Fatalf("PollFlow() = %+v, %v", result, err)
	}
	if client.deleted != 1 || store.marked != 1 || !allZero(newPassword) || !allZero(retiredPassword) {
		t.Fatalf("cleanup deleted=%d marked=%d newCleared=%t oldCleared=%t",
			client.deleted, store.marked, allZero(newPassword), allZero(retiredPassword))
	}
}

func TestCoordinatorDisposesUnpersistedCredentialAndFailsFlow(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name      string
		verifyErr error
		storeErr  error
	}{
		{name: "verification", verifyErr: ErrUnauthorized},
		{name: "completion", storeErr: identity.ErrUnlinkedIdentity},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			password := []byte("unpersisted-app-password")
			client := &fakeProtocol{serverURL: "https://cloud.example.test",
				credentials: Credentials{Server: "https://cloud.example.test", LoginName: "nc-user", AppPassword: password},
				account:     Account{ServerURL: "https://cloud.example.test", UserID: "nc-user", LoginName: "nc-user"},
				verifyErr:   testCase.verifyErr}
			store := &fakeStore{completeErr: testCase.storeErr}
			store.acquire = successfulAcquire(client.serverURL)
			coordinator := newTestCoordinator(t, store, client)
			_, err := coordinator.PollFlow(context.Background(), nil, testFlowID, testBrowserSecret, "browser", "request")
			if err == nil {
				t.Fatal("PollFlow() unexpectedly succeeded")
			}
			if client.deleted != 1 || store.failed != 1 || !allZero(password) {
				t.Fatalf("cleanup deleted=%d failed=%d passwordCleared=%t", client.deleted, store.failed, allZero(password))
			}
		})
	}
}

func TestCoordinatorQueuesCredentialWhenImmediateDeletionFails(t *testing.T) {
	t.Parallel()
	password := []byte("unpersisted-app-password")
	client := &fakeProtocol{
		serverURL:   "https://cloud.example.test",
		credentials: Credentials{Server: "https://cloud.example.test", LoginName: "nc-user", AppPassword: password},
		account:     Account{ServerURL: "https://cloud.example.test", UserID: "nc-user", LoginName: "nc-user"},
		deleteErr:   errors.New("network unavailable"),
	}
	store := &fakeStore{completeErr: identity.ErrUnlinkedIdentity}
	store.acquire = successfulAcquire(client.serverURL)
	enqueued := false
	store.enqueue = func(_ context.Context, serverURL, loginName string, appPassword []byte, reason string) error {
		enqueued = serverURL == client.serverURL && loginName == "nc-user" &&
			string(appPassword) == "unpersisted-app-password" && reason == "persistence_failed"
		return nil
	}
	coordinator := newTestCoordinator(t, store, client)
	_, err := coordinator.PollFlow(context.Background(), nil, testFlowID, testBrowserSecret, "browser", "request")
	if !errors.Is(err, identity.ErrUnlinkedIdentity) || !enqueued || !allZero(password) {
		t.Fatalf("PollFlow()=%v enqueued=%t passwordCleared=%t", err, enqueued, allZero(password))
	}
}

func TestCoordinatorDisconnectClosesLocalAccessBeforeRemoteCleanup(t *testing.T) {
	t.Parallel()
	order := make([]string, 0, 2)
	client := &fakeProtocol{serverURL: "https://cloud.example.test", onDelete: func() { order = append(order, "remote") }}
	store := &fakeStore{}
	store.revoke = func(context.Context, identity.Session, string, string) error {
		order = append(order, "local")
		return nil
	}
	store.retired = func(context.Context, string, int) ([]identity.RetiredConnectorCredential, error) {
		return []identity.RetiredConnectorCredential{{
			CredentialID: testCredentialID, ConnectorID: testConnectorID, ServerURL: client.serverURL,
			LoginName: "nc-user", AppPassword: []byte("retired-app-password"),
		}}, nil
	}
	coordinator := newTestCoordinator(t, store, client)
	result, err := coordinator.Disconnect(context.Background(), identity.Session{}, testConnectorID, "request")
	if err != nil || result.RemoteCleanupPending || len(order) != 2 || order[0] != "local" || order[1] != "remote" {
		t.Fatalf("Disconnect() = %+v, %v, order=%v", result, err, order)
	}
}

const (
	testFlowID        = "11111111-1111-4111-8111-111111111111"
	testConnectorID   = "22222222-2222-4222-8222-222222222222"
	testCredentialID  = "33333333-3333-4333-8333-333333333333"
	testBrowserSecret = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

type fakeProtocol struct {
	serverURL   string
	remoteFlow  RemoteFlow
	credentials Credentials
	pollErr     error
	account     Account
	verifyErr   error
	deleteErr   error
	deleted     int
	onDelete    func()
}

func (client *fakeProtocol) ServerURL() string { return client.serverURL }
func (client *fakeProtocol) StartFlow(context.Context) (RemoteFlow, error) {
	return client.remoteFlow, nil
}
func (client *fakeProtocol) Poll(context.Context, string, []byte) (Credentials, error) {
	return client.credentials, client.pollErr
}
func (client *fakeProtocol) VerifyAccount(context.Context, Credentials) (Account, error) {
	return client.account, client.verifyErr
}
func (client *fakeProtocol) DeleteAppPassword(context.Context, string, []byte) error {
	client.deleted++
	if client.onDelete != nil {
		client.onDelete()
	}
	return client.deleteErr
}

type fakeStore struct {
	create                         func(context.Context, *identity.Session, string, string, string, []byte, string) (identity.NextcloudFlow, string, error)
	cancel                         func(context.Context, *identity.Session, string, string, string) error
	acquire                        func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error)
	complete                       func(context.Context, identity.NextcloudPoll, identity.NextcloudAccountInput, []byte, string, string) (identity.ConnectorAccount, *identity.IssuedSession, error)
	completeErr                    error
	revoke                         func(context.Context, identity.Session, string, string) error
	retired                        func(context.Context, string, int) ([]identity.RetiredConnectorCredential, error)
	markRevoked                    func(context.Context, string) error
	enqueue                        func(context.Context, string, string, []byte, string) error
	pending                        func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error)
	markCleanup                    func(context.Context, string) error
	recordFail                     func(context.Context, string, string) error
	acquireValidationCleanup       func(context.Context, string, string) (identity.ValidationCleanupClaim, error)
	revalidateValidationCleanup    func(context.Context, identity.ValidationCleanupAuthority, string) error
	completeValidationCleanup      func(context.Context, identity.ValidationCleanupAuthority, string) error
	recordValidationCleanupFailure func(context.Context, identity.ValidationCleanupAuthority, string, string) error
	validationCleanupDeleted       func(context.Context, identity.ValidationCleanupAuthority) (bool, error)
	failed                         int
	marked                         int
}

func (store *fakeStore) CreateNextcloudFlow(ctx context.Context, session *identity.Session, _ nextcloudorigin.Fence, server, loginURL,
	pollURL string, token []byte, requestID string) (identity.NextcloudFlow, string, error) {
	return store.create(ctx, session, server, loginURL, pollURL, token, requestID)
}
func (store *fakeStore) CancelNextcloudFlow(ctx context.Context, session *identity.Session, flowID,
	browserSecret, requestID string) error {
	if store.cancel == nil {
		return nil
	}
	return store.cancel(ctx, session, flowID, browserSecret, requestID)
}
func (store *fakeStore) AcquireNextcloudFlow(ctx context.Context, session *identity.Session, flowID,
	secret string) (identity.NextcloudPoll, error) {
	poll, err := store.acquire(ctx, session, flowID, secret)
	if poll.OriginRevisionID == "" {
		poll.OriginRevisionID = testOriginRevisionID
	}
	if poll.ExpectedServerURL == "" && poll.PollURL != "" {
		poll.ExpectedServerURL = poll.PollURL[:len(poll.PollURL)-len("/poll")]
	}
	return poll, err
}
func (store *fakeStore) FailNextcloudFlow(context.Context, nextcloudorigin.Fence, identity.NextcloudPoll, string, string) error {
	store.failed++
	return nil
}
func (store *fakeStore) CompleteNextcloudFlow(ctx context.Context, _ nextcloudorigin.Fence, poll identity.NextcloudPoll,
	input identity.NextcloudAccountInput, password []byte, label, requestID string) (identity.ConnectorAccount, *identity.IssuedSession, error) {
	if store.complete != nil {
		return store.complete(ctx, poll, input, password, label, requestID)
	}
	return identity.ConnectorAccount{}, nil, store.completeErr
}
func (store *fakeStore) ListConnectorAccounts(context.Context, string) ([]identity.ConnectorAccount, error) {
	return nil, nil
}
func (store *fakeStore) RevokeNextcloudConnector(ctx context.Context, session identity.Session,
	connectorID, requestID string) error {
	return store.revoke(ctx, session, connectorID, requestID)
}
func (store *fakeStore) LoadRetiredNextcloudCredentials(ctx context.Context, connectorID string,
	limit int) ([]identity.RetiredConnectorCredential, error) {
	if store.retired == nil {
		return nil, nil
	}
	return store.retired(ctx, connectorID, limit)
}
func (store *fakeStore) MarkRetiredNextcloudCredentialRevoked(ctx context.Context, _ nextcloudorigin.Fence, credentialID string) error {
	if store.markRevoked == nil {
		return nil
	}
	return store.markRevoked(ctx, credentialID)
}
func (store *fakeStore) EnqueueNextcloudCredentialCleanup(ctx context.Context, _ string, serverURL, loginName string,
	password []byte, reason string) error {
	if store.enqueue == nil {
		return nil
	}
	return store.enqueue(ctx, serverURL, loginName, password, reason)
}
func (store *fakeStore) LoadPendingNextcloudCredentialCleanups(ctx context.Context,
	limit int) ([]identity.PendingNextcloudCredentialCleanup, error) {
	if store.pending == nil {
		return nil, nil
	}
	return store.pending(ctx, limit)
}
func (store *fakeStore) MarkNextcloudCredentialCleanupComplete(ctx context.Context, _ nextcloudorigin.Fence, cleanupID string) error {
	if store.markCleanup == nil {
		return nil
	}
	return store.markCleanup(ctx, cleanupID)
}
func (store *fakeStore) RecordNextcloudCredentialCleanupFailure(ctx context.Context, _ nextcloudorigin.Fence, cleanupID,
	errorCode string) error {
	if store.recordFail == nil {
		return nil
	}
	return store.recordFail(ctx, cleanupID, errorCode)
}

func (store *fakeStore) AcquireNextcloudOriginValidationCleanup(ctx context.Context, attemptID, cleanupID string) (identity.ValidationCleanupClaim, error) {
	if store.acquireValidationCleanup != nil {
		return store.acquireValidationCleanup(ctx, attemptID, cleanupID)
	}
	return identity.ValidationCleanupClaim{}, identity.ErrConflict
}

func (store *fakeStore) RevalidateNextcloudOriginValidationCleanup(ctx context.Context, authority identity.ValidationCleanupAuthority, claimID string) error {
	if store.revalidateValidationCleanup != nil {
		return store.revalidateValidationCleanup(ctx, authority, claimID)
	}
	return nil
}

func (store *fakeStore) CompleteNextcloudOriginValidationCleanup(ctx context.Context, authority identity.ValidationCleanupAuthority, claimID string) error {
	if store.completeValidationCleanup != nil {
		return store.completeValidationCleanup(ctx, authority, claimID)
	}
	return nil
}

func (store *fakeStore) RecordNextcloudOriginValidationCleanupFailure(ctx context.Context, authority identity.ValidationCleanupAuthority, claimID, code string) error {
	if store.recordValidationCleanupFailure != nil {
		return store.recordValidationCleanupFailure(ctx, authority, claimID, code)
	}
	return nil
}

func (store *fakeStore) NextcloudOriginValidationCleanupDeleted(ctx context.Context, authority identity.ValidationCleanupAuthority) (bool, error) {
	if store.validationCleanupDeleted != nil {
		return store.validationCleanupDeleted(ctx, authority)
	}
	return false, nil
}

type cleanupGateRecorder struct {
	claim     identity.ValidationCleanupClaim
	calls     int
	deleteErr error
	deleted   int
	closed    int
}

type cleanupBindingRecorder struct{ gate *cleanupGateRecorder }

func (gate *cleanupGateRecorder) Bind(_ context.Context, claim identity.ValidationCleanupClaim) (ValidationCleanupBinding, error) {
	gate.calls++
	gate.claim = claim
	return &cleanupBindingRecorder{gate: gate}, nil
}

func (binding *cleanupBindingRecorder) Delete(context.Context) error {
	binding.gate.deleted++
	return binding.gate.deleteErr
}

func (binding *cleanupBindingRecorder) Close() error {
	binding.gate.closed++
	return nil
}

func TestCoordinatorCleanupRoutesValidationObligationThroughClaimGate(t *testing.T) {
	password := []byte("loaded-connector-buffer")
	claimPassword := []byte("acquired-validation-secret")
	authority := identity.ValidationCleanupAuthority{CleanupID: "cleanup-17", AttemptID: "attempt-23", LoginName: "validation-user", SecretHash: "hash"}
	store := &fakeStore{
		pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
			return []identity.PendingNextcloudCredentialCleanup{{CleanupID: authority.CleanupID, CleanupScope: identity.NextcloudCleanupScopeOriginValidation,
				OriginValidationAttemptID: authority.AttemptID, AppPassword: password}}, nil
		},
		acquireValidationCleanup: func(_ context.Context, attemptID, cleanupID string) (identity.ValidationCleanupClaim, error) {
			if attemptID != authority.AttemptID || cleanupID != authority.CleanupID {
				t.Fatalf("acquire scope = %q/%q, want exact pending row", attemptID, cleanupID)
			}
			return identity.ValidationCleanupClaim{Authority: authority, ClaimID: "claim-31", AppPassword: claimPassword}, nil
		},
		completeValidationCleanup: func(_ context.Context, got identity.ValidationCleanupAuthority, claimID string) error {
			if got != authority || claimID != "claim-31" {
				t.Fatalf("completed authority/claim = %+v/%q", got, claimID)
			}
			return nil
		},
	}
	active := &recordingOriginBinder{client: &fakeProtocol{serverURL: "https://active.example.test"}, defaultID: testOriginRevisionID}
	cleanup := &cleanupGateRecorder{}
	coordinator, err := newCoordinator(store, active, cleanup, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if err != nil {
		t.Fatal(err)
	}
	loaded, failures, err := coordinator.cleanupPending(context.Background(), 10)
	if err != nil || loaded != 1 || failures != 0 || cleanup.calls != 1 || cleanup.deleted != 1 || cleanup.closed != 1 {
		t.Fatalf("cleanupPending=(%d,%d,%v) gate=(%d,%d,%d)", loaded, failures, err, cleanup.calls, cleanup.deleted, cleanup.closed)
	}
	if len(active.pinned) != 0 {
		t.Fatalf("validation cleanup used active BindPinned %v", active.pinned)
	}
	if cleanup.claim.Authority != authority || cleanup.claim.ClaimID != "claim-31" || !allZero(password) || !allZero(claimPassword) {
		t.Fatal("validation cleanup did not route the exact claim or wipe loaded/acquired plaintext")
	}
}

func TestCoordinatorCleanupReconcilesExactDeletedValidationObligationAfterDeleteError(t *testing.T) {
	loadedPassword := []byte("loaded-validation-buffer")
	claimPassword := []byte("acquired-validation-secret")
	authority := identity.ValidationCleanupAuthority{CleanupID: "cleanup-61", AttemptID: "attempt-63", LoginName: "validation-user", SecretHash: "fixed-secret-hash"}
	deletedReads := 0
	completeCalls := 0
	failureCalls := 0
	store := &fakeStore{
		pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
			return []identity.PendingNextcloudCredentialCleanup{{CleanupID: authority.CleanupID,
				CleanupScope: identity.NextcloudCleanupScopeOriginValidation, OriginValidationAttemptID: authority.AttemptID,
				AppPassword: loadedPassword}}, nil
		},
		acquireValidationCleanup: func(_ context.Context, attemptID, cleanupID string) (identity.ValidationCleanupClaim, error) {
			if attemptID != authority.AttemptID || cleanupID != authority.CleanupID {
				t.Fatalf("acquired obligation = %q/%q, want exact pending row", attemptID, cleanupID)
			}
			return identity.ValidationCleanupClaim{Authority: authority, ClaimID: "claim-67", AppPassword: claimPassword}, nil
		},
		validationCleanupDeleted: func(_ context.Context, got identity.ValidationCleanupAuthority) (bool, error) {
			deletedReads++
			if got != authority {
				t.Fatalf("reconciled authority = %+v, want exact immutable tuple", got)
			}
			return true, nil
		},
		completeValidationCleanup: func(context.Context, identity.ValidationCleanupAuthority, string) error {
			completeCalls++
			return errors.New("already-deleted path should not complete again")
		},
		recordValidationCleanupFailure: func(context.Context, identity.ValidationCleanupAuthority, string, string) error {
			failureCalls++
			return nil
		},
	}
	active := &recordingOriginBinder{client: &fakeProtocol{serverURL: "https://active.example.test"}, defaultID: testOriginRevisionID}
	cleanup := &cleanupGateRecorder{deleteErr: ErrUnauthorized}
	coordinator, err := newCoordinator(store, active, cleanup, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if err != nil {
		t.Fatal(err)
	}
	loaded, failures, err := coordinator.cleanupPending(context.Background(), 10)
	if err != nil || loaded != 1 || failures != 0 {
		t.Fatalf("cleanupPending=(%d,%d,%v), want (1,0,nil)", loaded, failures, err)
	}
	if cleanup.calls != 1 || cleanup.deleted != 1 || cleanup.closed != 1 || deletedReads != 1 || completeCalls != 0 || failureCalls != 0 {
		t.Fatalf("exact deleted reconciliation: binds=%d deletes=%d closes=%d readbacks=%d completions=%d failures=%d",
			cleanup.calls, cleanup.deleted, cleanup.closed, deletedReads, completeCalls, failureCalls)
	}
	if len(active.pinned) != 0 || !allZero(loadedPassword) || !allZero(claimPassword) || cleanup.claim.Authority != authority || cleanup.claim.ClaimID != "claim-67" {
		t.Fatal("reconciliation used active origin authority, lost the exact claim, or retained plaintext")
	}
}

func TestCoordinatorCleanupTreatsLiveClaimConflictAsBusyDeferral(t *testing.T) {
	store := &fakeStore{
		pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
			return []identity.PendingNextcloudCredentialCleanup{{CleanupID: "cleanup-41", CleanupScope: identity.NextcloudCleanupScopeOriginValidation,
				OriginValidationAttemptID: "attempt-43", AppPassword: []byte("loaded-secret-buffer")}}, nil
		},
		acquireValidationCleanup: func(context.Context, string, string) (identity.ValidationCleanupClaim, error) {
			return identity.ValidationCleanupClaim{}, identity.ErrConflict
		},
	}
	active := &recordingOriginBinder{client: &fakeProtocol{serverURL: "https://active.example.test"}, defaultID: testOriginRevisionID}
	cleanup := &cleanupGateRecorder{}
	coordinator, err := newCoordinator(store, active, cleanup, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if err != nil {
		t.Fatal(err)
	}
	loaded, failures, err := coordinator.cleanupPending(context.Background(), 10)
	if err != nil || loaded != 1 || failures != 0 || cleanup.calls != 0 || len(active.pinned) != 0 {
		t.Fatalf("busy cleanup=(%d,%d,%v), cleanup binds=%d active pins=%v", loaded, failures, err, cleanup.calls, active.pinned)
	}
}

func TestCoordinatorCleanupAcquiresSemaphoreBeforeValidationClaim(t *testing.T) {
	acquireCalls := 0
	store := &fakeStore{
		pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
			return []identity.PendingNextcloudCredentialCleanup{{CleanupID: "cleanup-51", CleanupScope: identity.NextcloudCleanupScopeOriginValidation,
				OriginValidationAttemptID: "attempt-53"}}, nil
		},
		acquireValidationCleanup: func(context.Context, string, string) (identity.ValidationCleanupClaim, error) {
			acquireCalls++
			return identity.ValidationCleanupClaim{}, nil
		},
	}
	coordinator, err := newCoordinator(store, fakeOriginBinder{}, &cleanupGateRecorder{}, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.slots <- struct{}{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = coordinator.cleanupPending(ctx, 10)
	if err != nil || acquireCalls != 0 {
		t.Fatalf("claim acquisition calls=%d after semaphore denial, err=%v", acquireCalls, err)
	}
}

func TestCoordinatorCleanupKeepsConnectorCredentialOnActiveOriginPath(t *testing.T) {
	client := &fakeProtocol{serverURL: "https://connector.example.test"}
	store := &fakeStore{
		pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
			return []identity.PendingNextcloudCredentialCleanup{{CleanupID: "connector-cleanup", CleanupScope: identity.NextcloudCleanupScopeConnector,
				OriginRevisionID: testOriginRevisionID, ServerURL: client.serverURL, LoginName: "connector-user",
				AppPassword: []byte("connector-secret-buffer")}}, nil
		},
		markCleanup: func(context.Context, string) error { return nil },
	}
	active := &recordingOriginBinder{client: client, defaultID: testOriginRevisionID}
	cleanup := &cleanupGateRecorder{}
	coordinator, err := newCoordinator(store, active, cleanup, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	loaded, failures, err := coordinator.cleanupPending(context.Background(), 10)
	if err != nil || loaded != 1 || failures != 0 || client.deleted != 1 || len(active.pinned) != 1 || cleanup.calls != 0 {
		t.Fatalf("connector cleanup=(%d,%d,%v) deletes=%d pins=%v validation binds=%d", loaded, failures, err, client.deleted, active.pinned, cleanup.calls)
	}
}

func successfulAcquire(server string) func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error) {
	return func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error) {
		return identity.NextcloudPoll{FlowID: testFlowID, Intent: identity.NextcloudFlowIntentLogin,
			ExpectedServerURL: server, PollURL: server + "/poll", PollToken: []byte("abcdefghijklmnopqrstuvwxyzABCDEF")}, nil
	}
}

func newTestCoordinator(t *testing.T, store Store, client protocolClient) *Coordinator {
	t.Helper()
	coordinator, err := newCoordinator(store, fakeOriginBinder{client: client}, fakeValidationCleanupBinder{}, slog.New(slog.NewTextHandler(io.Discard, nil)), 2)
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

const testOriginRevisionID = "00000000-0000-4000-8000-000000000099"

type fakeOriginBinder struct{ client protocolClient }

type fakeValidationCleanupBinder struct{}

func (fakeValidationCleanupBinder) Bind(context.Context, identity.ValidationCleanupClaim) (ValidationCleanupBinding, error) {
	return nil, ErrOriginUnavailable
}

func (binder fakeOriginBinder) BindDefault(context.Context) (boundProtocol, error) {
	return binder.bind(testOriginRevisionID)
}

func (binder fakeOriginBinder) BindPinned(_ context.Context, revisionID string) (boundProtocol, error) {
	if revisionID == "" {
		revisionID = testOriginRevisionID
	}
	return binder.bind(revisionID)
}

func (binder fakeOriginBinder) bind(revisionID string) (boundProtocol, error) {
	if binder.client == nil || binder.client.ServerURL() == "" {
		return boundProtocol{}, ErrOriginUnavailable
	}
	return boundProtocol{client: binder.client, fence: nextcloudorigin.Fence{
		OriginRevisionID: revisionID, CanonicalOrigin: binder.client.ServerURL(),
	}}, nil
}

type recordingOriginBinder struct {
	client       protocolClient
	defaultID    string
	defaultCalls int
	pinned       []string
}

func (binder *recordingOriginBinder) BindDefault(context.Context) (boundProtocol, error) {
	binder.defaultCalls++
	return fakeOriginBinder{client: binder.client}.bind(binder.defaultID)
}

func (binder *recordingOriginBinder) BindPinned(_ context.Context, revisionID string) (boundProtocol, error) {
	binder.pinned = append(binder.pinned, revisionID)
	return fakeOriginBinder{client: binder.client}.bind(revisionID)
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}
