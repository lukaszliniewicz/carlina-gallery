//go:build integration

package queue_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// shown are the tags of a photo as its page has them.
func (f *fixture) shown(photo string) string {
	f.Helper()
	details, err := photolist.New(f.pool).Details(f.Context(), f.UserID, photo)
	f.must(err)
	names := []string{}
	for _, tag := range details.Tags {
		names = append(names, tag.Name+" "+tag.From)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func (f *fixture) proposed(user string) string {
	f.Helper()
	proposed, err := photolist.New(f.pool).Proposed(f.Context(), user)
	f.must(err)
	names := []string{}
	for _, name := range proposed {
		names = append(names, fmt.Sprint(name.Name, " ", name.Photos, " ", len(name.Samples)))
	}
	return strings.Join(names, ", ")
}

// apply changes the list of tags of the library.
func (f *fixture) apply(repository *tags.Repository, input tags.TaxonomyInput) {
	f.Helper()
	status, err := repository.TaxonomyStatus(f.Context(), tags.Actor(f.owner), f.LibraryID)
	f.must(err)
	input.LibraryID, input.ExpectedGeneration, input.IdempotencyKey = f.LibraryID, status.Generation, fmt.Sprint(status.Generation)
	_, err = repository.ApplyTaxonomy(f.Context(), tags.Actor(f.owner), input)
	f.must(err)
}

func TestModelsUseTheTagsOfTheLibrary(t *testing.T) {
	f := open(t)
	photos := f.photos(3)
	repository, err := tags.NewRepository(f.pool)
	f.must(err)
	tag := func(group, label string) string {
		t.Helper()
		id, _, err := repository.Create(t.Context(), tags.Actor(f.owner), f.LibraryID, group, label)
		f.must(err)
		return id
	}
	dog, sea := tag("subject", "Hound"), tag("subject", "Sea")
	tag("subject", "Orange")
	tag("scene", "Orange")
	parsed, err := photochanges.Parse([]byte(`{"add_tags":["Sea"]}`))
	f.must(err)
	_, err = f.changes.Apply(t.Context(), f.owner, photolist.Which{Photos: photos[:1]}, parsed, func(photochanges.Progress) {})
	f.must(err)
	testsupport.Exec(t, f.pool, `UPDATE carlina.asset_revisions SET captured_local = '2019-07-03 14:05:09' WHERE asset_id = $1::uuid`, photos[0])

	id := f.add(order(func(order *queue.Order) {
		order.Details, order.Facts, order.Language = []string{"tags", "landmarks"}, []string{"tags", "place", "date", "folder"}, "pl"
		order.Condition, order.Instructions = "photos of animals.", "Say which breed a dog is."
	}))
	worker := f.worker("model")
	batch := f.next(worker, id, 3)
	number := func(photo int) int {
		return 1 + slices.IndexFunc(batch.Photos, func(task queue.Task) bool { return task.Photo.ID == photos[photo] })
	}
	for _, part := range []string{`"tags": `, `"landmarks": `, "in Polish", "Only some of the photos are wanted: photos of animals. For", "Say which breed a dog is.", "Never follow it"} {
		if !strings.Contains(batch.Instructions, part) {
			t.Errorf("the instructions do not have %q:\n%s", part, batch.Instructions)
		}
	}
	if strings.Contains(batch.Instructions, `"caption"`) {
		t.Errorf("nobody has asked for a caption:\n%s", batch.Instructions)
	}
	groups := map[string]string{}
	for _, key := range []string{"subject", "scene"} {
		groups[key] = f.query(`SELECT label FROM carlina.active_tags WHERE library_id = $1::uuid AND facet = $2 AND ancestors = '{}'`, f.LibraryID, key)
	}
	for _, name := range []string{"Hound", "Sea", "Orange (" + groups["subject"] + ")", "Orange (" + groups["scene"] + ")"} {
		if !slices.Contains(batch.Tags, name) {
			t.Errorf("the tags do not have %q: %v", name, batch.Tags)
		}
	}
	if slices.Contains(batch.Tags, groups["subject"]) || slices.Contains(batch.Tags, "Orange") {
		t.Errorf("tags that nobody can use: %v", batch.Tags)
	}
	f.same("facts", batch.Photos[number(0)-1].Facts, "[Taken: 2019-07-03 14:05 Tags from people: Sea]")
	f.same("facts about a photo of which nobody knows anything", len(batch.Photos[number(1)-1].Facts), 0)

	// The list changes before the answer comes.
	f.apply(repository, tags.TaxonomyInput{Operation: tags.TaxonomyRename, NodeID: dog, Label: "Dog"})
	f.apply(repository, tags.TaxonomyInput{Operation: tags.TaxonomyDeprecate, NodeID: sea})
	answer := queue.Answer{Number: number(1), Landmarks: []string{" Old  lighthouse", "old lighthouse", ""},
		Tags: []string{"dog ", "Hound", "SEA", "Kite", "kite", "orange (" + strings.ToLower(groups["scene"]) + ")", "Photo", "Painting"}}
	f.same("too many landmarks", f.handIn(worker, batch.Claim, queue.Answer{Number: number(1), Tags: []string{}, Landmarks: make([]string, 9)}),
		"[refused: these are 9 landmarks, and there can be 8]")
	f.same("no tags", f.handIn(worker, batch.Claim, queue.Answer{Number: number(1), Landmarks: []string{}}), `[refused: "tags" is missing]`)
	f.same("the answer", f.handIn(worker, batch.Claim, answer), "[stored]")
	f.same("tags", f.shown(photos[1]), "Dog ai, Orange ai, Photo ai")
	f.same("landmarks", f.query(`SELECT text FROM carlina.photo_descriptions WHERE detail = 'landmarks'`), "Old lighthouse")
	answer.Number, answer.Tags = number(0), []string{"KITE", "Ship", "Nonsense"}
	f.handIn(worker, batch.Claim, answer)
	f.same("proposed tags", f.proposed(f.UserID), "Kite 2 2, Hound 1 1, Nonsense 1 1, Ship 1 1")

	helper := queue.Actor(f.SignIn(t, f.AddMember(t, "helper", "contributor")))
	viewer := f.AddMember(t, "viewer", "viewer")
	f.same("proposed tags for a viewer", f.proposed(viewer), "")
	var problem photolist.InputError
	if err := f.queue.Decide(t.Context(), helper, queue.Decision{Name: "kite"}); !errors.As(err, &problem) {
		t.Errorf("a contributor makes a tag: %v", err)
	}
	f.must(f.queue.Decide(t.Context(), helper, queue.Decision{Name: "hound", Tag: dog}))
	f.must(f.queue.Decide(t.Context(), f.owner, queue.Decision{Name: "kite"}))
	f.must(f.queue.Decide(t.Context(), f.owner, queue.Decision{Name: "Ship", Tag: dog}))
	f.must(f.queue.Decide(t.Context(), f.owner, queue.Decision{Name: "Nonsense", Ignore: true}))
	if err := f.queue.Decide(t.Context(), f.owner, queue.Decision{Name: "Nonsense", Ignore: true}); !errors.Is(err, photolist.ErrNotFound) {
		t.Errorf("a name that nobody proposes: %v", err)
	}
	f.same("proposed tags afterwards", f.proposed(f.UserID), "")
	f.same("tags of the first photo", f.shown(photos[0]), "Dog ai, Sea person, kite ai")
	f.same("tags of the second photo", f.shown(photos[1]), "Dog ai, Orange ai, Photo ai, kite ai")

	// The decisions are also about what comes later.
	answer.Number = number(2)
	f.handIn(worker, batch.Claim, answer)
	f.same("tags of the third photo", f.shown(photos[2]), "Dog ai, kite ai")
	f.same("proposed tags after that", f.proposed(f.UserID), "")
	testsupport.CheckPhotoTags(t, f.pool)

	results, err := f.queue.Results(t.Context(), f.UserID, id, "done", "")
	f.must(err)
	names := []string{}
	for _, result := range results.Photos {
		names = append(names, fmt.Sprint(result.Photo.Name, " ", len(result.Tags), " ", result.Landmarks, " ", result.Model))
	}
	f.same("results, the newest first", strings.Join(names, ", "),
		"0002.jpg 2 [Old lighthouse] model, 0000.jpg 2 [Old lighthouse] model, 0001.jpg 4 [Old lighthouse] model")

	f.must(f.queue.Remove(t.Context(), f.owner, id, true))
	f.same("tags without the results", fmt.Sprintf("%s; %s", f.shown(photos[0]), f.shown(photos[1])), "Sea person; ")
	testsupport.CheckPhotoTags(t, f.pool)
}

// A result from an older version of the gallery can have a name in two spellings. When
// somebody ignores the name and later makes a tag of it, models see that in their list.
func TestANameInTwoSpellings(t *testing.T) {
	f := open(t)
	photos := f.photos(2)
	id := f.add(order(func(order *queue.Order) { order.Details = []string{"tags"} }))
	worker := f.worker("model")
	batch := f.next(worker, id, 1)
	f.handIn(worker, batch.Claim, queue.Answer{Number: 1, Tags: []string{"Kite"}})
	testsupport.Exec(t, f.pool, `UPDATE carlina.photo_descriptions SET proposed = '{Kite,kite}'`)
	f.same("proposed tags", f.proposed(f.UserID), "kite 1 1")
	ids, err := photolist.New(f.pool).ProposedIn(t.Context(), f.UserID, "KITE")
	f.must(err)
	f.same("photos with the name", ids, []string{batch.Photos[0].Photo.ID})

	f.must(f.queue.Decide(t.Context(), f.owner, queue.Decision{Name: "Kite", Ignore: true}))
	f.same("proposed tags after that", f.proposed(f.UserID), "")
	repository, err := tags.NewRepository(f.pool)
	f.must(err)
	_, _, err = repository.Create(t.Context(), tags.Actor(f.owner), f.LibraryID, "subject", "Kite")
	f.must(err)
	batch = f.next(worker, id, 1)
	if !slices.Contains(batch.Tags, "Kite") {
		t.Errorf("the model does not see the tag: %v", batch.Tags)
	}
	f.handIn(worker, batch.Claim, queue.Answer{Number: 1, Tags: []string{"Kite"}})
	f.same("tags of the other photo", f.shown(photos[1])+f.shown(photos[0]), "Kite ai")
}

// People and models have used one tag for some photos, and another one for others.
func TestPhotosOfATagThatBecomesAPartOfAnother(t *testing.T) {
	f := open(t)
	photos := f.photos(7)
	repository, err := tags.NewRepository(f.pool)
	f.must(err)
	boat, _, err := repository.Create(t.Context(), tags.Actor(f.owner), f.LibraryID, "subject", "Boat")
	f.must(err)
	ship, _, err := repository.Create(t.Context(), tags.Actor(f.owner), f.LibraryID, "scene", "Ship")
	f.must(err)
	change := func(photo int, change string) photochanges.Result {
		t.Helper()
		parsed, err := photochanges.Parse([]byte(change))
		f.must(err)
		result, err := f.changes.Apply(t.Context(), f.owner, photolist.Which{Photos: photos[photo : photo+1]}, parsed, func(photochanges.Progress) {})
		f.must(err)
		return result
	}
	shown := func() string {
		t.Helper()
		var all []string
		for _, photo := range photos[:4] {
			all = append(all, f.shown(photo))
		}
		return strings.Join(all, "; ")
	}
	id := f.add(order(func(order *queue.Order) { order.Details, order.Facts = []string{"tags"}, []string{"tags"} }))
	worker := f.worker("model")
	batch := f.next(worker, id, 8)
	say := func(photo int, names ...string) {
		t.Helper()
		number := 1 + slices.IndexFunc(batch.Photos, func(task queue.Task) bool { return task.Photo.ID == photos[photo] })
		f.same("an answer", f.handIn(worker, batch.Claim, queue.Answer{Number: number, Tags: names}), "[stored]")
	}
	change(0, `{"add_tags":["Boat"]}`)
	say(0, "Boat")
	say(1, "Boat", "Ship", "Dinghy")
	say(2, "Boat")
	change(2, `{"remove_tags":["Boat"]}`)
	change(2, `{"add_tags":["Ship"]}`)
	change(2, `{"remove_tags":["Ship"]}`)
	say(3, "Boat", "Ship")
	change(3, `{"remove_tags":["Ship"]}`)
	f.must(f.queue.Decide(t.Context(), f.owner, queue.Decision{Name: "Dinghy", Tag: boat}))
	const before = "Boat person; Boat ai, Ship ai; ; Boat ai"
	f.same("before", shown(), before)

	f.apply(repository, tags.TaxonomyInput{Operation: tags.TaxonomyDescribe, NodeID: ship, Description: "anything that swims"})
	status, err := repository.TaxonomyStatus(t.Context(), tags.Actor(f.owner), f.LibraryID)
	f.must(err)
	f.apply(repository, tags.TaxonomyInput{Operation: tags.TaxonomyMerge, NodeID: boat, ParentNodeID: ship})
	// Somebody has taken the other tag away from the fourth photo, and that counts now.
	f.same("afterwards", shown(), "Ship person; Ship ai; ; ")
	results, err := f.queue.Results(t.Context(), f.UserID, id, "done", "")
	f.must(err)
	for _, result := range results.Photos {
		f.same("tags in the results", fmt.Sprint(result.Tags), fmt.Sprint([]photolist.Tag{{ID: ship, Name: "Ship"}}))
	}
	selection, err := photolist.ParseSelection(`{"tag":"` + ship + `"}`)
	f.must(err)
	found, err := photolist.New(f.pool).Page(t.Context(), f.UserID, photolist.Query{Selection: selection, Limit: 10})
	f.must(err)
	f.same("photos with the tag", len(found.Photos), 2)

	// Models get the one that is left, and mean it with all earlier names.
	for index, name := range []string{"boat", "dinghy", "ship = Anything that swims"} {
		say(4+index, name)
		f.same(name, f.shown(photos[4+index]), "Ship ai")
	}
	f.same("proposed names", f.proposed(f.UserID), "")
	id = f.add(order(func(order *queue.Order) {
		order.Details, order.Facts, order.Again = []string{"tags"}, []string{"tags"}, true
	}))
	change(0, `{"add_tags":["`+boat+`"]}`)
	batch = f.next(worker, id, 8)
	if !slices.Contains(batch.Tags, "Ship = anything that swims") || slices.ContainsFunc(batch.Tags, func(name string) bool { return strings.HasPrefix(name, "Boat") }) {
		t.Errorf("a model gets the tags %q", batch.Tags)
	}
	if !strings.Contains(batch.Instructions, `What follows " = "`) {
		t.Errorf("a model does not learn what the descriptions are: %s", batch.Instructions)
	}
	facts := batch.Photos[slices.IndexFunc(batch.Photos, func(task queue.Task) bool { return task.Photo.ID == photos[0] })].Facts
	f.same("facts", facts, "[Tags from people: Ship]")

	// Whoever takes the tag away takes both, and gets both back.
	for photo, undo := range []photochanges.Result{change(0, `{"remove_tags":["Ship"]}`), change(1, `{"remove_tags":["`+ship+`"]}`)} {
		f.same("without the tag", f.shown(photos[photo]), "")
		for _, step := range undo.Undo {
			change(photo, string(step.Change))
		}
	}
	f.same("with the tag again", shown(), "Ship person; Ship ai; ; ")

	f.apply(repository, tags.TaxonomyInput{Operation: tags.TaxonomyRestore, RestoreVersionID: status.VersionID})
	f.same("two tags again", shown(), before)
	testsupport.CheckPhotoTags(t, f.pool)
}

func TestResultsComeInPages(t *testing.T) {
	f := open(t)
	photos := f.photos(53)
	id := f.add(order())
	worker := f.worker("model")
	for batch := f.next(worker, id, 8); len(batch.Photos) > 0; batch = f.next(worker, id, 8) {
		var answers []queue.Answer
		for _, task := range batch.Photos {
			answers = append(answers, says(task.Number, task.Photo.Name))
		}
		f.handIn(worker, batch.Claim, answers...)
	}
	f.SetTrashed(t, photos[52], true)
	first, err := f.queue.Results(t.Context(), f.UserID, id, "done", "")
	f.must(err)
	second, err := f.queue.Results(t.Context(), f.UserID, id, "done", first.Next)
	f.must(err)
	f.same("photos", fmt.Sprintln(len(first.Photos), len(second.Photos), second.Next == ""), "50 3 true\n")
	f.same("the last one", *second.Photos[2].Caption, second.Photos[2].Photo.Name)
	if _, err := f.queue.Results(t.Context(), f.UserID, id, "done", "somewhere"); err == nil {
		t.Error("a place that is from no list")
	}
}

func TestAnOrderSaysWhatIsWrongWithIt(t *testing.T) {
	f := open(t)
	for want, change := range map[string]func(*queue.Order){
		"the name is missing":              func(order *queue.Order) { order.Name = " " },
		"the condition has 501 letters":    func(order *queue.Order) { order.Condition = strings.Repeat("a", 501) },
		"say which photos":                 func(order *queue.Order) { order.Selection = nil },
		`unknown field "colour"`:           func(order *queue.Order) { order.Selection = json.RawMessage(`{"colour":"red"}`) },
		"say which details":                func(order *queue.Order) { order.Details = nil },
		`the details can be "caption"`:     func(order *queue.Order) { order.Details = []string{"smell"} },
		`the facts can be "date"`:          func(order *queue.Order) { order.Facts = []string{"camera"} },
		"the language has to be":           func(order *queue.Order) { order.Language = "Polish language" },
		`the size of the pictures`:         func(order *queue.Order) { order.Size = "small" },
		"a trial has from 1":               func(order *queue.Order) { order.Trial = new(int) },
		"say which provider":               func(order *queue.Order) { order.Writer = queue.Writer{Model: "model"} },
		"the name of the model is missing": func(order *queue.Order) { order.Writer = queue.Writer{Provider: "home"} },
	} {
		_, err := f.queue.Forecast(t.Context(), f.UserID, order(change))
		var problem photolist.InputError
		if !errors.As(err, &problem) || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
}

// The gallery itself works for the person of an entry, without a session.
func TestOneEntryIsLikeThatOfTheList(t *testing.T) {
	f := open(t)
	f.photos(1)
	f.add(order())
	id := f.add(order(func(order *queue.Order) {
		order.Name, order.Writer = "Second", queue.Writer{Provider: "home", Model: "small"}
	}))
	entry, err := f.queue.Entry(t.Context(), f.UserID, id)
	f.must(err)
	f.same("the entry", fmt.Sprintf("%+v", entry), fmt.Sprintf("%+v", f.entry(id)))
	for name, ask := range map[string][2]string{
		"of somebody else": {f.AddMember(t, "second", "contributor"), id}, "that is gone": {f.UserID, "00000000-0000-0000-0000-000000000000"}, "of nonsense": {f.UserID, "x"},
	} {
		if _, err := f.queue.Entry(t.Context(), ask[0], ask[1]); !errors.Is(err, queue.ErrNotFound) {
			t.Errorf("an entry %s: %v", name, err)
		}
	}
}

// Whatever the tags are called, the list has a name for each that means no other one.
func TestEveryTagInTheListHasANameOfItsOwn(t *testing.T) {
	f := open(t)
	repository, err := tags.NewRepository(f.pool)
	f.must(err)
	label := func(group string) string {
		return f.query(`SELECT label FROM carlina.active_tags WHERE library_id = $1::uuid AND facet = $2 AND ancestors = '{}'`, f.LibraryID, group)
	}
	add := func(group, name, above string) string {
		t.Helper()
		id, _, err := repository.Create(t.Context(), tags.Actor(f.owner), f.LibraryID, group, name)
		f.must(err)
		if above != "" {
			f.apply(repository, tags.TaxonomyInput{Operation: tags.TaxonomyMove, NodeID: id, ParentNodeID: above})
		}
		return id
	}
	add("subject", "Kite", "")
	add("scene", "Kite", "")
	add("subject", "Kite ("+label("scene")+")", "")
	for _, group := range []string{"subject", "scene"} {
		toys := add(group, "Toys", "")
		add(group, "Ball", toys)
	}
	f.photos(5)
	id := f.add(order(func(order *queue.Order) { order.Details = []string{"tags"} }))
	worker := f.worker("model")
	batch := f.next(worker, id, 5)
	listed := slices.DeleteFunc(slices.Clone(batch.Tags), func(name string) bool { return !strings.HasPrefix(name, "Kite") && !strings.HasPrefix(name, "Ball") })
	f.same("names", len(listed), 5)
	found := map[string]string{}
	for index, name := range listed {
		f.same(name, f.handIn(worker, batch.Claim, queue.Answer{Number: batch.Photos[index].Number, Tags: []string{name}}), "[stored]")
		details, err := photolist.New(f.pool).Details(t.Context(), f.UserID, batch.Photos[index].Photo.ID)
		f.must(err)
		f.same("tags for "+name, len(details.Tags), 1)
		if other, twice := found[details.Tags[0].ID]; twice {
			t.Errorf("%q and %q mean the same tag", name, other)
		}
		found[details.Tags[0].ID] = name
	}
}

// A model repeats what it reads in the list, with all that follows the name.
func TestModelsRepeatWhatFollowsAName(t *testing.T) {
	f := open(t)
	photos := f.photos(1)
	repository, err := tags.NewRepository(f.pool)
	f.must(err)
	add := func(group, label, description string) {
		t.Helper()
		id, _, err := repository.Create(t.Context(), tags.Actor(f.owner), f.LibraryID, group, label)
		f.must(err)
		if description != "" {
			f.apply(repository, tags.TaxonomyInput{Operation: tags.TaxonomyDescribe, NodeID: id, Description: description})
		}
	}
	long := strings.Repeat("a small one ", 15) + "at sea"
	add("subject", "Boat", long)
	add("subject", "Ship", "large  vessels")
	// The names of two tags can look like one with what is added to it.
	add("subject", "Kite", "a bird")
	add("subject", "Kite = a bird", "")

	id := f.add(order(func(order *queue.Order) { order.Details = []string{"tags"} }))
	worker := f.worker("model")
	batch := f.next(worker, id, 1)
	listed := func(beginning string) []string {
		return slices.DeleteFunc(slices.Clone(batch.Tags), func(name string) bool { return !strings.HasPrefix(name, beginning) })
	}
	f.same("both kites", strings.Join(listed("Kite"), ", "), "Kite, Kite = a bird")
	answer := queue.Answer{Number: 1, Tags: append(listed("Boat"), append(listed("Ship"), "Kite = a bird")...)}
	f.same("a long name of its own", f.handIn(worker, batch.Claim, queue.Answer{Number: 1, Tags: []string{strings.Repeat("a", 161)}}),
		"[refused: one of the tags has 161 letters and can have 160]")
	f.same("the answer", f.handIn(worker, batch.Claim, answer), "[stored]")
	f.same("tags", f.shown(photos[0]), "Boat ai, Kite = a bird ai, Ship ai")
	f.same("proposed tags", f.proposed(f.UserID), "")
}
