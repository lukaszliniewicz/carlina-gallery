// Package photochanges is the one way to change photos, whether one or thousands.
//
// It checks every photo at the moment of the change. Those that this person may
// not change are refused, and the others go on. The result says how to take the
// change back, with changes of the same kind. For a person nothing is stored for
// that. What a program changes is in the changelog, with its way back, and so is
// everything that gives files another place or name.
package photochanges

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

// Actor is the person, with the session in which they ask.
type Actor = sourcemutation.Actor

// ErrSignedOut is the answer if the session has ended in the meantime.
var ErrSignedOut = access.ErrSignedOut

// Reasons why a photo was not changed.
const (
	// Gone is also the answer for a photo that the person may not see.
	Gone           = "gone"
	NotAllowed     = photolist.NotAllowed
	NotYours       = photolist.NotYours
	OtherNextcloud = photolist.OtherNextcloud
	ReadOnly       = photolist.ReadOnly
	// OtherLibrary is a photo that cannot be in an album, because that belongs to
	// another library.
	OtherLibrary = "other_library"
	// NewTag is a tag that does not exist in the library, and that this person, or
	// this program, may not add to it.
	NewTag = "new_tag"
	// Busy is a photo that is on its way to the trash or back.
	Busy = "busy"
	// ChangedSince is a photo that a program has changed, and then somebody else. It
	// stays as it is when the change of the program is taken back.
	ChangedSince = "changed_since"
)

type Refusal struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

type Result struct {
	// ID is what a change of a program, or of files, can be taken back with. It is in
	// the changelog.
	ID        string `json:"id,omitempty"`
	Changed   int    `json:"changed"`
	Unchanged int    `json:"unchanged"`
	// Refused has the first hundred, RefusedTotal the number of all.
	Refused      []Refusal `json:"refused"`
	RefusedTotal int       `json:"refused_total"`
	// Along counts the files that went along with photos into another folder, or got the
	// same name, and that nobody has chosen. Other changes have none.
	Along *int `json:"along,omitempty"`
	// Pending says that work on files goes on. The lists show the result already.
	Pending bool `json:"pending"`
	// Undo takes the change back, one after the other. It is missing if more than
	// 10,000 photos have changed, and for programs.
	Undo []Undo `json:"undo,omitempty"`
}

type Undo struct {
	Photos []string        `json:"photos"`
	Change json.RawMessage `json:"change"`
}

const (
	maximumRefusals = 100
	// MaximumUndo is how many photos a change can have that can be taken back.
	MaximumUndo = 10_000

	// How often, and how long, a photo is tried again while a worker moves its file.
	busyTries = 20
	busyWait  = 250 * time.Millisecond
)

type Service struct {
	pool   *pgxpool.Pool
	lists  *photolist.Repository
	moves  *sourcemutation.Repository
	tags   *tags.Repository
	logger *slog.Logger
	// Files moves the files of photos in folders on this server.
	Files *source.Coordinator
}

func New(pool *pgxpool.Pool, lists *photolist.Repository, moves *sourcemutation.Repository, tags *tags.Repository, logger *slog.Logger) *Service {
	return &Service{pool: pool, lists: lists, moves: moves, tags: tags, logger: logger}
}

// Progress is how far a change has come.
type Progress struct {
	// Done counts the photos that have an outcome.
	Done int `json:"done"`
	Of   int `json:"of"`
	// Changed says that some have changed, so there will be a Result.
	Changed bool `json:"-"`
}

// Apply changes photos, some at a time, and reports after each of them. If it cannot
// go on, there still is a Result, because those before have changed.
func (service *Service) Apply(ctx context.Context, actor Actor, which photolist.Which, change Change, report func(Progress)) (Result, error) {
	ids, err := service.lists.Choose(ctx, actor.UserID, which)
	if err != nil {
		return Result{}, err
	}
	var id string
	var program bool
	if err := service.pool.QueryRow(ctx, `
		SELECT gen_random_uuid()::text, EXISTS (SELECT FROM carlina.sessions WHERE session_id = $1::uuid AND kind = 'program')`,
		actor.SessionID).Scan(&id, &program); err != nil {
		return Result{}, err
	}
	entry := entryOf(actor, change)
	_, files := change.kind.(*filing)
	if program || files {
		entry.logged = id
	}
	report(Progress{Of: len(ids)})
	var all outcome
	if err := service.inBatches(ctx, entry, change.kind, ids, &all, func() { report(all.progress(len(ids))) }); err != nil {
		if all.changed == 0 {
			return Result{}, err
		}
		service.logger.Error("a change of photos stopped on its way", "request_id", actor.RequestID, "changed", all.changed, "error", err)
	}
	result := all.result()
	if files {
		result.Along = &all.along
	}
	if entry.logged == "" {
		return result, nil
	}
	if result.Undo = nil; result.Changed > 0 {
		result.ID = id
		if err := changelog.SetRefused(ctx, service.pool, id, result.RefusedTotal); err != nil {
			service.logger.Error("the log does not say how many photos were refused", "request_id", actor.RequestID, "error", err)
		}
	}
	return result, nil
}

// TakeBack undoes what a program has changed, as far as nobody has changed it again
// since. If that is so for all of it, it returns changelog.ErrChangedSince.
func (service *Service) TakeBack(ctx context.Context, actor Actor, change changelog.Entry, report func(Progress)) (Result, error) {
	number := 0
	for _, step := range change.Undo {
		number += len(step.Photos)
	}
	report(Progress{Of: number})
	var all outcome
	for index, step := range change.Undo {
		back, err := parseStep(step.Change)
		if err != nil {
			return Result{}, err
		}
		entry := entryOf(actor, back)
		entry.undoing, entry.step, entry.leftAs = change.ID, step.Number, map[string]int64{}
		for index, left := range step.LeftAs {
			entry.leftAs[step.Photos[index]] = left
		}
		if err := service.inBatches(ctx, entry, back.kind, step.Photos, &all, func() { report(all.progress(number)) }); err != nil && whyNot(err) == Busy {
			if all.changed == 0 {
				return Result{}, err
			}
			service.logger.Error("a change was only taken back in part", "request_id", actor.RequestID, "changed", all.changed, "error", err)
			for _, step := range change.Undo[index+1:] {
				all.refuseAll(step.Photos, Busy)
			}
			break
		}
	}
	result := all.result()
	if result.Undo = nil; result.Changed+result.Unchanged == 0 && result.RefusedTotal > 0 {
		return Result{}, changelog.ErrChangedSince
	}
	// Two steps can be about the same photo, if it got one tag instead of another.
	slices.Sort(all.changedIDs)
	result.Changed = len(slices.Compact(all.changedIDs))
	if all.busy {
		return result, nil // somebody can take back the rest later
	}
	if err := changelog.Done(ctx, service.pool, change); err != nil {
		service.logger.Error("the log does not say that a change was taken back", "request_id", actor.RequestID, "error", err)
	}
	return result, nil
}

// whyNot is the reason for the photos that are left when a change cannot go on.
func whyNot(err error) string {
	switch {
	case errors.Is(err, photolist.ErrNotFound): // the album, or the library of a tag
		return Gone
	case errors.Is(err, albums.ErrNotAllowed):
		return NotAllowed
	}
	return Busy
}

// inBatches changes photos and adds what has become of them to all. If it cannot go
// on, the photos that are left are refused.
func (service *Service) inBatches(ctx context.Context, entry entry, kind kind, ids []string, all *outcome, report func()) error {
	if prepared, ok := kind.(interface {
		prepare(ctx context.Context, service *Service, actor Actor, ids []string) error
	}); ok {
		if err := prepared.prepare(ctx, service, entry.actor, ids); err != nil {
			all.refuseAll(ids, whyNot(err))
			return err
		}
	}
	for tries := 0; len(ids) > 0; tries++ {
		var again []string
		for some := range slices.Chunk(ids, kind.rules().photos) {
			done, err := database.Retry(ctx, func() (outcome, error) {
				if filing, ok := kind.(*filing); ok {
					return filing.move(ctx, service, entry, some)
				}
				return service.applyOnce(ctx, entry, kind, some)
			})
			if err != nil {
				rest := ids[slices.Index(ids, some[0]):]
				all.refuseAll(append(again, rest...), whyNot(err))
				return err
			}
			again = append(again, done.again...)
			all.add(done)
			report()
		}
		if tries == busyTries {
			all.refuseAll(again, Busy)
			break
		}
		if ids = again; len(ids) > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(busyWait):
			}
		}
	}
	return nil
}

// kind is one kind of change, with what is to become of the photos.
type kind interface {
	rules() rules
	// apply changes batch.photos, and says of each what has become of it.
	apply(ctx context.Context, batch *batch) error
}

// rules say how a kind of change works, and who may do it.
type rules struct {
	// photos is how many are changed in one transaction.
	photos int
	who    who
	// trash is about photos in the trash or on the way. Other changes refuse those
	// in the trash or on the way there.
	trash bool
	// inside says that the gallery itself works for the person, without a session.
	inside bool
}

// who may do something, apart from everybody who sees the photo.
type who int

const (
	members who = iota
	contributors
	// correctors manage the library, or have added the photo themselves.
	correctors
)

// refuses returns why somebody may not do it with a photo, or nothing.
func (who who) refuses(photo photolist.Seen) string {
	switch {
	case who == members || photo.Role == "owner" || photo.Role == "manager":
		return ""
	case photo.Role != "contributor":
		return NotAllowed
	case who == correctors && !photo.Own:
		return NotYours
	}
	return ""
}

// entry says who has made a change, for the history of each photo.
type entry struct {
	actor  Actor
	change string
	// logged is the ID in the changelog, if a program makes the change, and asked is
	// what it has asked for.
	logged string
	asked  json.RawMessage
	// undoing is the change of a program that this takes back, if it does, step the number
	// of the step, and leftAs what the program has made of the photos.
	undoing string
	step    int64
	leftAs  map[string]int64
}

func entryOf(actor Actor, change Change) entry {
	return entry{actor: actor, change: change.name, asked: change.asked}
}

// named are the arguments of a statement, with those that every history wants.
func (entry entry) named(arguments pgx.NamedArgs) pgx.NamedArgs {
	arguments["person"], arguments["session"], arguments["request"] = entry.actor.UserID, entry.actor.SessionID, entry.actor.RequestID
	return arguments
}

const (
	entryColumns = `created_by_user_id, created_by_session_id, request_id`
	entryValues  = `@person::uuid, @session::uuid, @request`
)

// outcome is what one transaction has done.
type outcome struct {
	changed, unchanged int
	changedIDs         []string
	refused            []Refusal
	refusedTotal       int
	again              []string
	pending            bool
	along              int
	undo               []Undo
	// leftAs says what has become of a photo, where the undo depends on that.
	leftAs map[string]int64
	// busy says that somebody can try again with those that were refused.
	busy bool
	// known are the positions in undo by the text of the change.
	known map[string]int
	// removed are the photos that were taken out of an album.
	removed *removed
}

func (outcome *outcome) refuse(id, reason string) {
	outcome.busy = outcome.busy || reason == Busy
	if outcome.refusedTotal++; len(outcome.refused) < maximumRefusals {
		outcome.refused = append(outcome.refused, Refusal{id, reason})
	}
}

func (outcome *outcome) refuseAll(ids []string, reason string) {
	for _, id := range ids {
		outcome.refuse(id, reason)
	}
}

// done notes that a photo has changed, and what takes that back.
func (outcome *outcome) done(id string, undo ...map[string]any) {
	outcome.changed++
	outcome.changedIDs = append(outcome.changedIDs, id)
	for _, change := range undo {
		text, _ := json.Marshal(change)
		outcome.takeBack(text, id)
	}
}

func (outcome *outcome) takeBack(change json.RawMessage, ids ...string) {
	index, found := outcome.known[string(change)]
	if !found {
		if outcome.known == nil {
			outcome.known = map[string]int{}
		}
		index = len(outcome.undo)
		outcome.known[string(change)], outcome.undo = index, append(outcome.undo, Undo{Change: change})
	}
	outcome.undo[index].Photos = append(outcome.undo[index].Photos, ids...)
}

func (outcome *outcome) add(done outcome) {
	outcome.changed += done.changed
	outcome.changedIDs = append(outcome.changedIDs, done.changedIDs...)
	outcome.unchanged += done.unchanged
	outcome.refused = append(outcome.refused, done.refused...)
	outcome.refused = outcome.refused[:min(len(outcome.refused), maximumRefusals)]
	outcome.refusedTotal += done.refusedTotal
	outcome.busy = outcome.busy || done.busy
	outcome.pending = outcome.pending || done.pending
	outcome.along += done.along
	if outcome.changed > MaximumUndo {
		outcome.undo, outcome.known, outcome.removed = nil, nil, nil
		return
	}
	outcome.removed = outcome.removed.with(done.removed)
	for _, undo := range done.undo {
		outcome.takeBack(undo.Change, undo.Photos...)
	}
}

func (outcome *outcome) progress(of int) Progress {
	return Progress{outcome.changed + outcome.unchanged + outcome.refusedTotal, of, outcome.changed > 0}
}

func (outcome *outcome) result() Result {
	return Result{
		Changed: outcome.changed, Unchanged: outcome.unchanged, Pending: outcome.pending, Undo: append(outcome.undo, outcome.removed.undo()...),
		Refused: append([]Refusal{}, outcome.refused...), RefusedTotal: outcome.refusedTotal,
	}
}

// batch is some of the photos, in one transaction.
type batch struct {
	pgx.Tx
	entry
	moves *sourcemutation.Repository
	// photos are those that the person may change. No one else changes them until
	// the end of the transaction.
	photos []photolist.Seen
	outcome
}

// leave notes what becomes of a photo, for the undo of a program. now is what the
// photo is like before that. It returns false if this is an undo, and somebody has
// changed the photo since. Both are written like a change.
func (batch *batch) leave(id string, now, after map[string]any) bool {
	if left, known := batch.entry.leftAs[id]; known && left != changelog.Hash(now) {
		batch.refuse(id, ChangedSince)
		return false
	}
	if batch.logged != "" {
		if batch.outcome.leftAs == nil {
			batch.outcome.leftAs = map[string]int64{}
		}
		batch.outcome.leftAs[id] = changelog.Hash(after)
	}
	return true
}

func (batch *batch) ids() []string {
	ids := make([]string, len(batch.photos))
	for index, photo := range batch.photos {
		ids[index] = photo.ID
	}
	return ids
}

func (service *Service) applyOnce(ctx context.Context, entry entry, kind kind, ids []string) (outcome, error) {
	batch := batch{entry: entry, moves: service.moves}
	rules := kind.rules()
	isolation := pgx.ReadCommitted
	if rules.trash {
		isolation = pgx.Serializable
	}
	err := pgx.BeginTxFunc(ctx, service.pool, pgx.TxOptions{IsoLevel: isolation}, func(transaction pgx.Tx) error {
		batch.Tx = transaction
		if err := batch.lock(ctx, rules, ids); err != nil {
			return err
		}
		if len(batch.photos) == 0 {
			return nil
		}
		if err := kind.apply(ctx, &batch); err != nil {
			return err
		}
		if batch.undoing != "" && batch.changed > 0 {
			if err := changelog.TakenBack(ctx, transaction, batch.undoing, batch.step, batch.changedIDs); err != nil {
				return err
			}
		}
		return batch.finish(ctx)
	})
	return batch.outcome, err
}

// lock holds everything that decides what this person may do with the photos,
// and then the photos, in the same order as all others who change them.
func (batch *batch) lock(ctx context.Context, rules rules, ids []string) error {
	// Nobody can hold up others with the IDs of photos that they do not see.
	photos, err := photolist.See(ctx, batch.Tx, batch.actor.UserID, ids)
	if err != nil {
		return err
	}
	all := ids
	ids = make([]string, len(photos))
	for index, photo := range photos {
		ids[index] = photo.ID
	}
	strength := "SHARE"
	if rules.trash {
		strength = "UPDATE"
	}
	if _, err := batch.Exec(ctx, `
		SELECT FROM carlina.source_bindings WHERE source_binding_id IN (
			SELECT source_binding_id FROM carlina.source_assets WHERE asset_id = ANY($1::uuid[]))
		ORDER BY source_binding_id FOR `+strength, ids); err != nil {
		return err
	}
	if !rules.inside {
		if err := SignedIn(ctx, batch.Tx, batch.actor); err != nil {
			return err
		}
	}
	if _, err := batch.Exec(ctx, `
		SELECT FROM carlina.library_memberships WHERE user_id = $2::uuid AND library_id IN (
			SELECT library_id FROM carlina.assets WHERE asset_id = ANY($1::uuid[]))
		ORDER BY library_id FOR SHARE`,
		ids, batch.actor.UserID); err != nil {
		return err
	}
	// Others can still write rows that only refer to the photo. Whoever moves a tag does,
	// and may be the one for whom this transaction has to wait next.
	if _, err := batch.Exec(ctx, `
		SELECT FROM carlina.assets WHERE asset_id = ANY($1::uuid[]) ORDER BY asset_id FOR NO KEY UPDATE`, ids); err != nil {
		return err
	}
	if photos, err = photolist.See(ctx, batch.Tx, batch.actor.UserID, ids); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, photo := range photos {
		seen[photo.ID] = true
		refusal := rules.who.refuses(photo)
		switch {
		case !rules.trash && photo.State != "active" && photo.State != "restore_pending":
			batch.refuse(photo.ID, Gone)
		case refusal != "":
			batch.refuse(photo.ID, refusal)
		default:
			batch.photos = append(batch.photos, photo)
		}
	}
	for _, id := range all {
		if !seen[id] {
			batch.refuse(id, Gone)
		}
	}
	return nil
}

// SignedIn holds the session of a person until the end of the transaction, or
// returns ErrSignedOut.
func SignedIn(ctx context.Context, transaction pgx.Tx, actor Actor) error {
	var live bool
	err := transaction.QueryRow(ctx, `
		SELECT TRUE FROM carlina.sessions AS session JOIN carlina.users AS person ON person.user_id = session.user_id
		WHERE session.session_id = $1::uuid AND session.user_id = $2::uuid AND session.csrf_hash = $3 AND session.revoked_at IS NULL
		  AND session.auth_revision = person.auth_revision AND person.state = 'active'
		  AND session.idle_expires_at > clock_timestamp() AND session.absolute_expires_at > clock_timestamp()
		FOR SHARE OF person, session`, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSignedOut
	}
	return err
}

// Lock is for others who write about photos. It returns those that the person may
// change, and nobody else changes them until the end of the transaction. inside
// says that the gallery itself works for the person, without a session.
func Lock(ctx context.Context, transaction pgx.Tx, actor Actor, inside bool, ids []string) ([]photolist.Seen, error) {
	batch := batch{Tx: transaction, entry: entry{actor: actor}}
	err := batch.lock(ctx, rules{who: contributors, inside: inside}, ids)
	return batch.photos, err
}

// finish writes down who has changed photos. A serializable transaction that has
// waited for one of them began with what was there before. The change of the row
// makes it begin again.
func (batch *batch) finish(ctx context.Context) error {
	if len(batch.changedIDs) == 0 {
		return nil
	}
	if batch.logged != "" {
		if err := batch.log(ctx); err != nil {
			return err
		}
	}
	_, err := batch.Exec(ctx, `
		WITH changed AS (
			UPDATE carlina.assets SET updated_at = clock_timestamp() WHERE asset_id = ANY($1::uuid[]) RETURNING library_id
		)
		INSERT INTO carlina.audit_events (actor_user_id, actor_session_id, library_id, event_type, subject_type, subject_id, outcome, request_id, details)
		SELECT $2::uuid, $3::uuid, library_id, 'photos.changed', 'library', library_id::text, 'success', $4, jsonb_build_object('change', $5::text, 'photos', count(*))
		FROM changed GROUP BY library_id`,
		batch.changedIDs, batch.actor.UserID, batch.actor.SessionID, batch.actor.RequestID, batch.change)
	return err
}

// log writes down what a program has changed in this transaction.
func (batch *batch) log(ctx context.Context) error {
	entry := changelog.Entry{ID: batch.logged, About: changelog.Photos, Change: batch.asked, Photos: batch.changedIDs}
	for _, undo := range append(batch.undo, batch.removed.undo()...) {
		step := changelog.Step{Photos: undo.Photos, Change: undo.Change}
		for _, id := range undo.Photos {
			if left, known := batch.outcome.leftAs[id]; known {
				step.LeftAs = append(step.LeftAs, left)
			}
		}
		entry.Undo = append(entry.Undo, step)
	}
	return changelog.Write(ctx, batch.Tx, changelog.Actor{UserID: batch.actor.UserID, ProgramID: batch.actor.SessionID}, entry)
}

func isID(text string) bool { return new(pgtype.UUID).Scan(text) == nil }
