package api

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
)

const (
	// usualMinutes is how long a claim lasts. Photos that nobody describes in this time
	// go to somebody else.
	usualMinutes = 30
	// maximumUntold is after how many batches a model reads its instructions again. By
	// then, many programs have shortened what came before.
	maximumUntold = 10
)

func saying(format string, arguments ...any) []mcp.Content {
	return []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, arguments...)}}
}

// ticket is a claim as a model has it. The gallery keeps nothing between two calls, so
// the model carries along what it has read already.
type ticket struct {
	claim string
	// told stands for the instructions and tags that it has read, untold batches ago.
	told   string
	untold int
	// one means that it only works for one entry.
	one bool
}

func (ticket ticket) String() string {
	text := fmt.Sprintf("%s.%s.%d", ticket.claim, ticket.told, ticket.untold)
	if ticket.one {
		text += ".one"
	}
	return text
}

// readTicket takes whatever is left of a ticket. Only the claim has to be right.
func readTicket(text string) ticket {
	parts := append(strings.Split(strings.TrimSpace(text), "."), "", "", "")
	untold, _ := strconv.Atoi(parts[2])
	return ticket{parts[0], parts[1], untold, parts[3] == "one"}
}

func (ticket ticket) address() string {
	return "/api/v1/queue/claims/" + url.PathEscape(ticket.claim)
}

// show gives a model its photos. It leaves out instructions that the model has read
// with one of the last batches.
func (found work) show(before ticket) ([]mcp.Content, error) {
	if len(found.Photos) == 0 {
		if found.Later == nil {
			return saying("No photo is waiting for you. queue_status shows how far the queue is."), nil
		}
		minutes := max(1, int(math.Ceil(time.Until(*found.Later).Minutes())))
		return saying("No photo is ready now. Call next_photos again in %d min, or stop here.", minutes), nil
	}
	digest := sha256.Sum256([]byte(found.Instructions + "\n" + strings.Join(found.Tags, "\n")))
	now := ticket{found.Claim, hex.EncodeToString(digest[:4]), 0, before.one}
	known := struct {
		Tags   []string     `json:"tags,omitempty"`
		Photos []queue.Task `json:"photos"`
	}{Tags: found.Tags}
	words := found.Instructions
	if now.told == before.told && before.untold < maximumUntold-1 {
		now.untold = before.untold + 1
		words, known.Tags = "Instructions and tags are the same as before.", nil
	}
	for _, photo := range found.Photos {
		known.Photos = append(known.Photos, photo.Task)
	}
	facts, err := data(known)
	if err != nil {
		return nil, err
	}
	content := append(saying("The claim of these photos is %s\n%s", now, words), facts...)
	for _, photo := range found.Photos {
		content = append(content, &mcp.TextContent{Text: fmt.Sprintf("Photo %d:", photo.Number)},
			&mcp.ImageContent{Data: photo.Picture, MIMEType: "image/jpeg"})
	}
	return content, nil
}

type nextInput struct {
	Model   string `json:"model" jsonschema:"your name and version, which people see beside the results"`
	Photos  int    `json:"photos,omitempty" jsonschema:"up to 8, the default"`
	Entry   string `json:"entry,omitempty" jsonschema:"ID from queue_status, for photos of this entry only"`
	Minutes int    `json:"minutes,omitempty" jsonschema:"how long you need for them, up to 120, otherwise 30"`
}

func nextPhotos(visit *visit, input nextInput) ([]mcp.Content, error) {
	input.Photos, input.Minutes = cmp.Or(input.Photos, queue.MaximumPhotos), cmp.Or(input.Minutes, usualMinutes)
	var found work
	if err := visit.ask(http.MethodPost, "/api/v1/queue/claims", input, &found); err != nil {
		return nil, err
	}
	return found.show(ticket{one: input.Entry != ""})
}

type submitInput struct {
	Claim   string         `json:"claim"`
	Results []queue.Answer `json:"results" jsonschema:"one for each photo, with the details that it needs"`
	Next    *int           `json:"next,omitempty" jsonschema:"how many photos you get next, up to 8, the default. 0 to stop"`
}

func submitResults(visit *visit, input submitInput) ([]mcp.Content, error) {
	ticket := readTicket(input.Claim)
	body := map[string]any{"results": input.Results}
	wanted := queue.MaximumPhotos
	if input.Next != nil {
		wanted = min(*input.Next, queue.MaximumPhotos)
	}
	if wanted > 0 {
		body["next"] = map[string]any{"photos": wanted, "minutes": usualMinutes, "same_entry": ticket.one}
	}
	var answer handedIn
	if err := visit.ask(http.MethodPost, ticket.address()+"/results", body, &answer); err != nil {
		return nil, err
	}
	content := saying("%s", reportOf(answer.Results, input.Claim))
	switch {
	case answer.Next != nil:
		next, err := answer.Next.show(ticket)
		return append(content, next...), err
	case wanted > 0:
		return append(content, saying("Call next_photos for more photos.")...), nil
	}
	return content, nil
}

// reportOf says in a few words what has become of results. Most often, all are stored.
func reportOf(outcomes []queue.Outcome, claim string) string {
	stored := 0
	var others []string
	for _, outcome := range outcomes {
		text := ""
		switch outcome.State {
		case queue.Stored, queue.Skipped, queue.AlreadyStored:
			stored++
			continue
		case queue.Refused:
			text = "not stored: " + outcome.Problem + ". Send it again with the claim " + claim
		case queue.Again:
			text = "will come again later"
		case queue.SetAside:
			text = "set aside, because it has failed too often"
		case queue.TakenOver:
			text = "not yours any more, the time was over"
		case queue.Gone:
			text = "not in reach any more"
		}
		others = append(others, fmt.Sprintf("Photo %d: %s.", outcome.Number, text))
	}
	return strings.Join(append([]string{fmt.Sprintf("%d stored.", stored)}, others...), "\n")
}

type keepInput struct {
	Claim   string `json:"claim"`
	Minutes int    `json:"minutes" jsonschema:"from now, up to 120. With 0, you give them back"`
}

func keepPhotos(visit *visit, input keepInput) ([]mcp.Content, error) {
	var answer struct{ Photos int }
	if err := visit.ask(http.MethodPatch, readTicket(input.Claim).address(), map[string]int{"minutes": input.Minutes}, &answer); err != nil {
		return nil, err
	}
	switch {
	case answer.Photos == 0:
		return saying("You have no photos of this claim any more."), nil
	case input.Minutes == 0:
		return saying("%d photos are back in the queue.", answer.Photos), nil
	}
	return saying("You have %d photos for %d more minutes.", answer.Photos, input.Minutes), nil
}

// shownEntry is what a model needs to know of an entry. A key that is only for describing
// gets less from the gallery.
type shownEntry struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	By           *queue.Person   `json:"by,omitempty"`
	State        string          `json:"state"`
	Photos       int             `json:"photos"`
	Done         int             `json:"done"`
	Skipped      int             `json:"skipped,omitempty"`
	Failed       int             `json:"failed,omitempty"`
	Trial        *int            `json:"trial,omitempty"`
	MinutesLeft  *int            `json:"minutes_left,omitempty"`
	Problem      *queue.Problem  `json:"problem,omitempty"`
	Working      []queue.Working `json:"working,omitempty"`
	Writer       json.RawMessage `json:"writer,omitempty"`
	Details      []string        `json:"details,omitempty"`
	Language     string          `json:"language,omitempty"`
	Instructions string          `json:"instructions,omitempty"`
	Condition    string          `json:"condition,omitempty"`
	Live         bool            `json:"live,omitempty"`
}

func queueStatus(visit *visit, _ struct{}) ([]mcp.Content, error) {
	var answer struct {
		Entries []shownEntry `json:"entries"`
		// Writers are the providers that can do the work.
		Writers []queueWriter `json:"writers,omitempty"`
	}
	if err := visit.ask(http.MethodGet, "/api/v1/queue", nil, &answer); err != nil {
		return nil, err
	}
	return data(answer)
}

type queueInput struct {
	Name         string    `json:"name"`
	Selection    selection `json:"selection" jsonschema:"as for find_photos, or {} for all"`
	Details      []string  `json:"details,omitempty" jsonschema:"caption, tags, text (that can be read) and landmarks. Otherwise caption and tags"`
	Language     string    `json:"language" jsonschema:"of the captions, for example en"`
	Instructions string    `json:"instructions,omitempty" jsonschema:"what else the model has to know"`
	Condition    string    `json:"condition,omitempty" jsonschema:"in words, which of the photos are wanted. The model skips the others"`
	Facts        []string  `json:"facts,omitempty" jsonschema:"what the model gets besides the picture: date, place, folder, tags. Otherwise date and place"`
	Size         string    `json:"size,omitempty" jsonschema:"medium, or large for small print, which costs far more"`
	Trial        *int      `json:"trial,omitempty" jsonschema:"So many photos from all over come first, for example 50. The others wait until somebody has looked at the results"`
	Live         bool      `json:"live,omitempty" jsonschema:"also photos that come later"`
	Again        bool      `json:"again,omitempty" jsonschema:"also what a model has described before"`
	Provider     string    `json:"provider,omitempty" jsonschema:"from queue_status, with one of its models, if the gallery is to do the work itself. Otherwise programs do it with next_photos"`
	Model        string    `json:"model,omitempty"`
	Expected     *int      `json:"expected,omitempty" jsonschema:"the number of photos. Without it, nothing begins, and you learn the number"`
}

func queuePhotos(visit *visit, input queueInput) ([]mcp.Content, error) {
	order := queue.Order{
		Name: input.Name, Selection: json.RawMessage(input.Selection.text()), Details: input.Details, Language: input.Language, Instructions: input.Instructions,
		Condition: input.Condition, Facts: input.Facts, Size: media.PreviewSize(cmp.Or(input.Size, "medium")), Trial: input.Trial, Live: input.Live,
		Again: input.Again, Writer: writerOf(input.Provider, input.Model),
	}
	if len(order.Details) == 0 {
		order.Details = []string{"caption", "tags"}
	}
	if input.Facts == nil {
		order.Facts = []string{"date", "place"}
	}
	if input.Expected != nil {
		var entry shownEntry
		if err := visit.ask(http.MethodPost, "/api/v1/queue", struct {
			queue.Order
			Expected int `json:"expected"`
		}{order, *input.Expected}, &entry); err != nil {
			return nil, err
		}
		return data(entry)
	}
	var forecast struct {
		Photos int `json:"photos"`
		// Finished have all these details already.
		Finished int          `json:"finished"`
		Samples  []shownPhoto `json:"samples,omitempty"`
	}
	if err := visit.ask(http.MethodPost, "/api/v1/queue", order, &forecast); err != nil {
		return nil, err
	}
	found, err := data(forecast)
	return append(saying("Nothing has begun. %d photos would be described, %d have these details already. To begin, say the same with \"expected\": %d.",
		forecast.Photos-forecast.Finished, forecast.Finished, forecast.Photos), found...), err
}

func writerOf(provider, model string) queue.Writer {
	if provider == "programs" {
		return queue.Writer{}
	}
	return queue.Writer{Provider: provider, Model: model}
}

type queueChangeInput struct {
	Entry        string  `json:"entry,omitempty" jsonschema:"ID from queue_status. Without entry and tag, you see the names that models have proposed as tags"`
	Name         *string `json:"name,omitempty"`
	Instructions *string `json:"instructions,omitempty"`
	State        string  `json:"state,omitempty" jsonschema:"running or paused"`
	GoOn         bool    `json:"go_on,omitempty" jsonschema:"ends the trial, and all photos follow"`
	Place        string  `json:"place,omitempty" jsonschema:"first or last in the queue"`
	Provider     string  `json:"provider,omitempty" jsonschema:"who does the work from now on, with a model, or programs"`
	Model        string  `json:"model,omitempty"`
	Retry        bool    `json:"retry,omitempty" jsonschema:"photos that have failed once more"`
	Remove       bool    `json:"remove,omitempty" jsonschema:"The results stay"`
	Show         string  `json:"show,omitempty" jsonschema:"done, skipped or failed, to see these photos with their results"`
	After        string  `json:"after,omitempty" jsonschema:"next, from the page before"`
	Tag          string  `json:"tag,omitempty" jsonschema:"a proposed name"`
	As           string  `json:"as,omitempty" jsonschema:"what becomes of it: new for a new tag, ignore, or the ID of the tag that it means"`
}

func changeEntry(visit *visit, input queueChangeInput) ([]mcp.Content, error) {
	address := "/api/v1/queue/" + url.PathEscape(input.Entry)
	switch {
	case input.Tag != "":
		as := any(input.As)
		if input.As != "new" && input.As != "ignore" {
			as = map[string]string{"tag": input.As}
		}
		if _, err := visit.fetch(http.MethodPost, "/api/v1/queue/tags", map[string]any{"name": input.Tag, "as": as}); err != nil {
			return nil, err
		}
		return saying("This is done, also for the photos that have the name."), nil
	case input.Entry == "":
		return proposedTags(visit)
	case input.Remove:
		if _, err := visit.fetch(http.MethodDelete, address+"?results=keep", nil); err != nil {
			return nil, err
		}
		return saying("The entry is removed. Its results stay."), nil
	case input.Show != "":
		return resultsOf(visit, address+"/photos?"+url.Values{"state": {input.Show}, "after": {input.After}}.Encode())
	}
	change := map[string]any{}
	for name, value := range map[string]string{"state": input.State, "place": input.Place} {
		if value != "" {
			change[name] = value
		}
	}
	for name, value := range map[string]*string{"name": input.Name, "instructions": input.Instructions} {
		if value != nil {
			change[name] = value
		}
	}
	if input.GoOn {
		change["trial"] = nil
	}
	if input.Provider != "" {
		change["writer"] = writerOf(input.Provider, input.Model)
	}
	if len(change) == 0 && !input.Retry {
		return nil, errors.New("say what is to change")
	}
	var entry shownEntry
	if len(change) > 0 {
		if err := visit.ask(http.MethodPatch, address, change, &entry); err != nil {
			return nil, err
		}
	}
	if input.Retry {
		if err := visit.ask(http.MethodPost, address+"/retry", struct{}{}, &entry); err != nil {
			return nil, err
		}
	}
	return data(entry)
}

func proposedTags(visit *visit) ([]mcp.Content, error) {
	var answer struct{ Tags []photolist.Proposed }
	if err := visit.ask(http.MethodGet, "/api/v1/queue/tags", nil, &answer); err != nil {
		return nil, err
	}
	type proposed struct {
		Name   string `json:"name"`
		Photos int    `json:"photos"`
		// Samples are the IDs of some of them.
		Samples []string `json:"samples,omitempty"`
	}
	names := make([]proposed, len(answer.Tags))
	for index, tag := range answer.Tags {
		names[index] = proposed{Name: tag.Name, Photos: tag.Photos}
		for _, photo := range tag.Samples {
			names[index].Samples = append(names[index].Samples, photo.ID)
		}
	}
	return data(map[string]any{"proposed": names})
}

func resultsOf(visit *visit, address string) ([]mcp.Content, error) {
	var page queue.Results
	if err := visit.ask(http.MethodGet, address, nil, &page); err != nil {
		return nil, err
	}
	type result struct {
		Photo     string   `json:"photo"`
		Name      string   `json:"name"`
		Reason    string   `json:"reason,omitempty"`
		Caption   *string  `json:"caption,omitempty"`
		Tags      []string `json:"tags,omitempty"`
		Proposed  []string `json:"proposed,omitempty"`
		Text      *string  `json:"text,omitempty"`
		Landmarks []string `json:"landmarks,omitempty"`
		Model     string   `json:"model,omitempty"`
	}
	results := make([]result, len(page.Photos))
	for index, one := range page.Photos {
		results[index] = result{one.Photo.ID, one.Photo.Name, one.Reason, one.Caption, nil, one.Proposed, one.Text, one.Landmarks, one.Model}
		for _, tag := range one.Tags {
			results[index].Tags = append(results[index].Tags, tag.Name)
		}
	}
	return data(struct {
		Photos []result `json:"photos"`
		Next   string   `json:"next,omitempty"`
	}{results, page.Next})
}
