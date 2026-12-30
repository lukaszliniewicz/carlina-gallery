package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

// People knows whose the faces in photos are.
type People interface {
	Everybody(ctx context.Context, userID string) (people.Everybody, error)
	Others(ctx context.Context, userID, which, after string) (people.PageOfGroups, error)
	Person(ctx context.Context, userID, id string) (people.Group, error)
	Alike(ctx context.Context, userID, id string) (people.Alikes, error)
	Unsure(ctx context.Context, userID, id string, limit int) ([]photolist.Face, error)
	Picture(ctx context.Context, userID, faceID string) (previews.File, error)

	Change(ctx context.Context, actor changelog.Actor, id string, change people.Change) (undo string, err error)
	Check(ctx context.Context, actor changelog.Actor, id string, faces people.Faces, notIn []string) (undo string, err error)
	Join(ctx context.Context, actor changelog.Actor, id, other string, faces people.Faces) (undo string, err error)
	Unite(ctx context.Context, actor changelog.Actor, union people.Union) (undo string, err error)
	Ask(ctx context.Context, actor changelog.Actor, union people.Union, reason string) (undo string, err error)
	Answer(ctx context.Context, actor changelog.Actor, question string, same bool) (undo string, err error)
	Mark(ctx context.Context, actor changelog.Actor, photoID string, input people.MarkInput) (photolist.PhotoFace, string, error)
	Give(ctx context.Context, actor changelog.Actor, faceIDs []string, who people.Who) (undo string, err error)
	AddTo(ctx context.Context, actor changelog.Actor, photoIDs []string, who people.Who) (undo string, err error)
	DeleteMark(ctx context.Context, actor changelog.Actor, faceID string) (undo string, err error)
	Undo(ctx context.Context, actor changelog.Actor, id string) error
}

// everybody also says how many photos are still to be searched for faces, because
// people may be missing until then.
type everybody struct {
	people.Everybody
	Unsearched int `json:"unsearched,omitempty"`
}

// maximumPeopleBody has room for the faces of everybody whom somebody can check at once.
const maximumPeopleBody = 1 << 20

func registerPeopleRoutes(mux *routes, dependencies Dependencies) {
	const path = "/api/v1/people"
	mux.HandleFunc("GET "+path, showList(dependencies, nil, func(request *http.Request, userID string, _ url.Values) (any, error) {
		answer := everybody{}
		var err error
		if answer.Everybody, err = dependencies.People.Everybody(request.Context(), userID); err == nil {
			answer.Unsearched, err = dependencies.FaceSettings.Unsearched(request.Context(), userID)
		}
		return answer, err
	}))
	mux.HandleFunc("GET "+path+"/others", showList(dependencies, []string{"which", "after"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			return dependencies.People.Others(request.Context(), userID, values.Get("which"), values.Get("after"))
		}))
	mux.HandleFunc("GET "+path+"/{personID}", showList(dependencies, nil, func(request *http.Request, userID string, _ url.Values) (any, error) {
		return dependencies.People.Person(request.Context(), userID, request.PathValue("personID"))
	}))
	mux.HandleFunc("GET "+path+"/{personID}/alike", showList(dependencies, nil, func(request *http.Request, userID string, _ url.Values) (any, error) {
		return dependencies.People.Alike(request.Context(), userID, request.PathValue("personID"))
	}))
	mux.HandleFunc("GET "+path+"/{personID}/faces", showList(dependencies, []string{"unsure", "limit"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			if values.Get("unsure") != "true" {
				return nil, photolist.InputError(`only the faces with "unsure=true" are in a list`)
			}
			limit := 48
			if values.Has("limit") {
				limit, _ = strconv.Atoi(values.Get("limit")) // 0 is no limit that the list accepts
			}
			faces, err := dependencies.People.Unsure(request.Context(), userID, request.PathValue("personID"), limit)
			return map[string]any{"faces": faces}, err
		}))
	mux.HandleFunc("GET /api/v1/faces/{faceID}/picture", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		file, err := dependencies.People.Picture(request.Context(), session.User.ID, request.PathValue("faceID"))
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		delivery, err := dependencies.Gallery.OpenPreviewFile(request.Context(), file)
		if errors.Is(err, storage.ErrObjectNotFound) {
			if failed := dependencies.FaceSettings.Lost(request.Context(), file.ID); failed != nil {
				err = failed
			}
		}
		sendPreview(writer, request, dependencies, file.ID, delivery, err)
	})

	mux.HandleFunc("POST /api/v1/photos/{photoID}/faces", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body struct {
			Area *photolist.Area `json:"area"`
			people.Who
		}
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumPeopleBody) {
			return
		}
		if body.Area == nil {
			writeListError(writer, request, dependencies, photolist.InputError(`"area" is needed`))
			return
		}
		face, undo, err := dependencies.People.Mark(request.Context(), actorOf(session), request.PathValue("photoID"),
			people.MarkInput{Area: *body.Area, Who: body.Who})
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"face": face, "undo": undo})
	})
	mux.HandleFunc("DELETE /api/v1/faces/{faceID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		undo, err := dependencies.People.DeleteMark(request.Context(), actorOf(session), request.PathValue("faceID"))
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]string{"undo": undo})
	})

	mux.HandleFunc("PATCH "+path+"/{personID}", changePeople(dependencies,
		func(request *http.Request, actor changelog.Actor, change people.Change) (string, error) {
			return dependencies.People.Change(request.Context(), actor, request.PathValue("personID"), change)
		}))
	join := changePeople(dependencies, func(request *http.Request, actor changelog.Actor, body struct {
		Person string `json:"person"`
		people.Faces
	}) (string, error) {
		return dependencies.People.Join(request.Context(), actor, request.PathValue("personID"), body.Person, body.Faces)
	})
	check := changePeople(dependencies, func(request *http.Request, actor changelog.Actor, body struct {
		people.Faces
		NotIn []string `json:"not_in"`
	}) (string, error) {
		return dependencies.People.Check(request.Context(), actor, request.PathValue("personID"), body.Faces, body.NotIn)
	})
	// With a pattern for each of the two, the mux could not tell whether
	// "doubts/join" is about a doubt or about a person.
	mux.HandleFunc("POST "+path+"/{personID}/{what}", func(writer http.ResponseWriter, request *http.Request) {
		switch request.PathValue("what") {
		case "join":
			join(writer, request)
		case "faces":
			check(writer, request)
		default:
			writeListError(writer, request, dependencies, photolist.ErrNotFound)
		}
	})
	mux.HandleFunc("POST "+path+"/join", changePeople(dependencies, func(request *http.Request, actor changelog.Actor, union people.Union) (string, error) {
		return dependencies.People.Unite(request.Context(), actor, union)
	}))
	mux.HandleFunc("POST "+path+"/faces", changePeople(dependencies, func(request *http.Request, actor changelog.Actor, body struct {
		people.Who
		Faces []string `json:"faces"`
	}) (string, error) {
		return dependencies.People.Give(request.Context(), actor, body.Faces, body.Who)
	}))
	mux.HandleFunc("POST "+path+"/photos", changePeople(dependencies, func(request *http.Request, actor changelog.Actor, body struct {
		people.Who
		Photos []string `json:"photos"`
	}) (string, error) {
		return dependencies.People.AddTo(request.Context(), actor, body.Photos, body.Who)
	}))
	mux.HandleFunc("POST "+path+"/doubts", changePeople(dependencies, func(request *http.Request, actor changelog.Actor, body struct {
		people.Union
		Reason string `json:"reason"`
	}) (string, error) {
		return dependencies.People.Ask(request.Context(), actor, body.Union, body.Reason)
	}))
	mux.HandleFunc("POST "+path+"/doubts/{doubtID}", changePeople(dependencies, func(request *http.Request, actor changelog.Actor, body struct {
		Same *bool `json:"same"`
	}) (string, error) {
		if body.Same == nil {
			return "", photolist.InputError(`"same" has to be true or false`)
		}
		return dependencies.People.Answer(request.Context(), actor, request.PathValue("doubtID"), *body.Same)
	}))
	mux.HandleFunc("POST "+path+"/undo/{stepID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if err := dependencies.People.Undo(request.Context(), actorOf(session), request.PathValue("stepID")); err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})
}

// changePeople answers with the ID of what has been done, to take it back.
func changePeople[Body any](dependencies Dependencies, change func(request *http.Request, actor changelog.Actor, body Body) (undo string, err error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body Body
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumPeopleBody) {
			return
		}
		undo, err := change(request, actorOf(session), body)
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]string{"undo": undo})
	}
}

// facesEnabled says whether the gallery looks for faces, so that there are pages about
// people.
func facesEnabled(request *http.Request, dependencies Dependencies) bool {
	if dependencies.Identity == nil || dependencies.People == nil || dependencies.FaceSettings == nil {
		return false
	}
	enabled, err := dependencies.FaceSettings.Enabled(request.Context())
	if err != nil {
		dependencies.Logger.Error("read the settings for faces", "request_id", requestID(request), "error", err)
	}
	return enabled
}
