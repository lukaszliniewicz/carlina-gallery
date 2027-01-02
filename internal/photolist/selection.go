package photolist

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
)

const (
	maximumSelectionBytes = 64 << 10
	maximumConditions     = 50
	maximumDepth          = 6
)

// InputError says in a sentence for people what is wrong with a question.
type InputError string

func (err InputError) Error() string { return string(err) }

// A Selection says which photos are wanted. The zero value means all of them. As
// JSON it is an object with one condition:
//
//	{"all": [selections]}  {"any": [selections]}  {"not": selection}
//	{"library": ID}
//	{"source": ID}, or "gallery", "nextcloud" or "server" for a kind of source
//	{"folder": ID, "subfolders": true}
//	{"album": ID}, which for a smart album means its selection
//	{"tag": ID, "below": true, "from": "people" or "ai"}
//	{"person": ID} for somebody whose face is in the photo, or null for faces that still need a name
//	{"taken": "2024", "2024-07" or "2024-07-19"}, or {"from": "2024-07-19T14:00:00", "before": …}
//	{"added": the same, by the clock of UTC}
//	{"corrected": true} for a date that a person has corrected
//	{"place": ID of a town or region}, {"place": {"west": …, "south": …, "east": …, "north": …}},
//	or {"place": {"latitude": …, "longitude": …, "radius_km": …}}
//	{"located": true}
//	{"has": "people", "text", "caption", "place", "date", "camera", "tag" or "album"}, whatever they are
//	{"camera": model, with or without the maker, or a maker for all its cameras}
//	{"type": "raw", or the ending of a format such as "jpg"}
//	{"uploader": ID of a person}
//	{"favourite": "mine"}
//	{"rating": {"min": 4}}, as the lists show it
//	{"name": words}, {"words": words anywhere}; "several words" in quotation marks stay together
//	{"described": {"model": name}} for what this model has seen in a photo, if it is still shown
//	{"meaning": text, "best": 500}, the photos that a model finds nearest to a text
//	or {"meaning": text, "good": true} for those of them that fit well
//	{"like": ID of a photo, "best": 500}, those that are nearest to a photo, with itself
//	{"photos": [IDs]}
//	{"trashed": true} for the trash, which is in no selection without this condition
type Selection struct {
	matches condition
	// trash says that there is a condition about the trash, and onlyTrash that all of
	// the photos are in it.
	trash, onlyTrash bool
	// mine says that there is a condition about the favourites or the stars of the
	// person who asks, so that everybody gets other photos.
	mine bool
	// album is the one album whose photos these are, or some of them.
	album string
}

// A condition writes itself as SQL about the row photo of carlina.listed_photos.
type condition func(ctx context.Context, search *search) (string, error)

// ParseSelection reads a selection from its JSON text. No text means all photos.
func ParseSelection(text string) (Selection, error) {
	if text == "" {
		return Selection{}, nil
	}
	if len(text) > maximumSelectionBytes {
		return Selection{}, InputError("the selection is too long")
	}
	parser := parser{}
	matches, err := parser.selection(json.RawMessage(text), 1)
	if err != nil {
		return Selection{}, err
	}
	type part struct {
		Album   string
		Trashed bool
	}
	var parts struct {
		part
		All []part
	}
	_ = json.Unmarshal([]byte(text), &parts) // it was valid just now
	selection := Selection{matches: matches, trash: parser.trash, mine: parser.mine}
	for _, part := range append(parts.All, parts.part) {
		selection.onlyTrash = selection.onlyTrash || part.Trashed
	}
	for _, part := range append(parts.All, parts.part) {
		if part.Album != "" && selection.album != "" {
			selection.album = ""
			return selection, nil
		}
		selection.album = cmp.Or(selection.album, part.Album)
	}
	return selection, nil
}

// fits says what is wrong with an order for this selection.
func (selection Selection) fits(sort string) error {
	if sort == "album" && selection.album == "" {
		return InputError(`only the photos of one album have the order "album"`)
	}
	if sort == "trashed" && !selection.onlyTrash {
		return InputError(`only the trash has the order "trashed"`)
	}
	return nil
}

type parser struct {
	conditions  int
	trash, mine bool
}

func (parser *parser) count(more int) error {
	if parser.conditions += more; parser.conditions > maximumConditions {
		return InputError(fmt.Sprintf("the selection has more than %d conditions", maximumConditions))
	}
	return nil
}

func (parser *parser) selection(text json.RawMessage, depth int) (condition, error) {
	if err := parser.count(1); err != nil {
		return nil, err
	}
	if depth > maximumDepth {
		return nil, InputError(fmt.Sprintf("the selection is more than %d levels deep", maximumDepth))
	}
	var given fields
	if err := json.Unmarshal(text, &given); err != nil {
		return nil, InputError("a selection has to be a JSON object")
	}
	names := slices.Sorted(maps.Keys(given))
	for _, name := range names {
		matches, err := parser.condition(name, given, depth)
		if err != nil {
			return nil, err
		}
		if matches == nil {
			continue
		}
		for _, other := range names {
			if _, left := given[other]; left {
				return nil, InputError(fmt.Sprintf(`unknown field %.100q beside %q in the selection, "all" takes several conditions`, other, name))
			}
		}
		return matches, nil
	}
	if len(names) == 0 {
		return nil, InputError("a selection has to have a condition")
	}
	return nil, InputError(fmt.Sprintf("unknown field %.100q in the selection", names[0]))
}

// condition takes the condition with this name out of the given fields. It
// returns nil if there is none.
func (parser *parser) condition(name string, given fields, depth int) (condition, error) {
	switch name {
	case "all":
		return parser.several(name, given, depth, func(search *search, parts []string) string {
			if len(parts) == 0 {
				return "TRUE"
			}
			return search.all(parts...)
		})
	case "any":
		return parser.several(name, given, depth, func(_ *search, parts []string) string {
			if len(parts) == 0 {
				return "FALSE"
			}
			return "(" + strings.Join(parts, ") OR (") + ")"
		})
	case "not":
		inner, err := parser.selection(given[name], depth+1)
		delete(given, name)
		return func(ctx context.Context, search *search) (string, error) {
			sql, err := inner(ctx, search)
			return "NOT (" + sql + ")", err
		}, err
	case "library":
		return withID(given, name, (*search).library)
	case "source":
		return source(given)
	case "folder":
		var subfolders bool
		if err := given.take("subfolders", &subfolders); err != nil {
			return nil, err
		}
		return withID(given, name, func(search *search, ctx context.Context, id string) (string, error) {
			return search.folder(ctx, id, subfolders)
		})
	case "album":
		return withID(given, name, (*search).album)
	case "tag":
		return tag(given)
	case "person":
		return withPerson(given)
	case "taken":
		return period(given, name, &taken)
	case "added":
		return period(given, name, &added)
	case "corrected":
		return yesOrNo(given, name, func(*search) string { return "photo.taken_from IN ('correction', 'corrected day')" })
	case "place":
		return place(given)
	case "country":
		var code string
		if err := given.take(name, &code); err != nil {
			return nil, err
		}
		if len(code) != 2 {
			return nil, wrongValue(name)
		}
		return func(ctx context.Context, search *search) (string, error) {
			return search.at(ctx, "shown.country = $3", strings.ToUpper(code))
		}, nil
	case "located":
		return yesOrNo(given, name, func(search *search) string { return search.located("TRUE") })
	case "has":
		return parser.has(given)
	case "camera":
		return parser.withText(given, name, (*search).camera)
	case "type":
		return format(given)
	case "uploader":
		return withID(given, name, (*search).uploader)
	case "favourite":
		return parser.favourite(given)
	case "rating":
		return parser.rating(given)
	case "name":
		return parser.withText(given, name, func(search *search, _ context.Context, text string) (string, error) {
			parts := words(text)
			for index, word := range parts {
				parts[index] = nameKey + " LIKE " + search.pattern(word)
			}
			return strings.Join(parts, " AND "), nil
		})
	case "words":
		return parser.withText(given, name, (*search).words)
	case "described":
		return described(given)
	case "meaning", "like":
		return byMeaning(given, name)
	case "trashed":
		parser.trash = true
		return yesOrNo(given, name, func(*search) string { return "photo.trashed_at IS NOT NULL" })
	case "photos":
		var ids []pgtype.UUID
		if err := given.take(name, &ids); err != nil {
			return nil, err
		}
		return photosWith(ids), nil
	}
	return nil, nil
}

func (parser *parser) several(name string, given fields, depth int, join func(*search, []string) string) (condition, error) {
	var texts []json.RawMessage
	if err := given.take(name, &texts); err != nil {
		return nil, err
	}
	inner := make([]condition, len(texts))
	for index, text := range texts {
		var err error
		if inner[index], err = parser.selection(text, depth+1); err != nil {
			return nil, err
		}
	}
	return func(ctx context.Context, search *search) (string, error) {
		parts := make([]string, len(inner))
		for index, matches := range inner {
			var err error
			if parts[index], err = matches(ctx, search); err != nil {
				return "", err
			}
		}
		return join(search, parts), nil
	}, nil
}

func source(given fields) (condition, error) {
	var wanted string
	if err := given.take("source", &wanted); err != nil {
		return nil, err
	}
	isKind := slices.Contains([]string{"gallery", "nextcloud", "server"}, wanted)
	var id pgtype.UUID
	if !isKind && id.Scan(wanted) != nil {
		return nil, wrongValue("source")
	}
	return func(_ context.Context, search *search) (string, error) {
		if isKind {
			return search.of(func(origin origin) bool { return origin.Kind == wanted }), nil
		}
		if !slices.ContainsFunc(search.origins, func(origin origin) bool { return origin.ID == id.String() }) {
			return search.gone("source", id.String()), nil
		}
		return search.of(func(origin origin) bool { return origin.ID == id.String() }), nil
	}, nil
}

func tag(given fields) (condition, error) {
	var below bool
	var from string
	if err := given.take("below", &below); err != nil {
		return nil, err
	}
	if err := given.take("from", &from); err != nil {
		return nil, err
	}
	origin, ok := map[string]string{"": "", "people": " AND given.origin <> 'ai'", "ai": " AND given.origin = 'ai'"}[from]
	if !ok {
		return nil, wrongValue("from")
	}
	return withID(given, "tag", func(search *search, ctx context.Context, id string) (string, error) {
		return search.tag(ctx, id, below, origin)
	})
}

// seasons are the months with which they begin in the north, each for three
// months. Winter goes on into the next year.
var seasons = map[string]time.Month{"spring": time.March, "summer": time.June, "autumn": time.September, "winter": time.December}

// period reads a year, a season ("2024-summer"), a month, a day, or an object with
// the first moment and the one after the last.
func period(given fields, name string, date *date) (condition, error) {
	var from, before time.Time
	if text := given[name]; len(text) > 0 && text[0] == '"' {
		var value string
		if err := given.take(name, &value); err != nil {
			return nil, err
		}
		for _, unit := range []struct {
			layout              string
			years, months, days int
		}{{"2006", 1, 0, 0}, {"2006-01", 0, 1, 0}, {time.DateOnly, 0, 0, 1}} {
			if start, err := time.Parse(unit.layout, value); err == nil {
				from, before = start, start.AddDate(unit.years, unit.months, unit.days)
			}
		}
		if year, season, found := strings.Cut(value, "-"); found && seasons[season] != 0 {
			if start, err := time.Parse("2006", year); err == nil {
				from = start.AddDate(0, int(seasons[season])-1, 0)
				before = from.AddDate(0, 3, 0)
			}
		}
	} else {
		var value struct{ From, Before string }
		if err := given.take(name, &value); err != nil {
			return nil, err
		}
		for _, side := range []struct {
			text string
			at   *time.Time
		}{{value.From, &from}, {value.Before, &before}} {
			var err error
			if side.text != "" {
				if *side.at, err = time.Parse("2006-01-02T15:04:05", side.text); err != nil {
					*side.at, err = time.Parse(time.DateOnly, side.text)
				}
			}
			if err != nil {
				return nil, wrongValue(name)
			}
		}
	}
	if from.IsZero() && before.IsZero() || !before.IsZero() && !from.Before(before) {
		return nil, wrongValue(name)
	}
	return func(_ context.Context, search *search) (string, error) { return date.during(search, from, before), nil }, nil
}

func place(given fields) (condition, error) {
	if text := given["place"]; len(text) > 0 && text[0] != '{' {
		var id int32
		if err := given.take("place", &id); err != nil {
			return nil, err
		}
		return func(ctx context.Context, search *search) (string, error) {
			return search.at(ctx, "$3 IN (shown.place_id, shown.region_id)", id)
		}, nil
	}
	var area struct {
		West, South, East, North *float64
		Latitude, Longitude      *float64
		Radius                   *float64 `json:"radius_km"`
	}
	if err := given.take("place", &area); err != nil {
		return nil, err
	}
	within := func(value *float64, limit float64) bool { return value != nil && *value >= -limit && *value <= limit }
	var box Box
	isBox := area.West != nil && area.South != nil && area.East != nil && area.North != nil
	if isBox {
		box = Box{*area.West, *area.South, *area.East, *area.North}
		isBox = box.valid()
	}
	circle := within(area.Longitude, 180) && within(area.Latitude, 90) && area.Radius != nil && *area.Radius > 0 && *area.Radius <= 20_000
	if isBox == circle {
		return nil, wrongValue("place")
	}
	return func(_ context.Context, search *search) (string, error) {
		if circle {
			return search.located(fmt.Sprintf("ST_DWithin(shown.point::geography, ST_MakePoint(%s, %s)::geography, %s)",
				search.argument(*area.Longitude), search.argument(*area.Latitude), search.argument(*area.Radius*1000))), nil
		}
		return search.located(box.contains(search)), nil
	}, nil
}

func format(given fields) (condition, error) {
	var wanted string
	if err := given.take("type", &wanted); err != nil {
		return nil, err
	}
	var types []string
	// Raw is all of them, although some files have this as their ending.
	if wanted == "raw" {
		types = imageformat.RawMediaTypes()
	} else if descriptor, known := imageformat.FromFilename("x." + wanted); known {
		types = []string{descriptor.MIME}
	} else {
		return nil, wrongValue("type")
	}
	return func(_ context.Context, search *search) (string, error) {
		return exists("asset_revisions AS revision", "revision.revision_id = photo.revision_id AND revision.media_type = ANY("+search.argument(types)+")"), nil
	}, nil
}

func (parser *parser) favourite(given fields) (condition, error) {
	var of string
	if err := given.take("favourite", &of); err != nil {
		return nil, err
	}
	if of != "mine" {
		return nil, wrongValue("favourite")
	}
	parser.mine = true
	return func(_ context.Context, search *search) (string, error) { return search.mine("mine.favorite"), nil }, nil
}

func (parser *parser) rating(given fields) (condition, error) {
	var value struct{ Min int }
	if err := given.take("rating", &value); err != nil {
		return nil, err
	}
	if value.Min < 1 || value.Min > 5 {
		return nil, wrongValue("rating")
	}
	parser.mine = true
	return func(_ context.Context, search *search) (string, error) {
		stars := fmt.Sprintf(" >= %d", value.Min)
		// Photos that this person has not rated have the stars of their file.
		return search.mine("mine.rating"+stars) + " OR NOT " + search.mine("mine.rating IS NOT NULL") +
			" AND " + exists("photo_file_ratings AS given", "given.asset_id = photo.asset_id AND given.rating"+stars), nil
	}, nil
}

func described(given fields) (condition, error) {
	var by struct{ Model string }
	if err := given.take("described", &by); err != nil {
		return nil, err
	}
	if by.Model == "" || strings.ContainsRune(by.Model, 0) {
		return nil, wrongValue("described")
	}
	return func(_ context.Context, search *search) (string, error) {
		return exists("photo_descriptions AS seen", "seen.asset_id = photo.asset_id AND seen.revision_id = photo.revision_id AND seen.shown AND seen.model = "+
			search.argument(by.Model)), nil
	}, nil
}

func withID(given fields, name string, matches func(*search, context.Context, string) (string, error)) (condition, error) {
	var id pgtype.UUID
	if err := given.take(name, &id); err != nil {
		return nil, err
	}
	return func(ctx context.Context, search *search) (string, error) { return matches(search, ctx, id.String()) }, nil
}

func (parser *parser) withText(given fields, name string, matches func(*search, context.Context, string) (string, error)) (condition, error) {
	var text string
	if err := given.take(name, &text); err != nil {
		return nil, err
	}
	found := words(text)
	if len(found) == 0 || strings.ContainsRune(text, 0) {
		return nil, wrongValue(name)
	}
	if err := parser.count(len(found) - 1); err != nil {
		return nil, err
	}
	return func(ctx context.Context, search *search) (string, error) { return matches(search, ctx, text) }, nil
}

func photosWith[ID string | pgtype.UUID](ids []ID) condition {
	return func(_ context.Context, search *search) (string, error) {
		return "photo.asset_id = ANY(" + search.argument(ids) + "::uuid[])", nil
	}
}

func yesOrNo(given fields, name string, matches func(*search) string) (condition, error) {
	var yes bool
	if err := given.take(name, &yes); err != nil {
		return nil, err
	}
	return func(_ context.Context, search *search) (string, error) {
		if yes {
			return matches(search), nil
		}
		return "NOT " + matches(search), nil
	}, nil
}

// words splits a text. Words between quotation marks stay together.
func words(text string) []string {
	var found []string
	for index, part := range strings.Split(text, `"`) {
		if index%2 == 0 {
			found = append(found, strings.Fields(part)...)
		} else if part = strings.TrimSpace(part); part != "" {
			found = append(found, part)
		}
	}
	return found
}

// fields are those of a JSON object that nobody has read yet.
type fields map[string]json.RawMessage

func (given fields) take(name string, target any) error {
	text, present := given[name]
	if !present {
		return nil
	}
	delete(given, name)
	decoder := json.NewDecoder(bytes.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		if field, unknown := strings.CutPrefix(err.Error(), "json: unknown field "); unknown {
			return InputError(fmt.Sprintf("unknown field %.100s in %q of the selection", field, name))
		}
		return wrongValue(name)
	}
	if string(text) == "null" {
		return wrongValue(name)
	}
	return nil
}

func wrongValue(name string) error {
	return InputError(fmt.Sprintf("the value of %q in the selection is not valid", name))
}
