package faces

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const settingsTopic = "faces"

// Chosen is what somebody has chosen.
type Chosen struct {
	Enabled bool `json:"enabled"`
	// Model is empty without a choice, which means SFace.
	Model string `json:"model,omitempty"`
}

// The log of changes leaves out what does not belong to Chosen, see package settings.
type record struct {
	Chosen
	// Models are those that are kept busy, the one in use first. The gallery changes them by
	// itself, see follow and changeOver. It is empty at first, for SFace.
	Models []string `json:"models,omitempty"`
	// Leftover says that the files of a model are not needed any more.
	Leftover bool `json:"leftover,omitempty"`
}

// models returns the names of package media for the models whose vectors are wanted. The
// first one is in use.
func (chosen record) models() []string {
	models := make([]string, 0, 2)
	for _, name := range chosen.busy() {
		models = append(models, inMedia[name])
	}
	return models
}

func (repository *Repository) settings(ctx context.Context) (record, error) {
	var chosen record
	err := repository.records.Read(ctx, settingsTopic, &chosen)
	return chosen, err
}

// Chosen returns what somebody has chosen.
func (repository *Repository) Chosen(ctx context.Context) (Chosen, error) {
	chosen, err := repository.settings(ctx)
	return chosen.Chosen, err
}

// Enabled says whether photos are searched for faces.
func (repository *Repository) Enabled(ctx context.Context) (bool, error) {
	chosen, err := repository.settings(ctx)
	return chosen.Enabled, err
}

// lockSettings keeps an administrator from switching the search off or deleting
// all faces until the end of the transaction. Every transaction that changes the
// tables calls it before it touches them, and after it has locked the photo.
func lockSettings(ctx context.Context, transaction pgx.Tx) (record, error) {
	var chosen record
	err := settings.ReadForShare(ctx, transaction, settingsTopic, &chosen)
	return chosen, err
}

// Choice is what somebody wants to change. The rest stays as it is.
type Choice struct {
	Enabled *bool
	// Model is SFace or BuffaloL.
	Model *string
}

// Choose changes the settings. What was found before stays. Service sees to the rest if it
// is another model.
func (repository *Repository) Choose(ctx context.Context, actor settings.Actor, choice Choice) error {
	return repository.change(ctx, actor, func(_ context.Context, _ pgx.Tx, chosen *record) error {
		if choice.Enabled != nil {
			chosen.Enabled = *choice.Enabled
		}
		if choice.Model != nil && *choice.Model != chosen.model() {
			chosen.Leftover = chosen.model() == BuffaloL
			chosen.Model = *choice.Model
		}
		return nil
	})
}

func (repository *Repository) change(
	ctx context.Context, actor settings.Actor, apply func(context.Context, pgx.Tx, *record) error,
) error {
	return repository.records.Change(ctx, actor, settingsTopic, func(ctx context.Context, transaction pgx.Tx, current []byte) (any, error) {
		var chosen record
		if err := json.Unmarshal(current, &chosen); err != nil {
			return nil, fmt.Errorf("decode the settings of faces: %w", err)
		}
		err := apply(ctx, transaction, &chosen)
		return chosen, err
	})
}

// DeleteAll removes everything about faces and people, and switches the search off,
// because it would find them all again. The files are due at once. The choice of a model
// stays, and needs no other one beside it any more.
func (repository *Repository) DeleteAll(ctx context.Context, actor settings.Actor) error {
	return repository.change(ctx, actor, func(ctx context.Context, transaction pgx.Tx, chosen *record) error {
		if err := people.DeleteAll(ctx, transaction); err != nil {
			return err
		}
		for _, statement := range []string{
			`WITH removed AS (DELETE FROM carlina.faces RETURNING store_id, face_id)
			INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
			SELECT store_id, ` + files.Key() + `, statement_timestamp() FROM removed WHERE store_id IS NOT NULL`,
			`DELETE FROM carlina.face_searches`,
			// These were on the list before. A worker may still be writing some of them, and
			// reserved them for a day.
			`UPDATE carlina.preview_files_to_delete SET delete_after = statement_timestamp() + interval '1 day'
			WHERE object_key LIKE '` + files.Folder + `/%' AND delete_after > statement_timestamp() + interval '1 day'`,
			// A photo whose search failed, or fails after this, can be searched again later.
			`UPDATE carlina.jobs SET idempotency_key = NULL,
				cancel_requested_at = CASE WHEN state = 'running' THEN COALESCE(cancel_requested_at, clock_timestamp()) END
			WHERE state IN ('dead', 'running') AND kind IN ('` + JobKind + `', '` + media.FaceMarkJobKind + `') AND idempotency_key IS NOT NULL`,
		} {
			if _, err := transaction.Exec(ctx, statement); err != nil {
				return fmt.Errorf("delete all faces: %w", err)
			}
		}
		busy := chosen.busy()
		chosen.Enabled, chosen.Models = false, busy[len(busy)-1:]
		return nil
	})
}

// Status is what the settings page shows. The numbers count active photos of all
// libraries.
type Status struct {
	Enabled bool `json:"enabled"`
	// Photos are all of them. Those that are not waiting are done, or failed.
	Photos int `json:"photos"`
	// Searched photos were seen by the current detector.
	Searched int `json:"searched"`
	// Waiting photos are searched in the background, or were and still need the
	// vectors of their faces. There are none while the search is off.
	// With another model on its way, these are the photos whose faces it does not know.
	Waiting int `json:"waiting"`
	// Failed photos stay as they are until RetryFailed is called.
	Failed int `json:"failed"`
	// Faces is how many certain ones there are, also of a former detector.
	Faces int `json:"faces"`
	// ByHand is how many of the faces somebody marked by hand.
	ByHand int `json:"by_hand"`
}

func (repository *Repository) Status(ctx context.Context) (Status, error) {
	chosen, err := repository.settings(ctx)
	if err != nil {
		return Status{}, err
	}
	status := Status{Enabled: chosen.Enabled}
	err = repository.pool.QueryRow(ctx, `
		SELECT (
			SELECT count(*) FROM carlina.assets WHERE state = 'active' AND current_revision_id IS NOT NULL
		), (
			SELECT count(*) FROM carlina.face_searches AS search
			JOIN carlina.assets AS asset ON asset.current_revision_id = search.revision_id AND asset.state = 'active'
			WHERE search.detector = $1
		), (
			SELECT count(*) FROM carlina.faces AS face
			JOIN carlina.assets AS asset ON asset.current_revision_id = face.revision_id AND asset.state = 'active'
			WHERE face.score >= $2
		), (
			SELECT count(*) FROM carlina.faces AS face
			JOIN carlina.assets AS asset ON asset.current_revision_id = face.revision_id AND asset.state = 'active'
			WHERE face.by_hand
		)`, media.FaceDetector, media.CertainFace).
		Scan(&status.Photos, &status.Searched, &status.Faces, &status.ByHand)
	if err != nil {
		return Status{}, fmt.Errorf("count faces: %w", err)
	}
	waiting, failed, err := backlog.Count(ctx, repository.pool, media.FaceDetector, chosen.models())
	if err != nil {
		return Status{}, fmt.Errorf("faces: %w", err)
	}
	if status.Failed = failed; status.Enabled {
		status.Waiting = waiting
	}
	return status, nil
}

// Unsearched counts the photos that a member sees and that are still to be searched.
// There are none while the search is off.
func (repository *Repository) Unsearched(ctx context.Context, userID string) (photos int, err error) {
	chosen, err := repository.settings(ctx)
	if err != nil || !chosen.Enabled {
		return 0, err
	}
	err = pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		origins, err := photolist.Origins(ctx, transaction, userID)
		if err != nil {
			return err
		}
		return transaction.QueryRow(ctx, `
			SELECT count(*) FROM carlina.listed_photos AS photo
			WHERE photo.origin_id = ANY($1::uuid[]) AND photo.trashed_at IS NULL
			  AND NOT EXISTS (
				SELECT FROM carlina.face_searches AS search WHERE search.revision_id = photo.revision_id AND search.detector = $2)
			  AND NOT EXISTS (
				SELECT FROM carlina.jobs AS job WHERE job.idempotency_key = $3 || photo.asset_id AND job.state = 'dead')`,
			origins, media.FaceDetector, backlog.Key).Scan(&photos)
	})
	if err != nil {
		return 0, fmt.Errorf("count photos that were not searched for faces: %w", err)
	}
	return photos, nil
}

// RetryFailed gives every photo that could not be searched another chance.
func (repository *Repository) RetryFailed(ctx context.Context, actor settings.Actor) error {
	err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if err := settings.RequireAdministrator(ctx, transaction, actor); err != nil {
			return err
		}
		if _, err := lockSettings(ctx, transaction); err != nil {
			return err
		}
		return backlog.Retry(ctx, transaction)
	})
	if err != nil {
		return fmt.Errorf("search failed photos again: %w", err)
	}
	return nil
}

// TopUp adds photos to a queue that is nearly empty. It reports whether there was
// nothing to add. What somebody has decided about people is worked through also while
// the search is off.
func (repository *Repository) TopUp(ctx context.Context) (complete bool, err error) {
	var chosen record
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) (err error) {
		chosen, err = lockSettings(ctx, transaction)
		if err != nil {
			return err
		}
		if err := people.Resume(ctx, transaction); err != nil {
			return err
		}
		if complete = !chosen.Enabled; complete {
			return nil
		}
		var assetIDs []string
		if assetIDs, complete, err = backlog.Next(ctx, transaction, media.FaceDetector, chosen.models()); err != nil {
			return err
		}
		return request(ctx, transaction, assetIDs)
	})
	if err == nil && complete && chosen.Enabled && len(chosen.Models) > 1 {
		err = repository.changeOver(ctx)
	}
	if err != nil {
		return false, fmt.Errorf("top up the search for faces: %w", err)
	}
	return complete, nil
}
