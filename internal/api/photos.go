package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/people"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
	"github.com/lukaszliniewicz/carlina-gallery/internal/queue"
	"github.com/lukaszliniewicz/carlina-gallery/internal/tags"
)

// PhotoLists says which photos and folders a person may see.
type PhotoLists interface {
	Page(ctx context.Context, userID string, query photolist.Query) (photolist.Page, error)
	Months(ctx context.Context, userID string, selection photolist.Selection, sort string) (photolist.Months, error)
	Folders(ctx context.Context, userID string) ([]photolist.SourceFolder, error)
	Folder(ctx context.Context, userID, id string) (photolist.Folder, error)
	Details(ctx context.Context, userID, id string) (photolist.Details, error)
	Albums(ctx context.Context, userID string) ([]photolist.Album, error)
	Album(ctx context.Context, userID, id string) (photolist.Album, error)
	Moves(ctx context.Context, userID string) (photolist.Moves, error)
	Places(ctx context.Context, text string) ([]placenames.Place, error)
	PlacesOfPhotos(ctx context.Context, userID string) ([]photolist.Town, error)
	Summary(ctx context.Context, userID string, which photolist.Which) (photolist.Summary, error)
	Within(ctx context.Context, userID string, which photolist.Which) ([]string, error)
	Proposed(ctx context.Context, userID string) ([]photolist.Proposed, error)
	Suggestions(ctx context.Context, userID, text, kind string, selection photolist.Selection) ([]photolist.Suggestion, error)
	Labels(ctx context.Context, userID, selection string) ([]photolist.Label, error)
	Map(ctx context.Context, userID string, selection photolist.Selection, box photolist.Box, zoom int) (photolist.Map, error)
	Originals(ctx context.Context, userID string, which photolist.Which) ([]photolist.Original, error)
	Files(ctx context.Context, userID, libraryID string, hashes []string) (map[string]string, error)
}

func registerPhotoRoutes(mux *routes, dependencies Dependencies) {
	lists := dependencies.Photos
	mux.HandleFunc("GET /api/v1/photos", showList(dependencies, []string{"selection", "sort", "month", "after", "before", "limit"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			selection, err := photolist.ParseSelection(values.Get("selection"))
			if err != nil {
				return nil, err
			}
			limit := 200
			if values.Has("limit") {
				limit, _ = strconv.Atoi(values.Get("limit")) // 0 is no limit that the list accepts
			}
			return lists.Page(request.Context(), userID, photolist.Query{
				Selection: selection, Sort: values.Get("sort"), Month: values.Get("month"),
				After: values.Get("after"), Before: values.Get("before"), Limit: limit,
			})
		}))
	mux.HandleFunc("GET /api/v1/photos/months", showList(dependencies, []string{"selection", "sort"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			selection, err := photolist.ParseSelection(values.Get("selection"))
			if err != nil {
				return nil, err
			}
			return lists.Months(request.Context(), userID, selection, values.Get("sort"))
		}))
	mux.HandleFunc("GET /api/v1/photos/{photoID}", showList(dependencies, nil,
		func(request *http.Request, userID string, _ url.Values) (any, error) {
			return lists.Details(request.Context(), userID, request.PathValue("photoID"))
		}))
	mux.HandleFunc("GET /api/v1/photos/trash/problems", showList(dependencies, nil,
		func(request *http.Request, userID string, _ url.Values) (any, error) {
			return lists.Moves(request.Context(), userID)
		}))
	mux.HandleFunc("GET /api/v1/photos/suggestions", showList(dependencies, []string{"text", "selection", "kind"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			selection, err := photolist.ParseSelection(values.Get("selection"))
			if err != nil {
				return nil, err
			}
			suggestions, err := lists.Suggestions(request.Context(), userID, values.Get("text"), values.Get("kind"), selection)
			return map[string]any{"suggestions": suggestions}, err
		}))
	mux.HandleFunc("GET /api/v1/photos/labels", showList(dependencies, []string{"selection"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			labels, err := lists.Labels(request.Context(), userID, values.Get("selection"))
			return map[string]any{"labels": labels}, err
		}))
	mux.HandleFunc("GET /api/v1/photos/places", showList(dependencies, nil,
		func(request *http.Request, userID string, _ url.Values) (any, error) {
			places, err := lists.PlacesOfPhotos(request.Context(), userID)
			return map[string]any{"places": places}, err
		}))
	mux.HandleFunc("GET /api/v1/photos/map", showList(dependencies, []string{"zoom", "box", "selection"},
		func(request *http.Request, userID string, values url.Values) (any, error) {
			selection, err := photolist.ParseSelection(values.Get("selection"))
			if err != nil {
				return nil, err
			}
			box, err := photolist.ParseBox(values.Get("box"))
			if err != nil {
				return nil, err
			}
			zoom, err := strconv.Atoi(values.Get("zoom"))
			if err != nil {
				return nil, photolist.InputError("a map needs its zoom, a whole number")
			}
			return lists.Map(request.Context(), userID, selection, box, zoom)
		}))
	mux.HandleFunc("POST /api/v1/photos/summary", askAboutPhotos(dependencies,
		func(request *http.Request, session identity.Session, which photolist.Which) (any, error) {
			return lists.Summary(request.Context(), session.User.ID, which)
		}))
	mux.HandleFunc("POST /api/v1/photos/within", askAboutPhotos(dependencies,
		func(request *http.Request, session identity.Session, which photolist.Which) (any, error) {
			photos, err := lists.Within(request.Context(), session.User.ID, which)
			return map[string]any{"photos": photos}, err
		}))
	registerPhotoArchiveRoutes(mux, dependencies)
	mux.HandleFunc("POST /api/v1/photos/changes", changePhotos(dependencies))
	mux.HandleFunc("GET /api/v1/places", showList(dependencies, []string{"text"},
		func(request *http.Request, _ string, values url.Values) (any, error) {
			places, err := lists.Places(request.Context(), values.Get("text"))
			return map[string]any{"places": places}, err
		}))
	mux.HandleFunc("GET /api/v1/folders", showList(dependencies, nil,
		func(request *http.Request, userID string, _ url.Values) (any, error) {
			folders, err := lists.Folders(request.Context(), userID)
			return map[string]any{"folders": folders}, err
		}))
	mux.HandleFunc("GET /api/v1/folders/{folderID}", showList(dependencies, nil,
		func(request *http.Request, userID string, _ url.Values) (any, error) {
			return lists.Folder(request.Context(), userID, request.PathValue("folderID"))
		}))
}

// showList answers with what somebody may see, for an address that has only the
// known parameters.
func showList(dependencies Dependencies, known []string, read func(request *http.Request, userID string, values url.Values) (any, error)) http.HandlerFunc {
	return show(dependencies, known, func(request *http.Request, session identity.Session, values url.Values) (any, error) {
		return read(request, session.User.ID, values)
	})
}

func show(dependencies Dependencies, known []string, read func(request *http.Request, session identity.Session, values url.Values) (any, error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		values, err := url.ParseQuery(request.URL.RawQuery)
		if err != nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_query", "the address is not valid")
			return
		}
		for name, given := range values {
			if !slices.Contains(known, name) || len(given) != 1 {
				writeError(writer, request, http.StatusBadRequest, "invalid_query", "unknown or repeated "+strconv.Quote(name[:min(len(name), 100)])+" in the address")
				return
			}
		}
		answer, err := read(request, session, values)
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, answer)
	}
}

// errOnlyLooks is the answer to somebody who may change no photo at all.
var errOnlyLooks = errors.New("this person may only look at photos")

// errOnlyPeople is the answer to a program that wants what is only for people.
var errOnlyPeople = errors.New("only a person can do this, on the page of the queue")

func writeListError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	wrong, isInput := errors.AsType[photolist.InputError](err)
	unavailable, isUnavailable := errors.AsType[photolist.Unavailable](err)
	missing, isMissing := errors.AsType[missingScopes](err)
	switch {
	case isInput:
		writeError(writer, request, http.StatusBadRequest, "invalid_query", wrong.Error())
	case isMissing:
		writeError(writer, request, http.StatusForbidden, "scope_missing", missing.Error())
	case isUnavailable:
		writeError(writer, request, http.StatusServiceUnavailable, "search_unavailable", unavailable.Error())
	case errors.Is(err, photolist.ErrNotFound), errors.Is(err, queue.ErrNotFound), errors.Is(err, tags.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "not_found", "this is gone, or you may not see it")
	case errors.Is(err, photochanges.ErrSignedOut), errors.Is(err, changelog.ErrEnded):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, changelog.ErrChangedSince), errors.Is(err, people.ErrChangedSince):
		writeError(writer, request, http.StatusConflict, "changed_since", changelog.ErrChangedSince.Error())
	case errors.Is(err, errArchiveRunning):
		writeError(writer, request, http.StatusConflict, "archive_running", "one download is still running, please wait until it has finished")
	case errors.Is(err, errOnlyPeople):
		writeError(writer, request, http.StatusForbidden, "not_for_programs", errOnlyPeople.Error())
	case errors.Is(err, people.ErrNameTaken):
		writeError(writer, request, http.StatusConflict, "name_taken", people.ErrNameTaken.Error())
	case errors.Is(err, people.ErrNamesDiffer):
		writeError(writer, request, http.StatusConflict, "names_differ", people.ErrNamesDiffer.Error())
	case errors.Is(err, people.ErrSaidDifferent):
		writeError(writer, request, http.StatusConflict, "said_different", people.ErrSaidDifferent.Error())
	case errors.Is(err, albums.ErrNeeded):
		writeError(writer, request, http.StatusConflict, "album_needed", albums.ErrNeeded.Error())
	case errors.Is(err, people.ErrFacesOff):
		writeError(writer, request, http.StatusConflict, "faces_off", people.ErrFacesOff.Error())
	case errors.Is(err, people.ErrSomebodyThere):
		writeError(writer, request, http.StatusConflict, "somebody_there", people.ErrSomebodyThere.Error())
	case errors.Is(err, people.ErrFoundByGallery):
		writeError(writer, request, http.StatusConflict, "found_by_gallery", people.ErrFoundByGallery.Error())
	case errors.Is(err, albums.ErrNotAllowed), errors.Is(err, people.ErrNotAllowed), errors.Is(err, errOnlyLooks), errors.Is(err, tags.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "not_allowed", "you may look at this, but not change it")
	default:
		dependencies.Logger.Error("photos", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "photos_failed", "this did not work")
	}
}
