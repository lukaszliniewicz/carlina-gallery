package source

import (
	"context"
	"errors"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
)

func TestCoordinatorNextcloudMutationExactTrashAndRestore(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17", Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D"}
	client := &mutationDAV{stat: nextcloud.DAVObjectStat{Path: request.Path, FileID: request.FileID, ETag: request.ETag, Bytes: request.Bytes, MediaType: request.MediaType, Permissions: "D"}, trash: []nextcloud.DAVTrashEntry{{Href: "/a.d1", FileID: request.FileID, Filename: request.Name, OriginalLocation: "photos/a.jpg"}}}
	coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
	if err := coordinator.PreflightNextcloudMutation(context.Background(), request); err != nil {
		t.Fatalf("trash preflight: %v", err)
	}
	execution, err := coordinator.ExecuteNextcloudMutation(context.Background(), request)
	evidence := execution.Evidence
	if err != nil || client.deleted != 1 || evidence.PrivateHref != "/a.d1" || evidence.RemoteFileID != request.FileID {
		t.Fatalf("trash evidence=%+v deletes=%d err=%v", evidence, client.deleted, err)
	}
	request.Operation = sourcemutation.Restore
	request.TrashHref = "/a.d1"
	if err := coordinator.PreflightNextcloudMutation(context.Background(), request); err != nil {
		t.Fatalf("restore preflight: %v", err)
	}
	execution, err = coordinator.ExecuteNextcloudMutation(context.Background(), request)
	evidence = execution.Evidence
	if err != nil || client.restored != 1 || evidence.ObservedPath != request.Path || evidence.ObservedName != request.Name {
		t.Fatalf("restore evidence=%+v restores=%d err=%v", evidence, client.restored, err)
	}
}

func TestCoordinatorNextcloudMutationDefersAmbiguousTrash(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17", Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D"}
	client := &mutationDAV{stat: nextcloud.DAVObjectStat{Path: request.Path, FileID: request.FileID, ETag: request.ETag, Bytes: request.Bytes, MediaType: request.MediaType, Permissions: "D"}, trash: []nextcloud.DAVTrashEntry{{Href: "/one", FileID: request.FileID, Filename: request.Name, OriginalLocation: "photos/a.jpg"}, {Href: "/two", FileID: request.FileID, Filename: request.Name, OriginalLocation: "photos/a.jpg"}}}
	coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
	if err := coordinator.PreflightNextcloudMutation(context.Background(), request); err != nil {
		t.Fatalf("trash preflight: %v", err)
	}
	if _, err := coordinator.ExecuteNextcloudMutation(context.Background(), request); !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
		t.Fatalf("ambiguous trash error=%v, want remote-truth uncertainty", err)
	}
	if client.deleted != 1 {
		t.Fatalf("ambiguous correlation delete calls=%d, want one non-retried request", client.deleted)
	}
	request.Reconcile = true
	if _, err := coordinator.ExecuteNextcloudMutation(context.Background(), request); !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
		t.Fatalf("reconcile ambiguity error=%v, want remote-truth uncertainty", err)
	}
	if client.deleted != 1 {
		t.Fatalf("reconcile retried delete: %d calls", client.deleted)
	}
}

func TestCoordinatorNextcloudMutationReconcilesWithoutRepeatingDelete(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{Operation: sourcemutation.Trash, Reconcile: true, ConnectorID: "connector", CredentialID: "credential", FileID: "17", Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D"}
	client := &mutationDAV{stat: nextcloud.DAVObjectStat{}, trash: []nextcloud.DAVTrashEntry{{Href: "/a.d1", FileID: request.FileID, Filename: request.Name, OriginalLocation: "photos/a.jpg"}}}
	coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
	execution, err := coordinator.ExecuteNextcloudMutation(context.Background(), request)
	evidence := execution.Evidence
	if err != nil || client.deleted != 0 || evidence.PrivateHref != "/a.d1" {
		t.Fatalf("reconciled evidence=%+v deletes=%d err=%v", evidence, client.deleted, err)
	}
}

func TestExecuteNextcloudMutationReturnsPublicationOnlyAfterBoundDAV(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17", Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D"}
	client := &mutationDAV{stat: nextcloud.DAVObjectStat{Path: request.Path, FileID: request.FileID, ETag: request.ETag, Bytes: request.Bytes, MediaType: request.MediaType, Permissions: "D"}, trash: []nextcloud.DAVTrashEntry{{Href: "/a.d1", FileID: request.FileID, Filename: request.Name, OriginalLocation: "photos/a.jpg"}}}
	bound := 0
	coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{
		client: client,
		bind: func(_ context.Context, credential identity.ConnectorCredential) error {
			bound++
			if credential.Account.ID != request.ConnectorID {
				t.Fatalf("bound connector=%q, want %q", credential.Account.ID, request.ConnectorID)
			}
			return nil
		},
	}, slots: make(chan struct{}, 1)}
	execution, err := coordinator.ExecuteNextcloudMutation(t.Context(), request)
	if err != nil || execution.Publication == nil || execution.Evidence.RemoteFileID != request.FileID || client.deleted != 1 || bound != 1 {
		t.Fatalf("execution=%+v err=%v deletes=%d binds=%d", execution.Evidence, err, client.deleted, bound)
	}
}

type mutationCredentialLoader struct{}

func (mutationCredentialLoader) ForgetRejectedNextcloudPassword(context.Context, identity.Publication, string) error {
	return nil
}

func (mutationCredentialLoader) LoadNextcloudCredential(context.Context, identity.Session, string) (identity.ConnectorCredential, error) {
	return identity.ConnectorCredential{}, errors.New("not used")
}
func (mutationCredentialLoader) LoadNextcloudCredentialForWorker(context.Context, string) (identity.ConnectorCredential, error) {
	return identity.ConnectorCredential{Account: identity.ConnectorAccount{ID: "connector", Provider: "nextcloud", State: "active", ExternalSubject: "user", Capabilities: map[string]any{"files": map[string]any{"undelete": true}}}, LoginName: "login", AppPassword: []byte("1234567890123456")}, nil
}
func (mutationCredentialLoader) LoadNextcloudCredentialForPinnedMutation(ctx context.Context, connectorID, _ string) (identity.ConnectorCredential, error) {
	return mutationCredentialLoader{}.LoadNextcloudCredentialForWorker(ctx, connectorID)
}

type mutationDAV struct {
	davClient
	stat              nextcloud.DAVObjectStat
	trash             []nextcloud.DAVTrashEntry
	deleted, restored int
}

func (m *mutationDAV) ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error) {
	return nil, nil
}
func (m *mutationDAV) OpenDAVFile(context.Context, string, string, []byte, nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error) {
	return nextcloud.DAVFileResponse{}, errors.New("not used")
}
func (m *mutationDAV) StatDAVObject(context.Context, string, string, []byte, nextcloud.DAVObjectStatRequest) (nextcloud.DAVObjectStat, error) {
	if m.stat.MediaType == "" {
		m.stat.MediaType = "image/jpeg"
	}
	if m.stat.Permissions == "" {
		m.stat.Permissions = "D"
	}
	return m.stat, nil
}
func (m *mutationDAV) DeleteDAVObject(context.Context, string, string, []byte, nextcloud.DAVDeleteRequest) error {
	m.deleted++
	return nil
}
func (m *mutationDAV) ListDAVTrash(context.Context, string, string, []byte) ([]nextcloud.DAVTrashEntry, error) {
	return m.trash, nil
}
func (m *mutationDAV) RestoreDAVTrashObject(context.Context, string, string, []byte, nextcloud.DAVTrashEntry) error {
	m.restored++
	return nil
}
