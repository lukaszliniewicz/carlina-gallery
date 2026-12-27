package api

import (
	"context"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

type sourceProcessingSelectionService interface {
	GetProcessingSelection(context.Context, identity.Session, string, source.ProcessingPurpose) (source.ProcessingSelectionState, error)
	CreateProcessingSelectionPolicy(context.Context, identity.Session, string, source.ProcessingPurpose, source.CreateSelectionPolicyInput, string) (source.CreateSelectionPolicyResult, error)
	PreviewProcessingSelection(context.Context, identity.Session, string, source.ProcessingPurpose, source.PreviewSelectionInput) (source.ProcessingSelectionPreview, error)
	ActivateProcessingSelection(context.Context, identity.Session, string, source.ProcessingPurpose, source.ActivateProcessingSelectionInput, string) (source.ProcessingSelectionActivationResult, error)
}

// registerSourceProcessingSelectionRoutes uses a narrow optional interface so
// unrelated source-service adapters do not acquire processing mutation methods.
func registerSourceProcessingSelectionRoutes(mux *http.ServeMux, dependencies Dependencies) {
	register := func(pattern string, mutate bool, handler func(http.ResponseWriter, *http.Request, sourceProcessingSelectionService, identity.Session, source.ProcessingPurpose)) {
		mux.HandleFunc(pattern, func(writer http.ResponseWriter, request *http.Request) {
			noStore(writer)
			if !requireSourceService(writer, request, dependencies) {
				return
			}
			service, ok := dependencies.Sources.(sourceProcessingSelectionService)
			if !ok {
				writeError(writer, request, http.StatusServiceUnavailable, "source_management_unavailable", "source management is unavailable")
				return
			}
			session, ok := requireSession(writer, request, dependencies)
			if !ok || (mutate && !requireUnsafeAuthorization(writer, request, dependencies, session)) {
				return
			}
			purpose := source.ProcessingPurpose(request.PathValue("purpose"))
			if !source.ValidProcessingPurpose(string(purpose)) {
				writeSourceError(writer, request, dependencies, "validate processing purpose", source.ErrInvalidInput)
				return
			}
			handler(writer, request, service, session, purpose)
		})
	}
	const base = "/api/v1/sources/{sourceID}/processing/{purpose}/selection"
	register("GET "+base, false, func(writer http.ResponseWriter, request *http.Request, service sourceProcessingSelectionService, session identity.Session, purpose source.ProcessingPurpose) {
		state, err := service.GetProcessingSelection(request.Context(), session, request.PathValue("sourceID"), purpose)
		if err != nil {
			writeSourceError(writer, request, dependencies, "get processing selection", err)
			return
		}
		writeJSON(writer, http.StatusOK, state)
	})
	register("POST "+base, true, func(writer http.ResponseWriter, request *http.Request, service sourceProcessingSelectionService, session identity.Session, purpose source.ProcessingPurpose) {
		var body source.CreateSelectionPolicyInput
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumSourceSelectionBodyBytes) {
			return
		}
		result, err := service.CreateProcessingSelectionPolicy(request.Context(), session, request.PathValue("sourceID"), purpose, body, requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "create processing policy", err)
			return
		}
		status := http.StatusOK
		if result.Created {
			status = http.StatusCreated
		}
		writeJSON(writer, status, result)
	})
	register("POST "+base+"/preview", true, func(writer http.ResponseWriter, request *http.Request, service sourceProcessingSelectionService, session identity.Session, purpose source.ProcessingPurpose) {
		var body source.PreviewSelectionInput
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumSourceSelectionBodyBytes) {
			return
		}
		result, err := service.PreviewProcessingSelection(request.Context(), session, request.PathValue("sourceID"), purpose, body)
		if err != nil {
			writeSourceError(writer, request, dependencies, "preview processing selection", err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})
	register("POST "+base+"/activate", true, func(writer http.ResponseWriter, request *http.Request, service sourceProcessingSelectionService, session identity.Session, purpose source.ProcessingPurpose) {
		var body struct {
			PolicyID           string `json:"policy_id,omitempty"`
			FollowGeneral      bool   `json:"follow_general,omitempty"`
			ExpectedGeneration *int64 `json:"expected_generation"`
		}
		if !decodeIdentityJSONWithLimit(writer, request, &body, maximumSourceSelectionBodyBytes) {
			return
		}
		if body.ExpectedGeneration == nil {
			writeSourceError(writer, request, dependencies, "validate processing generation", source.ErrInvalidInput)
			return
		}
		input := source.ActivateProcessingSelectionInput{PolicyID: body.PolicyID, FollowGeneral: body.FollowGeneral, ExpectedGeneration: *body.ExpectedGeneration}
		result, err := service.ActivateProcessingSelection(request.Context(), session, request.PathValue("sourceID"), purpose, input, requestID(request))
		if err != nil {
			writeSourceError(writer, request, dependencies, "activate processing selection", err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})
}

var _ sourceProcessingSelectionService = (*source.Coordinator)(nil)
