//go:build integration

package source_test

import (
	"errors"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// photoIn returns the ID of the only photo in a source.
func (g *gallery) photoIn(t *testing.T, sourceID string) string {
	t.Helper()
	files, err := g.sources.ListObjects(t.Context(), g.session, sourceID, 10)
	if err != nil || len(files) != 1 {
		t.Fatalf("the source has %+v, %v, want one photo", files, err)
	}
	return files[0].ID
}

func (g *gallery) open(t *testing.T, session identity.Session, sourceID, photo string, request source.OriginalRequest) (string, source.Original, error) {
	t.Helper()
	if request.Method == "" {
		request.Method = http.MethodGet
	}
	original, err := g.sources.OpenOriginal(t.Context(), session, sourceID, photo, request)
	if err != nil {
		return "", original, err
	}
	defer original.Body.Close() //nolint:errcheck
	content, err := io.ReadAll(original.Body)
	return string(content), original, err
}

// A folder on the server belongs to the library. A folder in Nextcloud belongs to
// the person who connected it, and nobody else learns anything about it.
func TestWhoMayDoWhatWithASource(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "server", 0)
	g.save(t, "cloud:b.jpg", "cloud", 0)
	g.scan(t)
	onServer, inCloud := g.photoIn(t, g.server), g.photoIn(t, g.nextcloud)

	for _, person := range []struct {
		session                    identity.Session
		sees, contributes, manages bool
	}{
		{g.person(t, "manager", "admin", "manager"), true, true, true},
		{g.person(t, "contributor", "user", "contributor"), true, true, false},
		{g.person(t, "viewer", "user", "viewer"), true, false, false},
		{g.person(t, "stranger", "admin", ""), false, false, false},
	} {
		check := func(what string, err error, allowed bool) {
			t.Helper()
			if allowed && err != nil {
				t.Errorf("%s may not %s: %v", person.session.User.ID, what, err)
			}
			if !allowed && !(errors.Is(err, source.ErrNotFound) || errors.Is(err, source.ErrForbidden)) {
				t.Errorf("%+v may %s: %v", person, what, err)
			}
		}
		sources, err := g.sources.ListBindings(t.Context(), person.session)
		if err != nil || (person.sees && (len(sources) != 1 || sources[0].ID != g.server)) || (!person.sees && len(sources) > 0) {
			t.Errorf("%+v sees the sources %+v, %v", person, sources, err)
		}
		files, err := g.sources.ListObjects(t.Context(), person.session, g.server, 10)
		if err != nil || (len(files) == 1) != person.sees {
			t.Errorf("%+v sees the files %+v, %v", person, files, err)
		}
		if files, err := g.sources.ListObjects(t.Context(), person.session, g.nextcloud, 10); err != nil || len(files) != 0 {
			t.Errorf("%+v sees the files of somebody else: %+v, %v", person, files, err)
		}
		_, _, err = g.open(t, person.session, g.server, onServer, source.OriginalRequest{})
		check("open an original of the library", err, person.sees)
		_, _, err = g.open(t, person.session, g.nextcloud, inCloud, source.OriginalRequest{})
		check("open an original of somebody else", err, false)
		check("scan the folder of the library", g.sources.LookNow(t.Context(), person.session, g.server), person.contributes)
		check("scan the folder of somebody else", g.sources.LookNow(t.Context(), person.session, g.nextcloud), false)
		_, err = g.sources.RequestMaterialization(t.Context(), person.session, g.server, onServer)
		check("import a photo of the library", err, person.contributes)
		_, err = g.sources.RequestMaterialization(t.Context(), person.session, g.nextcloud, inCloud)
		check("import a photo of somebody else", err, false)
		_, err = g.sources.GetSelection(t.Context(), person.session, g.server)
		check("see the chosen folders of the library", err, person.manages)
		_, err = g.sources.GetSelection(t.Context(), person.session, g.nextcloud)
		check("see the chosen folders of somebody else", err, false)
		_, err = g.sources.BrowseNextcloudDirectory(t.Context(), person.session, g.account, "/")
		check("look into the Nextcloud of somebody else", err, false)
		check("disconnect the source of somebody else", g.sources.RevokeBinding(t.Context(), person.session, g.nextcloud, "test"), false)
		if !person.manages {
			check("disconnect the source of the library", g.sources.RevokeBinding(t.Context(), person.session, g.server, "test"), false)
		}
	}
}

func TestAddingSources(t *testing.T) {
	g := newGallery(t)
	add := func(folder string) (source.CreateGrantResult, error) {
		return g.sources.CreateGrant(t.Context(), g.session, source.CreateGrantInput{
			ConnectorAccountID: g.account, LibraryID: g.library, RootPath: folder}, "test")
	}
	if again, err := add(cloudFolder + "/"); err != nil || again.Created || again.Grant.ID != g.nextcloud {
		t.Fatalf("the same folder again = %+v, %v", again, err)
	}
	for _, folder := range []string{cloudFolder + "/inside", "/"} {
		if _, err := add(folder); !errors.Is(err, source.ErrConflict) {
			t.Errorf("a folder that overlaps = %v", err)
		}
	}
	if other, err := add("/Other"); err != nil || !other.Created {
		t.Errorf("another folder = %+v, %v", other, err)
	}

	// Whoever may not add folders of the server does not find out which exist.
	if err := os.Mkdir(g.folder+"/exists", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, session := range []identity.Session{g.person(t, "manager", "user", "manager"), g.person(t, "contributor", "admin", "contributor"),
		g.person(t, "stranger", "admin", "")} {
		for _, folder := range []string{"/exists", "/missing"} {
			_, err := g.sources.CreateLocalBinding(t.Context(), session,
				source.CreateLocalBindingInput{LibraryID: g.library, RootID: "photos", RootPath: folder}, "test")
			if !errors.Is(err, source.ErrForbidden) {
				t.Errorf("%s adds %s: %v", session.User.ID, folder, err)
			}
		}
	}
}

func TestOriginals(t *testing.T) {
	inBothSources(t, func(t *testing.T, g *gallery, where string) {
		sourceID := g.server
		if where != "" {
			sourceID = g.nextcloud
		}
		g.save(t, where+"photo.jpg", "0123456789", 0)
		g.scan(t)
		photo := g.photoIn(t, sourceID)
		if content, original, err := g.open(t, g.session, sourceID, photo, source.OriginalRequest{}); err != nil || content != jpegHeader+"0123456789" ||
			original.StatusCode != http.StatusOK || original.Name != "photo.jpg" || original.MediaType != "image/jpeg" || original.TotalLength != 14 {
			t.Fatalf("the original = %q, %+v, %v", content, original, err)
		}
		if content, original, err := g.open(t, g.session, sourceID, photo, source.OriginalRequest{Range: "bytes=4-6"}); err != nil || content != "012" ||
			original.StatusCode != http.StatusPartialContent || original.ContentRange != "bytes 4-6/14" {
			t.Fatalf("a part of it = %q, %+v, %v", content, original, err)
		}
		if _, _, err := g.open(t, g.session, sourceID, photo, source.OriginalRequest{Range: "bytes=99-"}); !errors.Is(err, source.ErrInvalidRange) {
			t.Fatalf("a part that does not exist = %v", err)
		}
		// The gallery does not know the new content yet.
		g.save(t, where+"photo.jpg", "something else", 1)
		if _, _, err := g.open(t, g.session, sourceID, photo, source.OriginalRequest{}); !errors.Is(err, source.ErrChanged) {
			t.Fatalf("an edited original = %v", err)
		}
		g.remove(t, where+"photo.jpg")
		if _, _, err := g.open(t, g.session, sourceID, photo, source.OriginalRequest{}); !errors.Is(err, source.ErrNotFound) {
			t.Fatalf("a deleted original = %v", err)
		}
		if err := g.sources.RevokeBinding(t.Context(), g.session, sourceID, "test"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := g.open(t, g.session, sourceID, photo, source.OriginalRequest{}); !errors.Is(err, source.ErrNotFound) {
			t.Fatalf("an original of a source that was disconnected = %v", err)
		}
	})
}

// Nextcloud refuses the password while somebody opens an original. Only the
// password that was refused is asked for again.
func TestARefusedPasswordAsksForAnotherOne(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:photo.jpg", "photo", 0)
	g.scan(t)
	photo := g.photoIn(t, g.nextcloud)
	state := func() (state string) {
		if err := g.pool.QueryRow(t.Context(), `SELECT state FROM carlina.connector_accounts`).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	g.cloud.Fault = func(string, string) error {
		g.exec(t, `UPDATE carlina.connector_accounts SET updated_at = clock_timestamp()`)
		return nextcloud.ErrUnauthorized
	}
	if _, _, err := g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{}); !errors.Is(err, source.ErrNotFound) || state() != "active" {
		t.Fatalf("with a password that was replaced meanwhile: %v, the account is %s", err, state())
	}
	g.cloud.Fault = func(string, string) error { return nextcloud.ErrUnauthorized }
	if _, _, err := g.open(t, g.session, g.nextcloud, photo, source.OriginalRequest{}); !errors.Is(err, source.ErrNotFound) || state() != "reauthorization_required" {
		t.Fatalf("with the present password: %v, the account is %s", err, state())
	}
	g.scan(t)
	g.wantUnavailable(t, g.nextcloud, "password_refused")
}

// Looking at what other rules would do changes nothing.
func TestTryingOutRulesWritesNothing(t *testing.T) {
	g := newGallery(t)
	g.save(t, "keep/a.jpg", "a", 0)
	g.save(t, "leave/b.jpg", "b", 1)
	g.scan(t)
	everything := func() (rows string) {
		if err := g.pool.QueryRow(t.Context(), `
			SELECT concat((SELECT count(*) FROM carlina.audit_events), ' ', (SELECT count(*) FROM carlina.source_selection_policies), ' ',
				(SELECT count(*) FROM carlina.source_selection_activations), ' ', (SELECT string_agg(source::text, '') FROM carlina.source_bindings AS source))`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		return rows + g.rows(t)
	}
	before := everything()
	preview, err := g.sources.PreviewSelection(t.Context(), g.session, g.server, source.PreviewSelectionInput{
		Definition: &source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
			Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/leave"}}},
		Samples: []string{"/leave/c.jpg", "/other/d.jpg"}})
	if err != nil || preview.Evaluation.Evaluated != 2 || preview.Evaluation.Excluded != 1 || len(preview.CallerDecisions) != 2 ||
		preview.CallerDecisions[0].Included || !preview.CallerDecisions[1].Included {
		t.Fatalf("the preview is %+v, %v", preview, err)
	}
	if after := everything(); after != before {
		t.Fatalf("trying out rules wrote something:\n%s\ninstead of\n%s", after, before)
	}
}

// A new photo is there, or not, according to the rules of that moment.
func TestNewPhotosFollowTheRules(t *testing.T) {
	g := newGallery(t)
	g.save(t, "leave/a.jpg", "a", 0)
	g.save(t, "keep/b.jpg", "b", 1)
	g.work(t)
	policy, err := g.sources.CreateSelectionPolicy(t.Context(), g.session, g.server, source.CreateSelectionPolicyInput{
		Definition: source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
			Rules: []source.SelectionRule{{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/leave"}}}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test"); err != nil {
		t.Fatal(err)
	}
	g.save(t, "leave/c.jpg", "c", 2)
	g.save(t, "keep/d.jpg", "d", 3)
	g.move(t, "keep/b.jpg", "leave/b.jpg")
	g.move(t, "leave/a.jpg", "keep/a.jpg")
	g.work(t)
	g.wantPhotos(t, map[string]string{"keep/a.jpg": "a", "keep/d.jpg": "d"})
}
