//go:build integration

package search

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
)

func (f *searchFixture) finish(t *testing.T, want bool) {
	t.Helper()
	if finished, err := f.repository.FinishChange(t.Context()); err != nil || finished != want {
		t.Fatalf("the change is finished: %t, %v, want %t", finished, err, want)
	}
}

func (f *searchFixture) expectModels(t *testing.T, current, next Space) {
	t.Helper()
	if models := f.models(t); models.SpaceID != current.ID || models.NextSpaceID != next.ID {
		t.Fatalf("models = %+v, want %s and %s", models, current.ProviderKey, next.ProviderKey)
	}
}

func TestTheOldModelAnswersUntilTheNewOneKnowsAllPhotos(t *testing.T) {
	f := newSearchFixture(t, false)
	f.fill(t, f.space)
	second := f.connect(t, "second", false)
	f.expectModels(t, f.space, Space{})
	f.choose(t, second)
	f.expectModels(t, f.space, second)
	if models, err := (OwnModel{f.repository}).WorkingModels(t.Context()); err != nil || len(models) != 2 || models[0].ID != f.space.ID {
		t.Fatalf("working models = %+v, %v", models, err)
	}
	f.finish(t, false)
	photos := f.missing(t, second, 0, 1)
	if err := f.repository.Store(t.Context(), second, photos[0], testVector(second)); err != nil {
		t.Fatal(err)
	}
	if models := f.models(t); models.Progress != (Progress{Ready: 1, Waiting: 1}) {
		t.Fatalf("models = %+v", models)
	}
	// A photo that is only put off holds the change up, one that is given up
	// does not.
	if err := f.repository.Fail(t.Context(), second, photos[1], "embedding.provider_timeout", true); err != nil {
		t.Fatal(err)
	}
	f.finish(t, false)
	if err := f.repository.Fail(t.Context(), second, photos[1], "embedding.provider_request_rejected", false); err != nil {
		t.Fatal(err)
	}
	f.finish(t, true)
	f.expectModels(t, second, Space{})
	f.finish(t, false)

	// For a week, going back costs nothing.
	if deleted, err := f.repository.DeleteUnusedVectors(t.Context(), 10); err != nil || deleted != 0 {
		t.Fatalf("deleted %d vectors at once, %v", deleted, err)
	}
	f.choose(t, f.space)
	f.missing(t, f.space)
	f.finish(t, true)
	f.expectModels(t, f.space, Space{})
	f.exec(t, `UPDATE carlina.embedding_spaces SET unused_since = now() - interval '8 days' WHERE unused_since IS NOT NULL`)
	if deleted, err := f.repository.DeleteUnusedVectors(t.Context(), 10); err != nil || deleted != 2 {
		t.Fatalf("deleted %d vectors after a week, %v", deleted, err)
	}
	if kept := f.vectors(t, f.space); kept != 2 {
		t.Fatalf("%d vectors of the model in use are left", kept)
	}
}

// The old model finds a photo whose preview has to be made again. So the new one does
// not take over before it knows this photo, too, unless there will never be a preview.
func TestAChangeWaitsForLostPreviews(t *testing.T) {
	f := newSearchFixture(t, false)
	f.fill(t, f.space)
	second := f.connect(t, "second", false)
	f.choose(t, second)
	f.exec(t, `DELETE FROM carlina.previews WHERE revision_id = $1::uuid`, f.RevisionIDs[0])
	f.fill(t, second)
	f.finish(t, false)
	// A photo that the old model has never known does not hold the change up.
	f.exec(t, `DELETE FROM carlina.photo_vectors WHERE revision_id = $1::uuid`, f.RevisionIDs[0])
	f.finish(t, true)

	f.choose(t, f.space)
	f.exec(t, `INSERT INTO carlina.photo_vectors (revision_id, space_id, embedding)
		SELECT $1::uuid, space_id, embedding FROM carlina.photo_vectors WHERE space_id = $2::uuid`, f.RevisionIDs[0], second.ID)
	f.finish(t, false)
	f.exec(t, `INSERT INTO carlina.jobs (queue, kind, idempotency_key, state, finished_at)
		VALUES ('media', 'preview', 'preview:' || $1, 'dead', clock_timestamp())`, f.AssetIDs[0])
	f.finish(t, true)
}

// Somebody can go back to a model while its vectors are about to be deleted.
func TestAModelChosenAgainKeepsItsVectors(t *testing.T) {
	f := newSearchFixture(t, false)
	f.fill(t, f.space)
	second := f.connect(t, "second", false)
	f.choose(t, second)
	f.fill(t, second)
	f.finish(t, true)
	f.exec(t, `UPDATE carlina.embedding_spaces SET unused_since = now() - interval '8 days' WHERE unused_since IS NOT NULL`)

	var deleted int64
	ended := make(chan error, 1)
	f.in(t, func(tx pgx.Tx) error {
		if err := lockModelsTx(t.Context(), tx); err != nil {
			return err
		}
		go func() {
			var err error
			deleted, err = f.repository.DeleteUnusedVectors(t.Context(), 10)
			ended <- err
		}()
		f.somebodyWaits(t, tx)
		return saveModelsTx(t.Context(), tx, second.ID, f.space.ID)
	})
	if err := <-ended; err != nil || deleted != 0 || f.vectors(t, f.space) != 2 {
		t.Fatalf("%d vectors were deleted, %v", deleted, err)
	}
}

func TestAModelThatFailsDoesNotTakeOver(t *testing.T) {
	f := newSearchFixture(t, false)
	f.fill(t, f.space)
	second := f.connect(t, "second", false)
	f.choose(t, second)
	photos := f.missing(t, second, 0, 1)
	for range maximumAttempts {
		for _, photo := range photos {
			if err := f.repository.Fail(t.Context(), second, photo, "embedding.provider_unavailable", true); err != nil {
				t.Fatal(err)
			}
		}
	}
	if progress := f.models(t).Progress; progress != (Progress{Failed: 2}) {
		t.Fatalf("progress = %+v", progress)
	}
	f.finish(t, false)
	f.expectModels(t, f.space, second)
	if err := f.repository.Store(t.Context(), second, photos[0], testVector(second)); err != nil {
		t.Fatal(err)
	}
	f.finish(t, true)
}

func TestAChangeWaitsForEveryLibrary(t *testing.T) {
	f := newSearchFixture(t, false)
	f.fill(t, f.space)
	outside := f.connect(t, "outside", true)
	f.choose(t, outside)
	if models := f.models(t); models.Libraries != 1 {
		t.Fatalf("models = %+v", models)
	}
	f.finish(t, false)
	f.allow(t, outside)
	f.fill(t, outside)
	// What was allowed and is outdated has to be looked at first.
	f.changeSource(t, "folders")
	f.finish(t, false)
	if models := f.models(t); models.Libraries != 1 {
		t.Fatalf("models with an outdated approval = %+v", models)
	}
	f.allow(t, outside)
	f.finish(t, true)

	// A library without search has no say.
	f.choose(t, f.space)
	f.finish(t, true)
	f.exec(t, `DELETE FROM carlina.consents`)
	if err := f.repository.SetLibrary(t.Context(), f.actor(t, f.UserID), f.LibraryID, false); err != nil {
		t.Fatal(err)
	}
	f.choose(t, outside)
	f.finish(t, true)
}

func TestTheChoiceFollowsTheProviders(t *testing.T) {
	f := newSearchFixture(t, false)
	first, second := f.space, f.connect(t, "second", false)
	choice := func(spaceID string) error {
		return pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error { return f.repository.ChooseModelTx(t.Context(), tx, Actor{}, spaceID) })
	}

	// Choosing the present model takes the change back.
	f.choose(t, second)
	f.choose(t, first)
	f.expectModels(t, first, Space{})

	// The server of the next model holds another one by now.
	f.choose(t, second)
	provider, definition := testProvider("second", false)
	definition.Version, definition.DefinitionDigest = 2, hexDigest("second 2")
	f.save(t, provider, definition)
	models := f.models(t)
	if models.SpaceID != first.ID || models.NextSpaceID == "" || models.NextSpaceID == second.ID {
		t.Fatalf("models after the next one was replaced = %+v", models)
	}
	replaced := Space{ID: models.NextSpaceID, ProviderKey: "second 2"}

	// Without the present model the next one answers at once.
	f.retire(t, "first")
	f.expectModels(t, replaced, Space{})
	if err := choice(first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a removed model can be chosen: %v", err)
	}

	// The only model stays chosen while its provider is removed.
	f.retire(t, "second")
	f.expectModels(t, replaced, Space{})
	if working, err := (OwnModel{f.repository}).WorkingModels(t.Context()); err != nil || len(working) != 0 {
		t.Fatalf("working models = %+v, %v", working, err)
	}
	f.save(t, provider, definition)
	f.expectModels(t, replaced, Space{})

	// If nothing is connected, the next provider that is takes over.
	f.retire(t, "second")
	f.connect(t, "first", false)
	f.expectModels(t, first, Space{})
}
