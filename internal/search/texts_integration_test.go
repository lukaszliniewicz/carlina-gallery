//go:build integration

package search

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// testEmbedder turns every text into the vector that all test photos have.
type testEmbedder struct{ calls int }

func (embedder *testEmbedder) EmbedText(_ context.Context, space Space, _ string) ([]float32, error) {
	embedder.calls++
	return testVector(space), nil
}

// some are texts that belong to no album.
func some(texts ...string) (wanted []photolist.Text) {
	for _, text := range texts {
		wanted = append(wanted, photolist.Text{Text: text})
	}
	return wanted
}

func (f *searchFixture) texts(embedder TextEmbedder, perMinute int) *Texts {
	return NewTexts(f.pool, embedder, perMinute, 1, slog.New(slog.DiscardHandler))
}

func TestTheModelIsAskedOnceForEachText(t *testing.T) {
	f := newSearchFixture(t, false)
	embedder := &testEmbedder{}
	texts := f.texts(embedder, 3)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	texts.now = func() time.Time { return now }
	ask := func(userID string, wanted ...string) {
		t.Helper()
		if err := texts.Ask(t.Context(), userID, f.space.ID, some(wanted...)); err != nil {
			t.Fatal(err)
		}
	}
	vector := func(userID, text string) string {
		t.Helper()
		vector, err := texts.Vector(userID, f.space.ID, text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
		}
		return vector
	}
	if vector(f.UserID, "boats") != "" {
		t.Error("nobody has asked for this text")
	}
	ask(f.UserID, "boats", "cats", "boats")
	ask(f.nextcloud.SourceOwnerID, "boats")
	if vector(f.UserID, "boats") == "" || vector(f.nextcloud.SourceOwnerID, "cats") == "" || embedder.calls != 2 {
		t.Errorf("the model was asked %d times", embedder.calls)
	}

	// Each person has a limit for new texts.
	ask(f.UserID, "dogs", "horses")
	if _, err := texts.Vector(f.UserID, f.space.ID, "horses"); err == nil || embedder.calls != 3 {
		t.Errorf("after the limit: %v, %d calls", err, embedder.calls)
	}
	if vector(f.UserID, "dogs") == "" || vector(f.nextcloud.SourceOwnerID, "horses") != "" {
		t.Error("the limit is about others, too")
	}
	now = now.Add(time.Minute)
	ask(f.UserID, "horses")
	if vector(f.UserID, "horses") == "" {
		t.Error("the limit has no end")
	}

	// Another model gets nothing, and neither does the model for an administrator
	// who is no member, or for a library without search.
	if err := texts.Ask(t.Context(), f.UserID, "another model", some("birds")); err != nil {
		t.Error(err)
	}
	admin := f.member(t, "admin", "")
	f.exec(t, `UPDATE carlina.users SET system_role = 'admin' WHERE user_id = $1::uuid`, admin)
	ask(admin, "birds")
	if err := f.repository.SetLibrary(t.Context(), f.actor(t, f.UserID), f.LibraryID, false); err != nil {
		t.Fatal(err)
	}
	ask(f.UserID, "birds")
	if embedder.calls != 4 {
		t.Errorf("the model was asked %d times", embedder.calls)
	}
}

// busyEmbedder answers when somebody lets it.
type busyEmbedder struct {
	mutex   sync.Mutex
	asked   []string
	started chan string
	answer  chan struct{}
}

func (embedder *busyEmbedder) EmbedText(ctx context.Context, space Space, text string) ([]float32, error) {
	embedder.mutex.Lock()
	embedder.asked = append(embedder.asked, text)
	embedder.mutex.Unlock()
	embedder.started <- text
	select {
	case <-embedder.answer:
		return testVector(space), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The lists of a page ask at the same time. The model has room for one text, and
// everybody else has to wait.
func TestTextsThatWaitForTheModel(t *testing.T) {
	f := newSearchFixture(t, false)
	other := f.nextcloud.SourceOwnerID
	for _, test := range []struct {
		what    string
		waiting []string
		cancel  bool
		during  func()
		asked   []string
	}{
		{what: "the same text is asked for once", waiting: []string{"boats", "boats"}, asked: []string{"boats"}},
		{what: "somebody else goes on when the first one has gone away", waiting: []string{"boats"}, cancel: true, asked: []string{"boats", "boats"}},
		{what: "nobody gets past the limit by waiting", waiting: []string{"cats", "dogs"}, asked: []string{"boats", "one of them"}},
		{what: "a library that is not searched any more", waiting: []string{"cats"}, during: func() {
			f.exec(t, `UPDATE carlina.library_search SET enabled = FALSE`)
		}, asked: []string{"boats"}},
	} {
		t.Run(test.what, func(t *testing.T) {
			f.exec(t, `UPDATE carlina.library_search SET enabled = TRUE`)
			embedder := &busyEmbedder{started: make(chan string, 9), answer: make(chan struct{})}
			texts := f.texts(embedder, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var group sync.WaitGroup
			group.Go(func() {
				if err := texts.Ask(ctx, other, f.space.ID, some("boats")); err != nil && !test.cancel {
					t.Error(err)
				}
			})
			<-embedder.started
			for _, text := range test.waiting {
				group.Go(func() {
					if err := texts.Ask(t.Context(), f.UserID, f.space.ID, some(text)); err != nil {
						t.Error(err)
					}
				})
			}
			time.Sleep(200 * time.Millisecond) // until all of them wait
			if test.during != nil {
				test.during()
			}
			if test.cancel {
				cancel()
				<-embedder.started
			}
			close(embedder.answer)
			group.Wait()
			if len(embedder.asked) != len(test.asked) {
				t.Errorf("the model was asked for %q, want %q", embedder.asked, test.asked)
			}
			if vector, err := texts.Vector(other, f.space.ID, "boats"); vector == "" || err != nil {
				t.Errorf("boats: %q, %v", vector, err)
			}
		})
	}
}

// Another library of the same person can let the model have texts, but not those of
// this one.
func TestTheTextOfAnAlbumNeedsItsOwnLibrary(t *testing.T) {
	f := newSearchFixture(t, false)
	embedder := &testEmbedder{}
	texts := f.texts(embedder, 100)
	for library, calls := range map[string]int{f.LibraryID: 1, "another library": 0} {
		before := embedder.calls
		if err := texts.Ask(t.Context(), f.UserID, f.space.ID, []photolist.Text{{Text: "for " + library, Library: library}}); err != nil || embedder.calls-before != calls {
			t.Errorf("%s: %v, %d calls, want %d", library, err, embedder.calls-before, calls)
		}
	}
}

type silentEmbedder struct {
	calls int
	// answer waits for the end of the context if it is nil.
	answer error
}

func (embedder *silentEmbedder) EmbedText(ctx context.Context, _ Space, _ string) ([]float32, error) {
	embedder.calls++
	if embedder.answer != nil {
		return nil, embedder.answer
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAModelThatDoesNotAnswerHasAPause(t *testing.T) {
	f := newSearchFixture(t, false)
	embedder := &silentEmbedder{answer: errors.New("no connection")}
	texts := f.texts(embedder, 100)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	texts.now = func() time.Time { return now }
	for range 2 {
		if err := texts.Ask(t.Context(), f.UserID, f.space.ID, some("boats", "cats")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := texts.Vector(f.UserID, f.space.ID, "boats"); err != photolist.ErrNoAnswer || embedder.calls != 1 {
		t.Errorf("%v after %d calls", err, embedder.calls)
	}
	now = now.Add(silentTime)
	if vector, err := texts.Vector(f.UserID, f.space.ID, "boats"); vector != "" || err != nil {
		t.Errorf("after the pause: %q, %v", vector, err)
	}

	// Somebody who has gone away says nothing about the model.
	embedder.answer = nil
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := texts.Ask(ctx, f.UserID, f.space.ID, some("boats")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("gone away: %v", err)
	}
	if _, err := texts.Vector(f.UserID, f.space.ID, "boats"); err != nil || embedder.calls != 2 {
		t.Errorf("then: %v, %d calls", err, embedder.calls)
	}
}

func TestAnExternalModelGetsNoTextWithoutApproval(t *testing.T) {
	f := newSearchFixture(t, true)
	embedder := &testEmbedder{}
	texts := f.texts(embedder, 100)
	uploaded := func(allowed bool) {
		if err := f.repository.Allow(t.Context(), f.actor(t, f.UserID), f.LibraryID, f.space.ID, allowed, []string{}); err != nil {
			t.Fatal(err)
		}
	}
	role := func(name string) {
		f.exec(t, `UPDATE carlina.library_memberships SET role = $2 WHERE user_id = $1::uuid`, f.nextcloud.SourceOwnerID, name)
	}
	for _, step := range []struct {
		what    string
		do      func()
		allowed bool
	}{
		{"without approval", func() {}, false},
		{"with approval", func() { f.allow(t, f.space) }, true},
		{"for the Nextcloud of a manager alone", func() { uploaded(false) }, true},
		{"after other folders were chosen in it", func() { f.changeSource(t, "folders") }, true},
		{"by somebody who does not run the library any more", func() { role("contributor") }, false},
		{"by the manager again", func() { role("manager") }, true},
		{"for another address or key", func() { f.exec(t, `UPDATE carlina.consents SET provider_config_digest = repeat('0', 64)`) }, false},
	} {
		step.do()
		transaction, err := f.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_, libraries, err := texts.Libraries(t.Context(), transaction, f.UserID)
		_ = transaction.Rollback(t.Context())
		if allowed := slices.Contains(libraries, f.LibraryID); err != nil || allowed != step.allowed {
			t.Errorf("%s: %v, %v", step.what, libraries, err)
		}
		before := embedder.calls
		if err := texts.Ask(t.Context(), f.UserID, f.space.ID, some(step.what)); err != nil || (embedder.calls > before) != step.allowed {
			t.Errorf("%s: %v, %d calls", step.what, err, embedder.calls-before)
		}
	}
}
