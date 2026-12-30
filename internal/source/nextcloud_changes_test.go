package source

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

type lookCredentialLoader struct {
	credential identity.ConnectorCredential
	err        error
}

func (loader lookCredentialLoader) LoadNextcloudCredential(_ context.Context, _ identity.Session, id string) (identity.ConnectorCredential, error) {
	return loader.credentialFor(id)
}

func (loader lookCredentialLoader) LoadNextcloudCredentialForWorker(_ context.Context, id string) (identity.ConnectorCredential, error) {
	return loader.credentialFor(id)
}

func (loader lookCredentialLoader) credentialFor(id string) (identity.ConnectorCredential, error) {
	if loader.err != nil {
		return identity.ConnectorCredential{}, loader.err
	}
	var credential identity.ConnectorCredential
	if loader.credential.Account.ID != "" {
		credential = loader.credential
	} else {
		credential = identity.ConnectorCredential{
			Account:   identity.ConnectorAccount{ID: id, Provider: "nextcloud", State: "active", ExternalSubject: "user"},
			LoginName: "login", AppPassword: []byte("0123456789abcdef0123456789abcdef"),
		}
	}
	credential.AppPassword = append([]byte(nil), credential.AppPassword...)
	return credential, nil
}

type lookDAV struct {
	davClient
	lists    map[string][]nextcloud.DAVEntry
	listErrs map[string]error
	stats    map[string]nextcloud.DAVEntry
	statErrs map[string]error
	asked    []string
}

func (dav *lookDAV) ListDAVDirectory(_ context.Context, _, _ string, _ []byte, folder string) ([]nextcloud.DAVEntry, error) {
	dav.asked = append(dav.asked, "list "+folder)
	if err := dav.listErrs[folder]; err != nil {
		return nil, err
	}
	if entries, found := dav.lists[folder]; found {
		return entries, nil
	}
	return nil, nextcloud.ErrDAVNotFound
}

func (dav *lookDAV) StatDAVEntry(_ context.Context, _, _ string, _ []byte, path string) (nextcloud.DAVEntry, error) {
	dav.asked = append(dav.asked, "stat "+path)
	if err := dav.statErrs[path]; err != nil {
		return nextcloud.DAVEntry{}, err
	}
	if entry, found := dav.stats[path]; found {
		return entry, nil
	}
	return nextcloud.DAVEntry{}, nextcloud.ErrDAVNotFound
}

const lookAccount = "00000000-0000-4000-8000-000000000401"

func lookCoordinator(dav *lookDAV) *Coordinator {
	return &Coordinator{credentials: lookCredentialLoader{}, nextcloud: testDAVBinder{client: dav}, slots: make(chan struct{}, 1)}
}

func listed(entries ...string) []nextcloud.DAVEntry {
	all := make([]nextcloud.DAVEntry, 0, len(entries))
	for _, entry := range entries {
		all = append(all, nextcloud.DAVEntry{Path: entry})
	}
	return all
}

func wantReason(t *testing.T, err error, reason string) {
	t.Helper()
	var problem *announce.Problem
	if !errors.As(err, &problem) || problem.Reason != reason {
		t.Fatalf("error = %v, want reason %s", err, reason)
	}
}

// If somebody deletes a folder in Nextcloud after the gallery has moved a photo
// into it, the nearest folder above is listed and the other changes go on.
func TestLookAtChangesGoesOnWhenAFolderAboveIsGone(t *testing.T) {
	dav := &lookDAV{
		listErrs: map[string]error{"/Cloud/a": nextcloud.ErrDAVNotFound, "/Cloud/b": nextcloud.ErrDAVNotFound},
		lists:    map[string][]nextcloud.DAVEntry{"/Cloud": listed("/Cloud")},
	}
	coordinator := lookCoordinator(dav)
	err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/b/f.jpg", To: "/a/f.jpg"}})
	if err != nil {
		t.Fatalf("LookAtChanges() = %v, want no error", err)
	}
	if len(dav.asked) == 0 {
		t.Fatal("Nextcloud was not asked")
	}
}

func TestLookAtChangesListsOnlyWhenTheLinkedFolderItselfIsMissing(t *testing.T) {
	dav := &lookDAV{
		listErrs: map[string]error{"/Cloud": nextcloud.ErrDAVNotFound},
		lists:    map[string][]nextcloud.DAVEntry{"/": listed("/")},
	}
	coordinator := lookCoordinator(dav)
	err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/b/f.jpg", To: "/a/f.jpg"}})
	wantReason(t, err, announce.FolderMissing)
	for _, asked := range dav.asked {
		if asked == "list /" {
			t.Fatalf("asked above the linked folder: %v", dav.asked)
		}
	}
}

func TestLookAtChangesListsEachFolderOnceAndAsksDirectlyForNewPaths(t *testing.T) {
	dav := &lookDAV{lists: map[string][]nextcloud.DAVEntry{
		"/Cloud": listed("/Cloud", "/Cloud/other.jpg"),
	}}
	coordinator := lookCoordinator(dav)
	err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/a.jpg", To: "/b.jpg"}, {From: "/c.jpg", To: ""}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"list /Cloud", "stat /Cloud/b.jpg"}
	if strings.Join(dav.asked, "|") != strings.Join(want, "|") {
		t.Fatalf("asked %v, want %v", dav.asked, want)
	}
}

func TestLookAtChangesDoesNotStatAPathThatIsListed(t *testing.T) {
	dav := &lookDAV{lists: map[string][]nextcloud.DAVEntry{
		"/Cloud": listed("/Cloud", "/Cloud/b.jpg"),
	}}
	coordinator := lookCoordinator(dav)
	if err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/a.jpg", To: "/b.jpg"}}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(dav.asked, "|") != "list /Cloud" {
		t.Fatalf("asked %v", dav.asked)
	}
}

func TestLookAtChangesReportsAnOldNameThatStays(t *testing.T) {
	dav := &lookDAV{lists: map[string][]nextcloud.DAVEntry{
		"/Cloud": listed("/Cloud", "/Cloud/old.jpg"),
	}}
	coordinator := lookCoordinator(dav)
	err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/old.jpg", To: ""}})
	wantReason(t, err, announce.OldNamesStay)
}

// Two files can change places, and a new one can be gone again. Only the end counts.
func TestLookAtChangesKnowsWhichNamesShouldBeThereAtTheEnd(t *testing.T) {
	look := func(changes ...announce.Change) error {
		dav := &lookDAV{lists: map[string][]nextcloud.DAVEntry{"/Cloud": listed("/Cloud", "/Cloud/b.jpg")}}
		return lookCoordinator(dav).LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"}, changes)
	}
	if err := look(announce.Change{From: "/b.jpg", To: "/c.jpg"}, announce.Change{From: "/a.jpg", To: "/b.jpg"}); err != nil {
		t.Errorf("another file has the name now: %v, want no error", err)
	}
	wantReason(t, look(announce.Change{From: "/a.jpg", To: "/b.jpg"}, announce.Change{From: "/b.jpg", To: ""}), announce.OldNamesStay)
}

func TestLookAtChangesMapsTheChosenFolder(t *testing.T) {
	dav := &lookDAV{lists: map[string][]nextcloud.DAVEntry{
		"/Cloud/Remote/trip": listed("/Cloud/Remote/trip"),
	}}
	coordinator := lookCoordinator(dav)
	err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud/Remote", LocalPath: "/Photos"},
		[]announce.Change{{From: "/Photos/trip/a.jpg", To: "/Photos/trip/b.jpg"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"list /Cloud/Remote/trip", "stat /Cloud/Remote/trip/b.jpg"}
	if strings.Join(dav.asked, "|") != strings.Join(want, "|") {
		t.Fatalf("asked %v, want %v", dav.asked, want)
	}
}

func TestLookAtChangesSortsNextcloudErrors(t *testing.T) {
	for name, test := range map[string]struct {
		err      error
		reason   string
		requests int
	}{
		"unauthorized": {nextcloud.ErrUnauthorized, announce.PasswordRefused, 1},
		"forbidden":    {nextcloud.ErrDAVForbidden, announce.NotPermitted, 1},
		"not found":    {errLookMissing(), announce.FolderMissing, 1},
		"no answer":    {errors.New("connection reset"), announce.Unreachable, 1},
	} {
		t.Run(name, func(t *testing.T) {
			dav := &lookDAV{listErrs: map[string]error{"/Cloud": test.err}}
			err := lookCoordinator(dav).LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
				[]announce.Change{{From: "/a.jpg", To: "/b.jpg"}})
			wantReason(t, err, test.reason)
			if len(dav.asked) != test.requests {
				t.Fatalf("asked %v", dav.asked)
			}
		})
	}
}

func errLookMissing() error { return nextcloud.ErrDAVNotFound }

func TestLookAtChangesNeedsAnActiveAccountOfItsOwn(t *testing.T) {
	dav := &lookDAV{}
	coordinator := &Coordinator{credentials: lookCredentialLoader{err: identity.ErrForbidden}, nextcloud: testDAVBinder{client: dav}, slots: make(chan struct{}, 1)}
	err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/a.jpg", To: "/b.jpg"}})
	wantReason(t, err, announce.PasswordRefused)
	if len(dav.asked) != 0 {
		t.Fatalf("asked %v", dav.asked)
	}
}

func TestLookAtChangesReportsSwitchedOffNextcloud(t *testing.T) {
	coordinator := &Coordinator{credentials: lookCredentialLoader{}, nextcloud: testDAVBinder{
		bind: func(context.Context, identity.ConnectorCredential) error { return nextcloudsettings.ErrSwitchedOff },
	}, slots: make(chan struct{}, 1)}
	err := coordinator.LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/a.jpg", To: "/b.jpg"}})
	wantReason(t, err, announce.SwitchedOff)
}

func TestLookAtChangesErrorsContainNoAddressOrName(t *testing.T) {
	dav := &lookDAV{listErrs: map[string]error{"/Cloud": fmt.Errorf("list: %w",
		&url.Error{Op: "PROPFIND", URL: "https://cloud.example.test/remote.php/dav/files/person/Secret/a.jpg", Err: errors.New("connection refused")})}}
	err := lookCoordinator(dav).LookAtChanges(t.Context(), announce.NextcloudFolder{AccountID: lookAccount, Path: "/Cloud", LocalPath: "/"},
		[]announce.Change{{From: "/a.jpg", To: "/b.jpg"}})
	wantReason(t, err, announce.Unreachable)
	if text := err.Error(); strings.Contains(text, "cloud.example.test") || strings.Contains(text, "Secret") || strings.Contains(text, "a.jpg") {
		t.Fatalf("error = %q", text)
	}
}
