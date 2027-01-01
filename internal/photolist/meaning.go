package photolist

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/text/unicode/norm"
)

// Model compares photos with texts and with each other. The package search has it.
type Model interface {
	// Libraries returns which vectors to compare, and in which libraries of a
	// person that is possible now.
	Libraries(ctx context.Context, transaction pgx.Tx, userID string) (space Space, libraries []string, err error)
	// Vector returns the vector of a text as PostgreSQL writes it, or nothing if the
	// model has to be asked first. The error can be Unavailable.
	Vector(userID, space, text string) (string, error)
	// Ask lets Vector know the vectors of texts. It can take seconds.
	Ask(ctx context.Context, userID, space string, texts []Text) error
}

// Space says which vectors to compare.
type Space struct {
	ID string
	// Fitting is there for a model with which somebody has tried it.
	Fitting *Fitting
}

// Fitting says which photos fit a text well: those that are at most this Distance from it,
// and those that are at most Beyond further away than the best one. In a language that a
// model knows less well all photos are further away, so the first alone would leave few.
type Fitting struct{ Distance, Beyond float64 }

// Text is one that a model has to be asked for. That of a smart album belongs to a
// library, and only this library can let a model outside the house have it.
type Text struct{ Text, Library string }

// Unavailable says in a sentence for people why photos cannot be found by meaning
// now. An empty list would say that there are none.
type Unavailable string

func (err Unavailable) Error() string { return string(err) }

const (
	ErrNoAnswer    = Unavailable("the model for search by meaning does not answer, please try again in a moment")
	errNotSearched = Unavailable("search by meaning is switched off or not possible for these photos")
	errNotPrepared = Unavailable("these photos are not prepared for search by meaning yet")
)

const (
	maximumRankings   = 4
	maximumTextLength = 256
	// defaultBest is a page of a list.
	defaultBest = 500
	// goodWithout is how many photos count as good if nobody knows that of the model.
	goodWithout = 100
	// maximumRounds is more than enough unless the model changes all the time.
	maximumRounds = 4
)

// A ranking finds the photos that fit a text or another photo best. "The best 300"
// are of those photos that meet the plain conditions around the ranking, and these
// are only known when the whole selection has become SQL. Until then the SQL has a
// mark in the place of the photos.
type ranking struct {
	text, like string
	best       int
	// good leaves out photos that fit badly, even if there are no better ones.
	good bool
	mark string
	// around are the plain conditions. For a ranking in a smart album they end with
	// the album, which has the same photos wherever somebody names it.
	around []string
	// beside are the plain conditions outside that album. They do not change the ranking.
	beside []string
	// album is the library of that album.
	album string

	photos    []string
	distances []float64
}

const startOfMark = "<ranking "

// unaskedTexts are texts that the model has to be asked for. That happens without a
// transaction, which would have to wait all the time.
type unaskedTexts struct {
	userID, space string
	texts         []Text
}

func (unaskedTexts) Error() string { return "the model does not know these texts yet" }

// Best are the photos that fit the words in a selection best, the best ones first.
type Best struct {
	Words string
	// Album is the library of the smart album that the words come from, if they do.
	Album  string
	Photos []Photo
}

// Best returns at most as many photos as the limit says.
func (repository *Repository) Best(ctx context.Context, userID string, selection Selection, limit int) (Best, error) {
	page, err := repository.Page(ctx, userID, Query{Selection: selection, Sort: "meaning", Limit: limit})
	if err == nil && page.words == "" && len(page.Missing) == 0 {
		err = InputError(`this needs a condition "meaning" with words`)
	}
	return Best{Words: page.words, Album: page.album, Photos: page.Photos}, err
}

func searchText(text string) (string, bool) {
	text = strings.TrimSpace(norm.NFC.String(text))
	return text, text != "" && utf8.RuneCountInString(text) <= maximumTextLength && !strings.ContainsFunc(text, unicode.IsControl)
}

func byMeaning(given fields, name string) (condition, error) {
	best, good := defaultBest, false
	if name == "meaning" {
		if err := given.take("good", &good); err != nil {
			return nil, err
		}
	}
	if good {
		best = maximumPhotos
	}
	if err := given.take("best", &best); err != nil {
		return nil, err
	}
	if best < 1 || best > maximumPhotos {
		return nil, wrongValue("best")
	}
	if name == "like" {
		return withID(given, name, func(search *search, ctx context.Context, id string) (string, error) {
			seen, err := See(ctx, search.transaction, search.userID, []string{id})
			if err != nil || len(seen) == 0 {
				return search.gone(name, id), err
			}
			return search.ranked(ranking{like: id, best: best})
		})
	}
	var text string
	if err := given.take(name, &text); err != nil {
		return nil, err
	}
	text, ok := searchText(text)
	if !ok {
		return nil, wrongValue(name)
	}
	return func(_ context.Context, search *search) (string, error) {
		return search.ranked(ranking{text: text, best: best, good: good})
	}, nil
}

func (search *search) ranked(ranking ranking) (string, error) {
	if len(search.rankings) == maximumRankings {
		return "", InputError(fmt.Sprintf("the selection has more than %d conditions by meaning", maximumRankings))
	}
	ranking.mark = fmt.Sprintf("%s%d>", startOfMark, len(search.rankings))
	ranking.photos = []string{} // NULL would also make {"not": …} match nothing
	search.rankings = append(search.rankings, ranking)
	return ranking.mark, nil
}

// all joins conditions of which each has to be met. The plain ones, also those in an
// "all" within this one, decide among which photos the rankings look for the best.
func (search *search) all(parts ...string) string {
	var plain []string
	for _, part := range parts {
		if strings.Contains(part, startOfMark) {
			plain = append(plain, search.plain[part]...)
		} else {
			plain = append(plain, part)
		}
	}
	for index := range search.rankings {
		ranking := &search.rankings[index]
		if !slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(part, ranking.mark) }) {
			continue
		}
		conditions := &ranking.around
		if ranking.album != "" {
			conditions = &ranking.beside
		}
		for _, condition := range plain {
			if !slices.Contains(*conditions, condition) {
				*conditions = append(*conditions, condition)
			}
		}
	}
	joined := "(" + strings.Join(parts, ") AND (") + ")"
	if strings.Contains(joined, startOfMark) {
		search.plain[joined] = plain
	}
	return joined
}

// byMeaning returns which vectors to compare, and the libraries in which this
// person can search by meaning.
func (search *search) byMeaning(ctx context.Context) (space Space, libraries []string, err error) {
	if search.model == nil {
		return Space{}, nil, nil
	}
	return search.model.Libraries(ctx, search.transaction, search.userID)
}

// rank puts photos in the places of the marks. Each ranking is a statement of its
// own, because PostgreSQL finds no good plan for all of it together.
func (search *search) rank(ctx context.Context, sql string) (string, error) {
	if len(search.rankings) == 0 {
		return sql, nil
	}
	space, libraries, err := search.byMeaning(ctx)
	if err != nil {
		return "", err
	}
	vectors := make([]string, len(search.rankings))
	unasked := unaskedTexts{userID: search.userID, space: space.ID}
	for index, ranking := range search.rankings {
		if len(libraries) == 0 || ranking.album != "" && !slices.Contains(libraries, ranking.album) {
			return "", errNotSearched
		}
		if ranking.like != "" {
			vectors[index], err = search.vectorOf(ctx, ranking.like, space.ID, libraries)
		} else if vectors[index], err = search.model.Vector(search.userID, space.ID, ranking.text); err == nil && vectors[index] == "" {
			unasked.texts = append(unasked.texts, Text{ranking.text, ranking.album})
		}
		if err != nil {
			return "", err
		}
	}
	if len(unasked.texts) > 0 {
		return "", unasked
	}
	for index := range search.rankings {
		ranking := &search.rankings[index]
		if err := search.nearest(ctx, ranking, space, libraries, vectors[index]); err != nil {
			return "", err
		}
		sql = strings.ReplaceAll(sql, ranking.mark, "photo.asset_id = ANY("+search.argument(ranking.photos)+"::uuid[])")
	}
	return sql, nil
}

func (search *search) vectorOf(ctx context.Context, photoID, space string, libraries []string) (string, error) {
	var vector string
	err := search.transaction.QueryRow(ctx, `
		SELECT vector.embedding::text FROM carlina.listed_photos AS photo JOIN carlina.assets AS asset USING (asset_id)
		JOIN carlina.photo_vectors AS vector ON vector.revision_id = photo.revision_id AND vector.space_id = $2::uuid AND vector.embedding IS NOT NULL
		WHERE photo.asset_id = $1::uuid AND asset.library_id = ANY($3::uuid[])`, photoID, space, libraries).Scan(&vector)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotPrepared
	}
	return vector, err
}

// nearest finds the photos of a ranking, the nearest first.
func (search *search) nearest(ctx context.Context, ranking *ranking, space Space, libraries []string, vector string) error {
	alone, around := search.around(ranking.around)
	rows, _ := alone.queryWithSome(ctx, `
		SELECT photo.asset_id::text, vector.embedding <=> `+alone.argument(vector)+`::halfvec AS distance
		FROM carlina.listed_photos AS photo
		JOIN carlina.photo_vectors AS vector
		  ON vector.revision_id = photo.revision_id AND vector.space_id = `+alone.argument(space.ID)+`::uuid AND vector.embedding IS NOT NULL
		WHERE `+around+` AND `+alone.of(func(origin origin) bool { return slices.Contains(libraries, origin.LibraryID) })+`
		ORDER BY distance, photo.asset_id LIMIT `+strconv.Itoa(ranking.best))
	var id string
	var distance float64
	if _, err := pgx.ForEachRow(rows, []any{&id, &distance}, func() error {
		ranking.photos, ranking.distances = append(ranking.photos, id), append(ranking.distances, distance)
		return nil
	}); err != nil {
		return fmt.Errorf("find photos by meaning: %w", err)
	}
	if len(ranking.photos) > 0 {
		if ranking.good {
			ranking.leaveGood(space.Fitting)
		}
		return nil
	}
	rows, _ = alone.queryWithSome(ctx, `SELECT EXISTS (SELECT FROM carlina.listed_photos AS photo WHERE `+around+`)`)
	if waiting, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[bool]); err != nil {
		return fmt.Errorf("find photos by meaning: %w", err)
	} else if waiting {
		return errNotPrepared
	}
	return nil
}

// leaveGood takes out the photos that do not fit well. The nearest one always stays.
func (ranking *ranking) leaveGood(fitting *Fitting) {
	good := min(len(ranking.photos), goodWithout)
	if fitting != nil {
		furthest := max(fitting.Distance, ranking.distances[0]+fitting.Beyond)
		good = sort.Search(len(ranking.distances), func(index int) bool { return ranking.distances[index] > furthest })
	}
	ranking.photos, ranking.distances = ranking.photos[:good], ranking.distances[:good]
}

// around returns some conditions and those that every photo has to meet, and a search for
// statements of their own.
func (search *search) around(plain []string) (alone *search, conditions string) {
	copied := *search
	copied.arguments = slices.Clone(search.arguments)
	return &copied, "(" + strings.Join(append([]string{search.visible}, plain...), ") AND (") + ")"
}

// unprepared counts the photos that could be in the list with the only ranking, but which the
// model has not had yet. Those that it cannot read or may not have are not among them, because they
// have a row that says so. The index alone tells whether there is a row.
func (search *search) unprepared(ctx context.Context) (int, error) {
	if len(search.rankings) != 1 {
		return 0, nil
	}
	space, libraries, err := search.byMeaning(ctx)
	if err != nil {
		return 0, err
	}
	only := search.rankings[0]
	alone, around := search.around(slices.Concat(only.around, only.beside))
	rows, _ := alone.queryWithSome(ctx, `
		SELECT count(*) FROM carlina.listed_photos AS photo
		WHERE `+around+` AND `+alone.of(func(origin origin) bool { return slices.Contains(libraries, origin.LibraryID) })+`
		  AND NOT EXISTS (
			SELECT FROM carlina.photo_vectors AS vector WHERE vector.revision_id = photo.revision_id AND vector.space_id = `+alone.argument(space.ID)+`::uuid)`)
	count, err := pgx.CollectExactlyOneRow(rows, pgx.RowTo[int])
	if err != nil {
		return 0, fmt.Errorf("count photos that a search model does not know: %w", err)
	}
	return count, nil
}

var argumentNumber = regexp.MustCompile(`\$\d+`)

// queryWithSome is query for a statement that needs only some of the arguments.
// PostgreSQL refuses one that it is given and does not find in the statement.
func (search *search) queryWithSome(ctx context.Context, sql string) (pgx.Rows, error) {
	some := *search
	some.arguments = nil
	numbers := map[string]string{}
	sql = argumentNumber.ReplaceAllStringFunc(sql, func(old string) string {
		if numbers[old] == "" {
			number, _ := strconv.Atoi(old[1:])
			numbers[old] = some.argument(search.arguments[number-1])
		}
		return numbers[old]
	})
	return some.query(ctx, sql)
}

// inOrder lets a list have the order of the ranking in its selection.
func (search *search) inOrder() error {
	var only ranking
	switch {
	case len(search.rankings) == 1:
		only = search.rankings[0]
	case len(search.missing) == 0:
		return InputError(`only a selection with one condition by "meaning" or "like" has the order "meaning"`)
	}
	search.from += " LEFT JOIN unnest(" + search.argument(only.photos) + "::uuid[], " + search.argument(only.distances) + "::float8[])" +
		" AS ranked (asset_id, distance) ON ranked.asset_id = photo.asset_id"
	return nil
}
