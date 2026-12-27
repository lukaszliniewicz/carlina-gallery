//go:build integration

package capturetime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// Eight changes of one policy arrive together, for ten libraries in turn.
// PostgreSQL cancels the losers, which must run again and then report that the
// policy has moved on.
func TestManyPolicyChangesAtOncePostgreSQL(t *testing.T) {
	const libraries, writers = 10, 8
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: writers, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	resolver, err := NewProductionResolver()
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, resolver, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{CSRFHash: strings.Repeat("b", 64), RequestID: "together"}
	var storeID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES('together','local') RETURNING store_id::text`).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES('Owner') RETURNING user_id::text`).Scan(&actor.UserID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,repeat('a',64),$2,1,clock_timestamp()+interval '1 hour',clock_timestamp()+interval '2 hours') RETURNING session_id::text`, actor.UserID, actor.CSRFHash).Scan(&actor.SessionID); err != nil {
		t.Fatal(err)
	}

	for number := range libraries {
		name := fmt.Sprintf("together-%d", number)
		libraryID, err := testsupport.InsertLibraryWithMigrationBinding(ctx, pool, name, name, storeID, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role) VALUES($1::uuid,$2::uuid,'owner')`, libraryID, actor.UserID); err != nil {
			t.Fatal(err)
		}
		var group sync.WaitGroup
		for range writers {
			group.Go(func() {
				zone := "Europe/Warsaw"
				_, err := repository.Update(ctx, actor, libraryID, UpdateInput{Timezone: &zone})
				if err != nil && !errors.Is(err, ErrGeneration) && !errors.Is(err, ErrPending) {
					t.Errorf("%s: %v", name, err)
				}
			})
		}
		group.Wait()
	}
}
