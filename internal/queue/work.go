package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

const (
	// MaximumPhotos is how many photos one claim can have, and MaximumLarge how many
	// with a large picture. More would be too long an answer for some programs.
	MaximumPhotos  = 8
	MaximumLarge   = 2
	maximumMinutes = 120

	// maximumFailures is how often a model may fail with a photo, and maximumLapses
	// how often nobody may come back with an answer, before the photo is set aside.
	maximumFailures = 3
	maximumLapses   = 10

	// Of many photos that no longer count, a claim passes this many times a few.
	maximumRounds = 25
)

// Reasons of the queue itself why it is over with a photo. Others are the words of a
// model.
const (
	NoAccess = "no_access"
	// LeftOut is for a photo in a folder that AI is not to describe.
	LeftOut   = "left_out"
	NoPicture = "no_picture"
	NoAnswer  = "no_answer"
	// Rejected and Unusable are for photos about which a provider of the gallery does not
	// want to answer, or not in the right form.
	Rejected = "rejected"
	Unusable = "unusable_answer"
	// Elsewhere is for a photo that is done because another entry or a person has
	// described it.
	Elsewhere = "elsewhere"
)

// Worker describes photos.
type Worker struct {
	// Actor is the person for whom it works. A program has their session.
	Actor
	// Provider is that of the gallery itself, which has no session, and nothing for a
	// program.
	Provider string
	Model    string
}

func (worker Worker) signedIn(ctx context.Context, transaction pgx.Tx) error {
	if worker.Provider != "" {
		return nil
	}
	return photochanges.SignedIn(ctx, transaction, worker.Actor)
}

// Wanted is what a worker asks for.
type Wanted struct {
	// Entry is the ID of an entry, or nothing for the first one that has work.
	Entry   string
	Photos  int
	Minutes int
}

// Check says what is wrong with a wish.
func (wanted Wanted) Check() error {
	if wanted.Photos < 1 || wanted.Photos > MaximumPhotos {
		return photolist.InputError(fmt.Sprintf("a claim has from 1 to %d photos", MaximumPhotos))
	}
	if wanted.Minutes < 1 || wanted.Minutes > maximumMinutes {
		return photolist.InputError(fmt.Sprintf("a claim lasts from 1 to %d minutes", maximumMinutes))
	}
	return nil
}

// Batch is what a worker gets. All photos are of one library.
type Batch struct {
	Claim string    `json:"claim,omitempty"`
	Entry string    `json:"entry,omitempty"`
	Until time.Time `json:"until,omitzero"`
	// Instructions and Tags are for the model, the tags as names.
	Instructions string            `json:"instructions,omitempty"`
	Tags         []string          `json:"tags,omitempty"`
	Size         media.PreviewSize `json:"size,omitempty"`
	Photos       []Task            `json:"photos"`
	// Later is when there may be more, if there is nothing now. Without it, nothing
	// is waiting.
	Later *time.Time `json:"later,omitempty"`

	// choosy means that the model skips photos that do not meet a condition.
	choosy bool
}

// Task is one photo of a batch.
type Task struct {
	// Number stands for the photo in the answer.
	Number int             `json:"number"`
	Photo  photolist.Photo `json:"-"`
	// Details are those that the photo lacks.
	Details []string `json:"details"`
	// Facts are lines about the photo for the model.
	Facts []string `json:"facts,omitempty"`
}

// Next gives a worker photos to describe, until it hands in the results or the time
// is over.
func (service *Service) Next(ctx context.Context, worker Worker, wanted Wanted) (Batch, error) {
	var err error
	if worker.Model, err = tidy("the name of the model", worker.Model, 1, providers.MaximumModelNameLength); err != nil {
		return Batch{}, err
	}
	if err := wanted.Check(); err != nil {
		return Batch{}, err
	}
	if err := service.takeBack(ctx); err != nil {
		return Batch{}, err
	}
	rows, _ := service.pool.Query(ctx, `
		SELECT entry_id::text FROM carlina.queue_entries
		WHERE user_id = $1::uuid AND NOT paused AND removed_at IS NULL AND provider IS NOT DISTINCT FROM NULLIF($2, '')
		  AND ($2 = '' OR model = $3) AND ($4 = '' OR entry_id::text = $4) AND (rests_until IS NULL OR rests_until <= now())
		ORDER BY turn, created_at`, worker.UserID, worker.Provider, worker.Model, wanted.Entry)
	entries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return Batch{}, fmt.Errorf("read the entries of the queue: %w", err)
	}
	if len(entries) == 0 && wanted.Entry != "" {
		return Batch{}, ErrNotFound
	}
	for _, id := range entries {
		for range maximumRounds {
			batch, err := database.Retry(ctx, func() (Batch, error) { return service.claim(ctx, worker, id, wanted) })
			if errors.Is(err, errNoneWaiting) {
				break
			}
			if errors.Is(err, errNoneAllowed) {
				if err := service.notAllowed(ctx, id); err != nil {
					return Batch{}, err
				}
				break
			}
			if err != nil || len(batch.Photos) > 0 {
				return batch, err
			}
		}
	}
	batch := Batch{Photos: []Task{}}
	err = service.pool.QueryRow(ctx, `
		SELECT min(GREATEST(photo.not_before, now())) FROM carlina.queue_photos AS photo JOIN carlina.queue_entries AS entry USING (entry_id)
		WHERE entry_id = ANY($1::uuid[]) AND photo.state = 'waiting' AND (entry.trial IS NULL OR photo.position < 0)`, entries).Scan(&batch.Later)
	return batch, err
}

// takeBack ends claims whose time is over. The first time a photo waits no longer
// than others, because programs just stop.
func (service *Service) takeBack(ctx context.Context) error {
	if _, err := service.pool.Exec(ctx, `
		UPDATE carlina.queue_photos SET lapses = lapses + 1, not_before = now() + lapses * interval '10 minutes',
			state = CASE WHEN lapses + 1 < $1 THEN 'waiting' ELSE 'failed' END,
			reason = CASE WHEN lapses + 1 < $1 THEN reason ELSE '`+NoAnswer+`' END,
			finished_at = CASE WHEN lapses + 1 < $1 THEN NULL ELSE now() END
		WHERE (entry_id, asset_id) IN (
			SELECT entry_id, asset_id FROM carlina.queue_photos WHERE state = 'claimed' AND claimed_until < now()
			ORDER BY claimed_until LIMIT 100 FOR UPDATE SKIP LOCKED)`, maximumLapses); err != nil {
		return fmt.Errorf("take back photos of the queue: %w", err)
	}
	return nil
}

var (
	errNoneWaiting = errors.New("no photo of this entry is waiting")
	errNoneAllowed = errors.New("the provider may not have the photos of this entry that are waiting")
)

// freePhoto is true for a photo of the entry $1 before the position $2 that somebody can
// describe now.
const freePhoto = `entry_id = $1::uuid AND state = 'waiting' AND not_before <= now() AND position < $2
	AND NOT EXISTS (SELECT FROM carlina.queue_photos AS other WHERE other.asset_id = photo.asset_id AND other.state = 'claimed')`

// claim takes the next photos of an entry. It can return none although others are
// waiting, if those that it has looked at do not count any more.
func (service *Service) claim(ctx context.Context, worker Worker, id string, wanted Wanted) (batch Batch, err error) {
	err = pgx.BeginFunc(ctx, service.pool, func(transaction pgx.Tx) error {
		if err := worker.signedIn(ctx, transaction); err != nil {
			return err
		}
		if on, err := worker.accountOn(ctx, transaction, "FOR SHARE"); err != nil || !on {
			return cmp.Or(err, errNoneWaiting)
		}
		var entry entry
		var before int64 // photos from this position on are not given out yet
		// Whoever pauses or removes the entry waits for this claim. Only the gallery itself
		// changes the entry as well, below.
		lock := "SHARE"
		if worker.Provider != "" {
			lock = "NO KEY UPDATE"
		}
		err := transaction.QueryRow(ctx, `
			SELECT `+entryColumns+`, CASE WHEN trial IS NULL THEN 9223372036854775807 ELSE 0 END,
				gen_random_uuid()::text, now() + $2 * interval '1 minute'
			FROM carlina.queue_entries AS entry
			WHERE entry_id = $1::uuid AND NOT paused AND removed_at IS NULL FOR `+lock, id, wanted.Minutes).
			Scan(append(entry.fields(), &before, &batch.Claim, &batch.Until)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNoneWaiting
		}
		if err != nil {
			return fmt.Errorf("read an entry of the queue: %w", err)
		}
		count := wanted.Photos
		if entry.Size == media.PreviewLarge {
			count = min(count, MaximumLarge)
		}
		var waiting []string
		if worker.Provider == "" {
			rows, _ := transaction.Query(ctx, `
				SELECT asset_id::text FROM carlina.queue_photos AS photo WHERE `+freePhoto+` ORDER BY position LIMIT $3 FOR UPDATE SKIP LOCKED`,
				id, before, count)
			if waiting, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return fmt.Errorf("claim photos of the queue: %w", err)
			}
		} else if waiting, err = service.allowedPhotos(ctx, transaction, worker.Provider, id, before, count); err != nil {
			return err
		}
		if len(waiting) == 0 {
			return errNoneWaiting
		}
		tasks, library, err := service.usable(ctx, transaction, worker.UserID, entry, waiting)
		if err != nil || len(tasks) == 0 {
			return err
		}
		batch.Entry, batch.Size, batch.Photos = id, entry.Size, tasks
		if err := batch.explain(ctx, transaction, worker.UserID, entry, library); err != nil {
			return err
		}
		photos, versions := make([]string, len(tasks)), make([]string, len(tasks))
		for index, task := range tasks {
			photos[index], versions[index] = task.Photo.ID, task.Photo.Version
		}
		var session *string
		if worker.Provider == "" {
			session = &worker.SessionID
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.queue_photos AS photo SET state = 'claimed', claim_id = $2::uuid, number = given.number, revision_id = given.revision_id,
				claimed_until = $3, session_id = $4::uuid, model = $5
			FROM unnest($6::uuid[], $7::uuid[]) WITH ORDINALITY AS given (asset_id, revision_id, number)
			WHERE photo.entry_id = $1::uuid AND photo.asset_id = given.asset_id`,
			id, batch.Claim, batch.Until, session, worker.Model, photos, versions); err != nil {
			return fmt.Errorf("claim photos of the queue: %w", err)
		}
		if worker.Provider == "" {
			return nil
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.queue_entries SET problem = NULL, problem_since = NULL, rests_until = NULL
			WHERE entry_id = $1::uuid AND problem = '`+ProblemNotAllowed+`'`, id); err != nil {
			return fmt.Errorf("note that a provider may have photos: %w", err)
		}
		return nil
	})
	return batch, err
}

// usable returns those of some waiting photos that a model can describe now, all of
// one library. It says of the others what is to become of them.
func (service *Service) usable(ctx context.Context, transaction pgx.Tx, userID string, entry entry, waiting []string) (tasks []Task, library string, err error) {
	seen, err := photolist.See(ctx, transaction, userID, waiting)
	if err != nil {
		return nil, "", err
	}
	photos, err := photolist.Load(ctx, transaction, userID, waiting)
	if err != nil {
		return nil, "", err
	}
	lacks, err := missing(ctx, transaction, entry, waiting)
	if err != nil {
		return nil, "", err
	}
	leftOut, err := source.LeftOut(ctx, transaction, source.ProcessingVisualAnalysis, waiting)
	if err != nil {
		return nil, "", err
	}
	var gone, excluded, done, broken, later []string
	for _, id := range waiting {
		index := slices.IndexFunc(photos, func(photo photolist.Photo) bool { return photo.ID == id })
		allowed := slices.ContainsFunc(seen, func(photo photolist.Seen) bool { return photo.ID == id && describable(photo) })
		if index < 0 || !allowed {
			gone = append(gone, id)
			continue
		}
		photo := photos[index]
		picture := photo.Previews.Medium
		if entry.Size == media.PreviewLarge {
			picture = photo.Previews.Large
		}
		switch {
		case leftOut[id]:
			excluded = append(excluded, id)
		case len(lacks[id]) == 0:
			done = append(done, id)
		case picture == nil && photo.Previews.Failed:
			broken = append(broken, id)
		case picture == nil:
			later = append(later, id)
		case library == "" || library == photo.Library:
			library = photo.Library
			tasks = append(tasks, Task{Number: len(tasks) + 1, Photo: photo, Details: lacks[id]})
		}
	}
	for _, end := range []struct {
		photos        []string
		state, reason string
	}{{gone, "skipped", NoAccess}, {excluded, "skipped", LeftOut}, {done, "done", Elsewhere}, {broken, "failed", NoPicture}} {
		if err := finish(ctx, transaction, entry.ID, end.photos, end.state, end.reason); err != nil {
			return nil, "", err
		}
	}
	if len(later) == 0 {
		return tasks, library, nil
	}
	if _, err := previews.Request(ctx, transaction, later, entry.Size == media.PreviewLarge, previews.PriorityAI); err != nil {
		return nil, "", err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.queue_photos SET not_before = now() + interval '1 minute' WHERE entry_id = $1::uuid AND asset_id = ANY($2::uuid[])`,
		entry.ID, later); err != nil {
		return nil, "", fmt.Errorf("wait for pictures: %w", err)
	}
	return tasks, library, nil
}

// describable says whether a person may have a photo described that they see.
func describable(photo photolist.Seen) bool {
	return photo.Role != "viewer" && (photo.State == "active" || photo.State == "restore_pending")
}

func finish(ctx context.Context, transaction pgx.Tx, entry string, photos []string, state, reason string) error {
	if len(photos) == 0 {
		return nil
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.queue_photos SET state = $3, reason = NULLIF($4, ''), finished_at = now()
		WHERE entry_id = $1::uuid AND asset_id = ANY($2::uuid[])`, entry, photos, state, reason); err != nil {
		return fmt.Errorf("finish photos of the queue: %w", err)
	}
	return nil
}

func checkClaim(claim string) error {
	if new(pgtype.UUID).Scan(claim) != nil {
		return photolist.InputError("this is not the ID of a claim")
	}
	return nil
}

// Keep lets a worker keep the photos of a claim that it has not finished for so many
// minutes from now. With none, it gives them back, which counts against nobody. The
// answer is how many photos these are. One that the person may not describe any more goes
// back, so that nobody else has to wait for it.
func (service *Service) Keep(ctx context.Context, worker Worker, claim string, minutes int) (photos int, err error) {
	if minutes < 0 || minutes > maximumMinutes {
		return 0, photolist.InputError(fmt.Sprintf("a claim lasts at most %d minutes", maximumMinutes))
	}
	if err := checkClaim(claim); err != nil {
		return 0, err
	}
	return database.Retry(ctx, func() (photos int, err error) {
		err = pgx.BeginFunc(ctx, service.pool, func(transaction pgx.Tx) error {
			photos, err = keep(ctx, transaction, worker, claim, minutes)
			return err
		})
		return photos, err
	})
}

func keep(ctx context.Context, transaction pgx.Tx, worker Worker, claim string, minutes int) (photos int, err error) {
	rows, _ := transaction.Query(ctx, `
		SELECT photo.asset_id::text FROM carlina.queue_photos AS photo JOIN carlina.queue_entries AS entry USING (entry_id)
		WHERE photo.claim_id = $1::uuid AND photo.state IN ('claimed', 'waiting') AND entry.user_id = $2::uuid`, claim, worker.UserID)
	claimed, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, fmt.Errorf("find the photos of a claim: %w", err)
	}
	if len(claimed) == 0 {
		return 0, worker.signedIn(ctx, transaction)
	}
	// Everybody locks photos before the queue.
	allowed, err := photochanges.Lock(ctx, transaction, worker.Actor, worker.Provider != "", claimed)
	if err != nil {
		return 0, err
	}
	// A photo whose time is over can be kept if the entry has not given it to somebody else.
	if err := transaction.QueryRow(ctx, `
		WITH changed AS (
			UPDATE carlina.queue_photos SET not_before = now(),
				state = CASE WHEN $2 > 0 AND asset_id = ANY($4::uuid[]) THEN 'claimed' ELSE 'waiting' END,
				claim_id = CASE WHEN $2 > 0 AND asset_id = ANY($4::uuid[]) THEN claim_id END,
				claimed_until = now() + $2 * interval '1 minute'
			WHERE claim_id = $1::uuid AND state IN ('claimed', 'waiting') AND asset_id = ANY($3::uuid[])
			RETURNING asset_id
		)
		SELECT count(*) FROM changed WHERE asset_id = ANY($4::uuid[])`, claim, minutes, claimed, idsOf(allowed)).Scan(&photos); err != nil {
		return 0, fmt.Errorf("keep photos of the queue: %w", err)
	}
	return photos, nil
}

// GiveBack returns photos of a claim to the queue, where they wait for some minutes.
// It counts against nobody. Without numbers, these are all of them.
func (service *Service) GiveBack(ctx context.Context, worker Worker, claim string, minutes int, numbers ...int) error {
	if _, err := service.pool.Exec(ctx, `
		UPDATE carlina.queue_photos AS photo SET state = 'waiting', claim_id = NULL, not_before = now() + $3 * interval '1 minute'
		FROM carlina.queue_entries AS entry
		WHERE photo.claim_id = $1::uuid AND photo.state = 'claimed' AND entry.entry_id = photo.entry_id AND entry.user_id = $2::uuid
		  AND (cardinality($4::integer[]) = 0 OR photo.number = ANY($4))`, claim, worker.UserID, minutes, append([]int{}, numbers...)); err != nil {
		return fmt.Errorf("give back photos of the queue: %w", err)
	}
	return nil
}

// Claimed returns the entry of a claim and the model that has made it, or nothing if no
// photo has this claim any more.
func (service *Service) Claimed(ctx context.Context, worker Worker, claim string) (entry, model string, err error) {
	if err := checkClaim(claim); err != nil {
		return "", "", err
	}
	err = service.pool.QueryRow(ctx, `
		SELECT entry_id::text, photo.model FROM carlina.queue_photos AS photo JOIN carlina.queue_entries AS entry USING (entry_id)
		WHERE photo.claim_id = $1::uuid AND entry.user_id = $2::uuid LIMIT 1`, claim, worker.UserID).Scan(&entry, &model)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", "", fmt.Errorf("find a claim: %w", err)
	}
	return entry, model, nil
}

// Answer is what a model says about a photo of a batch. A detail that is nil is
// missing. An empty one says that there is nothing of this kind.
type Answer struct {
	Number    int      `json:"number"`
	Caption   *string  `json:"caption,omitempty"`
	Tags      []string `json:"tags,omitzero"`
	Text      *string  `json:"text,omitempty"`
	Landmarks []string `json:"landmarks,omitzero"`
	// Skip is why the photo does not meet the condition of the entry.
	Skip string `json:"skip,omitempty"`
	// Failed is why there is no result.
	Failed string `json:"failed,omitempty"`
}

// Unanswered says whether an answer has no result. A model that skips a photo although
// nobody has asked it to choose has not answered either.
func (batch Batch) Unanswered(answer Answer) bool {
	return answer.Failed != "" || answer.Skip != "" && !batch.choosy
}

// What has become of an answer.
const (
	Stored  = "stored"
	Skipped = "skipped"
	// Again means that the photo waits for somebody else to describe it, after a
	// failure or because its file has changed.
	Again = "again"
	// SetAside means that too many have failed with this photo.
	SetAside = "set_aside"
	// AlreadyStored is the answer to one that comes twice, or for a photo that lacks
	// nothing any more.
	AlreadyStored = "already_stored"
	// TakenOver means that the time was over and that the photo is not with this
	// worker any more.
	TakenOver = "taken_over"
	// Gone means that the person may not describe this photo any more.
	Gone = "gone"
	// Refused means that the answer is not right. The worker still has the photo.
	Refused = "refused"
)

// Outcome says what has become of an answer.
type Outcome struct {
	Number int    `json:"number"`
	State  string `json:"state"`
	// Problem is a sentence about an answer that was refused.
	Problem string `json:"problem,omitempty"`
}

// HandIn stores what a model has seen, for programs and for the gallery itself. Each
// photo has a transaction of its own. An answer can come twice, and late if the entry has
// not given the photo to somebody else in the meantime. If another entry has it by now,
// the answer that is there counts, and not the one that may never come.
func (service *Service) HandIn(ctx context.Context, worker Worker, claim string, answers []Answer) ([]Outcome, error) {
	if len(answers) > MaximumPhotos {
		return nil, photolist.InputError(fmt.Sprintf("a claim has at most %d photos", MaximumPhotos))
	}
	if err := checkClaim(claim); err != nil {
		return nil, err
	}
	outcomes := make([]Outcome, 0, len(answers))
	for _, answer := range answers {
		outcome, err := database.Retry(ctx, func() (outcome Outcome, err error) {
			err = pgx.BeginFunc(ctx, service.pool, func(transaction pgx.Tx) error {
				outcome, err = handIn(ctx, transaction, worker, claim, answer)
				return err
			})
			return outcome, err
		})
		var problem photolist.InputError
		if errors.As(err, &problem) {
			outcome, err = Outcome{State: Refused, Problem: string(problem)}, nil
		}
		if err != nil {
			return outcomes, err
		}
		outcome.Number = answer.Number
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

func handIn(ctx context.Context, transaction pgx.Tx, worker Worker, claim string, answer Answer) (Outcome, error) {
	var photo, entryID string
	err := transaction.QueryRow(ctx, `
		SELECT photo.asset_id::text, photo.entry_id::text FROM carlina.queue_photos AS photo JOIN carlina.queue_entries AS entry USING (entry_id)
		WHERE photo.claim_id = $1::uuid AND photo.number = $2 AND entry.user_id = $3::uuid`, claim, answer.Number, worker.UserID).Scan(&photo, &entryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Outcome{State: TakenOver}, worker.signedIn(ctx, transaction)
	}
	if err != nil {
		return Outcome{}, fmt.Errorf("find a claimed photo: %w", err)
	}
	// Everybody locks photos before the queue.
	allowed, err := photochanges.Lock(ctx, transaction, worker.Actor, worker.Provider != "", []string{photo})
	if err != nil {
		return Outcome{}, err
	}
	var entry entry
	var state, version, model string
	err = transaction.QueryRow(ctx, `
		SELECT `+entryColumns+`, photo.state, photo.revision_id::text, photo.model
		FROM carlina.queue_photos AS photo JOIN carlina.queue_entries AS entry USING (entry_id)
		WHERE photo.entry_id = $1::uuid AND photo.asset_id = $2::uuid AND photo.claim_id = $3::uuid FOR UPDATE OF photo`, entryID, photo, claim).
		Scan(append(entry.fields(), &state, &version, &model)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Outcome{State: TakenOver}, nil
	}
	if err != nil {
		return Outcome{}, fmt.Errorf("read a claimed photo: %w", err)
	}
	if state != "claimed" && state != "waiting" {
		return Outcome{State: AlreadyStored}, nil
	}
	if len(allowed) == 0 {
		if on, err := worker.accountOn(ctx, transaction, ""); err != nil {
			return Outcome{}, err
		} else if !on {
			return Outcome{State: Again}, giveBack(ctx, transaction, entry.ID, photo)
		}
		return Outcome{State: Gone}, finish(ctx, transaction, entry.ID, []string{photo}, "skipped", NoAccess)
	}
	if allowed[0].Version != version {
		return Outcome{State: Again}, giveBack(ctx, transaction, entry.ID, photo)
	}
	if answer.Failed == "" && entry.Condition == "" {
		answer.Failed = answer.Skip // nobody has asked it to choose
	}
	if answer.Failed != "" {
		return fail(ctx, transaction, entry.ID, photo, answer.Failed)
	}
	if answer.Skip != "" {
		return Outcome{State: Skipped}, finish(ctx, transaction, entry.ID, []string{photo}, "skipped", shortened(answer.Skip))
	}
	lacks, err := missing(ctx, transaction, entry, []string{photo})
	if err != nil {
		return Outcome{}, err
	}
	if len(lacks[photo]) == 0 {
		return Outcome{State: AlreadyStored}, finish(ctx, transaction, entry.ID, []string{photo}, "done", Elsewhere)
	}
	results := make([]descriptions.Result, 0, len(lacks[photo]))
	for _, detail := range lacks[photo] {
		result, err := answer.result(ctx, transaction, detail, allowed[0].Library)
		if err != nil {
			return Outcome{}, err
		}
		result.PhotoID, result.Version, result.Entry, result.Model = photo, version, &entry.ID, model
		results = append(results, result)
	}
	if err := descriptions.Store(ctx, transaction, results); err != nil {
		return Outcome{}, err
	}
	if err := finish(ctx, transaction, entry.ID, []string{photo}, "done", ""); err != nil {
		return Outcome{}, err
	}
	return Outcome{State: Stored}, finishElsewhere(ctx, transaction, photo)
}

func giveBack(ctx context.Context, transaction pgx.Tx, entry, photo string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.queue_photos SET state = 'waiting', claim_id = NULL, not_before = now()
		WHERE entry_id = $1::uuid AND asset_id = $2::uuid`, entry, photo); err != nil {
		return fmt.Errorf("give back a photo of the queue: %w", err)
	}
	return nil
}

func fail(ctx context.Context, transaction pgx.Tx, entry, photo, reason string) (outcome Outcome, err error) {
	if err := transaction.QueryRow(ctx, `
		UPDATE carlina.queue_photos SET failures = failures + 1, reason = $3, claim_id = NULL, not_before = now() + (failures + 1) * interval '1 minute',
			state = CASE WHEN failures + 1 < $4 THEN 'waiting' ELSE 'failed' END,
			finished_at = CASE WHEN failures + 1 < $4 THEN NULL ELSE now() END
		WHERE entry_id = $1::uuid AND asset_id = $2::uuid
		RETURNING CASE state WHEN 'waiting' THEN '`+Again+`' ELSE '`+SetAside+`' END`, entry, photo, shortened(reason), maximumFailures).
		Scan(&outcome.State); err != nil {
		return Outcome{}, fmt.Errorf("note a failure in the queue: %w", err)
	}
	return outcome, nil
}

// finishElsewhere finishes the photo in the other entries in which it waits, if it
// lacks nothing any more. A row that somebody is claiming at this moment is left to
// them, and one outside a trial until the trial is over.
func finishElsewhere(ctx context.Context, transaction pgx.Tx, photo string) error {
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.queue_photos AS photo SET state = 'done', reason = '`+Elsewhere+`', finished_at = now()
		FROM carlina.queue_entries AS entry JOIN carlina.assets AS asset ON asset.asset_id = $1::uuid
		WHERE photo.asset_id = $1::uuid AND photo.entry_id IN (
			SELECT entry_id FROM carlina.queue_photos WHERE asset_id = $1::uuid AND state = 'waiting' FOR UPDATE SKIP LOCKED)
		  AND entry.entry_id = photo.entry_id AND (entry.trial IS NULL OR photo.position < 0) AND NOT EXISTS (
			SELECT FROM unnest(entry.details) AS wanted (detail) WHERE NOT EXISTS (
				SELECT FROM carlina.known_details AS known
				WHERE known.asset_id = asset.asset_id AND known.revision_id = asset.current_revision_id AND known.detail = wanted.detail
				  AND (NOT entry.again OR known.made_at >= entry.created_at)))`, photo); err != nil {
		return fmt.Errorf("finish a photo in other entries: %w", err)
	}
	return nil
}
