package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestOpenAIMultimodalRegistryWireAndNativeDimension(t *testing.T) {
	t.Parallel()
	textVector := testVector(768, 3, 4)
	imageVector := testVector(768, 5, 12)
	contrastVector := testVector(768, 8, 15)
	userImage := []byte("synthetic-webp-payload")
	manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
	spaceConfig := &manifest.Providers[0].Spaces[0]
	spaceConfig.Dimension = 128
	spaceConfig.NativeDimension = 768
	spaceConfig.QueryInstruction = "  Find images related to  "
	setOpenAIMultimodalCanaries(t, spaceConfig, textVector, imageVector)
	prefix := "Find images related to"
	expectedQuery := prefix + " field notes"
	userURL := "data:image/webp;base64," + base64.StdEncoding.EncodeToString(userImage)
	contrastImage, err := contrastAttestationImagePNG()
	if err != nil {
		t.Fatalf("generate contrast attestation image: %v", err)
	}

	var mutex sync.Mutex
	seenTexts := make([]string, 0, 2)
	seenImageURLs := make([]string, 0, 3)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.Method == http.MethodGet && request.URL.Path == "/v1/models" {
			_, _ = fmt.Fprint(writer, `{"data":[{"id":"test-model","meta":{"n_embd":512}},{"id":"other-model"}]}`)
			return
		}
		if request.Method != http.MethodPost || request.URL.Path != "/v1/embeddings" {
			http.NotFound(writer, request)
			return
		}
		payload := decodeOpenAIMultimodalTestRequest(t, request)
		if payload.Model != "test-model" || payload.EncodingFormat != "float" || payload.CachePrompt ||
			len(payload.Input) != 1 || len(payload.Input[0].Content) != 1 {
			t.Errorf("embedding request fields = %+v", payload)
			http.Error(writer, "invalid request", http.StatusBadRequest)
			return
		}
		content := payload.Input[0].Content[0]
		var vector []float32
		includeModel := false
		switch content.Type {
		case "text":
			if content.Text == "" || content.ImageURL != nil {
				t.Errorf("text input content = %+v", content)
				http.Error(writer, "invalid text input", http.StatusBadRequest)
				return
			}
			mutex.Lock()
			seenTexts = append(seenTexts, content.Text)
			mutex.Unlock()
			if content.Text != prefix+" "+spaceConfig.AttestationText && content.Text != expectedQuery {
				t.Errorf("text input = %q, want attestation prefix or %q", content.Text, expectedQuery)
				http.Error(writer, "invalid text prefix", http.StatusBadRequest)
				return
			}
			vector = textVector
			includeModel = content.Text == expectedQuery
		case "image_url":
			if content.Text != "" || content.ImageURL == nil {
				t.Errorf("image input content = %+v", content)
				http.Error(writer, "invalid image input", http.StatusBadRequest)
				return
			}
			mutex.Lock()
			seenImageURLs = append(seenImageURLs, content.ImageURL.URL)
			mutex.Unlock()
			imageBytes, mediaType, decodeErr := decodeOpenAIMultimodalDataURL(content.ImageURL.URL)
			if decodeErr != nil {
				t.Errorf("decode image URL: %v", decodeErr)
				http.Error(writer, "invalid image URL", http.StatusBadRequest)
				return
			}
			switch {
			case bytes.Equal(imageBytes, attestationImagePNG()):
				if mediaType != "image/png" {
					t.Errorf("first canary media type = %q", mediaType)
				}
				vector = imageVector
			case bytes.Equal(imageBytes, contrastImage):
				if mediaType != "image/png" {
					t.Errorf("contrast canary media type = %q", mediaType)
				}
				vector = contrastVector
			case content.ImageURL.URL == userURL:
				vector = imageVector
			default:
				t.Errorf("unexpected image URL %q", content.ImageURL.URL)
				http.Error(writer, "unexpected image", http.StatusBadRequest)
				return
			}
		default:
			t.Errorf("input type = %q, want text or image_url", content.Type)
			http.Error(writer, "invalid input type", http.StatusBadRequest)
			return
		}
		response := map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vector}}}
		if includeModel {
			response["model"] = "test-model"
		}
		_ = json.NewEncoder(writer).Encode(response)
	}))
	defer server.Close()
	manifest.Providers[0].Endpoint = server.URL

	registry, space := testRegistryAndSpace(t, manifest)
	probe := registry.Probe(context.Background(), space)
	if !probe.Healthy || probe.Code != "ok" || probe.Dimension != 768 {
		t.Fatalf("Probe() = %+v, want configured native dimension 768 despite n_embd=512", probe)
	}
	textResult, err := registry.EmbedText(context.Background(), space, "field notes")
	if err != nil {
		t.Fatalf("EmbedText() error = %v", err)
	}
	imageResult, err := registry.EmbedImage(context.Background(), space, "image/webp", userImage)
	if err != nil {
		t.Fatalf("EmbedImage() error = %v", err)
	}
	if len(textResult) != 128 || len(imageResult) != 128 || !unitVector(textResult) || !unitVector(imageResult) {
		t.Fatalf("normalized result dimensions/norms = %d/%d, %t/%t",
			len(textResult), len(imageResult), unitVector(textResult), unitVector(imageResult))
	}
	mutex.Lock()
	defer mutex.Unlock()
	if len(seenTexts) != 2 || seenTexts[0] != prefix+" "+spaceConfig.AttestationText || seenTexts[1] != expectedQuery {
		t.Fatalf("text inputs = %#v", seenTexts)
	}
	if len(seenImageURLs) != 3 || seenImageURLs[0] == seenImageURLs[1] || seenImageURLs[2] != userURL {
		t.Fatalf("image URLs = %#v, want two distinct canaries then approved media URL", seenImageURLs)
	}
}

func TestOpenAIMultimodalProbeRejectsMalformedMissingAndDuplicateModels(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{"data":`},
		{name: "missing", body: `{"data":[{"id":"other-model"}]}`},
		{name: "duplicate", body: `{"data":[{"id":"test-model"},{"id":"test-model"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(writer, test.body)
			}))
			defer server.Close()
			adapter := &openAIMultimodalAdapter{client: newProviderHTTPClient(0)}
			_, err := adapter.probe(context.Background(), ProviderConfig{Endpoint: server.URL},
				SpaceConfig{ModelID: "test-model", NativeDimension: 768})
			if err == nil {
				t.Fatal("probe accepted malformed, missing, or duplicate configured model")
			}
		})
	}
}

func TestOpenAIMultimodalEmbedRejectsInvalidResponseShapes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		body string
	}{
		{name: "optional model mismatch", body: `{"model":"other-model","data":[{"index":0,"embedding":[1,0]}]}`},
		{name: "no singleton result", body: `{"data":[]}`},
		{name: "multiple results", body: `{"data":[{"index":0,"embedding":[1,0]},{"index":1,"embedding":[1,0]}]}`},
		{name: "nonzero index", body: `{"data":[{"index":1,"embedding":[1,0]}]}`},
		{name: "missing index", body: `{"data":[{"embedding":[1,0]}]}`},
		{name: "null index", body: `{"data":[{"index":null,"embedding":[1,0]}]}`},
		{name: "empty vector", body: `{"data":[{"index":0,"embedding":[]}]}`},
		{name: "nested vector", body: `{"data":[{"index":0,"embedding":[[1,0]]}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(writer, test.body)
			}))
			defer server.Close()
			adapter := &openAIMultimodalAdapter{client: newProviderHTTPClient(0)}
			_, err := adapter.embedText(context.Background(), ProviderConfig{Endpoint: server.URL},
				SpaceConfig{ModelID: "test-model"}, "flower")
			if err == nil {
				t.Fatal("embed accepted an invalid optional model, result count/index, or vector shape")
			}
		})
	}
}

func TestOpenAIMultimodalRegistryRejectsWrongVectorLength(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/embeddings" {
			http.NotFound(writer, request)
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"data": []any{map[string]any{"index": 0, "embedding": testVector(127, 3, 4)}},
		})
	}))
	defer server.Close()
	manifest := testManifest(server.URL, search.ProviderOpenAIMultimodal)
	registry, space := testRegistryAndSpace(t, manifest)
	_, err := registry.EmbedText(context.Background(), space, "flower")
	var providerError *ProviderError
	if !errors.As(err, &providerError) || providerError.Code != "provider.dimension_mismatch" {
		t.Fatalf("EmbedText() error = %v, want provider.dimension_mismatch", err)
	}
}

func TestOpenAIMultimodalCanaryRejectsIgnoredImageInput(t *testing.T) {
	t.Parallel()
	textVector := testVector(128, 3, 4)
	imageVector := testVector(128, 5, 12)
	manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
	setOpenAIMultimodalCanaries(t, &manifest.Providers[0].Spaces[0], textVector, imageVector)
	var mutex sync.Mutex
	imageURLs := make([]string, 0, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		if request.Method == http.MethodGet && request.URL.Path == "/v1/models" {
			_, _ = fmt.Fprint(writer, `{"data":[{"id":"test-model"}]}`)
			return
		}
		if request.URL.Path != "/v1/embeddings" {
			http.NotFound(writer, request)
			return
		}
		payload := decodeOpenAIMultimodalTestRequest(t, request)
		content := payload.Input[0].Content[0]
		vector := textVector
		if content.Type == "image_url" && content.ImageURL != nil {
			mutex.Lock()
			imageURLs = append(imageURLs, content.ImageURL.URL)
			mutex.Unlock()
			// Simulate a server that accepts images in its schema but ignores their
			// content, returning one constant visual canary vector.
			vector = imageVector
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"data": []any{map[string]any{"index": 0, "embedding": vector}},
		})
	}))
	defer server.Close()
	manifest.Providers[0].Endpoint = server.URL
	registry, space := testRegistryAndSpace(t, manifest)
	probe := registry.Probe(context.Background(), space)
	mutex.Lock()
	gotImageURLs := append([]string(nil), imageURLs...)
	mutex.Unlock()
	if probe.Healthy || probe.Code != "provider.capability_mismatch" ||
		len(gotImageURLs) != 2 || gotImageURLs[0] == gotImageURLs[1] {
		t.Fatalf("Probe() = %+v, image URLs = %#v; want capability mismatch for distinct images", probe, gotImageURLs)
	}
}

func TestOpenAIMultimodalRuntimeCredentialBearerAndOptionalKey(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		secret []byte
	}{
		{name: "bearer", secret: []byte(strings.Repeat("k", minimumBearerSecretBytes))},
		{name: "operator service key", secret: []byte("local-key")},
		{name: "empty optional bearer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			secret := append([]byte(nil), test.secret...)
			expectedAuthorization := ""
			if len(secret) > 0 {
				expectedAuthorization = "Bearer " + string(secret)
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != expectedAuthorization {
					http.Error(writer, "unexpected authorization", http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(writer).Encode(map[string]any{
					"data": []any{map[string]any{"index": 0, "embedding": testVector(128, 3, 4)}},
				})
			}))
			defer server.Close()
			manifest := testManifest(server.URL, search.ProviderOpenAIMultimodal)
			credential := ProviderCredential{ProviderKey: manifest.Providers[0].Key,
				Kind: search.ProviderOpenAIMultimodal, Bearer: secret}
			registry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{credential})
			if err != nil {
				t.Fatalf("NewRegistryWithCredentials() error = %v", err)
			}
			if len(secret) > 0 && !allZero(secret) {
				t.Fatal("NewRegistryWithCredentials() did not wipe bearer source buffer")
			}
			space := testSpaceForRegistry(t, registry, manifest)
			if _, err := registry.EmbedText(context.Background(), space, "flower"); err != nil {
				t.Fatalf("EmbedText() error = %v", err)
			}
		})
	}
}

func setOpenAIMultimodalCanaries(t *testing.T, space *SpaceConfig, textVector, imageVector []float32) {
	t.Helper()
	text, err := normalizeProviderVector(textVector, *space)
	if err != nil {
		t.Fatalf("normalize text canary: %v", err)
	}
	image, err := normalizeProviderVector(imageVector, *space)
	if err != nil {
		t.Fatalf("normalize image canary: %v", err)
	}
	space.AttestationSHA256 = vectorFingerprint(text)
	space.AttestationImageSHA256 = vectorFingerprint(image)
}

func decodeOpenAIMultimodalTestRequest(t *testing.T, request *http.Request) openAIMultimodalEmbeddingRequest {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(request.Body).Decode(&raw); err != nil {
		t.Errorf("decode request object: %v", err)
		return openAIMultimodalEmbeddingRequest{}
	}
	if len(raw) != 4 || len(raw["model"]) == 0 || len(raw["encoding_format"]) == 0 ||
		len(raw["cache_prompt"]) == 0 || string(raw["cache_prompt"]) != "false" || len(raw["input"]) == 0 {
		t.Errorf("request fields = %#v, want model/encoding_format/cache_prompt:false/input only", raw)
	}
	var inputs []map[string]json.RawMessage
	if err := json.Unmarshal(raw["input"], &inputs); err != nil || len(inputs) != 1 {
		t.Errorf("input = %s, want one input object", raw["input"])
	} else {
		var contents []map[string]json.RawMessage
		if err := json.Unmarshal(inputs[0]["content"], &contents); err != nil || len(contents) != 1 {
			t.Errorf("content = %s, want one content object", inputs[0]["content"])
		} else {
			var contentType string
			if err := json.Unmarshal(contents[0]["type"], &contentType); err != nil {
				t.Errorf("content type = %s: %v", contents[0]["type"], err)
			}
			switch contentType {
			case "text":
				if len(contents[0]) != 2 || len(contents[0]["text"]) == 0 || len(contents[0]["image_url"]) != 0 {
					t.Errorf("text content object = %#v, want type and text only", contents[0])
				}
			case "image_url":
				if len(contents[0]) != 2 || len(contents[0]["image_url"]) == 0 || len(contents[0]["text"]) != 0 {
					t.Errorf("image content object = %#v, want type and image_url only", contents[0])
				}
			default:
				t.Errorf("content type = %q, want text or image_url", contentType)
			}
		}
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Errorf("marshal request object: %v", err)
		return openAIMultimodalEmbeddingRequest{}
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	var payload openAIMultimodalEmbeddingRequest
	if err := decoder.Decode(&payload); err != nil {
		t.Errorf("decode strict request shape: %v", err)
	}
	return payload
}

func decodeOpenAIMultimodalDataURL(value string) ([]byte, string, error) {
	if !strings.HasPrefix(value, "data:") {
		return nil, "", fmt.Errorf("data URL scheme is missing")
	}
	parts := strings.SplitN(strings.TrimPrefix(value, "data:"), ";base64,", 2)
	if len(parts) != 2 {
		return nil, "", fmt.Errorf("data URL base64 separator is missing")
	}
	decoded, err := base64.StdEncoding.DecodeString(parts[1])
	return decoded, parts[0], err
}
