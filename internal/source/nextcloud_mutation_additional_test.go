package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
			_, err := send(coordinator, request)
			if !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
				t.Fatalf("the request = %v, want remote-truth uncertainty", err)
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
		wantLook   error
	}{
		{name: "zero matches", wantDelete: 1},
		{name: "duplicate matches", trash: []nextcloud.DAVTrashEntry{
			{Href: "/one", FileID: request.FileID, Filename: request.Name, OriginalLocation: request.Path},
			{Href: "/two", FileID: request.FileID, Filename: request.Name, OriginalLocation: request.Path},
		}, wantDelete: 1, wantLook: sourcemutation.ErrRemoteTruthUncertain},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := request
			client := &flexibleMutationDAV{
				stat:  nextcloud.DAVObjectStat{Path: request.Path, FileID: request.FileID, ETag: request.ETag, Bytes: request.Bytes, Permissions: "D"},
				trash: test.trash,
			}
			coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
			_, err := send(coordinator, request)
			if !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
				t.Fatalf("trash correlation error=%v, want uncertainty", err)
			}
			if client.deleted != test.wantDelete {
				t.Fatalf("delete calls=%d, want %d", client.deleted, test.wantDelete)
			}
			request.Reconcile = true
			if _, err := coordinator.LookForNextcloudMutation(context.Background(), request); !errors.Is(err, test.wantLook) || client.deleted != test.wantDelete {
				t.Fatalf("a look = %v after %d deletes, want %v and no other request", err, client.deleted, test.wantLook)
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
	execution, err := send(coordinator, restore)
	evidence := execution.Evidence
	if err != nil {
		t.Fatalf("%v (trash=%d restore=%d stat=%d root=%d)", err, client.trashCalls, client.restored, client.statCalls, client.rootCalls)
	}
	if client.restored != 1 || evidence.ObservedPath != "/restored-a.jpg" || evidence.ObservedName != "restored-a.jpg" || evidence.ObservedMediaType != restore.MediaType {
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
		if _, err := send(coordinator, request); !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
			t.Fatalf("restore remote error=%v, want uncertainty", err)
		}
		if client.restored != 1 {
			t.Fatalf("restore calls=%d, want one request before deferred reconciliation", client.restored)
		}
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

// A look only reports. Whether it decides depends on the age of the request.
func TestALookSaysWhereTheFileIs(t *testing.T) {
	trash := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, Reconcile: true, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D",
	}
	restore := trash
	restore.Operation, restore.TrashHref = sourcemutation.Restore, "/trash/a.d17"
	item := []nextcloud.DAVTrashEntry{{Href: "/trash/a.d17", FileID: "17", Filename: "a.jpg", OriginalLocation: "photos/a.jpg"}}
	unchanged := nextcloud.DAVObjectStat{Path: "/photos/a.jpg", FileID: "17", ETag: `"etag"`, Bytes: 11, Permissions: "D"}
	edited, another := unchanged, unchanged
	edited.ETag, edited.Bytes = `"edited"`, 12
	another.FileID = "18"
	length := int64(12)
	inRoot := []nextcloud.DAVEntry{{Path: "/a (1).jpg", Name: "a (1).jpg", FileID: "17", ETag: `"edited"`, MediaType: "image/jpeg", ContentLength: &length}}
	for _, test := range []struct {
		name       string
		request    sourcemutation.NextcloudMutationRequest
		client     *flexibleMutationDAV
		want       error
		notApplied bool
		inPlace    bool
		path       string
		bytes      int64
	}{
		{name: "trashed", request: trash, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound, trash: item}, path: "/photos/a.jpg", bytes: 11},
		{name: "not trashed", request: trash, client: &flexibleMutationDAV{stat: unchanged}, notApplied: true, path: "/photos/a.jpg", bytes: 11},
		{name: "not trashed and edited", request: trash, client: &flexibleMutationDAV{stat: edited}, want: sourcemutation.ErrNoRemoteTrace, inPlace: true},
		{name: "another file in its place", request: trash, client: &flexibleMutationDAV{stat: another}, want: sourcemutation.ErrNoRemoteTrace},
		{name: "neither in place nor in the trash", request: trash, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound}, want: sourcemutation.ErrNoRemoteTrace},
		{name: "deleted for good, without a trash", request: trash, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound, trashErr: nextcloud.ErrDAVNotFound}, want: sourcemutation.ErrNoRemoteTrace},
		{name: "no answer about the trash", request: trash, client: &flexibleMutationDAV{stat: unchanged, trashErr: errors.New("timeout")}, want: sourcemutation.ErrRemoteTruthUncertain},
		{name: "no answer about its place", request: trash, client: &flexibleMutationDAV{statErr: errors.New("timeout")}, want: sourcemutation.ErrRemoteTruthUncertain},

		{name: "restored", request: restore, client: &flexibleMutationDAV{stat: unchanged}, path: "/photos/a.jpg", bytes: 11},
		{name: "restored and edited", request: restore, client: &flexibleMutationDAV{stat: edited}, path: "/photos/a.jpg", bytes: 12},
		{name: "restored elsewhere and edited", request: restore, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound, root: inRoot}, path: "/a (1).jpg", bytes: 12},
		{name: "restored elsewhere and moved on before the look", request: restore, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound, root: inRoot, taken: true}, want: sourcemutation.ErrRemoteTruthUncertain},
		{name: "not restored", request: restore, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound, trash: item}, notApplied: true, path: "/photos/a.jpg", bytes: 11},
		{name: "not restored, another file in its place", request: restore, client: &flexibleMutationDAV{stat: another, trash: item}, notApplied: true, path: "/photos/a.jpg", bytes: 11},
		{name: "neither restored nor in the trash", request: restore, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound}, want: sourcemutation.ErrNoRemoteTrace},
		{name: "no answer about the folder", request: restore, client: &flexibleMutationDAV{statErr: errors.New("timeout"), trash: item}, want: sourcemutation.ErrRemoteTruthUncertain},
		{name: "no answer about the trash of a restore", request: restore, client: &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound, trashErr: errors.New("timeout")}, want: sourcemutation.ErrRemoteTruthUncertain},
	} {
		t.Run(test.name, func(t *testing.T) {
			coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: test.client}, slots: make(chan struct{}, 1)}
			execution, err := coordinator.LookForNextcloudMutation(t.Context(), test.request)
			evidence := execution.Evidence
			if !errors.Is(err, test.want) || evidence.NotApplied != test.notApplied || execution.InPlace != test.inPlace ||
				evidence.ObservedPath != test.path || evidence.ObservedBytes != test.bytes {
				t.Fatalf("LookForNextcloudMutation() = %+v, %v", execution, err)
			}
			if test.client.deleted != 0 || test.client.restored != 0 {
				t.Fatal("a look sent a request")
			}
			if execution.Publication == nil {
				t.Fatal("what a look found cannot be stored without the server it came from")
			}
		})
	}
}

// A request that somebody made before the account was connected again is not
// sent with the new password.
func TestAnotherPasswordOnlyLooks(t *testing.T) {
	loader := additionalMutationCredentialLoader{credential: identity.ConnectorCredential{
		Account:   identity.ConnectorAccount{ID: "connector", Provider: "nextcloud", State: "active", ExternalSubject: "remote-user"},
		LoginName: "login", AppPassword: []byte("another-secret"), Replaced: true,
	}}
	client := &flexibleMutationDAV{}
	coordinator := &Coordinator{credentials: loader, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
	request := sourcemutation.NextcloudMutationRequest{Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17", Path: "/photos/a.jpg"}
	if _, err := send(coordinator, request); !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) || client.deleted != 0 {
		t.Fatalf("the request = %v after %d deletes", err, client.deleted)
	}
}

// Nextcloud no longer accepts the password that a request was sent with. A later
// look can only use another one if this one is not used again.
func TestARejectedPasswordIsRemembered(t *testing.T) {
	look := sourcemutation.NextcloudMutationRequest{Operation: sourcemutation.Trash, Reconcile: true, ConnectorID: "connector",
		CredentialID: "credential", FileID: "17", Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D"}
	restore, unsent := look, look
	restore.Operation, restore.TrashHref = sourcemutation.Restore, "/trash/a.d17"
	unsent.Reconcile = false
	for _, test := range []struct {
		name     string
		request  sourcemutation.NextcloudMutationRequest
		replaced bool
		want     string
	}{
		{"look for a trashed file", look, false, "credential"},
		{"look for a restored file", restore, false, "credential"},
		{"look with the new password", look, true, "present"},
		{"send", unsent, false, "credential"},
	} {
		t.Run(test.name, func(t *testing.T) {
			forgotten := ""
			loader := additionalMutationCredentialLoader{credential: identity.ConnectorCredential{
				ID:        test.want,
				Account:   identity.ConnectorAccount{ID: "connector", Provider: "nextcloud", State: "active", ExternalSubject: "remote-user"},
				LoginName: "login", AppPassword: []byte("worker-secret"), Replaced: test.replaced,
			}, forgotten: &forgotten}
			client := &flexibleMutationDAV{statErr: nextcloud.ErrUnauthorized, trashErr: nextcloud.ErrUnauthorized, deleteErr: nextcloud.ErrUnauthorized}
			coordinator := &Coordinator{credentials: loader, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
			ask := coordinator.LookForNextcloudMutation
			if !test.request.Reconcile {
				ask = func(_ context.Context, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationExecution, error) {
					return send(coordinator, request)
				}
			}
			if _, err := ask(t.Context(), test.request); !errors.Is(err, sourcemutation.ErrRemoteTruthUncertain) {
				t.Fatalf("LookForNextcloudMutation() = %v", err)
			}
			if forgotten != test.want {
				t.Fatalf("forgot %q, want %q", forgotten, test.want)
			}
		})
	}
}

// Only a definite refusal says that nothing happened. After every other error
// the request may still have been carried out.
func TestTheAnswerToADeleteOrMove(t *testing.T) {
	status := func(code int) error { return &nextcloud.DAVRemoteError{Operation: "delete", StatusCode: code} }
	for _, test := range []struct {
		name   string
		answer error
		want   error
	}{
		{"400", status(http.StatusBadRequest), sourcemutation.ErrRefused},
		{"401", nextcloud.ErrUnauthorized, sourcemutation.ErrRefused},
		{"403", nextcloud.ErrDAVForbidden, sourcemutation.ErrRefused},
		{"405", status(http.StatusMethodNotAllowed), sourcemutation.ErrRefused},
		{"409", status(http.StatusConflict), sourcemutation.ErrRefused},
		{"412", nextcloud.ErrDAVPrecondition, sourcemutation.ErrRefused},
		{"415", status(http.StatusUnsupportedMediaType), sourcemutation.ErrRefused},
		{"507", nextcloud.ErrDAVInsufficientStorage, sourcemutation.ErrRefused},
		{"423", status(http.StatusLocked), sourcemutation.ErrBusy},
		{"429", status(http.StatusTooManyRequests), sourcemutation.ErrBusy},
		{"404", nextcloud.ErrDAVNotFound, sourcemutation.ErrRemoteTruthUncertain},
		{"500", status(http.StatusInternalServerError), sourcemutation.ErrRemoteTruthUncertain},
		{"502", status(http.StatusBadGateway), sourcemutation.ErrRemoteTruthUncertain},
		{"timeout", context.DeadlineExceeded, sourcemutation.ErrRemoteTruthUncertain},
	} {
		for _, operation := range []sourcemutation.Operation{sourcemutation.Trash, sourcemutation.Restore} {
			t.Run(string(operation)+" "+test.name, func(t *testing.T) {
				client := &flexibleMutationDAV{
					stat:      nextcloud.DAVObjectStat{Path: "/photos/a.jpg", FileID: "17", ETag: `"etag"`, Bytes: 11, Permissions: "D"},
					trash:     []nextcloud.DAVTrashEntry{{Href: "/trash/a.d17", FileID: "17", Filename: "a.jpg", OriginalLocation: "photos/a.jpg"}},
					deleteErr: fmt.Errorf("request: %w", test.answer), restoreErr: fmt.Errorf("request: %w", test.answer),
				}
				request := sourcemutation.NextcloudMutationRequest{
					Operation: operation, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
					Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D",
				}
				if operation == sourcemutation.Restore {
					request.TrashHref = "/trash/a.d17"
				}
				coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
				execution, err := coordinator.PreflightAndExecuteNextcloudMutation(t.Context(), request, func(context.Context) error { return nil })
				if !errors.Is(err, test.want) || !strings.Contains(err.Error(), test.answer.Error()) || client.deleted+client.restored != 1 || execution.Publication == nil {
					t.Fatalf("PreflightAndExecuteNextcloudMutation() = %+v, %v after %d requests, want %v", execution, err, client.deleted+client.restored, test.want)
				}
			})
		}
	}
}

// send asks for a move as the worker does.
func send(coordinator *Coordinator, request sourcemutation.NextcloudMutationRequest) (sourcemutation.NextcloudMutationExecution, error) {
	return coordinator.PreflightAndExecuteNextcloudMutation(context.Background(), request, func(context.Context) error { return nil })
}

// An administrator can switch the trash of Nextcloud off while the gallery still
// knows it from the day when the account was connected. A DELETE would then be for
// good.
func TestNothingIsDeletedWithoutATrash(t *testing.T) {
	request := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D",
	}
	client := &flexibleMutationDAV{
		stat:  nextcloud.DAVObjectStat{Path: "/photos/a.jpg", FileID: "17", ETag: `"etag"`, Bytes: 11, Permissions: "D"},
		trash: []nextcloud.DAVTrashEntry{{Href: "/a.d17", FileID: "17", Filename: "a.jpg", OriginalLocation: "/photos/a.jpg"}},
	}
	coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
	for _, test := range []struct {
		when    string
		off     bool
		offErr  error
		want    error
		deletes int
	}{
		{"with a trash", false, nil, nil, 1},
		{"after somebody has switched it off", true, nil, sourcemutation.ErrNoTrash, 1},
		{"when Nextcloud does not say whether it has one", false, errors.New("timeout"), sourcemutation.ErrRemoteTruthUncertain, 1},
		{"with a password that is refused", false, nextcloud.ErrUnauthorized, nextcloud.ErrUnauthorized, 1},
		{"after somebody has switched it on again", false, nil, nil, 2},
	} {
		client.noTrash, client.noTrashErr = test.off, test.offErr
		marked := false
		execution, err := coordinator.PreflightAndExecuteNextcloudMutation(t.Context(), request, func(context.Context) error {
			marked = true
			return nil
		})
		if !errors.Is(err, test.want) || client.deleted != test.deletes || marked != (test.want == nil) || execution.Publication == nil {
			t.Fatalf("%s: %+v, %v, marked=%t, after %d deletes", test.when, execution, err, marked, client.deleted)
		}
	}
}

// Nextcloud calls every RAW format by the same name, and has none for some new
// ones. The gallery has names of its own, and what it knows about a file stays.
func TestTheTypeThatNextcloudReportsDoesNotMatter(t *testing.T) {
	for _, format := range []string{"image/x-carlina-nef", "image/x-carlina-cr3", "image/jxl"} {
		request := sourcemutation.NextcloudMutationRequest{
			Operation: sourcemutation.Trash, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
			Path: "/photos/a.raw", Name: "a.raw", ETag: `"etag"`, Bytes: 11, MediaType: format, Permissions: "D",
		}
		client := &flexibleMutationDAV{
			stat:  nextcloud.DAVObjectStat{Path: "/photos/a.raw", FileID: "17", ETag: `"etag"`, Bytes: 11, Permissions: "D"},
			trash: []nextcloud.DAVTrashEntry{{Href: "/a.d17", FileID: "17", Filename: "a.raw", OriginalLocation: "/photos/a.raw"}},
		}
		coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
		if execution, err := send(coordinator, request); err != nil || client.deleted != 1 || execution.Evidence.ObservedMediaType != format {
			t.Errorf("trash a file of type %s: %+v, %v", format, execution.Evidence, err)
		}
		request.Operation, request.TrashHref = sourcemutation.Restore, "/a.d17"
		if execution, err := send(coordinator, request); err != nil || client.restored != 1 || execution.Evidence.ObservedMediaType != format {
			t.Errorf("restore a file of type %s: %+v, %v", format, execution.Evidence, err)
		}
	}
}

// One strange item in the trash is no reason to know nothing about the others. It
// is one to doubt that a file is gone, if it can be this file.
func TestAStrangeItemInTheTrash(t *testing.T) {
	look := sourcemutation.NextcloudMutationRequest{
		Operation: sourcemutation.Trash, Reconcile: true, ConnectorID: "connector", CredentialID: "credential", FileID: "17",
		Path: "/photos/a.jpg", Name: "a.jpg", ETag: `"etag"`, Bytes: 11, MediaType: "image/jpeg", Permissions: "D",
	}
	item := nextcloud.DAVTrashEntry{Href: "/a.d17", FileID: "17", Filename: "a.jpg", OriginalLocation: "/photos/a.jpg"}
	for _, test := range []struct {
		name  string
		trash []nextcloud.DAVTrashEntry
		want  error
	}{
		{"beside the file", []nextcloud.DAVTrashEntry{{Unreadable: true}, item, {Unreadable: true, FileID: "99"}}, nil},
		{"of another file", []nextcloud.DAVTrashEntry{{Unreadable: true, FileID: "99"}}, sourcemutation.ErrNoRemoteTrace},
		{"of a file without an ID", []nextcloud.DAVTrashEntry{{Unreadable: true}}, sourcemutation.ErrRemoteTruthUncertain},
		{"of this file", []nextcloud.DAVTrashEntry{{Unreadable: true, FileID: "17"}}, sourcemutation.ErrRemoteTruthUncertain},
	} {
		client := &flexibleMutationDAV{statErr: nextcloud.ErrDAVNotFound, trash: test.trash}
		coordinator := &Coordinator{credentials: mutationCredentialLoader{}, nextcloud: testDAVBinder{client: client}, slots: make(chan struct{}, 1)}
		if _, err := coordinator.LookForNextcloudMutation(t.Context(), look); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", test.name, err, test.want)
		}
	}
}

type additionalMutationCredentialLoader struct {
	credential identity.ConnectorCredential
	forgotten  *string
}

func (l additionalMutationCredentialLoader) RecordRejectedNextcloudPassword(_ context.Context, _ identity.Publication, credentialID string) error {
	*l.forgotten = credentialID
	return nil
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
	davClient
	stat     nextcloud.DAVObjectStat
	statErr  error
	trash    []nextcloud.DAVTrashEntry
	trashErr error
	root     []nextcloud.DAVEntry
	// taken says that another file is there by the time somebody looks.
	taken      bool
	restoreErr error
	deleteErr  error
	noTrash    bool
	noTrashErr error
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
		id := m.root[0].FileID
		if m.taken {
			id = "99"
		}
		return nextcloud.DAVObjectStat{Path: request.Path, FileID: id, ETag: m.root[0].ETag, Bytes: *m.root[0].ContentLength, Permissions: "D"}, nil
	}
	if m.stat.Permissions == "" {
		m.stat.Permissions = "D"
	}
	return m.stat, m.statErr
}

func (m *flexibleMutationDAV) KeepsDeletedFiles(context.Context, string, []byte) (bool, error) {
	return !m.noTrash, m.noTrashErr
}

func (m *flexibleMutationDAV) DeleteDAVObject(context.Context, string, string, []byte, nextcloud.DAVDeleteRequest) error {
	m.deleted++
	return m.deleteErr
}

func (m *flexibleMutationDAV) ListDAVTrash(context.Context, string, string, []byte) ([]nextcloud.DAVTrashEntry, error) {
	m.trashCalls++
	return m.trash, m.trashErr
}

func (m *flexibleMutationDAV) RestoreDAVTrashObject(context.Context, string, string, []byte, nextcloud.DAVTrashEntry) error {
	m.restored++
	return m.restoreErr
}
