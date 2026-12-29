package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

const (
	// maximumShownRefusals is enough to see why.
	maximumShownRefusals = 10
	maximumShownChanges  = 20
)

type changeInput struct {
	Photos    []string  `json:"photos,omitempty" jsonschema:"their IDs"`
	Selection selection `json:"selection,omitempty" jsonschema:"or as for find_photos"`
	Expected  *int      `json:"expected,omitempty" jsonschema:"how many photos the selection has, from sum_up_photos"`
	Change    selection `json:"change" jsonschema:"One of {\"favourite\":true}, {\"rating\":4}, {\"caption\":\"text\"}, {\"text\":\"what can be read in it\"}, {\"landmarks\":[\"name\"]}, {\"add_tags\":[\"ID or name\"]}, {\"remove_tags\":[\"ID or name\"]}, {\"add_to_album\":\"ID\"}, {\"remove_from_album\":\"ID\"}, {\"taken\":{\"at\":\"2024-07-19T14:03\"}} or without the time, {\"taken\":{\"shift_minutes\":-60}}, {\"location\":{\"latitude\":54.6,\"longitude\":18.8}}, {\"location\":{\"place\":7}}, {\"location\":{\"none\":true}}, {\"trash\":true}, {\"restore\":true}. With null, a rating goes, a caption, taken or location is that of the file again, and text and landmarks are what a model has seen."`
}

// outcome is what a model needs to know about a change of photos.
type outcome struct {
	ID        string                 `json:"id,omitempty"`
	Changed   int                    `json:"changed"`
	Unchanged int                    `json:"unchanged,omitempty"`
	Refused   int                    `json:"refused,omitempty"`
	Why       []photochanges.Refusal `json:"some_refused,omitempty"`
}

func outcomeOf(result photochanges.Result) outcome {
	return outcome{result.ID, result.Changed, result.Unchanged, result.RefusedTotal, result.Refused[:min(len(result.Refused), maximumShownRefusals)]}
}

func applyChange(visit *visit, input changeInput) ([]mcp.Content, error) {
	var result photochanges.Result
	if err := visit.ask(http.MethodPost, "/api/v1/photos/changes", input, &result); err != nil {
		return nil, err
	}
	return data(outcomeOf(result))
}

type undoInput struct {
	Change string `json:"change,omitempty" jsonschema:"ID of the change. Without it, you see your latest ones"`
}

// shownChange is an entry of the log without its photos.
type shownChange struct {
	ID      string            `json:"id"`
	At      time.Time         `json:"at"`
	About   string            `json:"about"`
	Change  json.RawMessage   `json:"change"`
	Names   map[string]string `json:"names,omitempty"`
	Photos  int               `json:"photos,omitempty"`
	Refused int               `json:"refused,omitempty"`
	Undo    string            `json:"undo"`
}

func undoChange(visit *visit, input undoInput) ([]mcp.Content, error) {
	if input.Change == "" {
		var page struct {
			Changes []shownChange `json:"changes"`
		}
		if err := visit.ask(http.MethodGet, "/api/v1/changes", nil, &page); err != nil {
			return nil, err
		}
		page.Changes = page.Changes[:min(len(page.Changes), maximumShownChanges)]
		return data(page)
	}
	var result photochanges.Result
	if err := visit.ask(http.MethodPost, "/api/v1/changes/"+url.PathEscape(input.Change)+"/undo", struct{}{}, &result); err != nil {
		return nil, err
	}
	if result.Changed+result.Unchanged == 0 { // it was about an album, a tag, a person or a setting
		if result.Pending {
			return saying("There are many photos, so the rules before take effect all at once in a few minutes. check_folders with this folder shows it."), nil
		}
		return []mcp.Content{&mcp.TextContent{Text: "This has been taken back."}}, nil
	}
	return data(outcomeOf(result))
}

type albumInput struct {
	Album       string    `json:"album,omitempty" jsonschema:"its ID. Without it, a new album"`
	Name        *string   `json:"name,omitempty"`
	Description *string   `json:"description,omitempty"`
	Private     *bool     `json:"private,omitempty" jsonschema:"only for this person"`
	Library     string    `json:"library,omitempty" jsonschema:"ID, for a new album if there are several libraries"`
	Selection   selection `json:"selection,omitempty" jsonschema:"for a new album that always has all photos that fit, as for find_photos"`
	Order       *string   `json:"order,omitempty" jsonschema:"date or hand"`
	Photos      []string  `json:"photos,omitempty" jsonschema:"IDs of photos in the album, to arrange them by hand in this order"`
	Before      string    `json:"before,omitempty" jsonschema:"ID of the photo that comes after them. Without it, they go to the end"`
	Cover       *string   `json:"cover,omitempty" jsonschema:"ID of a photo in the album"`
	Delete      bool      `json:"delete,omitempty" jsonschema:"The photos stay"`
}

func editAlbum(visit *visit, input albumInput) ([]mcp.Content, error) {
	address := func() string { return "/api/v1/albums/" + url.PathEscape(input.Album) }
	made := input.Album == ""
	if input.Delete && made {
		return nil, errors.New("say with its ID which album is to be deleted")
	}
	if input.Delete {
		if _, err := visit.fetch(http.MethodDelete, address(), nil); err != nil {
			return nil, err
		}
		return []mcp.Content{&mcp.TextContent{Text: "The album is deleted."}}, nil
	}
	var album photolist.Album
	if made {
		if err := visit.ask(http.MethodPost, "/api/v1/albums", struct {
			Name      *string   `json:"name"`
			Private   *bool     `json:"private"`
			Library   string    `json:"library"`
			Selection selection `json:"selection,omitempty"`
		}{input.Name, input.Private, input.Library, input.Selection}, &album); err != nil {
			return nil, err
		}
		input.Album, input.Name, input.Private = album.ID, nil, nil
	}
	// Without its ID, the program would make the album a second time.
	but := func(err error) error {
		if made {
			return fmt.Errorf("the album is there now, with the ID %s, but not everything else has worked: %w", album.ID, err)
		}
		return err
	}
	if input.Order == nil && len(input.Photos) > 0 {
		input.Order = new("hand")
	}
	change := map[string]any{}
	for name, value := range map[string]*string{"name": input.Name, "description": input.Description, "order": input.Order, "cover": input.Cover} {
		if value != nil {
			change[name] = value
		}
	}
	if input.Private != nil {
		change["private"] = input.Private
	}
	if len(change) > 0 {
		if err := visit.ask(http.MethodPatch, address(), change, &album); err != nil {
			return nil, but(err)
		}
	} else if !made {
		return nil, errors.New("say what is to change")
	}
	if len(input.Photos) > 0 {
		if _, err := visit.fetch(http.MethodPost, address()+"/order", map[string]any{"photos": input.Photos, "before": input.Before}); err != nil {
			return nil, but(err)
		}
	}
	return data(struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		Private     bool   `json:"private"`
		Order       string `json:"order"`
		Photos      int    `json:"photos"`
	}{album.ID, album.Name, album.Description, album.Private, album.Order, album.Photos})
}
