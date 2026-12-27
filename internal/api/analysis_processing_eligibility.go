package api

import (
	"context"
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
)

type directProcessingEligibilityService interface {
	EligibleAssets(context.Context, analysis.HumanActor, analysis.ProcessingEligibilityInput) (analysis.ProcessingEligibility, error)
}

func registerAnalysisProcessingEligibilityRoute(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/analysis/eligible-assets", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		actor, ok := directAnalysisSession(writer, request, dependencies, true)
		if !ok {
			return
		}
		service, ok := dependencies.DirectAnalysis.(directProcessingEligibilityService)
		if !ok {
			writeError(writer, request, http.StatusServiceUnavailable, "analysis_unavailable", "visual analysis is unavailable")
			return
		}
		var body struct {
			AssetIDs         []string `json:"asset_ids"`
			SourceBindingIDs []string `json:"source_binding_ids"`
			AllowManaged     bool     `json:"allow_managed"`
		}
		if !decodeIdentityJSONWithLimit(writer, request, &body, 16<<10) {
			return
		}
		result, err := service.EligibleAssets(request.Context(), actor, analysis.ProcessingEligibilityInput{
			LibraryID: request.PathValue("libraryID"), AssetIDs: body.AssetIDs,
			SourceBindingIDs: body.SourceBindingIDs, AllowManaged: body.AllowManaged,
		})
		if err != nil {
			writeAnalysisError(writer, request, dependencies, "processing_eligibility", err)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})
}
