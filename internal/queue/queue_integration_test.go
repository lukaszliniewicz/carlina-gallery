//go:build integration

package queue_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/descriptions"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

type fixture struct {
	*testing.T
	*testsupport.Gallery
	pool    *pgxpool.Pool
	changes *photochanges.Service
	queue   *queue.Service
	owner   queue.Actor
}

func services(t *testing.T, pool *pgxpool.Pool) (*photochanges.Service, *queue.Service) {
	t.Helper()
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	moves, err := sourcemutation.NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	tagRepository, err := tags.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	lists := photolist.New(pool)
	changes := photochanges.New(pool, lists, moves, tagRepository, slog.New(slog.NewTextHandler(io.Discard, nil)))
	return changes, queue.New(pool, lists, changes)
}

func open(t *testing.T) *fixture {
	t.Helper()
	pool, err := database.Open(t.Context(), testdb.URL(t), database.PoolSettings{MaxConnections: 12, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	gallery := testsupport.NewGallery(t, pool, "photos")
	changes, service := services(t, pool)
	return &fixture{T: t, Gallery: gallery, pool: pool, changes: changes, queue: service, owner: queue.Actor(gallery.SignIn(t, gallery.UserID))}
}

// photos adds some that a model can look at.
func (f *fixture) photos(count int) []string {
	f.Helper()
	ids := make([]string, count)
	for index := range ids {
		photo := f.AddPhoto(f, testsupport.Original{Name: fmt.Sprintf("%04d.jpg", index)})
		f.AddPreview(f, photo, "medium")
		ids[index] = photo.AssetID
	}
	return ids
}

func (f *fixture) query(sql string, arguments ...any) string {
	f.Helper()
	var text string
	if err := f.pool.QueryRow(f.Context(), sql, arguments...).Scan(&text); err != nil {
		f.Fatal(err)
	}
	return text
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

// order is one for captions of all photos, with some changes.
func order(changes ...func(*queue.Order)) queue.Order {
	order := queue.Order{Name: "All photos", Selection: json.RawMessage(`{}`), Details: []string{"caption"}, Language: "en", Size: "medium"}
	for _, change := range changes {
		change(&order)
	}
	return order
}

func (f *fixture) add(order queue.Order) string {
	f.Helper()
	forecast, err := f.queue.Forecast(f.Context(), f.UserID, order)
	f.must(err)
	id, err := f.queue.Add(f.Context(), f.owner, order, forecast.Photos)
	f.must(err)
	return id
}

func (f *fixture) worker(model string) queue.Worker {
	return queue.Worker{Actor: f.owner, Model: model}
}

func (f *fixture) next(worker queue.Worker, entry string, photos int) queue.Batch {
	f.Helper()
	batch, err := f.queue.Next(f.Context(), worker, queue.Wanted{Entry: entry, Photos: photos, Minutes: 10})
	f.must(err)
	return batch
}

func (f *fixture) handIn(worker queue.Worker, claim string, answers ...queue.Answer) []string {
	f.Helper()
	outcomes, err := f.queue.HandIn(f.Context(), worker, claim, answers)
	f.must(err)
	states := []string{}
	for _, outcome := range outcomes {
		states = append(states, strings.TrimSuffix(outcome.State+": "+outcome.Problem, ": "))
	}
	return states
}

func (f *fixture) same(what string, got, want any) {
	f.Helper()
	if fmt.Sprintf("%v", got) != fmt.Sprintf("%v", want) {
		f.Errorf("%s: %v, want %v", what, got, want)
	}
}

func (f *fixture) entry(id string) queue.Entry {
	f.Helper()
	entries, err := f.queue.Entries(f.Context(), f.UserID)
	f.must(err)
	index := slices.IndexFunc(entries, func(entry queue.Entry) bool { return entry.ID == id })
	if index < 0 {
		f.Fatalf("the queue has no entry %s", id)
	}
	return entries[index]
}

// counts are the photos of an entry, and those that are finished in one of the ways.
func (f *fixture) counts(id string) string {
	f.Helper()
	entry := f.entry(id)
	return fmt.Sprintf("%s %d: %d done, %d skipped, %d failed", entry.State, entry.Photos, entry.Done, entry.Skipped, entry.Failed)
}

// caption is the one that a photo shows.
func (f *fixture) caption(photo string) string {
	f.Helper()
	return f.query(`SELECT COALESCE((SELECT model || ': ' || text FROM carlina.photo_descriptions WHERE asset_id = $1::uuid AND detail = 'caption' AND shown), '')`, photo)
}

// wait moves the clock of the queue.
func (f *fixture) wait(minutes int) {
	f.Helper()
	moveClock(f, f.pool, minutes)
}

func moveClock(t testing.TB, pool *pgxpool.Pool, minutes int) {
	t.Helper()
	testsupport.Exec(t, pool, `
		WITH photos AS (
			UPDATE carlina.queue_photos SET not_before = not_before - $1 * interval '1 minute', claimed_until = claimed_until - $1 * interval '1 minute',
				finished_at = finished_at - $1 * interval '1 minute'
		)
		UPDATE carlina.queue_entries SET looked_at = looked_at - $1 * interval '1 minute',
			problem_since = problem_since - $1 * interval '1 minute', rests_until = rests_until - $1 * interval '1 minute'`, minutes)
}

func says(number int, caption string) queue.Answer {
	return queue.Answer{Number: number, Caption: &caption}
}

// Four programs describe the same photos. One stops again and again with photos in
// its hands, half of the answers come twice, some come late, and there is a photo
// with which every model fails. In the end every other photo has one description.
func TestNothingIsLostOrStoredTwice(t *testing.T) {
	f := open(t)
	photos := f.photos(150)
	bad := photos[70]
	id := f.add(order())
	var lock sync.Mutex
	stored, late := map[string]int{}, map[string]int{}
	var workers sync.WaitGroup
	for number := range 4 {
		workers.Go(func() {
			random := rand.New(rand.NewPCG(1, uint64(number)))
			worker := f.worker(fmt.Sprint("model-", number))
			type answered struct {
				claim  string
				photos []queue.Task
			}
			var forgotten []answered
			hand := func(batch answered, counted map[string]int) {
				var answers []queue.Answer
				for _, task := range batch.photos {
					if task.Photo.ID == bad {
						answers = append(answers, queue.Answer{Number: task.Number, Failed: "cannot see it"})
					} else {
						answers = append(answers, says(task.Number, "Photo "+task.Photo.Name))
					}
				}
				outcomes, err := f.queue.HandIn(f.Context(), worker, batch.claim, answers)
				if err != nil {
					t.Error(err)
				}
				lock.Lock()
				defer lock.Unlock()
				for index, outcome := range outcomes {
					if counted[outcome.State]++; outcome.State == queue.Stored {
						stored[batch.photos[index].Photo.ID]++
					}
				}
			}
			for {
				batch, err := f.queue.Next(f.Context(), worker, queue.Wanted{Photos: 1 + random.IntN(8), Minutes: 10})
				if err != nil {
					t.Error(err)
					return
				}
				mine := answered{batch.Claim, batch.Photos}
				switch {
				case len(batch.Photos) == 0 && batch.Later == nil && f.entry(id).State == "finished":
					return
				case len(batch.Photos) == 0:
					// Nobody waits here: the claims of the one who has stopped run out.
					if _, err := f.pool.Exec(f.Context(), `
						UPDATE carlina.queue_photos SET not_before = now(), claimed_until = CASE WHEN model = 'model-0' THEN now() - interval '1 second' ELSE claimed_until END
						WHERE state = 'waiting' OR state = 'claimed' AND model = 'model-0'`); err != nil {
						t.Error(err)
						return
					}
					if len(forgotten) > 0 {
						hand(forgotten[0], late)
						forgotten = forgotten[1:]
					}
				case number == 0 && random.IntN(3) == 0:
					forgotten = append(forgotten, mine)
				default:
					hand(mine, map[string]int{})
					if random.IntN(2) == 0 {
						hand(mine, map[string]int{})
					}
				}
			}
		})
	}
	workers.Wait()
	t.Logf("late answers: %v", late)
	for _, photo := range photos {
		if photo != bad && stored[photo] != 1 {
			t.Errorf("a photo was stored %d times", stored[photo])
		}
	}
	f.same("the entry", f.counts(id), "finished 150: 149 done, 0 skipped, 1 failed")
	f.same("results", f.query(`SELECT concat(count(*), ' ', count(*) FILTER (WHERE shown)) FROM carlina.photo_descriptions`), "149 149")
	f.same("the bad photo", f.query(`SELECT concat(state, ' ', failures, ' ', reason) FROM carlina.queue_photos WHERE asset_id = $1::uuid`, bad), "failed 3 cannot see it")
	retried, err := f.queue.Retry(t.Context(), f.owner, id)
	f.must(err)
	f.same("photos tried again", retried, 1)
	f.same("the entry with another chance", f.counts(id), "waiting 150: 149 done, 0 skipped, 0 failed")
}

// What a model has seen is only stored for what it was shown, and for a person who
// may still change the photo.
func TestThingsChangeWhileAModelLooks(t *testing.T) {
	f := open(t)
	photos := f.photos(8)
	id := f.add(order())
	first := f.worker("first")
	batch := f.next(first, id, 8)
	number := map[string]int{}
	for _, task := range batch.Photos {
		number[task.Photo.ID] = task.Number
	}
	answer := func(photo int, want string) {
		t.Helper()
		f.same(fmt.Sprint("photo ", photo), f.handIn(first, batch.Claim, says(number[photos[photo]], "Seen")), "["+want+"]")
	}
	answer(0, queue.Stored)
	answer(0, queue.AlreadyStored)

	newer := f.ReplaceOriginal(t, photos[1], testsupport.Original{Name: "newer.jpg"})
	answer(1, queue.Again)
	f.AddPreview(t, newer, "medium")
	f.SetTrashed(t, photos[2], true)
	answer(2, queue.Gone)

	parsed, err := photochanges.Parse([]byte(`{"caption":"Our words"}`))
	f.must(err)
	_, err = f.changes.Apply(t.Context(), f.owner, photolist.Which{Photos: photos[3:4]}, parsed, func(photochanges.Progress) {})
	f.must(err)
	answer(3, queue.AlreadyStored)
	f.same("a photo that a person has described", f.caption(photos[3]), "")

	// The time is over, but nobody else has the photo.
	f.wait(11)
	answer(4, queue.Stored)
	second := f.worker("second")
	others := f.next(second, id, 2)
	f.same("the photos of the other one", fmt.Sprint(others.Photos[0].Photo.ID == photos[1], others.Photos[1].Photo.ID == photos[5]), "true true")
	answer(5, queue.TakenOver)
	f.same("the one who has them now", f.handIn(second, others.Claim, says(1, "Mine"), says(2, "Mine")), "[stored stored]")
	f.same("what was handed in too late", f.caption(photos[5]), "second: Mine")
	f.same("the new version", f.query(`SELECT (revision_id = $2::uuid)::text FROM carlina.photo_descriptions WHERE asset_id = $1::uuid`, photos[1], newer.RevisionID), "true")

	paused := true
	batch = f.next(first, id, 8)
	clear(number)
	for _, task := range batch.Photos {
		number[task.Photo.ID] = task.Number
	}
	f.must(f.queue.Change(t.Context(), f.owner, id, queue.Change{Paused: &paused}))
	f.same("an entry that is paused gives out", len(f.next(first, "", 8).Photos), 0)
	answer(7, queue.Stored)

	f.must(f.queue.Remove(t.Context(), f.owner, id, false))
	answer(6, queue.TakenOver)
	f.same("results that stay", f.caption(photos[0]), "first: Seen")
	testsupport.CheckPhotoTags(t, f.pool)
}

func TestNobodyWorksForSomebodyElse(t *testing.T) {
	f := open(t)
	photos := f.photos(3)
	viewer := queue.Actor(f.SignIn(t, f.AddMember(t, "viewer", "viewer")))
	helper := queue.Actor(f.SignIn(t, f.AddMember(t, "helper", "contributor")))
	id := f.add(order())
	forecast, err := f.queue.Forecast(t.Context(), viewer.UserID, order())
	f.must(err)
	f.same("photos of a viewer", forecast.Photos, 0)
	if _, err := f.queue.Add(t.Context(), helper, order(), 2); !errors.Is(err, photolist.OtherNumber(3)) {
		t.Errorf("another number of photos: %v", err)
	}
	batch := f.next(f.worker("model"), "", 2)
	var problem photolist.InputError
	if _, err := f.queue.HandIn(t.Context(), f.worker("model"), "mine", nil); !errors.As(err, &problem) {
		t.Errorf("a claim that is none: %v", err)
	}
	other := queue.Worker{Actor: helper, Model: "model"}
	if _, err := f.queue.Next(t.Context(), other, queue.Wanted{Entry: id, Photos: 1, Minutes: 1}); !errors.Is(err, queue.ErrNotFound) {
		t.Errorf("a claim for somebody else: %v", err)
	}
	f.same("photos for somebody without an entry", len(f.next(other, "", 1).Photos), 0)
	f.same("an answer from somebody else", f.handIn(other, batch.Claim, says(1, "Mine")), "[taken_over]")
	if kept, err := f.queue.Keep(t.Context(), other, batch.Claim, 0); kept != 0 || err != nil {
		t.Errorf("somebody else gave back %d photos, %v", kept, err)
	}
	for what, err := range map[string]error{
		"change": f.queue.Change(t.Context(), helper, id, queue.Change{GoOn: true}), "remove": f.queue.Remove(t.Context(), helper, id, true),
		"retry":   func() error { _, err := f.queue.Retry(t.Context(), helper, id); return err }(),
		"results": func() error { _, err := f.queue.Results(t.Context(), helper.UserID, id, "done", ""); return err }(),
	} {
		if !errors.Is(err, queue.ErrNotFound) {
			t.Errorf("%s the entry of somebody else: %v", what, err)
		}
	}
	entries, err := f.queue.Entries(t.Context(), helper.UserID)
	f.must(err)
	f.same("entries of somebody else", len(entries), 0)
	testsupport.Exec(t, f.pool, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, helper.UserID)
	entries, err = f.queue.Entries(t.Context(), helper.UserID)
	f.must(err)
	f.same("entries that an administrator sees", len(entries), 1)
	f.must(f.queue.Change(t.Context(), helper, id, queue.Change{Place: "first"}))

	// The owner becomes a viewer, and then signs out.
	testsupport.Exec(t, f.pool, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, f.UserID)
	f.same("an answer from a viewer", f.handIn(f.worker("model"), batch.Claim, says(1, "Seen")), "[gone]")
	f.same("photos for a viewer", len(f.next(f.worker("model"), id, 8).Photos), 0)
	testsupport.Exec(t, f.pool, `UPDATE carlina.sessions SET revoked_at = now(), revocation_reason = 'signed_out' WHERE user_id = $1::uuid`, f.UserID)
	if _, err := f.queue.HandIn(t.Context(), f.worker("model"), batch.Claim, []queue.Answer{says(2, "Seen")}); !errors.Is(err, photochanges.ErrSignedOut) {
		t.Errorf("an answer without a session: %v", err)
	}
	if _, err := f.queue.Keep(t.Context(), f.worker("model"), batch.Claim, 5); !errors.Is(err, photochanges.ErrSignedOut) {
		t.Errorf("a claim is kept without a session: %v", err)
	}
	f.same("descriptions", f.caption(photos[0])+f.caption(photos[1])+f.caption(photos[2]), "")
}

// Somebody who may not describe a photo any more cannot keep it from the others.
func TestAPhotoIsNotKeptWithoutAccess(t *testing.T) {
	f := open(t)
	photos := f.photos(2)
	helper := queue.Worker{Actor: queue.Actor(f.SignIn(t, f.AddMember(t, "helper", "contributor"))), Model: "model"}
	id, err := f.queue.Add(t.Context(), helper.Actor, order(), 2)
	f.must(err)
	batch := f.next(helper, id, 2)
	mine := f.add(order())
	f.same("photos that somebody else has", len(f.next(f.worker("model"), mine, 2).Photos), 0)

	f.SetTrashed(t, photos[0], true)
	kept, err := f.queue.Keep(t.Context(), helper, batch.Claim, 60)
	f.must(err)
	f.same("photos kept, with one in the trash", kept, 1)
	testsupport.Exec(t, f.pool, `UPDATE carlina.library_memberships SET role = 'viewer' WHERE user_id = $1::uuid`, helper.UserID)
	kept, err = f.queue.Keep(t.Context(), helper, batch.Claim, 60)
	f.must(err)
	f.same("photos that a viewer keeps", kept, 0)
	f.same("an answer from a viewer", f.handIn(helper, batch.Claim, says(1, "Seen"), says(2, "Seen")), "[taken_over taken_over]")
	f.same("photos for the others", len(f.next(f.worker("model"), mine, 2).Photos), 1)
}

// The time of a claim is over, and another entry has the photo by now. The answer that is
// there counts, because the other one may never come.
func TestALateAnswerIsNotLostToAnotherEntry(t *testing.T) {
	f := open(t)
	photo := f.photos(1)[0]
	first, second := f.add(order()), f.add(order())
	slow, quick := f.worker("slow"), f.worker("quick")
	late := f.next(slow, first, 1)
	f.wait(11)
	batch := f.next(quick, second, 1)
	f.same("photos of the other entry", len(batch.Photos), 1)
	f.same("the late answer", f.handIn(slow, late.Claim, says(1, "A garden")), "[stored]")
	f.same("the answer after it", f.handIn(quick, batch.Claim, says(1, "A house")), "[already_stored]")
	f.same("the caption", f.caption(photo), "slow: A garden")
}

// A result can wait for the photo while another one is stored that began later.
func TestTheResultBeforeComesBack(t *testing.T) {
	f := open(t)
	photo := f.photos(1)[0]
	version := f.query(`SELECT current_revision_id::text FROM carlina.assets WHERE asset_id = $1::uuid`, photo)
	store := func(transaction pgx.Tx, model string) string {
		t.Helper()
		entry := f.add(order())
		f.must(descriptions.Store(t.Context(), transaction, []descriptions.Result{
			{PhotoID: photo, Version: version, Detail: descriptions.Caption, Entry: &entry, Text: "Seen", Model: model}}))
		return entry
	}
	begun := func() pgx.Tx {
		t.Helper()
		transaction, err := f.pool.Begin(t.Context())
		f.must(err)
		t.Cleanup(func() { _ = transaction.Rollback(context.Background()) })
		_, err = transaction.Exec(t.Context(), `SELECT now()`)
		f.must(err)
		return transaction
	}
	waits := begun()
	other := begun()
	store(other, "began later")
	f.must(other.Commit(t.Context()))
	store(waits, "stored later")
	f.must(waits.Commit(t.Context()))
	last := begun()
	entry := store(last, "last")
	f.must(last.Commit(t.Context()))
	f.same("the caption", f.caption(photo), "last: Seen")
	f.must(f.queue.Remove(t.Context(), f.owner, entry, true))
	f.same("the caption before it", f.caption(photo), "stored later: Seen")
}

// The log says that an entry is gone when it is, however often somebody has to try.
func TestAnEntryThatStaysIsNotLoggedAsRemoved(t *testing.T) {
	f := open(t)
	photos := f.photos(1)
	id := f.add(order())
	worker := f.worker("model")
	f.handIn(worker, f.next(worker, "", 1).Claim, says(1, "Seen"))
	program := queue.Actor(f.ConnectProgram(t, f.UserID, "Kitchen"))
	logged := func() string {
		return f.query(`SELECT count(*)::text FROM carlina.change_log WHERE change ->> 'what' = 'deleted'`)
	}

	testsupport.Exec(t, f.pool, `
		CREATE FUNCTION carlina.stay() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'the disk is full'; END $$;
		CREATE TRIGGER stay BEFORE DELETE ON carlina.queue_entries FOR EACH ROW EXECUTE FUNCTION carlina.stay()`)
	if err := f.queue.Remove(t.Context(), program, id, true); err == nil {
		t.Fatal("the entry is removed although the database refuses that")
	}
	f.same("what the log says about an entry that is still there", logged()+" "+f.entry(id).State, "0 paused")
	testsupport.Exec(t, f.pool, `DROP TRIGGER stay ON carlina.queue_entries; DROP FUNCTION carlina.stay`)
	f.must(f.queue.Remove(t.Context(), program, id, true))
	f.same("what the log says about one that is gone", logged(), "1")
	f.same("its result", f.caption(photos[0]), "")
	if err := f.queue.Remove(t.Context(), program, id, true); !errors.Is(err, queue.ErrNotFound) {
		t.Errorf("remove an entry twice: %v", err)
	}
}

// rules say which folders of the server AI may describe.
func (f *fixture) rules(definition source.SelectionDefinition) {
	f.Helper()
	compiled, err := source.CompileSelection(definition)
	f.must(err)
	text, err := json.Marshal(compiled.Definition())
	f.must(err)
	testsupport.Exec(f, f.pool, `
		WITH policy AS (
			INSERT INTO carlina.source_processing_policies (source_binding_id, purpose, version, definition, definition_digest, created_by)
			SELECT source_binding_id, 'visual_analysis', (SELECT count(*) + 1 FROM carlina.source_processing_policies), $1::jsonb, $2, created_by
			FROM carlina.source_bindings RETURNING *
		)
		INSERT INTO carlina.source_processing_bindings AS rules (source_binding_id, purpose, active_policy_id, generation, activated_by)
		SELECT source_binding_id, purpose, policy_id, 1, created_by FROM policy
		ON CONFLICT (source_binding_id, purpose) DO UPDATE SET active_policy_id = excluded.active_policy_id, generation = rules.generation + 1`,
		text, compiled.Digest())
}

func TestFoldersThatAIIsNotToDescribe(t *testing.T) {
	f := open(t)
	f.photos(1)
	var inFolders []string
	for index := range 3 {
		photo := f.AddFolderPhoto(t, testsupport.Original{SHA256: fmt.Sprintf("%064d", index), Bytes: 10, Width: 10, Height: 10})
		f.AddPreview(t, photo, "medium")
		inFolders = append(inFolders, photo.AssetID)
	}
	// Each photo of this folder has a folder of its own, with its ID as the name.
	without := func(folders ...string) source.SelectionDefinition {
		definition := source.SelectionDefinition{Name: "AI", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive, Rules: []source.SelectionRule{}}
		for _, folder := range folders {
			definition.Rules = append(definition.Rules, source.SelectionRule{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: "/" + folder})
		}
		return definition
	}
	f.rules(without(inFolders[0]))
	forecast, err := f.queue.Forecast(t.Context(), f.UserID, order())
	f.must(err)
	f.same("photos of the forecast", forecast.Photos, 3)
	id := f.add(order())
	f.same("photos of the entry", f.counts(id), "waiting 3: 0 done, 0 skipped, 0 failed")

	// The rules change while the photos are waiting.
	f.rules(without(inFolders[0], inFolders[1]))
	f.same("photos for a model", len(f.next(f.worker("small"), "", 8).Photos), 2)
	f.same("the entry", f.counts(id), "running 3: 0 done, 1 skipped, 0 failed")
	f.same("the reason", f.query(`SELECT reason FROM carlina.queue_photos WHERE state = 'skipped'`), queue.LeftOut)
}

func TestPhotosComeBackAfterAWhile(t *testing.T) {
	f := open(t)
	f.photos(1)
	id := f.add(order())
	worker := f.worker("model")
	batch := f.next(worker, id, 1)
	f.same("a photo that somebody has", len(f.next(worker, id, 1).Photos), 0)

	// Giving back counts against nobody, however often.
	for range 20 {
		given, err := f.queue.Keep(t.Context(), worker, batch.Claim, 0)
		f.must(err)
		f.same("photos given back", given, 1)
		f.same("an answer for a photo that was given back", f.handIn(worker, batch.Claim, says(1, "Seen")), "[taken_over]")
		batch = f.next(worker, id, 1)
	}
	kept, err := f.queue.Keep(t.Context(), worker, batch.Claim, 60)
	f.must(err)
	f.wait(50)
	f.same("photos kept", fmt.Sprint(kept, len(f.next(worker, id, 1).Photos)), "1 0")

	// The first time a photo comes back at once, then after more and more time. When
	// ten have not come back with an answer, it is set aside.
	var pauses []int
	for {
		f.wait(11)
		minutes := 0
		for batch = f.next(worker, id, 1); len(batch.Photos) == 0 && batch.Later != nil; batch = f.next(worker, id, 1) {
			f.wait(5)
			minutes += 5
		}
		if len(batch.Photos) == 0 {
			break
		}
		pauses = append(pauses, minutes)
	}
	f.same("minutes until the photo came back", pauses, "[0 10 20 30 40 50 60 70 80]")
	f.same("the entry", f.query(`SELECT concat(state, ' ', reason) FROM carlina.queue_photos`), "failed no_answer")
}

func TestAPhotoIsDescribedOnce(t *testing.T) {
	f := open(t)
	photos := f.photos(3)
	small, large := f.worker("small"), f.worker("large")
	first := f.add(order())
	second := f.add(order(func(order *queue.Order) { order.Name, order.Details = "With texts", []string{"text", "caption"} }))
	batch := f.next(small, first, 1)
	f.same("a photo that another entry has", len(f.next(small, second, 8).Photos), 2)
	f.wait(11)
	f.same("the answer", f.handIn(small, batch.Claim, says(1, "A garden")), "[stored]")
	nothing := ""
	for _, task := range f.next(small, second, 8).Photos {
		want := "[caption text]"
		if task.Photo.ID == batch.Photos[0].Photo.ID {
			want = "[text]"
		}
		f.same("details of "+task.Photo.Name, task.Details, want)
		claim := f.query(`SELECT claim_id::text FROM carlina.queue_photos WHERE entry_id = $1::uuid AND asset_id = $2::uuid`, second, task.Photo.ID)
		f.same("an answer without the text", f.handIn(small, claim, says(task.Number, "A house")), `[refused: "text" is missing]`)
		f.same("an answer", f.handIn(small, claim, queue.Answer{Number: task.Number, Caption: &task.Photo.Name, Text: &nothing}), "[stored]")
	}
	f.same("the caption stays", f.caption(batch.Photos[0].Photo.ID), "small: A garden")
	f.same("the first entry is finished, too", f.counts(first), "finished 3: 3 done, 0 skipped, 0 failed")

	forecast, err := f.queue.Forecast(t.Context(), f.UserID, order())
	f.must(err)
	f.same("photos that have a caption", fmt.Sprint(forecast.Photos, forecast.Finished, len(forecast.Samples)), "3 3 0")
	better := order(func(order *queue.Order) {
		order.Again, order.Selection = true, json.RawMessage(`{"described":{"model":"small"}}`)
	})
	forecast, err = f.queue.Forecast(t.Context(), f.UserID, better)
	f.must(err)
	f.same("photos of a weak model", fmt.Sprint(forecast.Photos, forecast.Finished, len(forecast.Samples)), "3 0 3")
	again := f.add(better)
	batch = f.next(large, again, 8)
	for _, task := range batch.Photos {
		f.handIn(large, batch.Claim, says(task.Number, "Better"))
	}
	f.same("the better caption", f.caption(photos[0]), "large: Better")
	f.must(f.queue.Remove(t.Context(), f.owner, again, true))
	f.same("the caption before", f.caption(photos[0])[:7], "small: ")

	// The first entry had counted on the captions of the second one.
	f.must(f.queue.Remove(t.Context(), f.owner, second, true))
	f.same("photos without a caption", f.counts(first), "waiting 3: 1 done, 0 skipped, 0 failed")
	f.same("entries", f.query(`SELECT count(*)::text FROM carlina.queue_entries`), "1")
}

func TestATrialComesFirst(t *testing.T) {
	f := open(t)
	photos := f.photos(40)
	trial := 4
	id := f.add(order(func(order *queue.Order) { order.Trial = &trial; order.Condition = "photos with a cat" }))
	worker := f.worker("model")
	batch := f.next(worker, "", 8)
	var places []int
	for _, task := range batch.Photos {
		places = append(places, slices.Index(photos, task.Photo.ID))
	}
	f.same("the photos of the trial", places, "[9 19 29 39]")
	f.same("answers", f.handIn(worker, batch.Claim, says(1, "A cat"), queue.Answer{Number: 2, Skip: "a dog"}, says(3, "A cat"), says(4, "A cat")),
		"[stored skipped stored stored]")
	if later := f.next(worker, "", 8); len(later.Photos) > 0 || later.Later != nil {
		t.Errorf("after the trial there is %+v", later)
	}
	f.same("the entry", f.counts(id), "waiting 40: 3 done, 1 skipped, 0 failed")
	if left := f.entry(id).MinutesLeft; left != nil {
		t.Errorf("the trial is over and has %d minutes left", *left)
	}
	// Somebody describes a photo elsewhere. The trial has as many photos as before.
	helper := queue.Worker{Actor: queue.Actor(f.SignIn(t, f.AddMember(t, "helper", "contributor"))), Model: "other"}
	forecast, err := f.queue.Forecast(t.Context(), helper.UserID, order())
	f.must(err)
	_, err = f.queue.Add(t.Context(), helper.Actor, order(), forecast.Photos)
	f.must(err)
	elsewhere := f.next(helper, "", 1)
	f.same("the photo elsewhere", elsewhere.Photos[0].Photo.ID == photos[0], true)
	f.same("an answer elsewhere", f.handIn(helper, elsewhere.Claim, says(1, "A cat")), "[stored]")
	f.same("the entry with its trial", f.counts(id), "waiting 40: 3 done, 1 skipped, 0 failed")
	skipped, err := f.queue.Results(t.Context(), f.UserID, id, "skipped", "")
	f.must(err)
	f.same("the photo without a cat", fmt.Sprintf("%d %s %t", len(skipped.Photos), skipped.Photos[0].Reason, skipped.Photos[0].Photo.ID == photos[19]), "1 a dog true")
	f.must(f.queue.Change(t.Context(), f.owner, id, queue.Change{GoOn: true}))
	f.same("the entry afterwards", f.counts(id), "waiting 40: 3 done, 1 skipped, 0 failed")
	f.same("the next photos, without the one from elsewhere", len(f.next(worker, "", 8).Photos), 7)
	f.same("the entry with it", f.counts(id), "running 40: 4 done, 1 skipped, 0 failed")
	if left := f.entry(id).MinutesLeft; left == nil || *left != 9 {
		t.Errorf("minutes left: %v", left)
	}
}

func TestEntriesHaveAnOrder(t *testing.T) {
	f := open(t)
	f.photos(1)
	ids := map[string]string{}
	for _, name := range []string{"one", "two", "three"} {
		ids[name] = f.add(order(func(order *queue.Order) { order.Name = name }))
	}
	worker := f.worker("model")
	check := func(want string) {
		t.Helper()
		entries, err := f.queue.Entries(t.Context(), f.UserID)
		f.must(err)
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name)
		}
		f.same("the order", strings.Join(names, " "), want)
		batch := f.next(worker, "", 1)
		f.same("the entry that is worked on", batch.Entry == entries[0].ID, true)
		_, err = f.queue.Keep(t.Context(), worker, batch.Claim, 0)
		f.must(err)
	}
	check("one two three")
	f.must(f.queue.Change(t.Context(), f.owner, ids["three"], queue.Change{Place: "first"}))
	check("three one two")
	f.must(f.queue.Change(t.Context(), f.owner, ids["one"], queue.Change{Place: "last"}))
	check("three two one")

	name, instructions := " Holidays ", "Say which season it is."
	f.must(f.queue.Change(t.Context(), f.owner, ids["three"], queue.Change{Name: &name, Instructions: &instructions}))
	check("Holidays two one")
	if batch := f.next(worker, "", 1); !strings.Contains(batch.Instructions, instructions) {
		t.Errorf("the instructions are not the new ones:\n%s", batch.Instructions)
	}
	var problem photolist.InputError
	if err := f.queue.Change(t.Context(), f.owner, ids["one"], queue.Change{Place: "middle"}); !errors.As(err, &problem) {
		t.Errorf("a place that does not exist: %v", err)
	}
}

func TestALiveEntryFindsNewPhotos(t *testing.T) {
	f := open(t)
	photos := f.photos(2)
	trial := 2
	id := f.add(order(func(order *queue.Order) { order.Live, order.Trial = true, &trial }))
	if f.entry(id).Trial != nil {
		t.Error("a trial of all photos, which holds back those that come later")
	}
	worker := f.worker("model")
	batch := f.next(worker, id, 8)
	f.handIn(worker, batch.Claim, says(1, "One"), says(2, "Two"))
	added := f.photos(1)[0]
	f.must(f.queue.LookForPhotos(t.Context()))
	f.same("too early", f.counts(id), "finished 2: 2 done, 0 skipped, 0 failed")
	f.wait(10)
	f.AddPreview(t, f.ReplaceOriginal(t, photos[0], testsupport.Original{Name: "newer.jpg"}), "medium")
	f.must(f.queue.LookForPhotos(t.Context()))
	f.same("a new photo, and a new version", f.counts(id), "waiting 3: 1 done, 0 skipped, 0 failed")
	batch = f.next(worker, id, 8)
	f.same("both", len(batch.Photos), 2)
	f.wait(10)
	f.must(f.queue.LookForPhotos(t.Context()))
	f.same("photos that are in the queue already", f.entry(id).Photos, 3)
	f.handIn(worker, batch.Claim, says(1, "One"), says(2, "Two"))
	f.same("the new photo", f.caption(added)[:7], "model: ")
}

func TestPicturesAreMadeForTheQueue(t *testing.T) {
	f := open(t)
	photos := f.photos(2)
	id := f.add(order(func(order *queue.Order) { order.Size = "large" }))
	worker := f.worker("model")
	batch := f.next(worker, id, 8)
	if len(batch.Photos) > 0 || batch.Later == nil {
		t.Fatalf("photos without a large picture: %+v", batch)
	}
	f.same("jobs", f.query(`SELECT count(*)::text FROM carlina.jobs WHERE idempotency_key LIKE 'preview:%' AND payload @> '{"large":true}' AND priority = 150`), "2")
	f.AddPreview(t, testsupport.Photo{AssetID: photos[0], RevisionID: f.query(`SELECT current_revision_id::text FROM carlina.assets WHERE asset_id = $1::uuid`, photos[0])}, "large")
	testsupport.Exec(t, f.pool, `
		UPDATE carlina.jobs SET state = 'dead', finished_at = now() + interval '1 minute', failure_count = max_attempts, last_error_code = 'broken', last_error_message = 'broken'
		WHERE idempotency_key = 'preview:' || $1`, photos[1])
	f.wait(1)
	f.same("the photo that has one now", f.next(worker, id, 8).Photos[0].Photo.ID == photos[0], true)
	f.same("the other one", f.query(`SELECT concat(state, ' ', reason) FROM carlina.queue_photos WHERE asset_id = $1::uuid`, photos[1]), "failed no_picture")
}

func TestAnEntrySaysWhoWorksOnIt(t *testing.T) {
	f := open(t)
	f.photos(6)
	entry := f.add(order())
	itself := f.itself()
	kitchen := queue.Worker{Actor: queue.Actor(f.ConnectProgram(t, f.UserID, "Kitchen")), Model: "flash"}
	batch := f.next(kitchen, "", 4)
	working := func() string {
		t.Helper()
		one, err := f.queue.Entry(t.Context(), f.UserID, entry)
		f.must(err)
		return fmt.Sprintf("%+v", one.Working)
	}
	f.same("a program", working(), "[{Model:flash Program:Kitchen Photos:4}]")
	f.must(f.queue.GiveBack(t.Context(), kitchen, batch.Claim, 5, 2, 3))
	f.same("a program that has given two photos back", working(), "[{Model:flash Program:Kitchen Photos:2}]")
	f.same("the others", f.query(`SELECT string_agg(concat(number, ' ', state, ' ', not_before > now()), ', ' ORDER BY number) FROM carlina.queue_photos WHERE number IS NOT NULL`),
		"1 claimed f, 2 waiting t, 3 waiting t, 4 claimed f")
	f.must(f.queue.Change(t.Context(), f.owner, entry, queue.Change{Writer: &queue.Writer{Provider: "home", Model: "small"}}))
	f.allow(true, false)
	f.next(itself, entry, 1)
	f.same("the gallery itself", working(), "[{Model:flash Program:Kitchen Photos:2} {Model:small Program: Photos:1}]")
}

func TestLargePicturesComeInSmallBatches(t *testing.T) {
	f := open(t)
	for range 3 {
		f.AddPreview(t, f.AddPhoto(t, testsupport.Original{}), "large")
	}
	f.add(order(func(order *queue.Order) { order.Size = "large" }))
	f.same("photos", len(f.next(f.worker("flash"), "", 8).Photos), queue.MaximumLarge)
}

func TestAClaimKnowsItsModel(t *testing.T) {
	f := open(t)
	f.photos(2)
	entry := f.add(order())
	batch := f.next(f.worker("flash"), "", 2)
	stranger := queue.Worker{Actor: queue.Actor(f.SignIn(t, f.AddMember(t, "helper", "contributor")))}
	claimed := func(worker queue.Worker) string {
		t.Helper()
		entry, model, err := f.queue.Claimed(t.Context(), worker, batch.Claim)
		f.must(err)
		return entry + " " + model
	}
	f.same("a claim", claimed(f.worker("")), entry+" flash")
	f.same("a claim of somebody else", claimed(stranger), " ")
	f.handIn(f.worker(""), batch.Claim, says(1, "A cat"), says(2, "A cat"))
	f.same("a claim that is over", claimed(f.worker("")), entry+" flash")
}
