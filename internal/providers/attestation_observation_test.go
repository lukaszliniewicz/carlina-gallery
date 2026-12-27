package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestObserveAttestationOpenAIMultimodalReturnsNormalizedStableCanaries(t *testing.T) {
	t.Parallel()
	textVector := testVector(128, 3, 4)
	imageVector := testVector(128, 5, 12)
	contrastVector := testVector(128, 8, 15)
	imageFingerprint := simpleObservationFingerprint(5, 12, 13)
	contrastFingerprint := simpleObservationFingerprint(8, 15, 17)
	if imageFingerprint == contrastFingerprint {
		t.Fatal("observation test images must produce distinct canary vectors")
	}
	secret := []byte(strings.Repeat("s", minimumBearerSecretBytes))
	counts := &observationRequestCounts{}
	server := newObservationTestServer(t, observationStable, string(secret), counts,
		textVector, imageVector, contrastVector)
	defer server.Close()

	config := testManifest(server.URL, search.ProviderOpenAIMultimodal).Providers[0]
	observed, err := ObserveAttestation(context.Background(), config, secret)
	if err != nil {
		t.Fatalf("ObserveAttestation() error = %v", err)
	}
	if !allZero(secret) {
		t.Fatal("ObserveAttestation() did not wipe credential bytes on success")
	}
	if observed.AttestationText != "Carlina Gallery provider attestation v1" ||
		observed.Dimension != config.Spaces[0].Dimension ||
		observed.NativeDimension != config.Spaces[0].NativeDimension {
		t.Fatalf("observed space identity/attestation = %+v", observed)
	}
	expectedText := simpleObservationFingerprint(3, 4, 5)
	expectedImage := imageFingerprint
	if observed.AttestationSHA256 != expectedText || observed.AttestationImageSHA256 != expectedImage {
		t.Fatalf("observed fingerprints = %q/%q, want %q/%q",
			observed.AttestationSHA256, observed.AttestationImageSHA256, expectedText, expectedImage)
	}
	assertObservationRequestCounts(t, counts, 2, 3)
}

func TestObserveAttestationFailsSafelyAndWipesCredentialOnEveryProviderFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		mode  observationTestMode
		text  int
		image int
	}{
		{name: "malformed model response", mode: observationMalformedModels, text: 0, image: 0},
		{name: "ignored image input", mode: observationIgnoredImage, text: 2, image: 3},
		{name: "unstable second text", mode: observationUnstableSecondText, text: 2, image: 1},
		{name: "unstable repeated image", mode: observationUnstableSecondImage, text: 2, image: 2},
		{name: "provider error body is redacted", mode: observationRemoteError, text: 0, image: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			secretValue := strings.Repeat("k", minimumBearerSecretBytes)
			secret := []byte(secretValue)
			counts := &observationRequestCounts{}
			server := newObservationTestServer(t, test.mode, string(secret), counts,
				testVector(128, 3, 4), testVector(128, 5, 12), testVector(128, 8, 15))
			defer server.Close()

			config := testManifest(server.URL, search.ProviderOpenAIMultimodal).Providers[0]
			_, err := ObserveAttestation(context.Background(), config, secret)
			if err == nil {
				t.Fatal("ObserveAttestation() accepted a malformed, unstable, or unsupported provider response")
			}
			if strings.Contains(err.Error(), secretValue) || strings.Contains(err.Error(), "provider-body-marker") {
				t.Fatalf("ObserveAttestation() leaked credential or provider response body: %v", err)
			}
			if !allZero(secret) {
				t.Fatal("ObserveAttestation() did not wipe credential bytes after provider failure")
			}
			assertObservationRequestCounts(t, counts, test.text, test.image)
		})
	}
}

func TestObserveAttestationRejectsUnsupportedKindAndMissingSpaceBeforeNetwork(t *testing.T) {
	t.Parallel()
	var requests int
	var mutex sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		mutex.Lock()
		requests++
		mutex.Unlock()
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	tests := []struct {
		name   string
		mutate func(*ProviderConfig)
	}{
		{name: "unsupported kind", mutate: func(config *ProviderConfig) { config.Kind = search.ProviderOpenCLIP }},
		{name: "missing space", mutate: func(config *ProviderConfig) { config.Spaces = nil }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			secret := []byte(strings.Repeat("u", minimumBearerSecretBytes))
			config := testManifest(server.URL, search.ProviderOpenAIMultimodal).Providers[0]
			test.mutate(&config)
			if _, err := ObserveAttestation(context.Background(), config, secret); err == nil {
				t.Fatal("ObserveAttestation() accepted unsupported kind or missing space")
			}
			if !allZero(secret) {
				t.Fatal("ObserveAttestation() did not wipe credential bytes after input rejection")
			}
		})
	}
	mutex.Lock()
	defer mutex.Unlock()
	if requests != 0 {
		t.Fatalf("invalid observations made %d provider requests, want zero", requests)
	}
}

type observationTestMode string

const (
	observationStable              observationTestMode = "stable"
	observationMalformedModels     observationTestMode = "malformed_models"
	observationIgnoredImage        observationTestMode = "ignored_image"
	observationUnstableSecondText  observationTestMode = "unstable_second_text"
	observationUnstableSecondImage observationTestMode = "unstable_second_image"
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
