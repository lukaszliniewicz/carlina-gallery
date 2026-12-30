//go:build integration

package identity_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestEverybodyCanHaveALibraryOfTheirOwn(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour,
		PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{ManagedOriginalStoreKey: "originals", PreviewStoreKey: "previews"})
	if err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "libraries")
	gallery.AddPhoto(t, testsupport.Original{})
	signIn := func(userID string) identity.Session {
		session := gallery.SignIn(t, userID)
		found := identity.Session{ID: session.SessionID, User: identity.User{ID: userID}}
		if err := pool.QueryRow(t.Context(), `SELECT auth_revision FROM carlina.users WHERE user_id = $1::uuid`, userID).Scan(&found.User.AuthRevision); err != nil {
			t.Fatal(err)
		}
		return found
	}
	administratorID, annaID, benID := gallery.AddMember(t, "administrator", "owner"), gallery.AddMember(t, "anna", "viewer"), gallery.AddMember(t, "ben", "manager")
	testsupport.Exec(t, pool, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, administratorID)
	administrator, anna, ben := signIn(administratorID), signIn(annaID), signIn(benID)

	id, err := repository.CreateLibrary(t.Context(), administrator, identity.NewLibrary{Name: " Anna’s photos ", Language: "pl"}, annaID, "test")
	if err != nil {
		t.Fatal(err)
	}
	libraries := func(userID string) (names []string) {
		t.Helper()
		memberships, err := repository.ListMemberships(t.Context(), userID)
		if err != nil {
			t.Fatal(err)
		}
		for _, membership := range memberships {
			names = append(names, membership.LibraryName+" "+membership.Role)
		}
		slices.Sort(names)
		return names
	}
	if got := libraries(annaID); len(got) != 2 || got[0] != "Anna’s photos owner" {
		t.Fatalf("Anna has %q", got)
	}
	if got := libraries(administratorID); len(got) != 1 {
		t.Fatalf("the administrator has %q, want nothing of Anna’s", got)
	}
	first := func(libraryID string) (tags string) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `
			SELECT string_agg(tag.label, ', ' ORDER BY tag.ancestors, tag.label) FILTER (WHERE tag.facet = 'scene' AND above.label IN ('Season', 'Pora roku')) || ' of ' || count(*)
			FROM carlina.active_tags AS tag JOIN carlina.active_tags AS above ON above.node_id = tag.ancestors[cardinality(tag.ancestors)]
			WHERE tag.library_id = $1::uuid`, libraryID).Scan(&tags); err != nil {
			t.Fatal(err)
		}
		return tags
	}
	if english, polish := first(gallery.LibraryID), first(id); english != "Autumn, Spring, Summer, Winter of 43" || polish != "Jesień, Lato, Wiosna, Zima of 43" {
		t.Errorf("the libraries begin with %q and %q", english, polish)
	}
	// Photos in it are for nobody else, not even for the administrator.
	private, err := testsupport.InsertPhoto(t.Context(), pool, id, testsupport.Original{})
	if err != nil {
		t.Fatal(err)
	}
	lists := photolist.New(pool)
	for userID, want := range map[string]int{annaID: 2, administratorID: 1, benID: 1} {
		page, err := lists.Page(t.Context(), userID, photolist.Query{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Photos) != want || want == 1 && page.Photos[0].ID == private.AssetID {
			t.Errorf("somebody sees %d photos, want %d", len(page.Photos), want)
		}
	}

	if err := repository.RenameLibrary(t.Context(), anna, id, "Mine", "test"); err != nil {
		t.Fatal(err)
	}
	if got := libraries(annaID); !slices.Contains(got, "Mine owner") {
		t.Fatalf("Anna has %q", got)
	}
	const missing = "00000000-0000-4000-8000-000000000001"
	for name, test := range map[string]struct{ got, want error }{
		"a viewer renames":              {repository.RenameLibrary(t.Context(), anna, gallery.LibraryID, "Other", "test"), identity.ErrForbidden},
		"a manager renames":             {repository.RenameLibrary(t.Context(), ben, gallery.LibraryID, "Other", "test"), identity.ErrForbidden},
		"one that is not there":         {repository.RenameLibrary(t.Context(), administrator, missing, "Other", "test"), identity.ErrForbidden},
		"the name of another":           {repository.RenameLibrary(t.Context(), administrator, gallery.LibraryID, "MINE", "test"), identity.ErrConflict},
		"an administrator renames":      {repository.RenameLibrary(t.Context(), administrator, id, "Other", "test"), identity.ErrForbidden},
		"its own name":                  {repository.RenameLibrary(t.Context(), anna, id, "mine", "test"), nil},
		"no name":                       {repository.RenameLibrary(t.Context(), anna, id, " ", "test"), identity.ErrInvalidInput},
		"made without being allowed to": {create(t, repository, anna, "Other", annaID), identity.ErrForbidden},
		"made for nobody":               {create(t, repository, administrator, "Other", missing), identity.ErrInvalidInput},
		"made in an unknown language":   {create(t, repository, administrator, "Other", benID, "xx"), identity.ErrInvalidInput},
		"made with a name that exists":  {create(t, repository, administrator, "Mine", benID), identity.ErrConflict},
	} {
		if !errors.Is(test.got, test.want) {
			t.Errorf("%s: %v, want %v", name, test.got, test.want)
		}
	}
	if got := len(libraries(benID)); got != 1 {
		t.Errorf("Ben has %d libraries after all this, want 1", got)
	}

	// Another device can sign this one out while the new name waits for that of another library.
	naming, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer naming.Rollback(t.Context()) //nolint:errcheck
	if _, err := naming.Exec(t.Context(), `SELECT pg_advisory_xact_lock(hashtext('carlina.identity.initial_library'))`); err != nil {
		t.Fatal(err)
	}
	tablet, both := anna, make(chan error, 2)
	tablet.ID = testsupport.SignedIn(t, pool, annaID)
	for index, do := range []func() error{
		func() error { return repository.RenameLibrary(t.Context(), tablet, id, "Hers", "test") },
		func() error { return repository.SignOut(t.Context(), anna, tablet.ID, "test") },
	} {
		go func() { both <- do() }()
		for waiting := 0; waiting <= index; time.Sleep(10 * time.Millisecond) {
			if len(both) > 0 {
				t.Fatalf("one of the two does not wait: %v", <-both)
			}
			if err := pool.QueryRow(t.Context(), `
				SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := naming.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-both; err != nil {
			t.Errorf("rename a library, and sign that device out: %v", err)
		}
	}
	if got := libraries(annaID); !slices.Contains(got, "Hers owner") {
		t.Errorf("Anna has %q", got)
	}
	if err := repository.RenameLibrary(t.Context(), anna, id, "mine", "test"); err != nil {
		t.Fatal(err)
	}

	// Somebody can sign out while the new name is still on its way.
	if err := repository.RevokeSession(t.Context(), anna, "user_logout", "test"); err != nil {
		t.Fatal(err)
	}
	if err := repository.RenameLibrary(t.Context(), anna, id, "Too late", "test"); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Errorf("rename a library after signing out: %v", err)
	}
	if got := libraries(annaID); !slices.Contains(got, "mine owner") {
		t.Errorf("Anna has %q after signing out", got)
	}
}

func create(t *testing.T, repository *identity.Repository, session identity.Session, name, ownerID string, language ...string) error {
	_, err := repository.CreateLibrary(t.Context(), session, identity.NewLibrary{Name: name, Language: strings.Join(language, "")}, ownerID, "test")
	return err
}
