package source

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// skippedTooLarge: a photo over the size limit that the administrator has set.
// Unlike the other reasons, this one changes without a scan.
const skippedTooLarge = "too_large"

// maximumFailedListed is how many photos the list of failed ones has at most.
const maximumFailedListed = 200

// Status says what is going on with a source.
type Status struct {
	// Checking is there while a scan runs.
	Checking *Checking `json:"checking,omitempty"`
	// CheckedAt is when the last scan ended that went through the whole source.
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	// ChangesAfterSeconds is after how long the gallery looks whether others have changed
	// something there. It is zero if the system says so at once, and missing before the
	// first scan.
	ChangesAfterSeconds *int         `json:"changes_after_seconds,omitempty"`
	Unavailable         *Unavailable `json:"unavailable,omitempty"`
	// Paused is true while the account of whoever added the source is switched off.
	// Its photos stay, and nothing new comes in.
	Paused bool `json:"paused,omitempty"`
	// Photos are shown with their present content. Waiting ones are still to come
	// in, and failed ones could not. An edited photo that waits or failed is still
	// shown with its old content. Counting takes too long for a page that asks
	// every few seconds, so a worker keeps the numbers up to date.
	Photos  int `json:"photos"`
	Waiting int `json:"waiting"`
	Failed  int `json:"failed"`
	// Skipped is what the gallery leaves out. Only the owner of the source sees it.
	Skipped skippedList `json:"skipped,omitempty"`
}

type Checking struct {
	FoldersLeft int `json:"folders_left"`
}

// Unavailable says since when a source cannot be read, and why.
type Unavailable struct {
	Since  time.Time `json:"since"`
	Reason string    `json:"reason"`
}

// FailedPhoto is a file whose present content could not be imported.
type FailedPhoto struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Path is relative to the chosen folder.
	Path     string    `json:"path"`
	Reason   string    `json:"reason"`
	FailedAt time.Time `json:"failed_at"`
}

// failedFile has the same condition as the index source_objects_failed.
const failedFile = `file.state = 'active' AND file.mutation_state = 'active'
	AND file.handled_version IS DISTINCT FROM file.version AND file.failed_etag = COALESCE(file.etag, '')`

// relativeToChosen makes a path in a source one below its chosen folder.
const relativeToChosen = `ltrim(substr(%s, length(COALESCE(source.local_root_path, source.root_reference)) + 1), '/')`

// CountPhotos brings the numbers of all sources up to date. RunScans does that all
// the time, but photos that come in after its end are not in them.
func (coordinator *Coordinator) CountPhotos(ctx context.Context) error {
	_, err := coordinator.countPhotos(ctx)
	return err
}

// countPhotos reports whether the numbers will soon change again, because photos are
// coming in. A source that cannot be counted does not hold up the others.
func (coordinator *Coordinator) countPhotos(ctx context.Context) (changing bool, err error) {
	largest, err := coordinator.largestFile(ctx)
	if err != nil {
		return false, err
	}
	pool := coordinator.repository.pool
	rows, err := pool.Query(ctx, `
		SELECT source_binding_id::text, unavailable_since IS NULL FROM carlina.source_bindings WHERE state = 'active'`)
	if err != nil {
		return false, fmt.Errorf("find sources to count: %w", err)
	}
	type countedSource struct {
		ID        string
		Available bool
	}
	sources, err := pgx.CollectRows(rows, pgx.RowToStructByPos[countedSource])
	if err != nil {
		return false, fmt.Errorf("find sources to count: %w", err)
	}
	var failures []error
	for _, source := range sources {
		waiting, err := countSource(ctx, pool, source.ID, largest)
		failures = append(failures, err)
		changing = changing || (source.Available && waiting > 0)
	}
	return changing, errors.Join(failures...)
}

func countSource(ctx context.Context, pool *pgxpool.Pool, sourceID string, largest int64) (waiting int, err error) {
	skipped, err := listSkipped(ctx, pool, sourceID)
	if err != nil {
		return 0, err
	}
	var status, before Status
	var large skippedEntry
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE file.handled_version = file.version),
			count(*) FILTER (WHERE `+fileToImport+` AND file.content_length <= $2),
			count(*) FILTER (WHERE `+failedFile+`),
			count(*) FILTER (WHERE `+fileToImport+` AND file.content_length > $2),
			COALESCE((array_agg(`+fmt.Sprintf(relativeToChosen, "file.path")+` ORDER BY file.path)
				FILTER (WHERE `+fileToImport+` AND file.content_length > $2))[:$3], '{}'),
			(SELECT waiting FROM carlina.source_bindings WHERE source_binding_id = $1::uuid),
			(SELECT failed FROM carlina.source_bindings WHERE source_binding_id = $1::uuid)
		FROM carlina.source_objects AS file JOIN carlina.source_bindings AS source ON source.source_binding_id = file.source_binding_id
		WHERE file.source_binding_id = $1::uuid AND file.state = 'active' AND file.mutation_state = 'active' AND NOT EXISTS (
			SELECT FROM carlina.source_selection_decisions AS decision
			WHERE decision.source_object_id = file.source_object_id AND decision.policy_id = source.active_policy_id
			  AND decision.action = 'exclude')`, sourceID, largest, skippedExamples).Scan(
		&status.Photos, &status.Waiting, &status.Failed, &large.Count, &large.Examples, &before.Waiting, &before.Failed); err != nil {
		return 0, fmt.Errorf("count the photos of a source: %w", err)
	}
	if large.Count > 0 {
		large.Reason = skippedTooLarge
		index, _ := skipped.find(large.Reason)
		skipped = slices.Insert(skipped, index, large)
	}
	// If somebody has asked to try the failed photos again since then, this is too old.
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.source_bindings SET photos = $2, waiting = $3, failed = $4, skipped = $5
		WHERE source_binding_id = $1::uuid AND (waiting, failed) = ($6::integer, $7::integer)
		  AND (photos, waiting, failed, skipped) IS DISTINCT FROM ($2::integer, $3::integer, $4::integer, $5::jsonb)`,
		sourceID, status.Photos, status.Waiting, status.Failed, skipped, before.Waiting, before.Failed); err != nil {
		return 0, fmt.Errorf("record the photos of a source: %w", err)
	}
	return status.Waiting, nil
}

// listSkipped adds up what is left out in all folders of a source.
func listSkipped(ctx context.Context, database queryer, sourceID string) (skippedList, error) {
	rows, err := database.Query(ctx, `
		SELECT `+fmt.Sprintf(relativeToChosen, "folder.path")+`, folder.skipped
		FROM carlina.source_folders AS folder JOIN carlina.source_bindings AS source USING (source_binding_id)
		WHERE folder.source_binding_id = $1::uuid AND folder.skipped <> '[]' AND NOT folder.in_trash ORDER BY folder.path`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list what is left out of a source: %w", err)
	}
	all := skippedList{}
	var folder string
	var skipped skippedList
	if _, err := pgx.ForEachRow(rows, []any{&folder, &skipped}, func() error {
		for _, entry := range skipped {
			index, exists := all.find(entry.Reason)
			if !exists {
				all = slices.Insert(all, index, skippedEntry{Reason: entry.Reason, Examples: []string{}})
			}
			sum := &all[index]
			sum.Count += entry.Count
			for _, name := range entry.Examples[:min(len(entry.Examples), skippedExamples-len(sum.Examples))] {
				sum.Examples = append(sum.Examples, strings.Trim(folder+"/"+name, "/"))
			}
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list what is left out of a source: %w", err)
	}
	return all, nil
}

// ListFailed lists the photos of a source that could not be imported, the last
// ones first. Only its owner may see them.
func (coordinator *Coordinator) ListFailed(ctx context.Context, session identity.Session, sourceID string) ([]FailedPhoto, error) {
	if !uuidPattern.MatchString(sourceID) {
		return nil, ErrInvalidInput
	}
	repository := coordinator.repository
	photos := make([]FailedPhoto, 0)
	err := pgx.BeginTxFunc(ctx, repository.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := repository.validateSession(ctx, tx, session); err != nil {
			return err
		}
		var owned bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM carlina.source_bindings AS source
				WHERE source.source_binding_id = $1::uuid AND source.created_by = $2::uuid AND `+ownedSource+`)`,
			sourceID, session.User.ID).Scan(&owned); err != nil {
			return fmt.Errorf("find the source: %w", err)
		}
		if !owned {
			return ErrNotFound
		}
		rows, err := tx.Query(ctx, `
			SELECT file.source_object_id::text, file.name, `+fmt.Sprintf(relativeToChosen, "file.path")+`, file.failure, file.failed_at
			FROM carlina.source_objects AS file JOIN carlina.source_bindings AS source ON source.source_binding_id = file.source_binding_id
			WHERE file.source_binding_id = $1::uuid AND `+failedFile+` AND `+selectedFile+`
			ORDER BY file.failed_at DESC, file.source_object_id LIMIT $2`, sourceID, maximumFailedListed)
		if err == nil {
			photos, err = pgx.CollectRows(rows, pgx.RowToStructByPos[FailedPhoto])
		}
		if err != nil {
			return fmt.Errorf("list failed photos: %w", err)
		}
		return nil
	})
	return photos, err
}

// RetryFailed tries all photos of a source again that could not be imported.
func (coordinator *Coordinator) RetryFailed(ctx context.Context, session identity.Session, sourceID string) error {
	return coordinator.changeSource(ctx, session, sourceID, `
		WITH again AS (
			UPDATE carlina.source_objects AS file SET failed_etag = NULL, failure = NULL, failed_at = NULL
			FROM carlina.source_bindings AS source
			WHERE source.source_binding_id = $1::uuid AND file.source_binding_id = $1::uuid AND `+failedFile+` AND `+selectedFile+`
		)
		UPDATE carlina.source_bindings SET waiting = waiting + failed, failed = 0 WHERE source_binding_id = $1::uuid`)
}

// LookNow scans a source as soon as possible, and lists every folder.
func (coordinator *Coordinator) LookNow(ctx context.Context, session identity.Session, sourceID string) error {
	return coordinator.changeSource(ctx, session, sourceID, `
		UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp(), full_check_at = NULL
		WHERE source_binding_id = $1::uuid`)
}

func (coordinator *Coordinator) changeSource(ctx context.Context, session identity.Session, sourceID, statement string) error {
	if !uuidPattern.MatchString(sourceID) {
		return ErrInvalidInput
	}
	repository := coordinator.repository
	return pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		if err := repository.validateSession(ctx, tx, session); err != nil {
			return err
		}
		if err := authorizeSource(ctx, tx, sourceID, session.User.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, statement, sourceID); err != nil {
			return fmt.Errorf("change a source: %w", err)
		}
		return nil
	})
}
