package queue

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// Entry is an order in the queue, and how far it is.
type Entry struct {
	ID string `json:"id"`
	Order
	By Person `json:"by"`
	// May is about the person who asks.
	May May `json:"may"`
	// State is "running", "paused", "finished", or "waiting" if nobody works on it
	// now. An entry whose trial is over waits until somebody lets it go on.
	State string `json:"state"`
	// Photos counts those that the entry has asked for, without the ones that had
	// everything before.
	Photos  int       `json:"photos"`
	Done    int       `json:"done"`
	Skipped int       `json:"skipped"`
	Failed  int       `json:"failed"`
	Working []Working `json:"working"`
	Last    *Last     `json:"last,omitempty"`
	// MinutesLeft follows from the results of the last half hour, and is missing
	// without any. In a trial it is about the photos of the trial.
	MinutesLeft *int `json:"minutes_left,omitempty"`
	// Problem is missing for programs, which tell their person themselves.
	Problem *Problem `json:"problem,omitempty"`
}

type Person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type May struct {
	Change bool `json:"change"`
}

// Working is a model that has photos of an entry now.
type Working struct {
	Model string `json:"model"`
	// Program is the name that the person has given to the key of the program. The
	// gallery itself has none.
	Program string `json:"program,omitempty"`
	Photos  int    `json:"photos"`
}

// Last is the newest result of an entry.
type Last struct {
	At    time.Time `json:"at"`
	Model string    `json:"model"`
}

// Entries returns the entries of a person in their order, and after them those of
// all others if the person is an administrator.
func (service *Service) Entries(ctx context.Context, userID string) ([]Entry, error) {
	return service.entries(ctx, "TRUE", pgx.NamedArgs{"person": userID})
}

// Entry returns one of the entries that Entries has.
func (service *Service) Entry(ctx context.Context, userID, id string) (Entry, error) {
	entries, err := service.entries(ctx, "entry.entry_id::text = @entry", pgx.NamedArgs{"person": userID, "entry": id})
	if err != nil {
		return Entry{}, err
	}
	if len(entries) == 0 {
		return Entry{}, ErrNotFound
	}
	return entries[0], nil
}

func (service *Service) entries(ctx context.Context, which string, arguments pgx.NamedArgs) ([]Entry, error) {
	var entries []Entry
	err := pgx.BeginTxFunc(ctx, service.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		rows, _ := transaction.Query(ctx, `
			SELECT entry.entry_id::text, entry.name, entry.selection, entry.details, entry.provider, entry.model, entry.language, entry.instructions,
				entry.condition, entry.facts, entry.size, entry.trial, entry.live, entry.again, entry.paused, entry.problem, entry.problem_since,
				person.user_id::text, person.display_name, photos.*, last.finished_at, last.model, lately.photos, EXTRACT(epoch FROM now() - lately.since) / 60
			FROM carlina.queue_entries AS entry JOIN carlina.users AS person USING (user_id)
			CROSS JOIN LATERAL (
				SELECT count(*), count(*) FILTER (WHERE state = 'done'), count(*) FILTER (WHERE state = 'skipped'), count(*) FILTER (WHERE state = 'failed')
				FROM carlina.queue_photos WHERE entry_id = entry.entry_id
			) AS photos
			LEFT JOIN LATERAL (
				SELECT finished_at, model FROM carlina.queue_photos
				WHERE entry_id = entry.entry_id AND finished_at IS NOT NULL AND state = 'done' AND reason IS NULL ORDER BY finished_at DESC, asset_id DESC LIMIT 1
			) AS last ON TRUE
			CROSS JOIN LATERAL (
				SELECT count(*) AS photos, min(finished_at) AS since FROM carlina.queue_photos
				WHERE entry_id = entry.entry_id AND finished_at > now() - interval '30 minutes' AND reason IS DISTINCT FROM '`+Elsewhere+`'
			) AS lately
			WHERE entry.removed_at IS NULL AND `+which+` AND `+mayChangeSQL+`
			ORDER BY entry.user_id <> @person::uuid, person.display_name, entry.user_id, entry.turn, entry.created_at`, arguments)
		var err error
		if entries, err = pgx.CollectRows(rows, readEntry); err != nil {
			return fmt.Errorf("read the queue: %w", err)
		}
		rows, _ = transaction.Query(ctx, `
			SELECT photo.entry_id::text, photo.model, COALESCE(program.name, ''), count(*)
			FROM carlina.queue_photos AS photo LEFT JOIN carlina.programs AS program USING (session_id)
			WHERE photo.state = 'claimed' AND photo.claimed_until > now() GROUP BY 1, 2, 3, photo.session_id ORDER BY 1, 4 DESC, 2, 3`)
		var id string
		var working Working
		if _, err := pgx.ForEachRow(rows, []any{&id, &working.Model, &working.Program, &working.Photos}, func() error {
			if index := slices.IndexFunc(entries, func(entry Entry) bool { return entry.ID == id }); index >= 0 {
				entries[index].Working = append(entries[index].Working, working)
				if entries[index].State == "waiting" {
					entries[index].State = "running"
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("read who works on the queue: %w", err)
		}
		return nil
	})
	return entries, err
}

func readEntry(row pgx.CollectableRow) (Entry, error) {
	entry := Entry{Working: []Working{}, May: May{Change: true}} // nobody else sees it
	var provider, model, problem, lastModel *string
	var since, lastAt *time.Time
	var paused bool
	var lately int
	var minutes *float64
	if err := row.Scan(&entry.ID, &entry.Name, &entry.Selection, &entry.Details, &provider, &model, &entry.Language, &entry.Instructions,
		&entry.Condition, &entry.Facts, &entry.Size, &entry.Trial, &entry.Live, &entry.Again, &paused, &problem, &since, &entry.By.ID, &entry.By.Name,
		&entry.Photos, &entry.Done, &entry.Skipped, &entry.Failed, &lastAt, &lastModel, &lately, &minutes); err != nil {
		return Entry{}, err
	}
	if provider != nil {
		entry.Writer = Writer{*provider, *model}
	}
	if lastAt != nil {
		entry.Last = &Last{lastAt.UTC(), *lastModel}
	}
	open := entry.Photos - entry.Done - entry.Skipped - entry.Failed
	switch {
	case paused:
		entry.State = "paused"
	case open == 0:
		entry.State = "finished"
	default:
		entry.State = "waiting"
	}
	if entry.Trial != nil {
		open -= entry.Photos - *entry.Trial
	}
	if problem != nil && open > 0 && !paused {
		entry.Problem = &Problem{*problem, since.UTC()}
	}
	if open > 0 && lately > 0 {
		left := int(float64(open)*max(*minutes, 1)/float64(lately)) + 1
		entry.MinutesLeft = &left
	}
	return entry, nil
}

// Change is what somebody changes about an entry. What is nil stays.
type Change struct {
	Name         *string
	Instructions *string
	Paused       *bool
	// GoOn ends the trial, so that all photos are described.
	GoOn bool
	// Place is "first" or "last" among the entries of its person.
	Place  string
	Writer *Writer
}

// Change changes an entry. Who has photos of it now can still hand them in. A problem is
// forgotten when the entry goes on or gets another writer.
func (service *Service) Change(ctx context.Context, actor Actor, id string, change Change) error {
	arguments := pgx.NamedArgs{"entry": id, "person": actor.UserID, "name": nil, "instructions": nil, "paused": change.Paused, "go_on": change.GoOn,
		"place": change.Place, "again": change.Paused != nil || change.Writer != nil, "programs": false, "provider": nil, "model": nil}
	if change.Place != "" && change.Place != "first" && change.Place != "last" {
		return photolist.InputError(`the place in the queue can be "first" or "last"`)
	}
	for _, text := range []struct {
		name, what        string
		value             *string
		shortest, longest int
	}{{"name", "the name", change.Name, 1, longestOrderName}, {"instructions", "the instructions", change.Instructions, 0, longestInstructions}} {
		if text.value != nil {
			tidied, err := tidy(text.what, *text.value, text.shortest, text.longest)
			if err != nil {
				return err
			}
			arguments[text.name] = tidied
		}
	}
	if change.Writer != nil {
		if *change.Writer == (Writer{}) {
			arguments["programs"] = true
		} else if err := change.Writer.check(); err != nil {
			return err
		} else {
			arguments["provider"], arguments["model"] = change.Writer.Provider, change.Writer.Model
		}
	}
	return service.write(ctx, actor, func(transaction pgx.Tx) error {
		return noted(ctx, transaction, actor, "changed", arguments, `
			UPDATE carlina.queue_entries AS entry SET
				name = COALESCE(@name, name), instructions = COALESCE(@instructions, instructions), paused = COALESCE(@paused, paused),
				trial = CASE WHEN NOT @go_on::boolean THEN trial END,
				provider = CASE WHEN NOT @programs::boolean THEN COALESCE(@provider, provider) END,
				model = CASE WHEN NOT @programs::boolean THEN COALESCE(@model, model) END,
				problem = CASE WHEN NOT @again::boolean THEN problem END, problem_since = CASE WHEN NOT @again::boolean THEN problem_since END,
				rests_until = CASE WHEN NOT @again::boolean THEN rests_until END,
				turn = CASE @place::text WHEN '' THEN turn ELSE (
					SELECT CASE @place::text WHEN 'first' THEN min(other.turn) - 1 ELSE max(other.turn) + 1 END
					FROM carlina.queue_entries AS other WHERE other.user_id = entry.user_id AND other.removed_at IS NULL) END
			WHERE entry_id::text = @entry AND removed_at IS NULL AND `+mayChangeSQL+` RETURNING name`)
	})
}

// noted runs a statement that returns the name of the entry that it is about, or
// nothing if there is none. If a program does it, that gets into the log.
func noted(ctx context.Context, transaction pgx.Tx, actor Actor, what string, arguments pgx.NamedArgs, statement string) error {
	var name string
	err := transaction.QueryRow(ctx, statement, arguments).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("change an entry of the queue: %w", err)
	}
	return changelog.Note(ctx, transaction, actor.UserID, actor.SessionID, changelog.Description, what, name)
}

// Retry gives the photos that have failed another chance, and says how many.
func (service *Service) Retry(ctx context.Context, actor Actor, id string) (photos int, err error) {
	err = service.write(ctx, actor, func(transaction pgx.Tx) error {
		if err := noted(ctx, transaction, actor, "changed", pgx.NamedArgs{"entry": id, "person": actor.UserID}, `
			SELECT name FROM carlina.queue_entries AS entry WHERE entry_id::text = @entry AND removed_at IS NULL AND `+mayChangeSQL+` FOR SHARE`); err != nil {
			return err
		}
		changed, err := transaction.Exec(ctx, `
			UPDATE carlina.queue_photos SET state = 'waiting', not_before = now(), claim_id = NULL, failures = 0, lapses = 0, reason = NULL, finished_at = NULL
			WHERE entry_id = $1::uuid AND state = 'failed'`, id)
		photos = int(changed.RowsAffected())
		return err
	})
	return photos, err
}

// Remove takes an entry out of the queue. Its results stay, or go so that the photos
// have again what they had before. An entry with many results needs some time for
// that, and if it is interrupted, the entry is still there.
func (service *Service) Remove(ctx context.Context, actor Actor, id string, discard bool) error {
	which := pgx.NamedArgs{"entry": id, "person": actor.UserID}
	if err := service.write(ctx, actor, func(transaction pgx.Tx) error {
		paused, err := transaction.Exec(ctx, `
			UPDATE carlina.queue_entries AS entry SET paused = TRUE WHERE entry_id::text = @entry AND removed_at IS NULL AND `+mayChangeSQL, which)
		if err != nil {
			return fmt.Errorf("pause an entry of the queue: %w", err)
		}
		if paused.RowsAffected() == 0 {
			return ErrNotFound
		}
		_, err = transaction.Exec(ctx, `DELETE FROM carlina.queue_photos WHERE entry_id = $1::uuid`, id)
		return err
	}); err != nil {
		return err
	}
	if discard {
		rows, _ := service.pool.Query(ctx, `SELECT DISTINCT asset_id::text FROM carlina.photo_descriptions WHERE entry_id = $1::uuid ORDER BY 1`, id)
		photos, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("find the results of an entry: %w", err)
		}
		if err := service.inParts(ctx, actor, photos, func(transaction pgx.Tx, photos []photolist.Seen) error {
			ids := idsOf(photos)
			if err := descriptions.Discard(ctx, transaction, id, ids); err != nil {
				return err
			}
			// Another entry has counted on these results.
			_, err := transaction.Exec(ctx, `
				UPDATE carlina.queue_photos SET state = 'waiting', not_before = now(), claim_id = NULL, reason = NULL, finished_at = NULL
				WHERE asset_id = ANY($1::uuid[]) AND state = 'done' AND reason = '`+Elsewhere+`'`, ids)
			return err
		}); err != nil {
			return err
		}
	}
	// Results that stay need the entry. The log says that it is gone when it is.
	return service.write(ctx, actor, func(transaction pgx.Tx) error {
		return noted(ctx, transaction, actor, "deleted", which, `
			WITH kept AS (
				UPDATE carlina.queue_entries AS entry SET removed_at = now()
				WHERE entry_id::text = @entry AND removed_at IS NULL AND `+mayChangeSQL+`
				  AND EXISTS (SELECT FROM carlina.photo_descriptions AS seen WHERE seen.entry_id = entry.entry_id) RETURNING name
			), gone AS (
				DELETE FROM carlina.queue_entries AS entry
				WHERE entry_id::text = @entry AND removed_at IS NULL AND `+mayChangeSQL+` AND NOT EXISTS (SELECT FROM kept) RETURNING name
			)
			SELECT name FROM kept UNION ALL SELECT name FROM gone`)
	})
}

func (service *Service) write(ctx context.Context, actor Actor, change func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, service.pool, func(transaction pgx.Tx) error {
		if err := photochanges.SignedIn(ctx, transaction, actor); err != nil {
			return err
		}
		return change(transaction)
	})
}

const pageOfResults = 50

// Result is what has become of a photo of an entry.
type Result struct {
	Photo photolist.Photo `json:"photo"`
	State string          `json:"state"`
	// Reason is why a photo was skipped or has failed: NoAccess, LeftOut, NoPicture,
	// NoAnswer, Rejected, Unusable, or the words of a model.
	Reason    string          `json:"reason,omitempty"`
	Caption   *string         `json:"caption,omitempty"`
	Tags      []photolist.Tag `json:"tags"`
	Proposed  []string        `json:"proposed"`
	Text      *string         `json:"text,omitempty"`
	Landmarks []string        `json:"landmarks"`
	Model     string          `json:"model,omitempty"`
	At        time.Time       `json:"at"`
}

// Results is a part of the photos with which an entry is finished, the newest first.
type Results struct {
	Photos []Result `json:"photos"`
	// Next goes on after these, or is missing at the end.
	Next string `json:"next,omitempty"`
}

// Results returns photos of an entry in one state: "done", "skipped" or "failed".
// Those that the person does not see any more are left out.
func (service *Service) Results(ctx context.Context, userID, id, state, after string) (Results, error) {
	if !slices.Contains([]string{"done", "skipped", "failed"}, state) {
		return Results{}, photolist.InputError(`the state can be "done", "skipped" or "failed"`)
	}
	type place struct {
		At    time.Time
		Photo string
	}
	var from *place
	if after != "" {
		text, err := base64.RawURLEncoding.DecodeString(after)
		if err != nil || json.Unmarshal(text, &from) != nil || from == nil {
			return Results{}, photolist.InputError("this place is not from a list of results")
		}
	}
	results := Results{Photos: []Result{}}
	err := pgx.BeginTxFunc(ctx, service.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		arguments := pgx.NamedArgs{"entry": id, "person": userID, "state": state, "at": nil, "photo": nil, "limit": pageOfResults + 1}
		if from != nil {
			arguments["at"], arguments["photo"] = from.At, from.Photo
		}
		found, err := transaction.Exec(ctx, `SELECT FROM carlina.queue_entries AS entry WHERE entry_id::text = @entry AND removed_at IS NULL AND `+mayChangeSQL, arguments)
		if err != nil {
			return fmt.Errorf("find an entry of the queue: %w", err)
		}
		if found.RowsAffected() == 0 {
			return ErrNotFound
		}
		rows, _ := transaction.Query(ctx, `
			SELECT asset_id::text, state, CASE WHEN state = 'done' THEN '' ELSE COALESCE(reason, '') END, COALESCE(model, ''), finished_at FROM carlina.queue_photos
			WHERE entry_id = @entry::uuid AND state = @state AND finished_at IS NOT NULL
			  AND (@at::timestamptz IS NULL OR (finished_at, asset_id) < (@at::timestamptz, @photo::uuid))
			ORDER BY finished_at DESC, asset_id DESC LIMIT @limit`, arguments)
		page, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Result, error) {
			result := Result{Tags: []photolist.Tag{}, Proposed: []string{}, Landmarks: []string{}}
			err := row.Scan(&result.Photo.ID, &result.State, &result.Reason, &result.Model, &result.At)
			return result, err
		})
		if err != nil {
			return fmt.Errorf("read the results of an entry: %w", err)
		}
		if len(page) > pageOfResults {
			page = page[:pageOfResults]
			last := page[pageOfResults-1]
			text, err := json.Marshal(place{last.At, last.Photo.ID})
			if err != nil {
				return err
			}
			results.Next = base64.RawURLEncoding.EncodeToString(text)
		}
		ids := make([]string, len(page))
		for index, result := range page {
			ids[index] = result.Photo.ID
		}
		photos, err := photolist.Load(ctx, transaction, userID, ids)
		if err != nil {
			return err
		}
		for _, photo := range photos {
			result := page[slices.Index(ids, photo.ID)]
			result.Photo, result.At = photo, result.At.UTC()
			results.Photos = append(results.Photos, result)
		}
		return results.describe(ctx, transaction, id, ids)
	})
	return results, err
}

// describe adds what models have seen. Where another entry has done the work, these
// are its results.
func (results *Results) describe(ctx context.Context, transaction pgx.Tx, entry string, ids []string) error {
	rows, _ := transaction.Query(ctx, `
		WITH tag AS MATERIALIZED (SELECT node_id, counts_as, label FROM carlina.active_tags)
		SELECT DISTINCT ON (seen.asset_id, seen.detail) seen.asset_id::text, seen.detail, seen.text, seen.proposed,
			ARRAY(SELECT tag.counts_as::text FROM tag WHERE tag.node_id = ANY(seen.tag_ids) GROUP BY tag.label, tag.counts_as ORDER BY tag.label, tag.counts_as),
			ARRAY(SELECT tag.label FROM tag WHERE tag.node_id = ANY(seen.tag_ids) GROUP BY tag.label, tag.counts_as ORDER BY tag.label, tag.counts_as)
		FROM carlina.photo_descriptions AS seen
		JOIN carlina.queue_entries AS entry ON entry.entry_id = $1::uuid AND seen.detail = ANY(entry.details)
		WHERE seen.asset_id = ANY($2::uuid[]) AND (seen.entry_id = entry.entry_id OR seen.shown)
		ORDER BY seen.asset_id, seen.detail, seen.entry_id IS NOT DISTINCT FROM entry.entry_id DESC`, entry, ids)
	var id, detail, text string
	var proposed, tags, names []string
	if _, err := pgx.ForEachRow(rows, []any{&id, &detail, &text, &proposed, &tags, &names}, func() error {
		index := slices.IndexFunc(results.Photos, func(result Result) bool { return result.Photo.ID == id })
		if index < 0 {
			return nil
		}
		result, text := &results.Photos[index], text
		switch detail {
		case descriptions.Caption:
			result.Caption = &text
		case descriptions.Text:
			result.Text = &text
		case descriptions.Landmarks:
			result.Landmarks = descriptions.Names(text)
		case descriptions.Tags:
			result.Proposed = slices.Clone(proposed)
			for place, tag := range tags {
				result.Tags = append(result.Tags, photolist.Tag{ID: tag, Name: names[place]})
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("read the results of an entry: %w", err)
	}
	return nil
}
