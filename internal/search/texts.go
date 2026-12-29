package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
}

type textOfSpace struct{ space, text string }

var _ photolist.Model = (*Texts)(nil)

// NewTexts limits how many new texts one person may ask for in a minute, and how
// many the model gets at the same time.
func NewTexts(pool *pgxpool.Pool, embedder TextEmbedder, perMinute, concurrency int, logger *slog.Logger) *Texts {
	return &Texts{
		pool: pool, embedder: embedder, logger: logger, perMinute: perMinute, running: make(chan struct{}, concurrency), now: time.Now,
		vectors: map[textOfSpace][]float32{}, asked: map[string]int{},
	}
}

// Libraries returns the model that answers searches, and those libraries of a
// person that can be searched now.
func (texts *Texts) Libraries(ctx context.Context, transaction pgx.Tx, userID string) (string, []string, error) {
	space, libraries, err := texts.libraries(ctx, transaction, userID)
	return space.ID, libraries, err
}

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

// searchedLibraries returns the libraries of the user that can be searched. An
// external model gets the text of a search only if one of them has allowed it, at
// the address and with the key that it has now.
func searchedLibraries(ctx context.Context, database querier, space Space, userID string) ([]string, error) {
	rows, err := database.Query(ctx, `
		SELECT setting.library_id::text
		FROM carlina.library_search AS setting
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = setting.library_id AND membership.user_id = $1::uuid AND membership.state = 'active'
		JOIN carlina.users AS actor ON actor.user_id = membership.user_id AND actor.state = 'active'
		WHERE setting.enabled AND (NOT $2 OR EXISTS (
			SELECT FROM carlina.search_approvals AS approval
			WHERE approval.library_id = setting.library_id AND approval.space_id = $3::uuid AND approval.provider_config_digest = $4))`,
		userID, space.External, space.ID, space.ProviderConfigDigest)
	if err != nil {
		return nil, fmt.Errorf("list libraries to search: %w", err)
	}
	libraries, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("list libraries to search: %w", err)
	}
	return libraries, nil
}

// Vector returns the vector of a text as PostgreSQL writes it, or nothing if the
// model has to be asked first.
func (texts *Texts) Vector(userID, spaceID, text string) (string, error) {
	texts.mutex.Lock()
	defer texts.mutex.Unlock()
	if vector, known := texts.vectors[textOfSpace{spaceID, text}]; known {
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
// says. If the model or the permission for it is not what it was when the caller
// looked, nothing happens, and the caller looks again.
func (texts *Texts) Ask(ctx context.Context, userID, spaceID string, wanted []string) error {
	space, libraries, err := texts.libraries(ctx, texts.pool, userID)
	if err != nil || space.ID != spaceID || len(libraries) == 0 {
		return err
	}
	answer, cancel := context.WithTimeout(ctx, answerTime)
	defer cancel()
	for _, text := range wanted {
		if vector, err := texts.Vector(userID, spaceID, text); vector != "" || err != nil {
			continue
		}
		vector, err := texts.ask(answer, userID, space, text)
		if ctx.Err() != nil {
			return ctx.Err() // nobody is waiting any more
		}
		if err != nil {
			texts.logger.Warn("the model for search by meaning has not answered", "error", err)
		}
		texts.remember(spaceID, text, vector, err)
	}
	return nil
}

func (texts *Texts) ask(ctx context.Context, userID string, space Space, text string) ([]float32, error) {
	select {
	case texts.running <- struct{}{}:
		defer func() { <-texts.running }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	texts.mutex.Lock()
	texts.asked[userID]++
	texts.mutex.Unlock()
	vector, err := texts.embedder.EmbedText(ctx, space, text)
	if err != nil {
		return nil, err
	}
	return normalizeVector(vector, space.Dimension)
}

func (texts *Texts) remember(spaceID, text string, vector []float32, err error) {
	texts.mutex.Lock()
	defer texts.mutex.Unlock()
	if err != nil {
		texts.failed = texts.now()
		return
	}
	if len(texts.vectors) >= maximumTexts {
		for one := range texts.vectors {
			delete(texts.vectors, one)
			break
		}
	}
	texts.vectors[textOfSpace{spaceID, text}] = vector
}
