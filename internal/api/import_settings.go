package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// ImportSettings reads and saves the limits for importing.
type ImportSettings interface {
	Limits(context.Context) (importsettings.Limits, error)
	SaveLimits(context.Context, settings.Actor, importsettings.Limits) error
}

func registerImportSettingsRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/admin/settings/importing", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		limits, err := dependencies.ImportSettings.Limits(request.Context())
		if err != nil {
			writeImportSettingsError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, limits)
	})
	mux.HandleFunc("PUT /api/v1/admin/settings/importing", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var limits importsettings.Limits
		if !decodeIdentityJSON(writer, request, &limits) {
			return
		}
		if err := dependencies.ImportSettings.SaveLimits(request.Context(), settings.Actor{
			UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request),
		}, limits); err != nil {
			writeImportSettingsError(writer, request, dependencies, err)
			return
		}
		writeJSON(writer, http.StatusOK, limits)
	})
}

func writeImportSettingsError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, importsettings.ErrInvalidLimits):
		writeError(writer, request, http.StatusBadRequest, "invalid_import_limits", "one of the limits for importing is out of range")
	case errors.Is(err, settings.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
	default:
		dependencies.Logger.Error("import settings", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusServiceUnavailable, "import_settings_unavailable", "the settings for importing are unavailable")
	}
}
