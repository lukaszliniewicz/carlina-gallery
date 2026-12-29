package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

// This file has what only the gallery itself needs as a worker, which asks a provider
// about one photo at a time.

// Problem is why the gallery does not get on with an entry. It tries again by itself.
type Problem struct {
	Code  string    `json:"code"`
	Since time.Time `json:"since"`
}

const (
	// ProblemNoAnswer means that the provider is not there, is in trouble or takes too long.
	ProblemNoAnswer = "no_answer"
	// ProblemRefused means that the provider does not take the questions, or that nobody
	// can use its answers.
	ProblemRefused = "refused"
	// ProblemNotAllowed means that the libraries do not let the provider have the photos
	// that are left.
	ProblemNotAllowed = "not_allowed"
	ProblemLimit      = "limit"
)

// Job is a person whose photos wait for a model that the gallery asks itself.
type Job struct {
	UserID string
	Writer Writer
	// Trying means that the model has not described anything since it had a problem, with
	// any entry. One photo is enough to see whether it is over.
	Trying bool
}

// Jobs returns what the gallery itself can do now. The entries of somebody whose account
// is switched off wait with the account.
func (service *Service) Jobs(ctx context.Context) ([]Job, error) {
	if err := service.takeBack(ctx); err != nil {
		return nil, err
	}
	rows, _ := service.pool.Query(ctx, `
		SELECT user_id::text, provider, model, EXISTS (
			SELECT FROM carlina.queue_entries AS other
			WHERE other.provider = entry.provider AND other.model = entry.model AND other.removed_at IS NULL AND other.problem <> '`+ProblemNotAllowed+`')
		FROM carlina.queue_entries AS entry
		WHERE provider IS NOT NULL AND NOT paused AND removed_at IS NULL AND (rests_until IS NULL OR rests_until <= now())
		  AND EXISTS (SELECT FROM carlina.users AS person WHERE person.user_id = entry.user_id AND person.state = 'active')
		  AND EXISTS (
			SELECT FROM carlina.queue_photos AS photo
			WHERE photo.entry_id = entry.entry_id AND state = 'waiting' AND not_before <= now() AND (entry.trial IS NULL OR position < 0))
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`)
	jobs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (job Job, err error) {
		return job, row.Scan(&job.UserID, &job.Writer.Provider, &job.Writer.Model, &job.Trying)
	})
	if err != nil {
		return nil, fmt.Errorf("look for work for the gallery itself: %w", err)
	}
	return jobs, nil
}

// accountOn says whether the person for whom the gallery itself works can sign in. While
// their account is switched off, they see no photo, but their photos wait and are not
// skipped. A program needs their session instead.
func (worker Worker) accountOn(ctx context.Context, transaction pgx.Tx, lock string) (on bool, err error) {
	if worker.Provider == "" {
		return true, nil
	}
	err = transaction.QueryRow(ctx, `SELECT TRUE FROM carlina.users WHERE user_id = $1::uuid AND state = 'active' `+lock, worker.UserID).Scan(&on)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("check the account of a queue: %w", err)
	}
	return on, nil
}

// passed remembers up to which position no photo of an entry is for its provider. If a
// library allows only the last ones, not every claim has to go through all the others.
type passed struct {
	mutex   sync.Mutex
	entries map[string]passedPhotos
}

type passedPhotos struct {
	position int64
	// until is when a claim looks from the beginning again, because photos can come back
	// and somebody can allow more.
	until time.Time
}

func (passed *passed) from(entry string) int64 {
	passed.mutex.Lock()
	defer passed.mutex.Unlock()
	if known, some := passed.entries[entry]; some && time.Now().Before(known.until) {
		return known.position
	}
	delete(passed.entries, entry)
	return math.MinInt64
}

func (passed *passed) set(entry string, position int64) {
	passed.mutex.Lock()
	defer passed.mutex.Unlock()
	known, some := passed.entries[entry]
	if !some {
		known.until = time.Now().Add(10 * time.Minute)
	}
	known.position = position
	if passed.entries == nil {
		passed.entries = map[string]passedPhotos{}
	}
	passed.entries[entry] = known
}

func (passed *passed) forget(entry string) {
	passed.mutex.Lock()
	defer passed.mutex.Unlock()
	delete(passed.entries, entry)
}

// allowedPhotos locks the next photos of an entry that its provider may have.
func (service *Service) allowedPhotos(ctx context.Context, transaction pgx.Tx, provider, entry string, before int64, count int) ([]string, error) {
	parts, err := consents.ForDescriptions(ctx, transaction, provider, "")
	if err != nil {
		return nil, err
	}
	uploads, sources := parts.Lists()
	for len(parts) != 0 {
		from := service.passed.from(entry)
		rows, _ := transaction.Query(ctx, `
			SELECT asset_id::text, position FROM carlina.queue_photos AS photo
			WHERE `+freePhoto+` AND position >= $4 AND EXISTS (
				SELECT FROM carlina.assets AS asset LEFT JOIN carlina.source_assets AS attached ON attached.asset_id = asset.asset_id
				WHERE asset.asset_id = photo.asset_id AND CASE WHEN attached.asset_id IS NULL THEN asset.library_id = ANY($5::uuid[])
					ELSE attached.source_binding_id = ANY($6::uuid[]) END)
			ORDER BY position LIMIT $3 FOR UPDATE SKIP LOCKED`, entry, before, count, from, uploads, sources)
		var photos []string
		var photo string
		var position int64
		if _, err := pgx.ForEachRow(rows, []any{&photo, &position}, func() error {
			if len(photos) == 0 {
				service.passed.set(entry, position)
			}
			photos = append(photos, photo)
			return nil
		}); err != nil {
			return nil, fmt.Errorf("claim photos for a provider: %w", err)
		}
		if len(photos) != 0 {
			return photos, nil
		}
		if from == math.MinInt64 {
			break
		}
		service.passed.forget(entry)
	}
	var others bool
	if err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT FROM carlina.queue_photos AS photo WHERE `+freePhoto+`)`, entry, before).Scan(&others); err != nil {
		return nil, fmt.Errorf("look for photos that a provider may not have: %w", err)
	}
	if others {
		return nil, errNoneAllowed
	}
	return nil, nil
}

// Question is what a model is asked about a photo: the words, and the form of the answer
// as a JSON schema.
func (batch Batch) Question(task Task) (words string, form json.RawMessage) {
	lines := []string{batch.Instructions}
	if len(batch.Tags) != 0 && slices.Contains(task.Details, descriptions.Tags) {
		lines = append(append(lines, "", "The list of tags:"), batch.Tags...)
	}
	lines = append(lines, "", "This photo needs: "+strings.Join(task.Details, ", ")+".")
	lines = append(lines, task.Facts...)
	fields := slices.Clone(task.Details)
	if batch.choosy {
		// It comes first, so that the model decides before it describes.
		fields = slices.Insert(fields, 0, "skip")
		lines = append(lines, `Leave "skip" empty if the photo is wanted.`)
	}
	forms := make([]string, len(fields))
	for index, field := range fields {
		kind := `{"type":"string"}`
		if field == descriptions.Tags || field == descriptions.Landmarks {
			kind = `{"type":"array","items":{"type":"string"}}`
		}
		forms[index] = `"` + field + `":` + kind
	}
	return strings.Join(lines, "\n"), json.RawMessage(`{"type":"object","properties":{` + strings.Join(forms, ",") +
		`},"required":["` + strings.Join(fields, `","`) + `"],"additionalProperties":false}`)
}

// ErrWithdrawn means that the gallery must not send a photo any more. The next claim
// finds out what is to become of it.
var ErrWithdrawn = errors.New("this photo is not to be sent now")

// Picture returns the picture of a claim with one photo, if the gallery may send it to
// its provider at this moment. The digest is that of the provider as it is asked, so a
// consent for another address or key does not count.
func (service *Service) Picture(ctx context.Context, worker Worker, digest, claim string) (file previews.File, err error) {
	err = pgx.BeginTxFunc(ctx, service.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(transaction pgx.Tx) error {
		var photo, version string
		var from consents.Part
		var size media.PreviewSize
		err := transaction.QueryRow(ctx, `
			SELECT photo.asset_id::text, photo.revision_id::text, asset.library_id::text, COALESCE(attached.source_binding_id::text, ''), entry.size
			FROM carlina.queue_photos AS photo
			JOIN carlina.queue_entries AS entry ON entry.entry_id = photo.entry_id
			JOIN carlina.assets AS asset ON asset.asset_id = photo.asset_id
			LEFT JOIN carlina.source_assets AS attached ON attached.asset_id = photo.asset_id
			WHERE photo.claim_id = $1::uuid AND photo.state = 'claimed' AND photo.claimed_until > now() AND entry.user_id = $2::uuid`,
			claim, worker.UserID).Scan(&photo, &version, &from.LibraryID, &from.SourceID, &size)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrWithdrawn
		}
		if err != nil {
			return fmt.Errorf("read the photo of a claim: %w", err)
		}
		seen, err := photolist.See(ctx, transaction, worker.UserID, []string{photo})
		if err != nil {
			return err
		}
		allowed, err := consents.ForDescriptions(ctx, transaction, worker.Provider, digest)
		if err != nil {
			return err
		}
		leftOut, err := source.LeftOut(ctx, transaction, source.ProcessingVisualAnalysis, []string{photo})
		if err != nil {
			return err
		}
		if len(seen) == 0 || !describable(seen[0]) || seen[0].Version != version || leftOut[photo] ||
			!slices.ContainsFunc(allowed, func(part consents.Part) bool {
				return part.LibraryID == from.LibraryID && part.SourceID == from.SourceID
			}) {
			return ErrWithdrawn
		}
		if file, err = previews.Find(ctx, transaction, version, size); errors.Is(err, previews.ErrNotFound) {
			return ErrWithdrawn
		}
		return err
	})
	return file, err
}

// Rest keeps the gallery from asking a model for a while because of a problem. The
// longer the problem lasts, the longer is the rest, from one minute up to 30. An entry
// that has come later rests as long as the others.
func (service *Service) Rest(ctx context.Context, writer Writer, problem string) error {
	if _, err := service.pool.Exec(ctx, `
		WITH known AS (
			SELECT COALESCE(min(problem_since), now()) AS since FROM carlina.queue_entries
			WHERE provider = $1 AND model = $2 AND removed_at IS NULL AND problem <> '`+ProblemNotAllowed+`'
		)
		UPDATE carlina.queue_entries SET problem = $3, problem_since = known.since,
			rests_until = now() + LEAST(GREATEST(now() - known.since, interval '1 minute'), interval '30 minutes')
		FROM known
		WHERE provider = $1 AND model = $2 AND removed_at IS NULL AND problem IS DISTINCT FROM '`+ProblemNotAllowed+`'`, writer.Provider, writer.Model, problem); err != nil {
		return fmt.Errorf("rest from the queue: %w", err)
	}
	return nil
}

// Works says that a model has described a photo after a problem.
func (service *Service) Works(ctx context.Context, writer Writer) error {
	if _, err := service.pool.Exec(ctx, `
		UPDATE carlina.queue_entries SET problem = NULL, problem_since = NULL, rests_until = NULL
		WHERE provider = $1 AND model = $2 AND problem <> '`+ProblemNotAllowed+`'`, writer.Provider, writer.Model); err != nil {
		return fmt.Errorf("end a problem of the queue: %w", err)
	}
	return nil
}

// TryAgain ends the rest because somebody has changed something about a provider, or about
// what it may have. The problem is over when a photo has been described.
func (service *Service) TryAgain(ctx context.Context, provider string) error {
	if _, err := service.pool.Exec(ctx, `
		UPDATE carlina.queue_entries SET rests_until = now() WHERE provider = $1 AND rests_until > now()`, provider); err != nil {
		return fmt.Errorf("end a rest of the queue: %w", err)
	}
	return nil
}

// notAllowed notes that the libraries do not let the provider have the photos that are left
// in an entry. It looks again after a while, because somebody may allow it.
func (service *Service) notAllowed(ctx context.Context, entry string) error {
	if _, err := service.pool.Exec(ctx, `
		UPDATE carlina.queue_entries SET problem = '`+ProblemNotAllowed+`', rests_until = now() + interval '5 minutes',
			problem_since = CASE problem WHEN '`+ProblemNotAllowed+`' THEN problem_since ELSE now() END
		WHERE entry_id = $1::uuid`, entry); err != nil {
		return fmt.Errorf("note what a provider may have: %w", err)
	}
	return nil
}
