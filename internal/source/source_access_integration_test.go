//go:build integration

package source_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// photoIn returns the ID of the only photo in a source.
func (g *gallery) photoIn(t *testing.T, sourceID string) string {
	t.Helper()
	var photos []string
	if err := g.pool.QueryRow(t.Context(), `SELECT array_agg(source_object_id::text) FROM carlina.source_objects WHERE source_binding_id = $1::uuid`, sourceID).Scan(&photos); err != nil || len(photos) != 1 {
		t.Fatalf("the source has the photos %v, %v, want one", photos, err)
	}
	return photos[0]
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
// the person who connected it. The others see its photos and can have the
// originals, and learn nothing else about it.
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
		_, _, err = g.open(t, person.session, g.server, onServer, source.OriginalRequest{})
		check("open an original of the library", err, person.sees)
		_, _, err = g.open(t, person.session, g.nextcloud, inCloud, source.OriginalRequest{})
		check("open an original of somebody else", err, person.sees)
		check("scan the folder of the library", g.sources.LookNow(t.Context(), person.session, g.server), person.contributes)
		check("scan the folder of somebody else", g.sources.LookNow(t.Context(), person.session, g.nextcloud), false)
		check("import the failed photos of the library", g.sources.RetryFailed(t.Context(), person.session, g.server), person.contributes)
		check("import the failed photos of somebody else", g.sources.RetryFailed(t.Context(), person.session, g.nextcloud), false)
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

// The file comes from the account of somebody else, so nothing in Nextcloud keeps
// people away from it. The gallery alone has to.
func TestAnOriginalOfSomebodyElseIsOnlyForThoseWhoSeeThePhoto(t *testing.T) {
	g := newGallery(t)
	g.save(t, "cloud:photo.jpg", "photo", 0)
	g.scan(t)
	photo, viewer := g.photoIn(t, g.nextcloud), g.person(t, "viewer", "user", "viewer")
	mayOpen := func(when string, may bool) {
		t.Helper()
		g.cloud.Requests()
		content, _, err := g.open(t, viewer, g.nextcloud, photo, source.OriginalRequest{})
		if may && (err != nil || content != jpegHeader+"photo") {
			t.Fatalf("%s: %q, %v", when, content, err)
		}
		if asked := g.cloud.Requests(); !may && (!errors.Is(err, source.ErrNotFound) && !errors.Is(err, source.ErrForbidden) || len(asked) > 0) {
			t.Errorf("%s: %q, %v, and Nextcloud was asked for %v", when, content, err, asked)
		}
	}
	mayOpen("at first", true)
	member := `UPDATE carlina.library_memberships SET state = 'active', revoked_at = NULL WHERE user_id = $1::uuid`
	left := `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = clock_timestamp() WHERE user_id = $1::uuid`
	for _, change := range []struct{ when, lose, back, id string }{
		{"the viewer has left the library", left, member, viewer.User.ID},
		{"the owner of the folder has left the library", left, member, g.session.User.ID},
		{"the session has ended", `UPDATE carlina.sessions SET revoked_at = clock_timestamp(), revocation_reason = 'signed_out' WHERE session_id = $1::uuid`,
			`UPDATE carlina.sessions SET revoked_at = NULL, revocation_reason = NULL WHERE session_id = $1::uuid`, viewer.ID},
		{"the folder is not chosen any more", `UPDATE carlina.source_selection_decisions SET action = 'exclude' WHERE source_object_id = $1::uuid`,
			`UPDATE carlina.source_selection_decisions SET action = 'include' WHERE source_object_id = $1::uuid`, photo},
		{"the account needs another password", `UPDATE carlina.connector_accounts SET state = 'reauthorization_required' WHERE connector_account_id = $1::uuid`,
			`UPDATE carlina.connector_accounts SET state = 'active' WHERE connector_account_id = $1::uuid`, g.account},
	} {
		g.exec(t, change.lose, change.id)
		mayOpen(change.when, false)
		g.exec(t, change.back, change.id)
		mayOpen("no longer: "+change.when, true)
	}
	g.exec(t, `UPDATE carlina.users SET state = 'disabled', disabled_at = clock_timestamp() WHERE user_id = $1::uuid`, g.session.User.ID)
	mayOpen("the owner of the folder is switched off", true)
	g.exec(t, `UPDATE carlina.users SET state = 'active', disabled_at = NULL WHERE user_id = $1::uuid`, g.session.User.ID)
	g.setTrashed(t, photo, true)
	mayOpen("the photo is in the trash", false)
	g.setTrashed(t, photo, false)
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.nextcloud, "test"); err != nil {
		t.Fatal(err)
	}
	mayOpen("the folder is disconnected", false)
}

// What a download says beforehand has to be what then happens.
func TestOriginalsOutOfReachAreCounted(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "server", 0)
	g.save(t, "cloud:b.jpg", "cloud", 1)
	g.work(t)
	viewer := g.person(t, "viewer", "user", "viewer")
	want := func(when string, unavailable ...string) {
		t.Helper()
		number := 2
		originals, err := photolist.New(g.pool).Originals(t.Context(), viewer.User.ID,
			photolist.Which{Selection: json.RawMessage(`{"all":[]}`), Expected: &number})
		var got []string
		for _, original := range originals {
			if original.Unavailable {
				got = append(got, original.Name)
			}
		}
		if err != nil || !slices.Equal(got, unavailable) {
			t.Errorf("%s, out of reach are %v, %v, want %v", when, got, err, unavailable)
		}
	}
	want("at first")
	g.exec(t, `UPDATE carlina.source_bindings SET unavailable_since = clock_timestamp(), unavailable_reason = 'no_answer' WHERE source_binding_id = $1::uuid`, g.server)
	want("without the drive", "a.jpg")
	g.exec(t, `UPDATE carlina.source_bindings SET unavailable_since = NULL, unavailable_reason = NULL`)
	// Before the next scan notices it.
	g.exec(t, `UPDATE carlina.connector_accounts SET state = 'reauthorization_required'`)
	want("with a password that was refused", "b.jpg")
	g.exec(t, `UPDATE carlina.connector_accounts SET state = 'active'`)
	g.exec(t, `UPDATE carlina.settings SET value = value || '{"url": "https://other.example.com"}' WHERE topic = 'nextcloud'`)
	want("with another server", "b.jpg")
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

	// The same for folders of this server. The fixture has the whole disk.
	addLocal := func(folder string) (source.CreateBindingResult, error) {
		return g.sources.CreateLocalBinding(t.Context(), g.session,
			source.CreateLocalBindingInput{LibraryID: g.library, RootID: "photos", RootPath: folder}, "test")
	}
	if err := os.MkdirAll(g.folder+"/family/inside", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(g.folder+"/family and friends", 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := addLocal("/family"); !errors.Is(err, source.ErrConflict) {
		t.Errorf("a folder of a disk that is there already = %v", err)
	}
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	family, err := addLocal("/family")
	if err != nil || !family.Created {
		t.Fatalf("a folder of this server = %+v, %v", family, err)
	}
	if beside, err := addLocal("/family and friends"); err != nil || !beside.Created || beside.Binding.ID == family.Binding.ID {
		t.Errorf("the folder beside it = %+v, %v", beside, err)
	}
	if again, err := addLocal("/family"); err != nil || again.Created || again.Binding.ID != family.Binding.ID {
		t.Errorf("the same folder again = %+v, %v", again, err)
	}
	for _, folder := range []string{"/family/inside", "/"} {
		if _, err := addLocal(folder); !errors.Is(err, source.ErrConflict) {
			t.Errorf("%s, which overlaps = %v", folder, err)
		}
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
	g.work(t)
	var photo string
	if err := g.pool.QueryRow(t.Context(), `SELECT asset_id::text FROM carlina.source_assets WHERE source_object_id = $1::uuid`,
		g.identities(t)["leave/b.jpg"]).Scan(&photo); err != nil {
		t.Fatal(err)
	}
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
		preview.CallerDecisions[0].Included || !preview.CallerDecisions[1].Included || len(preview.Coming) != 0 ||
		len(preview.Leaving) != 1 || preview.Leaving[0].Path != "/leave/b.jpg" || preview.Leaving[0].Photo != photo {
		t.Fatalf("the preview is %+v, %v", preview, err)
	}
	if after := everything(); after != before {
		t.Fatalf("trying out rules wrote something:\n%s\ninstead of\n%s", after, before)
	}
}

// Whoever has added a folder can have left the library since then.
func TestARemovedFolderBelongsToWhoeverAddsItAgain(t *testing.T) {
	g := newGallery(t)
	g.save(t, "a.jpg", "a", 0)
	g.work(t)
	photo := g.photoIn(t, g.server)
	other := g.person(t, "another", "admin", "manager")
	if err := g.sources.RevokeBinding(t.Context(), other, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	g.exec(t, `UPDATE carlina.library_memberships SET state = 'revoked', revoked_at = clock_timestamp() WHERE user_id = $1::uuid`, g.session.User.ID)
	again, err := g.sources.CreateLocalBinding(t.Context(), other, source.CreateLocalBindingInput{LibraryID: g.library, RootID: "photos", RootPath: "/"}, "test")
	if err != nil || !again.Created || again.Binding.ID != g.server {
		t.Fatalf("the folder again: %+v, %v", again, err)
	}
	if listed, err := g.sources.ListBindings(t.Context(), other); err != nil || len(listed) != 1 || listed[0].ID != g.server {
		t.Errorf("they see %+v, %v", listed, err)
	}
	g.work(t)
	if back := g.photoIn(t, g.server); back != photo {
		t.Errorf("the photo %s is now %q", photo, back)
	}
	if _, err := g.pool.Exec(t.Context(), `UPDATE carlina.source_bindings SET created_by = $1::uuid WHERE source_binding_id = $2::uuid`, g.session.User.ID, g.server); err == nil {
		t.Error("a folder that is there belongs to somebody else now")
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
	seen, err := g.sources.GetSelection(t.Context(), g.session, g.server)
	if err != nil {
		t.Fatal(err)
	}
	other := seen.SelectionGeneration - 1
	if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test", &other); !errors.Is(err, source.ErrConflict) {
		t.Errorf("rules in place of others that nobody has seen: %v", err)
	}
	if _, err := g.sources.ActivateSelectionPolicy(t.Context(), g.session, g.server, policy.Policy.ID, "test", &seen.SelectionGeneration); err != nil {
		t.Fatal(err)
	}
	g.save(t, "leave/c.jpg", "c", 2)
	g.save(t, "keep/d.jpg", "d", 3)
	g.move(t, "keep/b.jpg", "leave/b.jpg")
	g.move(t, "leave/a.jpg", "keep/a.jpg")
	g.work(t)
	g.wantPhotos(t, map[string]string{"keep/a.jpg": "a", "keep/d.jpg": "d"})
}

// Whoever adds a folder of this server takes the others of the library one after the other,
// in the same order as somebody who moves files. Otherwise both can wait for each other.
func TestAddingAFolderTakesTheOthersInOrder(t *testing.T) {
	g := newGallery(t)
	if err := g.sources.RevokeBinding(t.Context(), g.session, g.server, "test"); err != nil {
		t.Fatal(err)
	}
	add := func(folder string) (string, error) {
		added, err := g.sources.CreateLocalBinding(t.Context(), g.session,
			source.CreateLocalBindingInput{LibraryID: g.library, RootID: "photos", RootPath: folder}, "test")
		return added.Binding.ID, err
	}
	var ids []string
	for _, folder := range []string{"/one", "/two", "/three"} {
		if err := os.Mkdir(g.folder+folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if folder == "/three" {
			break
		}
		id, err := add(folder)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	first, second := ids[0], ids[1]
	// Without an order, the rows come as they are on the disk, so the first one goes last there.
	for number(t, g, `
		SELECT count(*) FROM carlina.source_bindings AS one, carlina.source_bindings AS two
		WHERE one.source_binding_id = $1::uuid AND two.source_binding_id = $2::uuid AND one.ctid < two.ctid`, first, second) != 0 {
		g.exec(t, `UPDATE carlina.source_bindings SET updated_at = clock_timestamp() WHERE source_binding_id = $1::uuid`, first)
	}
	mover, err := g.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer mover.Rollback(t.Context()) //nolint:errcheck
	lock := `SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE NOWAIT`
	if _, err := mover.Exec(t.Context(), lock, first); err != nil {
		t.Fatal(err)
	}
	added := make(chan error, 1)
	go func() { _, err := add("/three"); added <- err }()
	for tries := 0; number(t, g, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0; tries++ {
		if tries == 500 {
			t.Fatal("nobody waits")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := mover.Exec(t.Context(), lock, second); err != nil {
		t.Errorf("whoever waits for the first folder has the second one already: %v", err)
	}
	if err := mover.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-added; err != nil {
		t.Error(err)
	}
}
