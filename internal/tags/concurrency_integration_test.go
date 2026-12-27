//go:build integration

package tags

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

// Changes made at the same moment are cancelled by PostgreSQL and must run
// again. A stale generation is the only failure a person may see.
func TestManyTaxonomyChangesAtOncePostgreSQL(t *testing.T) {
	const writers, changes = 8, 80
	f := newFixture(t)
	ctx, repository, actor := t.Context(), f.repository, f.actor

	var group sync.WaitGroup
	for writer := range writers {
		group.Go(func() {
			for change := range changes / writers {
				name := fmt.Sprintf("together-%d-%d", writer, change)
				status, err := repository.TaxonomyStatus(ctx, actor, f.libraryID)
				if err == nil {
					_, err = repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{
						LibraryID: f.libraryID, ExpectedGeneration: status.Generation,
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
