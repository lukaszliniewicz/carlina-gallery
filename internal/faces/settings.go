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

type record struct {
	Enabled bool `json:"enabled"`
	// Models is empty as long as nobody has chosen any, see UseModels.
	Models []string `json:"models,omitempty"`
}

// models returns the models whose vectors are wanted. The first one is in use.
func (chosen record) models() []string {
	if len(chosen.Models) == 0 {
		return []string{media.SFace}
	}
	return chosen.Models
}

func (repository *Repository) settings(ctx context.Context) (record, error) {
	var chosen record
	err := repository.records.Read(ctx, settingsTopic, &chosen)
	return chosen, err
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

// SetEnabled switches the search on or off. What was found before stays.
func (repository *Repository) SetEnabled(ctx context.Context, actor settings.Actor, enabled bool) error {
	return repository.change(ctx, actor, func(_ context.Context, _ pgx.Tx, chosen *record) error {
		chosen.Enabled = enabled
		return nil
	})
}

// UseModels chooses the models that tell faces apart. The first one is in use. One
// after it works through the library meanwhile, and calling this again in the
// other order changes over. Whom the faces belong to stays, only new ones are
// compared by the other model. The vectors of all other models are deleted.
func (repository *Repository) UseModels(ctx context.Context, actor settings.Actor, models ...string) error {
	return repository.change(ctx, actor, func(ctx context.Context, transaction pgx.Tx, chosen *record) error {
		before := chosen.models()[0]
		chosen.Models = models
		_, err := transaction.Exec(ctx, `DELETE FROM carlina.face_vectors WHERE model <> ALL($1::text[])`, chosen.models())
		if err != nil {
			return fmt.Errorf("delete the vectors of other models: %w", err)
		}
		if now := chosen.models()[0]; now != before {
			return people.UseModel(ctx, transaction, now)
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
// because it would find them all again. The files are due at once.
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
		*chosen = record{}
		return nil
	})
}

// Status is what the settings page shows. The numbers count active photos of all
// libraries.
type Status struct {
	Enabled bool `json:"enabled"`
	// Searched photos were seen by the current detector.
	Searched int `json:"searched"`
	// Waiting photos are searched in the background, or were and still need the
	// vectors of their faces. There are none while the search is off.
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
		Scan(&status.Searched, &status.Faces, &status.ByHand)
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
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		chosen, err := lockSettings(ctx, transaction)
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
	if err != nil {
		return false, fmt.Errorf("top up the search for faces: %w", err)
	}
	return complete, nil
}
