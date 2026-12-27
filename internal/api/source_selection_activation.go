package api

import (
	"context"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type sourceSelectionActivationCanceller interface {
	CancelSelectionActivation(context.Context, identity.Session, string, string, string) (source.SelectionState, error)
}

func registerSourceSelectionActivationRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/sources/{sourceID}/selection/activations/{workID}/cancel", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !requireSourceService(writer, request, dependencies) {
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		service, ok := dependencies.Sources.(sourceSelectionActivationCanceller)
		if !ok {
			writeSourceError(writer, request, dependencies, "cancel source selection activation", source.ErrNotFound)
			return
		}
		state, err := service.CancelSelectionActivation(request.Context(), session, request.PathValue("sourceID"), request.PathValue("workID"), requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "cancel source selection activation", err)
			return
		}
		writeJSON(writer, http.StatusOK, state)
	})
}

var _ sourceSelectionActivationCanceller = (*source.Coordinator)(nil)
