// Package settings keeps what an administrator edits in the web interface.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

// ErrForbidden means that the person is not, or is no longer, a signed-in administrator.
var ErrForbidden = errors.New("settings operation is not permitted")

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// Records holds one record per topic, in effect as soon as it is saved.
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
	return readRecord(ctx, records.pool, topic, "", target)
}

// ReadForShare is Read as part of a transaction. The record cannot change
// before the transaction ends. It has to come before the locks on anything
// that a change of the record may touch.
func ReadForShare(ctx context.Context, transaction pgx.Tx, topic string, target any) error {
	return readRecord(ctx, transaction, topic, " FOR SHARE", target)
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readRecord(ctx context.Context, database rowQuerier, topic, lock string, target any) error {
	var value []byte
	err := database.QueryRow(ctx, `SELECT value FROM carlina.settings WHERE topic = $1`+lock, topic).Scan(&value)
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

// Version grows with every save of a topic. It is 0 before the first one.
func (records *Records) Version(ctx context.Context, topic string) (int64, error) {
	var version int64
	err := records.pool.QueryRow(ctx, `
		SELECT COALESCE(max(version), 0) FROM carlina.settings WHERE topic = $1`, topic).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("read the version of the %s settings: %w", topic, err)
	}
	return version, nil
}

// Write replaces the record of a topic.
func (records *Records) Write(ctx context.Context, actor Actor, topic string, record any) error {
	return records.Change(ctx, actor, topic, func(context.Context, pgx.Tx, []byte) (any, error) {
		return record, nil
	})
}

// Change replaces the record of a topic by what the callback makes of the
// current one, an empty object before the first save. Other saves of the topic
// wait meanwhile. The callback can use the transaction for tables that have to
// agree with the record, and runs again when the transaction has to be repeated.
// The audit entry names the topic and leaves out the value, which can hold a
// private address.
func (records *Records) Change(ctx context.Context, actor Actor, topic string,
	change func(ctx context.Context, transaction pgx.Tx, current []byte) (any, error),
) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, pgx.BeginFunc(ctx, records.pool, func(transaction pgx.Tx) error {
			if err := RequireAdministrator(ctx, transaction, actor); err != nil {
				return err
			}
			if _, err := transaction.Exec(ctx, `
				INSERT INTO carlina.settings (topic, value) VALUES ($1, '{}') ON CONFLICT (topic) DO NOTHING`,
				topic); err != nil {
				return fmt.Errorf("prepare %s settings: %w", topic, err)
			}
			var current []byte
			if err := transaction.QueryRow(ctx, `
				SELECT value FROM carlina.settings WHERE topic = $1 FOR UPDATE`, topic).Scan(&current); err != nil {
				return fmt.Errorf("lock %s settings: %w", topic, err)
			}
			record, err := change(ctx, transaction, current)
			if err != nil {
				return err
			}
			value, err := json.Marshal(record)
			if err != nil {
				return fmt.Errorf("encode %s settings: %w", topic, err)
			}
			if err := logChange(ctx, transaction, actor, topic, current, value); err != nil {
				return err
			}
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.settings
				SET value = $2, version = version + 1, updated_by = $3::uuid, updated_at = statement_timestamp()
				WHERE topic = $1`, topic, value, actor.UserID); err != nil {
				return fmt.Errorf("save %s settings: %w", topic, err)
			}
			if _, err := transaction.Exec(ctx, `
				INSERT INTO carlina.audit_events (
					actor_user_id, actor_session_id, event_type, subject_type, subject_id, outcome, request_id, details
				) VALUES ($1::uuid, $2::uuid, 'settings.changed', 'settings', $3, 'success', NULLIF($4, ''), '{}')`,
				actor.UserID, actor.SessionID, topic, auditRequestID(actor.RequestID)); err != nil {
				return fmt.Errorf("record settings audit event: %w", err)
			}
			return nil
		})
	})
	return err
}

// Follow replaces the record of a topic by what follows from the choice of an
// administrator, who may have left since. It is no change of theirs, so it is not in the
// log. Without a record, or if the callback returns nil, nothing changes. The rest is as
// with Change.
func (records *Records) Follow(ctx context.Context, topic string,
	follow func(ctx context.Context, transaction pgx.Tx, current []byte) (any, error),
) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, pgx.BeginFunc(ctx, records.pool, func(transaction pgx.Tx) error {
			var current []byte
			err := transaction.QueryRow(ctx, `SELECT value FROM carlina.settings WHERE topic = $1 FOR UPDATE`, topic).Scan(&current)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("lock %s settings: %w", topic, err)
			}
			record, err := follow(ctx, transaction, current)
			if err != nil || record == nil {
				return err
			}
			value, err := json.Marshal(record)
			if err != nil {
				return fmt.Errorf("encode %s settings: %w", topic, err)
			}
			if _, err := transaction.Exec(ctx, `
				UPDATE carlina.settings SET value = $2, version = version + 1, updated_at = statement_timestamp()
				WHERE topic = $1`, topic, value); err != nil {
				return fmt.Errorf("save %s settings: %w", topic, err)
			}
			return nil
		})
	})
	return err
}

// byItself are the fields that the gallery changes by itself. They are not in the log,
// because they would keep a change from being taken back.
var byItself = map[string][]string{changelog.Faces: {"models", "leftover"}}

// chosen returns a record without these fields.
func chosen(topic string, record []byte) (json.RawMessage, error) {
	if len(byItself[topic]) == 0 {
		return record, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(record, &fields); err != nil {
		return nil, fmt.Errorf("decode %s settings: %w", topic, err)
	}
	for _, name := range byItself[topic] {
		delete(fields, name)
	}
	return json.Marshal(fields)
}

// logChange keeps the record before and after, which takes the change back. That of the AI
// services stays out of it.
func logChange(ctx context.Context, transaction pgx.Tx, actor Actor, topic string, before, after []byte) error {
	if !slices.Contains([]string{changelog.Importing, changelog.Previews, changelog.Faces, changelog.Map, changelog.Nextcloud}, topic) {
		return nil
	}
	was, err := chosen(topic, before)
	if err != nil {
		return err
	}
	is, err := chosen(topic, after)
	if err != nil || changelog.Same(was, is) {
		return err
	}
	return changelog.LogSetting(ctx, transaction, actor.UserID, actor.SessionID, changelog.SettingChange{Of: topic, Name: topic, Before: was, After: is})
}

// PutBack replaces the record of a topic by an earlier one, if it is still as it was
// after the change that is taken back.
func (records *Records) PutBack(ctx context.Context, actor Actor, topic string, before, after json.RawMessage) error {
	return records.Change(ctx, actor, topic, func(_ context.Context, _ pgx.Tx, current []byte) (any, error) {
		if !changelog.Same(current, after) {
			return nil, changelog.ErrChangedSince
		}
		return before, nil
	})
}

// RequireAdministrator holds the account and the session until the end of the
// transaction, so that nobody loses the role or signs out in the middle of it.
// These locks come before the one on the record. Whoever locks a record and then
// a user must therefore use FOR SHARE as well.
func RequireAdministrator(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	if !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(actor.SessionID) {
		return ErrForbidden
	}
	var authRevision int64
	err := transaction.QueryRow(ctx, `
		SELECT auth_revision FROM carlina.users
		WHERE user_id = $1::uuid AND state = 'active' AND system_role = 'admin'
		FOR SHARE`, actor.UserID).Scan(&authRevision)
	if err == nil {
		err = transaction.QueryRow(ctx, `
			SELECT auth_revision FROM carlina.sessions
			WHERE session_id = $1::uuid AND user_id = $2::uuid AND auth_revision = $3 AND revoked_at IS NULL
				AND idle_expires_at > clock_timestamp() AND absolute_expires_at > clock_timestamp()
			FOR SHARE`, actor.SessionID, actor.UserID, authRevision).Scan(&authRevision)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("authorize settings administrator: %w", err)
	}
	return nil
}

func auditRequestID(value string) string {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) || strings.ContainsAny(value, "\r\n\t") {
		return ""
	}
	if runes := []rune(value); len(runes) > 128 {
		value = string(runes[:128])
	}
	return value
}
