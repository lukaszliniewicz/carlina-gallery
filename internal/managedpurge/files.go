package managedpurge

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/announce"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

// A photo in a folder on this server that the gallery may change can be deleted for
// good like one that the gallery keeps itself: by the owner, after thirty days in the
// trash, with the same confirmation. Instead of a plan with blobs, there is one file.

// Folders are those on this server that the gallery may change. Package source
// implements it.
type Folders interface {
	// OpenInTrash reads the file at a place in the trash of its folder. It gives nil if
	// nothing is there any more, and an error if nobody can say that.
	OpenInTrash(ctx context.Context, sourceID, path string) (FileInTrash, error)
}

// FileInTrash is a file that has been read.
type FileInTrash interface {
	SHA256() string
	// Delete deletes it for good, unless it has changed since it was read.
	Delete() error
	Close()
}

// trashedFile is the file of a photo in the trash of its folder, and what has to be in
// it: size and time can be those of another photo, and all but the content can be new
// after the folder was copied to another disk.
type trashedFile struct{ source, id, path, sha256 string }

// lockTrashedFile locks the file of a photo with its source, before the photo itself,
// like everything that moves files. It returns nothing if the file may not be deleted,
// or if the photo has none, because the gallery keeps it itself.
func lockTrashedFile(ctx context.Context, tx pgx.Tx, assetID string) (file *trashedFile, exists bool, err error) {
	var found trashedFile
	err = tx.QueryRow(ctx, `
		SELECT source_binding_id::text, source_object_id::text FROM carlina.source_assets WHERE asset_id = $1::uuid`, assetID).Scan(&found.source, &found.id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("find the file of a photo: %w", err)
	}
	var may bool
	if err := tx.QueryRow(ctx, `
		SELECT state = 'active' AND may_change AND kind = 'local_readonly' FROM carlina.source_bindings WHERE source_binding_id = $1::uuid FOR SHARE`, found.source).Scan(&may); err != nil {
		return nil, true, fmt.Errorf("lock the folder of a photo: %w", err)
	}
	var trashed bool
	if err := tx.QueryRow(ctx, `
		SELECT mutation_state = 'trashed' AND state = 'active' AND trash_path IS NOT NULL, COALESCE(trash_path, ''), COALESCE((
			SELECT revision.sha256 FROM carlina.assets AS photo JOIN carlina.asset_revisions AS revision ON revision.revision_id = photo.current_revision_id
			WHERE photo.asset_id = $2::uuid), '')
		FROM carlina.source_objects WHERE source_object_id = $1::uuid FOR UPDATE`, found.id, assetID).Scan(&trashed, &found.path, &found.sha256); err != nil {
		return nil, true, fmt.Errorf("lock the file of a photo: %w", err)
	}
	if !may || !trashed {
		return nil, true, nil
	}
	return &found, true, nil
}

// ownerMayPurgeSQL is what lets the owner of a library delete a photo for good. $1 is
// the photo, $2 the person and $3 their session.
const ownerMayPurgeSQL = `
	FROM carlina.assets AS photo
	JOIN carlina.asset_revisions AS revision ON revision.revision_id = photo.current_revision_id
	JOIN carlina.retention_library_policy_states AS rule ON rule.library_id = photo.library_id
	JOIN carlina.asset_retention_hold_states AS hold ON hold.asset_id = photo.asset_id
	JOIN carlina.sessions AS session ON session.session_id = $3::uuid AND session.user_id = $2::uuid
	JOIN carlina.users AS person ON person.user_id = session.user_id
	JOIN carlina.library_memberships AS member ON member.library_id = photo.library_id AND member.user_id = person.user_id
	WHERE photo.asset_id = $1::uuid AND revision.state = 'ready' AND rule.eligibility_enabled AND NOT hold.held
	  AND photo.trashed_at <= clock_timestamp() - interval '30 days'
	  AND session.revoked_at IS NULL AND session.auth_revision = person.auth_revision
	  AND session.idle_expires_at > clock_timestamp() AND session.absolute_expires_at > clock_timestamp()
	  AND person.state = 'active' AND member.state = 'active' AND member.role = 'owner'`

const ownerMayPurgeLocks = ` FOR UPDATE OF photo FOR SHARE OF revision, rule, hold, session, person, member`

// lockEligibleFile is lockEligible for a photo whose file is locked.
func lockEligibleFile(ctx context.Context, tx pgx.Tx, actor Actor, photo assetRow) (assetRow, error) {
	err := tx.QueryRow(ctx, `
		SELECT rule.generation, hold.generation`+ownerMayPurgeSQL+` AND photo.state = 'trashed' AND session.csrf_hash = $4`+ownerMayPurgeLocks,
		photo.asset, actor.UserID, actor.SessionID, actor.CSRFHash).Scan(&photo.policyGeneration, &photo.holdGeneration)
	if errors.Is(err, pgx.ErrNoRows) {
		return photo, ErrNotEligible
	}
	return photo, err
}

// purgeFile deletes the file of a photo. It reads the file first, because that can take
// minutes. Then everything that allows the deletion stays locked until the file is gone
// and that is written down: this is the one step that nobody can take back. If the worker
// dies in between, the next one finds no file, which is right then.
func (p *Processor) purgeFile(ctx context.Context, job jobs.Job, purgeID string) error {
	var known *trashedFile
	if err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) (err error) {
		_, known, err = lockPurgeOfFile(ctx, tx, purgeID)
		return err
	}); err != nil {
		return err
	}
	var found FileInTrash
	if known != nil {
		if p.Folders == nil {
			return ErrUnavailable
		}
		var err error
		if found, err = p.Folders.OpenInTrash(ctx, known.source, known.path); err != nil {
			return err
		}
		if found != nil {
			defer found.Close()
		}
	}
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, pgx.BeginTxFunc(ctx, p.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
			if _, err := p.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil); err != nil {
				return err
			}
			intent, file, err := lockPurgeOfFile(ctx, tx, purgeID)
			if err != nil {
				return err
			}
			if intent.state == StateRolledBack {
				return ErrUnavailable
			}
			if intent.state == StatePending {
				switch {
				case file == nil:
					err = p.rollback(ctx, tx, intent, FailureAuthorityLost)
				case known == nil || *known != *file:
					err = ErrStale
				case found != nil && found.SHA256() != file.sha256:
					err = p.keepFile(ctx, tx, intent, *file)
				default:
					err = p.deleteFile(ctx, tx, intent, *file, found)
				}
				if err != nil {
					return err
				}
			}
			_, err = p.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{})
			return err
		})
	})
	return err
}

// keepFile ends the purge of a photo in whose place something else is. It can be the
// photo itself after somebody has edited it in the trash, and then it is not gone for
// good. So the photo stays in the trash until a person has looked at the file. Nobody
// is offered to restore it.
func (p *Processor) keepFile(ctx context.Context, tx pgx.Tx, intent purgeIntent, file trashedFile) error {
	if err := p.rollback(ctx, tx, intent, FailureFileChanged); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects SET trash_emptied_at = COALESCE(trash_emptied_at, clock_timestamp())
		WHERE source_object_id = $1::uuid`, file.id); err != nil {
		return fmt.Errorf("record that another file is in the trash: %w", err)
	}
	return nil
}

// deleteFile deletes the file, if it is still there, and ends the purge.
func (p *Processor) deleteFile(ctx context.Context, tx pgx.Tx, intent purgeIntent, file trashedFile, found FileInTrash) error {
	if found != nil {
		if err := found.Delete(); err != nil {
			return err
		}
	}
	if err := p.complete(ctx, tx, intent); err != nil {
		return err
	}
	if err := announce.Write(ctx, tx, file.source, announce.Change{From: file.path}); err != nil {
		return err
	}
	// Somebody can have taken the file out of the trash by hand. If a scan finds it
	// somewhere, it is a new photo.
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects
		SET mutation_generation = mutation_generation + 1, external_id = 'gone:' || source_object_id, state = 'missing',
			missing_at = clock_timestamp(), trash_path = NULL, trash_emptied_at = NULL, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid`, file.id); err != nil {
		return fmt.Errorf("record that a file is gone for good: %w", err)
	}
	return nil
}

// lockPurgeOfFile returns no file if the person may not delete it any more.
func lockPurgeOfFile(ctx context.Context, tx pgx.Tx, purgeID string) (intent purgeIntent, file *trashedFile, err error) {
	var photo string
	if err := tx.QueryRow(ctx, `SELECT asset_id::text FROM carlina.managed_purge_intents WHERE purge_id = $1::uuid`, purgeID).Scan(&photo); err != nil {
		return intent, nil, fmt.Errorf("read which photo is to be deleted: %w", err)
	}
	if file, _, err = lockTrashedFile(ctx, tx, photo); err != nil {
		return intent, nil, err
	}
	if intent, err = lockIntent(ctx, tx, purgeID); err != nil || file == nil {
		return intent, nil, err
	}
	var allowed bool
	err = tx.QueryRow(ctx, `
		SELECT TRUE`+ownerMayPurgeSQL+`
		  AND photo.state = 'purge_pending' AND photo.lifecycle_purge_id = $4::uuid AND photo.lifecycle_generation = $5
		  AND photo.current_revision_id = $6::uuid AND rule.generation = $7 AND hold.generation = $8`+ownerMayPurgeLocks,
		photo, intent.user, intent.session, purgeID, intent.generation, intent.revision, intent.policy, intent.hold).Scan(&allowed)
	if errors.Is(err, pgx.ErrNoRows) {
		return intent, nil, nil
	}
	return intent, file, err
}

// endFailedPurge puts the photo back into the trash if nobody will try again.
func (p *Processor) endFailedPurge(ctx context.Context, tx pgx.Tx, purgeID string, job jobs.Job, code FailureCode) error {
	if job.State != jobs.StateDead && job.State != jobs.StateCancelled {
		return nil
	}
	intent, _, err := lockPurgeOfFile(ctx, tx, purgeID)
	if err != nil || intent.state != StatePending {
		return err
	}
	return p.rollback(ctx, tx, intent, code)
}

// failPurgeOfFile ends an attempt at a file that could not be deleted, for example
// because its drive is not there.
func (p *Processor) failPurgeOfFile(ctx context.Context, job jobs.Job, purgeID string, failure jobs.Failure) (jobs.Job, error) {
	return database.Retry(ctx, func() (failed jobs.Job, err error) {
		err = pgx.BeginTxFunc(ctx, p.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
			if failed, err = p.jobs.FailTx(ctx, tx, job.CurrentLease(), failure); err != nil {
				return err
			}
			return p.endFailedPurge(ctx, tx, purgeID, failed, FailureStoreUnavailable)
		})
		return failed, err
	})
}

// reapPurgeOfFile takes a file from a worker that has died, and reports whether there
// was one. The next worker finds out whether the file is still there.
func (p *Processor) reapPurgeOfFile(ctx context.Context, job jobs.Job, purgeID string) (bool, error) {
	err := pgx.BeginTxFunc(ctx, p.pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		recovered, err := p.jobs.RecoverExpiredDomainJobTx(ctx, tx, job.ID, "source", JobKind, job.IdempotencyKey,
			jobs.Failure{Code: "source.purge_lease_expired", Message: "managed purge lease expired", Retryable: true})
		if err != nil {
			return err
		}
		return p.endFailedPurge(ctx, tx, purgeID, recovered, FailureLeaseRecovered)
	})
	if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// isOfFile says whether the photo of a purge has a file in a folder.
func (p *Processor) isOfFile(ctx context.Context, purgeID string) (isOfFile bool, err error) {
	err = p.pool.QueryRow(ctx, `
		SELECT carlina.photo_has_file(asset_id) FROM carlina.managed_purge_intents WHERE purge_id = $1::uuid`, purgeID).Scan(&isOfFile)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	return isOfFile, err
}
