package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

// TimeZone says in which zone a library shows the dates of files, and which ones
// there are.
type TimeZone struct {
	Name    string   `json:"time_zone"`
	Choices []string `json:"choices"`
}

// TimeZoneService reads and changes the time zone of a library.
type TimeZoneService interface {
	TimeZone(ctx context.Context, session Session, libraryID string) (TimeZone, error)
	SetTimeZone(ctx context.Context, session Session, libraryID, name, requestID string) error
}

// The names for places. The database also knows abbreviations and old spellings.
const timeZoneNames = `
	SELECT name FROM pg_timezone_names
	WHERE name = 'UTC' OR name ~ '^(Africa|America|Antarctica|Arctic|Asia|Atlantic|Australia|Europe|Indian|Pacific)/'`

func (repository *Repository) TimeZone(ctx context.Context, session Session, libraryID string) (zone TimeZone, err error) {
	err = pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if zone.Name, err = repository.ownTimeZone(ctx, transaction, session, libraryID); err != nil {
			return err
		}
		rows, err := transaction.Query(ctx, timeZoneNames+` ORDER BY name`)
		if err != nil {
			return fmt.Errorf("list time zones: %w", err)
		}
		if zone.Choices, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return fmt.Errorf("list time zones: %w", err)
		}
		return nil
	})
	return zone, err
}

// SetTimeZone changes the dates that come from the files themselves. All other
// dates are what a clock showed, and stay.
func (repository *Repository) SetTimeZone(ctx context.Context, session Session, libraryID, name, requestID string) error {
	if err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		if _, err := repository.ownTimeZone(ctx, transaction, session, libraryID); err != nil {
			return err
		}
		command, err := transaction.Exec(ctx, `
			UPDATE carlina.libraries SET time_zone = $2 WHERE library_id = $1::uuid AND $2 IN (`+timeZoneNames+`)`, libraryID, name)
		if err != nil {
			return fmt.Errorf("change the time zone of a library: %w", err)
		}
		if command.RowsAffected() == 0 {
			return ErrInvalidInput
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "library.time_zone_changed", "library", libraryID,
			"success", requestID, map[string]any{"time_zone": name})
	}); err != nil {
		return err
	}
	// Many photos can change, so they are not all locked in one transaction. If
	// this is interrupted, the daily comparison finishes it.
	_, err := photos.Repair(ctx, repository.pool)
	return err
}

// ownTimeZone returns the zone if the library belongs to the person.
func (repository *Repository) ownTimeZone(ctx context.Context, transaction pgx.Tx, session Session, libraryID string) (name string, err error) {
	if !uuidPattern.MatchString(libraryID) {
		return "", ErrForbidden
	}
	if _, err := loadUserForSession(ctx, transaction, session.ID, session.User.ID, repository.now().UTC()); err != nil {
		return "", err
	}
	err = transaction.QueryRow(ctx, `
		SELECT library.time_zone FROM carlina.libraries AS library
		JOIN carlina.library_memberships AS membership ON membership.library_id = library.library_id
		WHERE library.library_id = $1::uuid AND membership.user_id = $2::uuid
		  AND membership.state = 'active' AND membership.role = 'owner'
		FOR SHARE OF membership`, libraryID, session.User.ID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrForbidden
	}
	if err != nil {
		return "", fmt.Errorf("read the time zone of a library: %w", err)
	}
	return name, nil
}
