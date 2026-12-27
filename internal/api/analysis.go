package api

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/analysis"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func registerAnalysisRoutes(mux *http.ServeMux, dependencies Dependencies) {
	slots := make(chan struct{}, 8)
	mux.HandleFunc("POST /api/v1/analysis/{operation}", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writer.Header().Set("Retry-After", "1")
			writeAnalysisError(writer, request, dependencies, "", analysis.ErrLimit)
			return
		}
		values := request.Header.Values("Authorization")
		if len(values) != 1 {
			writeError(writer, request, http.StatusUnauthorized, "analysis_authentication_required", "analysis authentication is required")
			return
		}
		scheme, token, found := strings.Cut(values[0], " ")
		actor, err := analysis.ActorForToken(token)
		if !found || !strings.EqualFold(scheme, "Bearer") || err != nil {
			writeError(writer, request, http.StatusUnauthorized, "analysis_authentication_required", "analysis authentication is required")
			return
		}
		if dependencies.Analysis == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "analysis_unavailable", "analysis is unavailable")
			return
		}
		raw, ok := readAnalysisBody(writer, request)
		if !ok {
			return
		}
		operation := request.PathValue("operation")
		result, err := invokeAnalysis(request.Context(), dependencies.Analysis, actor, operation, raw)
		if err != nil {
			writeAnalysisError(writer, request, dependencies, operation, err)
			return
		}
		if operation == "input" {
			image, valid := result.(analysis.Image)
			if !valid || len(image.Data) == 0 || int64(len(image.Data)) > analysis.MaxInputBytes {
				writeAnalysisError(writer, request, dependencies, operation, analysis.ErrInputNotReady)
				return
			}
			writer.Header().Set("Content-Type", "image/jpeg")
			writer.Header().Set("Content-Length", strconv.Itoa(len(image.Data)))
			writer.Header().Set("X-Carlina-Input-SHA256", image.SHA256)
			writer.Header().Set("X-Carlina-Input-Width", strconv.Itoa(image.Width))
			writer.Header().Set("X-Carlina-Input-Height", strconv.Itoa(image.Height))
			writer.Header().Set("X-Carlina-Item-ID", image.ItemID)
			_, _ = writer.Write(image.Data)
			return
		}
		writeJSON(writer, http.StatusOK, result)
	})
	mux.HandleFunc("GET /api/v1/gallery/assets/{assetID}/analysis-review", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		if dependencies.Analysis == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "analysis_unavailable", "analysis is unavailable")
			return
		}
		query := request.URL.Query()
		if len(query) != 1 || len(query["revision_id"]) != 1 {
			writeAnalysisError(writer, request, dependencies, "review", analysis.ErrInvalidInput)
			return
		}
		target := analysis.ReviewTarget{AssetID: request.PathValue("assetID"), RevisionID: query.Get("revision_id")}
		if !analysis.ValidUUID(target.AssetID) || !analysis.ValidUUID(target.RevisionID) {
			writeAnalysisError(writer, request, dependencies, "review", analysis.ErrInvalidInput)
			return
		}
		review, err := dependencies.Analysis.ReadReview(request.Context(), analysisHumanActor(session, request), target)
		if err != nil {
			writeAnalysisError(writer, request, dependencies, "review", err)
			return
		}
		writeJSON(writer, http.StatusOK, review)
	})
	mux.HandleFunc("PUT /api/v1/gallery/assets/{assetID}/analysis-review", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		if dependencies.Analysis == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "analysis_unavailable", "analysis is unavailable")
			return
		}
		raw, ok := readAnalysisBody(writer, request)
		if !ok {
			return
		}
		var input analysis.ReviewInput
		if analysis.DecodeStrict(raw, &input) != nil || (input.AssetID != "" && input.AssetID != request.PathValue("assetID")) {
			writeAnalysisError(writer, request, dependencies, "review", analysis.ErrInvalidInput)
			return
		}
		input.AssetID = request.PathValue("assetID")
		review, err := dependencies.Analysis.WriteReview(request.Context(), analysisHumanActor(session, request), input)
		if err != nil {
			writeAnalysisError(writer, request, dependencies, "review", err)
			return
		}
		writeJSON(writer, http.StatusOK, review)
	})
}

func analysisHumanActor(session identity.Session, request *http.Request) analysis.HumanActor {
	return analysis.HumanActor{UserID: session.User.ID, SessionID: session.ID, CSRFHash: session.CSRFHash, RequestID: requestID(request)}
}

func readAnalysisBody(writer http.ResponseWriter, request *http.Request) ([]byte, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "analysis_json_required", "an application/json body is required")
		return nil, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, analysis.MaxRequestBytes)
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		var maximum *http.MaxBytesError
		if errors.As(err, &maximum) {
			writeError(writer, request, http.StatusRequestEntityTooLarge, "analysis_body_too_large", "the analysis body exceeds its limit")
		} else {
			writeError(writer, request, http.StatusBadRequest, "analysis_invalid_body", "the analysis body is invalid")
		}
		return nil, false
	}
	if trimmed := strings.TrimSpace(string(raw)); len(trimmed) == 0 || trimmed[0] != '{' {
		writeError(writer, request, http.StatusBadRequest, "analysis_invalid_body", "the analysis body must be a JSON object")
		return nil, false
	}
	return raw, true
}

func decodeAnalysisCall[Input, Output any](ctx context.Context, actor analysis.Actor, raw []byte, call func(context.Context, analysis.Actor, Input) (Output, error)) (any, error) {
	var input Input
	if analysis.DecodeStrict(raw, &input) != nil {
		return nil, analysis.ErrInvalidInput
	}
	return call(ctx, actor, input)
}

func invokeAnalysis(ctx context.Context, service analysis.Service, actor analysis.Actor, operation string, raw []byte) (any, error) {
	switch operation {
	case "context":
		var input struct{}
		if analysis.DecodeStrict(raw, &input) != nil {
			return nil, analysis.ErrInvalidInput
		}
		return service.Context(ctx, actor)
	case "assets":
		return decodeAnalysisCall(ctx, actor, raw, service.ListAssets)
	case "create_run":
		return decodeAnalysisCall(ctx, actor, raw, service.CreateRun)
	case "get_run":
		return decodeAnalysisCall(ctx, actor, raw, func(ctx context.Context, a analysis.Actor, in analysis.RunCommand) (analysis.Run, error) {
			return service.GetRun(ctx, a, in.RunID)
		})
	case "manifest":
		return decodeAnalysisCall(ctx, actor, raw, func(ctx context.Context, a analysis.Actor, in analysis.RunCommand) (analysis.Manifest, error) {
			return service.GetManifest(ctx, a, in.RunID)
		})
	case "claim":
		return decodeAnalysisCall(ctx, actor, raw, service.Claim)
	case "renew":
		return decodeAnalysisCall(ctx, actor, raw, service.Renew)
	case "release":
		return decodeAnalysisCall(ctx, actor, raw, service.Release)
	case "input":
		return decodeAnalysisCall(ctx, actor, raw, service.Input)
	case "submit":
		return decodeAnalysisCall(ctx, actor, raw, service.Submit)
	case "results":
		return decodeAnalysisCall(ctx, actor, raw, service.Results)
	case "search":
		return decodeAnalysisCall(ctx, actor, raw, service.Search)
	case "cancel":
		return decodeAnalysisCall(ctx, actor, raw, service.Cancel)
	default:
		return nil, analysis.ErrNotFound
	}
}

func writeAnalysisError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	status, code, message := http.StatusInternalServerError, "analysis_failed", "the analysis operation could not be completed"
	switch {
	case errors.Is(err, analysis.ErrAccessDenied):
		status, code, message = http.StatusForbidden, "analysis_access_denied", "analysis access is not permitted"
	case errors.Is(err, analysis.ErrNotFound):
		status, code, message = http.StatusNotFound, "analysis_not_found", "the analysis target was not found"
	case errors.Is(err, analysis.ErrInvalidInput):
		status, code, message = http.StatusBadRequest, "analysis_invalid_input", "the analysis input is invalid"
	case errors.Is(err, analysis.ErrConflict):
		status, code, message = http.StatusConflict, "analysis_conflict", "analysis state or replay does not match"
	case errors.Is(err, analysis.ErrLeaseLost):
		status, code, message = http.StatusConflict, "analysis_claim_expired", "the analysis claim is no longer valid"
	case errors.Is(err, analysis.ErrInputNotReady):
		status, code, message = http.StatusConflict, "analysis_input_not_ready", "the picture of this photo is being made again; release the claim and claim the photo later"
	case errors.Is(err, analysis.ErrLimit):
		status, code, message = http.StatusTooManyRequests, "analysis_limit", "the analysis limit was reached"
		writer.Header().Set("Retry-After", "1")
	default:
		// Error values can include database details or private content. Log only
		// the structural request identifier and a closed operation name.
		if dependencies.Logger != nil {
			dependencies.Logger.Error("analysis operation failed", "request_id", requestID(request), "operation", operation)
		}
	}
	writeError(writer, request, status, code, message)
}
