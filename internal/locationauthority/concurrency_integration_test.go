//go:build integration

package locationauthority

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
func TestManyLocationChangesAtOncePostgreSQL(t *testing.T) {
	const writers, changes = 8, 80
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: writers, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	fixture := newFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}

	var group sync.WaitGroup
	for writer := range writers {
		group.Go(func() {
			for change := range changes / writers {
				key := fmt.Sprintf("together-%d-%d", writer, change)
				status, err := repository.Status(ctx, fixture.owner, fixture.asset)
				if err == nil {
					latitude, longitude := 50+float64(change)/100, 19+float64(writer)/100
					_, err = repository.Apply(ctx, fixture.owner, Input{
						AssetID: fixture.asset, RevisionID: fixture.revision, ExpectedGeneration: status.Generation,
						Operation: OperationSet, Latitude: &latitude, Longitude: &longitude,
						ReleasePolicy: ReleaseCoarse, IdempotencyKey: key,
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
