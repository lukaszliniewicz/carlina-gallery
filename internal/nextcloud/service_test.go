package nextcloud

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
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

func TestCoordinatorPollsTheServerThatStartedTheFlow(t *testing.T) {
	t.Parallel()
	client := &fakeProtocol{serverURL: "https://new.example.test", pollErr: ErrPending}
	password := []byte("abcdefghijklmnopqrstuvwxyzABCDEF")
	store := &fakeStore{acquire: func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error) {
		return identity.NextcloudPoll{FlowID: testFlowID, Intent: identity.NextcloudFlowIntentLogin,
			ExpectedServerURL: "https://old.example.test", PollURL: "https://old.example.test/poll", PollToken: password}, nil
	}}
	_, err := newTestCoordinator(t, store, client).PollFlow(t.Context(), nil, testFlowID, testBrowserSecret, "browser", "request")
	if !errors.Is(err, nextcloudsettings.ErrChanged) || client.polled != 0 || !allZero(password) {
		t.Fatalf("PollFlow() = %v after %d polls, token cleared: %t", err, client.polled, allZero(password))
	}
}

func TestCoordinatorGivesUpOnTheOldServerOnly(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, server string
		attempts     int
		want         string
	}{
		{"old server, early", "https://old.example.test", oldServerAttempts - 2, "retry"},
		{"old server, last attempt", "https://old.example.test", oldServerAttempts - 1, "give up"},
		{"saved server, after many attempts", "https://cloud.example.test", 500, "retry"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := ""
			store := &fakeStore{
				pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
					return []identity.PendingNextcloudCredentialCleanup{{CleanupID: "cleanup", ServerURL: test.server,
						LoginName: "nc-user", AppPassword: []byte("old-app-password"), AttemptCount: test.attempts}}, nil
				},
				recordFail: func(context.Context, string, string) error { got += "retry"; return nil },
				abandon:    func(context.Context, string) error { got += "give up"; return nil },
			}
			client := &fakeProtocol{serverURL: "https://cloud.example.test", deleteErr: errors.New("not reachable")}
			if _, failures, err := newTestCoordinator(t, store, client).cleanupPending(t.Context(), 10); err != nil || failures != 1 || got != test.want {
				t.Fatalf("cleanupPending() = %d failures, %v, then %q, want %q", failures, err, got, test.want)
			}
		})
	}
}

func TestCoordinatorLooksAtTheSettingAgainBeforeItGivesUp(t *testing.T) {
	t.Parallel()
	const oldServer = "https://old.example.test"
	for _, test := range []struct {
		name, savedMeanwhile string
		answer               error
		want                 string
		attempted            int
	}{
		{"the old address is saved again", oldServer, errors.New("not reachable"), "retry", 1},
		{"Nextcloud is switched off", "", nextcloudsettings.ErrSwitchedOff, "", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := ""
			client := &fakeProtocol{serverURL: "https://cloud.example.test", deleteErr: test.answer}
			store := &fakeStore{
				pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
					client.serverURL = test.savedMeanwhile
					return []identity.PendingNextcloudCredentialCleanup{{CleanupID: "cleanup", ServerURL: oldServer,
						LoginName: "nc-user", AppPassword: []byte("old-app-password"), AttemptCount: oldServerAttempts - 1}}, nil
				},
				recordFail: func(context.Context, string, string) error { got += "retry"; return nil },
				abandon:    func(context.Context, string) error { got += "give up"; return nil },
			}
			if attempted, _, err := newTestCoordinator(t, store, client).cleanupPending(t.Context(), 10); err != nil || got != test.want || attempted != test.attempted {
				t.Fatalf("cleanupPending() = %d attempts, %v, then %q, want %d and %q", attempted, err, got, test.attempted, test.want)
			}
		})
	}
}

// An old server can accept a connection and then say nothing. The password that
// uses up the time of a pass has had its attempt. The others have not.
func TestAServerThatHangsDoesNotHoldUpTheOthers(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		stop bool
		want string
	}{
		{"the time of the pass is over", false, "first"},
		{"the process stops", true, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				counted := ""
				store := &fakeStore{
					retired: func(context.Context, string, int) ([]identity.RetiredConnectorCredential, error) { return nil, nil },
					pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
						return []identity.PendingNextcloudCredentialCleanup{
							{CleanupID: "first", ServerURL: "https://old.example.test"}, {CleanupID: "second", ServerURL: "https://old.example.test"},
						}, nil
					},
					recordFail: func(ctx context.Context, cleanupID, _ string) error {
						if ctx.Err() == nil {
							counted += cleanupID
						}
						return ctx.Err()
					},
				}
				coordinator := newTestCoordinator(t, store, &fakeProtocol{serverURL: "https://cloud.example.test"})
				coordinator.servers = hangingConnector{fakeConnector{client: &fakeProtocol{serverURL: "https://cloud.example.test"}}}
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				if test.stop {
					time.AfterFunc(time.Second, stop)
				}
				coordinator.runCleanupPass(ctx)
				if counted != test.want {
					t.Fatalf("an attempt was counted for %q, want %q", counted, test.want)
				}
			})
		})
	}
}

type hangingConnector struct{ fakeConnector }

func (hangingConnector) DeletePassword(ctx context.Context, _ nextcloudsettings.Server, _ string, _ []byte) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestCoordinatorLeavesTheServerAloneWhileNextcloudIsOff(t *testing.T) {
	t.Parallel()
	client := &fakeProtocol{}
	store := &fakeStore{
		left:   true,
		revoke: func(context.Context, identity.Session, string, string) error { return nil },
		retired: func(context.Context, string, int) ([]identity.RetiredConnectorCredential, error) {
			return []identity.RetiredConnectorCredential{{CredentialID: testCredentialID, ServerURL: "https://cloud.example.test",
				LoginName: "nc-user", AppPassword: []byte("retired-app-password")}}, nil
		},
		pending: func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error) {
			t.Error("a cleanup was loaded")
			return nil, nil
		},
	}
	coordinator := newTestCoordinator(t, store, client)
	if _, err := coordinator.StartFlow(t.Context(), nil, "request"); !errors.Is(err, nextcloudsettings.ErrSwitchedOff) {
		t.Fatalf("StartFlow() = %v", err)
	}
	result, err := coordinator.Disconnect(t.Context(), identity.Session{}, testConnectorID, "request")
	if err != nil || !result.RemoteCleanupPending {
		t.Fatalf("Disconnect() = %+v, %v", result, err)
	}
	coordinator.runCleanupPass(t.Context())
	if client.deleted != 0 {
		t.Fatalf("%d requests reached the server", client.deleted)
	}
}

func TestAPasswordThatCannotBeDeletedWaits(t *testing.T) {
	t.Parallel()
	client := &fakeProtocol{serverURL: "https://cloud.example.test", deleteErr: errors.New("not reachable")}
	store := &fakeStore{
		retired: func(context.Context, string, int) ([]identity.RetiredConnectorCredential, error) {
			return []identity.RetiredConnectorCredential{{CredentialID: testCredentialID, ServerURL: client.serverURL,
				LoginName: "nc-user", AppPassword: []byte("retired-app-password")}}, nil
		},
		markRevoked: func(context.Context, string) error {
			t.Error("the password counts as deleted")
			return nil
		},
	}
	coordinator := newTestCoordinator(t, store, client)
	if _, failures, err := coordinator.cleanupRetired(t.Context(), "", 10); err != nil || failures != 1 ||
		len(store.waiting) != 1 || store.waiting[0] != testCredentialID {
		t.Fatalf("cleanupRetired() = %d failures, %v, and %q wait", failures, err, store.waiting)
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
	// An earlier password waits for its next attempt, so this pass did not get it.
	store.left = true
	if result, err := coordinator.Disconnect(context.Background(), identity.Session{}, testConnectorID, "request"); err != nil || !result.RemoteCleanupPending {
		t.Fatalf("Disconnect() with a password that waits = %+v, %v", result, err)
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
	polled      int
	onDelete    func()
}

func (client *fakeProtocol) StartFlow(context.Context) (RemoteFlow, error) {
	return client.remoteFlow, nil
}
func (client *fakeProtocol) Poll(context.Context, string, []byte) (Credentials, error) {
	client.polled++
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
	create      func(context.Context, *identity.Session, string, string, string, []byte, string) (identity.NextcloudFlow, string, error)
	cancel      func(context.Context, *identity.Session, string, string, string) error
	acquire     func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error)
	complete    func(context.Context, identity.NextcloudPoll, identity.NextcloudAccountInput, []byte, string, string) (identity.ConnectorAccount, *identity.IssuedSession, error)
	completeErr error
	revoke      func(context.Context, identity.Session, string, string) error
	retired     func(context.Context, string, int) ([]identity.RetiredConnectorCredential, error)
	// left says that Nextcloud still knows an old password afterwards.
	left        bool
	markRevoked func(context.Context, string) error
	enqueue     func(context.Context, string, string, []byte, string) error
	pending     func(context.Context, int) ([]identity.PendingNextcloudCredentialCleanup, error)
	markCleanup func(context.Context, string) error
	recordFail  func(context.Context, string, string) error
	abandon     func(context.Context, string) error
	failed      int
	marked      int
	waiting     []string
}

func (store *fakeStore) CreateNextcloudFlow(ctx context.Context, session *identity.Session, server identity.NextcloudServer, loginURL,
	pollURL string, token []byte, requestID string) (identity.NextcloudFlow, string, error) {
	return store.create(ctx, session, server.URL(), loginURL, pollURL, token, requestID)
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
	if poll.ExpectedServerURL == "" && poll.PollURL != "" {
		poll.ExpectedServerURL = poll.PollURL[:len(poll.PollURL)-len("/poll")]
	}
	return poll, err
}
func (store *fakeStore) FailNextcloudFlow(context.Context, identity.NextcloudPoll, string, string) error {
	store.failed++
	return nil
}
func (store *fakeStore) CompleteNextcloudFlow(ctx context.Context, _ identity.NextcloudServer, poll identity.NextcloudPoll,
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
func (store *fakeStore) HasRetiredNextcloudCredentials(context.Context, string) (bool, error) {
	return store.left, nil
}
func (store *fakeStore) RecordRetiredNextcloudCredentialFailure(_ context.Context, credentialID string) error {
	store.waiting = append(store.waiting, credentialID)
	return nil
}

func (store *fakeStore) MarkRetiredNextcloudCredentialRevoked(ctx context.Context, credentialID string) error {
	if store.markRevoked == nil {
		return nil
	}
	return store.markRevoked(ctx, credentialID)
}
func (store *fakeStore) EnqueueNextcloudCredentialCleanup(ctx context.Context, serverURL string, _ bool, loginName string,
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
func (store *fakeStore) MarkNextcloudCredentialCleanupComplete(ctx context.Context, cleanupID string) error {
	if store.markCleanup == nil {
		return nil
	}
	return store.markCleanup(ctx, cleanupID)
}
func (store *fakeStore) RecordNextcloudCredentialCleanupFailure(ctx context.Context, cleanupID,
	errorCode string) error {
	if store.recordFail == nil {
		return nil
	}
	return store.recordFail(ctx, cleanupID, errorCode)
}

func (store *fakeStore) AbandonNextcloudCredentialCleanup(ctx context.Context, cleanupID string) error {
	return store.abandon(ctx, cleanupID)
}

func successfulAcquire(server string) func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error) {
	return func(context.Context, *identity.Session, string, string) (identity.NextcloudPoll, error) {
		return identity.NextcloudPoll{FlowID: testFlowID, Intent: identity.NextcloudFlowIntentLogin,
			ExpectedServerURL: server, PollURL: server + "/poll", PollToken: []byte("abcdefghijklmnopqrstuvwxyzABCDEF")}, nil
	}
}

func newTestCoordinator(t *testing.T, store Store, client *fakeProtocol) *Coordinator {
	t.Helper()
	coordinator, err := newCoordinator(store, fakeConnector{client: client}, slog.New(slog.NewTextHandler(io.Discard, nil)), 2)
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

// fakeConnector connects to the server of its client. Without an address,
// Nextcloud is off.
type fakeConnector struct{ client *fakeProtocol }

type fakeServer string

func (server fakeServer) URL() string { return string(server) }

func (fakeServer) Publish(context.Context, pgx.Tx) error { return nil }

func (connector fakeConnector) Connect(context.Context) (connection, error) {
	if connector.client.serverURL == "" {
		return connection{}, nextcloudsettings.ErrSwitchedOff
	}
	return connection{NextcloudServer: fakeServer(connector.client.serverURL), client: connector.client}, nil
}

func (connector fakeConnector) ConnectAccount(ctx context.Context, accountURL string) (connection, error) {
	made, err := connector.Connect(ctx)
	if err == nil && made.URL() != accountURL {
		return connection{}, nextcloudsettings.ErrChanged
	}
	return made, err
}

func (connector fakeConnector) DeletePassword(ctx context.Context, _ nextcloudsettings.Server, loginName string, password []byte) error {
	return connector.client.DeleteAppPassword(ctx, loginName, password)
}

func (fakeConnector) Test(context.Context, nextcloudsettings.Server) (string, error) { return "", nil }

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return true
}
