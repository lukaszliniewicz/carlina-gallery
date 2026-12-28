//go:build integration

package identity_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestTheTimeZoneOfALibrary(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 4, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := identity.New(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	gallery := testsupport.NewGallery(t, pool, "time-zone")
	fromFile, fromCamera := gallery.AddPhoto(t, testsupport.Original{}), gallery.AddPhoto(t, testsupport.Original{})
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET source_modified_at = '2024-01-31 23:30Z' WHERE asset_id = $1::uuid`, fromFile.AssetID)
	testsupport.Exec(t, pool, `UPDATE carlina.asset_revisions SET captured_local = '2024-01-31 23:30' WHERE asset_id = $1::uuid`, fromCamera.AssetID)
	date := func(photo testsupport.Photo) (date string) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `
			SELECT concat_ws(' ', taken_at, taken_offset) FROM carlina.listed_photos WHERE asset_id = $1::uuid`, photo.AssetID).Scan(&date); err != nil {
			t.Fatal(err)
		}
		return date
	}
	signIn := func(userID string) identity.Session {
		session := gallery.SignIn(t, userID)
		return identity.Session{ID: session.SessionID, User: identity.User{ID: userID}}
	}
	owner := signIn(gallery.AddMember(t, "zone-owner", "owner"))
	signedOut := owner
	signedOut.ID = "00000000-0000-4000-8000-000000000000"

	for name, test := range map[string]struct {
		session identity.Session
		library string
		want    error
	}{
		"manager":           {signIn(gallery.AddMember(t, "zone-manager", "manager")), gallery.LibraryID, identity.ErrForbidden},
		"somebody else":     {owner, "00000000-0000-4000-8000-000000000001", identity.ErrForbidden},
		"no library at all": {owner, "library", identity.ErrForbidden},
		"signed out":        {signedOut, gallery.LibraryID, identity.ErrUnauthenticated},
	} {
		if _, err := repository.TimeZone(t.Context(), test.session, test.library); !errors.Is(err, test.want) {
			t.Errorf("%s reads the time zone: %v, want %v", name, err, test.want)
		}
		if err := repository.SetTimeZone(t.Context(), test.session, test.library, "Asia/Tokyo", "test"); !errors.Is(err, test.want) {
			t.Errorf("%s changes the time zone: %v, want %v", name, err, test.want)
		}
	}
	for _, unknown := range []string{"", "Europe/Atlantis", "CET", "europe/warsaw"} {
		if err := repository.SetTimeZone(t.Context(), owner, gallery.LibraryID, unknown, "test"); !errors.Is(err, identity.ErrInvalidInput) {
			t.Errorf("time zone %q: %v", unknown, err)
		}
	}
	zone, err := repository.TimeZone(t.Context(), owner, gallery.LibraryID)
	if err != nil || zone.Name != "UTC" || !slices.Contains(zone.Choices, "Europe/Warsaw") || date(fromFile) != "2024-01-31 23:30:00 0" {
		t.Fatalf("at first: %q, %d choices, %v, %s", zone.Name, len(zone.Choices), err, date(fromFile))
	}
	if err := repository.SetTimeZone(t.Context(), owner, gallery.LibraryID, "Europe/Warsaw", "test"); err != nil {
		t.Fatal(err)
	}
	if zone, err := repository.TimeZone(t.Context(), owner, gallery.LibraryID); err != nil || zone.Name != "Europe/Warsaw" {
		t.Fatalf("after the change: %q, %v", zone.Name, err)
	}
	if file, camera := date(fromFile), date(fromCamera); file != "2024-02-01 00:30:00 60" || camera != "2024-01-31 23:30:00" {
		t.Errorf("the file is from %q, the camera says %q", file, camera)
	}

	// Somebody changes the role of the owner, who changes the time zone meanwhile.
	member, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer member.Rollback(t.Context()) //nolint:errcheck
	if _, err := member.Exec(t.Context(), `SELECT FROM carlina.libraries WHERE library_id = $1::uuid FOR UPDATE`, gallery.LibraryID); err != nil {
		t.Fatal(err)
	}
	changed := make(chan error, 1)
	go func() {
		changed <- repository.SetTimeZone(t.Context(), owner, gallery.LibraryID, "Europe/London", "test")
	}()
	waiting, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for waits := false; !waits; time.Sleep(10 * time.Millisecond) {
		if err := pool.QueryRow(waiting, `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil {
			t.Fatalf("the time zone does not wait for the library: %v", err)
		}
	}
	if _, err := member.Exec(t.Context(), `
		SELECT FROM carlina.library_memberships WHERE library_id = $1::uuid AND user_id = $2::uuid FOR UPDATE`, gallery.LibraryID, owner.User.ID); err != nil {
		t.Errorf("the role cannot be changed: %v", err)
	}
	if err := member.Rollback(t.Context()); err != nil {
		t.Error(err)
	}
	if err := <-changed; err != nil {
		t.Errorf("the time zone cannot be changed: %v", err)
	}

	// The zone is saved before the dates follow, so a failure there is another one.
	if _, err := pool.Exec(t.Context(), `ALTER TABLE carlina.listed_photos ADD CONSTRAINT broken CHECK (taken_offset <> 540) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	if err := repository.SetTimeZone(t.Context(), owner, gallery.LibraryID, "Asia/Tokyo", "test"); !errors.Is(err, identity.ErrDatesLater) {
		t.Errorf("a failure after the change: %v", err)
	}
	if zone, err := repository.TimeZone(t.Context(), owner, gallery.LibraryID); err != nil || zone.Name != "Asia/Tokyo" {
		t.Errorf("after the failure: %q, %v", zone.Name, err)
	}
	if _, err := pool.Exec(t.Context(), `ALTER TABLE carlina.listed_photos DROP CONSTRAINT broken`); err != nil {
		t.Fatal(err)
	}
	if _, err := photos.Repair(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
}
