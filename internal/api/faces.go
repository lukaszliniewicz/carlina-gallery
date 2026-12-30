package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/faces"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// FaceSettings is what an administrator can see and change about faces.
type FaceSettings interface {
	Enabled(context.Context) (bool, error)
	Status(context.Context) (faces.Status, error)
	Model(context.Context) (faces.Model, error)
	Chosen(context.Context) (faces.Chosen, error)
	// Unsearched is for everybody, about the photos that they see.
	Unsearched(ctx context.Context, userID string) (photos int, err error)
	Choose(context.Context, settings.Actor, faces.Choice) error
	RetryFailed(context.Context, settings.Actor) error
	DeleteAll(context.Context, settings.Actor) error
	TopUp(context.Context) (complete bool, err error)
	// Lost is about a cut-out whose file is gone.
	Lost(ctx context.Context, faceID string) error
}

// registerFaceRoutes has the settings only. Every address answers with the state
// afterwards.
func registerFaceRoutes(mux *routes, dependencies Dependencies) {
	const path = "/api/v1/admin/settings/faces"
	answer := func(writer http.ResponseWriter, request *http.Request, err error) {
		var state struct {
			faces.Status
			Model faces.Model `json:"model"`
		}
		if err == nil {
			state.Status, err = dependencies.FaceSettings.Status(request.Context())
		}
		if err == nil {
			state.Model, err = dependencies.FaceSettings.Model(request.Context())
		}
		switch {
		case errors.Is(err, settings.ErrForbidden):
			writeError(writer, request, http.StatusForbidden, "administrator_required", "administrator access is required")
		case err != nil:
			dependencies.Logger.Error("face settings", "request_id", requestID(request), "error", err)
			writeError(writer, request, http.StatusServiceUnavailable, "faces_unavailable", "the settings for faces are unavailable")
		default:
			writeJSON(writer, http.StatusOK, state)
		}
	}
	// change also gives the queue its first photos, which would otherwise wait for the
	// next look at the library.
	change := func(writer http.ResponseWriter, request *http.Request, err error) {
		if err == nil {
			_, err = dependencies.FaceSettings.TopUp(request.Context())
		}
		answer(writer, request, err)
	}

	mux.HandleFunc("GET "+path, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if _, ok := requireAdministrator(writer, request, dependencies); ok {
			answer(writer, request, nil)
		}
	})
	mux.HandleFunc("PUT "+path, func(writer http.ResponseWriter, request *http.Request) {
		actor, ok := settingsAdministrator(writer, request, dependencies)
		if !ok {
			return
		}
		var wanted struct {
			Enabled *bool   `json:"enabled"`
			Model   *string `json:"model"`
			// TermsAccepted has to come with buffalo_l, whose makers do not allow every use.
			TermsAccepted bool `json:"terms_accepted"`
		}
		if !decodeIdentityJSON(writer, request, &wanted) {
			return
		}
		switch {
		case wanted.Enabled == nil && wanted.Model == nil, wanted.Model != nil && *wanted.Model != faces.SFace && *wanted.Model != faces.BuffaloL:
			writeError(writer, request, http.StatusBadRequest, "invalid_face_settings", "enabled must be true or false, or model sface or buffalo_l")
		case wanted.Model != nil && *wanted.Model == faces.BuffaloL && !wanted.TermsAccepted:
			writeError(writer, request, http.StatusBadRequest, "terms_not_accepted", "the terms of this model have to be accepted")
		default:
			change(writer, request, dependencies.FaceSettings.Choose(request.Context(), actor, faces.Choice{Enabled: wanted.Enabled, Model: wanted.Model}))
		}
	})
	mux.HandleFunc("POST "+path+"/retry", func(writer http.ResponseWriter, request *http.Request) {
		if actor, ok := settingsAdministrator(writer, request, dependencies); ok {
			change(writer, request, dependencies.FaceSettings.RetryFailed(request.Context(), actor))
		}
	})
	mux.HandleFunc("DELETE "+path, func(writer http.ResponseWriter, request *http.Request) {
		if actor, ok := settingsAdministrator(writer, request, dependencies); ok {
			answer(writer, request, dependencies.FaceSettings.DeleteAll(request.Context(), actor))
		}
	})
}
