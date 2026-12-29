package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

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
	ID    string         `json:"question"`
	One   personInPhotos `json:"one"`
	Other personInPhotos `json:"other"`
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
		return data(struct {
			personInPhotos
			// Unsure are the least certain ones that nobody has confirmed.
			Unsure []shownFace `json:"least_certain,omitempty"`
		}{personFor(person.Person, person.Sample), unsure.Faces})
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
			doubt.ID, personFor(doubt.One.Person, doubt.One.Sample), personFor(doubt.Other.Person, doubt.Other.Sample),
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
	SameAs   string   `json:"same_as,omitempty" jsonschema:"ID of another one who is the same person. That one stays and gets all faces"`
	Hidden   *bool    `json:"hidden,omitempty" jsonschema:"for strangers"`
	Cover    *string  `json:"cover,omitempty" jsonschema:"ID of a photo whose face stands for the person"`
	Are      []string `json:"are,omitempty" jsonschema:"IDs of faces that somebody has looked at and that are this person"`
	AreNot   []string `json:"are_not,omitempty" jsonschema:"IDs of faces that are somebody else"`
	NotIn    []string `json:"not_in,omitempty" jsonschema:"IDs of photos in which the person is not"`
	Question string   `json:"question,omitempty" jsonschema:"instead of a person, the ID of a question from same_person"`
	Same     *bool    `json:"same,omitempty" jsonschema:"the answer to it"`
}

func decideAboutPeople(visit *visit, input peopleInput) ([]mcp.Content, error) {
	method, address := http.MethodPost, "/api/v1/people/"+url.PathEscape(input.Person)
	body := map[string]any{"are": input.Are, "are_not": input.AreNot}
	changes := input.Name != nil || input.Hidden != nil || input.Cover != nil
	switch {
	case input.Question != "":
		address, body = "/api/v1/people/doubts/"+url.PathEscape(input.Question), map[string]any{"same": input.Same}
	case input.Person == "":
		return nil, errors.New(`say who it is about, with "person" or "question"`)
	case input.SameAs != "" && (changes || len(input.NotIn) > 0), changes && len(input.NotIn) > 0:
		return nil, errors.New(`"same_as", "not_in" and changes of the person themselves go one after the other`)
	case input.SameAs != "":
		address += "/join"
		body["person"] = input.SameAs
	case changes:
		method = http.MethodPatch
		body["name"], body["hidden"], body["cover"] = input.Name, input.Hidden, input.Cover
	default:
		address += "/faces"
		body["not_in"] = input.NotIn
	}
	var done struct{ Undo string }
	if err := visit.ask(method, address, body, &done); err != nil {
		return nil, err
	}
	return data(map[string]string{"id": done.Undo})
}
