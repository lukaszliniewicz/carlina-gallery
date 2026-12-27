package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/lukaszliniewicz/carlina-gallery/internal/photolist"
)

// PhotoLists says which photos and folders a person may see.
type PhotoLists interface {
	Page(ctx context.Context, userID string, query photolist.Query) (photolist.Page, error)
	Months(ctx context.Context, userID string, selection photolist.Selection, sort string) (photolist.Months, error)
	Folders(ctx context.Context, userID string) ([]photolist.SourceFolder, error)
	Folder(ctx context.Context, userID, id string) (photolist.Folder, error)
}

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

// showList answers with a list, for an address that has only the known
// parameters.
func showList(dependencies Dependencies, known []string, read func(request *http.Request, userID string, values url.Values) (any, error)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		values, err := url.ParseQuery(request.URL.RawQuery)
		if err != nil {
			writeError(writer, request, http.StatusBadRequest, "invalid_query", "the address of the list is not valid")
			return
		}
		for name, given := range values {
			if !slices.Contains(known, name) || len(given) != 1 {
				writeError(writer, request, http.StatusBadRequest, "invalid_query", "unknown or repeated "+strconv.Quote(name[:min(len(name), 100)])+" in the address of the list")
				return
			}
		}
		answer, err := read(request, session.User.ID, values)
		if wrong, isInput := errors.AsType[photolist.InputError](err); isInput {
			writeError(writer, request, http.StatusBadRequest, "invalid_query", wrong.Error())
			return
		}
		if errors.Is(err, photolist.ErrNotFound) {
			writeError(writer, request, http.StatusNotFound, "not_found", "this folder is gone, or you may not see it")
			return
		}
		if err != nil {
			dependencies.Logger.Error("list photos", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusInternalServerError, "photos_failed", "the photos could not be loaded")
			return
		}
		writeJSON(writer, http.StatusOK, answer)
	}
}
