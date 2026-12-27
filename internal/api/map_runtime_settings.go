package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mapruntime"
)

const maximumMapRuntimeSettingsBodyBytes = 16 << 10

var mapRuntimeSettingsIdempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// MapRuntimeAdminService is the narrow administrator-facing map authority.
// The API deliberately receives only the safe authority, document, and
// activation operations rather than the repository implementation.
type MapRuntimeAdminService interface {
	AdministratorStatus(context.Context, mapruntime.Actor) (mapruntime.AdministratorStatus, error)
	Stage(context.Context, mapruntime.Actor, mapruntime.DocumentInput, string) (mapruntime.Document, error)
	Activate(context.Context, mapruntime.Actor, mapruntime.ActivateInput) (mapruntime.Snapshot, error)
}

// MapRuntimeValidationService is kept separate from the administrator
// authority so validation can never be confused with a caller-supplied proof.
type MapRuntimeValidationService interface {
	Validate(context.Context, mapruntime.Actor, string, string) (mapruntime.Validation, error)
}

type mapRuntimeSettingsResponse struct {
	Status     mapruntime.Status             `json:"status"`
	Candidates []mapRuntimeCandidateResponse `json:"candidates"`
}

type mapRuntimeCandidateResponse struct {
	DocumentID        string                        `json:"document_id"`
	Profile           string                        `json:"profile"`
	OpenVector        *mapRuntimeOpenVectorResponse `json:"open_vector,omitempty"`
	ValidationID      int64                         `json:"validation_id"`
	ValidationState   string                        `json:"validation_state"`
	ActivationAllowed bool                          `json:"activation_allowed"`
}

type mapRuntimeDocumentResponse struct {
	DocumentID string                        `json:"document_id"`
	Profile    string                        `json:"profile"`
	OpenVector *mapRuntimeOpenVectorResponse `json:"open_vector,omitempty"`
}

// mapRuntimeOpenVectorResponse is intentionally a DTO instead of exposing
// config.OpenVectorMapConfig directly. It contains only public map facts.
type mapRuntimeOpenVectorResponse struct {
	StylePath      string      `json:"style_path"`
	Attribution    string      `json:"attribution"`
	AttributionURL string      `json:"attribution_url,omitempty"`
	Center         [2]float64  `json:"center"`
	InitialZoom    float64     `json:"initial_zoom"`
	Bounds         *[4]float64 `json:"bounds,omitempty"`
	MinZoom        *float64    `json:"min_zoom,omitempty"`
	MaxZoom        *float64    `json:"max_zoom,omitempty"`
}

type mapRuntimeValidationResponse struct {
	DocumentID   string `json:"document_id"`
	ValidationID int64  `json:"validation_id"`
	State        string `json:"state"`
}

type mapRuntimeActivationResponse struct {
	ActivationGeneration int64  `json:"activation_generation"`
	DocumentID           string `json:"document_id"`
	Profile              string `json:"profile"`
	ValidationID         int64  `json:"validation_id"`
}

type mapRuntimeStageRequest struct {
	Profile    string
	OpenVector *config.OpenVectorMapConfig
}

type mapRuntimeActivateRequest struct {
	ExpectedActivationGeneration int64
	ValidationID                 int64
}

func registerMapRuntimeSettingsRoutes(mux *http.ServeMux, dependencies Dependencies) {
	const base = "/api/v1/admin/settings/map-profile"

	// Register without a method so every rejection, including unsupported
	// methods, retains the private no-store policy.
	mux.HandleFunc(base, func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		switch request.Method {
		case http.MethodGet:
			mapRuntimeSettingsStatus(writer, request, dependencies)
		case http.MethodPost:
			mapRuntimeSettingsStage(writer, request, dependencies)
		default:
			writer.Header().Set("Allow", "GET, POST")
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		}
	})

	mux.HandleFunc(base+"/{documentID}/validation", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		mapRuntimeSettingsValidate(writer, request, dependencies)
	})

	mux.HandleFunc(base+"/{documentID}/activate", func(writer http.ResponseWriter, request *http.Request) {
		noStore(writer)
		if request.Method != http.MethodPost {
			writer.Header().Set("Allow", http.MethodPost)
			writeError(writer, request, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
			return
		}
		mapRuntimeSettingsActivate(writer, request, dependencies)
	})
}

func mapRuntimeSettingsStatus(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if !mapRuntimeBodylessRequest(request) {
		writeMapRuntimeInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok {
		return
	}
	if dependencies.MapRuntimeAdmin == nil {
		writeMapRuntimeUnavailable(writer, request)
		return
	}
	status, err := dependencies.MapRuntimeAdmin.AdministratorStatus(request.Context(), mapRuntimeActor(session, requestID(request)))
	if err != nil {
		writeMapRuntimeServiceError(writer, request, dependencies, "read map profile settings", err)
		return
	}
	writeJSON(writer, http.StatusOK, projectMapRuntimeSettings(status))
}

func mapRuntimeSettingsStage(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 {
		writeMapRuntimeInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.MapRuntimeAdmin == nil {
		writeMapRuntimeUnavailable(writer, request)
		return
	}
	idempotencyKey, ok := oneMapRuntimeIdempotencyKey(request)
	if !ok {
		writeMapRuntimeInputError(writer, request)
		return
	}
	body, ok := decodeMapRuntimeStageRequest(writer, request)
	if !ok {
		return
	}
	document, err := dependencies.MapRuntimeAdmin.Stage(request.Context(), mapRuntimeActor(session, idempotencyKey), mapruntime.DocumentInput{
		Profile: body.Profile, OpenVector: body.OpenVector,
	}, idempotencyKey)
	if err != nil {
		writeMapRuntimeServiceError(writer, request, dependencies, "stage map profile", err)
		return
	}
	writeJSON(writer, http.StatusCreated, projectMapRuntimeDocument(document))
}

func mapRuntimeSettingsValidate(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	documentID := request.PathValue("documentID")
	if !mapRuntimeBodylessRequest(request) || !validMapRuntimeDocumentID(documentID) {
		writeMapRuntimeInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.MapRuntimeValidation == nil {
		writeMapRuntimeUnavailable(writer, request)
		return
	}
	idempotencyKey, ok := oneMapRuntimeIdempotencyKey(request)
	if !ok {
		writeMapRuntimeInputError(writer, request)
		return
	}
	validation, err := dependencies.MapRuntimeValidation.Validate(request.Context(), mapRuntimeActor(session, idempotencyKey), documentID, idempotencyKey)
	if err != nil {
		writeMapRuntimeServiceError(writer, request, dependencies, "validate map profile", err)
		return
	}
	writeJSON(writer, http.StatusOK, mapRuntimeValidationResponse{DocumentID: validation.DocumentID, ValidationID: validation.ValidationID, State: validation.State})
}

func mapRuntimeSettingsActivate(writer http.ResponseWriter, request *http.Request, dependencies Dependencies) {
	documentID := request.PathValue("documentID")
	if request.URL.RawQuery != "" || len(request.TransferEncoding) != 0 || !validMapRuntimeDocumentID(documentID) {
		writeMapRuntimeInputError(writer, request)
		return
	}
	session, ok := requireAdministrator(writer, request, dependencies)
	if !ok || !requireUnsafeAuthorization(writer, request, dependencies, session) {
		return
	}
	if dependencies.MapRuntimeAdmin == nil {
		writeMapRuntimeUnavailable(writer, request)
		return
	}
	idempotencyKey, ok := oneMapRuntimeIdempotencyKey(request)
	if !ok {
		writeMapRuntimeInputError(writer, request)
		return
	}
	body, ok := decodeMapRuntimeActivateRequest(writer, request)
	if !ok {
		return
	}
	snapshot, err := dependencies.MapRuntimeAdmin.Activate(request.Context(), mapRuntimeActor(session, idempotencyKey), mapruntime.ActivateInput{
		ExpectedGeneration: body.ExpectedActivationGeneration,
		DocumentID:         documentID,
		ValidationID:       body.ValidationID,
		IdempotencyKey:     idempotencyKey,
	})
	if err != nil {
		writeMapRuntimeServiceError(writer, request, dependencies, "activate map profile", err)
		return
	}
	writeJSON(writer, http.StatusOK, mapRuntimeActivationResponse{
		ActivationGeneration: snapshot.ActivationGeneration,
		DocumentID:           snapshot.Document.DocumentID,
		Profile:              snapshot.Document.Profile,
		ValidationID:         snapshot.Validation.ValidationID,
	})
}

func mapRuntimeActor(session identity.Session, commandRequestID string) mapruntime.Actor {
	return mapruntime.Actor{
		UserID: strings.ToLower(session.User.ID), SessionID: strings.ToLower(session.ID), RequestID: commandRequestID,
	}
}

func oneMapRuntimeIdempotencyKey(request *http.Request) (string, bool) {
	values := request.Header.Values("Idempotency-Key")
	if len(values) != 1 {
		return "", false
	}
	value := strings.TrimSpace(values[0])
	return value, value == values[0] && mapRuntimeSettingsIdempotencyKeyPattern.MatchString(value)
}

func projectMapRuntimeSettings(status mapruntime.AdministratorStatus) mapRuntimeSettingsResponse {
	result := mapRuntimeSettingsResponse{
		Status:     status.Status,
		Candidates: make([]mapRuntimeCandidateResponse, 0, len(status.Candidates)),
	}
	for _, candidate := range status.Candidates {
		result.Candidates = append(result.Candidates, mapRuntimeCandidateResponse{
			DocumentID:        candidate.DocumentID,
			Profile:           candidate.Profile,
			OpenVector:        projectMapRuntimeOpenVector(candidate.OpenVector),
			ValidationID:      candidate.ValidationID,
			ValidationState:   candidate.ValidationState,
			ActivationAllowed: candidate.ActivationAllowed,
		})
	}
	return result
}

func projectMapRuntimeDocument(document mapruntime.Document) mapRuntimeDocumentResponse {
	return mapRuntimeDocumentResponse{
		DocumentID: document.DocumentID,
		Profile:    document.Profile,
		OpenVector: projectMapRuntimeOpenVector(document.OpenVector),
	}
}

func projectMapRuntimeOpenVector(profile *config.OpenVectorMapConfig) *mapRuntimeOpenVectorResponse {
	if profile == nil {
		return nil
	}
	return &mapRuntimeOpenVectorResponse{
		StylePath: profile.StylePath, Attribution: profile.Attribution, AttributionURL: profile.AttributionURL,
		Center: profile.Center, InitialZoom: profile.InitialZoom, Bounds: profile.Bounds,
		MinZoom: profile.MinZoom, MaxZoom: profile.MaxZoom,
	}
}

func decodeMapRuntimeStageRequest(writer http.ResponseWriter, request *http.Request) (mapRuntimeStageRequest, bool) {
	fields, ok := decodeMapRuntimeJSONObject(writer, request)
	if !ok || len(fields) < 1 || len(fields) > 2 {
		if ok {
			writeMapRuntimeInputError(writer, request)
		}
		return mapRuntimeStageRequest{}, false
	}
	profile, ok := decodeExactJSONString(fields["profile"])
	if !ok {
		writeMapRuntimeInputError(writer, request)
		return mapRuntimeStageRequest{}, false
	}
	body := mapRuntimeStageRequest{Profile: profile}
	openVectorRaw, hasOpenVector := fields["open_vector"]
	switch profile {
	case mapruntime.ProfileDisabled:
		if len(fields) != 1 || hasOpenVector {
			writeMapRuntimeInputError(writer, request)
			return mapRuntimeStageRequest{}, false
		}
	case mapruntime.ProfileOpenVector:
		if len(fields) != 2 || !hasOpenVector {
			writeMapRuntimeInputError(writer, request)
			return mapRuntimeStageRequest{}, false
		}
		body.OpenVector, ok = decodeMapRuntimeOpenVector(openVectorRaw)
		if !ok {
			writeMapRuntimeInputError(writer, request)
			return mapRuntimeStageRequest{}, false
		}
	default:
		writeMapRuntimeInputError(writer, request)
		return mapRuntimeStageRequest{}, false
	}
	return body, true
}

func decodeMapRuntimeOpenVector(raw json.RawMessage) (*config.OpenVectorMapConfig, bool) {
	fields, ok := decodeMapRuntimeJSONObjectRaw(raw)
	if !ok || len(fields) < 4 || len(fields) > 8 {
		return nil, false
	}
	for name := range fields {
		switch name {
		case "style_path", "attribution", "attribution_url", "center", "initial_zoom", "bounds", "min_zoom", "max_zoom":
		default:
			return nil, false
		}
	}
	stylePath, styleOK := decodeExactJSONString(fields["style_path"])
	attribution, attributionOK := decodeExactJSONString(fields["attribution"])
	centerValues, centerOK := decodeMapRuntimeFloatArray(fields["center"], 2)
	initialZoom, initialOK := decodeMapRuntimeFloat64(fields["initial_zoom"])
	if !styleOK || !attributionOK || !centerOK || !initialOK {
		return nil, false
	}
	profile := &config.OpenVectorMapConfig{StylePath: stylePath, Attribution: attribution, Center: [2]float64{centerValues[0], centerValues[1]}, InitialZoom: initialZoom}
	if rawValue, exists := fields["attribution_url"]; exists {
		value, valid := decodeExactJSONString(rawValue)
		if !valid {
			return nil, false
		}
		profile.AttributionURL = value
	}
	if rawValue, exists := fields["bounds"]; exists {
		values, valid := decodeMapRuntimeFloatArray(rawValue, 4)
		if !valid {
			return nil, false
		}
		bounds := [4]float64{values[0], values[1], values[2], values[3]}
		profile.Bounds = &bounds
	}
	if rawValue, exists := fields["min_zoom"]; exists {
		value, valid := decodeMapRuntimeFloat64(rawValue)
		if !valid {
			return nil, false
		}
		profile.MinZoom = &value
	}
	if rawValue, exists := fields["max_zoom"]; exists {
		value, valid := decodeMapRuntimeFloat64(rawValue)
		if !valid {
			return nil, false
		}
		profile.MaxZoom = &value
	}
	return profile, true
}

func decodeMapRuntimeActivateRequest(writer http.ResponseWriter, request *http.Request) (mapRuntimeActivateRequest, bool) {
	fields, ok := decodeMapRuntimeJSONObject(writer, request)
	if !ok || len(fields) != 2 {
		if ok {
			writeMapRuntimeInputError(writer, request)
		}
		return mapRuntimeActivateRequest{}, false
	}
	expected, expectedOK := decodeExactInt64(fields["expected_activation_generation"])
	validationID, validationOK := decodeExactInt64(fields["validation_id"])
	if !expectedOK || expected < 1 || !validationOK || validationID < 1 {
		writeMapRuntimeInputError(writer, request)
		return mapRuntimeActivateRequest{}, false
	}
	return mapRuntimeActivateRequest{ExpectedActivationGeneration: expected, ValidationID: validationID}, true
}

func decodeMapRuntimeJSONObject(writer http.ResponseWriter, request *http.Request) (map[string]json.RawMessage, bool) {
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(writer, request, http.StatusUnsupportedMediaType, "json_required", "Content-Type must be application/json")
		return nil, false
	}
	if request.ContentLength > maximumMapRuntimeSettingsBodyBytes {
		writeMapRuntimeTooLarge(writer, request)
		return nil, false
	}
	if request.Body == nil {
		writeMapRuntimeInputError(writer, request)
		return nil, false
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maximumMapRuntimeSettingsBodyBytes)
	raw, err := io.ReadAll(request.Body)
	if err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeMapRuntimeTooLarge(writer, request)
		} else {
			writeMapRuntimeInputError(writer, request)
		}
		return nil, false
	}
	if !mapRuntimeJSONHasUniqueObjectKeys(raw) {
		writeMapRuntimeInputError(writer, request)
		return nil, false
	}
	fields, ok := decodeExactJSONObject(raw)
	if !ok {
		writeMapRuntimeInputError(writer, request)
		return nil, false
	}
	return fields, true
}

func decodeMapRuntimeJSONObjectRaw(raw []byte) (map[string]json.RawMessage, bool) {
	if !mapRuntimeJSONHasUniqueObjectKeys(raw) {
		return nil, false
	}
	return decodeExactJSONObject(raw)
}

func decodeMapRuntimeFloatArray(raw json.RawMessage, length int) ([]float64, bool) {
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	first, err := decoder.Token()
	if err != nil || first != json.Delim('[') {
		return nil, false
	}
	values := make([]float64, 0, length)
	for decoder.More() {
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, false
		}
		decoded, ok := decodeMapRuntimeFloat64(value)
		if !ok {
			return nil, false
		}
		values = append(values, decoded)
	}
	last, err := decoder.Token()
	if err != nil || last != json.Delim(']') || len(values) != length {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return values, true
}

func decodeMapRuntimeFloat64(raw json.RawMessage) (float64, bool) {
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		return 0, false
	}
	return decodeExactFloat64(raw)
}

func mapRuntimeJSONHasUniqueObjectKeys(raw []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	if !mapRuntimeConsumeJSONValue(decoder) {
		return false
	}
	var trailing any
	return errors.Is(decoder.Decode(&trailing), io.EOF)
}

func mapRuntimeConsumeJSONValue(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return true
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			key, err := decoder.Token()
			name, isName := key.(string)
			if err != nil || !isName {
				return false
			}
			if _, duplicate := seen[name]; duplicate {
				return false
			}
			seen[name] = struct{}{}
			if !mapRuntimeConsumeJSONValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for decoder.More() {
			if !mapRuntimeConsumeJSONValue(decoder) {
				return false
			}
		}
		end, err := decoder.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}

func mapRuntimeBodylessRequest(request *http.Request) bool {
	return request.URL.RawQuery == "" && request.ContentLength == 0 && len(request.TransferEncoding) == 0
}

func validMapRuntimeDocumentID(value string) bool {
	return value == strings.ToLower(value) && galleryUUIDPattern.MatchString(value)
}

func writeMapRuntimeInputError(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusBadRequest, "invalid_map_profile_request", "the map profile request is invalid")
}

func writeMapRuntimeTooLarge(writer http.ResponseWriter, request *http.Request) {
	writeError(writer, request, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
}

func writeMapRuntimeUnavailable(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Retry-After", "5")
	writeError(writer, request, http.StatusServiceUnavailable, "map_profile_unavailable", "map profile settings are unavailable")
}

func writeMapRuntimeServiceError(writer http.ResponseWriter, request *http.Request, dependencies Dependencies, operation string, err error) {
	switch {
	case errors.Is(err, mapruntime.ErrInvalidInput):
		writeMapRuntimeInputError(writer, request)
	case errors.Is(err, mapruntime.ErrForbidden):
		writeError(writer, request, http.StatusForbidden, "map_profile_forbidden", "the map profile operation is not permitted")
	case errors.Is(err, mapruntime.ErrConflict), errors.Is(err, mapruntime.ErrInactive):
		writeError(writer, request, http.StatusConflict, "map_profile_conflict", "the map profile authority changed; refresh and try again")
	case errors.Is(err, mapruntime.ErrUnavailable):
		writeMapRuntimeUnavailable(writer, request)
	default:
		if dependencies.Logger != nil {
			dependencies.Logger.Error(operation, "request_id", requestID(request), "error_class", "service_failure")
		}
		writeError(writer, request, http.StatusInternalServerError, "map_profile_failed", "the map profile operation could not be completed")
	}
}
