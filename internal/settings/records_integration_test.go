//go:build integration

package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
		session := insertSettingsTestSession(t, ctx, pool, user, revision, now.Add(-2*time.Hour), expires, now.Add(2*time.Hour))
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

	before, err := records.Version(ctx, "example")
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refused by the callback")
	if err := records.Change(ctx, admin, "example", func(context.Context, pgx.Tx, []byte) (any, error) {
		return record{Name: "refused"}, refused
	}); !errors.Is(err, refused) {
		t.Fatalf("change with a failing callback: %v", err)
	}
	if after, err := records.Version(ctx, "example"); err != nil || after != before {
		t.Fatalf("version after a refused change = %d, %v, want %d", after, err, before)
	}
	if err := records.Change(ctx, admin, "example", func(_ context.Context, _ pgx.Tx, current []byte) (any, error) {
		if err := json.Unmarshal(current, &saved); err != nil {
			return nil, err
		}
		return record{Name: saved.Name + " and third"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := records.Read(ctx, "example", &saved); err != nil || saved.Name != "second and third" {
		t.Fatalf("after a change: %+v, %v", saved, err)
	}
	if after, err := records.Version(ctx, "example"); err != nil || after <= before {
		t.Fatalf("version after a change = %d, %v, want more than %d", after, err, before)
	}
	var audited int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.audit_events
		WHERE event_type = 'settings.changed' AND subject_id = 'example' AND actor_user_id = $1::uuid AND details = '{}'`,
		admin.UserID).Scan(&audited); err != nil || audited != 3 {
		t.Fatalf("audit entries = %d, %v, want 3", audited, err)
	}
}

func insertSettingsTestUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, username, role string) string {
	t.Helper()
	var userID string
	err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role)
		VALUES ($1, $2, 'active', $3)
		RETURNING user_id::text`, username, "Settings integration "+role, role).Scan(&userID)
	if err != nil {
		t.Fatal(err)
	}
	return userID
}

func insertSettingsTestSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	userID string, authRevision int64, createdAt, idleExpiresAt, absoluteExpiresAt time.Time,
) string {
	t.Helper()
	seed := time.Now().UnixNano()
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label, created_at, last_seen_at,
			rotated_at, idle_expires_at, absolute_expires_at
		) VALUES ($1::uuid, $2, $3, $4, 'settings-test', $5, $5, $5, $6, $7)
		RETURNING session_id::text`, userID, fmt.Sprintf("%064x", seed), fmt.Sprintf("%064x", seed+1), authRevision,
		createdAt, idleExpiresAt, absoluteExpiresAt).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return sessionID
}
