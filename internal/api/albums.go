package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// Albums changes albums. PhotoLists reads them.
type Albums interface {
	Create(ctx context.Context, actor albums.Actor, album albums.New) (id string, err error)
	Change(ctx context.Context, actor albums.Actor, id string, change albums.Change) error
	Delete(ctx context.Context, actor albums.Actor, id string) error
	Move(ctx context.Context, actor albums.Actor, id string, photoIDs []string, before string) error
	TakeBack(ctx context.Context, actor albums.Actor, change changelog.Entry) error
}

const maximumAlbumBody = 1 << 20

func registerAlbumRoutes(mux *routes, dependencies Dependencies) {
	lists, changes := dependencies.Photos, dependencies.Albums
	mux.HandleFunc("GET /api/v1/albums", showList(dependencies, nil,
		func(request *http.Request, userID string, _ url.Values) (any, error) {
			albums, err := lists.Albums(request.Context(), userID)
			return map[string]any{"albums": albums}, err
		}))
	mux.HandleFunc("GET /api/v1/albums/{albumID}", showList(dependencies, nil,
		func(request *http.Request, userID string, _ url.Values) (any, error) {
			return lists.Album(request.Context(), userID, request.PathValue("albumID"))
		}))
	mux.HandleFunc("POST /api/v1/albums", changeAlbum(dependencies,
		func(request *http.Request, actor albums.Actor, album albums.New) (string, error) {
			return changes.Create(request.Context(), actor, album)
		}))
	mux.HandleFunc("PATCH /api/v1/albums/{albumID}", changeAlbum(dependencies,
		func(request *http.Request, actor albums.Actor, body struct {
			Name        *string         `json:"name"`
			Description *string         `json:"description"`
			Order       *string         `json:"order"`
			Private     *bool           `json:"private"`
			Cover       json.RawMessage `json:"cover"`
		}) (string, error) {
			change := albums.Change{Name: body.Name, Description: body.Description, Order: body.Order, Private: body.Private}
			if body.Cover != nil {
				change.Cover = new(string) // null takes the choice back
				if !bytes.Equal(body.Cover, []byte("null")) && json.Unmarshal(body.Cover, change.Cover) != nil {
					return "", photolist.InputError(`the cover is the ID of a photo, or null`)
				}
			}
			id := request.PathValue("albumID")
			return id, changes.Change(request.Context(), actor, id, change)
		}))
	mux.HandleFunc("DELETE /api/v1/albums/{albumID}", changeAlbum(dependencies,
		func(request *http.Request, actor albums.Actor, _ noBody) (string, error) {
			return "", changes.Delete(request.Context(), actor, request.PathValue("albumID"))
		}))
	mux.HandleFunc("POST /api/v1/albums/{albumID}/order", changeAlbum(dependencies,
		func(request *http.Request, actor albums.Actor, body struct {
			Photos []string `json:"photos"`
			// Before is a photo of the album. Without it, the photos go to the end.
			Before string `json:"before"`
		}) (string, error) {
			return "", changes.Move(request.Context(), actor, request.PathValue("albumID"), body.Photos, body.Before)
		}))
}

type noBody struct{}

// changeAlbum answers with the album that the change names, or with nothing.
func changeAlbum[Body any](dependencies Dependencies, change func(request *http.Request, actor albums.Actor, body Body) (string, error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body Body
		if _, without := any(body).(noBody); !without && !decodeIdentityJSONWithLimit(writer, request, &body, maximumAlbumBody) {
			return
		}
		id, err := change(request, actorOf(request, session.User.ID), body)
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		if id == "" {
			writer.WriteHeader(http.StatusNoContent)
			return
		}
		album, err := dependencies.Photos.Album(request.Context(), session.User.ID, id)
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		if session.Program != nil {
			album.Cover = []photolist.Photo{} // its key may not be for looking at photos
		}
		writeJSON(writer, http.StatusOK, album)
	}
}

// actorOf is who asks, with their program if it is one.
func actorOf(request *http.Request, userID string) changelog.Actor {
	actor := changelog.Actor{UserID: userID}
	if session, isProgram := request.Context().Value(programSession{}).(identity.Session); isProgram {
		actor.ProgramID = session.ID
	}
	return actor
}
