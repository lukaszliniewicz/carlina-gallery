package api

import (
	"net/http"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
)

func registerGalleryAnalysisRoute(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/analysis", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		session, ok := requireSession(w, r, dependencies)
		if !ok {
			return
		}
		service, ok := dependencies.Analysis.(analysis.GalleryAnalysisReader)
		if !ok {
			writeError(w, r, http.StatusServiceUnavailable, "analysis_unavailable", "analysis is unavailable")
			return
		}
		query := r.URL.Query()
		target := analysis.ReviewTarget{AssetID: r.PathValue("assetID"), RevisionID: query.Get("revision_id")}
		if len(query) != 1 || len(query["revision_id"]) != 1 || !analysis.ValidUUID(target.AssetID) || !analysis.ValidUUID(target.RevisionID) {
			writeAnalysisError(w, r, dependencies, "gallery_analysis", analysis.ErrInvalidInput)
			return
		}
		result, err := service.AssetAnalysis(r.Context(), analysisHumanActor(session, r), target)
		if err != nil {
			writeAnalysisError(w, r, dependencies, "gallery_analysis", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
}
