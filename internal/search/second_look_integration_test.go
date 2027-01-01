//go:build integration

package search

import (
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
)

// judge connects a provider for a second look and lets it have all photos.
func (f *searchFixture) judge(t *testing.T) Looking {
	t.Helper()
	provider := ProviderDefinition{
		Key: "again", Kind: ProviderSecondLook, DisplayName: "Again", ConfigDigest: hexDigest("again"), RequiresDisclosure: true, Capabilities: []byte(`{}`),
	}
	f.in(t, func(tx pgx.Tx) error { return f.repository.SaveProviderTx(t.Context(), tx, provider, nil) })
	f.give(t, f.UserID, true)
	f.give(t, f.nextcloud.SourceOwnerID, true, f.nextcloud.SourceGrantID)
	return Looking{Actor: f.actor(t, f.UserID), Provider: provider.Key, Digest: provider.ConfigDigest}
}

// give is an answer to which photos the provider may have.
func (f *searchFixture) give(t *testing.T, userID string, uploaded bool, folders ...string) {
	t.Helper()
	actor := consents.Actor{UserID: userID, SessionID: f.actor(t, userID).SessionID}
	if err := consents.New(f.pool).Give(t.Context(), actor, f.LibraryID, "again", uploaded, append([]string{}, folders...)); err != nil {
		t.Fatal(err)
	}
}

// looked lists the photos that the provider may have, and expects those with the given
// numbers.
func (f *searchFixture) looked(t *testing.T, looking Looking, want ...int) []Photo {
	t.Helper()
	photos, err := f.repository.ToLookAt(t.Context(), looking, f.AssetIDs)
	if err != nil && !errors.Is(err, ErrProviderConfigChanged) {
		t.Fatal(err)
	}
	var found []int
	for _, photo := range photos {
		found = append(found, slices.Index(f.AssetIDs, photo.AssetID))
	}
	if !slices.Equal(found, want) {
		t.Fatalf("photos for a second look: %v, want %v", found, want)
	}
	return photos
}

func TestASecondLookIsOnlyAtWhatWasAllowed(t *testing.T) {
	f := newSearchFixture(t, false)
	looking := f.judge(t)
	for _, photo := range f.looked(t, looking, 0, 1) {
		if err := f.repository.AuthorizeLook(t.Context(), looking, photo); err != nil {
			t.Error(err)
		}
	}
	// The order is that of the search.
	slices.Reverse(f.AssetIDs)
	f.looked(t, looking, 0, 1)
	slices.Reverse(f.AssetIDs)

	libraries := func(userID string, want int) {
		t.Helper()
		found, err := f.repository.LookLibraries(t.Context(), userID, looking.Provider, looking.Digest)
		if err != nil || len(found) != want {
			t.Fatalf("libraries = %v, %v, want %d", found, err, want)
		}
	}
	libraries(f.UserID, 1)
	stranger := f.member(t, "stranger", "")
	libraries(stranger, 0)
	other := looking
	other.Actor = f.actor(t, stranger)
	f.looked(t, other)

	f.give(t, f.nextcloud.SourceOwnerID, true)
	f.looked(t, looking, 0)
	f.give(t, f.UserID, false)
	f.looked(t, looking)
	libraries(f.UserID, 0)
}

func TestNoPhotoGetsASecondLookAfterAChange(t *testing.T) {
	const demote = `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`
	for name, test := range map[string]struct {
		photo int
		apply func(t *testing.T, f *searchFixture, looking *Looking)
		want  error
	}{
		"nothing":                                {0, func(*testing.T, *searchFixture, *Looking) {}, nil},
		"consent for uploaded photos taken back": {0, func(t *testing.T, f *searchFixture, _ *Looking) { f.give(t, f.UserID, false) }, ErrNotPermitted},
		"consent for a folder taken back":        {1, func(t *testing.T, f *searchFixture, _ *Looking) { f.give(t, f.nextcloud.SourceOwnerID, true) }, ErrNotPermitted},
		"search switched off": {0, func(t *testing.T, f *searchFixture, _ *Looking) {
			if err := f.repository.SetLibrary(t.Context(), f.actor(t, f.UserID), f.LibraryID, false); err != nil {
				t.Fatal(err)
			}
		}, ErrNotPermitted},
		"who switched search on is no longer a manager": {0, func(t *testing.T, f *searchFixture, _ *Looking) { f.exec(t, demote, f.UserID) }, ErrNotPermitted},
		"folder changed": {1, func(t *testing.T, f *searchFixture, _ *Looking) { f.changeSource(t, "folders") }, ErrNotPermitted},
		"folder withdrawn": {1, func(t *testing.T, f *searchFixture, _ *Looking) {
			f.exec(t, `UPDATE carlina.source_grants SET state = 'revoked', revoked_at = now() WHERE source_grant_id = $1::uuid`, f.nextcloud.SourceGrantID)
		}, ErrNotPermitted},
		"signed out": {0, func(t *testing.T, f *searchFixture, _ *Looking) {
			f.exec(t, `UPDATE carlina.sessions SET revoked_at = now(), revocation_reason = 'test' WHERE user_id = $1::uuid`, f.UserID)
		}, access.ErrSignedOut},
		"no longer a member": {0, func(t *testing.T, f *searchFixture, looking *Looking) {
			looking.Actor = f.actor(t, f.member(t, "stranger", ""))
		}, ErrNotPermitted},
		"words of an album of another library": {0, func(_ *testing.T, _ *searchFixture, looking *Looking) {
			looking.Album = "00000000-0000-4000-8000-000000000001"
		}, ErrNotPermitted},
		"provider removed": {0, func(t *testing.T, f *searchFixture, _ *Looking) { f.retire(t, "again") }, ErrProviderConfigChanged},
		"other address":    {0, func(_ *testing.T, _ *searchFixture, looking *Looking) { looking.Digest = hexDigest("other") }, ErrProviderConfigChanged},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSearchFixture(t, false)
			looking := f.judge(t)
			photo := f.looked(t, looking, 0, 1)[test.photo]
			test.apply(t, f, &looking)
			if err := f.repository.AuthorizeLook(t.Context(), looking, photo); !errors.Is(err, test.want) {
				t.Errorf("error = %v, want %v", err, test.want)
			}
		})
	}
}

// Whoever takes a consent back can rely on it: what was asked before has to wait.
func TestAConsentIsTakenBackBeforeTheNextPhoto(t *testing.T) {
	f := newSearchFixture(t, false)
	looking := f.judge(t)
	photo := f.looked(t, looking, 0, 1)[0]
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), `UPDATE carlina.library_search SET enabled = FALSE WHERE library_id = $1::uuid`, f.LibraryID); err != nil {
		t.Fatal(err)
	}
	asked := make(chan error, 1)
	go func() { asked <- f.repository.AuthorizeLook(t.Context(), looking, photo) }()
	f.somebodyWaits(t, tx)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := <-asked; !errors.Is(err, ErrNotPermitted) {
		t.Errorf("error = %v, want ErrNotPermitted", err)
	}
}
