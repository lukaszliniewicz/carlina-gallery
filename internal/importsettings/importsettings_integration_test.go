//go:build integration

package importsettings_test

import (
	"errors"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// A page or a program that knows only the limits must not change the pace with them.
func TestThePaceStaysUntilSomebodyChoosesAnother(t *testing.T) {
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	gallery := testsupport.NewGallery(t, pool, "photos")
	testsupport.Exec(t, pool, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, gallery.UserID)
	session := gallery.SignIn(t, gallery.UserID)
	actor := settings.Actor{UserID: session.UserID, SessionID: session.SessionID}
	service := importsettings.New(settings.NewRecords(pool))
	for _, test := range []struct{ chosen, want importsettings.Pace }{
		{"", importsettings.PaceFull},
		{importsettings.PaceBackground, importsettings.PaceBackground},
		{"", importsettings.PaceBackground},
		{importsettings.PaceFull, importsettings.PaceFull},
	} {
		limits := importsettings.Default()
		limits.RescanMinutes, limits.Pace = 60, test.chosen
		saved, err := service.SaveLimits(t.Context(), actor, limits)
		if err != nil || saved.Pace != test.want || saved.RescanMinutes != 60 {
			t.Fatalf("saved with the pace %q: %+v, %v, want %q", test.chosen, saved, err, test.want)
		}
		if read, err := service.Limits(t.Context()); err != nil || read != saved {
			t.Fatalf("read %+v, %v, want %+v", read, err, saved)
		}
	}
	limits := importsettings.Default()
	limits.Pace = "slow"
	if _, err := service.SaveLimits(t.Context(), actor, limits); !errors.Is(err, importsettings.ErrInvalidLimits) {
		t.Fatalf("an unknown pace: %v", err)
	}
}
