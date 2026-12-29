package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/safedial"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// NextcloudSettings reads and saves the Nextcloud server that an administrator
// chose, and counts the accounts that depend on it.
type NextcloudSettings interface {
	Server(context.Context) (nextcloudsettings.Server, error)
	Accounts(context.Context) (int, error)
	SaveServer(context.Context, settings.Actor, nextcloudsettings.Server) (nextcloudsettings.Server, error)
}

func registerNextcloudSettingsRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/admin/settings/nextcloud", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); !ok {
			return
		}
		server, err := dependencies.NextcloudSettings.Server(request.Context())
		if err != nil {
			writeNextcloudSettingsError(writer, request, dependencies, err)
			return
		}
		writeNextcloudServer(writer, request, dependencies, server)
	})
	mux.HandleFunc("PUT /api/v1/admin/settings/nextcloud", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, server, ok := readNextcloudServer(writer, request, dependencies)
		if !ok {
			return
		}
		saved, err := dependencies.NextcloudSettings.SaveServer(request.Context(), settings.Actor{
			UserID: session.User.ID, SessionID: session.ID, RequestID: requestID(request),
		}, server)
		if err != nil {
			writeNextcloudSettingsError(writer, request, dependencies, err)
			return
		}
		writeNextcloudServer(writer, request, dependencies, saved)
	})
	mux.HandleFunc("POST /api/v1/admin/settings/nextcloud/test", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		_, server, ok := readNextcloudServer(writer, request, dependencies)
		if !ok {
			return
		}
		version, err := dependencies.Nextcloud.TestServer(request.Context(), server)
		if errors.Is(err, nextcloudsettings.ErrInvalidAddress) || errors.Is(err, nextcloudsettings.ErrNotEncrypted) {
			writeNextcloudSettingsError(writer, request, dependencies, err)
			return
		}
		if err != nil {
			code, message := nextcloudTestProblem(err, server)
			writeError(writer, request, http.StatusUnprocessableEntity, code, message)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]string{"version": version})
	})
}

func readNextcloudServer(writer http.ResponseWriter, request *http.Request, dependencies Dependencies,
) (session identity.Session, server nextcloudsettings.Server, ok bool) {
	session, ok = requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) ||
		!decodeIdentityJSON(writer, request, &server) {
		return session, server, false
	}
	server.URL = strings.TrimSpace(server.URL)
	return session, server, true
}

func writeNextcloudServer(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, server nextcloudsettings.Server) {
	accounts, err := dependencies.NextcloudSettings.Accounts(request.Context())
	if err != nil {
		writeNextcloudSettingsError(writer, request, dependencies, err)
		return
	}
	writeJSON(writer, http.StatusOK, struct {
		nextcloudsettings.Server
		// PlainHTTP is for a warning: everybody in the network can read along.
		PlainHTTP bool `json:"plain_http"`
		Accounts  int  `json:"accounts"`
	}{server, server.PlainHTTP(), accounts})
}

func writeNextcloudSettingsError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, err error) {
	switch {
	case errors.Is(err, nextcloudsettings.ErrInvalidAddress):
		writeError(writer, request, http.StatusBadRequest, "invalid_nextcloud_address", "enter the address as in the browser, for example https://cloud.example.com")
	case errors.Is(err, nextcloudsettings.ErrNotEncrypted):
		writeError(writer, request, http.StatusBadRequest, "nextcloud_not_encrypted", "an address with http:// has to be in your own network")
	case errors.Is(err, identity.ErrNextcloudAddressInUse):
		writeError(writer, request, http.StatusConflict, "nextcloud_address_in_use", "accounts of another Nextcloud already use this address")
	case errors.Is(err, settings.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
	default:
		dependencies.Logger.Error("Nextcloud settings", "request_id", requestID(request), "error", err)
		writeError(writer, request, http.StatusServiceUnavailable, "nextcloud_settings_unavailable", "the Nextcloud settings are unavailable")
	}
}

// nextcloudTestProblem says why the test of a server failed. Whether an address
// was refused as private or as public depends on what the person had chosen.
func nextcloudTestProblem(err error, server nextcloudsettings.Server) (code, message string) {
	switch {
	case errors.Is(err, safedial.ErrRefused) && server.OwnNetwork:
		return "nextcloud_public_address", "the address is not in your own network"
	case errors.Is(err, safedial.ErrRefused):
		return "nextcloud_private_address", "the address leads to a private network"
	case errors.Is(err, nextcloud.ErrCertificate):
		return "nextcloud_certificate", "the server has no valid certificate for this address"
	case errors.Is(err, nextcloud.ErrNotNextcloud):
		return "not_nextcloud", "the server at this address is not a Nextcloud"
	case errors.Is(err, nextcloud.ErrMaintenance):
		return "nextcloud_maintenance", "Nextcloud is in maintenance mode"
	default:
		return "nextcloud_unreachable", "nothing answers at this address"
	}
}

// nextcloudEnabled reports whether people can connect a Nextcloud account now.
func nextcloudEnabled(request *http.Request, dependencies Dependencies) bool {
	if dependencies.Identity == nil || dependencies.Nextcloud == nil || dependencies.NextcloudSettings == nil {
		return false
	}
	server, err := dependencies.NextcloudSettings.Server(request.Context())
	if err != nil {
		dependencies.Logger.Error("read the Nextcloud settings", "request_id", requestID(request), "error", err)
	}
	return err == nil && server.URL != ""
}
