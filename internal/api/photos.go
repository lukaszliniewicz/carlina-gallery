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

// PhotoLists says which photos a person may see.
type PhotoLists interface {
	Page(ctx context.Context, userID string, query photolist.Query) (photolist.Page, error)
	Months(ctx context.Context, userID string, selection photolist.Selection, sort string) (photolist.Months, error)
}

func registerPhotoRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/photos", func(writer http.ResponseWriter, request *http.Request) {
		listPhotos(writer, request, dependencies, []string{"selection", "sort", "month", "after", "before", "limit"},
			func(userID string, selection photolist.Selection, values url.Values) (any, error) {
				limit := 200
				if values.Has("limit") {
					limit, _ = strconv.Atoi(values.Get("limit")) // 0 is no limit that the list accepts
				}
				return dependencies.Photos.Page(request.Context(), userID, photolist.Query{
					Selection: selection, Sort: values.Get("sort"), Month: values.Get("month"),
					After: values.Get("after"), Before: values.Get("before"), Limit: limit,
				})
			})
	})
	mux.HandleFunc("GET /api/v1/photos/months", func(writer http.ResponseWriter, request *http.Request) {
		listPhotos(writer, request, dependencies, []string{"selection", "sort"},
			func(userID string, selection photolist.Selection, values url.Values) (any, error) {
				return dependencies.Photos.Months(request.Context(), userID, selection, values.Get("sort"))
			})
	})
}

func listPhotos(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, known []string,
	list func(userID string, selection photolist.Selection, values url.Values) (any, error),
) {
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
	selection, err := photolist.ParseSelection(values.Get("selection"))
	var answer any
	if err == nil {
		answer, err = list(session.User.ID, selection, values)
	}
	if wrong, isInput := errors.AsType[photolist.InputError](err); isInput {
		writeError(writer, request, http.StatusBadRequest, "invalid_query", wrong.Error())
		return
	}
	if err != nil {
		dependencies.Logger.Error("list photos", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "photos_failed", "the photos could not be loaded")
		return
	}
	writeJSON(writer, http.StatusOK, answer)
}
