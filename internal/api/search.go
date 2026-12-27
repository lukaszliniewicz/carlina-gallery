package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const maximumSemanticRequestBytes = 64 << 10

type createEmbeddingRunRequest struct {
	SpaceID                   string   `json:"space_id"`
	ActivateWhenReady         bool     `json:"activate_when_ready"`
	AllowManaged              bool     `json:"allow_managed"`
	SourceBindingIDs          []string `json:"source_binding_ids"`
	ApproveExternalProcessing bool     `json:"approve_external_processing"`
}

func registerSemanticSearchRoutes(mux *http.ServeMux, dependencies Dependencies) {
	registerCPUMaintenanceRoutes(mux, dependencies)
	mux.HandleFunc("GET /api/v1/embeddings/providers", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireSession(writer, request, dependencies); !ok {
			return
		}
		if dependencies.EmbeddingAdmin == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "embeddings_unavailable", "embedding administration is not configured")
			return
		}
		profiles, err := dependencies.EmbeddingAdmin.ListProviders(request.Context())
		if err != nil {
			writeSemanticError(writer, request, dependencies, "list embedding providers", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"providers": profiles})
	})

	mux.HandleFunc("GET /api/v1/embeddings/spaces", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireSession(writer, request, dependencies); !ok {
			return
		}
		if dependencies.EmbeddingAdmin == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "embeddings_unavailable", "embedding administration is not configured")
			return
		}
		spaces, err := dependencies.EmbeddingAdmin.ListSpaces(request.Context())
		if err != nil {
			writeSemanticError(writer, request, dependencies, "list embedding spaces", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"spaces": spaces})
	})

	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/embedding-runs", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireEmbeddingAdministration(writer, request, dependencies) {
			return
		}
		runs, err := dependencies.EmbeddingAdmin.ListRuns(request.Context(), session.User.ID, request.PathValue("libraryID"))
		if err != nil {
			writeSemanticError(writer, request, dependencies, "list embedding runs", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"runs": runs})
	})

	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/embedding-runs", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) ||
			!requireEmbeddingAdministration(writer, request, dependencies) {
			return
		}
		var body createEmbeddingRunRequest
		if !decodeBoundedSemanticJSON(writer, request, &body) {
			return
		}
		run, err := dependencies.EmbeddingAdmin.CreateRun(request.Context(), search.CreateRunRequest{
			LibraryID: request.PathValue("libraryID"), SpaceID: body.SpaceID,
			CreatedBy: session.User.ID, ActivateWhenReady: body.ActivateWhenReady,
			AllowManaged: body.AllowManaged, SourceBindingIDs: body.SourceBindingIDs,
			ApproveExternalProcessing: body.ApproveExternalProcessing,
			RequestID:                 requestID(request),
		})
		if err != nil {
			writeSemanticError(writer, request, dependencies, "create embedding run", err)
			return
		}
		writeJSON(writer, http.StatusAccepted, run)
	})

	for action, operation := range map[string]func(*http.Request, string, string) (search.Run, error){
		"cancel": func(request *http.Request, actorID, runID string) (search.Run, error) {
			return dependencies.EmbeddingAdmin.CancelRun(request.Context(), actorID, runID, requestID(request))
		},
		"activate": func(request *http.Request, actorID, runID string) (search.Run, error) {
			return dependencies.EmbeddingAdmin.ActivateRun(request.Context(), actorID, runID, requestID(request))
		},
	} {
		action, operation := action, operation
		mux.HandleFunc("POST /api/v1/embedding-runs/{runID}/"+action, func(writer http.ResponseWriter, request *http.Request) {
			noStore(writer)
			session, ok := requireSession(writer, request, dependencies)
			if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) ||
				!requireEmbeddingAdministration(writer, request, dependencies) {
				return
			}
			run, err := operation(request, session.User.ID, request.PathValue("runID"))
			if err != nil {
				writeSemanticError(writer, request, dependencies, action+" embedding run", err)
				return
			}
			writeJSON(writer, http.StatusOK, run)
		})
	}

	mux.HandleFunc("DELETE /api/v1/embedding-runs/{runID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) ||
			!requireEmbeddingAdministration(writer, request, dependencies) {
			return
		}
		var body struct {
			InactiveOnly bool `json:"inactive_only"`
		}
		if request.ContentLength != 0 && !decodeBoundedSemanticJSON(writer, request, &body) {
			return
		}
		operation := dependencies.EmbeddingAdmin.PurgeRun
		if body.InactiveOnly {
			inactivePurger, ok := dependencies.EmbeddingAdmin.(interface {
				PurgeInactiveRun(context.Context, string, string, string) (search.Run, error)
			})
			if !ok {
				writeSemanticError(writer, request, dependencies, "purge retained embedding run", search.ErrEmbeddingUnavailable)
				return
			}
			operation = inactivePurger.PurgeInactiveRun
		}
		run, err := operation(request.Context(), session.User.ID, request.PathValue("runID"), requestID(request))
		if err != nil {
			writeSemanticError(writer, request, dependencies, "purge embedding run", err)
			return
		}
		writeJSON(writer, http.StatusAccepted, run)
	})
}

func requireEmbeddingAdministration(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) bool {
	if dependencies.EmbeddingAdmin != nil {
		return true
	}
	writeError(writer, request, http.StatusServiceUnavailable, "embeddings_unavailable", "embedding administration is not configured")
	return false
}

func decodeBoundedSemanticJSON(writer http.ResponseWriter, request *http.Request, target any) bool {
	if request.ContentLength > maximumSemanticRequestBytes {
		writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumSemanticRequestBytes)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		var maximumBytesError *http.MaxBytesError
		if errors.As(err, &maximumBytesError) {
			writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
			return false
		}
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must be one JSON object")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var maximumBytesError *http.MaxBytesError
		if errors.As(err, &maximumBytesError) {
			writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
			return false
		}
		writeError(writer, request, http.StatusBadRequest, "invalid_json", "the request body must contain one JSON object")
		return false
	}
	return true
}

func writeSemanticError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	operation string, err error,
) {
	switch {
	case errors.Is(err, search.ErrInvalidInput):
		writeError(writer, request, http.StatusBadRequest, "invalid_embedding_request", "the embedding request is invalid")
	case errors.Is(err, search.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "embedding_access_forbidden", "the embedding operation is not permitted")
	case errors.Is(err, search.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "embedding_not_found", "the embedding resource was not found")
	case errors.Is(err, search.ErrConflict), errors.Is(err, search.ErrRunNotReady):
		writeError(writer, request, http.StatusConflict, "embedding_state_conflict", "the embedding run is not in a compatible state")
	case errors.Is(err, search.ErrEmbeddingUnavailable):
		writer.Header().Set("Retry-After", "5")
		writeError(writer, request, http.StatusServiceUnavailable, "embedding_provider_unavailable", "one or more selected embedding providers are unavailable")
	default:
		var providerError *providers.ProviderError
		if errors.As(err, &providerError) {
			dependencies.Logger.Warn(operation, "request_id", requestID(request), "provider_code", providerError.Code)
			writer.Header().Set("Retry-After", "5")
			writeError(writer, request, http.StatusServiceUnavailable, "embedding_provider_unavailable", "the selected embedding provider is unavailable")
			return
		}
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusInternalServerError, "embedding_operation_failed", "the embedding operation could not be completed")
	}
}
