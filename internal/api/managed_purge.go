package api

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/managedpurge"
)

const maximumManagedPurgeCommandBodyBytes = 2048

// registerManagedPurgeRoutes is the deliberately narrow browser adapter for
// irreversible managed-original deletion. Confirmation and execution remain
// separate service operations; this layer never sees a worker plan or store
// witness.
func registerManagedPurgeRoutes(mux *http.ServeMux, dependencies Dependencies) {
	confirmationPath := "/api/v1/gallery/assets/{assetID}/managed-purge/confirmations"
	mux.HandleFunc("POST "+confirmationPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeManagedPurgeInputError(writer, request)
			return
		}
		if dependencies.ManagedPurge == nil {
			writeManagedPurgeUnavailable(writer, request)
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		assetID := request.PathValue("assetID")
		if !validManagedPurgePathID(assetID) {
			writeManagedPurgeNotFound(writer, request)
			return
		}
		input, ok := decodeManagedPurgeConfirmationInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = assetID
		confirmation, err := dependencies.ManagedPurge.CreateConfirmation(request.Context(), managedPurgeActor(session, request), input)
		if err != nil {
			writeManagedPurgeServiceError(writer, request, dependencies, "create managed purge confirmation", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectManagedPurgeConfirmation(confirmation))
	})

	commandPath := "/api/v1/gallery/assets/{assetID}/managed-purge/commands"
	mux.HandleFunc("POST "+commandPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
			writeManagedPurgeInputError(writer, request)
			return
		}
		if dependencies.ManagedPurge == nil {
			writeManagedPurgeUnavailable(writer, request)
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
			return
		}
		assetID := request.PathValue("assetID")
		if !validManagedPurgePathID(assetID) {
			writeManagedPurgeNotFound(writer, request)
			return
		}
		idempotencyKey, ok := oneManagedPurgeIdempotencyKey(request)
		if !ok {
			writeManagedPurgeInputError(writer, request)
			return
		}
		input, ok := decodeManagedPurgeCommandInput(writer, request)
		if !ok {
			return
		}
		input.AssetID = assetID
		input.IdempotencyKey = idempotencyKey
		status, err := dependencies.ManagedPurge.Apply(request.Context(), managedPurgeActor(session, request), input)
		if err != nil {
			writeManagedPurgeServiceError(writer, request, dependencies, "apply managed purge", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectManagedPurgeStatus(status))
	})

	statusPath := "/api/v1/gallery/assets/{assetID}/managed-purge"
	mux.HandleFunc("GET "+statusPath, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if !preferenceBodylessRequest(request) {
			writeManagedPurgeInputError(writer, request)
			return
		}
		if dependencies.ManagedPurge == nil {
			writeManagedPurgeUnavailable(writer, request)
			return
		}
		session, ok := requireSession(writer, request, dependencies)
		if !ok {
			return
		}
		assetID := request.PathValue("assetID")
		if !validManagedPurgePathID(assetID) {
			writeManagedPurgeNotFound(writer, request)
			return
		}
		status, err := dependencies.ManagedPurge.Status(request.Context(), managedPurgeActor(session, request), assetID)
		if err != nil {
			writeManagedPurgeServiceError(writer, request, dependencies, "read managed purge status", err)
			return
		}
		writeJSON(writer, http.StatusOK, projectManagedPurgeStatus(status))
	})
}

type managedPurgeConfirmationBrowserResponse struct {
	Token     string    `json:"confirmation_token"`
	ExpiresAt time.Time `json:"expires_at"`
}

// managedPurgeStatusBrowserResponse contains only the public status contract.
// The core status deliberately excludes plan, store, source and worker data.
type managedPurgeStatusBrowserResponse struct {
	AssetID             string                   `json:"asset_id"`
	CurrentRevisionID   string                   `json:"current_revision_id"`
	LibraryID           string                   `json:"library_id"`
	LifecycleGeneration int64                    `json:"lifecycle_generation"`
	State               managedpurge.State       `json:"state"`
	FailureCode         managedpurge.FailureCode `json:"failure_code,omitempty"`
	Replayed            bool                     `json:"replayed,omitempty"`
}

func projectManagedPurgeConfirmation(confirmation managedpurge.Confirmation) managedPurgeConfirmationBrowserResponse {
	return managedPurgeConfirmationBrowserResponse{Token: confirmation.Token, ExpiresAt: confirmation.ExpiresAt}
}

func projectManagedPurgeStatus(status managedpurge.Status) managedPurgeStatusBrowserResponse {
	return managedPurgeStatusBrowserResponse{
		AssetID: status.AssetID, CurrentRevisionID: status.CurrentRevisionID, LibraryID: status.LibraryID,
		LifecycleGeneration: status.LifecycleGeneration, State: managedPurgeState(status.State), FailureCode: managedPurgeFailureCode(status.FailureCode),
		Replayed: status.Replayed,
	}
}

func managedPurgeState(state managedpurge.State) managedpurge.State {
	switch state {
	case managedpurge.StatePending, managedpurge.StateCompleted, managedpurge.StateReconcileRequired, managedpurge.StateRolledBack:
		return state
	default:
		return ""
	}
}

func managedPurgeFailureCode(code managedpurge.FailureCode) managedpurge.FailureCode {
	switch code {
	case managedpurge.FailureNone, managedpurge.FailureAuthorityLost, managedpurge.FailurePlanBlocked, managedpurge.FailureStoreAmbiguous, managedpurge.FailureStoreUnavailable:
		return code
	case managedpurge.FailureLeaseRecovered:
		return code
	default:
		return ""
	}
}

func managedPurgeActor(session identity.Session, request *http.Request) managedpurge.Actor {
	return managedpurge.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID),
		CSRFHash: strings.ToLower(session.CSRFHash), RequestID: requestID(request),
	}
}

func validManagedPurgePathID(value string) bool {
	return value == strings.ToLower(value) && galleryUUIDPattern.MatchString(value)
}

func oneManagedPurgeIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value != "" && len(value) <= 512 && !strings.ContainsAny(value, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f")
}

func decodeManagedPurgeConfirmationInput(writer http.ResponseWriter, request *http.Request) (managedpurge.ConfirmationInput, bool) {
	document, ok := readManagedPurgeJSONBody(writer, request)
	if !ok {
		return managedpurge.ConfirmationInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 4 {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.ConfirmationInput{}, false
	}
	for name := range fields {
		switch name {
		case "expected_revision_id", "expected_lifecycle_generation", "expected_policy_generation", "expected_hold_generation":
		default:
			writeManagedPurgeInputError(writer, request)
			return managedpurge.ConfirmationInput{}, false
		}
	}
	revisionID, ok := decodeLowerGalleryUUID(fields["expected_revision_id"])
	if !ok {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.ConfirmationInput{}, false
	}
	lifecycleGeneration, ok := decodeExactInt64(fields["expected_lifecycle_generation"])
	if !ok || lifecycleGeneration < 0 {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.ConfirmationInput{}, false
	}
	policyGeneration, ok := decodeExactInt64(fields["expected_policy_generation"])
	if !ok || policyGeneration < 0 {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.ConfirmationInput{}, false
	}
	holdGeneration, ok := decodeExactInt64(fields["expected_hold_generation"])
	if !ok || holdGeneration < 0 {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.ConfirmationInput{}, false
	}
	return managedpurge.ConfirmationInput{
		ExpectedRevisionID: revisionID, ExpectedLifecycleGeneration: lifecycleGeneration,
		ExpectedPolicyGeneration: policyGeneration, ExpectedHoldGeneration: holdGeneration,
	}, true
}

func decodeManagedPurgeCommandInput(writer http.ResponseWriter, request *http.Request) (managedpurge.CommandInput, bool) {
	document, ok := readManagedPurgeJSONBody(writer, request)
	if !ok {
		return managedpurge.CommandInput{}, false
	}
	fields, ok := decodeExactJSONObject(document)
	if !ok || len(fields) != 2 {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.CommandInput{}, false
	}
	for name := range fields {
		if name != "confirmation_token" && name != "acknowledgement" {
			writeManagedPurgeInputError(writer, request)
			return managedpurge.CommandInput{}, false
		}
	}
	token, ok := decodeExactJSONString(fields["confirmation_token"])
	if !ok || !validManagedPurgeToken(token) {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.CommandInput{}, false
	}
	acknowledgement, ok := decodeExactJSONString(fields["acknowledgement"])
	if !ok || acknowledgement != "PURGE" {
		writeManagedPurgeInputError(writer, request)
		return managedpurge.CommandInput{}, false
	}
	return managedpurge.CommandInput{ConfirmationToken: token, Acknowledgement: acknowledgement}, true
}

func validManagedPurgeToken(token string) bool {
	return token != "" && len(token) <= 4096 && !strings.ContainsAny(token, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x7f") && strings.TrimSpace(token) != ""
}

func readManagedPurgeJSONBody(writer http.ResponseWriter, request *http.Request) ([]byte, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return nil, false
	}
	if request.ContentLength > maximumManagedPurgeCommandBodyBytes {
		writeManagedPurgeBodyTooLarge(writer, request)
		return nil, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumManagedPurgeCommandBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		var maximumBytesError *http.MaxBytesError
		if errors.As(err, &maximumBytesError) {
			writeManagedPurgeBodyTooLarge(writer, request)
		} else {
			writeManagedPurgeInputError(writer, request)
		}
		return nil, false
	}
	return document, true
}

func writeManagedPurgeInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_managed_purge_input", "the managed purge request is invalid")
}

func writeManagedPurgeBodyTooLarge(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
}

func writeManagedPurgeNotFound(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusNotFound, "managed_purge_not_found", "the managed purge target was not found")
}

func writeManagedPurgeUnavailable(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusServiceUnavailable, "managed_purge_unavailable", "managed purge is not configured")
}

func writeManagedPurgeServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, managedpurge.ErrNotFound):
		writeManagedPurgeNotFound(writer, request)
	case errors.Is(err, managedpurge.ErrAccessDenied):
		writeError(writer, request, http.StatusForbidden, "managed_purge_forbidden", "the managed purge operation is not permitted")
	case errors.Is(err, managedpurge.ErrInvalidInput):
		writeManagedPurgeInputError(writer, request)
	case errors.Is(err, managedpurge.ErrConfirmation), errors.Is(err, managedpurge.ErrNotEligible),
		errors.Is(err, managedpurge.ErrStale), errors.Is(err, managedpurge.ErrReplayConflict):
		writeError(writer, request, http.StatusConflict, "managed_purge_conflict", "the managed purge confirmation or target is no longer current")
	case errors.Is(err, managedpurge.ErrUnavailable):
		writeManagedPurgeUnavailable(writer, request)
	default:
		if dependencies.Logger != nil {
			dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		}
		writeError(writer, request, http.StatusInternalServerError, "managed_purge_failed", "the managed purge operation could not be completed")
	}
}
