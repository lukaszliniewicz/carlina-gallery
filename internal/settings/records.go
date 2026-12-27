package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

// Records keeps what an administrator edits in the web interface: one record
// per topic, in effect as soon as it is saved.
type Records struct {
	pool *pgxpool.Pool
}

// Actor is the signed-in administrator who changes a setting.
type Actor struct {
	UserID    string
	SessionID string
	RequestID string
}

func NewRecords(pool *pgxpool.Pool) *Records {
	return &Records{pool: pool}
}

// Read fills target with the saved record. It leaves target as it is, so with
// its defaults, when nothing has been saved yet.
func (records *Records) Read(ctx context.Context, topic string, target any) error {
	var value []byte
	err := records.pool.QueryRow(ctx, `SELECT value FROM carlina.settings WHERE topic = $1`, topic).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s settings: %w", topic, err)
	}
	if err := json.Unmarshal(value, target); err != nil {
		return fmt.Errorf("decode %s settings: %w", topic, err)
	}
	return nil
}

// Write replaces the record of a topic. The audit entry names the topic and
// leaves out the value, which can hold a private address.
func (records *Records) Write(ctx context.Context, actor Actor, topic string, record any) error {
	value, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode %s settings: %w", topic, err)
	}
	_, err = database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, pgx.BeginFunc(ctx, records.pool, func(transaction pgx.Tx) error {
			if err := requireAdminLocked(ctx, transaction, actor.UserID); err != nil {
				return err
			}
			if err := requireCurrentAdministratorSessionLocked(ctx, transaction, actor.UserID, actor.SessionID); err != nil {
				return err
			}
			if _, err := transaction.Exec(ctx, `
				INSERT INTO carlina.settings (topic, value, updated_by)
				VALUES ($1, $2, $3::uuid)
				ON CONFLICT (topic) DO UPDATE
				SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = statement_timestamp()`,
				topic, value, actor.UserID); err != nil {
				return fmt.Errorf("save %s settings: %w", topic, err)
			}
			return insertAuditWithSession(ctx, transaction, actor.UserID, actor.SessionID,
				"settings.changed", "settings", topic, actor.RequestID, map[string]any{})
		})
	})
	return err
}
