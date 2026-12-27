package workers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type operationPersistenceStore struct {
	storage.ObjectStore
	events *[]string
	err    error
}

func (s operationPersistenceStore) Commit(_ context.Context, staged storage.StagedObject, key string) (storage.ObjectInfo, error) {
	*s.events = append(*s.events, "commit "+key)
	return storage.ObjectInfo{Key: key, Bytes: staged.Bytes, SHA256: staged.SHA256}, s.err
}
func (s operationPersistenceStore) Abort(_ context.Context, staged storage.StagedObject) error {
	*s.events = append(*s.events, "abort "+staged.SHA256)
	return nil
}

type operationPairStore struct {
	operationPersistenceStore
	pairErr error
}

func (s operationPairStore) CommitPair(_ context.Context, staged [2]storage.StagedObject, keys [2]string) ([2]storage.ObjectInfo, error) {
	*s.events = append(*s.events, "pair "+keys[0]+" "+keys[1])
	return [2]storage.ObjectInfo{{Key: keys[0]}, {Key: keys[1]}}, s.pairErr
}

func persistenceOutput(index int) stagedDerivativeOperationOutput {
	key := fmt.Sprint(index)
	return stagedDerivativeOperationOutput{
		item:     catalog.DerivativeOperationItem{Ordinal: index},
		staged:   storage.StagedObject{Bytes: 1, SHA256: key},
		artifact: catalog.DerivativeArtifact{ObjectKey: key},
	}
}

func persistenceFixture(events *[]string, store storage.ObjectStore, pair storage.PairCommitter, failedOrdinal int, failure error, unreferenced *int) *derivativeOperationPersistence {
	return &derivativeOperationPersistence{
		store: store, pair: pair,
		abort: func(staged storage.StagedObject) { _ = store.Abort(context.Background(), staged) },
		publish: func(ctx context.Context, output stagedDerivativeOperationOutput, _ storage.ObjectInfo) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			*events = append(*events, fmt.Sprint("publish ", output.item.Ordinal))
			if output.item.Ordinal == failedOrdinal {
				return failure
			}
			return nil
		},
		unreferenced: func(count int) { *unreferenced += count },
	}
}

func TestDerivativeOperationPersistenceKeepsFirstImmediateAndPairsTail(t *testing.T) {
	var events []string
	var unreferenced int
	store := operationPairStore{operationPersistenceStore: operationPersistenceStore{events: &events}}
	p := persistenceFixture(&events, store, store, -1, nil, &unreferenced)
	if err := p.write(context.Background(), persistenceOutput(0), false); err != nil {
		t.Fatal(err)
	}
	if want := []string{"commit 0", "abort 0", "publish 0"}; !reflect.DeepEqual(events, want) {
		t.Fatalf("first output = %v", events)
	}
	if err := p.write(context.Background(), persistenceOutput(1), true); err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("secondary output published early: %v", events)
	}
	if err := p.write(context.Background(), persistenceOutput(2), false); err != nil {
		t.Fatal(err)
	}
	p.abortPending()
	want := []string{"commit 0", "abort 0", "publish 0", "pair 1 2", "abort 1", "abort 2", "publish 1", "publish 2"}
	if !reflect.DeepEqual(events, want) || unreferenced != 0 || p.pending != nil {
		t.Fatalf("events=%v unreferenced=%d", events, unreferenced)
	}
}

func TestDerivativeOperationPersistenceOrdinaryFallbackAndPrefixFlush(t *testing.T) {
	for _, pairAvailable := range []bool{false, true} {
		t.Run(fmt.Sprint(pairAvailable), func(t *testing.T) {
			var events []string
			var unreferenced int
			store := operationPairStore{operationPersistenceStore: operationPersistenceStore{events: &events}}
			var pair storage.PairCommitter
			if pairAvailable {
				pair = store
			}
			p := persistenceFixture(&events, store, pair, -1, nil, &unreferenced)
			if err := p.write(context.Background(), persistenceOutput(0), false); err != nil {
				t.Fatal(err)
			}
			if err := p.write(context.Background(), persistenceOutput(1), true); err != nil {
				t.Fatal(err)
			}
			// A later transform failure flushes a completed prefix before recording failure.
			if err := p.flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			p.abortPending()
			want := []string{"commit 0", "abort 0", "publish 0", "commit 1", "abort 1", "publish 1"}
			if !reflect.DeepEqual(events, want) || p.pending != nil {
				t.Fatalf("events = %v", events)
			}
		})
	}
}

func TestDerivativeOperationPersistenceCleansFailedPair(t *testing.T) {
	var events []string
	var unreferenced int
	failure := errors.New("private pair commit failure")
	store := operationPairStore{operationPersistenceStore: operationPersistenceStore{events: &events}, pairErr: failure}
	p := persistenceFixture(&events, store, store, -1, nil, &unreferenced)
	if err := p.write(context.Background(), persistenceOutput(0), false); err != nil {
		t.Fatal(err)
	}
	if err := p.write(context.Background(), persistenceOutput(1), true); err != nil {
		t.Fatal(err)
	}
	err := p.write(context.Background(), persistenceOutput(2), false)
	var commitError *derivativeOperationCommitError
	if !errors.As(err, &commitError) || !errors.Is(err, failure) {
		t.Fatalf("error = %v", err)
	}
	p.abortPending()
	want := []string{"commit 0", "abort 0", "publish 0", "pair 1 2", "abort 1", "abort 2"}
	if !reflect.DeepEqual(events, want) || unreferenced != 0 {
		t.Fatalf("events=%v unreferenced=%d", events, unreferenced)
	}
}

func TestDerivativeOperationPersistenceAccountsUnpublishedPairMembers(t *testing.T) {
	for _, ordinal := range []int{1, 2} {
		t.Run(fmt.Sprint(ordinal), func(t *testing.T) {
			var events []string
			var unreferenced int
			store := operationPairStore{operationPersistenceStore: operationPersistenceStore{events: &events}}
			p := persistenceFixture(&events, store, store, ordinal, catalog.ErrSourceAuthorityLost, &unreferenced)
			if err := p.write(context.Background(), persistenceOutput(0), false); err != nil {
				t.Fatal(err)
			}
			if err := p.write(context.Background(), persistenceOutput(1), true); err != nil {
				t.Fatal(err)
			}
			if err := p.write(context.Background(), persistenceOutput(2), false); !errors.Is(err, catalog.ErrSourceAuthorityLost) {
				t.Fatalf("error = %v", err)
			}
			if unreferenced != 3-ordinal {
				t.Fatalf("unreferenced = %d", unreferenced)
			}
			if ordinal == 1 && events[len(events)-1] != "publish 1" {
				t.Fatalf("continued after lost authority: %v", events)
			}
		})
	}
}

func TestDerivativeOperationPersistenceCancellationAbortsUncommittedPrefix(t *testing.T) {
	var events []string
	var unreferenced int
	store := operationPairStore{operationPersistenceStore: operationPersistenceStore{events: &events}}
	p := persistenceFixture(&events, store, store, -1, nil, &unreferenced)
	if err := p.write(context.Background(), persistenceOutput(1), true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.flush(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	p.abortPending()
	if !reflect.DeepEqual(events, []string{"abort 1"}) || unreferenced != 0 {
		t.Fatalf("events=%v", events)
	}
}

func TestDerivativeOperationPairCommitterOnlySelectsCompleteSmallJPEGGroup(t *testing.T) {
	items := func() []catalog.DerivativeOperationItem {
		var result []catalog.DerivativeOperationItem
		for _, recipe := range []media.DerivativeRecipe{{Key: "dense", Width: 320, Height: 320}, {Key: "catalogue", Width: 768, Height: 768}, {Key: "micro", Width: 96, Height: 96}} {
			result = append(result, catalog.DerivativeOperationItem{Recipe: recipe, Format: media.DerivativeFormat{Key: "jpeg"}, ServiceLevel: "browsing"})
		}
		return result
	}
	var events []string
	store := operationPairStore{operationPersistenceStore: operationPersistenceStore{events: &events}}
	if derivativeOperationPairCommitter(store, items()) == nil {
		t.Fatal("complete small JPEG group not selected")
	}
	if derivativeOperationPairCommitter(store.operationPersistenceStore, items()) != nil {
		t.Fatal("unsupported store selected")
	}
	for name, mutate := range map[string]func([]catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem{
		"partial resume": func(v []catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem { return v[1:] },
		"mixed format": func(v []catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem {
			v[2].Format.Key = "avif"
			return v
		},
		"large preview": func(v []catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem {
			v[1].Recipe.Width = 769
			return v
		},
		"mixed service": func(v []catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem {
			v[2].ServiceLevel = "rich_background"
			return v
		},
		"other recipe": func(v []catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem {
			v[2].Recipe.Key = "screen"
			return v
		},
		"duplicate recipe": func(v []catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem {
			v[2].Recipe.Key = "dense"
			return v
		},
		"invalid dimensions": func(v []catalog.DerivativeOperationItem) []catalog.DerivativeOperationItem {
			v[2].Recipe.Height = 0
			return v
		},
	} {
		t.Run(name, func(t *testing.T) {
			if derivativeOperationPairCommitter(store, mutate(items())) != nil {
				t.Fatal("ineligible group selected")
			}
		})
	}
}
