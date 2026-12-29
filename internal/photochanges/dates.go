package photochanges

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

// taken is a date, a shift, or neither of them for the date from the file.
type taken struct {
	// at is what a clock showed, written as UTC.
	at      *time.Time
	dayOnly bool
	// offset is the distance from UTC in minutes, if it is known.
	offset *int16
	shift  time.Duration
}

const (
	dayForm    = "2006-01-02"
	minuteForm = "2006-01-02T15:04"
	secondForm = "2006-01-02T15:04:05"
	// exactForm also has what a clock says after the seconds.
	exactForm = "2006-01-02T15:04:05.999999"
	day       = 24 * time.Hour
)

func validDate(at time.Time) bool { return at.Year() >= 1800 && at.Year() <= 9999 }

func (dating *taken) rules() rules {
	return rules{photos: 1000, who: correctors, epoch: "carlina.capture_date_correction_library_states"}
}

// date is the present date of a photo.
type date struct {
	at     time.Time
	offset *int16
	// from is as in carlina.listed_photos.
	from string
}

func (date date) corrected() bool { return date.from == "correction" || date.from == "corrected day" }
func (date date) dayOnly() bool   { return date.from == "corrected day" || date.from == "day in name" }

// undo is the change that brings a date back.
func (date date) undo() any {
	if !date.corrected() {
		return nil
	}
	undo := map[string]any{"at": date.at.Format(exactForm)}
	if date.dayOnly() {
		undo["at"] = date.at.Format(dayForm)
	}
	if date.offset != nil {
		undo["offset"] = *date.offset
	}
	return undo
}

// next says what becomes of a date, and what takes that back. It returns false if
// the date stays.
func (dating *taken) next(now date) (at *time.Time, offset *int16, dayOnly bool, undo any, changed bool) {
	switch {
	case dating.shift != 0:
		shifted := now.at.Add(dating.shift)
		// A photo without a date has nothing to shift, and a day has no minutes.
		if now.from == "import" || now.dayOnly() && dating.shift%day != 0 || !validDate(shifted) {
			return nil, nil, false, nil, false
		}
		if undo = now.undo(); undo != nil {
			undo = map[string]any{"shift_minutes": -int(dating.shift / time.Minute)}
		}
		return &shifted, now.offset, now.dayOnly(), undo, true
	case dating.at == nil:
		return nil, nil, false, now.undo(), now.corrected()
	}
	same := now.corrected() && now.at.Equal(*dating.at) && equal(now.offset, dating.offset) && now.dayOnly() == dating.dayOnly
	return dating.at, dating.offset, dating.dayOnly, now.undo(), !same
}

func (dating *taken) apply(ctx context.Context, batch *batch) error {
	rows, _ := batch.Query(ctx, `
		SELECT asset_id::text, taken_at, taken_offset, taken_from FROM carlina.listed_photos WHERE asset_id = ANY($1::uuid[])`, batch.ids())
	now := map[string]date{}
	var id string
	var present date
	if _, err := pgx.ForEachRow(rows, []any{&id, &present.at, &present.offset, &present.from}, func() error {
		now[id] = present
		return nil
	}); err != nil {
		return err
	}
	var ids []string
	var dates []*time.Time
	var offsets []*int16
	var days []bool
	for _, photo := range batch.photos {
		at, offset, dayOnly, undo, changed := dating.next(now[photo.ID])
		if !changed {
			batch.unchanged++
			continue
		}
		ids, dates, offsets, days = append(ids, photo.ID), append(dates, at), append(offsets, offset), append(days, dayOnly)
		batch.done(photo.ID, map[string]any{"taken": undo})
	}
	if len(ids) == 0 {
		return nil
	}
	arguments := batch.named(pgx.NamedArgs{"photos": ids, "dates": dates, "offsets": offsets, "days": days})
	for _, statement := range []string{`
		INSERT INTO carlina.capture_date_correction_states (asset_id, library_id)
		SELECT asset_id, library_id FROM carlina.assets WHERE asset_id = ANY(@photos::uuid[])
		ON CONFLICT DO NOTHING`, `
		INSERT INTO carlina.capture_date_correction_revisions (asset_id, library_id, observed_revision_id, generation, operation,
			captured_local, offset_minutes, resolved_at, day_only, supersedes_revision_id, ` + entryColumns + `)
		SELECT asset.asset_id, asset.library_id, asset.current_revision_id, state.generation + 1, CASE WHEN wanted.at IS NULL THEN 'clear' ELSE 'set' END,
			wanted.at, wanted.minutes, (wanted.at - make_interval(mins => wanted.minutes)) AT TIME ZONE 'UTC', wanted.is_day,
			state.head_correction_revision_id, ` + entryValues + `
		FROM unnest(@photos::uuid[], @dates::timestamp[], @offsets::smallint[], @days::boolean[]) AS wanted (asset_id, at, minutes, is_day)
		JOIN carlina.assets AS asset ON asset.asset_id = wanted.asset_id
		JOIN carlina.capture_date_correction_states AS state ON state.asset_id = wanted.asset_id`, `
		UPDATE carlina.capture_date_correction_states AS state
		SET generation = entry.generation, head_correction_revision_id = entry.correction_revision_id,
			active_correction_revision_id = CASE WHEN entry.operation = 'set' THEN entry.correction_revision_id END, updated_at = clock_timestamp()
		FROM carlina.capture_date_correction_revisions AS entry
		WHERE state.asset_id = ANY(@photos::uuid[]) AND entry.asset_id = state.asset_id AND entry.generation = state.generation + 1`, `
		UPDATE carlina.capture_date_correction_library_states SET generation = generation + 1, updated_at = clock_timestamp()
		WHERE library_id IN (SELECT library_id FROM carlina.assets WHERE asset_id = ANY(@photos::uuid[]))`,
	} {
		if _, err := batch.Exec(ctx, statement, arguments); err != nil {
			return err
		}
	}
	return photos.Refresh(ctx, batch.Tx, ids)
}
