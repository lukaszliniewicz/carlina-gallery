package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

const maximumNextcloudOriginBodyBytes = 16 << 10

var nextcloudOriginIdempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

type nextcloudOriginAuthorityResponse struct {
	Generation   int64  `json:"generation"`
	GenerationID string `json:"generation_id"`
	Digest       string `json:"digest"`
}

type nextcloudOriginResponse struct {
	OriginRevisionID    string                              `json:"origin_revision_id"`
	CanonicalOrigin     string                              `json:"canonical_origin"`
	NetworkPolicy       string                              `json:"network_policy"`
	LifecycleGeneration int64                               `json:"lifecycle_generation"`
	State               string                              `json:"state"`
	ValidationState     string                              `json:"validation_state"`
	Dependencies        nextcloudOriginDependenciesResponse `json:"dependencies"`
}

type nextcloudOriginDependenciesResponse struct {
	LinkedIdentity        bool `json:"linked_identity"`
	LiveConnector         bool `json:"live_connector"`
	ActiveSource          bool `json:"active_source"`
	ActiveSourceWork      bool `json:"active_source_work"`
	PendingUpload         bool `json:"pending_upload"`
	PendingMutation       bool `json:"pending_mutation"`
	ActiveValidation      bool `json:"active_validation"`
	OpenValidationOutcome bool `json:"open_validation_outcome"`
	PendingCleanup        bool `json:"pending_cleanup"`
	PendingLoginFlow      bool `json:"pending_login_flow"`
	CurrentRuntime        bool `json:"current_runtime"`
	Blocked               bool `json:"blocked"`
}

type nextcloudOriginStatusResponse struct {
	Authority nextcloudOriginAuthorityResponse `json:"authority"`
	Origins   []nextcloudOriginResponse        `json:"origins"`
}

type nextcloudOriginStageRequest struct {
	ExpectedAuthority nextcloudorigin.ExpectedAuthority
	Input             nextcloudorigin.StageInput
}

type nextcloudOriginTransitionRequest struct {
	ExpectedAuthority nextcloudorigin.ExpectedAuthority
	Input             nextcloudorigin.LifecycleInput
}

type nextcloudOriginValidationStartResponse struct {
	AttemptID     string    `json:"attempt_id"`
	State         string    `json:"state"`
	ExpiresAt     time.Time `json:"expires_at"`
	LoginURL      string    `json:"login_url,omitempty"`
	BrowserSecret string    `json:"browser_secret,omitempty"`
}

type nextcloudOriginValidationPollResponse struct {
	State     string `json:"state"`
	Succeeded *bool  `json:"succeeded,omitempty"`
}

func registerNextcloudOriginRoutes(mux *http.ServeMux, dependencies Dependencies) {
	const base = "/api/v1/admin/settings/nextcloud-origins"

	// Register without a method so method rejections retain the endpoint's
	// no-store policy as well.
	mux.HandleFunc(base, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		switch request.Method {
		case http.MethodGet:
			nextcloudOriginStatus(writer, request, dependencies)
		case http.MethodPost:
			nextcloudOriginStage(writer, request, dependencies)
		default:
			writer.Header().Set("Allow", "GET, POST")
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		}
	})

	for action := range map[string]bool{"pause": true, "resume": true, "retire": true} {
		action := action
		mux.HandleFunc(base+"/{originRevisionID}/"+action, func(writer http.ResponseWriter, request *http.Request) {
			noStore(writer)
			if request.Method != http.MethodPost {
				writer.Header().Set("Allow", http.MethodPost)
				writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
				return
			}
			nextcloudOriginTransition(writer, request, dependencies, action)
		})
	}

	mux.HandleFunc(base+"/{originRevisionID}/validation", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		nextcloudOriginValidationStart(writer, request, dependencies)
	})
	mux.HandleFunc(base+"/{originRevisionID}/validation/{attemptID}/poll", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		nextcloudOriginValidationPoll(writer, request, dependencies)
	})
	mux.HandleFunc(base+"/{originRevisionID}/validation/{attemptID}/cancel", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		nextcloudOriginValidationCancel(writer, request, dependencies)
	})
	mux.HandleFunc(base+"/{originRevisionID}/activate", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		nextcloudOriginActivate(writer, request, dependencies)
	})
}

func nextcloudOriginStatus(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if !nextcloudOriginBodylessRequest(request) {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok {
		return
	}
	if dependencies.NextcloudOrigins == nil {
		writeNextcloudOriginUnavailable(writer, request)
		return
	}
	status, err := dependencies.NextcloudOrigins.AdministratorStatus(request.Context(), nextcloudOriginActor(session, requestID(request)))
	if err != nil {
		writeNextcloudOriginServiceError(writer, request, dependencies, "read Nextcloud origin settings", err)
		return
	}
	writeJSON(writer, http.StatusOK, projectNextcloudOriginStatus(status))
}

func nextcloudOriginStage(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.NextcloudOrigins == nil {
		writeNextcloudOriginUnavailable(writer, request)
		return
	}
	idempotencyKey, ok := oneNextcloudOriginIdempotencyKey(request)
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	body, ok := decodeNextcloudOriginStageRequest(writer, request)
	if !ok {
		return
	}
	status, err := dependencies.NextcloudOrigins.Stage(request.Context(), nextcloudOriginActor(session, idempotencyKey), body.ExpectedAuthority, body.Input)
	if err != nil {
		writeNextcloudOriginServiceError(writer, request, dependencies, "stage Nextcloud origin", err)
		return
	}
	writeJSON(writer, http.StatusCreated, projectNextcloudOriginStatus(status))
}

func nextcloudOriginTransition(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, action string) {
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 || !validNextcloudOriginRevisionID(request.PathValue("originRevisionID")) {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.NextcloudOrigins == nil {
		writeNextcloudOriginUnavailable(writer, request)
		return
	}
	idempotencyKey, ok := oneNextcloudOriginIdempotencyKey(request)
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	body, ok := decodeNextcloudOriginTransitionRequest(writer, request, action)
	if !ok {
		return
	}
	body.Input.OriginRevisionID = request.PathValue("originRevisionID")
	actor := nextcloudOriginActor(session, idempotencyKey)
	var status nextcloudorigin.AdministratorStatus
	var err error
	if action == "pause" {
		status, err = dependencies.NextcloudOrigins.Pause(request.Context(), actor, body.ExpectedAuthority, body.Input)
	} else if action == "resume" {
		status, err = dependencies.NextcloudOrigins.Resume(request.Context(), actor, body.ExpectedAuthority, body.Input)
	} else {
		status, err = dependencies.NextcloudOrigins.Retire(request.Context(), actor, body.ExpectedAuthority, body.Input)
	}
	if err != nil {
		writeNextcloudOriginServiceError(writer, request, dependencies, action+" Nextcloud origin", err)
		return
	}
	writeJSON(writer, http.StatusOK, projectNextcloudOriginStatus(status))
}

func nextcloudOriginValidationStart(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 || !validNextcloudOriginRevisionID(request.PathValue("originRevisionID")) {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.NextcloudOriginValidation == nil {
		writeNextcloudOriginUnavailable(writer, request)
		return
	}
	idempotencyKey, ok := oneNextcloudOriginIdempotencyKey(request)
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	expected, ok := decodeNextcloudOriginValidationStartRequest(writer, request)
	if !ok {
		return
	}
	start, err := dependencies.NextcloudOriginValidation.Start(request.Context(), nextcloudOriginActor(session, idempotencyKey), expected, request.PathValue("originRevisionID"))
	if err != nil {
		writeNextcloudOriginValidationError(writer, request, dependencies, "start Nextcloud origin validation", err)
		return
	}
	response := nextcloudOriginValidationStartResponse{AttemptID: start.AttemptID, State: string(start.State), ExpiresAt: start.ExpiresAt}
	status := http.StatusOK
	if start.State == nextcloud.OriginValidationStartIssued && !start.Replayed {
		if start.LoginURL == "" || start.BrowserSecret == "" {
			writeNextcloudOriginValidationError(writer, request, dependencies, "start Nextcloud origin validation", nextcloud.ErrOriginValidationUnavailable)
			return
		}
		response.LoginURL, response.BrowserSecret = start.LoginURL, start.BrowserSecret
		status = http.StatusCreated
	}
	if start.State != nextcloud.OriginValidationStartIssued && start.State != nextcloud.OriginValidationStartInProgress && start.State != nextcloud.OriginValidationStartTerminal {
		writeNextcloudOriginValidationError(writer, request, dependencies, "start Nextcloud origin validation", nextcloud.ErrOriginValidationUnavailable)
		return
	}
	writeJSON(writer, status, response)
}

func nextcloudOriginValidationPoll(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 || !validNextcloudOriginRevisionID(request.PathValue("originRevisionID")) || !validNextcloudOriginRevisionID(request.PathValue("attemptID")) {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.NextcloudOriginValidation == nil {
		writeNextcloudOriginUnavailable(writer, request)
		return
	}
	browserSecret, ok := decodeNextcloudOriginBrowserSecret(writer, request)
	if !ok {
		return
	}
	result, err := dependencies.NextcloudOriginValidation.Poll(request.Context(), nextcloudOriginActor(session, requestID(request)), request.PathValue("originRevisionID"), request.PathValue("attemptID"), browserSecret)
	if err != nil {
		writeNextcloudOriginValidationError(writer, request, dependencies, "poll Nextcloud origin validation", err)
		return
	}
	switch result.State {
	case nextcloud.OriginValidationPollPending:
		writer.Header().Set("Retry-After", "3")
		writeJSON(writer, http.StatusAccepted, nextcloudOriginValidationPollResponse{State: string(result.State)})
	case nextcloud.OriginValidationPollCompleted:
		succeeded := result.Succeeded
		writeJSON(writer, http.StatusOK, nextcloudOriginValidationPollResponse{State: string(result.State), Succeeded: &succeeded})
	case nextcloud.OriginValidationPollCancelled:
		writeJSON(writer, http.StatusOK, nextcloudOriginValidationPollResponse{State: string(result.State)})
	case nextcloud.OriginValidationPollUnavailable:
		writeNextcloudOriginValidationError(writer, request, dependencies, "poll Nextcloud origin validation", nextcloud.ErrOriginValidationUnavailable)
	default:
		writeNextcloudOriginValidationError(writer, request, dependencies, "poll Nextcloud origin validation", nextcloud.ErrOriginValidationUnavailable)
	}
}

func nextcloudOriginValidationCancel(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 || !validNextcloudOriginRevisionID(request.PathValue("originRevisionID")) || !validNextcloudOriginRevisionID(request.PathValue("attemptID")) {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.NextcloudOriginValidation == nil {
		writeNextcloudOriginUnavailable(writer, request)
		return
	}
	browserSecret, ok := decodeNextcloudOriginBrowserSecret(writer, request)
	if !ok {
		return
	}
	if err := dependencies.NextcloudOriginValidation.Cancel(request.Context(), nextcloudOriginActor(session, requestID(request)), request.PathValue("originRevisionID"), request.PathValue("attemptID"), browserSecret); err != nil {
		writeNextcloudOriginValidationError(writer, request, dependencies, "cancel Nextcloud origin validation", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func nextcloudOriginActivate(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 || !validNextcloudOriginRevisionID(request.PathValue("originRevisionID")) {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.NextcloudOriginActivation == nil {
		writeNextcloudOriginUnavailable(writer, request)
		return
	}
	idempotencyKey, ok := oneNextcloudOriginIdempotencyKey(request)
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return
	}
	input, ok := decodeNextcloudOriginActivationRequest(writer, request, request.PathValue("originRevisionID"))
	if !ok {
		return
	}
	status, err := dependencies.NextcloudOriginActivation.Activate(request.Context(), nextcloudOriginActor(session, idempotencyKey), input.ExpectedAuthority, input.Input)
	if err != nil {
		writeNextcloudOriginServiceError(writer, request, dependencies, "activate Nextcloud origin", err)
		return
	}
	writeJSON(writer, http.StatusOK, projectNextcloudOriginStatus(status))
}

func nextcloudOriginActor(session identity.Session, commandRequestID string) nextcloudorigin.Actor {
	return nextcloudorigin.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID), RequestID: commandRequestID,
	}
}

func oneNextcloudOriginIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value == values[0] && nextcloudOriginIdempotencyKeyPattern.MatchString(value)
}

func projectNextcloudOriginStatus(status nextcloudorigin.AdministratorStatus) nextcloudOriginStatusResponse {
	projection := nextcloudOriginStatusResponse{
		Authority: nextcloudOriginAuthorityResponse{
			Generation: status.Authority.Generation, GenerationID: status.Authority.GenerationID, Digest: status.Authority.Digest,
		},
		Origins: make([]nextcloudOriginResponse, 0, len(status.Origins)),
	}
	for _, origin := range status.Origins {
		projection.Origins = append(projection.Origins, nextcloudOriginResponse{
			OriginRevisionID: origin.OriginRevisionID, CanonicalOrigin: origin.CanonicalOrigin,
			NetworkPolicy: string(origin.NetworkPolicy), LifecycleGeneration: origin.LifecycleGeneration,
			State: string(origin.State), ValidationState: string(origin.ValidationState),
			Dependencies: nextcloudOriginDependenciesResponse{
				LinkedIdentity: origin.Dependencies.LinkedIdentity, LiveConnector: origin.Dependencies.LiveConnector,
				ActiveSource: origin.Dependencies.ActiveSource, ActiveSourceWork: origin.Dependencies.ActiveSourceWork,
				PendingUpload: origin.Dependencies.PendingUpload, PendingMutation: origin.Dependencies.PendingMutation,
				ActiveValidation: origin.Dependencies.ActiveValidation, OpenValidationOutcome: origin.Dependencies.OpenValidationOutcome,
				PendingCleanup: origin.Dependencies.PendingCleanup, PendingLoginFlow: origin.Dependencies.PendingLoginFlow,
				CurrentRuntime: origin.Dependencies.CurrentRuntime, Blocked: origin.Dependencies.Blocked(),
			},
		})
	}
	return projection
}

func decodeNextcloudOriginStageRequest(writer http.ResponseWriter, request *http.Request) (nextcloudOriginStageRequest, bool) {
	fields, ok := decodeNextcloudOriginJSONObject(writer, request)
	if !ok || len(fields) != 3 || !hasNextcloudOriginFields(fields, "expected_authority", "canonical_origin", "network_policy") {
		if ok {
			writeNextcloudOriginInputError(writer, request)
		}
		return nextcloudOriginStageRequest{}, false
	}
	expected, ok := decodeNextcloudOriginExpectedAuthority(fields["expected_authority"])
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginStageRequest{}, false
	}
	canonical, ok := decodeExactJSONString(fields["canonical_origin"])
	if !ok || strings.TrimSpace(canonical) == "" {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginStageRequest{}, false
	}
	policy, ok := decodeExactJSONString(fields["network_policy"])
	if !ok || (policy != string(nextcloudorigin.NetworkPublic) && policy != string(nextcloudorigin.NetworkPrivateLAN)) {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginStageRequest{}, false
	}
	return nextcloudOriginStageRequest{ExpectedAuthority: expected, Input: nextcloudorigin.StageInput{
		CanonicalOrigin: canonical, NetworkPolicy: nextcloudorigin.NetworkPolicy(policy),
	}}, true
}

func decodeNextcloudOriginTransitionRequest(writer http.ResponseWriter, request *http.Request, action string) (nextcloudOriginTransitionRequest, bool) {
	fields, ok := decodeNextcloudOriginJSONObject(writer, request)
	if !ok || len(fields) != 3 || !hasNextcloudOriginFields(fields, "expected_authority", "expected_lifecycle_generation", "expected_lifecycle_state") {
		if ok {
			writeNextcloudOriginInputError(writer, request)
		}
		return nextcloudOriginTransitionRequest{}, false
	}
	expected, ok := decodeNextcloudOriginExpectedAuthority(fields["expected_authority"])
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginTransitionRequest{}, false
	}
	generation, ok := decodeExactInt64(fields["expected_lifecycle_generation"])
	state, stateOK := decodeExactJSONString(fields["expected_lifecycle_state"])
	if !ok || generation < 1 || !stateOK || (state != string(nextcloudorigin.LifecycleStaged) && state != string(nextcloudorigin.LifecycleActive) && state != string(nextcloudorigin.LifecyclePaused)) {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginTransitionRequest{}, false
	}
	if action == "pause" && state == string(nextcloudorigin.LifecyclePaused) {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginTransitionRequest{}, false
	}
	if action == "resume" && state != string(nextcloudorigin.LifecyclePaused) {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginTransitionRequest{}, false
	}
	return nextcloudOriginTransitionRequest{ExpectedAuthority: expected, Input: nextcloudorigin.LifecycleInput{
		ExpectedLifecycleGeneration: generation, ExpectedLifecycleState: nextcloudorigin.LifecycleState(state),
	}}, true
}

func decodeNextcloudOriginValidationStartRequest(writer http.ResponseWriter, request *http.Request) (nextcloudorigin.ExpectedAuthority, bool) {
	fields, ok := decodeNextcloudOriginJSONObject(writer, request)
	if !ok || len(fields) != 1 || !hasNextcloudOriginFields(fields, "expected_authority") {
		if ok {
			writeNextcloudOriginInputError(writer, request)
		}
		return nextcloudorigin.ExpectedAuthority{}, false
	}
	expected, ok := decodeNextcloudOriginExpectedAuthority(fields["expected_authority"])
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudorigin.ExpectedAuthority{}, false
	}
	return expected, true
}

func decodeNextcloudOriginBrowserSecret(writer http.ResponseWriter, request *http.Request) (string, bool) {
	fields, ok := decodeNextcloudOriginJSONObject(writer, request)
	if !ok || len(fields) != 1 || !hasNextcloudOriginFields(fields, "browser_secret") {
		if ok {
			writeNextcloudOriginInputError(writer, request)
		}
		return "", false
	}
	secret, ok := decodeExactJSONString(fields["browser_secret"])
	if !ok || secret == "" {
		writeNextcloudOriginInputError(writer, request)
		return "", false
	}
	return secret, true
}

type nextcloudOriginActivationRequest struct {
	ExpectedAuthority nextcloudorigin.ExpectedAuthority
	Input             nextcloudorigin.ActivationInput
}

func decodeNextcloudOriginActivationRequest(writer http.ResponseWriter, request *http.Request, revisionID string) (nextcloudOriginActivationRequest, bool) {
	fields, ok := decodeNextcloudOriginJSONObject(writer, request)
	if !ok || len(fields) != 3 || !hasNextcloudOriginFields(fields, "expected_authority", "expected_lifecycle_generation", "expected_lifecycle_state") {
		if ok {
			writeNextcloudOriginInputError(writer, request)
		}
		return nextcloudOriginActivationRequest{}, false
	}
	expected, ok := decodeNextcloudOriginExpectedAuthority(fields["expected_authority"])
	if !ok {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginActivationRequest{}, false
	}
	generation, generationOK := decodeExactInt64(fields["expected_lifecycle_generation"])
	state, stateOK := decodeExactJSONString(fields["expected_lifecycle_state"])
	if !generationOK || generation < 1 || !stateOK || state != string(nextcloudorigin.LifecycleStaged) {
		writeNextcloudOriginInputError(writer, request)
		return nextcloudOriginActivationRequest{}, false
	}
	return nextcloudOriginActivationRequest{ExpectedAuthority: expected, Input: nextcloudorigin.ActivationInput{
		OriginRevisionID: revisionID, ExpectedLifecycleGeneration: generation, ExpectedLifecycleState: nextcloudorigin.LifecycleStaged,
	}}, true
}

func decodeNextcloudOriginExpectedAuthority(raw json.RawMessage) (nextcloudorigin.ExpectedAuthority, bool) {
	fields, ok := decodeExactJSONObject(raw)
	if !ok || len(fields) != 3 || !hasNextcloudOriginFields(fields, "generation", "generation_id", "digest") {
		return nextcloudorigin.ExpectedAuthority{}, false
	}
	generation, generationOK := decodeExactInt64(fields["generation"])
	generationID, idOK := decodeExactJSONString(fields["generation_id"])
	digest, digestOK := decodeExactJSONString(fields["digest"])
	if !generationOK || generation < 1 || !idOK || !validNextcloudOriginRevisionID(generationID) || !digestOK || !validNextcloudOriginDigest(digest) {
		return nextcloudorigin.ExpectedAuthority{}, false
	}
	return nextcloudorigin.ExpectedAuthority{Generation: generation, GenerationID: generationID, Digest: digest}, true
}

func validNextcloudOriginDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return false
		}
	}
	return true
}

func decodeNextcloudOriginJSONObject(writer http.ResponseWriter, request *http.Request) (map[string]json.RawMessage, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return nil, false
	}
	if request.ContentLength > maximumNextcloudOriginBodyBytes {
		writeNextcloudOriginTooLarge(writer, request)
		return nil, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumNextcloudOriginBodyBytes)
	document, err := io.ReadAll(request.Body)
	if err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			writeNextcloudOriginTooLarge(writer, request)
		} else {
			writeNextcloudOriginInputError(writer, request)
		}
		return nil, false
	}
	if fields, ok := decodeExactJSONObject(bytes.TrimSpace(document)); ok {
		return fields, true
	}
	writeNextcloudOriginInputError(writer, request)
	return nil, false
}

func hasNextcloudOriginFields(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if _, ok := fields[name]; !ok {
			return false
		}
	}
	return true
}

func nextcloudOriginBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func validNextcloudOriginRevisionID(value string) bool {
	return value == strings.ToLower(value) && galleryUUIDPattern.MatchString(value)
}

func writeNextcloudOriginInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_nextcloud_origin_request", "the Nextcloud origin request is invalid")
}

func writeNextcloudOriginTooLarge(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
}

func writeNextcloudOriginUnavailable(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Retry-After", "5")
	writeError(writer, request, http.StatusServiceUnavailable, "nextcloud_origin_unavailable", "Nextcloud origin settings are unavailable")
}

func writeNextcloudOriginServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, nextcloudorigin.ErrInvalid):
		writeNextcloudOriginInputError(writer, request)
	case errors.Is(err, nextcloudorigin.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "nextcloud_origin_forbidden", "the Nextcloud origin operation is not permitted")
	case errors.Is(err, nextcloudorigin.ErrConflict):
		writeError(writer, request, http.StatusConflict, "nextcloud_origin_conflict", "the Nextcloud origin authority changed; refresh and try again")
	case errors.Is(err, nextcloudorigin.ErrUnavailable):
		writeNextcloudOriginUnavailable(writer, request)
	default:
		if dependencies.Logger != nil {
			dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		}
		writeError(writer, request, http.StatusInternalServerError, "nextcloud_origin_failed", "the Nextcloud origin operation could not be completed")
	}
}

func writeNextcloudOriginValidationError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, nextcloud.ErrOriginValidationConflict), errors.Is(err, nextcloudorigin.ErrConflict):
		writeError(writer, request, http.StatusConflict, "nextcloud_origin_validation_conflict", "the Nextcloud origin validation is no longer current")
	case errors.Is(err, nextcloud.ErrOriginValidationUnavailable), errors.Is(err, nextcloudorigin.ErrUnavailable):
		writeNextcloudOriginUnavailable(writer, request)
	default:
		if dependencies.Logger != nil {
			dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		}
		writeError(writer, request, http.StatusInternalServerError, "nextcloud_origin_validation_failed", "the Nextcloud origin validation could not be completed")
	}
}
