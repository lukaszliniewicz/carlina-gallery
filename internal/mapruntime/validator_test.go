package mapruntime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
)

const validatorTestDocumentID = "11111111-1111-4111-8111-111111111111"

var validatorTestActor = Actor{
	UserID:    "22222222-2222-4222-8222-222222222222",
	SessionID: "33333333-3333-4333-8333-333333333333",
	RequestID: "validator-test-request",
}

type validatorRepositoryFake struct {
	mu             sync.Mutex
	document       Document
	documentErr    error
	publishErr     error
	readActor      Actor
	readDocumentID string
	publishActor   Actor
	publishInput   ValidationInput
	publishKey     string
	publishes      int
	replays        map[string]Validation
}

func (fake *validatorRepositoryFake) ReplayValidation(_ context.Context, actor Actor, documentID, idempotencyKey string) (Validation, bool, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.readActor, fake.readDocumentID = actor, documentID
	validation, found := fake.replays[idempotencyKey]
	if found && validation.DocumentID != documentID {
		return Validation{}, false, ErrConflict
	}
	return validation, found, nil
}

func (fake *validatorRepositoryFake) DocumentForValidation(_ context.Context, actor Actor, documentID string) (Document, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.readActor, fake.readDocumentID = actor, documentID
	if fake.documentErr != nil {
		return Document{}, fake.documentErr
	}
	return fake.document, nil
}

func (fake *validatorRepositoryFake) PublishValidation(_ context.Context, actor Actor, input ValidationInput, idempotencyKey string) (Validation, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.publishActor, fake.publishInput, fake.publishKey = actor, input, idempotencyKey
	fake.publishes++
	if fake.publishErr != nil {
		return Validation{}, fake.publishErr
	}
	validation := Validation{DocumentID: input.DocumentID, State: input.State, ValidatorScopeDigest: input.ValidatorScopeDigest}
	if fake.replays == nil {
		fake.replays = make(map[string]Validation)
	}
	fake.replays[idempotencyKey] = validation
	return validation, nil
}

func TestValidatorDisabledPublishesDeterministicSuccessWithoutHTTP(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()
	fake := &validatorRepositoryFake{document: validatorDocument(t, ProfileDisabled, "")}
	validator := testValidator(t, fake, server)
	first, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-disabled")
	if err != nil || first.State != "succeeded" || requests != 0 {
		t.Fatalf("disabled validation = %#v, %v; requests=%d", first, err, requests)
	}
	second, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-disabled-replay")
	if err != nil || first.ValidatorScopeDigest != second.ValidatorScopeDigest {
		t.Fatalf("disabled deterministic scope = %q, %q, %v", first.ValidatorScopeDigest, second.ValidatorScopeDigest, err)
	}
	if fake.readActor != validatorTestActor || fake.readDocumentID != validatorTestDocumentID || fake.publishActor != validatorTestActor || fake.publishKey != "validate-disabled-replay" {
		t.Fatalf("authority forwarding = %+v", fake)
	}
}

func TestValidatorOpenVectorDirectTilesAndTileJSONSucceed(t *testing.T) {
	for _, test := range []struct {
		name  string
		style func(string) string
	}{
		{name: "direct", style: func(base string) string {
			return `{"version":8,"glyphs":"` + base + `/glyphs/{fontstack}/{range}.pbf","sprite":[{"id":"main","url":"` + base + `/sprites/main"}],"sources":{"photos":{"type":"vector","tiles":["` + base + `/tiles/{z}/{x}/{y}.pbf"]}},"layers":[{"id":"photos","type":"fill","source":"photos","source-layer":"photos"}]}`
		}},
		{name: "tilejson", style: func(base string) string {
			return `{"version":8,"sources":{"photos":{"type":"vector","url":"` + base + `/tiles.json"}},"layers":[]}`
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.Header().Set("Content-Type", "application/json; charset=utf-8")
				switch request.URL.Path {
				case "/maps/open/style.json":
					_, _ = writer.Write([]byte(test.style(server.URL)))
				case "/tiles.json":
					_, _ = writer.Write([]byte(`{"tiles":["` + server.URL + `/tiles/{z}/{x}/{y}.pbf"]}`))
				default:
					http.NotFound(writer, request)
				}
			}))
			defer server.Close()
			fake := &validatorRepositoryFake{document: validatorDocument(t, ProfileOpenVector, "/maps/open/style.json")}
			validator := testValidator(t, fake, server)
			validation, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-"+test.name)
			if err != nil || validation.State != "succeeded" || fake.publishInput.State != "succeeded" || !validDigest(fake.publishInput.ValidatorScopeDigest) {
				t.Fatalf("validation = %#v, %v; published=%+v", validation, err, fake.publishInput)
			}
			firstScope := fake.publishInput.ValidatorScopeDigest
			if _, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-"+test.name); err != nil || fake.publishInput.ValidatorScopeDigest != firstScope || fake.publishes != 1 {
				t.Fatalf("durable replay scope=%q replay=%q publishes=%d error=%v", firstScope, fake.publishInput.ValidatorScopeDigest, fake.publishes, err)
			}
		})
	}
}

func TestValidatorReplaysBeforeRemoteObservationChanges(t *testing.T) {
	requests := 0
	invalid := false
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		writer.Header().Set("Content-Type", "application/json")
		if invalid {
			_, _ = writer.Write([]byte(`{"version":8,"sources":{"x":{"type":"vector","tiles":["https://outside.invalid/{z}"]}},"layers":[]}`))
			return
		}
		_, _ = writer.Write([]byte(`{"version":8,"sources":{},"layers":[]}`))
	}))
	defer server.Close()
	fake := &validatorRepositoryFake{document: validatorDocument(t, ProfileOpenVector, "/maps/open/style.json")}
	validator := testValidator(t, fake, server)
	first, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-durable-replay")
	if err != nil || first.State != "succeeded" {
		t.Fatalf("first validation = %#v, %v", first, err)
	}
	invalid = true
	second, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-durable-replay")
	if err != nil || second.State != "succeeded" || second.ValidatorScopeDigest != first.ValidatorScopeDigest || requests != 1 || fake.publishes != 1 {
		t.Fatalf("durable replay = %#v, %v; requests=%d publishes=%d", second, err, requests, fake.publishes)
	}
}

func TestValidatorRejectsExternalTileJSONTiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/maps/open/style.json":
			_, _ = writer.Write([]byte(`{"version":8,"sources":{"photos":{"type":"vector","url":"` + "http://" + request.Host + `/tiles.json"}},"layers":[]}`))
		case "/tiles.json":
			_, _ = writer.Write([]byte(`{"tiles":["https://outside.invalid/{z}/{x}/{y}.pbf"]}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	fake := &validatorRepositoryFake{document: validatorDocument(t, ProfileOpenVector, "/maps/open/style.json")}
	validator := testValidator(t, fake, server)
	validation, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-external-tilejson")
	if err != nil || validation.State != "failed" || fake.publishInput.State != "failed" {
		t.Fatalf("external TileJSON validation = %#v, %v; published=%+v", validation, err, fake.publishInput)
	}
}

func TestValidatorPolicyAndContentFailuresPublishClosedFailure(t *testing.T) {
	deepJSON := strings.Repeat("[", maximumJSONDepth+1) + strings.Repeat("]", maximumJSONDepth+1)
	for _, test := range []struct {
		name        string
		style       func(string) string
		contentType string
	}{
		{name: "external-resource", style: func(string) string {
			return `{"version":8,"sources":{"x":{"type":"vector","tiles":["https://outside.invalid/{z}/{x}/{y}"]}},"layers":[]}`
		}},
		{name: "unsupported-source", style: func(string) string {
			return `{"version":8,"sources":{"x":{"type":"raster","tiles":["https://outside.invalid/{z}"]}},"layers":[]}`
		}},
		{name: "imports", style: func(string) string { return `{"version":8,"imports":[],"sources":{},"layers":[]}` }},
		{name: "missing-layer-source", style: func(string) string {
			return `{"version":8,"sources":{},"layers":[{"id":"bad","type":"fill","source":"missing","source-layer":"photos"}]}`
		}},
		{name: "duplicate-sprite-id", style: func(base string) string {
			return `{"version":8,"sprite":[{"id":"same","url":"` + base + `/sprites/a"},{"id":"same","url":"` + base + `/sprites/b"}],"sources":{},"layers":[]}`
		}},
		{name: "duplicate-sprite-url", style: func(base string) string {
			return `{"version":8,"sprite":[{"id":"a","url":"` + base + `/sprites/same"},{"id":"b","url":"` + base + `/sprites/same"}],"sources":{},"layers":[]}`
		}},
		{name: "bad-content-type", style: func(string) string { return `{"version":8,"sources":{},"layers":[]}` }, contentType: "text/plain"},
		{name: "oversized-body", style: func(string) string { return strings.Repeat(" ", int(maximumStyleBytes)+1) }},
		{name: "deep-json", style: func(string) string { return deepJSON }},
	} {
		t.Run(test.name, func(t *testing.T) {
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if test.contentType != "" {
					writer.Header().Set("Content-Type", test.contentType)
				} else {
					writer.Header().Set("Content-Type", "application/json")
				}
				_, _ = writer.Write([]byte(test.style(server.URL)))
			}))
			defer server.Close()
			fake := &validatorRepositoryFake{document: validatorDocument(t, ProfileOpenVector, "/maps/open/style.json")}
			validator := testValidator(t, fake, server)
			validation, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-failed-"+test.name)
			if err != nil || validation.State != "failed" || fake.publishInput.State != "failed" {
				t.Fatalf("validation = %#v, %v; published=%+v", validation, err, fake.publishInput)
			}
			if strings.Contains(fake.publishInput.ValidatorScopeDigest, "outside") || strings.Contains(fake.publishInput.ValidatorScopeDigest, server.URL) {
				t.Fatalf("scope leaked diagnostics: %q", fake.publishInput.ValidatorScopeDigest)
			}
		})
	}
}

func TestValidatorRejectsRedirectEvenWithInjectedRedirectFollowingClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/maps/open/style.json" {
			http.Redirect(writer, request, "/redirected.json", http.StatusFound)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"version":8,"sources":{},"layers":[]}`))
	}))
	defer server.Close()
	fake := &validatorRepositoryFake{document: validatorDocument(t, ProfileOpenVector, "/maps/open/style.json")}
	validator := testValidator(t, fake, server)
	validation, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-redirect")
	if err != nil || validation.State != "failed" || fake.publishInput.State != "failed" {
		t.Fatalf("redirect validation = %#v, %v; published=%+v", validation, err, fake.publishInput)
	}
}

func TestValidatorReturnsCancellationAndRepositoryErrors(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	fake := &validatorRepositoryFake{document: validatorDocument(t, ProfileOpenVector, "/maps/open/style.json")}
	validator := testValidator(t, fake, server)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := validator.Validate(ctx, validatorTestActor, validatorTestDocumentID, "validate-cancelled"); !errors.Is(err, context.Canceled) || fake.publishes != 0 {
		t.Fatalf("cancelled validation error=%v publishes=%d", err, fake.publishes)
	}
	fake.documentErr = ErrForbidden
	if _, err := validator.Validate(context.Background(), validatorTestActor, validatorTestDocumentID, "validate-repository"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("repository error = %v, want ErrForbidden", err)
	}
}

func TestNewValidatorRejectsInvalidCompositionAndHasSafeDefaults(t *testing.T) {
	if _, err := NewValidator(nil, "https://gallery.example.test"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil repository error = %v", err)
	}
	if _, err := NewValidator(&validatorRepositoryFake{}, "https://gallery.example.test/path"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("non-origin public URL error = %v", err)
	}
	if _, err := NewValidator(&validatorRepositoryFake{}, "https://gallery.example.test:https"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("named public port error = %v", err)
	}
	if _, err := NewValidator(&validatorRepositoryFake{}, "https://gallery.example.test", WithValidatorHTTPClient(nil)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("nil client error = %v", err)
	}
	validator, err := NewValidator(&validatorRepositoryFake{}, "https://gallery.example.test")
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := validator.client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil || transport.MaxIdleConnsPerHost < 1 || validator.client.CheckRedirect == nil {
		t.Fatalf("unsafe default client: %#v", validator.client)
	}
	if _, err := validator.Validate(context.Background(), validatorTestActor, "not-a-uuid", "validate-invalid-document"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid document error = %v", err)
	}
}

func validatorDocument(t *testing.T, profile, stylePath string) Document {
	t.Helper()
	input := DocumentInput{Profile: profile}
	if profile == ProfileOpenVector {
		input.OpenVector = &config.OpenVectorMapConfig{StylePath: stylePath, Attribution: "Open map", Center: [2]float64{19.5, 50.1}, InitialZoom: 5}
	}
	digest, err := DocumentDigest(input)
	if err != nil {
		t.Fatal(err)
	}
	return Document{DocumentID: validatorTestDocumentID, DocumentVersion: DocumentVersion, DocumentDigest: digest, Profile: profile, OpenVector: input.OpenVector}
}

func testValidator(t *testing.T, repository validationRepository, server *httptest.Server) *Validator {
	t.Helper()
	validator, err := NewValidator(repository, server.URL, WithValidatorHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return validator
}
