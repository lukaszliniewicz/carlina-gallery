package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/retention"
)

const (
	maximumRetentionCommandBodyBytes = 2048
)

// registerRetentionRoutes exposes only the policy and hold projections. It
// intentionally has no purge, delete, scheduler, job, or remote side effect.
func registerRetentionRoutes(mux *http.ServeMux, dependencies Dependencies) {
	policyPath := "/api/v1/libraries/{libraryID}/retention-policy"
	mux.HandleFunc("GET "+policyPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !preferenceBodylessRequest(request) {
			writeRetentionPolicyInputError(writer, request)
			return
		}
		if dependencies.Retention == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "retention_policy_unavailable", "retention policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		libraryID := request.PathValue("libraryID")
		if !validRetentionPathID(libraryID) {
			writeRetentionPolicyNotFound(writer, request)
			return
		}
		policy, err := dependencies.Retention.LibraryPolicy(request.Context(), retentionActor(session, request), libraryID)
		if err != nil {
			writeRetentionPolicyServiceError(writer, request, dependencies, "read retention policy", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectRetentionPolicy(policy))
	})

	mux.HandleFunc("POST "+policyPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeRetentionPolicyInputError(writer, request)
			return
		}
		if dependencies.Retention == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "retention_policy_unavailable", "retention policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneRetentionIdempotencyKey(request)
		if !ok {
			writeRetentionPolicyInputError(writer, request)
			return
		}
		input, ok := decodeRetentionPolicyInput(writer, request)
		if !ok {
			return
		}
		input.LibraryID = request.PathValue("libraryID")
		input.IdempotencyKey = idempotencyKey
		if !validRetentionPathID(input.LibraryID) {
			writeRetentionPolicyInputError(writer, request)
			return
		}
		policy, err := dependencies.Retention.SetLibraryPolicy(request.Context(), retentionActor(session, request), input)
		if err != nil {
			writeRetentionPolicyServiceError(writer, request, dependencies, "set retention policy", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectRetentionPolicy(policy))
	})

	holdPath := "/api/v1/gallery/assets/{assetID}/retention-hold"
	mux.HandleFunc("GET "+holdPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !preferenceBodylessRequest(request) {
			writeRetentionHoldInputError(writer, request)
			return
		}
		if dependencies.Retention == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "retention_policy_unavailable", "retention policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		assetID := request.PathValue("assetID")
		if !validRetentionPathID(assetID) {
			writeRetentionHoldNotFound(writer, request)
			return
		}
		status, err := dependencies.Retention.HoldStatus(request.Context(), retentionActor(session, request), assetID)
		if err != nil {
			writeRetentionHoldServiceError(writer, request, dependencies, "read retention hold", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectRetentionHold(status))
	})

	mux.HandleFunc("POST "+holdPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeRetentionHoldInputError(writer, request)
			return
		}
		if dependencies.Retention == nil {
			writeError(writer, request, http.StatusServiceUnavailable, "retention_policy_unavailable", "retention policy is not configured")
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		idempotencyKey, ok := oneRetentionIdempotencyKey(request)
		if !ok {
			writeRetentionHoldInputError(writer, request)
			return
		}
		input, ok := decodeRetentionHoldInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = request.PathValue("assetID")
		input.IdempotencyKey = idempotencyKey
		if !validRetentionPathID(input.AssetID) {
			writeRetentionHoldInputError(writer, request)
			return
		}
		status, err := dependencies.Retention.ApplyHold(request.Context(), retentionActor(session, request), input)
		if err != nil {
			writeRetentionHoldServiceError(writer, request, dependencies, "apply retention hold", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectRetentionHold(status))
	})
}

type retentionPolicyBrowserStatus struct {
	Enabled                     bool  `json:"enabled"`
	Generation                  int64 `json:"generation"`
	ManagedEligibilityAfterDays int   `json:"managed_eligibility_after_days"`
}

type retentionHoldBrowserStatus struct {
	RetentionState retention.State `json:"retention_state"`
	Held           bool            `json:"held"`
	Generation     int64           `json:"generation"`
}

func projectRetentionPolicy(policy retention.LibraryPolicy) retentionPolicyBrowserStatus {
	return retentionPolicyBrowserStatus{
		Enabled: policy.EligibilityEnabled, Generation: policy.Generation,
		ManagedEligibilityAfterDays: retention.ManagedEligibilityAfterDays,
	}
}

func projectRetentionHold(status retention.HoldStatus) retentionHoldBrowserStatus {
	return retentionHoldBrowserStatus{RetentionState: status.State, Held: status.Held, Generation: status.Generation}
}

func retentionActor(session identity.Session, request *http.Request) retention.Actor {
	return retention.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func validRetentionPathID(value string) bool {
	return value == strings.ToLower(value) && galleryUUIDPattern.MatchString(value)
}

func oneRetentionIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != "" && len(value) <= 512
}

func decodeRetentionPolicyInput(writer http.ResponseWriter, request *http.Request) (retention.PolicyInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return retention.PolicyInput{}, false
	}
	if request.ContentLength > maximumRetentionCommandBodyBytes {
		writeRetentionBodyTooLarge(writer, request)
		return retention.PolicyInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumRetentionCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		if isRetentionBodyTooLarge(err) {
			writeRetentionBodyTooLarge(writer, request)
			return retention.PolicyInput{}, false
		}
		writeRetentionPolicyInputError(writer, request)
		return retention.PolicyInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 2 {
		writeRetentionPolicyInputError(writer, request)
		return retention.PolicyInput{}, false
	}
	for name := range fields {
		if name != "expected_generation" && name != "enabled" {
			writeRetentionPolicyInputError(writer, request)
			return retention.PolicyInput{}, false
		}
	}
	generation, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || generation < 0 {
		writeRetentionPolicyInputError(writer, request)
		return retention.PolicyInput{}, false
	}
	enabled, ok := decodeExactJSONBool(fields["enabled"])
	if !ok {
		writeRetentionPolicyInputError(writer, request)
		return retention.PolicyInput{}, false
	}
	return retention.PolicyInput{ExpectedGeneration: generation, EligibilityEnabled: enabled}, true
}

func decodeRetentionHoldInput(writer http.ResponseWriter, request *http.Request) (retention.HoldInput, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return retention.HoldInput{}, false
	}
	if request.ContentLength > maximumRetentionCommandBodyBytes {
		writeRetentionBodyTooLarge(writer, request)
		return retention.HoldInput{}, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumRetentionCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		if isRetentionBodyTooLarge(err) {
			writeRetentionBodyTooLarge(writer, request)
			return retention.HoldInput{}, false
		}
		writeRetentionHoldInputError(writer, request)
		return retention.HoldInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) < 3 || len(fields) > 4 {
		writeRetentionHoldInputError(writer, request)
		return retention.HoldInput{}, false
	}
	for name := range fields {
		if name != "expected_revision_id" && name != "expected_generation" && name != "operation" && name != "closed_reason_category" {
			writeRetentionHoldInputError(writer, request)
			return retention.HoldInput{}, false
		}
	}
	expectedRevision, ok := decodeLowerGalleryUUID(fields["expected_revision_id"])
	if !ok {
		writeRetentionHoldInputError(writer, request)
		return retention.HoldInput{}, false
	}
	generation, ok := decodeExactInt64(fields["expected_generation"])
	if !ok || generation < 0 {
		writeRetentionHoldInputError(writer, request)
		return retention.HoldInput{}, false
	}
	operation, ok := decodeExactJSONString(fields["operation"])
	if !ok || (operation != string(retention.ApplyHold) && operation != string(retention.ReleaseHold)) {
		writeRetentionHoldInputError(writer, request)
		return retention.HoldInput{}, false
	}
	input := retention.HoldInput{
		ExpectedRevisionID: expectedRevision, ExpectedGeneration: generation,
		Operation: retention.HoldOperation(operation),
	}
	if input.Operation == retention.ApplyHold {
		if len(fields) != 3 {
			writeRetentionHoldInputError(writer, request)
			return retention.HoldInput{}, false
		}
		return input, true
	}
	if len(fields) != 4 {
		writeRetentionHoldInputError(writer, request)
		return retention.HoldInput{}, false
	}
	reason, ok := decodeExactJSONString(fields["closed_reason_category"])
	if !ok || reason != string(retention.ClosedReasonAdministrative) {
		writeRetentionHoldInputError(writer, request)
		return retention.HoldInput{}, false
	}
	input.ClosedReasonCategory = retention.ClosedReasonCategory(reason)
	return input, true
}

func writeRetentionPolicyInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_retention_policy_input", "the retention policy request is invalid")
}

func writeRetentionBodyTooLarge(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
}

func isRetentionBodyTooLarge(err error) bool {
	var maxBytesError *http.MaxBytesError
	return errors.As(err, &maxBytesError)
}

func writeRetentionHoldInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_retention_hold_input", "the retention hold request is invalid")
}

func writeRetentionPolicyNotFound(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "retention_policy_not_found", "the retention policy was not found")
}

func writeRetentionHoldNotFound(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "retention_hold_not_found", "the retention hold was not found")
}

func writeRetentionPolicyServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, retention.ErrAccessDenied):
		if request.Method == http.MethodPost {
			writeError(writer, request, http.StatusForbidden, "retention_policy_forbidden", "the retention policy operation is not permitted")
		} else {
			writeRetentionPolicyNotFound(writer, request)
		}
	case errors.Is(err, retention.ErrNotFound):
		writeRetentionPolicyNotFound(writer, request)
	case errors.Is(err, retention.ErrInvalidInput):
		writeRetentionPolicyInputError(writer, request)
	case errors.Is(err, retention.ErrGeneration), errors.Is(err, retention.ErrRevision), errors.Is(err, retention.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "retention_policy_conflict", "the retention policy changed; reload its status")
	default:
		writeRetentionInternalError(writer, request, dependencies, operation, "retention_policy_failed", "the retention policy operation could not be completed")
	}
}

func writeRetentionHoldServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, retention.ErrAccessDenied), errors.Is(err, retention.ErrNotFound):
		writeRetentionHoldNotFound(writer, request)
	case errors.Is(err, retention.ErrInvalidInput):
		writeRetentionHoldInputError(writer, request)
	case errors.Is(err, retention.ErrGeneration), errors.Is(err, retention.ErrRevision), errors.Is(err, retention.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "retention_hold_conflict", "the retention hold changed; reload its status")
	default:
		writeRetentionInternalError(writer, request, dependencies, operation, "retention_hold_failed", "the retention hold operation could not be completed")
	}
}

func writeRetentionInternalError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation, code, message string) {
	if dependencies.Logger != nil {
		dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
	}
	writeError(writer, request, http.StatusInternalServerError, code, message)
}
