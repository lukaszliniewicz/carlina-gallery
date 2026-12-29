package api

import (
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

type membershipRequest struct {
	Role              string                     `json:"role"`
	LocationPrecision identity.LocationPrecision `json:"location_precision"`
	Seen              *int64                     `json:"revision"`
}

func registerMembershipAdministrationRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/admin/libraries", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.Admin == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "administration_unavailable", "membership administration is not configured")
			return
		}
		libraries, err := dependencies.Admin.ListLibraryDirectory(request.Context(), session.User.ID)
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "list library directory", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"libraries": libraries})
	})

	mux.HandleFunc("PUT /api/v1/admin/libraries/{libraryID}/members/{userID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) || !mayChangeAccess(writer, request, session) {
			return
		}
		if dependencies.Admin == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "administration_unavailable", "membership administration is not configured")
			return
		}
		var body membershipRequest
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		membership, err := dependencies.Admin.SetMembership(request.Context(), session,
			request.PathValue("libraryID"), request.PathValue("userID"), identity.SetMembershipInput{
				Role: body.Role, LocationPrecision: body.LocationPrecision, Seen: body.Seen,
			}, requestID(request))
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "set library membership", err)
			return
		}
		writeJSON(writer, http.StatusOK, membership)
	})

	mux.HandleFunc("DELETE /api/v1/admin/libraries/{libraryID}/members/{userID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) || !mayChangeAccess(writer, request, session) {
			return
		}
		if dependencies.Admin == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "administration_unavailable", "membership administration is not configured")
			return
		}
		if err := dependencies.Admin.RevokeMembership(request.Context(), session,
			request.PathValue("libraryID"), request.PathValue("userID"), requestID(request)); err != nil {
			writeIdentityServiceError(writer, request, dependencies, "revoke library membership", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})
}

// mayChangeAccess keeps programs away from what their own person may see and do.
func mayChangeAccess(writer http.ResponseWriter, request *http.Request, session identity.Session) bool {
	if session.Program != nil && request.PathValue("userID") == session.User.ID {
		writeError(writer, request, http.StatusForbidden, "not_for_programs", "a program cannot change what its own person may see")
		return false
	}
	return true
}

func registerLibraryRoutes(mux *routes, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/admin/libraries", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireAdministrator(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body struct {
			identity.NewLibrary
			OwnerID string `json:"owner_id"`
		}
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		id, err := dependencies.Admin.CreateLibrary(request.Context(), session, body.NewLibrary, body.OwnerID, requestID(request))
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "create a library", err)
			return
		}
		writeJSON(writer, http.StatusCreated, map[string]string{"library_id": id})
	})
	mux.HandleFunc("PUT /api/v1/libraries/{libraryID}/name", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		var body struct {
			Name string `json:"name"`
		}
		if !decodeIdentityJSON(writer, request, &body) {
			return
		}
		if err := dependencies.Admin.RenameLibrary(request.Context(), session, request.PathValue("libraryID"), body.Name, requestID(request)); err != nil {
			writeIdentityServiceError(writer, request, dependencies, "rename a library", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})
}

func requireAdministrator(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) (identity.Session, bool) {
	session, ok := requireSession(writer, request, dependencies)
	if !ok {
		return identity.Session{}, false
	}
	if session.User.SystemRole != identity.SystemRoleAdmin {
		writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
		return identity.Session{}, false
	}
	return session, true
}
