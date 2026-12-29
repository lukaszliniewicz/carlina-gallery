package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// chosenSQL are those of @photos that the person may describe, in their order, with
// whether they have all @details already.
const chosenSQL = `chosen AS MATERIALIZED (
	SELECT asset.asset_id, asset.library_id, given.place, finished.asset_id IS NOT NULL AS finished
	FROM unnest(@photos::uuid[]) WITH ORDINALITY AS given (asset_id, place)
	JOIN carlina.assets AS asset ON asset.asset_id = given.asset_id AND asset.state = 'active'
	JOIN carlina.library_memberships AS membership ON membership.library_id = asset.library_id
		AND membership.user_id = @person::uuid AND membership.state = 'active' AND membership.role <> 'viewer'
	LEFT JOIN (
		SELECT asset_id, revision_id FROM carlina.known_details
		WHERE detail = ANY(@details::text[]) AND made_at >= @since::timestamptz
		GROUP BY asset_id, revision_id HAVING count(DISTINCT detail) = cardinality(@details::text[])
	) AS finished ON finished.asset_id = asset.asset_id AND finished.revision_id = asset.current_revision_id
)`

// selected returns the photos of a selection without those in folders that AI is not
// to describe.
func (service *Service) selected(ctx context.Context, userID string, selection json.RawMessage) ([]string, error) {
	photos, err := service.lists.Selected(ctx, userID, asSelection(selection))
	if err != nil {
		return nil, err
	}
	err = pgx.BeginTxFunc(ctx, service.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		leftOut, err := source.LeftOut(ctx, transaction, source.ProcessingVisualAnalysis, photos)
		photos = slices.DeleteFunc(photos, func(id string) bool { return leftOut[id] })
		return err
	})
	return photos, err
}

func (order Order) arguments(person string, photos []string) pgx.NamedArgs {
	since := "-infinity"
	if order.Again {
		since = "now"
	}
	return pgx.NamedArgs{"photos": photos, "person": person, "details": order.Details, "since": since}
}

// Forecast is what an order would do.
type Forecast struct {
	// Photos counts those of the selection that the person may describe.
	Photos int `json:"photos"`
	// Finished are those that have all details already. They are not described again.
	Finished int               `json:"finished"`
	Samples  []photolist.Photo `json:"samples"`
}

// Forecast looks what an order would do, with six photos from all over the
// selection.
func (service *Service) Forecast(ctx context.Context, userID string, order Order) (Forecast, error) {
	if err := order.check(); err != nil {
		return Forecast{}, err
	}
	photos, err := service.selected(ctx, userID, order.Selection)
	if err != nil {
		return Forecast{}, err
	}
	var forecast Forecast
	err = pgx.BeginTxFunc(ctx, service.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		var samples []string
		if err := transaction.QueryRow(ctx, `
			WITH `+chosenSQL+`, numbered AS (
				SELECT asset_id, row_number() OVER (ORDER BY place) AS number, count(*) OVER () AS photos FROM chosen WHERE NOT finished
			)
			SELECT count(*), count(*) FILTER (WHERE finished), ARRAY(
				SELECT asset_id::text FROM numbered WHERE number * 6 / photos > (number - 1) * 6 / photos ORDER BY number)
			FROM chosen`, order.arguments(userID, photos)).Scan(&forecast.Photos, &forecast.Finished, &samples); err != nil {
			return fmt.Errorf("count photos for the queue: %w", err)
		}
		var err error
		forecast.Samples, err = photolist.Load(ctx, transaction, userID, samples)
		return err
	})
	return forecast, err
}

// Add puts an order into the queue, as the last one of the person, and returns the
// ID of the entry. expected is the number of photos in the forecast. If it is
// another one by now, the answer is photolist.OtherNumber, and nothing has happened.
func (service *Service) Add(ctx context.Context, actor Actor, order Order, expected int) (string, error) {
	if err := order.check(); err != nil {
		return "", err
	}
	photos, err := service.selected(ctx, actor.UserID, order.Selection)
	if err != nil {
		return "", err
	}
	arguments := order.arguments(actor.UserID, photos)
	for name, value := range map[string]any{
		"name": order.Name, "selection": order.Selection, "language": order.Language, "instructions": order.Instructions, "condition": order.Condition,
		"facts": order.Facts, "size": order.Size, "trial": order.Trial, "live": order.Live, "again": order.Again, "provider": nil, "model": nil,
	} {
		arguments[name] = value
	}
	if order.Writer != (Writer{}) {
		arguments["provider"], arguments["model"] = order.Writer.Provider, order.Writer.Model
	}
	var id string
	err = pgx.BeginFunc(ctx, service.pool, func(transaction pgx.Tx) error {
		if err := photochanges.SignedIn(ctx, transaction, actor); err != nil {
			return err
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.queue_entries (user_id, name, selection, details, provider, model, language, instructions, condition, facts, size, trial, live, again, turn)
			SELECT @person, @name, @selection, @details, @provider, @model, @language, @instructions, @condition, @facts, @size, @trial, @live, @again,
				COALESCE(max(turn), 0) + 1
			FROM carlina.queue_entries WHERE user_id = @person AND removed_at IS NULL
			RETURNING entry_id::text`, arguments).Scan(&id); err != nil {
			return fmt.Errorf("add an entry to the queue: %w", err)
		}
		if err := changelog.Note(ctx, transaction, actor.UserID, actor.SessionID, changelog.Description, "created", order.Name); err != nil {
			return err
		}
		arguments["entry"] = id
		var found, waiting int
		// The photos of a trial are spread over all the others, and come before them.
		if err := transaction.QueryRow(ctx, `
			WITH `+chosenSQL+`, numbered AS (
				SELECT asset_id, row_number() OVER (ORDER BY library_id, place) AS number, count(*) OVER () AS photos FROM chosen WHERE NOT finished
			), added AS (
				INSERT INTO carlina.queue_photos (entry_id, asset_id, position)
				SELECT @entry::uuid, asset_id, CASE WHEN number * COALESCE(@trial::integer, 0) / photos > (number - 1) * COALESCE(@trial::integer, 0) / photos
					THEN number - photos - 1 ELSE number END
				FROM numbered ORDER BY number
			)
			SELECT count(*), count(*) FILTER (WHERE NOT finished) FROM chosen`, arguments).Scan(&found, &waiting); err != nil {
			return fmt.Errorf("add photos to the queue: %w", err)
		}
		if found != expected {
			return photolist.OtherNumber(found)
		}
		if order.Trial != nil && *order.Trial >= waiting {
			// A trial of everything would never be over for photos that come later.
			if _, err := transaction.Exec(ctx, `UPDATE carlina.queue_entries SET trial = NULL WHERE entry_id = $1::uuid`, id); err != nil {
				return fmt.Errorf("add an entry without a trial: %w", err)
			}
		}
		return nil
	})
	return id, err
}

// howOften is how often a live entry looks for new photos.
const howOften = 10 * time.Minute

// LookForPhotos adds new photos to the live entries whose turn it is, as their
// person sees them now. It also takes photos that have another version since they
// were described. Several processes can call it at the same time.
func (service *Service) LookForPhotos(ctx context.Context) error {
	var problems []error
	for {
		var id, person string
		var selection json.RawMessage
		var details []string
		var since time.Time
		var again bool
		err := service.pool.QueryRow(ctx, `
			UPDATE carlina.queue_entries AS entry SET looked_at = now() WHERE entry_id = (
				SELECT entry_id FROM carlina.queue_entries
				WHERE live AND NOT paused AND removed_at IS NULL AND looked_at <= now() - $1::interval
				ORDER BY looked_at LIMIT 1 FOR UPDATE SKIP LOCKED)
			RETURNING entry_id::text, user_id::text, selection, details, again, created_at`, howOften).
			Scan(&id, &person, &selection, &details, &again, &since)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.Join(problems...)
		}
		if err != nil {
			return fmt.Errorf("find an entry that looks for photos: %w", err)
		}
		photos, err := service.selected(ctx, person, selection)
		if err == nil {
			arguments := Order{Details: details}.arguments(person, photos)
			arguments["entry"] = id
			if again {
				arguments["since"] = since
			}
			_, err = service.pool.Exec(ctx, `
				WITH `+chosenSQL+`
				INSERT INTO carlina.queue_photos AS photo (entry_id, asset_id, position)
				SELECT entry.entry_id, asset_id, COALESCE((SELECT max(position) FROM carlina.queue_photos WHERE entry_id = @entry::uuid AND position > 0), 0)
					+ row_number() OVER (ORDER BY library_id, place)
				FROM chosen JOIN carlina.queue_entries AS entry ON entry.entry_id = @entry::uuid AND entry.removed_at IS NULL
				WHERE NOT finished AND NOT EXISTS (
					SELECT FROM carlina.queue_photos AS known WHERE known.entry_id = @entry::uuid AND known.asset_id = chosen.asset_id AND known.state <> 'done')
				ON CONFLICT (entry_id, asset_id) DO UPDATE SET state = 'waiting', not_before = now(), claim_id = NULL, model = NULL,
					failures = 0, lapses = 0, finished_at = NULL
				WHERE photo.state = 'done'`, arguments)
		}
		// An album may be gone, or the model for conditions by meaning be away. The
		// others go on, and this one tries again next time.
		if err != nil {
			problems = append(problems, fmt.Errorf("look for photos for entry %s of the queue: %w", id, err))
		}
	}
}
