package previews

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Files are the pictures of one table in the stores for previews. Whatever is no
// longer in the table is on the list carlina.preview_files_to_delete, and CleanUp
// deletes it when it is due.
type Files struct {
	Table  string
	ID     string // the column with the ID, which names the file
	Folder string
	// Ending is that of the name of the file of a row, in SQL.
	Ending string
}

var files = Files{
	Table: "carlina.previews", ID: "preview_id", Folder: "previews", Ending: `CASE format WHEN 'jxl' THEN '.jxl' ELSE '.jpg' END`,
}

// Faces are the cut-outs of faces.
var Faces = Files{Table: "carlina.faces", ID: "face_id", Folder: "faces", Ending: `'.jpg'`}

// fileKey is storage.PreviewObjectKey for a row of carlina.previews.
var fileKey = files.Key()

// Key is the name of the file of a row, in SQL.
func (files Files) Key() string { return files.key(files.Ending) }

func (files Files) key(ending string) string {
	return `'` + files.Folder + `/' || left(` + files.ID + `::text, 2) || '/' || ` + files.ID + `::text || ` + ending
}

// Reserve returns the IDs for new files, one for each ending such as .jpg. They are on the
// list of files to delete until Keep takes them off, so nothing stays behind when the
// worker stops in between.
func (files Files) Reserve(ctx context.Context, pool *pgxpool.Pool, storeID string, endings []string) ([]string, error) {
	rows, err := pool.Query(ctx, `
		WITH new AS MATERIALIZED (
			SELECT gen_random_uuid() AS `+files.ID+`, ending, position FROM unnest($2::text[]) WITH ORDINALITY AS wanted (ending, position)
		), listed AS (
			INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
			SELECT $1::uuid, `+files.key("ending")+`, statement_timestamp() + interval '1 day' FROM new
		)
		SELECT `+files.ID+`::text FROM new ORDER BY position`, storeID, endings)
	if err != nil {
		return nil, fmt.Errorf("reserve files in %s: %w", files.Folder, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reserve files in %s: %w", files.Folder, err)
	}
	return ids, nil
}

// Keep takes files off the list that are about to get a row. There is an ending for each.
func (files Files) Keep(ctx context.Context, transaction pgx.Tx, storeID string, ids, endings []string) error {
	kept, err := transaction.Exec(ctx, `
		DELETE FROM carlina.preview_files_to_delete
		WHERE store_id = $1::uuid AND object_key IN (SELECT `+files.key("ending")+` FROM unnest($2::uuid[], $3::text[]) AS new (`+files.ID+`, ending))`,
		storeID, ids, endings)
	if err != nil {
		return fmt.Errorf("keep new files in %s: %w", files.Folder, err)
	}
	if kept.RowsAffected() != int64(len(ids)) {
		return errors.New("a new file in " + files.Folder + " was already deleted")
	}
	return nil
}

// Remove deletes rows of the table. Their files stay for another week, so that a
// restored backup of the database still finds them.
func (files Files) Remove(ctx context.Context, transaction pgx.Tx, condition string, arguments ...any) error {
	_, err := transaction.Exec(ctx, `
		WITH removed AS (
			DELETE FROM `+files.Table+` WHERE `+condition+` RETURNING store_id, `+files.Key()+` AS object_key
		)
		INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
		SELECT store_id, object_key, statement_timestamp() + interval '7 days' FROM removed WHERE store_id IS NOT NULL`, arguments...)
	return err
}
