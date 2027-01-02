package photolist

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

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
	// Exact says that one of its names is just what somebody has typed.
	Exact bool `json:"exact,omitempty"`
	// Unused says that this person sees no photo with it. Only tags come without
	// one, and only where somebody looks for a tag to give.
	Unused bool `json:"unused,omitempty"`
}

const (
	// maximumSuggestions leaves room for one of each kind.
	maximumSuggestions = 9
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
	// keys are what the SQL of the kind calls it, its own ID first if it has one. A
	// region has those of all its places, and a tag or a folder those of all below it.
	keys []string
	// same is how many of the first keys are the thing itself. Tags of the same name are one.
	same int
	// known says that this person may know the name also without a photo.
	known bool
	// ready says that it is a tag which can be given to a photo.
	ready bool
	// smart says that the SQL of the kind does not know the photos.
	smart bool
	// source says that it is a whole source.
	source bool
	// inWords are the words that stand for a period, between spaces.
	inWords string
}

// kinds are in the order in which equally good suggestions come.
var kinds = []kind{
	{"place", (*search).places, "location.library_id || ' ' || location.place_id", "JOIN carlina.asset_locations AS location USING (revision_id)"},
	{"tag", (*search).tags, "given.tag_id::text", "JOIN carlina.photo_tags AS given USING (asset_id)"},
	{"person", (*search).people, "member.person_id::text", "JOIN carlina.person_faces AS member ON member.asset_id = photo.asset_id AND NOT member.again"},
	{"uploader", (*search).uploaders, "COALESCE(upload.actor_user_id, source_binding.created_by)::text", `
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
	// rank is how well it fits, or without a text its place among those of its kind.
	rank int
	// often is in how many photos of the sample it is.
	often int
	// photos is how many have it, 0 before they are counted.
	photos int
}

// anyTag asks for tags also before their first photo, for somebody who wants to give one.
const anyTag = "any-tag"

// unusedToo says whether it is worth saying without any photo.
func (thing thing) unusedToo(text, wanted string) bool {
	return thing.ready && wanted == anyTag && text != ""
}

// Suggestions returns the best things for a text that somebody has typed, or the
// most frequent ones without a text. wanted limits them to one kind, or is anyTag.
func (repository *Repository) Suggestions(ctx context.Context, userID, text, wanted string, selection Selection) ([]Suggestion, error) {
	if wanted != "" && wanted != "meaning" && wanted != anyTag && !slices.ContainsFunc(kinds, func(kind kind) bool { return kind.name == wanted }) {
		return nil, InputError(fmt.Sprintf("there are no suggestions of the kind %.40q", wanted))
	}
	sentence, canHaveMeaning := searchText(text)
	text = placenames.Searchable(strings.Join(strings.Fields(text), " "))
	var suggestions []Suggestion
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		suggestions = []Suggestion{} // This can be another round.
		search, err := newSearch(ctx, transaction, repository, userID, selection)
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
			if one.photos > 0 || one.unusedToo(text, wanted) {
				best = append(best, one)
			}
		}
		if text != "" {
			slices.SortStableFunc(best, func(a, b candidate) int { return cmp.Or(cmp.Compare(a.rank, b.rank), cmp.Compare(b.photos, a.photos)) })
		}
		for _, one := range best {
			unused := one.photos == 0
			// The best 500 photos with a tag are others than those with the tag among
			// the best 500, so their number would be wrong.
			if one.photos > maximumCount || len(search.rankings) > 0 {
				one.photos = 0
			}
			suggestions = append(suggestions, Suggestion{
				Kind: one.kind, Label: one.label, Condition: one.condition, Photos: one.photos, Exact: text != "" && one.rank == exactly, Unused: unused,
			})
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
		if wanted != "" && wanted != kind.name && (wanted != anyTag || kind.name != "tag") {
			continue
		}
		things, err := kind.things(search, ctx)
		if err != nil {
			return nil, err
		}
		for _, thing := range things {
			if rank := fits(thing.search, text); rank < nowhere {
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
				// A photo can have a tag and another one below it.
				photos := map[string]bool{}
				for _, key := range one.keys {
					for _, photo := range often[key] {
						photos[photo] = true
					}
				}
				one.often = len(photos)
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
		return one.often == 0 && !one.smart && (text == "" || len(sample) < sampleSize) && !one.unusedToo(text, wanted)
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

// How well a name fits what somebody has typed, the best first.
const (
	exactly = iota
	atTheBeginning
	atAWord
	anywhere
	nowhere
)

// fits says how well the best of the names in a text fits.
func fits(names, typed string) int {
	switch {
	case strings.Contains("\n"+names+"\n", "\n"+typed+"\n"):
		return exactly
	case strings.Contains("\n"+names, "\n"+typed):
		return atTheBeginning
	case strings.Contains(names, " "+typed):
		return atAWord
	case strings.Contains(names, typed):
		return anywhere
	}
	return nowhere
}

func (search *search) sample(ctx context.Context) ([]string, error) {
	rows, _ := search.query(ctx, fmt.Sprintf(`
		SELECT photo.asset_id::text FROM carlina.listed_photos AS photo WHERE %s ORDER BY photo.asset_id LIMIT %d`, search.where, sampleSize))
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// often returns which of some photos each thing of a kind has.
func (search *search) often(ctx context.Context, kind kind, photos []string) (map[string][]string, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT COALESCE(`+kind.key+`, ''), array_agg(photo.asset_id::text) FROM carlina.listed_photos AS photo `+kind.joins+`
		WHERE photo.asset_id = ANY($1::uuid[]) GROUP BY 1`, photos)
	often := map[string][]string{}
	var key string
	var having []string
	_, err := pgx.ForEachRow(rows, []any{&key, &having}, func() error {
		often[key] = slices.Clone(having)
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

// tags are one for each name, as in lists. Every member of a library may see the
// tags that it has. The keywords of files are only on their photos. Like a folder, a tag
// has the photos of all tags below it, so whoever leaves out documents does not get
// receipts. The groups at the top are no tags and have no photos.
func (search *search) tags(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT tag_id::text, name, called, from_file, deprecated, depth > 0, ancestors::text[]
		FROM `+phototags.NamesSQL+` AS tag WHERE library_id = ANY($1::uuid[]) ORDER BY called, from_file, deprecated, tag_id`, search.libraries())
	var things []thing
	type below struct {
		id    string
		above []string
	}
	var nested []below
	known := map[string]int{} // where the thing of a tag is
	var id, name, called, last string
	var fromFile, deprecated, isTag, hasTag bool
	var ancestors []string
	if _, err := pgx.ForEachRow(rows, []any{&id, &name, &called, &fromFile, &deprecated, &isTag, &ancestors}, func() error {
		if len(things) == 0 || called != last {
			things = append(things, thing{label: name, search: placenames.Searchable(name), condition: map[string]any{"tag": id}})
			last, hasTag = called, false
		}
		one := &things[len(things)-1]
		one.keys, one.same = append(one.keys, id), one.same+1
		one.known = one.known || !fromFile
		one.ready = one.ready || !fromFile && !deprecated && isTag
		if isTag {
			if !hasTag {
				one.condition, hasTag = map[string]any{"tag": id, "below": true}, true
			}
			known[id] = len(things) - 1
		}
		if len(ancestors) != 0 {
			nested = append(nested, below{id, slices.Clone(ancestors)})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, one := range nested {
		for _, ancestor := range one.above {
			if index, isTag := known[ancestor]; isTag {
				things[index].keys = append(things[index].keys, one.id)
			}
		}
	}
	return things, nil
}

func (search *search) uploaders(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT user_id::text, display_name FROM carlina.users
		WHERE user_id IN (SELECT user_id FROM carlina.library_memberships WHERE library_id = ANY($1::uuid[])) ORDER BY 2, 1`, search.libraries())
	var things []thing
	var id, name string
	_, err := pgx.ForEachRow(rows, []any{&id, &name}, func() error {
		things = append(things, thing{label: name, search: placenames.Searchable(name), condition: map[string]any{"uploader": id}, keys: []string{id}})
		return nil
	})
	return things, err
}

// albums say in which library they are, or who made them, if there are two of the
// same name.
func (search *search) albums(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT album.album_id::text, album.name, `+MayChangeAlbumSQL+`, album.selection IS NOT NULL, library.name, maker.display_name FROM carlina.albums AS album
		JOIN carlina.library_memberships AS membership ON membership.library_id = album.library_id AND membership.user_id = $2::uuid
		JOIN carlina.libraries AS library ON library.library_id = album.library_id
		JOIN carlina.users AS maker ON maker.user_id = album.created_by
		WHERE album.library_id = ANY($1::uuid[]) AND `+VisibleAlbumSQL+` ORDER BY 2, 1`, search.libraries(), search.userID)
	var things []thing
	var libraries, makers []string
	var id, name, library, maker string
	var known, smart bool
	_, err := pgx.ForEachRow(rows, []any{&id, &name, &known, &smart, &library, &maker}, func() error {
		things = append(things, thing{label: name, search: placenames.Searchable(name), condition: map[string]any{"album": id}, keys: []string{id}, known: known, smart: smart})
		libraries, makers = append(libraries, library), append(makers, maker)
		return nil
	})
	distinguish(things, libraries)
	distinguish(things, makers)
	return things, err
}

// folders are found by their own name. The label has the folders above, because
// many are called "Camera", and says in which source they are if there are still
// two of the same name. They count with all folders below them.
func (search *search) folders(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT folder.folder_id::text, COALESCE(folder.parent_id::text, ''), CASE WHEN folder.parent_id IS NULL THEN folder.path ELSE ltrim(right(folder.path, -length(top.path)), '/') END,
			top.path, `+rootIDSQL+`, owner.display_name, library.name
		FROM carlina.source_folders AS folder
		JOIN carlina.source_folders AS top ON top.source_binding_id = folder.source_binding_id AND top.parent_id IS NULL
		JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = folder.source_binding_id
		JOIN carlina.users AS owner ON owner.user_id = source_binding.created_by
		JOIN carlina.libraries AS library ON library.library_id = source_binding.library_id
		WHERE folder.source_binding_id = ANY($1::uuid[]) AND NOT folder.in_trash ORDER BY 3, 1`, search.sources())
	var things []thing
	known, above := map[string]int{}, map[string]string{}
	var tops, owners, libraries []string
	var id, parent, path, top, rootID, owner, library string
	if _, err := pgx.ForEachRow(rows, []any{&id, &parent, &path, &top, &rootID, &owner, &library}, func() error {
		name := search.folderName(path, rootID)
		if parent == "" {
			path = name
		}
		known[id], above[id] = len(things), parent
		things = append(things, thing{label: path, search: placenames.Searchable(name), condition: map[string]any{"folder": id, "subfolders": true}, source: parent == "", keys: []string{id}})
		tops, owners, libraries = append(tops, search.folderName(top, rootID)), append(owners, owner), append(libraries, library)
		return nil
	}); err != nil {
		return nil, err
	}
	for _, distinctions := range [][]string{tops, owners, libraries} {
		distinguish(things, distinctions)
	}
	for id := range above {
		for folder := above[id]; folder != ""; folder = above[folder] {
			things[known[folder]].keys = append(things[known[folder]].keys, id)
		}
	}
	return things, nil
}

// distinguish adds something to the labels that are there more than once, if it
// tells them apart.
func distinguish(things []thing, by []string) {
	differences := map[string]map[string]bool{}
	for index, thing := range things {
		if differences[thing.label] == nil {
			differences[thing.label] = map[string]bool{}
		}
		differences[thing.label][by[index]] = true
	}
	for index := range things {
		if thing := &things[index]; len(differences[thing.label]) > 1 && by[index] != "" && thing.label != by[index] {
			thing.label += " (" + by[index] + ")"
		}
	}
}

// cameras are found by the model alone and with the maker. A maker of several
// cameras has the photos of all of them.
func (search *search) cameras(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `SELECT DISTINCT model, maker FROM `+camerasSQL+` AS camera ORDER BY 1, 2`, search.libraries())
	var things []thing
	type brand struct {
		name    string
		cameras []int
		keys    []string
	}
	known, brands := map[string]int{}, map[string]brand{}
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
			things = append(things, thing{label: label, search: placenames.Searchable(label + "\n" + model), condition: map[string]any{"camera": label}})
		}
		key := model + "\n" + maker
		things[index].keys = append(things[index].keys, key)
		made := brands[strings.ToLower(maker)]
		made.name, made.keys = cmp.Or(made.name, maker), append(made.keys, key)
		if !slices.Contains(made.cameras, index) {
			made.cameras = append(made.cameras, index)
		}
		brands[strings.ToLower(maker)] = made
		return nil
	})
	for _, name := range slices.Sorted(maps.Keys(brands)) {
		_, isCamera := known[name]
		if made := brands[name]; name != "" && !isCamera && len(made.cameras) > 1 {
			things = append(things, thing{label: made.name, search: placenames.Searchable(made.name), condition: map[string]any{"camera": made.name}, keys: made.keys})
		}
	}
	return things, err
}

// places are the towns with photos, and the regions and countries with all photos
// of their towns, by the names that this person may know. If there are two of the
// same name, their labels say where they are.
func (search *search) places(ctx context.Context) ([]thing, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT used.library_id || ' ' || used.place_id, shown.place_id, shown.name, shown.search,
			COALESCE(region.place_id, shown.place_id), COALESCE(region.name, ''), COALESCE(region.search, ''), shown.country
		FROM `+usedPlacesSQL+` AS used
		JOIN carlina.library_memberships AS membership ON membership.library_id = used.library_id AND membership.user_id = $2::uuid
		JOIN carlina.places AS place ON place.place_id = used.place_id
		JOIN carlina.places AS shown ON shown.place_id = `+placenames.ShownPlaceSQL+`
		LEFT JOIN carlina.places AS region ON region.place_id = shown.region_id
		ORDER BY shown.name, used.place_id, used.library_id`, search.libraries(), search.userID)
	var things []thing
	var within []string
	known := map[any]int{}
	add := func(key, kind string, id any, name, search, in string) {
		index, found := known[id]
		if !found {
			index = len(things)
			known[id] = index
			things = append(things, thing{label: name, search: search, condition: map[string]any{kind: id}})
			within = append(within, in)
		}
		things[index].keys = append(things[index].keys, key)
	}
	var key, town, townSearch, region, regionSearch, code string
	var townID, regionID int
	_, err := pgx.ForEachRow(rows, []any{&key, &townID, &town, &townSearch, &regionID, &region, &regionSearch, &code}, func() error {
		country, found := countries()[code]
		// Berlin is a town and a region. The region has all photos of the town.
		if town != region {
			add(key, "place", townID, town, townSearch, cmp.Or(region, country.name))
		}
		if region != "" {
			add(key, "place", regionID, region, regionSearch, country.name)
		}
		if found {
			add(key, "country", code, country.name, country.search, "")
		}
		return nil
	})
	distinguish(things, within)
	return things, err
}

type country struct {
	name string
	// search has all names, as in things.
	search string
}

// countries are all by their code.
var countries = sync.OnceValue(func() map[string]country {
	english, polish := display.English.Regions(), display.Polish.Regions()
	others := map[string]string{"GB": "UK", "NL": "Holland", "US": "USA"}
	all := map[string]country{}
	for first := 'A'; first <= 'Z'; first++ {
		for second := 'A'; second <= 'Z'; second++ {
			code := string([]rune{first, second})
			if region, err := language.ParseRegion(code); err == nil && region.IsCountry() && region.String() == code {
				name := english.Name(region)
				all[code] = country{name, placenames.Searchable(name + "\n" + polish.Name(region) + "\n" + others[code])}
			}
		}
	}
	return all
})

// countriesNamed returns the codes of the countries whose name begins with a text,
// or has a word that does.
func countriesNamed(typed string) []string {
	var codes []string
	for code, country := range countries() {
		if fits(country.search, typed) <= atAWord {
			codes = append(codes, code)
		}
	}
	return codes
}

// dates are the years from the first photo to the last one, with their months and
// seasons.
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
	// The winter of the year before comes right before the first year, and goes on into it.
	return everyDate()[max(0, datesInYear*(first-firstYear)-1) : datesInYear*(last+1-firstYear)], nil
}

const (
	firstYear, lastYear = 1800, 2100
	datesInYear         = 1 + 12 + 4
)

// everyDate has each year with its months and seasons after it. They are found in
// English and Polish, and months also by their first three letters and as numbers.
var everyDate = sync.OnceValue(func() []thing {
	polish := [][2]string{
		{"styczeń", "stycznia"}, {"luty", "lutego"}, {"marzec", "marca"}, {"kwiecień", "kwietnia"}, {"maj", "maja"}, {"czerwiec", "czerwca"},
		{"lipiec", "lipca"}, {"sierpień", "sierpnia"}, {"wrzesień", "września"}, {"październik", "października"}, {"listopad", "listopada"}, {"grudzień", "grudnia"},
	}
	yearly := []struct{ season, name, others string }{
		{"spring", "Spring", "wiosna"}, {"summer", "Summer", "lato"}, {"autumn", "Autumn", "fall jesień"}, {"winter", "Winter", "zima"},
	}
	short := func(name string) string { return string([]rune(name)[:3]) }
	var dates []thing
	for start := time.Date(firstYear, 1, 1, 0, 0, 0, 0, time.UTC); start.Year() <= lastYear; start = start.AddDate(1, 0, 0) {
		year := start.Format("2006")
		whole := thing{label: year, search: year, condition: map[string]any{"taken": year}, inWords: " " + year + " "}
		var months []thing
		for index, names := range polish {
			month := start.AddDate(0, index, 0)
			key := month.Format("2006-01")
			whole.keys = append(whole.keys, key)
			months = append(months, thing{
				label: month.Format("January 2006"),
				search: placenames.Searchable(strings.Join([]string{
					month.Format("January 2006"), names[0] + " " + year, names[1] + " " + year, month.Format("Jan 2006"), short(names[0]) + " " + year, key,
				}, "\n")),
				condition: map[string]any{"taken": key}, keys: []string{key},
				inWords: placenames.Searchable(strings.Join([]string{"", month.Format("January 2006"), names[0], year, names[1], year, key, ""}, " ")),
			})
		}
		dates = append(append(dates, whole), months...)
		for _, one := range yearly {
			first := start.AddDate(0, int(seasons[one.season])-1, 0)
			label, search := one.name+" "+year, one.name+" "+year
			for other := range strings.FieldsSeq(one.others) {
				search += "\n" + other + " " + year
			}
			if one.season == "winter" {
				label += first.AddDate(1, 0, 0).Format("/06")
			}
			dates = append(dates, thing{
				label: label, search: placenames.Searchable(search), condition: map[string]any{"taken": year + "-" + one.season},
				keys:    []string{first.Format("2006-01"), first.AddDate(0, 1, 0).Format("2006-01"), first.AddDate(0, 2, 0).Format("2006-01")},
				inWords: placenames.Searchable(" " + strings.ToLower(one.name) + " " + one.others + " "),
			})
		}
	}
	return dates
})

// months are the first moments of those that dates have as keys.
func months(keys []string) []time.Time {
	starts := make([]time.Time, 0, len(keys))
	for _, key := range keys {
		if start, err := time.Parse("2006-01", key); err == nil {
			starts = append(starts, start)
		}
	}
	return starts
}

// Label names one condition of a selection.
type Label struct {
	// Kind is that of a suggestion, or the name of any other condition.
	Kind string `json:"kind"`
	// Label is missing if the condition says everything itself.
	Label     string          `json:"label,omitempty"`
	Condition json.RawMessage `json:"condition"`
	// Missing says that the thing is gone, or that this person may not see it.
	Missing bool `json:"missing,omitempty"`
	// Or says that a photo needs either this one or the one before.
	Or bool `json:"or,omitempty"`
	// Not says that the condition leaves out what the label names.
	Not bool `json:"not,omitempty"`
}

// kindOf is the kind that has the names for a condition.
var kindOf = map[string]string{"place": "place", "country": "place", "tag": "tag", "person": "person", "uploader": "uploader", "camera": "camera", "taken": "date", "folder": "folder", "album": "album"}

// Labels names the conditions of a selection, one for each part of an outer "all",
// and one for each of the alternatives in it.
func (repository *Repository) Labels(ctx context.Context, userID, text string) ([]Label, error) {
	labels := []Label{}
	if _, err := ParseSelection(text); err != nil || text == "" {
		return labels, err
	}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository, userID, Selection{trash: true})
		if err != nil {
			return err
		}
		labels, err = search.labels(ctx, json.RawMessage(text))
		return err
	})
	return labels, err
}

func (search *search) labels(ctx context.Context, selection json.RawMessage) ([]Label, error) {
	inside := func(condition json.RawMessage, name string) []json.RawMessage {
		var given map[string]json.RawMessage
		var parts []json.RawMessage
		if json.Unmarshal(condition, &given) != nil || json.Unmarshal(given[name], &parts) != nil {
			return []json.RawMessage{condition}
		}
		return parts
	}
	labels := []Label{}
	for _, part := range inside(selection, "all") {
		for index, one := range inside(part, "any") {
			label, err := search.label(ctx, one)
			if err != nil {
				return nil, fmt.Errorf("name a condition: %w", err)
			}
			label.Or = index > 0
			labels = append(labels, label)
		}
	}
	return labels, nil
}

func (search *search) label(ctx context.Context, condition json.RawMessage) (Label, error) {
	var given map[string]json.RawMessage
	if err := json.Unmarshal(condition, &given); err != nil {
		return Label{}, err
	}
	if inside, leavesOut := given["not"]; leavesOut {
		label, err := search.label(ctx, inside)
		if label.Not || slices.Contains([]string{"all", "any"}, label.Kind) {
			label = Label{Kind: "not"} // no single thing
		}
		label.Condition, label.Not = condition, true
		return label, err
	}
	label := Label{Condition: condition}
	for name := range given {
		if !slices.Contains([]string{"subfolders", "below", "from", "best", "good"}, name) {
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
	named := label.Kind
	label.Kind = wanted
	switch {
	case named == "person":
		if !isText {
			return label, nil // no person, but the faces without a name
		}
		var err error
		label.Label, err = search.personLabel(ctx, text)
		if errors.Is(err, ErrNotFound) {
			label.Missing, err = true, nil
		}
		return label, err
	case named == "country":
		country, found := countries()[strings.ToUpper(text)]
		label.Label, label.Missing = country.name, !found
	case wanted == "camera":
		label.Label = text
	case wanted == "date" && isText:
		for layout, shown := range map[string]string{"2006": "2006", "2006-01": "January 2006", time.DateOnly: "2 January 2006"} {
			if date, err := time.Parse(layout, text); err == nil {
				label.Label = date.Format(shown)
			}
		}
		for _, date := range everyDate() {
			if label.Label == "" && date.condition.(map[string]any)["taken"] == text {
				label.Label = date.label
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
			return slices.Contains(thing.keys[:max(thing.same, 1)], id)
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
