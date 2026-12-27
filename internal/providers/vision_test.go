package providers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

const visionTestDigest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestVisionDTOJSONContract(t *testing.T) {
	response, err := json.Marshal(VisionResponse{
		Components: json.RawMessage(`{"tags":[]}`), ModelVersion: "gemini-version", ResponseID: "response-1",
		Usage: VisionUsage{PromptTokens: 1, OutputTokens: 2, TotalTokens: 3, CachedTokens: 4,
			ThoughtTokens: 5, ImageTokens: 6}, UsageKnown: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(response, &document); err != nil {
		t.Fatal(err)
	}
	if _, exists := document["Components"]; exists {
		t.Fatal("VisionResponse exposed unvalidated components")
	}
	if string(document["model_version"]) != `"gemini-version"` ||
		string(document["response_id"]) != `"response-1"` ||
		string(document["usage_known"]) != "true" ||
		string(document["usage"]) != `{"prompt_tokens":1,"output_tokens":2,"total_tokens":3,"cached_tokens":4,"thought_tokens":5,"image_tokens":6}` {
		t.Fatalf("VisionResponse JSON contract changed: %s", response)
	}
	provider, err := json.Marshal(VisionProvider{Key: "vertex-a", DisplayName: "Vertex A", ConfigDigest: visionTestDigest})
	if err != nil {
		t.Fatal(err)
	}
	if string(provider) != `{"provider_key":"vertex-a","display_name":"Vertex A"}` {
		t.Fatalf("VisionProvider exposed an unexpected JSON contract: %s", provider)
	}
	request, err := json.Marshal(VisionRequest{AuthorizeEgress: func(context.Context) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(request, []byte("AuthorizeEgress")) {
		t.Fatalf("VisionRequest serialized its execution callback: %s", request)
	}
}

func TestProviderJSONRequestRetainsFourMiBCapWithBoundedOverride(t *testing.T) {
	response := `{"value":"` + strings.Repeat("x", maximumVisionResponseBytes+128) + `"}`
	type result struct {
		Value string `json:"value"`
	}
	var decoded result
	transport := newVisionTestTransport(response)
	client := &http.Client{Transport: transport}
	if err := providerJSONRequest(context.Background(), client, http.MethodPost,
		"https://provider.example.test/", "", nil, &decoded); err != nil {
		t.Fatalf("default providerJSONRequest cap rejected a response below 4 MiB: %v", err)
	}
	if len(decoded.Value) != maximumVisionResponseBytes+128 {
		t.Fatalf("default providerJSONRequest decoded %d bytes", len(decoded.Value))
	}

	transport = newVisionTestTransport(response)
	client = &http.Client{Transport: transport}
	assertVisionProviderErrorCode(t, providerJSONRequestWithLimit(context.Background(), client,
		http.MethodPost, "https://provider.example.test/", "", nil, &decoded,
		maximumVisionResponseBytes), "provider.response_oversized")
}

func TestVisionProvidersReturnsVertexProvidersInStableOrder(t *testing.T) {
	registry := &Registry{providers: map[string]providerRuntime{
		"zeta":     {config: ProviderConfig{Key: "zeta", Kind: search.ProviderVertex, DisplayName: "Zeta", configDigest: "z"}},
		"openclip": {config: ProviderConfig{Key: "openclip", Kind: search.ProviderOpenCLIP, DisplayName: "Local"}},
		"alpha":    {config: ProviderConfig{Key: "alpha", Kind: search.ProviderVertex, DisplayName: "Alpha", configDigest: "a"}},
	}}
	providers := registry.VisionProviders()
	if len(providers) != 2 || providers[0].Key != "alpha" || providers[1].Key != "zeta" ||
		providers[0].ConfigDigest != "a" || providers[1].ConfigDigest != "z" {
		t.Fatalf("VisionProviders() = %#v, want vertex providers sorted by key", providers)
	}
}

func TestGenerateVisionRejectsProviderKindAndDigestBeforeNetwork(t *testing.T) {
	transport := newVisionTestTransport(`{"candidates":[]}`)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)

	_, err := registry.GenerateVision(context.Background(), "vertex-test", "", validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "provider.config_mismatch")
	_, err = registry.GenerateVision(context.Background(), "vertex-test", strings.Repeat("b", 64), validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "provider.config_mismatch")
	if len(transport.requests) != 0 {
		t.Fatalf("digest mismatches made %d HTTP requests", len(transport.requests))
	}

	wrongKindRegistry, _ := newVisionTestRegistry(search.ProviderOpenCLIP, transport)
	_, err = wrongKindRegistry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "provider.not_configured")

	wrongEndpointRegistry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	runtime := wrongEndpointRegistry.providers["vertex-test"]
	runtime.config.Endpoint = "https://attacker.example"
	wrongEndpointRegistry.providers["vertex-test"] = runtime
	_, err = wrongEndpointRegistry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "provider.config_invalid")
	if len(transport.requests) != 0 {
		t.Fatalf("kind or endpoint mismatch made %d HTTP requests", len(transport.requests))
	}
}

func TestGenerateVisionValidatesRequestBoundsBeforeNetwork(t *testing.T) {
	base := validVisionTestRequest(t)
	tooLargeImage := bytes.Repeat([]byte{0}, maximumVisionImageBytes+1)
	tooLargeInstructions := strings.Repeat("x", maximumVisionFieldBytes+1)
	tooLargeSchema, err := json.Marshal(map[string]string{"description": strings.Repeat("x", maximumVisionFieldBytes)})
	if err != nil {
		t.Fatal(err)
	}
	wideJPEG := visionTestJPEG(t, 2561, 1)
	imageOverProviderLimit := visionTestJPEG(t, 256, 256)
	tests := []struct {
		name        string
		mutate      func(*VisionRequest)
		providerMax int64
	}{
		{name: "model grammar", mutate: func(input *VisionRequest) { input.ModelID = "https://example.test/model" }},
		{name: "model maximum", mutate: func(input *VisionRequest) { input.ModelID = "gemini-" + strings.Repeat("a", 122) }},
		{name: "resolution", mutate: func(input *VisionRequest) { input.MediaResolution = "ultra" }},
		{name: "instructions empty", mutate: func(input *VisionRequest) { input.Instructions = "" }},
		{name: "instructions invalid utf8", mutate: func(input *VisionRequest) { input.Instructions = string([]byte{0xff}) }},
		{name: "instructions maximum", mutate: func(input *VisionRequest) { input.Instructions = tooLargeInstructions }},
		{name: "schema malformed", mutate: func(input *VisionRequest) { input.ResponseSchema = json.RawMessage(`{"type":`) }},
		{name: "schema not object", mutate: func(input *VisionRequest) { input.ResponseSchema = json.RawMessage(`[]`) }},
		{name: "schema null", mutate: func(input *VisionRequest) { input.ResponseSchema = json.RawMessage(`null`) }},
		{name: "schema maximum", mutate: func(input *VisionRequest) { input.ResponseSchema = tooLargeSchema }},
		{name: "media type", mutate: func(input *VisionRequest) { input.MediaType = "image/png" }},
		{name: "empty image", mutate: func(input *VisionRequest) { input.Image = nil }},
		{name: "image exceeds hard maximum", mutate: func(input *VisionRequest) { input.Image = tooLargeImage }},
		{name: "image exceeds provider maximum", mutate: func(input *VisionRequest) { input.Image = imageOverProviderLimit }, providerMax: int64(len(imageOverProviderLimit) - 1)},
		{name: "not jpeg", mutate: func(input *VisionRequest) { input.Image = []byte("not a JPEG") }},
		{name: "dimension maximum", mutate: func(input *VisionRequest) { input.Image = wideJPEG }},
		{name: "output tokens below minimum", mutate: func(input *VisionRequest) { input.MaxOutputTokens = 255 }},
		{name: "output tokens above maximum", mutate: func(input *VisionRequest) { input.MaxOutputTokens = 8193 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := newVisionTestTransport(`{"candidates":[]}`)
			registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
			if test.providerMax > 0 {
				runtime := registry.providers["vertex-test"]
				runtime.config.MaxImageBytes = test.providerMax
				registry.providers["vertex-test"] = runtime
			}
			input := base
			input.Image = append([]byte(nil), base.Image...)
			test.mutate(&input)
			_, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input)
			assertVisionProviderErrorCode(t, err, "vision.request_invalid")
			if len(transport.requests) != 0 {
				t.Fatalf("invalid request made %d HTTP requests", len(transport.requests))
			}
		})
	}
}

func TestGenerateVisionUsesFixedVertexRequestAndHighResolutionDefault(t *testing.T) {
	for _, model := range []string{"gemini-3.8-flash", "gemini-3.5-flash-lite"} {
		t.Run(model, func(t *testing.T) {
			response := `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{\"ok\":true}"}]}}]}`
			transport := newVisionTestTransport(response)
			registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
			input := validVisionTestRequest(t)
			input.ModelID = model
			input.ResponseSchema = json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`)
			got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input)
			if err != nil {
				t.Fatalf("GenerateVision() error = %v", err)
			}
			if string(got.Components) != `{"ok":true}` {
				t.Fatalf("Components = %s", got.Components)
			}
			if len(transport.requests) != 1 {
				t.Fatalf("GenerateVision() made %d HTTP requests, want one", len(transport.requests))
			}
			request := transport.requests[0]
			if request.Method != http.MethodPost || request.URL != "https://aiplatform.googleapis.com/v1/projects/example-project/locations/global/publishers/google/models/"+model+":generateContent" ||
				request.Authorization != "Bearer cached-vision-token" {
				t.Fatalf("Vertex request route or authorization changed: %#v", request)
			}
			var body struct {
				Contents []struct {
					Role  string `json:"role"`
					Parts []struct {
						Text       string `json:"text"`
						InlineData *struct {
							MIMEType string `json:"mimeType"`
							Data     string `json:"data"`
						} `json:"inlineData"`
						MediaResolution *struct {
							Level string `json:"level"`
						} `json:"mediaResolution"`
					} `json:"parts"`
				} `json:"contents"`
				GenerationConfig struct {
					MaxOutputTokens    int             `json:"maxOutputTokens"`
					ResponseMIMEType   string          `json:"responseMimeType"`
					ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
				} `json:"generationConfig"`
			}
			if err := json.Unmarshal(request.Body, &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Contents) != 1 || body.Contents[0].Role != "user" || len(body.Contents[0].Parts) != 2 ||
				body.Contents[0].Parts[0].Text != input.Instructions+visionCanonicalRulesPrefix+string(input.ResponseSchema) || body.Contents[0].Parts[0].InlineData != nil ||
				body.Contents[0].Parts[1].InlineData == nil || body.Contents[0].Parts[1].InlineData.MIMEType != "image/jpeg" ||
				body.Contents[0].Parts[1].InlineData.Data != base64.StdEncoding.EncodeToString(input.Image) || body.Contents[0].Parts[1].MediaResolution == nil || body.Contents[0].Parts[1].MediaResolution.Level != "MEDIA_RESOLUTION_HIGH" || body.Contents[0].Parts[0].MediaResolution != nil {
				t.Fatalf("Vertex contents contract changed: %#v", body.Contents)
			}
			config := body.GenerationConfig
			if config.MaxOutputTokens != 4096 || config.ResponseMIMEType != "application/json" || string(config.ResponseJSONSchema) != `{"properties":{"ok":{"type":"boolean"}},"type":"object"}` {
				t.Fatalf("Vertex generation config changed: %#v", config)
			}
			var wire struct {
				GenerationConfig map[string]json.RawMessage `json:"generationConfig"`
			}
			if err := json.Unmarshal(request.Body, &wire); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"candidateCount", "temperature", "mediaResolution", "responseFormat", "responseSchema"} {
				if _, exists := wire.GenerationConfig[key]; exists {
					t.Fatalf("obsolete generation field %s", key)
				}
			}

		})
	}
}

func TestGenerateVisionMapsTruncationBlockingAndInvalidStructuredOutput(t *testing.T) {
	tests := []struct {
		name     string
		response string
		code     string
	}{
		{name: "max tokens", response: `{"candidates":[{"finishReason":"MAX_TOKENS","content":{"parts":[{"text":"{}"}]}}]}`, code: "vision.output_truncated"},
		{name: "safety", response: `{"candidates":[{"finishReason":"SAFETY","content":{"parts":[]}}]}`, code: "vision.blocked"},
		{name: "prompt block", response: `{"promptFeedback":{"blockReason":"SAFETY"},"candidates":[]}`, code: "vision.blocked"},
		{name: "missing finish reason", response: `{"candidates":[{"content":{"parts":[{"text":"{}"}]}}]}`, code: "vision.response_invalid"},
		{name: "invalid response envelope", response: `not-json-provider-secret`, code: "vision.response_invalid"},
		{name: "invalid json output", response: `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{bad}"}]}}]}`, code: "vision.response_invalid"},
		{name: "markdown output", response: "{\"candidates\":[{\"finishReason\":\"STOP\",\"content\":{\"parts\":[{\"text\":\"```json\\n{}\\n```\"}]}}]}", code: "vision.response_invalid"},
		{name: "null output", response: `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"null"}]}}]}`, code: "vision.response_invalid"},
		{name: "array output", response: `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"[]"}]}}]}`, code: "vision.response_invalid"},
		{name: "unexpected media part", response: `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"inlineData":{"mimeType":"image/jpeg","data":"AA=="}}]}}]}`, code: "vision.response_invalid"},
		{name: "multiple candidates", response: `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}},{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`, code: "vision.response_invalid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := newVisionTestTransport(test.response)
			registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
			_, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
			assertVisionProviderErrorCode(t, err, test.code)
		})
	}
	largeText, err := json.Marshal(`{"value":"` + strings.Repeat("x", maximumVisionOutputBytes) + `"}`)
	if err != nil {
		t.Fatal(err)
	}
	largeResponse := `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":` +
		string(largeText) + `}]}}]}`
	transport := newVisionTestTransport(largeResponse)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	_, err = registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "provider.response_oversized")
}

func TestGenerateVisionEnforcesWholeResponseLimit(t *testing.T) {
	large := strings.Repeat("x", maximumVisionResponseBytes)
	thoughtEnvelope := visionTestEnvelope(t, []any{
		map[string]any{"thought": true, "text": large},
		map[string]any{"text": "{}"},
	})
	textEnvelope := visionTestEnvelope(t, []any{
		map[string]any{"text": `{"caption":"` + large + `"}`},
	})
	whitespaceEnvelope := `{"modelVersion":"safe-model","responseId":"response-safe","usageMetadata":{"promptTokenCount":12,"totalTokenCount":12},"candidates":[{"finishReason":"MAX_TOKENS","content":{"parts":[{"text":"private partial text"}]}}]}` +
		strings.Repeat(" ", maximumVisionResponseBytes+1)
	tests := []struct {
		name     string
		response string
	}{
		{name: "large thought part", response: thoughtEnvelope},
		{name: "large text part", response: textEnvelope},
		{name: "trailing whitespace", response: whitespaceEnvelope},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := newVisionTestTransport(test.response)
			registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
			got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
			assertVisionProviderErrorCode(t, err, "provider.response_oversized")
			if len(got.Components) != 0 || got.ModelVersion != "" || got.ResponseID != "" ||
				got.UsageKnown || got.Usage != (VisionUsage{}) {
				t.Fatalf("oversized response retained unvalidated content or metadata: %#v", got)
			}
		})
	}
}

func TestGenerateVisionAuthorizeEgressRunsAfterDelayedOAuthAndCanDenyDispatch(t *testing.T) {
	transport := newVisionTestTransport(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`)
	registry, adapter := newVisionTestRegistry(search.ProviderVertex, transport)
	installVisionTestSigningKey(t, adapter)
	adapter.token = ""
	adapter.tokenUntil = time.Time{}
	oauthStarted := make(chan struct{})
	allowOAuth := make(chan struct{})
	oauthResponseReady := make(chan struct{})
	callbackCalled := make(chan struct{})
	generationCalls := 0
	transport.roundTrip = func(request *http.Request) (*http.Response, error) {
		if request.URL.String() == googleTokenURI {
			close(oauthStarted)
			<-allowOAuth
			close(oauthResponseReady)
			return visionTestHTTPResponse(request, http.StatusOK,
				`{"access_token":"fresh-vision-token","expires_in":3600,"token_type":"Bearer"}`), nil
		}
		generationCalls++
		return visionTestHTTPResponse(request, http.StatusOK, transport.responseBody), nil
	}
	denied := errors.New("vision egress denied")
	input := validVisionTestRequest(t)
	input.AuthorizeEgress = func(ctx context.Context) error {
		if ctx == nil {
			t.Error("AuthorizeEgress received a nil context")
		}
		select {
		case <-oauthResponseReady:
		default:
			t.Error("AuthorizeEgress ran before the delayed OAuth response completed")
		}
		close(callbackCalled)
		return denied
	}
	type result struct{ err error }
	done := make(chan result, 1)
	go func() {
		_, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input)
		done <- result{err: err}
	}()
	select {
	case <-oauthStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("OAuth request did not start")
	}
	close(allowOAuth)
	select {
	case <-callbackCalled:
	case <-time.After(5 * time.Second):
		t.Fatal("AuthorizeEgress did not run after OAuth completed")
	}
	select {
	case got := <-done:
		if got.err != denied {
			t.Fatalf("GenerateVision() error = %v, want unchanged callback error", got.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("GenerateVision() did not return after denied egress authorization")
	}
	if generationCalls != 0 || len(transport.requests) != 1 || transport.requests[0].URL != googleTokenURI {
		urls := make([]string, len(transport.requests))
		for index, request := range transport.requests {
			urls[index] = request.URL
		}
		t.Fatalf("denied egress sent a generation request: calls=%d URLs=%v", generationCalls, urls)
	}
}

func TestGenerateVisionAuthorizeEgressRunsWithCachedOAuthToken(t *testing.T) {
	transport := newVisionTestTransport(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	authorized := false
	input := validVisionTestRequest(t)
	input.AuthorizeEgress = func(ctx context.Context) error {
		authorized = ctx != nil
		return nil
	}
	if _, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input); err != nil {
		t.Fatalf("GenerateVision() error = %v", err)
	}
	if !authorized || len(transport.requests) != 1 || !strings.Contains(transport.requests[0].URL, ":generateContent") {
		requestURL := ""
		if len(transport.requests) > 0 {
			requestURL = transport.requests[0].URL
		}
		t.Fatalf("cached-token egress authorization was skipped: authorized=%v request_url=%q", authorized, requestURL)
	}
}

func TestGenerateVisionFiltersThoughtPartsAndParsesBoundedUsage(t *testing.T) {
	response := `{"modelVersion":"gemini-2.5-flash-001","responseId":"response-42","candidates":[{"finishReason":"STOP","content":{"parts":[{"thought":true,"text":"ignore { this is internal }"},{"text":"{\"caption\":"},{"text":"\"garden\"}"}]}}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":30,"totalTokenCount":150,"cachedContentTokenCount":12,"thoughtsTokenCount":5,"promptTokensDetails":[{"modality":"TEXT","tokenCount":40},{"modality":"IMAGE","tokenCount":80}]}}`
	transport := newVisionTestTransport(response)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	if err != nil {
		t.Fatalf("GenerateVision() error = %v", err)
	}
	if string(got.Components) != `{"caption":"garden"}` {
		t.Fatalf("thought content leaked into components: %s", got.Components)
	}
	if !got.UsageKnown || got.ModelVersion != "gemini-2.5-flash-001" || got.ResponseID != "response-42" ||
		got.Usage != (VisionUsage{PromptTokens: 120, OutputTokens: 30, TotalTokens: 150,
			CachedTokens: 12, ThoughtTokens: 5, ImageTokens: 80}) {
		t.Fatalf("response metadata or token usage parsed incorrectly: %#v", got)
	}
}

func TestGenerateVisionDistinguishesAbsentUsageFromKnownZeroUsage(t *testing.T) {
	tests := []struct {
		name          string
		usageMetadata string
		usageKnown    bool
	}{
		{name: "absent", usageMetadata: "", usageKnown: false},
		{name: "empty metadata object", usageMetadata: `{}`, usageKnown: false},
		{name: "explicit zero counts", usageMetadata: `{"promptTokenCount":0,"candidatesTokenCount":0,"totalTokenCount":0,"cachedContentTokenCount":0,"thoughtsTokenCount":0}`, usageKnown: true},
		{name: "null metadata", usageMetadata: `null`, usageKnown: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := `{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`
			if test.usageMetadata != "" {
				response = `{"usageMetadata":` + test.usageMetadata + `,"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`
			}
			transport := newVisionTestTransport(response)
			registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
			got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
			if err != nil {
				t.Fatalf("GenerateVision() error = %v", err)
			}
			if got.UsageKnown != test.usageKnown || got.Usage != (VisionUsage{}) {
				t.Fatalf("usage = %#v known=%v, want zero usage known=%v", got.Usage, got.UsageKnown, test.usageKnown)
			}
		})
	}
}

func TestGenerateVisionTruncationRetainsOnlyValidatedResponseMetadata(t *testing.T) {
	response := `{"modelVersion":"gemini-2.5-flash-001","responseId":"response-42","usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":8192,"totalTokenCount":8312},"candidates":[{"finishReason":"MAX_TOKENS","content":{"parts":[{"text":"private partial output"}]}}]}`
	transport := newVisionTestTransport(response)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "vision.output_truncated")
	if len(got.Components) != 0 || got.ModelVersion != "gemini-2.5-flash-001" || got.ResponseID != "response-42" ||
		!got.UsageKnown || got.Usage != (VisionUsage{PromptTokens: 120, OutputTokens: 8192, TotalTokens: 8312}) {
		t.Fatalf("truncated response did not retain only safe metadata: %#v", got)
	}
	if strings.Contains(string(got.Components), "private partial output") {
		t.Fatal("truncated response exposed partial model text")
	}
}

func TestGenerateVisionContentFailuresRetainValidatedMetadataOnly(t *testing.T) {
	tests := []struct {
		name     string
		response string
		code     string
	}{
		{
			name:     "blocked",
			response: `{"modelVersion":"gemini-2.5-flash-001","responseId":"response-42","usageMetadata":{"promptTokenCount":12,"totalTokenCount":12},"candidates":[{"finishReason":"SAFETY","content":{"parts":[{"text":"private blocked content"}]}}]}`,
			code:     "vision.blocked",
		},
		{
			name:     "malformed component JSON",
			response: `{"modelVersion":"gemini-2.5-flash-001","responseId":"response-42","usageMetadata":{"promptTokenCount":12,"totalTokenCount":12},"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"private malformed content"}]}}]}`,
			code:     "vision.response_invalid",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := newVisionTestTransport(test.response)
			registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
			got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
			assertVisionProviderErrorCode(t, err, test.code)
			if len(got.Components) != 0 || got.ModelVersion != "gemini-2.5-flash-001" || got.ResponseID != "response-42" ||
				!got.UsageKnown || got.Usage != (VisionUsage{PromptTokens: 12, TotalTokens: 12}) {
				t.Fatalf("failed content response did not retain only safe metadata: %#v", got)
			}
			if strings.Contains(string(got.Components), "private") {
				t.Fatal("failed content response exposed raw model text")
			}
		})
	}
}

func TestGenerateVisionRejectsOutlandishUsageAndOmitsUnsafeMetadata(t *testing.T) {
	transport := newVisionTestTransport(`{"modelVersion":"safe\nmarker","responseId":"ok","candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}],"usageMetadata":{"totalTokenCount":10000001}}`)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	_, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "vision.response_invalid")
	transport = newVisionTestTransport(`{"modelVersion":"safe-model","responseId":"response-safe","usageMetadata":{"promptTokenCount":-1,"totalTokenCount":0},"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`)
	registry, _ = newVisionTestRegistry(search.ProviderVertex, transport)
	got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "vision.response_invalid")
	if got.UsageKnown || got.Usage != (VisionUsage{}) || got.ModelVersion != "safe-model" || got.ResponseID != "response-safe" ||
		len(got.Components) != 0 {
		t.Fatalf("invalid usage was treated as known or retained: %#v", got)
	}

	transport = newVisionTestTransport(`{"usageMetadata":{"promptTokenCount":null,"totalTokenCount":0},"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`)
	registry, _ = newVisionTestRegistry(search.ProviderVertex, transport)
	got, err = registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	if err != nil {
		t.Fatalf("GenerateVision() with null required usage count error = %v", err)
	}
	if got.UsageKnown || got.Usage != (VisionUsage{}) {
		t.Fatalf("null required usage count was treated as known: %#v", got)
	}

	transport = newVisionTestTransport(`{"modelVersion":"bad\nversion","responseId":"bad\u0000id","candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`)
	registry, _ = newVisionTestRegistry(search.ProviderVertex, transport)
	got, err = registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	if err != nil {
		t.Fatalf("GenerateVision() with omitted metadata error = %v", err)
	}
	if got.ModelVersion != "" || got.ResponseID != "" {
		t.Fatalf("unsafe model metadata was retained: %#v", got)
	}
}

func TestGenerateVisionErrorsDoNotRevealProviderOrRequestData(t *testing.T) {
	marker := "private-response-marker"
	transport := newVisionTestTransport(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"` + marker + `"}]}}]}`)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	input := validVisionTestRequest(t)
	input.Instructions = "private-instruction-marker"
	_, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input)
	if err == nil {
		t.Fatal("GenerateVision() accepted invalid provider JSON output")
	}
	for _, secret := range []string{marker, "private-instruction-marker", "cached-vision-token"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("GenerateVision() error disclosed %q: %v", secret, err)
		}
	}
	input.Image = []byte("private-image-marker")
	_, err = registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, input)
	assertVisionProviderErrorCode(t, err, "vision.request_invalid")
	if strings.Contains(err.Error(), "private-image-marker") {
		t.Fatalf("request validation error disclosed image bytes: %v", err)
	}
}

func TestGenerateVisionReusesCachedOAuthTokenAcrossCalls(t *testing.T) {
	transport := newVisionTestTransport(`{"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"{}"}]}}]}`)
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	for range 2 {
		if _, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t)); err != nil {
			t.Fatalf("GenerateVision() error = %v", err)
		}
	}
	if len(transport.requests) != 2 {
		t.Fatalf("cached token path made %d HTTP requests, want two Vertex requests and no token request", len(transport.requests))
	}
	for _, request := range transport.requests {
		if request.Authorization != "Bearer cached-vision-token" || strings.Contains(request.URL, "oauth2.googleapis.com") {
			t.Fatalf("cached OAuth token was not reused: %#v", request)
		}
	}
}

func TestGenerateVisionPreservesTransportErrorClassificationWithoutBody(t *testing.T) {
	transport := newVisionTestTransport("provider-secret-body")
	transport.statusCode = http.StatusForbidden
	registry, _ := newVisionTestRegistry(search.ProviderVertex, transport)
	got, err := registry.GenerateVision(context.Background(), "vertex-test", visionTestDigest, validVisionTestRequest(t))
	assertVisionProviderErrorCode(t, err, "provider.authentication")
	if got.UsageKnown || len(got.Components) != 0 || got.Usage != (VisionUsage{}) {
		t.Fatalf("network error returned response metadata: %#v", got)
	}
	if strings.Contains(err.Error(), "provider-secret-body") {
		t.Fatalf("transport error disclosed response body: %v", err)
	}
}

func validVisionTestRequest(t *testing.T) VisionRequest {
	t.Helper()
	return VisionRequest{
		ModelID: "gemini-3.8-flash", Instructions: "Describe visible details.",
		ResponseSchema: json.RawMessage(`{"type":"object"}`), MediaType: "image/jpeg",
		Image: visionTestJPEG(t, 4, 3),
	}
}

func visionTestJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			canvas.Set(x, y, color.RGBA{R: uint8(x * 20), G: uint8(y * 20), B: 90, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, canvas, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("encode test JPEG: %v", err)
	}
	return encoded.Bytes()
}

func visionTestEnvelope(t *testing.T, parts []any) string {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"modelVersion": "safe-model", "responseId": "response-safe",
		"usageMetadata": map[string]any{"promptTokenCount": 12, "totalTokenCount": 12},
		"candidates": []any{map[string]any{
			"finishReason": "STOP", "content": map[string]any{"parts": parts},
		}},
	})
	if err != nil {
		t.Fatalf("encode test response: %v", err)
	}
	return string(encoded)
}

func installVisionTestSigningKey(t *testing.T, adapter *vertexAdapter) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate test Vertex signing key: %v", err)
	}
	adapter.credential.ClientEmail = "gallery@example-project.iam.gserviceaccount.com"
	adapter.credential.PrivateKeyID = "vision-test-key"
	adapter.credential.PrivateKey = key
}

func visionTestHTTPResponse(request *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(body)), Request: request,
	}
}

func newVisionTestRegistry(kind search.ProviderKind, transport *visionTestTransport) (*Registry, *vertexAdapter) {
	now := time.Unix(1_800_000_000, 0).UTC()
	adapter := &vertexAdapter{
		client:     &http.Client{Transport: transport},
		credential: vertexCredential{ProjectID: "example-project"},
		token:      "cached-vision-token", tokenUntil: now.Add(time.Hour), now: func() time.Time { return now },
	}
	config := ProviderConfig{
		Key: "vertex-test", Kind: kind, DisplayName: "Vertex test", Location: "global",
		MaxImageBytes: 8 << 20, configDigest: visionTestDigest,
	}
	return &Registry{providers: map[string]providerRuntime{
		config.Key: {config: config, adapter: adapter},
	}}, adapter
}

func newVisionTestTransport(body string) *visionTestTransport {
	return &visionTestTransport{statusCode: http.StatusOK, responseBody: body}
}

type visionTestTransport struct {
	statusCode   int
	responseBody string
	roundTrip    func(*http.Request) (*http.Response, error)
	requests     []visionCapturedRequest
}

type visionCapturedRequest struct {
	Method        string
	URL           string
	Authorization string
	Body          []byte
}

func (transport *visionTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var body []byte
	if request.Body != nil {
		var err error
		body, err = io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		_ = request.Body.Close()
	}
	transport.requests = append(transport.requests, visionCapturedRequest{
		Method: request.Method, URL: request.URL.String(),
		Authorization: request.Header.Get("Authorization"), Body: body,
	})
	if transport.roundTrip != nil {
		return transport.roundTrip(request)
	}
	return visionTestHTTPResponse(request, transport.statusCode, transport.responseBody), nil
}

func assertVisionProviderErrorCode(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s", want)
	}
	var providerError *ProviderError
	if !errors.As(err, &providerError) || providerError.Code != want {
		t.Fatalf("error = %v, want ProviderError code %q", err, want)
	}
}
