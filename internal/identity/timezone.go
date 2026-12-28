package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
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
		if _, zone.Name, err = repository.ownTimeZone(ctx, transaction, session, libraryID, false); err != nil {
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

// ErrDatesLater means that a time zone is saved, but not all dates have followed yet. The
// daily comparison of the list of photos finishes that.
var ErrDatesLater = errors.New("the time zone is saved, and the dates of photos follow later")

// SetTimeZone changes the dates that come from the files themselves. All other
// dates are what a clock showed, and stay.
func (repository *Repository) SetTimeZone(ctx context.Context, session Session, libraryID, name, requestID string) error {
	if err := pgx.BeginFunc(ctx, repository.pool, func(transaction pgx.Tx) error {
		library, before, err := repository.ownTimeZone(ctx, transaction, session, libraryID, true)
		if err != nil {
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
		if err := changelog.LogSetting(ctx, transaction, session.User.ID, session.ID, changelog.SettingChange{
			Of: changelog.TimeZone, ID: libraryID, Name: library, Before: before, After: name,
		}); err != nil {
			return err
		}
		return insertAudit(ctx, transaction, session.User.ID, session.ID, "library.time_zone_changed", "library", libraryID,
			"success", requestID, map[string]any{"time_zone": name})
	}); err != nil {
		return err
	}
	// The change is saved, so this goes on when the browser goes away.
	if err := photos.RefreshFileDates(context.WithoutCancel(ctx), repository.pool, libraryID); err != nil {
		return fmt.Errorf("%w: %w", ErrDatesLater, err)
	}
	return nil
}

// ownTimeZone returns the zone and the name of a library that belongs to the person. If the
// zone is to change, the library is locked before the membership, as when somebody changes
// its members.
func (repository *Repository) ownTimeZone(ctx context.Context, transaction pgx.Tx, session Session, libraryID string, toChange bool) (library, zone string, err error) {
	if !uuidPattern.MatchString(libraryID) {
		return "", "", ErrForbidden
	}
	if _, err := loadUserForSession(ctx, transaction, session.ID, session.User.ID, repository.now().UTC()); err != nil {
		return "", "", err
	}
	if toChange {
		if _, err := transaction.Exec(ctx, `SELECT FROM carlina.libraries WHERE library_id = $1::uuid FOR UPDATE`, libraryID); err != nil {
			return "", "", fmt.Errorf("lock a library to change its time zone: %w", err)
		}
	}
	err = transaction.QueryRow(ctx, `
		SELECT library.name, library.time_zone FROM carlina.libraries AS library
		JOIN carlina.library_memberships AS membership ON membership.library_id = library.library_id
		WHERE library.library_id = $1::uuid AND membership.user_id = $2::uuid
		  AND membership.state = 'active' AND membership.role = 'owner'
		FOR SHARE OF membership`, libraryID, session.User.ID).Scan(&library, &zone)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrForbidden
	}
	if err != nil {
		return "", "", fmt.Errorf("read the time zone of a library: %w", err)
	}
	return library, zone, nil
}
