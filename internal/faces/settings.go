package faces

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const settingsTopic = "faces"

type record struct {
	Enabled bool `json:"enabled"`
}

// Enabled says whether photos are searched for faces.
func (repository *Repository) Enabled(ctx context.Context) (bool, error) {
	var chosen record
	err := repository.records.Read(ctx, settingsTopic, &chosen)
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
	return repository.records.Write(ctx, actor, settingsTopic, record{Enabled: enabled})
}

// DeleteAll removes everything about faces and switches the search off, because it
// would find them all again. The files are due at once.
func (repository *Repository) DeleteAll(ctx context.Context, actor settings.Actor) error {
	return repository.records.Change(ctx, actor, settingsTopic, func(ctx context.Context, transaction pgx.Tx, _ []byte) (any, error) {
		for _, statement := range []string{
			`WITH removed AS (DELETE FROM carlina.faces RETURNING store_id, face_id)
			INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
			SELECT store_id, ` + files.Key() + `, statement_timestamp() FROM removed`,
			`DELETE FROM carlina.face_searches`,
			// These were on the list before. A worker may still be writing some of them, and
			// reserved them for a day.
			`UPDATE carlina.preview_files_to_delete SET delete_after = statement_timestamp() + interval '1 day'
			WHERE object_key LIKE '` + files.Folder + `/%' AND delete_after > statement_timestamp() + interval '1 day'`,
			`UPDATE carlina.jobs SET idempotency_key = NULL
			WHERE state = 'dead' AND kind = '` + JobKind + `' AND idempotency_key IS NOT NULL`,
		} {
			if _, err := transaction.Exec(ctx, statement); err != nil {
				return nil, fmt.Errorf("delete all faces: %w", err)
			}
		}
		return record{}, nil
	})
}

// Status is what the settings page shows. The numbers count active photos of all
// libraries.
type Status struct {
	Enabled bool `json:"enabled"`
	// Searched photos were seen by the current detector.
	Searched int `json:"searched"`
	// Waiting photos are searched in the background. There are none while the search
	// is off.
	Waiting int `json:"waiting"`
	// Failed photos stay as they are until RetryFailed is called.
	Failed int `json:"failed"`
	// Faces is how many there are, also of a former detector.
	Faces int `json:"faces"`
}

func (repository *Repository) Status(ctx context.Context) (Status, error) {
	var status Status
	var err error
	if status.Enabled, err = repository.Enabled(ctx); err != nil {
		return Status{}, err
	}
	err = repository.pool.QueryRow(ctx, `
		SELECT count(DISTINCT search.revision_id) FILTER (WHERE search.detector = $1), count(face.face_id)
		FROM carlina.face_searches AS search
		JOIN carlina.assets AS asset ON asset.current_revision_id = search.revision_id AND asset.state = 'active'
		LEFT JOIN carlina.faces AS face ON face.revision_id = search.revision_id`, media.FaceDetector).Scan(&status.Searched, &status.Faces)
	if err != nil {
		return Status{}, fmt.Errorf("count faces: %w", err)
	}
	waiting, failed, err := backlog.Count(ctx, repository.pool, media.FaceDetector)
	if err != nil {
		return Status{}, fmt.Errorf("faces: %w", err)
	}
	if status.Failed = failed; status.Enabled {
		status.Waiting = waiting
	}
	return status, nil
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
// nothing to add.
func (repository *Repository) TopUp(ctx context.Context) (complete bool, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		chosen, err := lockSettings(ctx, transaction)
		if complete = !chosen.Enabled; err != nil || complete {
			return err
		}
		var assetIDs []string
		if assetIDs, complete, err = backlog.Next(ctx, transaction, media.FaceDetector); err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `
			INSERT INTO carlina.jobs (queue, kind, idempotency_key, priority, payload)
			SELECT 'media', $2, $3 || asset_id, $4, jsonb_build_object('asset_id', asset_id)
			FROM unnest($1::uuid[]) AS asset_id ORDER BY asset_id
			ON CONFLICT (idempotency_key) WHERE idempotency_key IS NOT NULL DO NOTHING`,
			assetIDs, backlog.Kind, backlog.Key, backlog.Priority)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("top up the search for faces: %w", err)
	}
	return complete, nil
}
