package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
)

func TestSourceSelectionRoutesAcceptBodiesAboveIdentityLimit(t *testing.T) {
	definition := source.SelectionDefinition{
		Name: "Large policy", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
		Rules: make([]source.SelectionRule, 27),
	}
	for index := range definition.Rules {
		definition.Rules[index] = source.SelectionRule{
			Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix,
			Pattern: "/" + strings.Repeat("p", 877) + fmt.Sprintf("%02d", index),
		}
	}
	if _, err := source.CompileSelection(definition); err != nil {
		t.Fatal("generated selection definition is invalid:", err)
	}
	sourceID := authTestUUID(21)

	createInput := source.CreateSelectionPolicyInput{Definition: definition}
	createBody, err := json.Marshal(createInput)
	if err != nil {
		t.Fatal("marshal create selection input:", err)
	}
	previewInput := source.PreviewSelectionInput{Definition: &definition, Samples: []string{"/photo.jpg"}}
	previewBody, err := json.Marshal(previewInput)
	if err != nil {
		t.Fatal("marshal preview selection input:", err)
	}
	routes := []struct {
		name       string
		path       string
		body       []byte
		wantCreate bool
	}{
		{name: "create", path: "/api/v1/sources/" + sourceID + "/selection", body: createBody, wantCreate: true},
		{name: "preview", path: "/api/v1/sources/" + sourceID + "/selection/preview", body: previewBody},
	}

	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			if len(route.body) <= maxIdentityBodyBytes || len(route.body) > maximumSourceSelectionBodyBytes {
				t.Fatalf("generated body length %d is outside the expected (%d, %d] range", len(route.body),
					maxIdentityBodyBytes, maximumSourceSelectionBodyBytes)
			}
			service := &stubSourceService{}
			handler := sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, authenticatedRequest(http.MethodPost, route.path, string(route.body), true))

			if response.Code != http.StatusOK {
				t.Fatalf("status=%d want=%d body_length=%d", response.Code, http.StatusOK, len(route.body))
			}
			if route.wantCreate {
				if service.createSelectionCalls != 1 || service.createSelectionGrantID != sourceID ||
					!reflect.DeepEqual(service.createSelectionInput, createInput) {
					t.Fatalf("create calls=%d received_complete_definition=%v", service.createSelectionCalls,
						reflect.DeepEqual(service.createSelectionInput, createInput))
				}
				return
			}
			if service.previewSelectionCalls != 1 || service.previewSelectionGrantID != sourceID ||
				!reflect.DeepEqual(service.previewSelectionInput, previewInput) {
				t.Fatalf("preview calls=%d received_complete_definition=%v", service.previewSelectionCalls,
					reflect.DeepEqual(service.previewSelectionInput, previewInput))
			}
		})
	}
}

// A new folder comes with everything that is left out of it.
func TestANewFolderCanLeaveOutManyOthers(t *testing.T) {
	t.Parallel()
	rules := make([]source.SelectionRule, 128)
	for index := range rules {
		rules[index] = source.SelectionRule{Action: source.SelectionExclude, Matcher: source.SelectionMatchPrefix, Pattern: fmt.Sprintf("/%0128d", index)}
	}
	body, err := json.Marshal(source.CreateGrantInput{
		ConnectorAccountID: authTestUUID(3), LibraryID: authTestUUID(4), RootPath: "/Photos",
		Selection: &source.SelectionDefinition{Name: "Folders", DefaultAction: source.SelectionInclude, CaseMode: "sensitive", Rules: rules},
	})
	if err != nil || len(body) <= maxIdentityBodyBytes {
		t.Fatalf("%d bytes, %v", len(body), err)
	}
	service := &stubSourceService{}
	response := httptest.NewRecorder()
	sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(response, authenticatedRequest(http.MethodPost, "/api/v1/sources", string(body), true))
	if response.Code != http.StatusOK || service.createCalls != 1 {
		t.Errorf("status %d after %d calls: %s", response.Code, service.createCalls, response.Body)
	}
}

func TestSourceSelectionRoutesRejectOversizedAndInvalidJSONBeforeService(t *testing.T) {
	definition := source.SelectionDefinition{
		Name: "Small policy", DefaultAction: source.SelectionInclude, CaseMode: source.SelectionCaseSensitive,
	}
	createBody, err := json.Marshal(source.CreateSelectionPolicyInput{Definition: definition})
	if err != nil {
		t.Fatal("marshal create selection input:", err)
	}
	previewBody, err := json.Marshal(source.PreviewSelectionInput{Definition: &definition})
	if err != nil {
		t.Fatal("marshal preview selection input:", err)
	}
	tooLargeCreate := append(append([]byte(nil), createBody...), []byte(strings.Repeat(" ", maximumSourceSelectionBodyBytes+1-len(createBody)))...)
	tooLargePreview := append(append([]byte(nil), previewBody...), []byte(strings.Repeat(" ", maximumSourceSelectionBodyBytes+1-len(previewBody)))...)
	unknownField := []byte(`{"definition":{"name":"Small policy","default_action":"include","case_mode":"sensitive","rules":[],"unknown":true}}`)

	routes := []struct {
		name      string
		path      string
		validBody []byte
		tooLarge  []byte
	}{
		{name: "create", path: "/api/v1/sources/" + authTestUUID(21) + "/selection", validBody: createBody, tooLarge: tooLargeCreate},
		{name: "preview", path: "/api/v1/sources/" + authTestUUID(21) + "/selection/preview", validBody: previewBody, tooLarge: tooLargePreview},
	}
	invalidRequests := []struct {
		name        string
		body        func(validBody []byte) []byte
		contentType string
		wantStatus  int
	}{
		{name: "malformed JSON", body: func([]byte) []byte { return []byte(`{"definition":`) }, contentType: "application/json", wantStatus: http.StatusBadRequest},
		{name: "unknown nested field", body: func([]byte) []byte { return unknownField }, contentType: "application/json", wantStatus: http.StatusBadRequest},
		{name: "trailing second object", body: func(validBody []byte) []byte { return append(append([]byte(nil), validBody...), []byte(` {}`)...) }, contentType: "application/json", wantStatus: http.StatusBadRequest},
		{name: "unsupported content type", body: func(validBody []byte) []byte { return validBody }, contentType: "text/plain", wantStatus: http.StatusUnsupportedMediaType},
	}

	for _, route := range routes {
		t.Run(route.name+"/maximum", func(t *testing.T) {
			if len(route.tooLarge) <= maximumSourceSelectionBodyBytes {
				t.Fatalf("generated body length %d is not above the selection limit %d", len(route.tooLarge), maximumSourceSelectionBodyBytes)
			}
			service := &stubSourceService{}
			response := httptest.NewRecorder()
			sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(response,
				authenticatedRequest(http.MethodPost, route.path, string(route.tooLarge), true))
			if response.Code != http.StatusBadRequest || service.createSelectionCalls != 0 || service.previewSelectionCalls != 0 {
				t.Fatalf("status=%d create_calls=%d preview_calls=%d body_length=%d", response.Code,
					service.createSelectionCalls, service.previewSelectionCalls, len(route.tooLarge))
			}
		})

		for _, invalid := range invalidRequests {
			t.Run(route.name+"/"+invalid.name, func(t *testing.T) {
				service := &stubSourceService{}
				request := authenticatedRequest(http.MethodPost, route.path, string(invalid.body(route.validBody)), true)
				request.Header.Set("Content-Type", invalid.contentType)
				response := httptest.NewRecorder()
				sourceTestHandler(authenticatedStub(identity.SystemRoleUser), service).ServeHTTP(response, request)
				if response.Code != invalid.wantStatus || service.createSelectionCalls != 0 || service.previewSelectionCalls != 0 {
					t.Fatalf("status=%d want=%d create_calls=%d preview_calls=%d", response.Code, invalid.wantStatus,
						service.createSelectionCalls, service.previewSelectionCalls)
				}
			})
		}
	}
}

func TestLoginStillUsesIdentityJSONBodyLimit(t *testing.T) {
	service := &stubIdentityService{}
	handler := authTestHandler(t, service, config.Config{
		Environment: "test", PublicURL: "https://gallery.example.test", WebDirectory: t.TempDir(),
	})
	body, err := json.Marshal(loginRequest{Username: "admin", Password: strings.Repeat("p", maxIdentityBodyBytes)})
	if err != nil {
		t.Fatal("marshal login request:", err)
	}
	if len(body) <= maxIdentityBodyBytes {
		t.Fatalf("generated body length %d is not above identity limit %d", len(body), maxIdentityBodyBytes)
	}
	request := httptest.NewRequest(http.MethodPost, "https://gallery.example.test/api/v1/auth/login", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://gallery.example.test")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || service.loginCalls != 0 {
		t.Fatalf("status=%d want=%d login_calls=%d body_length=%d", response.Code, http.StatusBadRequest,
			service.loginCalls, len(body))
	}
}
