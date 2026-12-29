package sourcemutation

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// A folder on this server goes to the trash or back with everything in it at once. So
// its photos change their state together, and no job moves their files one by one.

// Together are the files of the photos in such a folder.
type Together struct {
	Operation Operation
	// Files are their IDs, and Places where each of them is to go.
	Files, Places []string
	// Identities are what a scan knows each file by when it is there.
	Identities []string
}

// Begin writes down that the photos are on their way. It returns ErrUnsupported if one
// of them cannot go now. The caller has checked that the person may do this, and holds
// the source.
func (together Together) Begin(ctx context.Context, tx pgx.Tx, actor Actor) error {
	from, pending := Active, TrashPending
	if together.Operation == Restore {
		from, pending = Trashed, RestorePending
	}
	rows, _ := tx.Query(ctx, `
		INSERT INTO carlina.source_mutation_intents (asset_id, library_id, observed_revision_id, execution_generation, operation, target_kind,
			created_by_user_id, created_by_session_id, request_id)
		SELECT photo.asset_id, photo.library_id, photo.current_revision_id, photo.lifecycle_generation + 1, $2, 'local_folder', $3::uuid, $4::uuid, $5
		FROM carlina.source_objects AS file
		JOIN carlina.source_assets AS shown USING (source_object_id)
		JOIN carlina.assets AS photo ON photo.asset_id = shown.asset_id
		WHERE file.source_object_id = ANY($1::uuid[]) AND photo.state = $6 AND file.mutation_state = $6
		  AND file.state = 'active' AND file.etag IS NOT NULL AND file.trash_emptied_at IS NULL
		  AND (file.handled_version <> file.version) IS NOT TRUE
		RETURNING mutation_id::text`, together.Files, together.Operation, actor.UserID, actor.SessionID, actor.RequestID, from)
	moves, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("write down the moves of a folder: %w", err)
	}
	if len(moves) != len(together.Files) {
		return ErrUnsupported
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects AS file
		SET mutation_generation = file.mutation_generation + 1, mutation_state = $4, mutation_id = move.mutation_id, moving_to = going.place,
			updated_at = clock_timestamp()
		FROM unnest($1::uuid[], $2::text[]) AS going (file_id, place)
		JOIN carlina.source_assets AS shown ON shown.source_object_id = going.file_id
		JOIN carlina.source_mutation_intents AS move ON move.asset_id = shown.asset_id AND move.mutation_id = ANY($3::uuid[])
		WHERE file.source_object_id = going.file_id`, together.Files, together.Places, moves, pending); err != nil {
		return fmt.Errorf("set the state of the files in a folder: %w", err)
	}
	return setStates(ctx, tx, moves, "requested", pending, "")
}

// End records that the folder has arrived, or that it stays where it was because of a
// failure.
func (together Together) End(ctx context.Context, tx pgx.Tx, failure string) error {
	arrived := failure == ""
	transition, state := "completed", Trashed
	if !arrived {
		transition = "rolled_back"
	}
	if arrived == (together.Operation == Restore) {
		state = Active
	}
	rows, _ := tx.Query(ctx, `
		UPDATE carlina.source_objects AS file
		SET mutation_generation = file.mutation_generation + 1, mutation_state = $3, moving_to = NULL, absent_since = NULL, updated_at = clock_timestamp(),
			trash_path = CASE WHEN $3 = 'active' THEN NULL WHEN $4 THEN file.moving_to ELSE file.trash_path END,
			path = CASE WHEN $4 AND $3 = 'active' THEN file.moving_to ELSE file.path END,
			folder_id = CASE WHEN $4 AND $3 = 'active' THEN (
				SELECT folder.folder_id FROM carlina.source_folders AS folder
				WHERE folder.source_binding_id = file.source_binding_id AND folder.path = regexp_replace(file.moving_to, '/[^/]*$', '')) ELSE file.folder_id END,
			external_id = CASE WHEN $4 THEN now.identity ELSE file.external_id END
		FROM unnest($1::uuid[], $2::text[]) AS now (file_id, identity)
		WHERE file.source_object_id = now.file_id AND file.moving_to IS NOT NULL
		RETURNING file.mutation_id::text`, together.Files, together.Identities, state, arrived)
	moves, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("record where the files of a folder are: %w", err)
	}
	if len(moves) != len(together.Files) {
		return ErrGeneration
	}
	if err := KeepVersions(ctx, tx, together.Files); err != nil {
		return err
	}
	return setStates(ctx, tx, moves, transition, state, failure)
}

// KeepVersions is for files whose content the gallery shows and that have only changed
// their place. The version of a file on this server names its identity too.
func KeepVersions(ctx context.Context, tx pgx.Tx, fileIDs []string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects SET handled_version = version
		WHERE source_object_id = ANY($1::uuid[]) AND handled_version <> version`, fileIDs); err != nil {
		return fmt.Errorf("keep the versions of moved files: %w", err)
	}
	return nil
}
