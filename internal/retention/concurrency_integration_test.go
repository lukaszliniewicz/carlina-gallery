//go:build integration

package retention

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// Changes made at the same moment are cancelled by PostgreSQL and must run
// again. A stale generation is the only failure a person may see.
func TestManyPolicyChangesAtOncePostgreSQL(t *testing.T) {
	const writers, changes = 8, 80
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: writers, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fixture := retentionFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	var group sync.WaitGroup
	for writer := range writers {
		group.Go(func() {
			for change := range changes / writers {
				key := fmt.Sprintf("together-%d-%d", writer, change)
				policy, err := repository.LibraryPolicy(ctx, fixture.actor, fixture.libraryID)
				if err == nil {
					_, err = repository.SetLibraryPolicy(ctx, fixture.actor, PolicyInput{
						LibraryID: fixture.libraryID, ExpectedGeneration: policy.Generation,
						EligibilityEnabled: change%2 == 0, IdempotencyKey: key,
					})
				}
				if err != nil && !errors.Is(err, ErrGeneration) {
					t.Errorf("%s: %v", key, err)
				}
			}
		})
	}
	group.Wait()
}
