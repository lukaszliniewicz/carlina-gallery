package api

import (
	"context"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func registerProgramRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/account/programs", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		programs, err := dependencies.Identity.Programs(request.Context(), session)
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "list programs", err)
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{"programs": programs})
	})
	mux.HandleFunc("POST /api/v1/account/programs", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		var body struct {
			Name   string           `json:"name"`
			Scopes []identity.Scope `json:"scopes"`
			Days   int              `json:"days"`
		}
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) || !decodeIdentityJSON(writer, request, &body) {
			return
		}
		program, key, err := dependencies.Identity.ConnectProgram(request.Context(), session, body.Name, body.Scopes, body.Days, requestID(request))
		if err != nil {
			writeIdentityServiceError(writer, request, dependencies, "connect a program", err)
			return
		}
		writeJSON(writer, http.StatusCreated, struct {
			identity.Program
			Key string `json:"key"`
		}{program, key})
	})
	mux.HandleFunc("DELETE /api/v1/account/programs/{programID}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if err := dependencies.Identity.DisconnectProgram(request.Context(), session, request.PathValue("programID"), requestID(request)); err != nil {
			writeIdentityServiceError(writer, request, dependencies, "disconnect a program", err)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/admin/users/{userID}/programs", changeAccount(dependencies, true, "say who may connect programs",
		func(ctx context.Context, session identity.Session, request *http.Request, body struct {
			Allowed bool `json:"allowed"`
		}) error {
			return dependencies.Identity.AllowPrograms(ctx, session.User.ID, request.PathValue("userID"), body.Allowed, requestID(request))
		}))
}
