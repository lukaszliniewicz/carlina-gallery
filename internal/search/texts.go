package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/consents"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

const (
	// maximumTexts is how many vectors are remembered, a few kilobytes each.
	maximumTexts = 1000
	// answerTime is how long somebody waits for the model.
	answerTime = 15 * time.Second
	// silentTime is how long nobody asks a model again that has not answered, so
	// that a page with several lists does not wait for each of them.
	silentTime = 10 * time.Second
)

// Texts turns what people look for into vectors, for lists by meaning. It
// remembers them, because every part of a list needs the vector again.
type Texts struct {
	pool      *pgxpool.Pool
	embedder  TextEmbedder
	logger    *slog.Logger
	perMinute int
	running   chan struct{}
	now       func() time.Time

	mutex   sync.Mutex
	vectors map[textOfSpace][]float32
	failed  time.Time
	// asked counts the new texts of each person in this minute.
	minute time.Time
	asked  map[string]int
	// pending are the texts for which somebody is asking the model now.
	pending map[textOfSpace]chan struct{}
}

type textOfSpace struct{ space, text string }

var _ photolist.Model = (*Texts)(nil)

// NewTexts limits how many new texts one person may ask for in a minute, and how
// many the model gets at the same time.
func NewTexts(pool *pgxpool.Pool, embedder TextEmbedder, perMinute, concurrency int, logger *slog.Logger) *Texts {
	return &Texts{
		pool: pool, embedder: embedder, logger: logger, perMinute: perMinute, running: make(chan struct{}, concurrency), now: time.Now,
		vectors: map[textOfSpace][]float32{}, asked: map[string]int{}, pending: map[textOfSpace]chan struct{}{},
	}
}

// Libraries returns the model that answers searches, and those libraries of a
// person that can be searched now.
func (texts *Texts) Libraries(ctx context.Context, transaction pgx.Tx, userID string) (photolist.Space, []string, error) {
	space, libraries, err := texts.libraries(ctx, transaction, userID)
	found := photolist.Space{ID: space.ID}
	if space.ProviderKind == ProviderOwn {
		found.Fitting = &ownFitting
	}
	return found, libraries, err
}

// ownFitting is for the model of the gallery, SigLIP 2. Its training gives each distance a
// likelihood that photo and text belong together. Here these are 0.1 %, and a fiftieth of
// that of the best photo. In 30 everyday searches among 3,600 photos, this left 90 % of the
// right photos in English and 68 % in Polish, and two of three that it left were right.
var ownFitting = photolist.Fitting{Distance: 0.9125, Beyond: 0.0355}

func (texts *Texts) libraries(ctx context.Context, database querier, userID string) (Space, []string, error) {
	space, err := searchSpace(ctx, database)
	if errors.Is(err, ErrEmbeddingUnavailable) {
		return Space{}, nil, nil // nobody has chosen a model
	}
	if err != nil {
		return Space{}, nil, err
	}
	libraries, err := searchedLibraries(ctx, database, space, userID)
	return space, libraries, err
}

// searchedLibraries returns the libraries of the user that can be searched, with an
// external model only those that let it have their searches.
func searchedLibraries(ctx context.Context, database querier, space Space, userID string) ([]string, error) {
	rows, err := database.Query(ctx, `
		SELECT setting.library_id::text
		FROM carlina.library_search AS setting
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = setting.library_id AND membership.user_id = $1::uuid AND membership.state = 'active'
		JOIN carlina.users AS actor ON actor.user_id = membership.user_id AND actor.state = 'active'
		WHERE setting.enabled`, userID)
	if err != nil {
		return nil, fmt.Errorf("list libraries to search: %w", err)
	}
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list libraries to search: %w", err)
	}
	if !space.External || len(libraries) == 0 {
		return libraries, nil
	}
	return consents.ForSearches(ctx, database, space.ProviderID, libraries)
}

// Vector returns the vector of a text as PostgreSQL writes it, or nothing if the
// model has to be asked first.
func (texts *Texts) Vector(userID, spaceID, text string) (string, error) {
	texts.mutex.Lock()
	defer texts.mutex.Unlock()
	return texts.vector(userID, textOfSpace{spaceID, text})
}

func (texts *Texts) vector(userID string, text textOfSpace) (string, error) {
	if vector, known := texts.vectors[text]; known {
		return vectorLiteral(vector), nil
	}
	now := texts.now()
	if now.Sub(texts.failed) < silentTime {
		return "", photolist.ErrNoAnswer
	}
	if minute := now.Truncate(time.Minute); minute != texts.minute {
		texts.minute = minute
		clear(texts.asked)
	}
	if texts.asked[userID] >= texts.perMinute {
		return "", photolist.Unavailable("these were many new searches in a short time, please wait a minute")
	}
	return "", nil
}

// Ask asks the model for the vectors of texts. Whether that has worked, Vector
// says. If the model or the permission for a text is not what it was when the caller
// looked, the model does not get it, and the caller looks again.
func (texts *Texts) Ask(ctx context.Context, userID, spaceID string, wanted []photolist.Text) error {
	answer, cancel := context.WithTimeout(ctx, answerTime)
	defer cancel()
	for _, one := range wanted {
		if vector, err := texts.Vector(userID, spaceID, one.Text); vector != "" || err != nil {
			continue
		}
		if err := texts.ask(ctx, answer, userID, spaceID, one); err != nil {
			return err
		}
	}
	return nil
}

// ask waits until it is the turn of a text, and gives it to the model if that is still
// needed and allowed. The model has as long as the context `answer`.
func (texts *Texts) ask(ctx, answer context.Context, userID, spaceID string, wanted photolist.Text) error {
	text := textOfSpace{spaceID, wanted.Text}
	done, err := texts.turn(answer, text)
	if err != nil {
		return texts.remember(ctx, text, nil, err)
	}
	defer done()
	space, libraries, err := texts.libraries(ctx, texts.pool, userID)
	if err != nil {
		return err
	}
	allowed := len(libraries) > 0 && (wanted.Library == "" || slices.Contains(libraries, wanted.Library))
	if space.ID != spaceID || !allowed || !texts.count(userID, text) {
		return nil
	}
	vector, err := texts.embed(answer, space, wanted.Text)
	return texts.remember(ctx, text, vector, err)
}

// turn waits until nobody else asks for the same text, and until the model has room.
// A page has several lists, which need the same text at the same time.
func (texts *Texts) turn(ctx context.Context, text textOfSpace) (done func(), err error) {
	mine := make(chan struct{})
	for {
		texts.mutex.Lock()
		other, pending := texts.pending[text]
		if !pending {
			texts.pending[text] = mine
		}
		texts.mutex.Unlock()
		if !pending {
			break
		}
		select {
		case <-other:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	free := func() {
		texts.mutex.Lock()
		delete(texts.pending, text)
		texts.mutex.Unlock()
		close(mine)
	}
	select {
	case texts.running <- struct{}{}:
		return func() { <-texts.running; free() }, nil
	case <-ctx.Done():
		free()
		return nil, ctx.Err()
	}
}

// count says whether the model has to be asked for a text, and counts that for the
// person in the same moment. Somebody else may have got the vector by now.
func (texts *Texts) count(userID string, text textOfSpace) bool {
	texts.mutex.Lock()
	defer texts.mutex.Unlock()
	if vector, err := texts.vector(userID, text); vector != "" || err != nil {
		return false
	}
	texts.asked[userID]++
	return true
}

func (texts *Texts) embed(ctx context.Context, space Space, text string) ([]float32, error) {
	vector, err := texts.embedder.EmbedText(ctx, space, text)
	if err != nil {
		return nil, err
	}
	return normalizeVector(vector, space.Dimension)
}

// remember keeps what the model has answered, or that it has not.
func (texts *Texts) remember(ctx context.Context, text textOfSpace, vector []float32, err error) error {
	if ctx.Err() != nil {
		return ctx.Err() // nobody is waiting any more
	}
	texts.mutex.Lock()
	defer texts.mutex.Unlock()
	if err != nil {
		texts.logger.Warn("the model for search by meaning has not answered", "error", err)
		texts.failed = texts.now()
		return nil
	}
	if len(texts.vectors) >= maximumTexts {
		for one := range texts.vectors {
			delete(texts.vectors, one)
			break
		}
	}
	texts.vectors[text] = vector
	return nil
}
