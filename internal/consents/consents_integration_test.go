//go:build integration

package consents_test

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// fixture is a library with a folder on the server, and a provider outside the house.
type fixture struct {
	*testing.T
	*testsupport.Gallery
	pool     *pgxpool.Pool
	consents *consents.Service
	provider string
	folder   string
	sessions map[string]string
}

func open(t *testing.T) *fixture {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	f := &fixture{T: t, Gallery: testsupport.NewGallery(t, pool, "photos"), pool: pool, consents: consents.New(pool), sessions: map[string]string{}}
	f.AddFolderPhoto(t, testsupport.Original{SHA256: fmt.Sprintf("%064d", 1), Bytes: 10, Width: 10, Height: 10})
	for _, one := range []struct {
		into *string
		sql  string
	}{
		{&f.provider, `INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, requires_disclosure, state)
			VALUES ('far', 'vertex', 'Example', repeat('a', 64), TRUE, 'active') RETURNING provider_id::text`},
		{&f.folder, `SELECT source_binding_id::text FROM carlina.source_bindings`},
	} {
		if err := pool.QueryRow(t.Context(), one.sql).Scan(one.into); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fixture) exec(sql string, arguments ...any) {
	f.Helper()
	testsupport.Exec(f, f.pool, sql, arguments...)
}

func (f *fixture) give(userID, provider string, uploaded bool, sources ...string) error {
	if f.sessions[userID] == "" {
		f.sessions[userID] = f.SignIn(f, userID).SessionID
	}
	return f.consents.Give(f.Context(), consents.Actor{UserID: userID, SessionID: f.sessions[userID], RequestID: "test"}, f.LibraryID, provider, uploaded, append([]string{}, sources...))
}

// allowed are the parts that the provider may have, "uploads" and "folder".
func (f *fixture) allowed(purpose source.ProcessingPurpose) string {
	f.Helper()
	parts, err := consents.Allowed(f.Context(), f.pool, f.provider, purpose, []string{f.LibraryID})
	if err != nil {
		f.Fatal(err)
	}
	names := []string{}
	for _, part := range parts {
		names = append(names, map[string]string{"": "uploads", f.folder: "folder"}[part.SourceID])
	}
	slices.Sort(names)
	return fmt.Sprint(names)
}

func (f *fixture) expect(what, search, descriptions string) {
	f.Helper()
	if got := f.allowed(source.ProcessingEmbedding); got != search {
		f.Errorf("%s, for search: %s, want %s", what, got, search)
	}
	if got := f.allowed(source.ProcessingVisualAnalysis); got != descriptions {
		f.Errorf("%s, for descriptions: %s, want %s", what, got, descriptions)
	}
}

func (f *fixture) approvals(userID string) string {
	f.Helper()
	providers, err := f.consents.Library(f.Context(), userID, f.LibraryID, []string{"far", "unknown"})
	if err != nil || len(providers) != 1 || providers[0].Key != "far" || providers[0].Name != "Example" {
		f.Fatalf("providers = %+v, %v", providers, err)
	}
	text := ""
	for _, one := range providers[0].Approvals {
		text += fmt.Sprintf("%s allowed %t outdated %t yours %t; ", map[string]string{"": "uploads", f.folder: "folder"}[one.SourceID], one.Allowed, one.Outdated, one.Yours)
	}
	return text
}

func TestOneConsentIsForSearchAndDescriptions(t *testing.T) {
	f := open(t)
	f.expect("before", "[]", "[]")
	if err := f.give(f.UserID, "far", true, f.folder); err != nil {
		t.Fatal(err)
	}
	f.expect("after the consent", "[folder uploads]", "[folder uploads]")

	// Other folder rules for one of them leave the other alone.
	f.exec(`INSERT INTO carlina.source_processing_bindings (source_binding_id, purpose, generation, activated_by) VALUES ($1::uuid, 'visual_analysis', 1, $2::uuid)`, f.folder, f.UserID)
	f.expect("after a change of the rules for descriptions", "[folder uploads]", "[uploads]")
	if got, want := f.approvals(f.UserID), "uploads allowed true outdated false yours true; folder allowed false outdated true yours true; "; got != want {
		t.Errorf("approvals: %s, want %s", got, want)
	}
	if may, err := f.consents.MayDescribe(t.Context(), []string{"far", "unknown"}, []string{f.LibraryID}); err != nil || !slices.Equal(may["far"], []string{f.LibraryID}) || len(may) != 1 {
		t.Errorf("libraries to describe = %v, %v", may, err)
	}
	if err := f.give(f.UserID, "far", false, f.folder); err != nil {
		t.Fatal(err)
	}
	f.expect("after another consent", "[folder]", "[folder]")

	// It was for this address and this key, and from this person.
	f.exec(`UPDATE carlina.embedding_provider_profiles SET config_digest = repeat('b', 64)`)
	f.expect("at another address", "[]", "[]")
	f.exec(`UPDATE carlina.embedding_provider_profiles SET config_digest = repeat('a', 64)`)
	f.exec(`UPDATE carlina.library_memberships SET role = 'manager' WHERE user_id = $1::uuid`, f.UserID)
	f.expect("from somebody who does not own the library any more", "[]", "[]")

	// Nobody has to allow a provider at home.
	f.exec(`DELETE FROM carlina.consents`)
	f.exec(`UPDATE carlina.embedding_provider_profiles SET requires_disclosure = FALSE`)
	f.expect("at home", "[folder uploads]", "[folder uploads]")
	if providers, err := f.consents.Library(t.Context(), f.UserID, f.LibraryID, []string{"far"}); err != nil || len(providers) != 0 {
		t.Errorf("a provider at home is among those to allow: %+v, %v", providers, err)
	}
	if err := f.give(f.UserID, "far", true); !errors.Is(err, consents.ErrNotFound) {
		t.Errorf("a consent for a provider at home: %v", err)
	}
}

func TestOnlyThoseWhoOwnPhotosGiveThemAway(t *testing.T) {
	f := open(t)
	admin := f.AddMember(t, "admin", "viewer")
	f.exec(`UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, admin)
	manager, contributor := f.AddMember(t, "manager", "manager"), f.AddMember(t, "contributor", "contributor")
	for name, test := range map[string]struct {
		err, want error
	}{
		"an administrator who only looks":     {f.give(admin, "far", true), consents.ErrForbidden},
		"a contributor":                       {f.give(contributor, "far", true), consents.ErrForbidden},
		"a manager for the folder":            {f.give(manager, "far", true, f.folder), consents.ErrForbidden},
		"the owner for an unknown source":     {f.give(f.UserID, "far", true, "00000000-0000-4000-8000-000000000001"), consents.ErrForbidden},
		"the owner for nonsense":              {f.give(f.UserID, "far", true, "x"), consents.ErrInvalid},
		"the owner for an unknown provider":   {f.give(f.UserID, "unknown", true), consents.ErrNotFound},
		"the manager for the uploaded photos": {f.give(manager, "far", true), nil},
	} {
		if !errors.Is(test.err, test.want) {
			t.Errorf("%s: %v, want %v", name, test.err, test.want)
		}
	}
	f.expect("after the consent of the manager", "[uploads]", "[uploads]")
	if got, want := f.approvals(admin), "uploads allowed true outdated false yours false; folder allowed false outdated false yours false; "; got != want {
		t.Errorf("approvals for the administrator: %s, want %s", got, want)
	}
	if asked, err := f.consents.Library(t.Context(), contributor, f.LibraryID, []string{"far"}); err != nil || len(asked) != 0 {
		t.Errorf("a contributor is asked about the photos of others: %+v, %v", asked, err)
	}
	if _, err := f.consents.Library(t.Context(), f.AddMember(t, "viewer", "viewer"), f.LibraryID, []string{"far"}); !errors.Is(err, consents.ErrForbidden) {
		t.Errorf("somebody who only looks reads the consents: %v", err)
	}
	// The manager takes back what they decide about. The folder is not theirs.
	if err := f.give(f.UserID, "far", true, f.folder); err != nil {
		t.Fatal(err)
	}
	if err := f.give(manager, "far", false); err != nil {
		t.Fatal(err)
	}
	f.expect("after the manager has taken it back", "[folder]", "[folder]")
}

// Whoever stores a result for a library holds its settings, so that a consent is not
// taken back in between.
func TestAConsentWaitsForAResult(t *testing.T) {
	f := open(t)
	f.exec(`INSERT INTO carlina.library_search (library_id, enabled, changed_by) VALUES ($1::uuid, TRUE, $2::uuid)`, f.LibraryID, f.UserID)
	given := make(chan error, 1)
	if err := pgx.BeginFunc(t.Context(), f.pool, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(t.Context(), `SELECT FROM carlina.library_search FOR SHARE`); err != nil {
			return err
		}
		go func() { given <- f.give(f.UserID, "far", true) }()
		select {
		case err := <-given:
			return fmt.Errorf("the consent did not wait: %w", cmp.Or(err, errors.New("it was given")))
		case <-time.After(300 * time.Millisecond):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-given; err != nil {
		t.Fatal(err)
	}
}

// Nobody has opened the settings of search for the library, so there is nothing yet that
// the first consent could hold.
func TestTwoFirstConsentsAtOnce(t *testing.T) {
	f := open(t)
	given := make(chan error, 1)
	if err := pgx.BeginFunc(t.Context(), f.pool, func(transaction pgx.Tx) error {
		if err := consents.Give(t.Context(), transaction, consents.Actor{UserID: f.UserID}, f.LibraryID, f.provider, true, []string{f.folder}); err != nil {
			return err
		}
		go func() { given <- f.give(f.UserID, "far", true) }()
		select {
		case err := <-given:
			return fmt.Errorf("the second consent did not wait: %w", cmp.Or(err, errors.New("it was given")))
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-given; err != nil {
		t.Fatalf("the second consent: %v", err)
	}
	f.expect("the last one counts", "[uploads]", "[uploads]")
}
