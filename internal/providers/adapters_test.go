package providers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestOpenCLIPRegistryProbeAndEmbeddings(t *testing.T) {
	t.Parallel()
	vector := testVector(128, 3, 4)
	var mutex sync.Mutex
	seenTypes := make([]string, 0, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/v1/models":
			_, _ = fmt.Fprint(writer, `{"models":[{"id":"test-model","revision":"sha256:test-revision","dimension":128}]}`)
		case "/v1/embeddings":
			var payload openCLIPEmbeddingRequest
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Input) != 1 {
				http.Error(writer, "bad request", http.StatusBadRequest)
				return
			}
			mutex.Lock()
			seenTypes = append(seenTypes, payload.Input[0].Type)
			mutex.Unlock()
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"model": "test-model", "revision": "sha256:test-revision", "dimension": 128,
				"data": []any{map[string]any{"index": 0, "embedding": vector}},
			})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	registry, space := testRegistryAndSpace(t, testProvider(server.URL, search.ProviderOpenCLIP), "")
	probe := registry.Probe(context.Background(), space)
	if !probe.Healthy || probe.Dimension != 128 || probe.Code != "ok" {
		t.Fatalf("Probe() = %+v", probe)
	}
	image, err := registry.EmbedImage(context.Background(), space, "image/jpeg", []byte("jpeg"))
	if err != nil {
		t.Fatalf("EmbedImage() error = %v", err)
	}
	textVector, err := registry.EmbedText(context.Background(), space, "a yellow flower")
	if err != nil {
		t.Fatalf("EmbedText() error = %v", err)
	}
	if !unitVector(image) || !unitVector(textVector) || math.Abs(float64(image[0])-0.6) > 0.0001 {
		t.Fatalf("vectors were not normalized: image[0]=%f", image[0])
	}
	mutex.Lock()
	defer mutex.Unlock()
	if strings.Join(seenTypes, ",") != "image,text" {
		t.Fatalf("input types = %v", seenTypes)
	}
}

func TestLlamaCPPRegistryUsesDynamicMediaMarkerAndLastPooling(t *testing.T) {
	t.Parallel()
	vector, otherPicture := testVector(128, 5, 12), testVector(128, 8, 15)
	contrast, err := contrastAttestationImagePNG()
	if err != nil {
		t.Fatal(err)
	}
	var mutex sync.Mutex
	seenPrompts := make([]string, 0, 2)
	propsCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/models":
			_, _ = fmt.Fprint(writer, `{"models":[{"name":"test-model","model":"test-model","capabilities":["multimodal"]}]}`)
		case "/v1/models":
			_, _ = fmt.Fprint(writer, `{"data":[{"id":"test-model","meta":{"n_embd":128,"n_ctx":4096}}]}`)
		case "/props":
			mutex.Lock()
			propsCalls++
			mutex.Unlock()
			_, _ = fmt.Fprint(writer, `{"media_marker":"<__media__>","build_info":"test","modalities":{"vision":true}}`)
		case "/embeddings":
			var payload llamaEmbeddingRequest
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Content) != 1 || payload.NormalizeMode != 2 || payload.CachePrompt {
				http.Error(writer, "bad request", http.StatusBadRequest)
				return
			}
			mutex.Lock()
			seenPrompts = append(seenPrompts, payload.Content[0].PromptString)
			mutex.Unlock()
			answer := vector
			if data := payload.Content[0].MultimodalData; len(data) == 1 && data[0] == base64.StdEncoding.EncodeToString(contrast) {
				answer = otherPicture
			}
			_ = json.NewEncoder(writer).Encode([]any{map[string]any{
				"index": 0, "embedding": [][]float32{answer},
			}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	config := testProvider(server.URL, search.ProviderLlamaCPP)
	config.Spaces[0].QueryInstruction = "Retrieve matching photos"
	config.Spaces[0].DocumentInstruction = "Represent this photo"
	config.Spaces[0].AttestationSHA256 = vectorFingerprint(normalizedTestVector(t, vector))
	config.Spaces[0].AttestationImageSHA256 = vectorFingerprint(normalizedTestVector(t, vector))
	registry, space := testRegistryAndSpace(t, config, "")
	if probe := registry.Probe(context.Background(), space); !probe.Healthy || probe.Dimension != 128 {
		t.Fatalf("Probe() = %+v", probe)
	}
	if _, err := registry.EmbedImage(context.Background(), space, "image/jpeg", []byte("jpeg")); err != nil {
		t.Fatalf("EmbedImage() error = %v", err)
	}
	if _, err := registry.EmbedText(context.Background(), space, "yellow flower"); err != nil {
		t.Fatalf("EmbedText() error = %v", err)
	}
	if secondProbe := registry.Probe(context.Background(), space); !secondProbe.Healthy || secondProbe.Dimension != 128 {
		t.Fatalf("second Probe() = %+v", secondProbe)
	}
	mutex.Lock()
	defer mutex.Unlock()
	if propsCalls != 2 || len(seenPrompts) != 8 || !strings.Contains(seenPrompts[0], "carlina test attestation") ||
		!strings.Contains(seenPrompts[1], "<__media__>") ||
		!strings.Contains(seenPrompts[1], "Represent this photo.") ||
		!strings.Contains(seenPrompts[2], "<__media__>") ||
		!strings.Contains(seenPrompts[3], "<__media__>") ||
		!strings.Contains(seenPrompts[4], "Retrieve matching photos.") ||
		!strings.Contains(seenPrompts[4], "yellow flower") ||
		!strings.Contains(seenPrompts[5], "carlina test attestation") ||
		!strings.Contains(seenPrompts[6], "<__media__>") ||
		!strings.Contains(seenPrompts[7], "<__media__>") {
		t.Fatalf("llama prompts = %#v", seenPrompts)
	}
}

// Some servers accept pictures and answer as if there were none.
func TestALlamaServerThatIgnoresPicturesIsRefused(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(writer, map[string]string{
			"/models":     `{"models":[{"name":"test-model","model":"test-model","capabilities":["multimodal"]}]}`,
			"/v1/models":  `{"data":[{"id":"test-model","meta":{"n_embd":128}}]}`,
			"/props":      `{"media_marker":"<__media__>","modalities":{"vision":true}}`,
			"/embeddings": `[{"index":0,"embedding":[[1` + strings.Repeat(",0", 127) + `]]}]`,
		}[request.URL.Path])
	}))
	defer server.Close()
	config := testProvider(server.URL, search.ProviderLlamaCPP)
	if _, err := Measure(context.Background(), config, nil); ErrorCode(err) != "provider.capability_mismatch" {
		t.Fatalf("Measure() = %v", err)
	}
}

func TestLlamaCPPRegistryProbeRejectsImageAttestationMismatch(t *testing.T) {
	t.Parallel()
	textVector := testVector(128, 3, 4)
	imageVector := testVector(128, 5, 12)
	var mutex sync.Mutex
	var sawImage bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/models":
			_, _ = fmt.Fprint(writer, `{"models":[{"name":"test-model","model":"test-model","capabilities":["multimodal"]}]}`)
		case "/v1/models":
			_, _ = fmt.Fprint(writer, `{"data":[{"id":"test-model","meta":{"n_embd":128}}]}`)
		case "/props":
			_, _ = fmt.Fprint(writer, `{"media_marker":"<__media__>","modalities":{"vision":true}}`)
		case "/embeddings":
			var payload llamaEmbeddingRequest
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Content) != 1 || payload.CachePrompt {
				http.Error(writer, "bad request", http.StatusBadRequest)
				return
			}
			vector := textVector
			if len(payload.Content[0].MultimodalData) == 1 {
				mutex.Lock()
				sawImage = true
				mutex.Unlock()
				vector = imageVector
			}
			_ = json.NewEncoder(writer).Encode([]any{map[string]any{
				"index": 0, "embedding": [][]float32{vector},
			}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	config := testProvider(server.URL, search.ProviderLlamaCPP)
	config.Spaces[0].AttestationSHA256 = vectorFingerprint(normalizedTestVector(t, textVector))
	config.Spaces[0].AttestationImageSHA256 = vectorFingerprint(normalizedTestVector(t, testVector(128, 8, 15)))
	registry, space := testRegistryAndSpace(t, config, "")
	probe := registry.Probe(context.Background(), space)
	mutex.Lock()
	imageWasSent := sawImage
	mutex.Unlock()
	if probe.Healthy || probe.Code != "provider.attestation_mismatch" || !imageWasSent {
		t.Fatalf("Probe() = %+v", probe)
	}
}

func TestLlamaEmbeddingRequestSerializesPromptCacheDisabled(t *testing.T) {
	t.Parallel()

	encoded, err := json.Marshal(llamaEmbeddingRequest{
		Content:       []llamaEmbeddingInput{{PromptString: "test"}},
		NormalizeMode: 2,
		CachePrompt:   false,
	})
	if err != nil {
		t.Fatalf("marshal llama embedding request: %v", err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &payload); err != nil {
		t.Fatalf("unmarshal llama embedding request: %v", err)
	}
	cachePrompt, present := payload["cache_prompt"]
	if !present || string(cachePrompt) != "false" {
		t.Fatalf("cache_prompt = %q, present=%t; want explicit false", cachePrompt, present)
	}
}

func TestVertexGeminiRequestsUseNestedEmbedContentConfig(t *testing.T) {
	t.Parallel()
	transport := &vertexEmbeddingTransport{}
	adapter := &vertexAdapter{
		client: &http.Client{Transport: transport},
		credential: vertexCredential{
			ProjectID: "example-project",
		},
		token: "test-token", tokenUntil: time.Now().Add(time.Hour), now: time.Now,
	}
	space := SpaceConfig{ModelID: "gemini-embedding-2", Dimension: 128}

	if _, err := adapter.embedText(context.Background(), ProviderConfig{}, space, "yellow flower"); err != nil {
		t.Fatalf("embedText() error = %v", err)
	}
	if _, err := adapter.embedImage(context.Background(), ProviderConfig{}, space,
		"image/png", []byte("image-bytes")); err != nil {
		t.Fatalf("embedImage() error = %v", err)
	}

	transport.mutex.Lock()
	defer transport.mutex.Unlock()
	if len(transport.payloads) != 2 {
		t.Fatalf("Vertex requests = %d, want 2", len(transport.payloads))
	}
	for index, payload := range transport.payloads {
		if _, exists := payload["outputDimensionality"]; exists {
			t.Fatalf("request %d sent deprecated top-level outputDimensionality", index)
		}
		config, ok := payload["embedContentConfig"].(map[string]any)
		if !ok || config["outputDimensionality"] != float64(128) || config["autoTruncate"] != false {
			t.Fatalf("request %d embedContentConfig = %#v, want dimension 128 and autoTruncate=false",
				index, config)
		}
	}
	firstParts := transport.payloads[0]["content"].(map[string]any)["parts"].([]any)
	if firstParts[0].(map[string]any)["text"] != "yellow flower" {
		t.Fatalf("text part = %#v, want original text", firstParts[0])
	}
	secondParts := transport.payloads[1]["content"].(map[string]any)["parts"].([]any)
	inlineData, ok := secondParts[0].(map[string]any)["inlineData"].(map[string]any)
	if !ok || inlineData["mimeType"] != "image/png" ||
		inlineData["data"] != base64.StdEncoding.EncodeToString([]byte("image-bytes")) {
		t.Fatalf("image part = %#v, want original PNG bytes", secondParts[0])
	}
}

func TestVertexGeminiRejectsTruncatedResponses(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name      string
		response  string
		wantError bool
	}{
		{name: "omitted", response: `{"embedding":{"values":[3,4]}}`},
		{name: "false", response: `{"embedding":{"values":[3,4]},"truncated":false}`},
		{name: "true", response: `{"embedding":{"values":[3,4]},"truncated":true}`, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			transport := &vertexEmbeddingTransport{response: test.response}
			adapter := &vertexAdapter{
				client: &http.Client{Transport: transport},
				credential: vertexCredential{
					ProjectID: "example-project",
				},
				token: "test-token", tokenUntil: time.Now().Add(time.Hour), now: time.Now,
			}
			_, err := adapter.embedText(context.Background(), ProviderConfig{},
				SpaceConfig{ModelID: "gemini-embedding-2", Dimension: 128}, "yellow flower")
			if !test.wantError {
				if err != nil {
					t.Fatalf("embedText() error = %v", err)
				}
				return
			}
			var providerError *ProviderError
			if !errors.As(err, &providerError) || providerError.Code != "provider.response_invalid" ||
				providerError.Retryable || !errors.Is(err, ErrProviderResponse) {
				t.Fatalf("embedText() error = %#v, want nonretryable invalid response", err)
			}
		})
	}
}

func TestRegistryClassifiesRemoteRateLimit(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "slow down", http.StatusTooManyRequests)
	}))
	defer server.Close()
	registry, space := testRegistryAndSpace(t, testProvider(server.URL, search.ProviderOpenCLIP), "")
	_, err := registry.EmbedText(context.Background(), space, "flower")
	providerError, ok := err.(*ProviderError)
	if !ok || providerError.Code != "provider.rate_limited" || !providerError.Retryable {
		t.Fatalf("EmbedText() error = %#v", err)
	}
}

func TestRegistryFencesProviderConfigurationBeforeAdapterCalls(t *testing.T) {
	t.Parallel()
	var mutex sync.Mutex
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		calls++
		mutex.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/v1/embeddings" {
			_ = json.NewEncoder(writer).Encode(map[string]any{
				"model": "test-model", "revision": "sha256:test-revision", "dimension": 128,
				"data": []any{map[string]any{"index": 0, "embedding": testVector(128, 3, 4)}},
			})
			return
		}
		http.NotFound(writer, request)
	}))
	defer server.Close()

	registry, space := testRegistryAndSpace(t, testProvider(server.URL, search.ProviderOpenCLIP), "")
	matchingDigest := space.ProviderConfigDigest
	for _, invalid := range []string{"", strings.Repeat("0", 64)} {
		space.ProviderConfigDigest = invalid
		for _, embed := range []func() error{
			func() error {
				_, err := registry.EmbedText(context.Background(), space, "flower")
				return err
			},
			func() error {
				_, err := registry.EmbedImage(context.Background(), space, "image/jpeg", []byte("jpeg"))
				return err
			},
		} {
			err := embed()
			var providerError *ProviderError
			if !errors.As(err, &providerError) || providerError.Code != "provider.config_mismatch" ||
				providerError.Retryable || !errors.Is(err, ErrProviderConfigMismatch) {
				t.Fatalf("embedding with provider digest %q error = %#v", invalid, err)
			}
		}
	}
	mutex.Lock()
	if calls != 0 {
		mutex.Unlock()
		t.Fatalf("adapter calls before matching digest = %d, want 0", calls)
	}
	mutex.Unlock()

	space.ProviderConfigDigest = matchingDigest
	if _, err := registry.EmbedText(context.Background(), space, "flower"); err != nil {
		t.Fatalf("EmbedText(matching digest) error = %v", err)
	}
	if _, err := registry.EmbedImage(context.Background(), space, "image/jpeg", []byte("jpeg")); err != nil {
		t.Fatalf("EmbedImage(matching digest) error = %v", err)
	}
	mutex.Lock()
	defer mutex.Unlock()
	if calls != 2 {
		t.Fatalf("adapter calls with matching digest = %d, want 2", calls)
	}
}

func TestAnotherKeyFencesTheProvider(t *testing.T) {
	t.Parallel()
	var keys [2]string
	for index := range keys {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		keys[index] = vertexServiceAccount(t, key)
	}
	var spread bytes.Buffer
	if err := json.Indent(&spread, []byte(keys[0]), "", "  "); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		kind                search.ProviderKind
		first, same, second string
	}{
		{search.ProviderOpenCLIP, "first-secret", "first-secret\n", "second-secret"},
		{search.ProviderLlamaCPP, "first-secret", " first-secret", "second-secret"},
		{search.ProviderOpenAIMultimodal, "first-secret", "first-secret", ""},
		{search.ProviderVertex, keys[0], spread.String(), keys[1]},
	} {
		t.Run(string(test.kind), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
			defer server.Close()
			config := testProvider(server.URL, test.kind)
			former, space := testRegistryAndSpace(t, config, test.first)
			if _, same := testRegistryAndSpace(t, config, test.same); same.ProviderConfigDigest != space.ProviderConfigDigest {
				t.Fatal("the same key in another form has another digest")
			}
			current, changed := testRegistryAndSpace(t, config, test.second)
			if changed.ProviderConfigDigest == space.ProviderConfigDigest {
				t.Fatal("another key has the same digest")
			}
			if _, err := former.EmbedText(context.Background(), changed, "flower"); !errors.Is(err, ErrProviderConfigMismatch) {
				t.Fatalf("a text with the former key: %v", err)
			}
			if _, err := current.EmbedImage(context.Background(), space, "image/jpeg", []byte("private")); !errors.Is(err, ErrProviderConfigMismatch) {
				t.Fatalf("work of the former key with the new one: %v", err)
			}
			if requests.Load() != 0 {
				t.Fatalf("%d requests were sent", requests.Load())
			}
			provider, spaces := current.Definitions(config.Key)
			document, err := json.Marshal([]any{provider, spaces})
			if err != nil || bytes.Contains(document, []byte("secret")) || bytes.Contains(document, []byte("PRIVATE KEY")) {
				t.Fatalf("definitions contain a key, or %v", err)
			}
		})
	}
}

func TestKeysThatCannotBeUsedAreRefusedWithoutRepeatingThem(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		kind search.ProviderKind
		key  string
	}{
		"two lines":           {search.ProviderOpenCLIP, "do-not-repeat\nsecond"},
		"too long":            {search.ProviderLlamaCPP, strings.Repeat("do-not-repeat", 400)},
		"no Google key":       {search.ProviderVertex, ""},
		"no JSON":             {search.ProviderVertex, "do-not-repeat"},
		"no service account":  {search.ProviderVertex, `{"private_key":"do-not-repeat"}`},
		"too long for Google": {search.ProviderVertex, strings.Repeat("do-not-repeat", 1400)},
	} {
		err := NewRegistry().Add(testProvider("http://127.0.0.1:18096", test.kind), []byte(test.key))
		if !errors.Is(err, ErrInvalidCredential) || strings.Contains(err.Error(), "do-not-repeat") {
			t.Errorf("%s: %v, want ErrInvalidCredential without the key", name, err)
		}
	}
}

func TestVertexCredentialIdentityBindsMetadataAndPublicKey(t *testing.T) {
	firstKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	base := vertexCredential{
		ProjectID: "example-project", ClientEmail: "gallery@example-project.iam.gserviceaccount.com",
		PrivateKeyID: "key-one", PrivateKey: firstKey,
	}
	identity := vertexCredentialIdentity(base)
	if identity != vertexCredentialIdentity(base) || !lowerSHA256Pattern.MatchString(identity) {
		t.Fatalf("Vertex credential identity is unstable or malformed: %q", identity)
	}
	variants := []vertexCredential{base, base, base, base}
	variants[0].ProjectID = "carlina-other"
	variants[1].ClientEmail = "other@example-project.iam.gserviceaccount.com"
	variants[2].PrivateKeyID = "key-two"
	variants[3].PrivateKey = secondKey
	for index, variant := range variants {
		if vertexCredentialIdentity(variant) == identity {
			t.Fatalf("Vertex credential identity ignored component %d", index)
		}
	}
}

func testRegistryAndSpace(t *testing.T, config ProviderConfig, key string) (*Registry, search.Space) {
	t.Helper()
	registry := NewRegistry()
	if err := registry.Add(config, []byte(key)); err != nil {
		t.Fatal(err)
	}
	provider, definitions := registry.Definitions(config.Key)
	definition := definitions[0]
	return registry, search.Space{
		ProviderKey: provider.Key, ProviderKind: provider.Kind,
		ProviderConfigDigest: provider.ConfigDigest,
		Key:                  definition.Key, Version: definition.Version, DisplayName: definition.DisplayName,
		ModelID: definition.ModelID, ModelRevision: definition.ModelRevision,
		Dimension: definition.Dimension, NativeDimension: definition.NativeDimension,
		AdapterContract: definition.AdapterContract, PreprocessingDigest: definition.PreprocessingDigest,
		InputRecipeKey: definition.InputRecipeKey, InputFormatKey: definition.InputFormatKey,
		QueryInstruction: definition.QueryInstruction, DocumentInstruction: definition.DocumentInstruction,
		DefinitionDigest: definition.DefinitionDigest,
	}
}

func vertexServiceAccount(t *testing.T, key *rsa.PrivateKey) string {
	t.Helper()
	privateKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	document, err := json.Marshal(vertexCredentialFile{
		Type: "service_account", ProjectID: "example-project", PrivateKeyID: "key-one",
		PrivateKey:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey})),
		ClientEmail: "gallery@example-project.iam.gserviceaccount.com", TokenURI: googleTokenURI,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(document)
}

type vertexEmbeddingTransport struct {
	mutex    sync.Mutex
	payloads []map[string]any
	response string
}

func (transport *vertexEmbeddingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var payload map[string]any
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
		return nil, err
	}
	transport.mutex.Lock()
	transport.payloads = append(transport.payloads, payload)
	transport.mutex.Unlock()
	response := transport.response
	if response == "" {
		response = `{"embedding":{"values":[3,4]}}`
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(response)),
		Request:    request,
	}, nil
}

func normalizedTestVector(t *testing.T, vector []float32) []float32 {
	t.Helper()
	normalized, err := normalizeProviderVector(vector, SpaceConfig{Dimension: len(vector), NativeDimension: len(vector)})
	if err != nil {
		t.Fatalf("normalizeProviderVector() error = %v", err)
	}
	return normalized
}

func TestVectorFingerprintIsStable(t *testing.T) {
	t.Parallel()
	const want = "e567cd55241bdee33dc27a66786fe0b5f62c40a7889d7d3ce66052b7465316d2"
	if got := vectorFingerprint([]float32{0.6, -0.8}); got != want {
		t.Fatalf("vectorFingerprint() = %q, want %q", got, want)
	}
}

func TestAttestationImagePNGIsFixed(t *testing.T) {
	t.Parallel()
	first, second := attestationImagePNG(), attestationImagePNG()
	if !bytes.Equal(first, second) {
		t.Fatal("attestation image encoding is not deterministic")
	}
	decoded, _, err := image.Decode(bytes.NewReader(first))
	if err != nil {
		t.Fatalf("decode attestation image: %v", err)
	}
	if decoded.Bounds().Dx() != 224 || decoded.Bounds().Dy() != 224 {
		t.Fatalf("attestation image bounds = %v, want 224x224", decoded.Bounds())
	}
	red, green, blue, alpha := decoded.At(223, 223).RGBA()
	if red>>8 != 0 || green>>8 != 188 || blue>>8 != 212 || alpha>>8 != 255 {
		t.Fatalf("attestation image final pixel = (%d,%d,%d,%d), want (0,188,212,255)",
			red>>8, green>>8, blue>>8, alpha>>8)
	}
}

func testVector(dimension int, first, second float32) []float32 {
	vector := make([]float32, dimension)
	vector[0], vector[1] = first, second
	return vector
}

func unitVector(vector []float32) bool {
	var squared float64
	for _, value := range vector {
		squared += float64(value) * float64(value)
	}
	return math.Abs(math.Sqrt(squared)-1) < 0.0001
}

// llama-server makes a new marker for pictures every time it starts.
func TestLlamaCPPAsksForTheMarkerAgainAfterARestart(t *testing.T) {
	t.Parallel()
	var mutex sync.Mutex
	marker, pictures := "<__media_first__>", 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		writer.Header().Set("Content-Type", "application/json")
		if request.URL.Path == "/props" {
			_ = json.NewEncoder(writer).Encode(map[string]any{"media_marker": marker, "modalities": map[string]bool{"vision": true}})
			return
		}
		var payload llamaEmbeddingRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Content) != 1 {
			http.Error(writer, "bad request", http.StatusBadRequest)
			return
		}
		pictures++
		if !strings.Contains(payload.Content[0].PromptString, marker) {
			http.Error(writer, `{"error":{"code":500,"message":"Failed to tokenize prompt"}}`, http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(writer).Encode([]any{map[string]any{"index": 0, "embedding": [][]float32{testVector(128, 3, 4)}}})
	}))
	defer server.Close()
	registry, space := testRegistryAndSpace(t, testProvider(server.URL, search.ProviderLlamaCPP), "")
	embed := func() error {
		_, err := registry.EmbedImage(context.Background(), space, "image/jpeg", []byte("jpeg"))
		return err
	}
	if err := embed(); err != nil {
		t.Fatal(err)
	}
	mutex.Lock()
	marker, pictures = "<__media_second__>", 0
	mutex.Unlock()
	if err := embed(); err != nil || pictures != 2 {
		t.Fatalf("after a restart: %d requests, %v", pictures, err)
	}
}
