package source

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

// These tests keep the remote-effect boundary explicit. A missing, stale or
// ambiguous observation is not a definite pre-send failure: the caller must
// leave the durable command pending for reconciliation and must never retry a
// possibly completed DAV request from this layer.
func TestCoordinatorNextcloudMutationRemoteTruthAndCredentialFences(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11,
		MediaType: "image/jpeg", Permissions: "D",
	}
	tests := []struct {
		name       string
		stat       nextcloud.DAVObjectStat
		statErr    error
		credential identity.ConnectorCredential
		wantDelete int
	}{
		{
			name: "stale file id is uncertain before delete",
			stat: nextcloud.DAVObjectStat{Path: request.Path, FileID: "other", ETag: request.ETag, Bytes: request.Bytes, Permissions: "D"},
		},
		{
			name:    "missing object is uncertain before delete",
			statErr: nextcloud.ErrDAVNotFound,
		},
		{
			name:       "inactive credential is fail closed",
			stat:       nextcloud.DAVObjectStat{Path: request.Path, FileID: request.FileID, ETag: request.ETag, Bytes: request.Bytes, Permissions: "D"},
			credential: identity.ConnectorCredential{Account: identity.ConnectorAccount{ID: request.ConnectorID, Provider: "nextcloud", State: "revoked", ExternalSubject: "remote-user"}, LoginName: "login", AppPassword: []byte("never-log-this-secret")},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			loader := additionalMutationCredentialLoader{}
			if test.credential.Account.ID != "" {
				loader.credential = test.credential
			}
			client := &flexibleMutationDAV{stat: test.stat, statErr: test.statErr}
			coordinator := &Coordinator{credentials: loader, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
			err := coordinator.PreflightNextcloudMutation(context.Background(), request)
			if !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
				t.Fatalf("PreflightNextcloudMutation() = %v, want remote-truth uncertainty", err)
			}
			if client.deleted != test.wantDelete {
				t.Fatalf("delete calls=%d, want %d", client.deleted, test.wantDelete)
			}
			if strings.Contains(err.Error(), "never-log-this-secret") || strings.Contains(err.Error(), request.Path) || strings.Contains(err.Error(), request.ETag) {
				t.Fatalf("remote error exposed private mutation facts: %v", err)
			}
		})
	}
}

func TestCoordinatorNextcloudMutationTrashCorrelationAndRestoreFallback(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11,
		MediaType: "image/jpeg", Permissions: "D",
	}
	for _, test := range []struct {
		name       string
		trash      []nextcloud.DAVTrashEntry
		wantDelete int
	}{
		{name: "zero matches", wantDelete: 1},
		{name: "duplicate matches", trash: []nextcloud.DAVTrashEntry{
			{Href: "/one", FileID: request.FileID, Filename: request.Name, OriginalLocation: request.Path},
			{Href: "/two", FileID: request.FileID, Filename: request.Name, OriginalLocation: request.Path},
		}, wantDelete: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := request
			client := &flexibleMutationDAV{
				stat:  nextcloud.DAVObjectStat{Path: request.Path, FileID: request.FileID, ETag: request.ETag, Bytes: request.Bytes, MediaType: request.MediaType, Permissions: "D"},
				trash: test.trash,
			}
			coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
			if err := coordinator.PreflightNextcloudMutation(context.Background(), request); err != nil {
				t.Fatalf("PreflightNextcloudMutation() = %v", err)
			}
			_, err := coordinator.ExecuteNextcloudMutation(context.Background(), request)
			if !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
				t.Fatalf("trash correlation error=%v, want uncertainty", err)
			}
			if client.deleted != test.wantDelete {
				t.Fatalf("delete calls=%d, want %d", client.deleted, test.wantDelete)
			}
			request.Reconcile = true
			_, reconcileErr := coordinator.ExecuteNextcloudMutation(context.Background(), request)
			if !errors.Is(reconcileErr, sourcemutation.ErrRemoteTruthUncertain) || client.deleted != test.wantDelete {
				t.Fatalf("reconcile error=%v delete calls=%d, want uncertainty and no retry", reconcileErr, client.deleted)
			}
		})
	}

	restore := request
	restore.Operation = sourcemutation.Restore
	restore.TrashHref = "/trash/a.d17"
	newLength := restore.Bytes
	client := &flexibleMutationDAV{
		trash:      []nextcloud.DAVTrashEntry{{Href: restore.TrashHref, FileID: restore.FileID, Filename: restore.Name, OriginalLocation: restore.Path}},
		restoreErr: nil,
		statErr:    nextcloud.ErrDAVNotFound,
		root:       []nextcloud.DAVEntry{{Path: "/restored-a.jpg", Name: "restored-a.jpg", FileID: restore.FileID, ETag: restore.ETag, MediaType: "image/heic", ContentLength: &newLength}},
	}
	coordinator := &Coordinator{credentials: additionalMutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
	if _, ok := any(client).(davMutationClient); !ok {
		t.Fatal("flexible DAV does not implement mutation client")
	}
	if err := coordinator.PreflightNextcloudMutation(context.Background(), restore); err != nil {
		t.Fatalf("restore preflight: %v", err)
	}
	execution, err := coordinator.ExecuteNextcloudMutation(context.Background(), restore)
	evidence := execution.Evidence
	if err != nil {
		t.Fatalf("%v (trash=%d restore=%d stat=%d root=%d)", err, client.trashCalls, client.restored, client.statCalls, client.rootCalls)
	}
	if client.restored != 1 || evidence.ObservedPath != "/restored-a.jpg" || evidence.ObservedName != "restored-a.jpg" || evidence.ObservedMediaType != "image/heic" {
		t.Fatalf("root fallback evidence=%+v restored=%d", evidence, client.restored)
	}
}

func TestCoordinatorNextcloudMutationRestoreConflictAndLostResponseDefer(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Restore, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11,
		MediaType: "image/jpeg", Permissions: "D", TrashHref: "/trash/a.d17",
	}
	for _, remoteErr := range []error{fmt.Errorf("conflict"), fmt.Errorf("insufficient storage")} {
		client := &flexibleMutationDAV{
			trash:      []nextcloud.DAVTrashEntry{{Href: request.TrashHref, FileID: request.FileID, Filename: request.Name, OriginalLocation: request.Path}},
			restoreErr: remoteErr,
		}
		coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
		if _, err := coordinator.ExecuteNextcloudMutation(context.Background(), request); !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
			t.Fatalf("restore remote error=%v, want uncertainty", err)
		}
		if client.restored != 1 {
			t.Fatalf("restore calls=%d, want one request before deferred reconciliation", client.restored)
		}
	}
}

func TestCoordinatorNextcloudMutationReconciliationDoesNotInferNotApplied(t *testing.T) {
	trashRequest := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, Reconcile: true, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D",
	}
	trashClient := &flexibleMutationDAV{stat: nextcloud.DAVObjectStat{Path: trashRequest.Path, FileID: trashRequest.FileID, ETag: trashRequest.ETag, Bytes: trashRequest.Bytes, Permissions: "D"}}
	coordinator := &Coordinator{credentials: additionalMutationCredentialLoader{}, nextcloud: testDAVBinder{client: trashClient}, slots: make(chan struct{}, 1)}
	_, err := coordinator.ExecuteNextcloudMutation(context.Background(), trashRequest)
	if !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) || trashClient.deleted != 0 {
		t.Fatalf("trash reconciliation error=%v deletes=%d, want uncertainty without retry", err, trashClient.deleted)
	}

	restoreRequest := trashRequest
	restoreRequest.Operation = sourcemutation.Restore
	restoreRequest.TrashHref = "/trash/a.d17"
	restoreClient := &flexibleMutationDAV{
		statErr: nextcloud.ErrDAVNotFound,
		trash:   []nextcloud.DAVTrashEntry{{Href: restoreRequest.TrashHref, FileID: restoreRequest.FileID, Filename: restoreRequest.Name, OriginalLocation: restoreRequest.Path}},
	}
	coordinator = &Coordinator{credentials: additionalMutationCredentialLoader{}, nextcloud: testDAVBinder{client: restoreClient}, slots: make(chan struct{}, 1)}
	_, err = coordinator.ExecuteNextcloudMutation(context.Background(), restoreRequest)
	if !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) || restoreClient.restored != 0 {
		t.Fatalf("restore reconciliation error=%v restores=%d, want uncertainty without retry", err, restoreClient.restored)
	}
}

// Nextcloud can be off, or be switched off at any moment before the request is
// sent. The worker has to see that, because it then waits instead of failing.
func TestAMutationThatIsNotSentKeepsTheReason(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D",
	}
	restore := request
	restore.Operation, restore.TrashHref = sourcemutation.Restore, "/trash/a.d17"
	off := fmt.Errorf("Propfind \"https://cloud.example.test/photos/a.jpg\": %w", nextcloudsettings.ErrSwitchedOff)
	for _, test := range []struct {
		name    string
		request sourcemutation.NextcloudMutationRequest
		binder  testDAVBinder
	}{
		{"connect", request, testDAVBinder{client: &flexibleMutationDAV{}, bind: func(context.Context, identity.ConnectorCredential) error { return off }}},
		{"look at the file", request, testDAVBinder{client: &flexibleMutationDAV{statErr: off}}},
		{"look into the trash", restore, testDAVBinder{client: &flexibleMutationDAV{trashErr: off}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: test.binder, slots: make(chan struct{}, 1)}
			_, err := coordinator.PreflightAndExecuteNextcloudMutation(t.Context(), test.request, func(context.Context) error {
				t.Error("the request was marked as sent")
				return nil
			})
			if !errors.Is(err, nextcloudsettings.ErrSwitchedOff) || !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
				t.Fatalf("PreflightAndExecuteNextcloudMutation() = %v", err)
			}
			if strings.Contains(err.Error(), "example.test") {
				t.Fatalf("the error names a private address: %v", err)
			}
		})
	}
}

// Once the password of a request is gone, nothing more can be learned than what
// Nextcloud shows now.
func TestCoordinatorNextcloudMutationReconcilesWithAnotherPassword(t *testing.T) {
	trash := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, Reconcile: true, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D",
	}
	restore := trash
	restore.Operation, restore.TrashHref = sourcemutation.Restore, "/trash/a.d17"
	notSent := trash
	notSent.Reconcile = false
	item := nextcloud.DAVTrashEntry{Href: "/trash/a.d17", FileID: "17", Filename: "a.jpg", OriginalLocation: "photos/a.jpg"}
	for _, test := range []struct {
		name    string
		request sourcemutation.NextcloudMutationRequest
		client  *flexibleMutationDAV
		want    error
	}{
		{"file in the trash", trash, &flexibleMutationDAV{trash: []nextcloud.DAVTrashEntry{item}}, nil},
		{"file not in the trash", trash, &flexibleMutationDAV{}, sourcemutation.ErrNoRemoteTrace},
		{"no answer about the trash", trash, &flexibleMutationDAV{trashErr: errors.New("timeout")}, sourcemutation.ErrRemoteTruthUncertain},
		{"file restored", restore, &flexibleMutationDAV{stat: nextcloud.DAVObjectStat{Path: "/photos/a.jpg", FileID: "17", Bytes: 11}}, nil},
		{"file not restored", restore, &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound}, sourcemutation.ErrNoRemoteTrace},
		{"no answer about the file", restore, &flexibleMutationDAV{statErr: errors.New("timeout")}, sourcemutation.ErrRemoteTruthUncertain},
		{"not sent yet", notSent, &flexibleMutationDAV{trash: []nextcloud.DAVTrashEntry{item}}, sourcemutation.ErrRemoteTruthUncertain},
	} {
		t.Run(test.name, func(t *testing.T) {
			loader := additionalMutationCredentialLoader{credential: identity.ConnectorCredential{
				Account:   identity.ConnectorAccount{ID: "connector", Provider: "nextcloud", State: "active", ExternalSubject: "remote-user"},
				LoginName: "login", AppPassword: []byte("another-secret"), Replaced: true,
			}}
			coordinator := &Coordinator{credentials: loader, nextcloud: testDAVBinder{client: test.client}, slots: make(chan struct{}, 1)}
			execution, err := coordinator.ExecuteNextcloudMutation(t.Context(), test.request)
			if !errors.Is(err, test.want) || test.client.deleted != 0 || test.client.restored != 0 {
				t.Fatalf("ExecuteNextcloudMutation() = %v after %d deletes and %d restores, want %v", err, test.client.deleted, test.client.restored, test.want)
			}
			if test.want == sourcemutation.ErrNoRemoteTrace && execution.Publication == nil {
				t.Fatal("giving up needs to know which server answered")
			}
		})
	}
}

type additionalMutationCredentialLoader struct {
	credential identity.ConnectorCredential
}

func (l additionalMutationCredentialLoader) LoadNextcloudCredential(context.Context, identity.Session, string) (identity.ConnectorCredential, error) {
	return identity.ConnectorCredential{}, errors.New("browser credential path is not used by worker")
}

func (l additionalMutationCredentialLoader) LoadNextcloudCredentialForWorker(context.Context, string) (identity.ConnectorCredential, error) {
	if l.credential.Account.ID != "" {
		return l.credential, nil
	}
	return identity.ConnectorCredential{Account: identity.ConnectorAccount{ID: "connector", Provider: "nextcloud", State: "active", ExternalSubject: "remote-user", Capabilities: map[string]any{"files": map[string]any{"undelete": true}}}, LoginName: "login", AppPassword: []byte("worker-secret")}, nil
}

func (l additionalMutationCredentialLoader) LoadNextcloudCredentialForPinnedMutation(ctx context.Context, connectorID, _ string) (identity.ConnectorCredential, error) {
	return l.LoadNextcloudCredentialForWorker(ctx, connectorID)
}

type flexibleMutationDAV struct {
	stat       nextcloud.DAVObjectStat
	statErr    error
	trash      []nextcloud.DAVTrashEntry
	trashErr   error
	root       []nextcloud.DAVEntry
	restoreErr error
	deleted    int
	restored   int
	trashCalls int
	statCalls  int
	rootCalls  int
}

func (m *flexibleMutationDAV) ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error) {
	m.rootCalls++
	return m.root, nil
}

func (m *flexibleMutationDAV) OpenDAVFile(context.Context, string, string, []byte, nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error) {
	return nextcloud.DAVFileResponse{}, errors.New("not used")
}

func (m *flexibleMutationDAV) StatDAVObject(_ context.Context, _ string, _ string, _ []byte, request nextcloud.DAVObjectStatRequest) (nextcloud.DAVObjectStat, error) {
	m.statCalls++
	if m.statErr != nil && request.Path != "/photos/a.jpg" && len(m.root) == 1 && m.root[0].ContentLength != nil {
		return nextcloud.DAVObjectStat{Path: request.Path, FileID: m.root[0].FileID, ETag: m.root[0].ETag, Bytes: *m.root[0].ContentLength, MediaType: m.root[0].MediaType, Permissions: "D"}, nil
	}
	if m.stat.MediaType == "" {
		m.stat.MediaType = "image/jpeg"
	}
	if m.stat.Permissions == "" {
		m.stat.Permissions = "D"
	}
	return m.stat, m.statErr
}

func (m *flexibleMutationDAV) DeleteDAVObject(context.Context, string, string, []byte, nextcloud.DAVDeleteRequest) error {
	m.deleted++
	return nil
}

func (m *flexibleMutationDAV) ListDAVTrash(context.Context, string, string, []byte) ([]nextcloud.DAVTrashEntry, error) {
	m.trashCalls++
	return m.trash, m.trashErr
}

func (m *flexibleMutationDAV) RestoreDAVTrashObject(context.Context, string, string, []byte, nextcloud.DAVTrashEntry) error {
	m.restored++
	return m.restoreErr
}
