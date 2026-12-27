//go:build integration

package identity_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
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
}
