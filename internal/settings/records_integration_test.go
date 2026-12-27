//go:build integration

package settings

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestRecordsAreSavedByACurrentAdministratorOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	now := time.Now().UTC()
	signIn := func(role string, expires time.Time) Actor {
		user := insertSettingsTestUser(t, ctx, pool, fmt.Sprintf("records.%s.%d", role, time.Now().UnixNano()), role)
		var revision int64
		if err := pool.QueryRow(ctx, `SELECT auth_revision FROM carlina.users WHERE user_id = $1::uuid`, user).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		session := insertActivationSessionForTest(t, ctx, pool, user, revision, now.Add(-2*time.Hour), expires, now.Add(2*time.Hour))
		return Actor{UserID: user, SessionID: session, RequestID: "records-test"}
	}
	type record struct {
		Name string `json:"name"`
	}
	records := NewRecords(pool)

	saved := record{Name: "default"}
	if err := records.Read(ctx, "example", &saved); err != nil || saved.Name != "default" {
		t.Fatalf("before the first save: %+v, %v", saved, err)
	}

	admin := signIn("admin", now.Add(time.Hour))
	for _, name := range []string{"first", "second"} {
		if err := records.Write(ctx, admin, "example", record{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	for name, actor := range map[string]Actor{
		"member":             signIn("user", now.Add(time.Hour)),
		"expired session":    signIn("admin", now.Add(-time.Hour)),
		"someone else's own": {UserID: admin.UserID, SessionID: signIn("admin", now.Add(time.Hour)).SessionID},
	} {
		if err := records.Write(ctx, actor, "example", record{Name: "refused"}); !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: error = %v, want ErrForbidden", name, err)
		}
	}
	if err := records.Read(ctx, "example", &saved); err != nil || saved.Name != "second" {
		t.Fatalf("after two saves: %+v, %v", saved, err)
	}
	var audited int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.audit_events
		WHERE event_type = 'settings.changed' AND subject_id = 'example' AND actor_user_id = $1::uuid AND details = '{}'`,
		admin.UserID).Scan(&audited); err != nil || audited != 2 {
		t.Fatalf("audit entries = %d, %v, want 2", audited, err)
	}
}
