//go:build integration

package queue_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

var digest = strings.Repeat("a", 64)

// itself returns the gallery as a worker, with a provider called "home".
func (f *fixture) itself() queue.Worker {
	f.Helper()
	testsupport.Exec(f, f.pool, `
		INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, requires_disclosure, state)
		VALUES ('home', 'openai_compatible', 'At home', $1, TRUE, 'active')`, digest)
	return queue.Worker{Actor: queue.Actor{UserID: f.UserID}, Provider: "home", Model: "small"}
}

// allow lets the provider have photos of the library: the uploaded ones, and those of the
// folder on the server.
func (f *fixture) allow(uploaded, folder bool) {
	f.Helper()
	sources := []string{}
	if folder {
		sources = append(sources, f.query(`SELECT source_binding_id::text FROM carlina.source_bindings`))
	}
	f.must(consents.New(f.pool).Give(f.Context(), consents.Actor{UserID: f.UserID, SessionID: f.owner.SessionID, RequestID: "test"}, f.LibraryID, "home", uploaded, sources))
}

func atHome(order *queue.Order) { order.Writer = queue.Writer{Provider: "home", Model: "small"} }

func TestTheGalleryDescribesPhotosItself(t *testing.T) {
	f := open(t)
	photos := f.photos(2)
	itself := f.itself()
	id := f.add(order(atHome))
	f.same("photos for a program", len(f.next(f.worker("small"), "", 1).Photos), 0)
	f.same("photos without a consent", len(f.next(itself, "", 1).Photos), 0)
	entry := f.entry(id)
	if entry.Problem == nil || entry.Problem.Code != queue.ProblemNotAllowed || time.Since(entry.Problem.Since) > time.Minute {
		t.Errorf("problem = %+v", entry.Problem)
	}
	f.allow(true, false)
	f.same("photos during the rest", len(f.next(itself, "", 1).Photos), 0)
	f.must(f.queue.TryAgain(t.Context(), "home"))
	batch := f.next(itself, "", 1)
	if entry := f.entry(id); entry.Problem != nil {
		t.Errorf("problem with a consent = %+v", entry.Problem)
	}
	f.same("the answer", f.handIn(itself, batch.Claim, says(1, "A garden")), "[stored]")
	f.same("the caption", f.caption(photos[0]), "small: A garden")
	batch = f.next(itself, "", 1)
	entry = f.entry(id)
	f.same("who works", fmt.Sprintf("%s %v %v", entry.State, entry.Working, entry.Writer), "running [{small  1}] {home small}")
	f.must(f.queue.Change(t.Context(), f.owner, id, queue.Change{Writer: &queue.Writer{}}))
	f.same("an answer after the change", f.handIn(itself, batch.Claim, says(1, "A house")), "[stored]")
	f.same("the entry", f.counts(id), "finished 2: 2 done, 0 skipped, 0 failed")
}

func TestTheQueueOfASwitchedOffAccountWaits(t *testing.T) {
	f := open(t)
	f.photos(1)
	itself := f.itself()
	f.allow(true, false)
	id := f.add(order(atHome))
	jobs := func(state string) int {
		testsupport.Exec(t, f.pool, `UPDATE carlina.users SET state = $2, disabled_at = CASE $2 WHEN 'disabled' THEN now() END WHERE user_id = $1::uuid`, f.UserID, state)
		jobs, err := f.queue.Jobs(t.Context())
		f.must(err)
		return len(jobs)
	}
	f.same("work while the account is off", jobs("disabled"), 0)
	// The gallery had looked for work before that.
	f.same("photos while the account is off", len(f.next(itself, "", 1).Photos), 0)
	f.same("work afterwards", jobs("active"), 1)
	f.same("the entry", f.counts(id), "waiting 1: 0 done, 0 skipped, 0 failed")

	batch := f.next(itself, "", 1)
	jobs("disabled")
	f.same("an answer while the account is off", f.handIn(itself, batch.Claim, says(1, "A garden")), "["+queue.Again+"]")
	f.same("the entry after it", f.counts(id), "waiting 1: 0 done, 0 skipped, 0 failed")
	jobs("active")
	batch = f.next(itself, "", 1)
	f.same("an answer afterwards", f.handIn(itself, batch.Claim, says(1, "A garden")), "["+queue.Stored+"]")
}

func TestAPauseEndsAProblem(t *testing.T) {
	f := open(t)
	f.photos(1)
	itself := f.itself()
	f.allow(true, false)
	id := f.add(order(atHome))
	jobs := func() string {
		jobs, err := f.queue.Jobs(t.Context())
		f.must(err)
		for index := range jobs {
			f.same("the person", jobs[index].UserID, f.UserID)
			jobs[index].UserID = ""
		}
		return fmt.Sprint(jobs)
	}
	f.same("jobs", jobs(), "[{ {home small} false}]")
	writer := queue.Writer{Provider: "home", Model: "small"}
	f.must(f.queue.Rest(t.Context(), writer, queue.ProblemLimit))
	f.same("jobs during the rest", jobs(), "[]")
	f.same("photos during the rest", len(f.next(itself, "", 1).Photos), 0)
	f.wait(2)
	f.same("jobs after the rest", jobs(), "[{ {home small} true}]")

	f.must(f.queue.Change(t.Context(), f.owner, id, queue.Change{Paused: new(true)}))
	if entry := f.entry(id); entry.State != "paused" || entry.Problem != nil {
		t.Errorf("paused with %+v", entry.Problem)
	}
	f.same("jobs during the pause", jobs(), "[]")
	f.must(f.queue.Change(t.Context(), f.owner, id, queue.Change{Paused: new(false)}))
	f.same("jobs after the pause", jobs(), "[{ {home small} false}]")

	// The gallery does not need to look again and again when nothing is left.
	batch := f.next(itself, "", 1)
	f.same("jobs while all photos are with a model", jobs(), "[]")
	f.must(f.queue.GiveBack(t.Context(), itself, batch.Claim, 1))
	f.same("jobs before the photo may be tried again", jobs(), "[]")
	f.wait(1)
	f.same("jobs with a photo that has come back", jobs(), "[{ {home small} false}]")
	batch = f.next(itself, "", 1)
	f.wait(11)
	f.same("jobs after a claim has run out", jobs(), "[{ {home small} false}]")
	f.same("the entry", f.counts(id), "waiting 1: 0 done, 0 skipped, 0 failed")
}

// Somebody orders more from a model that is in trouble. One photo shows whether that is
// over. If not, the new entry waits as long as the others.
func TestANewEntryOfAModelInTrouble(t *testing.T) {
	f := open(t)
	f.photos(3)
	itself := f.itself()
	f.allow(true, false)
	f.add(order(atHome))
	writer := queue.Writer{Provider: "home", Model: "small"}
	f.must(f.queue.Rest(t.Context(), writer, queue.ProblemLimit))
	f.wait(20)
	f.must(f.queue.Rest(t.Context(), writer, queue.ProblemLimit))
	f.add(order(atHome))
	jobs, err := f.queue.Jobs(t.Context())
	f.must(err)
	if len(jobs) != 1 || !jobs[0].Trying {
		t.Errorf("jobs with a new entry = %+v", jobs)
	}
	f.must(f.queue.GiveBack(t.Context(), itself, f.next(itself, "", 1).Claim, 0))
	f.must(f.queue.Rest(t.Context(), writer, queue.ProblemLimit))
	f.same("the rests in minutes", f.query(`SELECT string_agg(round(EXTRACT(epoch FROM rests_until - now()) / 60)::text, ' ') FROM carlina.queue_entries`), "20 20")
	f.same("problems", f.query(`SELECT count(DISTINCT problem_since)::text FROM carlina.queue_entries`), "1")
	f.must(f.queue.Works(t.Context(), writer))
	jobs, err = f.queue.Jobs(t.Context())
	f.must(err)
	if len(jobs) != 1 || jobs[0].Trying {
		t.Errorf("jobs when it works again = %+v", jobs)
	}
}

func TestAModelMayHaveALongName(t *testing.T) {
	f := open(t)
	f.photos(1)
	itself := f.itself()
	f.allow(true, false)
	itself.Model = strings.Repeat("m", providers.MaximumModelNameLength)
	f.add(order(func(order *queue.Order) { order.Writer = queue.Writer{Provider: "home", Model: itself.Model} }))
	f.same("photos for it", len(f.next(itself, "", 1).Photos), 1)
}

// Between the claim and the moment at which the picture leaves the house, everything can
// change.
func TestAPictureIsOnlySentIfItStillMayBe(t *testing.T) {
	f := open(t)
	itself := f.itself()
	photo := f.AddFolderPhoto(t, testsupport.Original{SHA256: fmt.Sprintf("%064d", 1), Bytes: 10, Width: 10, Height: 10})
	preview := f.AddPreview(t, photo, "medium")
	f.allow(true, true)
	id := f.add(order(atHome))
	var claim string
	picture := func(digest string) string {
		file, err := f.queue.Picture(t.Context(), itself, digest, claim)
		if errors.Is(err, queue.ErrWithdrawn) {
			return "withdrawn"
		}
		f.must(err)
		return strings.ReplaceAll(file.ID, preview, "sent")
	}
	for _, change := range []struct {
		name     string
		do, undo func()
	}{
		{"the end of the consent", func() { f.allow(true, false) }, func() { f.allow(true, true) }},
		{"another key", func() {
			testsupport.Exec(t, f.pool, `UPDATE carlina.embedding_provider_profiles SET config_digest = repeat('b', 64)`)
		}, func() {
			testsupport.Exec(t, f.pool, `UPDATE carlina.embedding_provider_profiles SET config_digest = repeat('a', 64)`)
		}},
		{"the trash", func() { f.SetTrashed(t, photo.AssetID, true) }, func() { f.SetTrashed(t, photo.AssetID, false) }},
		{"other folder rules", func() {
			f.rules(source.SelectionDefinition{Name: "AI", DefaultAction: source.SelectionExclude, CaseMode: source.SelectionCaseSensitive, Rules: []source.SelectionRule{}})
		}, func() {
			f.rules(source.SelectionDefinition{Name: "AI", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive, Rules: []source.SelectionRule{}})
			f.allow(true, true)
		}},
		{"the time", func() { f.wait(11) }, func() { f.wait(-11) }},
		{"another picture", func() { testsupport.Exec(t, f.pool, `DELETE FROM carlina.previews`) }, func() { preview = f.AddPreview(t, photo, "medium") }},
		{"the end of the entry", func() { f.must(f.queue.Remove(t.Context(), f.owner, id, true)) }, nil},
	} {
		if claim == "" {
			claim = f.next(itself, "", 1).Claim
		}
		f.same("before "+change.name, picture(digest), "sent")
		change.do()
		f.same("after "+change.name, picture(digest), "withdrawn")
		if change.undo != nil {
			change.undo()
		}
	}
	claim = "" // the provider itself has changed for the caller
	f.add(order(atHome))
	claim = f.next(itself, "", 1).Claim
	f.same("with the key of before", picture(strings.Repeat("c", 64)), "withdrawn")
	f.same("with the right key", picture(digest), "sent")
}

func TestAQuestionSaysWhatToAnswer(t *testing.T) {
	f := open(t)
	f.photos(1)
	itself := f.itself()
	f.allow(true, false)
	f.add(order(atHome, func(order *queue.Order) {
		order.Details = []string{"caption", "tags"}
		order.Condition = "photos with a dog"
		order.Instructions = "Be brief."
	}))
	batch := f.next(itself, "", 1)
	batch.Tags = []string{"Dog", "Sea"}
	batch.Photos[0].Facts = []string{"Taken: 2026-05-01"}
	words, form := batch.Question(batch.Photos[0])
	f.same("the form", string(form), `{"type":"object","properties":{"skip":{"type":"string"},"caption":{"type":"string"},`+
		`"tags":{"type":"array","items":{"type":"string"}}},"required":["skip","caption","tags"],"additionalProperties":false}`)
	lines := strings.Split(words, "\n")
	for _, line := range []string{"Be brief.", "The list of tags:", "Dog", "Sea", "This photo needs: caption, tags.", "Taken: 2026-05-01", `Leave "skip" empty if the photo is wanted.`} {
		if !slices.Contains(lines, line) {
			t.Errorf("%q is not in the question:\n%s", line, words)
		}
	}
	if !strings.Contains(words, "photos with a dog") {
		t.Errorf("the condition is not in the question:\n%s", words)
	}
	batch.Photos[0].Details = []string{"caption"}
	if words, _ := batch.Question(batch.Photos[0]); strings.Contains(words, "Sea") {
		t.Error("a photo that needs no tags gets the list of them")
	}
}
