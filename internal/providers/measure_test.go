package providers

import (
	"bytes"
	"context"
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

func TestMeasureFindsOutWhatAModelReturns(t *testing.T) {
	t.Parallel()
	counts := &observationRequestCounts{}
	server := newObservationTestServer(t, observationStable, "secret", counts,
		testVector(128, 3, 4), testVector(128, 5, 12), testVector(128, 8, 15))
	defer server.Close()
	config := ProviderConfig{
		Key: "custom", Kind: search.ProviderOpenAIMultimodal, DisplayName: "Custom", Endpoint: server.URL,
		Spaces: []SpaceConfig{{ModelID: "test-model"}},
	}
	space, err := Measure(context.Background(), config, []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if space.Dimension != 128 || space.NativeDimension != 128 || space.DisplayName != "test-model" ||
		space.ModelRevision != "unversioned" || space.AdapterContract != "carlina-openai-multimodal-v1" ||
		space.InputRecipeKey != "catalogue" || space.InputFormatKey != "jpeg" ||
		space.AttestationText != "Carlina Gallery provider attestation v1" ||
		space.AttestationSHA256 != simpleObservationFingerprint(3, 4, 5) ||
		space.AttestationImageSHA256 != simpleObservationFingerprint(5, 12, 13) {
		t.Fatalf("measured space = %+v", space)
	}
	assertObservationRequestCounts(t, counts, 2, 3)

	config.Spaces = []SpaceConfig{space}
	if _, err := config.Normalize(); err != nil {
		t.Fatalf("the measured space cannot be saved: %v", err)
	}
}

func TestMeasureNamesWhatIsWrongWithoutRepeatingTheAnswer(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		mode        observationTestMode
		text, image int
		want        string
	}{
		{observationMalformedModels, 0, 0, "provider.response_invalid"},
		{observationRemoteError, 0, 0, "provider.remote_error"},
		{observationIgnoredImage, 2, 3, "provider.capability_mismatch"},
		{observationRefusedImage, 1, 1, "provider.capability_mismatch"},
		{observationUnstableSecondText, 2, 1, "provider.unstable_answers"},
		{observationUnstableSecondImage, 2, 2, "provider.unstable_answers"},
	} {
		t.Run(string(test.mode), func(t *testing.T) {
			t.Parallel()
			counts := &observationRequestCounts{}
			server := newObservationTestServer(t, test.mode, "secret", counts,
				testVector(128, 3, 4), testVector(128, 5, 12), testVector(128, 8, 15))
			defer server.Close()
			_, err := Measure(context.Background(), testProvider(server.URL, search.ProviderOpenAIMultimodal), []byte("secret"))
			if ErrorCode(err) != test.want || strings.Contains(err.Error(), "provider-body-marker") {
				t.Fatalf("error = %#v, want %s", err, test.want)
			}
			assertObservationRequestCounts(t, counts, test.text, test.image)
		})
	}
}

func TestMeasureListsTheModelsThatAServerHas(t *testing.T) {
	t.Parallel()
	names := make([]map[string]string, 0, 60)
	names = append(names, map[string]string{"id": "line\nbreak"}, map[string]string{"id": strings.Repeat("x", 201)})
	for index := range 58 {
		names = append(names, map[string]string{"id": fmt.Sprintf("model-%02d", index), "name": fmt.Sprintf("model-%02d", index)})
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(writer).Encode(map[string]any{"data": names, "models": names})
	}))
	defer server.Close()
	for _, kind := range []search.ProviderKind{search.ProviderOpenAIMultimodal, search.ProviderLlamaCPP} {
		_, err := Measure(context.Background(), testProvider(server.URL, kind), nil)
		var failed *ProviderError
		if !errors.As(err, &failed) || failed.Code != "provider.model_unavailable" ||
			len(failed.Models) != 50 || failed.Models[0] != "model-00" {
			t.Errorf("%s: %#v", kind, err)
		}
	}
}

func TestMeasureRefusesProvidersWithAKnownModel(t *testing.T) {
	t.Parallel()
	var failed *ProviderError
	if _, err := Measure(context.Background(), testProvider("http://127.0.0.1:1", search.ProviderOpenCLIP), nil); err == nil || errors.As(err, &failed) {
		t.Fatalf("a known model: %v", err)
	}
	config := testProvider("http://127.0.0.1:1", search.ProviderOpenAIMultimodal)
	config.Spaces = nil
	if _, err := Measure(context.Background(), config, nil); err == nil || errors.As(err, &failed) {
		t.Fatalf("no model: %v", err)
	}
}

type observationTestMode string

const (
	observationStable              observationTestMode = "stable"
	observationMalformedModels     observationTestMode = "malformed_models"
	observationIgnoredImage        observationTestMode = "ignored_image"
	observationUnstableSecondText  observationTestMode = "unstable_second_text"
	observationUnstableSecondImage observationTestMode = "unstable_second_image"
	observationRefusedImage        observationTestMode = "refused_image"
	observationRemoteError         observationTestMode = "remote_error"
)

type observationRequestCounts struct {
	mutex sync.Mutex
	paths map[string]int
	text  int
	image int
}

func (counts *observationRequestCounts) record(method, path string) {
	counts.mutex.Lock()
	defer counts.mutex.Unlock()
	if counts.paths == nil {
		counts.paths = make(map[string]int)
	}
	counts.paths[method+" "+path]++
}

func (counts *observationRequestCounts) recordEmbeddingKind(kind string) int {
	counts.mutex.Lock()
	defer counts.mutex.Unlock()
	switch kind {
	case "text":
		counts.text++
	case "image":
		counts.image++
	}
	if kind == "text" {
		return counts.text
	}
	return counts.image
}

func newObservationTestServer(t *testing.T, mode observationTestMode, bearer string,
	counts *observationRequestCounts, textVector, imageVector, contrastVector []float32,
) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		counts.record(request.Method, request.URL.Path)
		if got := request.Header.Get("Authorization"); got != "Bearer "+bearer {
			http.Error(writer, "authorization mismatch", http.StatusUnauthorized)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		if request.Method == http.MethodGet && request.URL.Path == "/v1/models" {
			switch mode {
			case observationMalformedModels:
				_, _ = fmt.Fprint(writer, `{"data":`)
			case observationRemoteError:
				writer.WriteHeader(http.StatusInternalServerError)
				_, _ = fmt.Fprintf(writer, "provider-body-marker %s", bearer)
			default:
				_, _ = fmt.Fprint(writer, `{"data":[{"id":"test-model","meta":{"n_embd":512}}]}`)
			}
			return
		}
		if request.Method != http.MethodPost || request.URL.Path != "/v1/embeddings" {
			http.NotFound(writer, request)
			return
		}
		payload := decodeOpenAIMultimodalTestRequest(t, request)
		if len(payload.Input) != 1 || len(payload.Input[0].Content) != 1 {
			t.Errorf("observation request input = %+v", payload.Input)
			http.Error(writer, "bad embedding request", http.StatusBadRequest)
			return
		}
		content := payload.Input[0].Content[0]
		var vector []float32
		switch content.Type {
		case "text":
			textCall := counts.recordEmbeddingKind("text")
			if content.Text != "Carlina Gallery provider attestation v1" {
				t.Errorf("observation text = %q", content.Text)
				http.Error(writer, "unexpected text canary", http.StatusBadRequest)
				return
			}
			vector = textVector
			if mode == observationUnstableSecondText && textCall == 2 {
				vector = contrastVector
			}
		case "image_url":
			imageCall := counts.recordEmbeddingKind("image")
			if content.ImageURL == nil {
				t.Errorf("image input has no image_url: %+v", content)
				http.Error(writer, "missing image URL", http.StatusBadRequest)
				return
			}
			imageBytes, _, err := decodeOpenAIMultimodalDataURL(content.ImageURL.URL)
			if err != nil {
				t.Errorf("decode observation image URL: %v", err)
				http.Error(writer, "bad image URL", http.StatusBadRequest)
				return
			}
			contrastBytes, err := contrastAttestationImagePNG()
			if err != nil {
				t.Fatalf("create contrast canary: %v", err)
			}
			switch {
			case mode == observationRefusedImage:
				http.Error(writer, "provider-body-marker", http.StatusInternalServerError)
				return
			case mode == observationIgnoredImage:
				vector = imageVector
			case bytes.Equal(imageBytes, contrastBytes):
				vector = contrastVector
			case mode == observationUnstableSecondImage && imageCall == 2:
				vector = contrastVector
			default:
				vector = imageVector
			}
		default:
			t.Errorf("observation input type = %q", content.Type)
			http.Error(writer, "unsupported input", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"model": "test-model",
			"data":  []any{map[string]any{"index": 0, "embedding": vector}},
		})
	}))
}

func assertObservationRequestCounts(t *testing.T, counts *observationRequestCounts, text, image int) {
	t.Helper()
	counts.mutex.Lock()
	defer counts.mutex.Unlock()
	wantPaths := 1
	if text+image > 0 {
		wantPaths = 2
	}
	if counts.paths["GET /v1/models"] != 1 || counts.paths["POST /v1/embeddings"] != text+image ||
		len(counts.paths) != wantPaths || counts.text != text || counts.image != image {
		t.Fatalf("observation request counts = paths:%v text:%d image:%d; want one model probe and %d text/%d image calls",
			counts.paths, counts.text, counts.image, text, image)
	}
}

func simpleObservationFingerprint(first, second, norm float32) string {
	vector := make([]float32, 128)
	vector[0], vector[1] = first/norm, second/norm
	return vectorFingerprint(vector)
}
