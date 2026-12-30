package api

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// typicalFaces is how many faces of each of those who may be somebody are enough for a program.
const typicalFaces = 4

// personInPhotos is a person, or a group of faces without a name.
type personInPhotos struct {
	Name      string    `json:"name,omitempty"`
	Condition selection `json:"condition"`
	Photos    int       `json:"photos"`
	// Unsure is how many faces nobody has confirmed.
	Unsure int  `json:"unsure_faces,omitempty"`
	Hidden bool `json:"hidden,omitempty"`
	// Faces are the most typical ones.
	Faces []shownFace `json:"faces,omitempty"`
}

type shownFace struct {
	ID    string `json:"id"`
	Photo string `json:"photo"`
}

type shownQuestion struct {
	ID     string         `json:"question"`
	One    personInPhotos `json:"one"`
	Other  personInPhotos `json:"other"`
	Reason string         `json:"reason,omitempty"`
}

// shownAlike is somebody who may be the same person as another one.
type shownAlike struct {
	personInPhotos
	people.Setting
	Likeness float64 `json:"likeness"`
}

func personFor(person people.Person, faces []photolist.Face) personInPhotos {
	shown := personInPhotos{Name: person.Name, Condition: selection{"person": person.ID}, Photos: person.Photos, Unsure: person.Unsure, Hidden: person.Hidden}
	for _, face := range faces {
		shown.Faces = append(shown.Faces, shownFace{face.ID, face.Photo})
	}
	return shown
}

// lookUpPeople finds everybody with a name, the groups without one, or the faces of
// one of them.
func lookUpPeople(visit *visit, input lookUpInput) ([]mcp.Content, error) {
	if input.Person != "" {
		address := "/api/v1/people/" + url.PathEscape(input.Person)
		var person people.Group
		if err := visit.ask(http.MethodGet, address, nil, &person); err != nil {
			return nil, err
		}
		var unsure struct{ Faces []shownFace }
		if err := visit.ask(http.MethodGet, address+"/faces?unsure=true", nil, &unsure); err != nil {
			return nil, err
		}
		var alike people.Alikes
		if err := visit.ask(http.MethodGet, address+"/alike", nil, &alike); err != nil {
			return nil, err
		}
		answer := struct {
			personInPhotos
			// Unsure are the least certain ones that nobody has confirmed.
			Unsure []shownFace `json:"least_certain,omitempty"`
			// Ask is the likeness from which the gallery asks by itself.
			Ask   float64      `json:"asks_from_likeness,omitempty"`
			Maybe []shownAlike `json:"maybe_same,omitempty"`
		}{personInPhotos: personFor(person.Person, person.Sample), Unsure: unsure.Faces, Ask: alike.Ask}
		for _, other := range alike.People {
			answer.Maybe = append(answer.Maybe, shownAlike{personFor(other.Person, other.Sample[:min(typicalFaces, len(other.Sample))]), other.Setting, math.Round(other.Likeness*100) / 100})
		}
		return data(answer)
	}
	if input.Kind == "small_group" {
		var page people.PageOfGroups
		if err := visit.ask(http.MethodGet, "/api/v1/people/others?"+url.Values{"which": {"small"}, "after": {input.After}}.Encode(), nil, &page); err != nil {
			return nil, err
		}
		answer := struct {
			Found []personInPhotos `json:"found"`
			Next  string           `json:"next,omitempty"`
		}{[]personInPhotos{}, page.Next}
		for _, group := range page.Groups {
			answer.Found = append(answer.Found, personFor(group.Person, group.Sample))
		}
		return data(answer)
	}
	var everybody people.Everybody
	if err := visit.ask(http.MethodGet, "/api/v1/people", nil, &everybody); err != nil {
		return nil, err
	}
	answer := struct {
		Found     []personInPhotos `json:"found"`
		More      int              `json:"more,omitempty"`
		Questions []shownQuestion  `json:"same_person,omitempty"`
	}{Found: []personInPhotos{}}
	if input.Kind == "person" {
		shown := min(len(everybody.People), maximumThings)
		answer.More = len(everybody.People) - shown
		for _, person := range everybody.People[:shown] {
			answer.Found = append(answer.Found, personFor(person, nil))
		}
		return data(answer)
	}
	for _, group := range everybody.Groups {
		answer.Found = append(answer.Found, personFor(group.Person, group.Sample))
	}
	for _, doubt := range everybody.Doubts {
		answer.Questions = append(answer.Questions, shownQuestion{
			doubt.ID, personFor(doubt.One.Person, doubt.One.Sample), personFor(doubt.Other.Person, doubt.Other.Sample), doubt.Reason,
		})
	}
	return data(answer)
}

// viewFaces is view_photos for the cut-outs of faces.
func viewFaces(visit *visit, input viewInput) ([]mcp.Content, error) {
	if len(input.Photos) > 0 || len(input.Faces) > maximumFaces {
		return nil, fmt.Errorf("name photos, or up to %d faces", maximumFaces)
	}
	var content []mcp.Content
	for _, id := range input.Faces {
		picture, err := visit.fetch(http.MethodGet, "/api/v1/faces/"+url.PathEscape(id)+"/picture", nil)
		if refused, ok := errors.AsType[refusal](err); ok && (refused.Code == "not_found" || refused.Code == "preview_file_missing") {
			content = append(content, &mcp.TextContent{Text: fmt.Sprintf("There is no picture of %q, or you may not see it.", id)})
			continue
		}
		if err != nil {
			return nil, err
		}
		content = append(content, &mcp.TextContent{Text: id + ":"}, &mcp.ImageContent{Data: picture, MIMEType: "image/jpeg"})
	}
	return content, nil
}

type peopleInput struct {
	Person   string   `json:"person,omitempty" jsonschema:"ID of a person, or of a group without a name"`
	Name     *string  `json:"name,omitempty" jsonschema:"for the person or group. If somebody has the name already, use same_as"`
	SameAs   []string `json:"same_as,omitempty" jsonschema:"IDs of up to 99 others who are the same person. Whoever has a name stays, or else the one with the most photos. If two have different names, give the name that is right"`
	Ask      string   `json:"ask,omitempty" jsonschema:"with same_as if you are not sure: your reason for thinking so, in the language of the people. They get it as a question, and nothing changes until they answer"`
	Hidden   *bool    `json:"hidden,omitempty" jsonschema:"for strangers"`
	Cover    *string  `json:"cover,omitempty" jsonschema:"ID of a photo whose face stands for the person"`
	Are      []string `json:"are,omitempty" jsonschema:"IDs of faces of this person that you have looked at, and that are really theirs"`
	Take     []string `json:"take,omitempty" jsonschema:"IDs of up to 200 faces of others that are this person. For somebody new, name instead of person"`
	In       []string `json:"in,omitempty" jsonschema:"IDs of up to 1,000 photos in which the person is without a face to see, for example from behind. For somebody new, name instead of person"`
	At       *area    `json:"at,omitempty" jsonschema:"with one photo in \"in\": where the face is that the gallery has not found. All four are between 0 and 1, as for view_photos, which shows you first whether the place is right"`
	AreNot   []string `json:"are_not,omitempty" jsonschema:"IDs of faces that are somebody else"`
	NotIn    []string `json:"not_in,omitempty" jsonschema:"IDs of photos in which the person is not"`
	Question string   `json:"question,omitempty" jsonschema:"instead of a person, the ID of a question from same_person"`
	Same     *bool    `json:"same,omitempty" jsonschema:"the answer to it"`
}

func decideAboutPeople(visit *visit, input peopleInput) ([]mcp.Content, error) {
	method, address := http.MethodPost, "/api/v1/people/"+url.PathEscape(input.Person)
	body := map[string]any{}
	person := input.Hidden != nil || input.Cover != nil
	faces := len(input.Are) > 0 || len(input.AreNot) > 0
	switch {
	case len(input.Take)+len(input.In) > 0:
		if person || faces || len(input.NotIn)+len(input.SameAs) > 0 || input.Question != "" || input.Ask != "" || input.Same != nil ||
			len(input.Take) > 0 && len(input.In) > 0 {
			return nil, errors.New(`"take" and "in" go one after the other, and without other changes`)
		}
		if (input.Person == "") == (input.Name == nil) {
			return nil, errors.New(`say who it is, with "person", or with "name" for somebody new`)
		}
		if body["name"] = input.Name; input.Person != "" {
			body = map[string]any{"person": input.Person}
		}
		switch {
		case input.At != nil && len(input.In) != 1:
			return nil, errors.New(`"at" needs one photo in "in"`)
		case input.At != nil:
			address, body["area"] = "/api/v1/photos/"+url.PathEscape(input.In[0])+"/faces", input.At
		case len(input.In) > 0:
			address, body["photos"] = "/api/v1/people/photos", input.In
		default:
			address, body["faces"] = "/api/v1/people/faces", input.Take
		}
	case input.At != nil:
		return nil, errors.New(`"at" needs one photo in "in"`)
	case input.Question != "":
		address, body = "/api/v1/people/doubts/"+url.PathEscape(input.Question), map[string]any{"same": input.Same}
	case input.Person == "":
		return nil, errors.New(`say who it is about, with "person" or "question"`)
	case len(input.SameAs) == 0 && input.Ask != "":
		return nil, errors.New(`"ask" needs "same_as"`)
	case len(input.SameAs) > 0 && (person || faces || len(input.NotIn) > 0), (person || input.Name != nil) && len(input.NotIn) > 0:
		return nil, errors.New(`"same_as", "not_in" and changes of the person themselves go one after the other`)
	case len(input.SameAs) > 0:
		address, body["people"] = "/api/v1/people/join", append([]string{input.Person}, input.SameAs...)
		if input.Name != nil {
			body["name"] = *input.Name
		}
		if input.Ask != "" {
			address, body["reason"] = "/api/v1/people/doubts", input.Ask
		}
	case person || input.Name != nil:
		method = http.MethodPatch
		body["name"], body["hidden"], body["cover"], body["are"], body["are_not"] = input.Name, input.Hidden, input.Cover, input.Are, input.AreNot
	default:
		address += "/faces"
		body["are"], body["are_not"], body["not_in"] = input.Are, input.AreNot, input.NotIn
	}
	var done struct{ Undo string }
	if err := visit.ask(method, address, body, &done); err != nil {
		return nil, err
	}
	return data(map[string]string{"id": done.Undo})
}
