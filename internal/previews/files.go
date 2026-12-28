package previews

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Files are the JPEGs of one table in the stores for previews. Whatever is no
// longer in the table is on the list carlina.preview_files_to_delete, and CleanUp
// deletes it when it is due.
type Files struct {
	Table  string
	ID     string // the column with the ID, which names the file
	Folder string
}

var files = Files{Table: "carlina.previews", ID: "preview_id", Folder: "previews"}

// fileKey is storage.PreviewObjectKey for a row of carlina.previews.
var fileKey = files.Key()

// Key is the name of the file of a row, in SQL.
func (files Files) Key() string {
	return `'` + files.Folder + `/' || left(` + files.ID + `::text, 2) || '/' || ` + files.ID + `::text || '.jpg'`
}

// Reserve returns the IDs for new files. They are on the list of files to delete
// until Keep takes them off, so nothing stays behind when the worker stops in
// between.
func (files Files) Reserve(ctx context.Context, pool *pgxpool.Pool, storeID string, count int) ([]string, error) {
	rows, err := pool.Query(ctx, `
		WITH new AS MATERIALIZED (
			SELECT gen_random_uuid() AS `+files.ID+` FROM generate_series(1, $2::integer)
		), listed AS (
			INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
			SELECT $1::uuid, `+files.Key()+`, statement_timestamp() + interval '1 day' FROM new
		)
		SELECT `+files.ID+`::text FROM new`, storeID, count)
	if err != nil {
		return nil, fmt.Errorf("reserve files in %s: %w", files.Folder, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reserve files in %s: %w", files.Folder, err)
	}
	return ids, nil
}

// Keep takes files off the list that are about to get a row.
func (files Files) Keep(ctx context.Context, transaction pgx.Tx, storeID string, ids []string) error {
	kept, err := transaction.Exec(ctx, `
		DELETE FROM carlina.preview_files_to_delete
		WHERE store_id = $1::uuid AND object_key IN (SELECT `+files.Key()+` FROM unnest($2::uuid[]) AS new (`+files.ID+`))`,
		storeID, ids)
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
			DELETE FROM `+files.Table+` WHERE `+condition+` RETURNING store_id, `+files.ID+`
		)
		INSERT INTO carlina.preview_files_to_delete (store_id, object_key, delete_after)
		SELECT store_id, `+files.Key()+`, statement_timestamp() + interval '7 days' FROM removed`, arguments...)
	return err
}
