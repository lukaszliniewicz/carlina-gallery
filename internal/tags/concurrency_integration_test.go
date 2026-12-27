//go:build integration

package tags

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
func TestManyTaxonomyChangesAtOncePostgreSQL(t *testing.T) {
	const writers, changes = 8, 80
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pool, err := database.Open(ctx, testdb.URL(t), database.PoolSettings{MaxConnections: writers, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	actor, assetID, _ := insertTagsRepositoryFixture(t, ctx, pool)
	repository, err := NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	asset, err := repository.UserTagStatus(ctx, actor, assetID)
	if err != nil {
		t.Fatal(err)
	}

	var group sync.WaitGroup
	for writer := range writers {
		group.Go(func() {
			for change := range changes / writers {
				name := fmt.Sprintf("together-%d-%d", writer, change)
				status, err := repository.TaxonomyStatus(ctx, actor, asset.LibraryID)
				if err == nil {
					_, err = repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{
						LibraryID: asset.LibraryID, ExpectedGeneration: status.Generation,
						Operation: TaxonomyCreate, ParentNodeID: status.Nodes[0].ID, Label: name, IdempotencyKey: name,
					})
				}
				if err != nil && !errors.Is(err, ErrGeneration) {
					t.Errorf("%s: %v", name, err)
				}
			}
		})
	}
	group.Wait()
}
