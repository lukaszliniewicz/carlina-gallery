package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/computer"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// ImportSettings reads and saves the limits for importing.
type ImportSettings interface {
	Limits(context.Context) (importsettings.Limits, error)
	SaveLimits(context.Context, settings.Actor, importsettings.Limits) (importsettings.Limits, error)
}

// importSettingsAnswer has what somebody needs to know to choose the pace.
type importSettingsAnswer struct {
	importsettings.Limits
	Computer struct {
		Processors  int                         `json:"processors"`
		MemoryBytes int64                       `json:"memory_bytes"`
		AtOnce      map[importsettings.Pace]int `json:"at_once"`
	} `json:"computer"`
}

func registerImportSettingsRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/admin/settings/importing", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		limits, err := dependencies.ImportSettings.Limits(request.Context())
		writeImportSettings(writer, request, dependencies, limits, err)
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
		limits, err := dependencies.ImportSettings.SaveLimits(request.Context(), settings.Actor{
			UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request),
		}, limits)
		writeImportSettings(writer, request, dependencies, limits, err)
	})
}

func writeImportSettings(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, limits importsettings.Limits, err error) {
	if err != nil {
		writeImportSettingsError(writer, request, dependencies, err)
		return
	}
	// The worker, too, goes by what is known if this fails.
	here, err := computer.Look(dependencies.Config.PreviewDirectory)
	if err != nil {
		dependencies.Logger.Warn("look at the computer", "request_id", requestID(request), "error", observability.Cause(err))
	}
	answer := importSettingsAnswer{Limits: limits}
	answer.Computer.Processors, answer.Computer.MemoryBytes = here.Processors, here.MemoryBytes
	answer.Computer.AtOnce = map[importsettings.Pace]int{
		importsettings.PaceFull:       importsettings.PaceFull.AtOnce(here),
		importsettings.PaceBackground: importsettings.PaceBackground.AtOnce(here),
	}
	writeJSON(writer, http.StatusOK, answer)
}

func writeImportSettingsError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, importsettings.ErrInvalidLimits):
		writeError(writer, request, http.StatusBadRequest, "invalid_import_limits", "one of the limits for importing is out of range, or pace is neither full nor background")
	case errors.Is(err, settings.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
	default:
		dependencies.Logger.Error("import settings", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusServiceUnavailable, "import_settings_unavailable", "the settings for importing are unavailable")
	}
}
