package photolist

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
)

// Suggestion is a condition that finds some photos of a person, with its name.
type Suggestion struct {
	Kind      string `json:"kind"`
	Label     string `json:"label"`
	Condition any    `json:"condition"`
	// Photos counts those that the person sees, within the present selection. It is
	// missing if there are more than a thousand, because counting them takes longer
	// than typing the next letter, and for everything about meaning.
	Photos int `json:"photos,omitempty"`
}

const (
	maximumSuggestions = 8
	// maximumTried is how many names are tried of which nobody knows whether this
	// person sees a photo.
	maximumTried = 8
	maximumCount = 1000
	sampleSize   = 3000
)

// A kind of thing by which people look for photos.
type kind struct {
	name string
	// things returns all of this kind that this person may have photos of.
	things func(*search, context.Context) ([]thing, error)
	// key says in SQL which thing "photo" has, with the help of joins.
	key, joins string
}

type thing struct {
	label string
	// search has the names by which it is found, one in each line, as
	// placenames.Searchable writes them.
	search string
	// condition finds the photos.
	condition any
	// keys are what the SQL of the kind calls it. A region has those of all its places.
	keys []string
	// known says that this person may know the name also without a photo.
	known bool
	// smart says that the SQL of the kind does not know the photos.
	smart bool
}

// kinds are in the order in which equally good suggestions come.
var kinds = []kind{
	{"place", (*search).places, "location.library_id || ' ' || location.place_id", "JOIN carlina.asset_locations AS location USING (revision_id)"},
	{"tag", (*search).tags, "given.tag_id::text", "JOIN carlina.photo_tags AS given USING (asset_id)"},
	{"person", (*search).people, "COALESCE(upload.actor_user_id, source_binding.created_by)::text", `
		LEFT JOIN carlina.upload_intents AS upload USING (asset_id)
		LEFT JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = photo.origin_id`},
	{"camera", (*search).cameras, "details.camera_model || E'\n' || COALESCE(details.camera_make, '')", "JOIN carlina.photo_details AS details USING (revision_id)"},
	{"date", (*search).dates, "to_char(" + taken.day + ", 'YYYY-MM')", ""},
	{"folder", (*search).folders, "photo.folder_id::text", ""},
	{"album", (*search).albums, "member.album_id::text", "JOIN carlina.album_photos AS member USING (asset_id)"},
}

// candidate is a thing that fits what somebody has typed.
type candidate struct {
	thing
	kind string
	// rank is how well it fits, 0 is best.
	rank int
	// often is in how many photos of the sample it is.
	often int
	// photos is how many have it, 0 before they are counted.
	photos int
}

// Suggestions returns the best things for a text that somebody has typed, or the
// most frequent ones without a text. wanted limits them to one kind.
func (repository *Repository) Suggestions(ctx context.Context, userID, text, wanted string, selection Selection) ([]Suggestion, error) {
	if wanted != "" && wanted != "meaning" && !slices.ContainsFunc(kinds, func(kind kind) bool { return kind.name == wanted }) {
		return nil, InputError(fmt.Sprintf("there are no suggestions of the kind %.40q", wanted))
	}
	sentence, canHaveMeaning := searchText(text)
	text = placenames.Searchable(strings.Join(strings.Fields(text), " "))
	suggestions := []Suggestion{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, selection)
		if err != nil {
			return err
		}
		if canHaveMeaning && (wanted == "" || wanted == "meaning") {
			if _, libraries, err := search.byMeaning(ctx); err != nil {
				return err
			} else if len(libraries) > 0 {
				suggestions = []Suggestion{{Kind: "meaning", Label: sentence, Condition: map[string]any{"meaning": sentence}}}
			}
		}
		if wanted == "meaning" {
			return nil
		}
		candidates, err := search.candidates(ctx, text, wanted)
		if err != nil {
			return fmt.Errorf("find suggestions: %w", err)
		}
		var best []candidate
		tried := 0
		for _, one := range candidates {
			if len(best) == maximumSuggestions {
				break
			}
			if one.often == 0 {
				if tried++; tried > maximumTried {
					continue
				}
			}
			if one.photos == 0 {
				one.photos, err = search.count(ctx, one.condition, maximumCount+1)
				if _, unavailable := errors.AsType[Unavailable](err); unavailable {
					continue // a smart album that nobody can open now
				}
				if err != nil {
					return fmt.Errorf("count the photos of a suggestion: %w", err)
				}
			}
			if one.photos > 0 {
				best = append(best, one)
			}
		}
		if text != "" {
			slices.SortStableFunc(best, func(a, b candidate) int { return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(b.photos, a.photos)) })
		}
		for _, one := range best {
			// The best 500 photos with a tag are others than those with the tag among
			// the best 500, so their number would be wrong.
			if one.photos > maximumCount || len(search.rankings) > 0 {
				one.photos = 0
			}
			suggestions = append(suggestions, Suggestion{one.kind, one.label, one.condition, one.photos})
		}
		return nil
	})
	return suggestions, err
}

// candidates returns what fits a text, the most promising first. A name can still
// turn out to have no photo that this person sees.
func (search *search) candidates(ctx context.Context, text, wanted string) ([]candidate, error) {
	var found []candidate
	for _, kind := range kinds {
		if wanted != "" && wanted != kind.name {
			continue
		}
		things, err := kind.things(search, ctx)
		if err != nil {
			return nil, err
		}
		for _, thing := range things {
			if rank := fits(thing.search, text); rank >= 0 {
				found = append(found, candidate{thing: thing, kind: kind.name, rank: rank})
			}
		}
	}
	if text != "" && len(found) <= maximumSuggestions {
		return found, nil
	}

	// There are too many to count the photos of each. How frequent they are shows in
	// some photos: IDs are random numbers, so the first ones are a fair sample.
	sample, err := search.sample(ctx)
	if err != nil {
		return nil, err
	}
	all, err := search.count(ctx, map[string]any{"all": []any{}}, math.MaxInt32)
	if err != nil {
		return nil, err
	}
	for _, kind := range kinds {
		if !slices.ContainsFunc(found, func(one candidate) bool { return one.kind == kind.name }) {
			continue
		}
		often, err := search.often(ctx, kind, sample)
		if err != nil {
			return nil, err
		}
		for index := range found {
			if one := &found[index]; one.kind == kind.name {
				for _, key := range one.keys {
					one.often += often[key]
				}
				// Clearly more than anybody counts.
				if one.often*all > 2*maximumCount*len(sample) {
					one.photos = maximumCount + 1
				}
			}
		}
	}
	found = slices.DeleteFunc(found, func(one candidate) bool {
		if text == "" && one.often >= len(sample) {
			return true // what all photos have in common helps nobody
		}
		return one.often == 0 && !one.smart && (text == "" || len(sample) < sampleSize)
	})
	slices.SortStableFunc(found, func(a, b candidate) int { return cmp.Compare(b.often, a.often) })
	if text == "" {
		// First the most frequent one of each kind, then the second ones.
		seen := map[string]int{}
		for index := range found {
			found[index].rank = seen[found[index].kind]
			seen[found[index].kind]++
		}
	}
	slices.SortStableFunc(found, func(a, b candidate) int { return cmp.Compare(a.rank, b.rank) })
	return found, nil
}

// fits says how well one of the names in a text fits: 0 if it begins with what
// somebody has typed, 1 if a word in it does, 2 if it is anywhere, and -1 if it is
// not there.
func fits(names, typed string) int {
	switch {
	case strings.Contains("\n"+names, "\n"+typed):
		return 0
	case strings.Contains(names, " "+typed):
		return 1
	case strings.Contains(names, typed):
		return 2
	}
	return -1
}

func (search *search) sample(ctx context.Context) ([]string, error) {
	rows, _ := search.query(ctx, fmt.Sprintf(`
		SELECT photo.asset_id::text FROM carlina.listed_photos AS photo WHERE %s ORDER BY photo.asset_id LIMIT %d`, search.where, sampleSize))
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (search *search) often(ctx context.Context, kind kind, photos []string) (map[string]int, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT COALESCE(`+kind.key+`, ''), count(*) FROM carlina.listed_photos AS photo `+kind.joins+`
		WHERE photo.asset_id = ANY($1::uuid[]) GROUP BY 1`, photos)
	often := map[string]int{}
	var key string
	var number int
	_, err := pgx.ForEachRow(rows, []any{&key, &number}, func() error {
		often[key] = number
		return nil
	})
	return often, err
}

// count returns how many photos also meet a condition, up to a limit.
func (search *search) count(ctx context.Context, condition any, limit int) (int, error) {
	text, err := json.Marshal(condition)
	if err != nil {
		return 0, err
	}
	selection, err := ParseSelection(string(text))
	if err != nil {
		return 0, err
	}
	some, err := search.and(ctx, selection.matches)
	if err != nil {
		return 0, err
	}
	rows, _ := some.query(ctx, fmt.Sprintf(`
		SELECT count(*) FROM (SELECT FROM carlina.listed_photos AS photo WHERE %s LIMIT %d) AS found`, some.where, limit))
	return pgx.CollectExactlyOneRow(rows, pgx.RowTo[int])
}

// things reads things from rows with an ID, a label, known and smart.
// The condition is {condition: ID}.
func (search *search) things(ctx context.Context, condition, sql string, arguments ...any) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, sql, arguments...)
	var things []thing
	var id, label string
	var known, smart bool
	_, err := pgx.ForEachRow(rows, []any{&id, &label, &known, &smart}, func() error {
		things = append(things, thing{label, placenames.Searchable(label), map[string]any{condition: id}, []string{id}, known, smart})
		return nil
	})
	return things, err
}

// tags are one for each name, as in lists. Every member of a library may see the
// tags that it has. The keywords of files are only on their photos.
func (search *search) tags(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT array_agg(tag_id::text ORDER BY from_file, tag_id), (array_agg(name ORDER BY from_file, tag_id))[1], NOT bool_and(from_file)
		FROM `+phototags.NamesSQL+` AS tag WHERE library_id = ANY($1::uuid[]) GROUP BY called ORDER BY called`, search.libraries())
	var things []thing
	var ids []string
	var name string
	var known bool
	_, err := pgx.ForEachRow(rows, []any{&ids, &name, &known}, func() error {
		things = append(things, thing{name, placenames.Searchable(name), map[string]any{"tag": ids[0]}, slices.Clone(ids), known, false})
		return nil
	})
	return things, err
}

func (search *search) people(ctx context.Context) ([]thing, error) {
	return search.things(ctx, "uploader", `
		SELECT user_id::text, display_name, FALSE, FALSE FROM carlina.users
		WHERE user_id IN (SELECT user_id FROM carlina.library_memberships WHERE library_id = ANY($1::uuid[])) ORDER BY 2, 1`, search.libraries())
}

func (search *search) albums(ctx context.Context) ([]thing, error) {
	return search.things(ctx, "album", `
		SELECT album.album_id::text, album.name, `+MayChangeAlbumSQL+`, album.selection IS NOT NULL FROM carlina.albums AS album
		JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = $2::uuid
		WHERE album.library_id = ANY($1::uuid[]) AND `+VisibleAlbumSQL+` ORDER BY 2, 1`, search.libraries(), search.userID)
}

// folders are found by their own name. The label has the folders above, because
// many are called "Camera". They count with all folders below them.
func (search *search) folders(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT folder.folder_id::text, COALESCE(folder.parent_id::text, ''), CASE WHEN folder.parent_id IS NULL THEN folder.path ELSE ltrim(right(folder.path, -length(top.path)), '/') END
		FROM carlina.source_folders AS folder
		JOIN carlina.source_folders AS top ON top.source_binding_id = folder.source_binding_id AND top.parent_id IS NULL
		WHERE folder.source_binding_id = ANY($1::uuid[]) ORDER BY 3, 1`, search.sources())
	var things []thing
	known, above := map[string]int{}, map[string]string{}
	var id, parent, path string
	if _, err := pgx.ForEachRow(rows, []any{&id, &parent, &path}, func() error {
		name := folderName(path)
		if parent == "" {
			path = name
		}
		known[id], above[id] = len(things), parent
		things = append(things, thing{label: path, search: placenames.Searchable(name), condition: map[string]any{"folder": id, "subfolders": true}})
		return nil
	}); err != nil {
		return nil, err
	}
	for id := range above {
		for folder := id; folder != ""; folder = above[folder] {
			things[known[folder]].keys = append(things[known[folder]].keys, id)
		}
	}
	return things, nil
}

func (search *search) cameras(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `SELECT DISTINCT model, maker FROM `+camerasSQL+` AS camera ORDER BY 1, 2`, search.libraries())
	var things []thing
	known := map[string]int{}
	var model, maker string
	_, err := pgx.ForEachRow(rows, []any{&model, &maker}, func() error {
		label := model
		if !strings.HasPrefix(strings.ToLower(model), strings.ToLower(maker)) {
			label = maker + " " + model
		}
		// The condition does not know capital letters.
		index, found := known[strings.ToLower(label)]
		if !found {
			index = len(things)
			known[strings.ToLower(label)] = index
			things = append(things, thing{label: label, search: placenames.Searchable(label), condition: map[string]any{"camera": label}})
		}
		things[index].keys = append(things[index].keys, model+"\n"+maker)
		return nil
	})
	return things, err
}

// places are the towns with photos, and the regions with all photos of their towns,
// by the names that this person may know.
func (search *search) places(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT used.library_id || ' ' || used.place_id, shown.place_id, shown.name, shown.search,
			COALESCE(region.place_id, shown.place_id), COALESCE(region.name, ''), COALESCE(region.search, '')
		FROM `+usedPlacesSQL+` AS used
		JOIN carlina.library_memberships AS membership ON membership.library_id = used.library_id AND membership.user_id = $2::uuid
		JOIN carlina.places AS place ON place.place_id = used.place_id
		JOIN carlina.places AS shown ON shown.place_id = `+placenames.ShownPlaceSQL+`
		LEFT JOIN carlina.places AS region ON region.place_id = shown.region_id
		ORDER BY shown.name, used.place_id, used.library_id`, search.libraries(), search.userID)
	var things []thing
	known := map[int]int{}
	add := func(key string, id int, name, search string) {
		index, found := known[id]
		if !found {
			index = len(things)
			known[id] = index
			things = append(things, thing{label: name, search: search, condition: map[string]any{"place": id}})
		}
		things[index].keys = append(things[index].keys, key)
	}
	var key, town, townSearch, region, regionSearch string
	var townID, regionID int
	_, err := pgx.ForEachRow(rows, []any{&key, &townID, &town, &townSearch, &regionID, &region, &regionSearch}, func() error {
		// Berlin is a town and a region. The region has all photos of the town.
		if town != region {
			add(key, townID, town, townSearch)
		}
		if region != "" {
			add(key, regionID, region, regionSearch)
		}
		return nil
	})
	return things, err
}

// dates are the years from the first photo to the last one, and their months.
func (search *search) dates(ctx context.Context) ([]thing, error) {
	year := "(SELECT EXTRACT(year FROM photo.taken_at)::integer FROM carlina.listed_photos AS photo WHERE " + search.where + taken.known + " ORDER BY photo.taken_at%s LIMIT 1)"
	rows, _ := search.query(ctx, "SELECT COALESCE("+fmt.Sprintf(year, "")+", 1), COALESCE("+fmt.Sprintf(year, " DESC")+", 0)")
	var first, last int
	if _, err := pgx.ForEachRow(rows, []any{&first, &last}, func() error { return nil }); err != nil {
		return nil, err
	}
	first, last = max(first, firstYear), min(last, lastYear)
	if first > last {
		return nil, nil
	}
	return everyDate()[13*(first-firstYear) : 13*(last+1-firstYear)], nil
}

const firstYear, lastYear = 1800, 2100

// everyDate has each year with its months after it. They are found in English and
// Polish, and as numbers.
var everyDate = sync.OnceValue(func() []thing {
	polish := [][2]string{
		{"styczeń", "stycznia"}, {"luty", "lutego"}, {"marzec", "marca"}, {"kwiecień", "kwietnia"}, {"maj", "maja"}, {"czerwiec", "czerwca"},
		{"lipiec", "lipca"}, {"sierpień", "sierpnia"}, {"wrzesień", "września"}, {"październik", "października"}, {"listopad", "listopada"}, {"grudzień", "grudnia"},
	}
	var dates []thing
	for start := time.Date(firstYear, 1, 1, 0, 0, 0, 0, time.UTC); start.Year() <= lastYear; start = start.AddDate(1, 0, 0) {
		whole := thing{label: start.Format("2006"), search: start.Format("2006"), condition: map[string]any{"taken": start.Format("2006")}}
		var months []thing
		for index, names := range polish {
			month := start.AddDate(0, index, 0)
			key := month.Format("2006-01")
			whole.keys = append(whole.keys, key)
			months = append(months, thing{
				label:     month.Format("January 2006"),
				search:    placenames.Searchable(strings.Join([]string{month.Format("January 2006"), names[0] + month.Format(" 2006"), names[1] + month.Format(" 2006"), key}, "\n")),
				condition: map[string]any{"taken": key}, keys: []string{key},
			})
		}
		dates = append(append(dates, whole), months...)
	}
	return dates
})

// Label names one condition of a selection.
type Label struct {
	// Kind is that of a suggestion, or the name of any other condition.
	Kind string `json:"kind"`
	// Label is missing if the condition says everything itself.
	Label     string          `json:"label,omitempty"`
	Condition json.RawMessage `json:"condition"`
	// Missing says that the thing is gone, or that this person may not see it.
	Missing bool `json:"missing,omitempty"`
}

// kindOf is the kind that has the names for a condition.
var kindOf = map[string]string{"place": "place", "tag": "tag", "uploader": "person", "camera": "camera", "taken": "date", "folder": "folder", "album": "album"}

// Labels names the conditions of a selection, one for each part of an outer "all".
func (repository *Repository) Labels(ctx context.Context, userID, text string) ([]Label, error) {
	labels := []Label{}
	if _, err := ParseSelection(text); err != nil || text == "" {
		return labels, err
	}
	parts := []json.RawMessage{json.RawMessage(text)}
	var outer struct{ All *[]json.RawMessage }
	if err := json.Unmarshal(parts[0], &outer); err == nil && outer.All != nil {
		parts = *outer.All
	}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, Selection{trash: true})
		if err != nil {
			return err
		}
		labels = []Label{}
		for _, part := range parts {
			label, err := search.label(ctx, part)
			if err != nil {
				return fmt.Errorf("name a condition: %w", err)
			}
			labels = append(labels, label)
		}
		return nil
	})
	return labels, err
}

func (search *search) label(ctx context.Context, condition json.RawMessage) (Label, error) {
	var given map[string]json.RawMessage
	if err := json.Unmarshal(condition, &given); err != nil {
		return Label{}, err
	}
	label := Label{Condition: condition}
	for name := range given {
		if !slices.Contains([]string{"subfolders", "below", "from", "best"}, name) {
			label.Kind = name
		}
	}
	var value any
	if err := json.Unmarshal(given[label.Kind], &value); err != nil {
		return Label{}, err
	}
	text, isText := value.(string)
	number, isNumber := value.(float64)
	switch label.Kind {
	case "meaning":
		label.Label = text
		return label, nil
	case "like":
		photos, err := Load(ctx, search.transaction, search.userID, []string{text})
		if label.Missing = len(photos) == 0; !label.Missing {
			label.Label = photos[0].Name
		}
		return label, err
	}
	wanted, hasNames := kindOf[label.Kind]
	if !hasNames {
		return label, nil
	}
	label.Kind = wanted
	switch {
	case wanted == "camera":
		label.Label = text
	case wanted == "date" && isText:
		for layout, shown := range map[string]string{"2006": "2006", "2006-01": "January 2006", time.DateOnly: "2 January 2006"} {
			if date, err := time.Parse(layout, text); err == nil {
				label.Label = date.Format(shown)
			}
		}
	case wanted == "place" && isNumber:
		// The names of places are no secret, only which photos are there.
		names, err := search.ids(ctx, `SELECT name FROM carlina.places WHERE place_id = $1`, int(number))
		if err != nil {
			return Label{}, err
		}
		if label.Missing = len(names) == 0; !label.Missing {
			label.Label = names[0]
		}
	case isText:
		kind := kinds[slices.IndexFunc(kinds, func(kind kind) bool { return kind.name == wanted })]
		things, err := kind.things(search, ctx)
		if err != nil {
			return Label{}, err
		}
		var given pgtype.UUID
		if err := given.Scan(text); err != nil {
			return Label{}, err
		}
		id := given.String()
		index := slices.IndexFunc(things, func(thing thing) bool {
			return thing.keys[0] == id || wanted == "tag" && slices.Contains(thing.keys, id)
		})
		if index >= 0 && !things[index].known {
			photos, err := search.count(ctx, things[index].condition, 1)
			if err != nil {
				return Label{}, err
			}
			if photos == 0 {
				index = -1
			}
		}
		if label.Missing = index < 0; !label.Missing {
			label.Label = things[index].label
		}
	}
	return label, nil
}
