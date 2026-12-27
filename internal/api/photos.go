package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/albums"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photochanges"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
	"github.com/lukaszliniewicz/carlina-gallery/internal/placenames"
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
	Summary(ctx context.Context, userID string, which photolist.Which) (photolist.Summary, error)
	Suggestions(ctx context.Context, userID, text, kind string, selection photolist.Selection) ([]photolist.Suggestion, error)
	Labels(ctx context.Context, userID, selection string) ([]photolist.Label, error)
	Originals(ctx context.Context, userID string, which photolist.Which) ([]photolist.Original, error)
}

// PhotoChanges is everything that changes photos.
type PhotoChanges interface {
	Apply(ctx context.Context, actor photochanges.Actor, which photolist.Which, change photochanges.Change) (photochanges.Result, error)
}

const (
	// 10,000 photos with their positions in an album have about 900 KB.
	maximumChangeBody = 2 << 20
	// A change of a whole library takes minutes.
	maximumChangeTime = 20 * time.Minute
)

func registerPhotoRoutes(mux *http.ServeMux, dependencies Dependencies) {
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
	mux.HandleFunc("POST /api/v1/photos/summary", askAboutPhotos(dependencies,
		func(request *http.Request, session identity.Session, which photolist.Which) (any, error) {
			return lists.Summary(request.Context(), session.User.ID, which)
		}))
	mux.HandleFunc("POST /api/v1/photos/changes", askAboutPhotos(dependencies,
		func(request *http.Request, session identity.Session, body struct {
			photolist.Which
			Change json.RawMessage `json:"change"`
		}) (any, error) {
			change, err := photochanges.Parse(body.Change)
			if err != nil {
				return nil, err
			}
			// Half of a change is worse than one that nobody waits for any more.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), maximumChangeTime)
			defer cancel()
			return dependencies.PhotoChanges.Apply(ctx, sourceMutationActor(session, request), body.Which, change)
		}))
	registerPhotoArchiveRoutes(mux, dependencies)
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
		answer, err := read(request, session.User.ID, values)
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, answer)
	}
}

// askAboutPhotos is for questions and changes whose photos do not fit into an
// address.
func askAboutPhotos[Body any](dependencies Dependencies, answer func(request *http.Request, session identity.Session, body Body) (any, error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body Body
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumChangeBody) {
			return
		}
		// Test recorders have no deadline to set.
		_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(maximumChangeTime + time.Minute))
		result, err := answer(request, session, body)
		if number, other := errors.AsType[photolist.OtherNumber](err); other {
			writeJSON(writer, http.StatusConflict, map[string]any{"photos": int(number), "error": map[string]any{
				"code": "other_number", "message": number.Error(), "request_id": requestID(request),
			}})
			return
		}
		if err != nil {
			writeListError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	}
}

func writeListError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	wrong, isInput := errors.AsType[photolist.InputError](err)
	switch {
	case isInput:
		writeError(writer, request, http.StatusBadRequest, "invalid_query", wrong.Error())
	case errors.Is(err, photolist.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "not_found", "this is gone, or you may not see it")
	case errors.Is(err, photochanges.ErrSignedOut):
		writeError(writer, request, http.StatusUnauthorized, "authentication_required", "authentication is required")
	case errors.Is(err, errArchiveRunning):
		writeError(writer, request, http.StatusConflict, "archive_running", "one download is still running, please wait until it has finished")
	case errors.Is(err, albums.ErrNotAllowed):
		writeError(writer, request, http.StatusForbidden, "not_allowed", "you may look at this, but not change it")
	default:
		dependencies.Logger.Error("photos", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "photos_failed", "this did not work")
	}
}
