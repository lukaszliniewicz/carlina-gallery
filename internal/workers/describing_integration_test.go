//go:build integration

package workers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourcemutation"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// describingFixture is a gallery with photos in the queue and an AI service at home, which
// does what the test wants.
type describingFixture struct {
	*previewFixture
	*testing.T
	entries  *queue.Service
	worker   *DescribingWorker
	registry *providers.Registry
	log      lockedBuffer
	sessions map[string]testsupport.Session

	mutex sync.Mutex
	mood  func(testsupport.ChatRequest) (int, string)
	asked int
}

type lockedBuffer struct {
	mutex sync.Mutex
	bytes.Buffer
}

func (buffer *lockedBuffer) Write(text []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.Buffer.Write(text)
}

func (f *describingFixture) Registry(context.Context) (*providers.Registry, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	return f.registry, nil
}

func newDescribingFixture(t *testing.T) *describingFixture {
	t.Helper()
	f := &describingFixture{T: t, previewFixture: newPreviewFixture(t), registry: providers.NewRegistry(), mood: wellBehaved, sessions: map[string]testsupport.Session{}}
	address := testsupport.NewChatServer(t, func(asked testsupport.ChatRequest) (int, string) {
		f.mutex.Lock()
		f.asked++
		mood := f.mood
		f.mutex.Unlock()
		return mood(asked)
	})
	f.must(f.registry.Add(providers.ProviderConfig{
		Key: "home", Kind: search.ProviderOpenAICompatible, DisplayName: "At home", Endpoint: address, RequestTimeout: "1s",
		Describes: &providers.DescribingModel{ID: "model", AtOnce: 2, Answers: "json_schema"},
	}, []byte("secret-key")))
	moves, err := sourcemutation.NewRepository(f.pool, f.queue)
	f.must(err)
	tagRepository, err := tags.NewRepository(f.pool)
	f.must(err)
	lists := photolist.New(f.pool)
	f.entries = queue.New(f.pool, lists, photochanges.New(f.pool, lists, moves, tagRepository, slog.New(slog.DiscardHandler)))
	testsupport.Exec(t, f.pool, `
		INSERT INTO carlina.embedding_provider_profiles (provider_key, kind, display_name, config_digest, requires_disclosure, state)
		VALUES ('home', 'openai_compatible', 'At home', $1, TRUE, 'active')`, f.registry.VisionProviders()[0].ConfigDigest)
	f.start()
	return f
}

// start is what happens when the gallery starts again.
func (f *describingFixture) start() {
	f.worker = NewDescribing(f.entries, f, f.previews, f.store, nil, slog.New(slog.NewTextHandler(&f.log, nil)))
}

func (f *describingFixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *describingFixture) session(userID string) testsupport.Session {
	f.Helper()
	if _, known := f.sessions[userID]; !known {
		f.sessions[userID] = f.SignIn(f, userID)
	}
	return f.sessions[userID]
}

func (f *describingFixture) allow(uploaded bool, sources ...string) {
	f.Helper()
	actor := consents.Actor{UserID: f.UserID, SessionID: f.session(f.UserID).SessionID, RequestID: "test"}
	f.must(consents.New(f.pool).Give(f.Context(), actor, f.LibraryID, "home", uploaded, append([]string{}, sources...)))
}

// picture gives a photo a preview of one shade, by which the model knows it.
func (f *describingFixture) picture(photo testsupport.Photo, number int) {
	f.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, 64, 64))
	draw.Draw(canvas, canvas.Bounds(), image.NewUniform(color.RGBA{uint8(number * 20), 100, 100, 255}), image.Point{}, draw.Src)
	var file bytes.Buffer
	f.must(jpeg.Encode(&file, canvas, nil))
	var id string
	f.in(f.T, func(tx pgx.Tx) (err error) {
		id, err = testsupport.InsertPreview(f.Context(), tx, photo.RevisionID, "medium", file.String())
		return err
	})
	testsupport.WritePreviewFile(f, f.root, id, file.String())
}

func (f *describingFixture) add(count int) []string {
	f.Helper()
	ids := make([]string, count)
	for number := range ids {
		photo := f.AddPhoto(f, testsupport.Original{Name: fmt.Sprintf("holiday-%d.jpg", number)})
		f.picture(photo, number)
		ids[number] = photo.AssetID
	}
	return ids
}

func (f *describingFixture) order(userID, detail string) string {
	f.Helper()
	order := queue.Order{Name: "All", Selection: json.RawMessage(`{}`), Details: []string{detail}, Language: "en", Size: "medium",
		Writer: queue.Writer{Provider: "home", Model: "model"}}
	forecast, err := f.entries.Forecast(f.Context(), userID, order)
	f.must(err)
	id, err := f.entries.Add(f.Context(), queue.Actor(f.session(userID)), order, forecast.Photos)
	f.must(err)
	return id
}

func (f *describingFixture) behave(mood func(testsupport.ChatRequest) (int, string)) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.mood = mood
}

// questions counts those since the last call.
func (f *describingFixture) questions() int {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	asked := f.asked
	f.asked = 0
	return asked
}

// number is that of the photo in a question.
func number(asked testsupport.ChatRequest) int {
	picture, err := jpeg.Decode(bytes.NewReader(asked.Picture))
	if err != nil {
		return -1
	}
	red, _, _, _ := picture.At(10, 10).RGBA()
	return (int(red>>8) + 10) / 20
}

func wellBehaved(asked testsupport.ChatRequest) (int, string) {
	if colour := asked.Colour(); colour != "" {
		return http.StatusOK, colour
	}
	if strings.Contains(asked.Words, "This photo needs: landmarks.") {
		return http.StatusOK, `{"landmarks": ["Tower"]}`
	}
	return http.StatusOK, fmt.Sprintf(`{"caption": "Family picture %d"}`, number(asked))
}

// once gives out photos as Run does, and waits for what becomes of them.
func (f *describingFixture) once() {
	f.Helper()
	f.must(f.worker.begin(f.Context()))
	for f.worker.busy[queue.Writer{Provider: "home", Model: "model"}] > 0 {
		f.worker.settle(f.Context(), <-f.worker.ended)
	}
}

func (f *describingFixture) wait(minutes int) {
	f.Helper()
	testsupport.Exec(f, f.pool, `
		WITH photos AS (
			UPDATE carlina.queue_photos SET not_before = not_before - $1 * interval '1 minute', claimed_until = claimed_until - $1 * interval '1 minute'
		)
		UPDATE carlina.queue_entries SET problem_since = problem_since - $1 * interval '1 minute', rests_until = rests_until - $1 * interval '1 minute'`, minutes)
}

func (f *describingFixture) query(sql string, arguments ...any) string {
	f.Helper()
	var text string
	f.must(f.pool.QueryRow(f.Context(), sql, arguments...).Scan(&text))
	return text
}

// state is how far an entry is, and its problem.
func (f *describingFixture) state(id string) string {
	f.Helper()
	entry, err := f.entries.Entry(f.Context(), f.UserID, id)
	f.must(err)
	text := fmt.Sprintf("%s %d/%d/%d of %d", entry.State, entry.Done, entry.Skipped, entry.Failed, entry.Photos)
	if entry.Problem != nil {
		text += " " + entry.Problem.Code
	}
	return text
}

func (f *describingFixture) expect(what, got, want string) {
	f.Helper()
	if got != want {
		f.Errorf("%s: %s, want %s", what, got, want)
	}
}

const strikes = `SELECT (sum(failures) + sum(lapses))::text FROM carlina.queue_photos`

// The service is in trouble for days, in every way that there is, and nobody looks after
// it. In the end each photo is described, but for one with which the model never gets on.
func TestAWeekNeedsNobody(t *testing.T) {
	f := newDescribingFixture(t)
	photos := f.add(6)
	const bad = 4
	f.allow(true)
	id := f.order(f.UserID, "caption")
	always := func(status int, says string) func(testsupport.ChatRequest) (int, string) {
		return func(testsupport.ChatRequest) (int, string) { return status, says }
	}
	for _, trouble := range []struct {
		name    string
		mood    func(testsupport.ChatRequest) (int, string)
		problem string
	}{
		{"429", always(http.StatusTooManyRequests, ""), "limit"},
		{"no money", always(http.StatusPaymentRequired, ""), "limit"},
		{"500", always(http.StatusInternalServerError, ""), "no_answer"},
		{"another key", always(http.StatusUnauthorized, ""), "refused"},
		{"half an answer", always(testsupport.ChatHalf, "Something about the family"), "no_answer"},
		{"nonsense", always(http.StatusOK, "Something about the family"), "refused"},
		{"no eyes", always(http.StatusOK, `{"failed": "I see no family"}`), "refused"},
		{"no wish", always(http.StatusOK, `{"skip": "I see no family"}`), "refused"},
		{"nothing", always(testsupport.ChatSilence, ""), "no_answer"},
	} {
		f.behave(trouble.mood)
		for hour := range 5 {
			f.once()
			f.expect(trouble.name, f.state(id), "waiting 0/0/0 of 6 "+trouble.problem)
			f.questions()
			f.once() // it rests
			if asked := f.questions(); asked != 0 {
				t.Errorf("%s: %d questions during the rest", trouble.name, asked)
			}
			if hour == 2 {
				f.start()
				// The gallery has died with a photo in its hands.
				batch, err := f.entries.Next(t.Context(), queue.Worker{Actor: queue.Actor{UserID: f.UserID}, Provider: "home", Model: "model"},
					queue.Wanted{Photos: 1, Minutes: 5})
				if err != nil || len(batch.Photos) != 0 {
					t.Errorf("%s: a photo during the rest: %+v, %v", trouble.name, batch, err)
				}
			}
			f.wait(60)
		}
	}
	f.expect("strikes for trouble of the service", f.query(strikes), "0")

	f.behave(func(asked testsupport.ChatRequest) (int, string) {
		if asked.Colour() == "" && number(asked) == bad {
			return http.StatusOK, "Something about the family"
		}
		return wellBehaved(asked)
	})
	batch, err := f.entries.Next(t.Context(), queue.Worker{Actor: queue.Actor{UserID: f.UserID}, Provider: "home", Model: "model"}, queue.Wanted{Photos: 1, Minutes: 5})
	if err != nil || len(batch.Photos) != 1 {
		t.Fatalf("a photo with which the gallery dies: %+v, %v", batch, err)
	}
	f.start()
	f.once()
	if state := f.state(id); strings.Contains(state, "no_answer") {
		t.Errorf("the problem is not over: %s", state)
	}
	for range 10 {
		f.wait(60)
		f.once()
	}
	f.expect("in the end", f.state(id), "finished 5/0/1 of 6")
	f.expect("the reason", f.query(`SELECT reason FROM carlina.queue_photos WHERE state = 'failed'`), queue.Unusable)
	for index, photo := range photos {
		want := fmt.Sprintf("Family picture %d", index)
		if index == bad {
			want = ""
		}
		f.expect("a caption", f.query(`SELECT COALESCE((SELECT text FROM carlina.photo_descriptions WHERE asset_id = $1::uuid AND shown), '')`, photo), want)
	}
	log := f.log.String()
	if !strings.Contains(log, "problem=limit") || !strings.Contains(log, "http_status=429") {
		t.Errorf("the log does not say what was wrong: %s", log)
	}
	for _, private := range append([]string{"amily", "holiday", "private", "secret-key", "127.0.0.1"}, photos...) {
		if strings.Contains(log, private) {
			t.Errorf("the log has %q", private)
		}
	}
}

func TestTheRestGrows(t *testing.T) {
	f := newDescribingFixture(t)
	f.add(1)
	f.allow(true)
	id := f.order(f.UserID, "caption")
	f.behave(func(testsupport.ChatRequest) (int, string) { return http.StatusTooManyRequests, "" })
	rest := func() string {
		return f.query(`SELECT round(EXTRACT(epoch FROM rests_until - now()) / 60)::text FROM carlina.queue_entries`)
	}
	for _, step := range []struct {
		wait int
		want string
	}{{0, "1"}, {2, "2"}, {8, "10"}, {60, "30"}, {600, "30"}} {
		f.wait(step.wait)
		f.once()
		f.expect(fmt.Sprintf("the rest after %d more minutes", step.wait), rest(), step.want)
	}
	// Somebody has changed the provider.
	f.behave(wellBehaved)
	f.once()
	f.expect("before", f.state(id), "waiting 0/0/0 of 1 limit")
	f.must(f.entries.TryAgain(t.Context(), "home"))
	f.once()
	f.expect("after", f.state(id), "finished 1/0/0 of 1")
}

// A model that never gives a usable answer must not go through the whole library.
func TestAModelThatOnlyFailsIsNotAskedAllTheTime(t *testing.T) {
	f := newDescribingFixture(t)
	f.add(12)
	f.allow(true)
	id := f.order(f.UserID, "caption")
	for name, answer := range map[string]string{"cannot see": `{"failed": "I see no picture"}`, "wrong": `{"title": "A garden"}`} {
		f.behave(func(asked testsupport.ChatRequest) (int, string) {
			if colour := asked.Colour(); colour != "" {
				return http.StatusOK, colour
			}
			return http.StatusOK, answer
		})
		f.questions()
		for range 20 {
			f.once()
		}
		if asked := f.questions(); asked > 12 {
			t.Errorf("%s: %d questions without a rest", name, asked)
		}
		f.expect(name, f.state(id), "waiting 0/0/0 of 12 refused")
		f.wait(60)
	}
}

// The model has done its work. That the photo has another file by now is not its fault.
func TestAPhotoChangesWhileAModelLooks(t *testing.T) {
	f := newDescribingFixture(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "holiday.jpg"})
	f.picture(photo, 1)
	f.allow(true)
	id := f.order(f.UserID, "caption")
	changed := make(chan error, 1)
	f.behave(func(asked testsupport.ChatRequest) (int, string) {
		if len(changed) == 0 {
			_, err := testsupport.InsertRevision(f.Context(), f.pool, photo.AssetID, testsupport.Original{Name: "holiday.jpg"})
			changed <- err
		}
		return wellBehaved(asked)
	})
	f.must(f.entries.Rest(t.Context(), queue.Writer{Provider: "home", Model: "model"}, queue.ProblemLimit))
	f.wait(1)
	f.once()
	f.must(<-changed)
	f.expect("the entry", f.state(id), "waiting 0/0/0 of 1 limit")
	f.expect("strikes", f.query(strikes), "0")
	f.expect("the rest", f.query(`SELECT (rests_until > now())::text FROM carlina.queue_entries`), "false")
}

// Somebody has repaired the provider while a question to it as it was before is still on
// its way.
func TestAnOldFailureSaysNothingAboutARepairedProvider(t *testing.T) {
	f := newDescribingFixture(t)
	f.add(1)
	f.allow(true)
	id := f.order(f.UserID, "caption")
	f.behave(func(testsupport.ChatRequest) (int, string) {
		f.mutex.Lock()
		defer f.mutex.Unlock()
		repaired := *f.registry
		f.registry = &repaired
		return http.StatusTooManyRequests, ""
	})
	f.once()
	f.expect("after the old failure", f.state(id), "waiting 0/0/0 of 1")
	f.behave(func(testsupport.ChatRequest) (int, string) { return http.StatusTooManyRequests, "" })
	f.once()
	f.expect("after a new one", f.state(id), "waiting 0/0/0 of 1 limit")
}

// The answer has taken nearly all of its time, and the check of the provider takes more.
func TestAPhotoStaysWithTheGalleryDuringTheCheck(t *testing.T) {
	f := newDescribingFixture(t)
	f.add(1)
	f.allow(true)
	f.order(f.UserID, "caption")
	kept := make(chan bool, 10)
	f.behave(func(asked testsupport.ChatRequest) (int, string) {
		if colour := asked.Colour(); colour != "" {
			var here bool
			if err := f.pool.QueryRow(f.Context(), `SELECT EXISTS (SELECT FROM carlina.queue_photos WHERE state = 'claimed' AND claimed_until > now())`).Scan(&here); err != nil {
				t.Error(err)
			}
			kept <- here
			return http.StatusOK, colour
		}
		if _, err := f.pool.Exec(f.Context(), `UPDATE carlina.queue_photos SET claimed_until = now()`); err != nil {
			t.Error(err)
		}
		return http.StatusOK, "Something about the family"
	})
	f.once()
	if len(kept) != 2 || !<-kept || !<-kept {
		t.Error("others can take the photo during the check")
	}
	f.expect("strikes", f.query(strikes), "1")
}

func TestPeopleTakeTurns(t *testing.T) {
	f := newDescribingFixture(t)
	f.add(8)
	f.allow(true)
	f.order(f.UserID, "caption")
	f.order(f.AddMember(t, "second", "contributor"), "landmarks")
	var mutex sync.Mutex
	captions := 0
	// A question is answered only when there is another one beside it.
	together := make(chan struct{})
	f.behave(func(asked testsupport.ChatRequest) (int, string) {
		mutex.Lock()
		if strings.Contains(asked.Words, "This photo needs: caption.") {
			captions++
		}
		mutex.Unlock()
		select {
		case together <- struct{}{}:
		case <-together:
		case <-time.After(10 * time.Second):
			t.Error("a question was alone")
		}
		return wellBehaved(asked)
	})
	for range 4 {
		f.once()
	}
	if asked := f.questions(); asked != 8 || captions != 4 {
		t.Errorf("%d questions, %d for the first person", asked, captions)
	}
}

func TestAProviderGetsOnlyWhatItMayHave(t *testing.T) {
	f := newDescribingFixture(t)
	f.add(2)
	folder := f.AddFolderPhoto(t, testsupport.Original{SHA256: fmt.Sprintf("%064d", 1), Bytes: 10, Width: 10, Height: 10})
	f.picture(folder, 5)
	id := f.order(f.UserID, "caption")
	f.once()
	f.expect("without a consent", f.state(id), "waiting 0/0/0 of 3 not_allowed")
	f.allow(true)
	f.wait(5)
	for range 3 {
		f.once()
	}
	f.expect("with a consent for the uploads", f.state(id), "waiting 2/0/0 of 3 not_allowed")
	f.expect("questions", fmt.Sprint(f.questions()), "2")
	f.allow(true, f.query(`SELECT source_binding_id::text FROM carlina.source_bindings`))
	f.wait(5)
	f.once()
	f.expect("with a consent for all", f.state(id), "finished 3/0/0 of 3")

	// Without the provider, nothing happens and somebody hears about it.
	f.add(1)
	id = f.order(f.UserID, "caption")
	f.registry = providers.NewRegistry()
	f.once()
	f.expect("without the provider", f.state(id), "waiting 0/0/0 of 1 refused")
}

func TestAMissingFileIsMadeAgain(t *testing.T) {
	f := newDescribingFixture(t)
	photo := f.AddPhoto(t, testsupport.Original{Name: "holiday.jpg"})
	f.AddPreview(t, photo, "medium") // which has no file
	f.worker.breath = 0
	f.allow(true)
	id := f.order(f.UserID, "caption")
	f.once()
	f.expect("the entry", f.state(id), "waiting 0/0/0 of 1")
	f.expect("strikes", f.query(strikes), "0")
	f.expect("previews", f.query(`SELECT count(*)::text FROM carlina.previews`), "0")
	f.picture(photo, 1)
	f.wait(1)
	f.once()
	f.expect("the entry with a new file", f.state(id), "finished 1/0/0 of 1")
}

func TestTheGalleryStopsWhileAModelLooks(t *testing.T) {
	f := newDescribingFixture(t)
	f.add(3)
	f.allow(true)
	id := f.order(f.UserID, "caption")
	looking := make(chan struct{}, 10)
	f.behave(func(testsupport.ChatRequest) (int, string) {
		looking <- struct{}{}
		return testsupport.ChatSilence, ""
	})
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		f.worker.Run(ctx)
		close(stopped)
	}()
	for range 2 {
		select {
		case <-looking:
		case <-time.After(20 * time.Second):
			t.Fatalf("nobody asks the model: %s", f.log.String())
		}
	}
	f.expect("while it looks", f.state(id), "running 0/0/0 of 3")
	stop()
	<-stopped
	f.expect("after the stop", f.state(id), "waiting 0/0/0 of 3")
	f.expect("photos that wait for nothing", f.query(`SELECT count(*)::text FROM carlina.queue_photos WHERE state = 'waiting' AND not_before <= now() AND failures + lapses = 0`), "3")

	f.behave(wellBehaved)
	f.start()
	ctx, stop = context.WithCancel(t.Context())
	stopped = make(chan struct{})
	go func() {
		f.worker.Run(ctx)
		close(stopped)
	}()
	for deadline := time.Now().Add(20 * time.Second); f.state(id) != "finished 3/0/0 of 3" && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	<-stopped
	f.expect("after another start", f.state(id), "finished 3/0/0 of 3")
}
