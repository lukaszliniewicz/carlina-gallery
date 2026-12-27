// Package photochanges is the one way to change photos, whether one or thousands.
//
// It checks every photo at the moment of the change. Those that this person may
// not change are refused, and the others go on. The result says how to take the
// change back, with changes of the same kind. Nothing is stored for that.
package photochanges

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

// Actor is the person, with the session in which they ask.
type Actor = sourcemutation.Actor

// ErrSignedOut is the answer if the session has ended in the meantime.
var ErrSignedOut = errors.New("the session has ended")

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
)

type Refusal struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

type Result struct {
	Changed   int `json:"changed"`
	Unchanged int `json:"unchanged"`
	// Refused has the first hundred, RefusedTotal the number of all.
	Refused      []Refusal `json:"refused"`
	RefusedTotal int       `json:"refused_total"`
	// Pending says that work on files goes on. The lists show the result already.
	Pending bool `json:"pending"`
	// Undo takes the change back, one after the other. It is missing if more than
	// 10,000 photos have changed.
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
}

func New(pool *pgxpool.Pool, lists *photolist.Repository, moves *sourcemutation.Repository, tags *tags.Repository, logger *slog.Logger) *Service {
	return &Service{pool, lists, moves, tags, logger}
}

// Progress is how far a change has come.
type Progress struct {
	// Done counts the photos that have an outcome.
	Done int `json:"done"`
	Of   int `json:"of"`
	// Changed says that some have changed, so there will be a Result.
	Changed bool `json:"-"`
}

// Apply changes photos, some at a time, and reports after each of them. If it
// cannot go on, the photos that are left are Busy, because those before them have
// changed.
func (service *Service) Apply(ctx context.Context, actor Actor, which photolist.Which, change Change, report func(Progress)) (Result, error) {
	ids, err := service.lists.Choose(ctx, actor.UserID, which)
	if err != nil {
		return Result{}, err
	}
	digest := sha256.Sum256(change.text)
	entry := entry{actor: actor, change: change.name, digest: hex.EncodeToString(digest[:])}
	if err := service.pool.QueryRow(ctx, `SELECT 'photos.changes.' || gen_random_uuid()`).Scan(&entry.key); err != nil {
		return Result{}, err
	}
	if prepared, ok := change.kind.(interface {
		prepare(ctx context.Context, service *Service, actor Actor, ids []string) error
	}); ok {
		if err := prepared.prepare(ctx, service, actor, ids); err != nil {
			return Result{}, err
		}
	}

	number := len(ids)
	report(Progress{Of: number})
	var all outcome
	for tries := 0; len(ids) > 0; tries++ {
		var again []string
		for some := range slices.Chunk(ids, change.kind.rules().photos) {
			done, err := database.Retry(ctx, func() (outcome, error) { return service.applyOnce(ctx, entry, change.kind, some) })
			if err != nil {
				if all.changed == 0 {
					return Result{}, err
				}
				service.logger.Error("a change of photos stopped on its way", "request_id", actor.RequestID, "changed", all.changed, "error", err)
				rest := ids[slices.Index(ids, some[0]):]
				all.refuseAll(append(again, rest...), Busy)
				return all.result(), nil
			}
			again = append(again, done.again...)
			all.add(done)
			report(Progress{all.changed + all.unchanged + all.refusedTotal, number, all.changed > 0})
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
	return all.result(), nil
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
	// arrived is for changes that the database refuses for a photo that is on its
	// way back from the trash. They wait until it is there.
	arrived bool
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
	actor               Actor
	change, key, digest string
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
	undo               []Undo
	// known are the positions in undo by the text of the change.
	known map[string]int
	// removed are the photos that were taken out of an album.
	removed *removed
}

func (outcome *outcome) refuse(id, reason string) {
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
	outcome.unchanged += done.unchanged
	outcome.refused = append(outcome.refused, done.refused...)
	outcome.refused = outcome.refused[:min(len(outcome.refused), maximumRefusals)]
	outcome.refusedTotal += done.refusedTotal
	outcome.pending = outcome.pending || done.pending
	if outcome.changed > MaximumUndo {
		outcome.undo, outcome.known, outcome.removed = nil, nil, nil
		return
	}
	outcome.removed = outcome.removed.with(done.removed)
	for _, undo := range done.undo {
		outcome.takeBack(undo.Change, undo.Photos...)
	}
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
	if _, err := batch.Exec(ctx, `
		SELECT FROM carlina.assets WHERE asset_id = ANY($1::uuid[]) ORDER BY asset_id FOR UPDATE`, ids); err != nil {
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
		case !rules.trash && photo.State != "active" && !onItsWayBack(photo):
			batch.refuse(photo.ID, Gone)
		case refusal != "":
			batch.refuse(photo.ID, refusal)
		case rules.arrived && onItsWayBack(photo):
			batch.again = append(batch.again, photo.ID)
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
		FOR SHARE`, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&live)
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

func onItsWayBack(photo photolist.Seen) bool { return photo.State == "restore_pending" }

// finish writes down who has changed photos. A serializable transaction that has
// waited for one of them began with what was there before. The change of the row
// makes it begin again.
func (batch *batch) finish(ctx context.Context) error {
	if len(batch.changedIDs) == 0 {
		return nil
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

func isID(text string) bool { return new(pgtype.UUID).Scan(text) == nil }
