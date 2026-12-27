package api

import (
	"context"
	"net/http"
	"strconv"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

type runtimeVertexStageService interface {
	StageBrowserVertex(context.Context, string, string, runtimeconfig.BrowserAddVertexInput, string) (runtimeconfig.BrowserRevision, error)
}

type vertexStageRequest struct {
	ExpectedActivationGeneration int64  `json:"expected_activation_generation"`
	ExpectedBaseRevisionID       string `json:"expected_base_revision_id"`
	Credential                   string `json:"credential"`
}

func (vertexStageRequest) String() string   { return "vertexStageRequest(redacted)" }
func (vertexStageRequest) GoString() string { return "vertexStageRequest(redacted)" }

func registerDirectAnalysisRoutes(mux *http.ServeMux, dependencies Dependencies) {
	mux.HandleFunc("POST /api/v1/admin/settings/runtime/providers/vertex", func(w http.ResponseWriter, r *http.Request) {
		noStore(w)
		session, ok := requireAdministrator(w, r, dependencies)
		if !ok || !requireUnsafeAuthorization(w, r, dependencies, session) {
			return
		}
		service, ok := dependencies.RuntimeSettings.(runtimeVertexStageService)
		if !ok {
			writeRuntimeSettingsUnavailable(w, r)
			return
		}
		var body vertexStageRequest
		if !decodeRuntimeSettingsJSON(w, r, &body) {
			return
		}
		if len(body.Credential) < 2 || len(body.Credential) > maximumRuntimeCredentialBytes {
			writeRuntimeSettingsError(w, r, dependencies, "add Vertex provider", settings.ErrInvalidInput, false)
			return
		}
		credential := []byte(body.Credential)
		body.Credential = ""
		defer clear(credential)
		result, err := service.StageBrowserVertex(r.Context(), session.User.ID, session.ID, runtimeconfig.BrowserAddVertexInput{ExpectedActivationGeneration: body.ExpectedActivationGeneration, ExpectedBaseRevisionID: body.ExpectedBaseRevisionID, Credential: credential}, requestID(r))
		if err != nil {
			writeRuntimeSettingsError(w, r, dependencies, "add Vertex provider", err, false)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/analysis/options", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, false)
		if !ok {
			return
		}
		result, err := dependencies.DirectAnalysis.Options(r.Context(), actor, r.PathValue("libraryID"))
		if err != nil {
			writeAnalysisError(w, r, dependencies, "direct_options", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/analysis/runs", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, false)
		if !ok {
			return
		}
		query := r.URL.Query()
		limit, ok := directLimit(query.Get("limit"))
		if !ok || len(query) > 1 || len(query["limit"]) > 1 || (len(query) == 1 && len(query["limit"]) == 0) {
			writeAnalysisError(w, r, dependencies, "direct_list", analysis.ErrInvalidInput)
			return
		}
		result, err := dependencies.DirectAnalysis.List(r.Context(), actor, analysis.DirectListInput{LibraryID: r.PathValue("libraryID"), Limit: limit})
		if err != nil {
			writeAnalysisError(w, r, dependencies, "direct_list", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/analysis/runs", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, true)
		if !ok {
			return
		}
		raw, ok := readAnalysisBody(w, r)
		if !ok {
			return
		}
		var input analysis.DirectRunInput
		if analysis.DecodeStrict(raw, &input) != nil || (input.LibraryID != "" && input.LibraryID != r.PathValue("libraryID")) {
			writeAnalysisError(w, r, dependencies, "direct_create", analysis.ErrInvalidInput)
			return
		}
		input.LibraryID = r.PathValue("libraryID")
		result, err := dependencies.DirectAnalysis.Create(r.Context(), actor, input)
		if err != nil {
			writeAnalysisError(w, r, dependencies, "direct_create", err)
			return
		}
		writeJSON(w, http.StatusAccepted, result)
	})
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, false)
		if !ok {
			return
		}
		result, ok := directAnalysisTarget(w, r, dependencies, actor)
		if !ok {
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("POST /api/v1/libraries/{libraryID}/analysis/runs/{runID}/cancel", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, true)
		if !ok {
			return
		}
		if !decodeOptionalEmptyRuntimeSettingsJSON(w, r) {
			return
		}
		if _, ok := directAnalysisTarget(w, r, dependencies, actor); !ok {
			return
		}
		result, err := dependencies.DirectAnalysis.Cancel(r.Context(), actor, analysis.RunCommand{RunID: r.PathValue("runID")})
		if err != nil {
			writeAnalysisError(w, r, dependencies, "direct_cancel", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}/manifest", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, false)
		if !ok {
			return
		}
		if _, ok := directAnalysisTarget(w, r, dependencies, actor); !ok {
			return
		}
		result, err := dependencies.DirectAnalysis.Manifest(r.Context(), actor, r.PathValue("runID"))
		if err != nil {
			writeAnalysisError(w, r, dependencies, "direct_manifest", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}/results", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, false)
		if !ok {
			return
		}
		if _, ok := directAnalysisTarget(w, r, dependencies, actor); !ok {
			return
		}
		query := r.URL.Query()
		limit, ok := directLimit(query.Get("limit"))
		if !ok || len(query) > 2 || len(query["limit"]) > 1 || len(query["cursor"]) > 1 {
			writeAnalysisError(w, r, dependencies, "direct_results", analysis.ErrInvalidInput)
			return
		}
		for key := range query {
			if key != "limit" && key != "cursor" {
				writeAnalysisError(w, r, dependencies, "direct_results", analysis.ErrInvalidInput)
				return
			}
		}
		result, err := dependencies.DirectAnalysis.Results(r.Context(), actor, analysis.ResultsInput{RunID: r.PathValue("runID"), Limit: limit, Cursor: query.Get("cursor")})
		if err != nil {
			writeAnalysisError(w, r, dependencies, "direct_results", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("GET /api/v1/libraries/{libraryID}/analysis/runs/{runID}/search", func(w http.ResponseWriter, r *http.Request) {
		actor, ok := directAnalysisSession(w, r, dependencies, false)
		if !ok {
			return
		}
		if _, ok := directAnalysisTarget(w, r, dependencies, actor); !ok {
			return
		}
		query := r.URL.Query()
		limit, ok := directLimit(query.Get("limit"))
		if !ok || len(query) > 3 || len(query["query"]) != 1 || len(query["limit"]) > 1 || len(query["cursor"]) > 1 {
			writeAnalysisError(w, r, dependencies, "direct_search", analysis.ErrInvalidInput)
			return
		}
		for key := range query {
			if key != "query" && key != "limit" && key != "cursor" {
				writeAnalysisError(w, r, dependencies, "direct_search", analysis.ErrInvalidInput)
				return
			}
		}
		result, err := dependencies.DirectAnalysis.Search(r.Context(), actor, analysis.SearchInput{RunID: r.PathValue("runID"), Query: query.Get("query"), Limit: limit, Cursor: query.Get("cursor")})
		if err != nil {
			writeAnalysisError(w, r, dependencies, "direct_search", err)
			return
		}
		writeJSON(w, http.StatusOK, result)
	})
}

func directLimit(value string) (int, bool) {
	if value == "" {
		return 20, true
	}
	v, err := strconv.Atoi(value)
	return v, err == nil && v >= 1 && v <= 20
}
func directAnalysisSession(w http.ResponseWriter, r *http.Request, d Dependencies, unsafe bool) (analysis.HumanActor, bool) {
	noStore(w)
	session, ok := requireSession(w, r, d)
	if !ok {
		return analysis.HumanActor{}, false
	}
	if unsafe && !requireUnsafeAuthorization(w, r, d, session) {
		return analysis.HumanActor{}, false
	}
	if !analysis.ValidUUID(r.PathValue("libraryID")) {
		writeAnalysisError(w, r, d, "direct_input", analysis.ErrInvalidInput)
		return analysis.HumanActor{}, false
	}
	if d.DirectAnalysis == nil {
		writeError(w, r, http.StatusServiceUnavailable, "analysis_unavailable", "analysis is unavailable")
		return analysis.HumanActor{}, false
	}
	return analysisHumanActor(session, r), true
}
func directAnalysisTarget(w http.ResponseWriter, r *http.Request, d Dependencies, actor analysis.HumanActor) (analysis.DirectRun, bool) {
	if !analysis.ValidUUID(r.PathValue("runID")) {
		writeAnalysisError(w, r, d, "direct_get", analysis.ErrInvalidInput)
		return analysis.DirectRun{}, false
	}
	result, err := d.DirectAnalysis.Get(r.Context(), actor, r.PathValue("runID"))
	if err != nil {
		writeAnalysisError(w, r, d, "direct_get", err)
		return analysis.DirectRun{}, false
	}
	if result.Run.LibraryID != r.PathValue("libraryID") {
		writeAnalysisError(w, r, d, "direct_get", analysis.ErrNotFound)
		return analysis.DirectRun{}, false
	}
	return result, true
}
