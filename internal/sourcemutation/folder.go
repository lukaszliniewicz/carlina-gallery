package sourcemutation

import (
	"context"
	"errors"
	"fmt"
	"path"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

// localFolder is the kind of a move whose file has a place that the gallery knows: in a
// folder on this server, or in a folder that has gone to the trash of Nextcloud.
const localFolder = "local_folder"

// Why the gallery cannot change something in a folder.
const (
	FileChanged        = "changed"       // the file is gone, or not the one that the gallery knows
	FolderAway         = "away"          // the folder or its drive is not there
	FolderReadOnly     = "read_only"     // it is mounted so that nobody can write to it
	FolderNotPermitted = "not_permitted" // the user of the gallery may not write to it
	DiskFull           = "disk_full"
	DriveUnsuitable    = "drive_unsuitable" // the drive cannot move a file without replacing another one

	// In Nextcloud.
	Refused         = "refused"          // it does not allow this
	Locked          = "locked"           // somebody else has the file open
	NoRoom          = "no_room"          // the account has no space left
	NoTrash         = "no_trash"         // it would not keep the folder so that it can come back
	PasswordRefused = "password_refused" // it wants another app password
	Unreachable     = "unreachable"      // it does not answer, and nothing has been sent
	NoAnswer        = "no_answer"        // something has been sent, and nobody knows yet what has become of it
)

// CannotChange says why something in a folder is as it was.
type CannotChange struct {
	Reason string
	Cause  error
}

func (problem *CannotChange) Error() string {
	if problem.Cause == nil {
		return "the folder was not changed: " + problem.Reason
	}
	return "the folder was not changed: " + problem.Reason + ": " + problem.Cause.Error()
}
func (problem *CannotChange) Unwrap() error { return problem.Cause }

var (
	// ErrTaken means that something else already has the name.
	ErrTaken = errors.New("another file has this name")
	// ErrMayStillMove means that Nextcloud can still move a file, wherever it is now.
	ErrMayStillMove = errors.New("nobody knows yet what becomes of a file")
)

// Folders are those that the gallery may change. Package source implements them.
type Folders interface {
	// OpenFolder opens the folder of a source for the file that a scan knows by an identity.
	OpenFolder(ctx context.Context, sourceID, identity string) (Folder, error)
	// PhotoReturned decides whether the chosen folders of a source include a file at
	// its present path, and imports it if it is not the one that the gallery shows.
	PhotoReturned(ctx context.Context, tx pgx.Tx, fileID string) error
}

// Folder is the open folder of a source. A file is named by its path and its ETag,
// so that nothing happens to another one.
type Folder interface {
	// FreeInTrash is a place for a file in the trash of the folder, but none of those
	// that are taken although nothing is there.
	FreeInTrash(path string, taken []string) (string, error)
	// Free is the path itself or, if something is there or it is taken, one with a number.
	Free(ctx context.Context, path string, taken []string) (string, error)
	// Look gives the identity that the file has for a scan, or nothing if it is not
	// there. If the whole folder is not there, that is an error.
	Look(ctx context.Context, path, etag string) (identity string, err error)
	// Move never replaces anything, and does not begin when ctx is over. If the error is
	// a CannotChange, this call has not moved the file. After any other one, only a look
	// tells where it is, and after ErrMayStillMove only a look at some later time.
	Move(ctx context.Context, from, to, etag string) error
	// PutBack returns whatever is in the trash at to, if anything is. If its old place
	// is taken, it gets one with a number.
	PutBack(from, to string) error
	Close()
}

// fileMove is the move of such a photo.
type fileMove struct {
	executionIntent
	photo                            asset
	sourceID, fileID, identity, etag string
	// original is where the file is for people, also while it is in the trash.
	original string
	// from is where the file was when the move began. If to is not empty, a worker has
	// begun to move it there, and it is at one of the two places.
	from, to string
}

// beginInFolder writes down that such a file is on its way. It returns
// ErrUnsupported if the gallery may not change the folder, or if the file has
// changed or is just getting another place.
func beginInFolder(ctx context.Context, tx pgx.Tx, actor Actor, photo asset, operation Operation) (string, error) {
	var fileID string
	err := tx.QueryRow(ctx, `
		SELECT file.source_object_id::text
		FROM carlina.source_assets AS source_asset
		JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
		JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
		WHERE source_asset.asset_id = $1::uuid AND source.state = 'active' AND source.may_change
		  AND file.state = 'active' AND file.etag IS NOT NULL AND file.trash_emptied_at IS NULL
		  AND file.mutation_state = CASE $2 WHEN 'restore' THEN 'trashed' ELSE 'active' END
		  AND (file.handled_version <> file.version) IS NOT TRUE
		  AND NOT carlina.is_moving(source.source_binding_id, file.path)
		FOR UPDATE OF source_asset, file, source`, photo.assetID, operation).Scan(&fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnsupported
	}
	if err != nil {
		return "", fmt.Errorf("lock a file: %w", err)
	}
	mutationID, err := insertIntent(ctx, tx, actor, photo, operation, localFolder)
	if err != nil {
		return "", err
	}
	pending := TrashPending
	if operation == Restore {
		pending = RestorePending
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects
		SET mutation_generation = mutation_generation + 1, mutation_state = $2, mutation_id = $3::uuid, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, fileID, pending, mutationID); err != nil {
		return "", fmt.Errorf("set the state of a file: %w", err)
	}
	return mutationID, nil
}

// lockFileMove locks a move that is not over, in the order of all moves: the source,
// its file, the move and the photo. The job comes after them.
func lockFileMove(ctx context.Context, tx pgx.Tx, mutationID string) (fileMove, error) {
	var move fileMove
	err := tx.QueryRow(ctx, `
		SELECT source_asset.source_binding_id::text, source_asset.source_object_id::text
		FROM carlina.source_mutation_intents AS move JOIN carlina.source_assets AS source_asset USING (asset_id)
		WHERE move.mutation_id = $1::uuid`, mutationID).Scan(&move.sourceID, &move.fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return fileMove{}, ErrNotFound
	}
	if err != nil {
		return fileMove{}, fmt.Errorf("find the file of a move: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		SELECT FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR UPDATE`, move.sourceID); err != nil {
		return fileMove{}, fmt.Errorf("lock the source of a move: %w", err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT external_id, etag, path, COALESCE(trash_path, path), COALESCE(moving_to, '')
		FROM carlina.source_objects WHERE source_object_id = $1::uuid FOR UPDATE`, move.fileID).Scan(
		&move.identity, &move.etag, &move.original, &move.from, &move.to); err != nil {
		return fileMove{}, fmt.Errorf("lock the file of a move: %w", err)
	}
	if move.executionIntent, move.photo, err = lockExecution(ctx, tx, mutationID); err != nil {
		return fileMove{}, err
	}
	if move.photo.generation != move.generation || move.photo.mutationID != mutationID || !pendingFor(move.operation, move.photo.state) {
		return fileMove{}, ErrGeneration
	}
	return move, nil
}

// withFileMove does one step of a move that has everything locked.
func (p *Processor) withFileMove(ctx context.Context, mutationID string, step func(pgx.Tx, fileMove) error) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, pgx.BeginTxFunc(ctx, p.repository.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
			move, err := lockFileMove(ctx, tx, mutationID)
			if err != nil {
				return err
			}
			return step(tx, move)
		})
	})
	return err
}

// moveFile is one attempt to move a file to a place that the gallery knows. That place is
// written down before. After the move, the gallery looks where the file is, and if this
// worker does not come that far, the next one begins with that look. So a photo stays
// where it was only if its file was seen there, or is certainly gone.
//
// The cause is why the photo stays, or why somebody has to look again.
func (p *Processor) moveFile(ctx context.Context, job jobs.Job, mutationID string) (cause, err error) {
	if p.Folders == nil {
		return nil, ErrUnsupported
	}
	var move fileMove
	if err := p.withFileMove(ctx, mutationID, func(_ pgx.Tx, locked fileMove) error {
		move = locked
		return nil
	}); err != nil {
		return nil, err
	}
	folder, err := p.Folders.OpenFolder(ctx, move.sourceID, move.identity)
	if err != nil {
		if move.to != "" {
			return err, p.lookLater(ctx, job, mutationID)
		}
		return p.fileStays(ctx, job, mutationID, err)
	}
	defer folder.Close()
	for {
		if move.to != "" {
			place, identity, err := move.find(ctx, folder)
			if err == nil && place == "" && move.operation == Trash {
				// Somebody can have saved another file just before a worker moved it and
				// died. Nobody would find it in the trash.
				err = folder.PutBack(move.from, move.to)
			}
			switch {
			case err != nil:
				return errors.Join(cause, err), p.lookLater(ctx, job, mutationID)
			case place == move.to:
				return cause, p.fileMoved(ctx, job, mutationID, identity)
			case errors.Is(cause, ErrMayStillMove):
				return cause, p.lookLater(ctx, job, mutationID)
			case place == "":
				return p.fileStays(ctx, job, mutationID, &CannotChange{Reason: FileChanged, Cause: cause})
			case errors.Is(cause, ErrTaken):
				move.to = ""
			case cause != nil:
				return p.fileStays(ctx, job, mutationID, cause)
			}
		}
		var until time.Time
		if move.to, until, err = p.choosePlace(ctx, job, move, folder); err != nil {
			return p.fileStays(ctx, job, mutationID, err)
		}
		leased, done := context.WithDeadline(ctx, until)
		cause = folder.Move(leased, move.from, move.to, move.etag)
		done()
		var refused *CannotChange
		if errors.As(cause, &refused) && refused.Reason != FileChanged {
			return p.fileStays(ctx, job, mutationID, cause)
		}
	}
}

// find looks for the file of a move. The rename of a worker that hangs can take effect
// between two looks. So a file that is at neither place can have come to the new one.
func (move fileMove) find(ctx context.Context, folder Folder) (place, identity string, err error) {
	for _, place := range []string{move.to, move.from, move.to} {
		if identity, err := folder.Look(ctx, place, move.etag); err != nil || identity != "" {
			return place, identity, err
		}
	}
	return "", "", nil
}

// choosePlace writes down where a file is to go, and says until when this worker may
// move it there. If an earlier worker has chosen a place, it stays the same, because
// the file can still arrive there.
func (p *Processor) choosePlace(ctx context.Context, job jobs.Job, move fileMove, folder Folder) (place string, until time.Time, err error) {
	place = move.to
	var taken []string
	for {
		if place == "" {
			if move.operation == Trash {
				place, err = folder.FreeInTrash(move.original, taken)
			} else {
				place, err = folder.Free(ctx, move.original, taken)
			}
			if err != nil {
				return "", until, err
			}
		}
		until, err = p.takePlace(ctx, job, move.mutationID, place)
		if !errors.Is(err, ErrTaken) {
			return place, until, err
		}
		taken, place = append(taken, place), ""
	}
}

// takePlace writes down a place if the person may still move the file. A place in the
// trash belongs to one photo also after somebody has taken its file out by hand: some
// disks cannot tell that file from the next one there. Other libraries can have the same
// folder, so all sources about the same files count. If two workers take the same place
// at once, neither sees the other one, and PostgreSQL makes one of them try again.
func (p *Processor) takePlace(ctx context.Context, job jobs.Job, mutationID, place string) (until time.Time, err error) {
	err = p.withFileMove(ctx, mutationID, func(tx pgx.Tx, move fileMove) error {
		var allowed bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT FROM carlina.source_bindings AS source
				JOIN carlina.library_memberships AS member ON member.library_id = source.library_id AND member.user_id = $2::uuid
				JOIN carlina.users AS person ON person.user_id = member.user_id
				WHERE source.source_binding_id = $1::uuid AND source.state = 'active' AND source.may_change
				  AND (source.kind = 'local_readonly' OR source.created_by = person.user_id)
				  AND person.state = 'active' AND member.state = 'active' AND member.role IN ('owner', 'manager', 'contributor'))`,
			move.sourceID, move.userID).Scan(&allowed); err != nil {
			return fmt.Errorf("check who moves a photo: %w", err)
		}
		if !allowed {
			return &CannotChange{Reason: "authority_lost"}
		}
		var taken bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT FROM (
					SELECT source_object_id, source_binding_id FROM carlina.source_objects WHERE lower(normalize(trash_path)) = lower(normalize($3))
					UNION ALL
					SELECT source_object_id, source_binding_id FROM carlina.source_objects WHERE lower(normalize(moving_to)) = lower(normalize($3))
				) AS other
				WHERE other.source_object_id <> $1::uuid AND other.source_binding_id IN (SELECT carlina.same_files($2::uuid)))
				OR carlina.is_moving($2::uuid, $3)`,
			move.fileID, move.sourceID, place).Scan(&taken); err != nil {
			return fmt.Errorf("look for a photo that has a place already: %w", err)
		}
		if taken {
			return ErrTaken
		}
		// From here on, only the worker that has the job may touch the file, and only
		// for as long as it has it.
		begun := time.Now()
		held, err := p.repository.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil)
		if err != nil {
			return err
		}
		until = begun.Add(held.LeaseExpiresAt.Sub(held.UpdatedAt))
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_objects SET moving_to = $2 WHERE source_object_id = $1::uuid`, move.fileID, place); err != nil {
			return fmt.Errorf("write down where a file goes: %w", err)
		}
		return nil
	})
	return until, err
}

// fileMoved ends the move of a file that was seen at its new place.
func (p *Processor) fileMoved(ctx context.Context, job jobs.Job, mutationID, identity string) error {
	return p.withFileMove(ctx, mutationID, func(tx pgx.Tx, move fileMove) error {
		if move.operation == Trash {
			// Some disks cannot tell a file from the next one with its name. There, the
			// file leaves its identity to the next one.
			if _, err := tx.Exec(ctx, `
				UPDATE carlina.source_objects
				SET mutation_generation = mutation_generation + 1, mutation_state = 'trashed', trash_path = moving_to, moving_to = NULL,
					external_id = CASE external_id WHEN $2 THEN external_id ELSE 'trashed:' || mutation_id END,
					absent_since = NULL, updated_at = clock_timestamp()
				WHERE source_object_id = $1::uuid`, move.fileID, identity); err != nil {
				return fmt.Errorf("record a file in the trash: %w", err)
			}
		} else if err := fileReturned(ctx, tx, move, identity); err != nil {
			return err
		}
		if err := announce.Write(ctx, tx, move.sourceID, announce.Change{From: move.from, To: move.to}); err != nil {
			return err
		}
		// Only a file whose content the gallery shows can be moved.
		if err := KeepVersions(ctx, tx, []string{move.fileID}); err != nil {
			return err
		}
		if err := finishLifecycle(ctx, tx, move.executionIntent, true, ""); err != nil {
			return err
		}
		if move.operation == Restore {
			if err := p.Folders.PhotoReturned(ctx, tx, move.fileID); err != nil {
				return err
			}
		}
		_, err := p.repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
		return err
	})
}

func fileReturned(ctx context.Context, tx pgx.Tx, move fileMove, identity string) error {
	if err := ClearPlaces(ctx, tx, move.sourceID, []string{move.fileID}, []string{identity}, []string{move.to}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects AS file
		SET mutation_generation = mutation_generation + 1, mutation_state = 'active', trash_path = NULL, moving_to = NULL,
			external_id = $2, path = $3, name = $4, state = 'active', missing_at = NULL, absent_since = NULL,
			folder_id = (SELECT folder.folder_id FROM carlina.source_folders AS folder
				WHERE folder.source_binding_id = file.source_binding_id AND folder.path = $5 AND folder.absent_since IS NULL LIMIT 1),
			updated_at = clock_timestamp()
		WHERE file.source_object_id = $1::uuid`, move.fileID, identity, move.to, path.Base(move.to), path.Dir(move.to)); err != nil {
		return fmt.Errorf("record a restored file: %w", err)
	}
	return nil
}

// ClearPlaces makes room for files that the gallery has just put somewhere. A file has no
// ID if it is new. Whatever else was at such a place is gone, or the file would not be
// there. A scan can also have seen the file already, and taken it for a new one.
func ClearPlaces(ctx context.Context, tx pgx.Tx, sourceID string, fileIDs, identities, paths []string) error {
	rows, _ := tx.Query(ctx, `
		WITH arrived AS (
			SELECT NULLIF(id, '')::uuid AS id, identity, path FROM unnest($2::text[], $3::text[], $4::text[]) AS file (id, identity, path)
		)
		UPDATE carlina.source_objects AS other
		SET external_id = CASE WHEN external_id = ANY($3::text[]) THEN 'gone:' || source_object_id ELSE external_id END,
			state = 'missing', missing_at = COALESCE(missing_at, clock_timestamp()), absent_since = NULL, updated_at = clock_timestamp()
		WHERE source_object_id IN (
			SELECT same.source_object_id FROM arrived CROSS JOIN LATERAL (
				SELECT source_object_id FROM carlina.source_objects
				WHERE source_binding_id = $1::uuid AND external_id = arrived.identity AND mutation_state = 'active' OFFSET 0) AS same
			WHERE same.source_object_id IS DISTINCT FROM arrived.id
			UNION ALL
			SELECT same.source_object_id FROM arrived CROSS JOIN LATERAL (
				SELECT source_object_id FROM carlina.source_objects
				WHERE source_binding_id = $1::uuid AND path = arrived.path AND mutation_state = 'active' AND state = 'active' OFFSET 0) AS same
			WHERE same.source_object_id IS DISTINCT FROM arrived.id)
		RETURNING source_object_id::text`, sourceID, fileIDs, identities, paths)
	displaced, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("clear the places of files: %w", err)
	}
	return photos.RefreshFiles(ctx, tx, displaced)
}

// fileStays ends the move of a file that was seen at its old place, or is gone. If
// nobody can say why it did not move, the job is tried again.
func (p *Processor) fileStays(ctx context.Context, job jobs.Job, mutationID string, problem error) (cause, err error) {
	var known *CannotChange
	if errors.As(problem, &known) {
		return problem, p.withFileMove(ctx, mutationID, func(tx pgx.Tx, move fileMove) error {
			if err := p.repository.rollBackFile(ctx, tx, move, "source."+known.Reason); err != nil {
				return err
			}
			_, err := p.repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
			return err
		})
	}
	return nil, errors.Join(problem, p.withFileMove(ctx, mutationID, func(tx pgx.Tx, move fileMove) error {
		if _, err := p.repository.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET moving_to = NULL WHERE source_object_id = $1::uuid`, move.fileID)
		return err
	}))
}

// rollBackFile gives a photo the state that it had before the move.
func (r *Repository) rollBackFile(ctx context.Context, tx pgx.Tx, move fileMove, failure string) error {
	changed := failure == "source."+FileChanged
	if move.operation == Restore {
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_objects
			SET mutation_generation = mutation_generation + 1, mutation_state = 'trashed', moving_to = NULL,
				trash_emptied_at = CASE WHEN $2 THEN clock_timestamp() END, updated_at = clock_timestamp()
			WHERE source_object_id = $1::uuid`, move.fileID, changed); err != nil {
			return fmt.Errorf("record that a file stays in the trash: %w", err)
		}
	} else {
		// A scan can have found another file in this place. Then this one is gone.
		if _, err := tx.Exec(ctx, `
			UPDATE carlina.source_objects AS file
			SET mutation_generation = mutation_generation + 1, mutation_state = 'active', moving_to = NULL,
				state = CASE WHEN other.is_there THEN 'missing' ELSE file.state END,
				missing_at = CASE WHEN other.is_there THEN clock_timestamp() ELSE file.missing_at END, updated_at = clock_timestamp()
			FROM (SELECT EXISTS (
				SELECT FROM carlina.source_objects WHERE source_binding_id = $2::uuid AND path = $3 AND source_object_id <> $1::uuid
				  AND state = 'active' AND mutation_state = 'active') AS is_there) AS other
			WHERE file.source_object_id = $1::uuid`, move.fileID, move.sourceID, move.original); err != nil {
			return fmt.Errorf("record that a file stays where it is: %w", err)
		}
		if changed {
			if _, err := tx.Exec(ctx, `
				UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE source_binding_id = $1::uuid`, move.sourceID); err != nil {
				return fmt.Errorf("ask for a scan: %w", err)
			}
		}
	}
	return finishLifecycle(ctx, tx, move.executionIntent, false, failure)
}

// takeBackFile is TakeBack for such a file.
func (r *Repository) takeBackFile(ctx context.Context, tx pgx.Tx, mutationID string) (bool, error) {
	move, err := lockFileMove(ctx, tx, mutationID)
	if errors.Is(err, ErrGeneration) || err == nil && move.to != "" {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cancelled, err := r.cancelJob(ctx, tx, mutationID); err != nil || !cancelled {
		return false, err
	}
	return true, r.rollBackFile(ctx, tx, move, "source.cancelled")
}

// lookLater leaves a move as it is until a worker can find out where the file is. That
// can take as long as a drive is away, so it does not count as a failed attempt.
func (p *Processor) lookLater(ctx context.Context, job jobs.Job, mutationID string) error {
	return p.withFileMove(ctx, mutationID, func(tx pgx.Tx, _ fileMove) error {
		_, err := p.repository.jobs.DeferTx(ctx, tx, job.CurrentLease(), lookAgain)
		return err
	})
}

var lookAgain = jobs.Failure{Code: "source.look_again", Message: "nobody can say yet where the file is", Retryable: true}

// failFileMove ends an attempt that has failed for a reason of the gallery itself.
func (p *Processor) failFileMove(ctx context.Context, job jobs.Job, mutationID string, failure jobs.Failure) (failed jobs.Job, err error) {
	err = p.withFileMove(ctx, mutationID, func(tx pgx.Tx, move fileMove) error {
		if move.to != "" {
			failed, err = p.repository.jobs.DeferTx(ctx, tx, job.CurrentLease(), lookAgain)
			return err
		}
		if failed, err = p.repository.jobs.FailTx(ctx, tx, job.CurrentLease(), failure); err != nil {
			return err
		}
		return p.endFileMove(ctx, tx, move, failed)
	})
	if errors.Is(err, ErrGeneration) || errors.Is(err, ErrNotFound) {
		return p.repository.FailSourceMutation(ctx, job, failure)
	}
	return failed, err
}

// recoverFileMove takes a move from a worker that has died, and reports whether there
// was one.
func (p *Processor) recoverFileMove(ctx context.Context, job jobs.Job, mutationID string) (recovered jobs.Job, done bool, err error) {
	err = p.withFileMove(ctx, mutationID, func(tx pgx.Tx, move fileMove) error {
		if move.to != "" {
			if err := revalidateExpiredLease(ctx, tx, job); err != nil {
				return err
			}
			recovered, err = requeueExpired(ctx, tx, job, lookAgain)
			return err
		}
		if recovered, err = p.repository.jobs.RecoverExpiredDomainJobTx(ctx, tx, job.ID, "source", "source.mutation", job.IdempotencyKey,
			jobs.Failure{Code: "source.mutation_lease_expired", Message: "source mutation worker lease expired", Retryable: true}); err != nil {
			return err
		}
		return p.endFileMove(ctx, tx, move, recovered)
	})
	if errors.Is(err, ErrGeneration) || errors.Is(err, ErrNotFound) {
		return p.repository.reapExpiredSourceMutation(ctx, job)
	}
	return recovered, err == nil, err
}

func (p *Processor) endFileMove(ctx context.Context, tx pgx.Tx, move fileMove, job jobs.Job) error {
	switch job.State {
	case jobs.StateDead:
		return p.repository.rollBackFile(ctx, tx, move, "source.execution_failed")
	case jobs.StateCancelled:
		return p.repository.rollBackFile(ctx, tx, move, "source.cancelled")
	}
	return nil
}
