//go:build integration

package identity

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestOnlyOneFirstAdministratorIsCreated(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: 8, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	hasher, err := NewArgon2idHasher(Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	counting := &countingPasswordHasher{delegate: hasher}
	repository, err := New(pool, counting, SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
		PasswordConcurrency: 2, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	password := []byte("a long first password")

	for name, input := range map[string]BootstrapInput{
		"short password": {Username: "first", DisplayName: "First", Password: []byte("short")},
		"bad username":   {Username: "no spaces", DisplayName: "First", Password: password},
	} {
		if _, err := repository.CreateFirstAdministrator(ctx, input, "browser", "request"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if needed, err := repository.NeedsAdministrator(ctx); err != nil || !needed {
		t.Fatalf("a new gallery needs an administrator: %t, %v", needed, err)
	}

	// Several browsers and the command line at the same moment: one of them wins.
	const attempts = 5
	results := make(chan error, attempts+1)
	var sessions sync.Map
	var group sync.WaitGroup
	for attempt := range attempts {
		group.Go(func() {
			issued, err := repository.CreateFirstAdministrator(ctx, BootstrapInput{
				Username: fmt.Sprintf("browser%d", attempt), DisplayName: "Browser", Password: password,
			}, "browser", "request")
			if err == nil {
				sessions.Store("winner", issued)
			}
			results <- err
		})
	}
	group.Go(func() {
		_, err := repository.BootstrapAdmin(ctx, BootstrapInput{
			Username: "command.line", DisplayName: "Command line", Password: password,
		}, "request")
		results <- err
	})
	group.Wait()
	close(results)
	created := 0
	for err := range results {
		switch {
		case err == nil:
			created++
		case !errors.Is(err, ErrAlreadyBootstrapped):
			t.Fatalf("losing attempt: %v", err)
		}
	}
	var users, administrators int
	if err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE system_role = 'admin') FROM carlina.users`).
		Scan(&users, &administrators); err != nil {
		t.Fatal(err)
	}
	if created != 1 || users != 1 || administrators != 1 {
		t.Fatalf("%d attempts succeeded; %d users, %d administrators", created, users, administrators)
	}
	if winner, ok := sessions.Load("winner"); ok {
		issued := winner.(IssuedSession)
		session, err := repository.ResolveSession(ctx, issued.Token)
		if err != nil || session.User.SystemRole != SystemRoleAdmin || !ValidateCSRF(session, issued.CSRFToken) {
			t.Fatalf("the new administrator is not signed in: %+v, %v", session, err)
		}
	}

	// Once somebody has an account, strangers cannot make the server hash passwords.
	hashed := counting.hashCalls.Load()
	if _, err := repository.CreateFirstAdministrator(ctx, BootstrapInput{
		Username: "late", DisplayName: "Late", Password: password,
	}, "browser", "request"); !errors.Is(err, ErrAlreadyBootstrapped) {
		t.Fatalf("second administrator: %v", err)
	}
	if counting.hashCalls.Load() != hashed {
		t.Fatal("a refused request still hashed a password")
	}
	if needed, err := repository.NeedsAdministrator(ctx); err != nil || needed {
		t.Fatalf("the gallery has an administrator: %t, %v", needed, err)
	}
}

type countingPasswordHasher struct {
	delegate  PasswordHasher
	hashCalls atomic.Int64
}

func (hasher *countingPasswordHasher) Hash(password []byte) (string, error) {
	hasher.hashCalls.Add(1)
	return hasher.delegate.Hash(password)
}

func (hasher *countingPasswordHasher) Verify(password []byte, encoded string) (bool, error) {
	return hasher.delegate.Verify(password, encoded)
}
