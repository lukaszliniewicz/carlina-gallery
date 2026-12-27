package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/aisettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// AISettings connects the AI providers of the gallery.
type AISettings interface {
	Providers(context.Context) ([]aisettings.Provider, error)
	Connect(context.Context, settings.Actor, aisettings.NewProvider) (aisettings.Provider, error)
	Change(context.Context, settings.Actor, string, aisettings.ProviderChange) (aisettings.Provider, error)
	Remove(context.Context, settings.Actor, string) error
	Check(context.Context, settings.Actor, string) (aisettings.Provider, error)
	Describers(context.Context) ([]providers.VisionProvider, error)
	SearchModels(context.Context) (search.SearchModels, error)
	ChooseSearchModel(ctx context.Context, actor settings.Actor, spaceID string) (search.SearchModels, error)
}

// Large enough for the key file of a Google service account.
const maximumAISettingsBodyBytes = 64 << 10

func registerAISettingsRoutes(mux *routes, dependencies Dependencies) {
	tested := func(request *http.Request, provider aisettings.Provider, err error) (any, error) {
		if err == nil && provider.CanDescribe && (provider.Describes == nil || provider.Describes.Problem == "") {
			tryAgain(request, dependencies, provider.Key)
		}
		return provider, err
	}
	mux.HandleFunc("GET /api/v1/admin/settings/ai", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		connected, err := dependencies.AISettings.Providers(request.Context())
		if err != nil {
			writeAISettingsError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"providers": connected})
	})
	mux.HandleFunc("GET /api/v1/admin/settings/ai/search", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		models, err := dependencies.AISettings.SearchModels(request.Context())
		if err != nil {
			writeAISettingsError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, models)
	})
	mux.HandleFunc("PUT /api/v1/admin/settings/ai/search", func(writer http.ResponseWriter, request *http.Request) {
		var input struct {
			SpaceID string `json:"space_id"`
		}
		changeAISettings(writer, request, dependencies, &input, http.StatusOK, func(actor settings.Actor) (any, error) {
			return dependencies.AISettings.ChooseSearchModel(request.Context(), actor, input.SpaceID)
		})
	})
	mux.HandleFunc("POST /api/v1/admin/settings/ai/providers", func(writer http.ResponseWriter, request *http.Request) {
		var input aisettings.NewProvider
		changeAISettings(writer, request, dependencies, &input, http.StatusCreated, func(actor settings.Actor) (any, error) {
			provider, err := dependencies.AISettings.Connect(request.Context(), actor, input)
			return tested(request, provider, err)
		})
	})
	mux.HandleFunc("PUT /api/v1/admin/settings/ai/providers/{key}", func(writer http.ResponseWriter, request *http.Request) {
		var input aisettings.ProviderChange
		changeAISettings(writer, request, dependencies, &input, http.StatusOK, func(actor settings.Actor) (any, error) {
			provider, err := dependencies.AISettings.Change(request.Context(), actor, request.PathValue("key"), input)
			return tested(request, provider, err)
		})
	})
	mux.HandleFunc("DELETE /api/v1/admin/settings/ai/providers/{key}", func(writer http.ResponseWriter, request *http.Request) {
		changeAISettings(writer, request, dependencies, nil, http.StatusNoContent, func(actor settings.Actor) (any, error) {
			return nil, dependencies.AISettings.Remove(request.Context(), actor, request.PathValue("key"))
		})
	})
	mux.HandleFunc("POST /api/v1/admin/settings/ai/providers/{key}/check", func(writer http.ResponseWriter, request *http.Request) {
		changeAISettings(writer, request, dependencies, nil, http.StatusOK, func(actor settings.Actor) (any, error) {
			provider, err := dependencies.AISettings.Check(request.Context(), actor, request.PathValue("key"))
			return tested(request, provider, err)
		})
	})
}

func changeAISettings(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
	input any, status int, change func(settings.Actor) (any, error),
) {
	noStore(writer)
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if input != nil && !decodeIdentityJSONWithLimit(writer, request, input, maximumAISettingsBodyBytes) {
		return
	}
	// The answer waits for the provider, for longer than other answers may take.
	// Test recorders have no deadline to set.
	_ = http.NewResponseController(writer).SetWriteDeadline(time.Now().Add(aisettings.TestTimeout + 30*time.Second))
	result, err := change(settings.Actor{UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request)})
	switch {
	case err != nil:
		writeAISettingsError(writer, request, dependencies, err)
	case status == http.StatusNoContent:
		writer.WriteHeader(status)
	default:
		writeJSON(writer, status, result)
	}
}

func writeAISettingsError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	var failed *aisettings.TestError
	switch {
	case errors.As(err, &failed):
		answer := map[string]any{
			"code": failed.Problem, "message": "the provider did not pass its test", "request_id": requestID(request),
		}
		if failed.Problem == aisettings.ProblemModelNotFound {
			answer["models"] = append([]string{}, failed.Models...)
		}
		writeJSON(writer, http.StatusUnprocessableEntity, map[string]any{"error": answer})
	case errors.Is(err, aisettings.ErrInvalid):
		writeError(writer, request, http.StatusBadRequest, "invalid_provider", "the provider settings are not valid")
	case errors.Is(err, aisettings.ErrCredentialRequired):
		writeError(writer, request, http.StatusUnprocessableEntity, string(aisettings.ProblemCredentialRequired), "the key of the provider has to be entered")
	case errors.Is(err, aisettings.ErrNotFound):
		writeError(writer, request, http.StatusNotFound, "provider_not_found", "the provider is not connected")
	case errors.Is(err, aisettings.ErrAlreadyConnected):
		writeError(writer, request, http.StatusConflict, "provider_already_connected", "the model is already connected")
	case errors.Is(err, aisettings.ErrChangedMeanwhile):
		writeError(writer, request, http.StatusConflict, "provider_changed", "the provider was changed meanwhile")
	case errors.Is(err, settings.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
	default:
		dependencies.Logger.Error("AI settings", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusServiceUnavailable, "ai_settings_unavailable", "the AI settings are unavailable")
	}
}
