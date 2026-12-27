package api

import (
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

type setCPUMaintenanceRequest struct {
	ExpectedGeneration *int64 `json:"expected_generation"`
	Enabled            *bool  `json:"enabled"`
	FromRunID          string `json:"from_run_id"`
}

func registerCPUMaintenanceRoutes(mux *http.ServeMux, dependencies Dependencies) {
	const route = "/api/v1/libraries/{libraryID}/embedding-maintenance"
	mux.HandleFunc("GET "+route, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		service, ok := dependencies.EmbeddingAdmin.(search.CPUMaintenanceService)
		if !ok {
			writeError(writer, request, http.StatusServiceUnavailable, "embeddings_unavailable", "CPU index maintenance is not configured")
			return
		}
		status, err := service.GetCPUMaintenance(request.Context(), session.User.ID, request.PathValue("libraryID"))
		if err != nil {
			writeSemanticError(writer, request, dependencies, "read CPU index maintenance", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
	mux.HandleFunc("POST "+route, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		service, ok := dependencies.EmbeddingAdmin.(search.CPUMaintenanceService)
		if !ok {
			writeError(writer, request, http.StatusServiceUnavailable, "embeddings_unavailable", "CPU index maintenance is not configured")
			return
		}
		var body setCPUMaintenanceRequest
		if !decodeBoundedSemanticJSON(writer, request, &body) {
			return
		}
		if body.Enabled == nil || body.ExpectedGeneration == nil || *body.ExpectedGeneration < 0 {
			writeSemanticError(writer, request, dependencies, "set CPU index maintenance", search.ErrInvalidInput)
			return
		}
		status, err := service.SetCPUMaintenance(request.Context(), search.SetCPUMaintenanceRequest{
			LibraryID: request.PathValue("libraryID"), ActorID: session.User.ID,
			ExpectedGeneration: *body.ExpectedGeneration, Enabled: *body.Enabled,
			FromRunID: body.FromRunID, RequestID: requestID(request),
		})
		if err != nil {
			writeSemanticError(writer, request, dependencies, "set CPU index maintenance", err)
			return
		}
		writeJSON(writer, http.StatusOK, status)
	})
}
