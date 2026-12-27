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
	"os"
	"path/filepath"
	"runtime"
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

	registry, space := testRegistryAndSpace(t, testManifest(server.URL, search.ProviderOpenCLIP))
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
	vector := testVector(128, 5, 12)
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
			_ = json.NewEncoder(writer).Encode([]any{map[string]any{
				"index": 0, "embedding": [][]float32{vector},
			}})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	manifest := testManifest(server.URL, search.ProviderLlamaCPP)
	manifest.Providers[0].Spaces[0].QueryInstruction = "Retrieve matching photos"
	manifest.Providers[0].Spaces[0].DocumentInstruction = "Represent this photo"
	manifest.Providers[0].Spaces[0].AttestationSHA256 = vectorFingerprint(normalizedTestVector(t, vector))
	manifest.Providers[0].Spaces[0].AttestationImageSHA256 = vectorFingerprint(normalizedTestVector(t, vector))
	registry, space := testRegistryAndSpace(t, manifest)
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
	if propsCalls != 2 || len(seenPrompts) != 6 || !strings.Contains(seenPrompts[0], "carlina test attestation") ||
		!strings.Contains(seenPrompts[1], "<__media__>") ||
		!strings.Contains(seenPrompts[1], "Represent this photo.") ||
		!strings.Contains(seenPrompts[2], "<__media__>") ||
		!strings.Contains(seenPrompts[3], "Retrieve matching photos.") ||
		!strings.Contains(seenPrompts[3], "yellow flower") ||
		!strings.Contains(seenPrompts[4], "carlina test attestation") ||
		!strings.Contains(seenPrompts[5], "<__media__>") {
		t.Fatalf("llama prompts = %#v", seenPrompts)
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

	manifest := testManifest(server.URL, search.ProviderLlamaCPP)
	manifest.Providers[0].Spaces[0].AttestationSHA256 = vectorFingerprint(normalizedTestVector(t, textVector))
	manifest.Providers[0].Spaces[0].AttestationImageSHA256 = vectorFingerprint(normalizedTestVector(t, testVector(128, 8, 15)))
	registry, space := testRegistryAndSpace(t, manifest)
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
	registry, space := testRegistryAndSpace(t, testManifest(server.URL, search.ProviderOpenCLIP))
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

	registry, space := testRegistryAndSpace(t, testManifest(server.URL, search.ProviderOpenCLIP))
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

func TestRegistryDigestBindsSamePathBearerRotation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("provider credential mode enforcement requires POSIX file permissions")
	}
	for _, kind := range []search.ProviderKind{search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal} {
		t.Run(string(kind), func(t *testing.T) {
			firstKey := strings.Repeat("a", minimumBearerSecretBytes)
			secondKey := strings.Repeat("b", minimumBearerSecretBytes)
			keyPath := filepath.Join(t.TempDir(), "provider-api.key")
			writeProtectedTestFile(t, keyPath, []byte(firstKey+"\n"))

			var mutex sync.Mutex
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				mutex.Lock()
				requests++
				mutex.Unlock()
				if request.Header.Get("Authorization") != "Bearer "+secondKey {
					http.Error(writer, "unauthorized", http.StatusUnauthorized)
					return
				}
				writer.Header().Set("Content-Type", "application/json")
				vector := testVector(128, 3, 4)
				if kind == search.ProviderLlamaCPP && request.URL.Path == "/embeddings" {
					_ = json.NewEncoder(writer).Encode([]any{map[string]any{
						"index": 0, "embedding": [][]float32{vector},
					}})
					return
				}
				if kind == search.ProviderOpenCLIP && request.URL.Path == "/v1/embeddings" {
					_ = json.NewEncoder(writer).Encode(map[string]any{
						"model": "test-model", "revision": "sha256:test-revision", "dimension": 128,
						"data": []any{map[string]any{"index": 0, "embedding": vector}},
					})
					return
				}
				if kind == search.ProviderOpenAIMultimodal && request.URL.Path == "/v1/embeddings" {
					_ = json.NewEncoder(writer).Encode(map[string]any{
						"data": []any{map[string]any{"index": 0, "embedding": vector}},
					})
					return
				}
				http.NotFound(writer, request)
			}))
			defer server.Close()

			manifest := testManifest(server.URL, kind)
			manifest.Providers[0].APIKeyFile = keyPath
			firstRegistry, firstSpace := testRegistryAndSpace(t, manifest)
			writeProtectedTestFile(t, keyPath, []byte(secondKey+"\n"))
			secondRegistry, secondSpace := testRegistryAndSpace(t, manifest)
			if firstSpace.ProviderConfigDigest == secondSpace.ProviderConfigDigest {
				t.Fatal("same-path bearer rotation did not change provider config digest")
			}

			_, err := firstRegistry.EmbedText(context.Background(), secondSpace, "flower")
			if !errors.Is(err, ErrProviderConfigMismatch) {
				t.Fatalf("stale registry EmbedText() error = %v, want config mismatch", err)
			}
			_, err = firstRegistry.EmbedImage(context.Background(), secondSpace,
				"image/jpeg", []byte("private image bytes"))
			if !errors.Is(err, ErrProviderConfigMismatch) {
				t.Fatalf("stale registry EmbedImage() error = %v, want config mismatch", err)
			}
			mutex.Lock()
			staleRequests := requests
			mutex.Unlock()
			if staleRequests != 0 {
				t.Fatalf("stale registry made %d adapter requests, want 0", staleRequests)
			}
			if _, err := secondRegistry.EmbedText(context.Background(), secondSpace, "flower"); err != nil {
				t.Fatalf("rotated registry EmbedText() error = %v", err)
			}
			mutex.Lock()
			rotatedRequests := requests
			mutex.Unlock()
			if rotatedRequests != 1 {
				t.Fatalf("rotated registry adapter requests = %d, want 1", rotatedRequests)
			}
			_, providerDefinitions, spaceDefinitions := secondRegistry.Definitions()
			document, err := json.Marshal(struct {
				Providers any `json:"providers"`
				Spaces    any `json:"spaces"`
			}{providerDefinitions, spaceDefinitions})
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(document, []byte(firstKey)) || bytes.Contains(document, []byte(secondKey)) {
				t.Fatal("public provider definitions exposed bearer credential material")
			}
		})
	}
}

func TestRegistryBearerLengthFollowsProviderContract(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("provider credential mode enforcement requires POSIX file permissions")
	}
	keyPath := filepath.Join(t.TempDir(), "short-api.key")
	writeProtectedTestFile(t, keyPath, []byte(strings.Repeat("x", minimumBearerSecretBytes-1)))
	for _, kind := range []search.ProviderKind{search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal} {
		manifest := testManifest("http://127.0.0.1:18096", kind)
		manifest.Providers[0].APIKeyFile = keyPath
		_, err := NewRegistry(manifest)
		if kind == search.ProviderOpenCLIP {
			if err == nil || !strings.Contains(err.Error(), "at least 32 bytes") {
				t.Fatalf("managed CPU key policy: %v", err)
			}
		} else if err != nil {
			t.Fatalf("operator-provided %s key was refused: %v", kind, err)
		}
	}
}

func TestProviderCredentialReadersRejectDirectSymlinks(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	target := filepath.Join(directory, "provider-secret.target")
	link := filepath.Join(directory, "provider-secret.link")
	writeProtectedTestFile(t, target, []byte(strings.Repeat("x", minimumBearerSecretBytes)))
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a test symlink requires Windows Developer Mode or elevated privilege: %v", err)
		}
		t.Fatal(err)
	}
	if _, err := readSecretLine(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("readSecretLine(symlink) error = %v, want direct-symlink rejection", err)
	}
	if _, err := readProtectedFile(link, 4096); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("readProtectedFile(symlink) error = %v, want direct-symlink rejection", err)
	} else if strings.Contains(err.Error(), link) || strings.Contains(err.Error(), target) {
		t.Fatalf("readProtectedFile(symlink) disclosed operator reference: %v", err)
	}
}

func TestProviderCredentialReadersRejectOversizeFiles(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "oversize-provider-secret")
	writeProtectedTestFile(t, path, bytes.Repeat([]byte("x"), 4097))
	if _, err := readSecretLine(path); err == nil || !strings.Contains(err.Error(), "at most 4096 bytes") {
		t.Fatalf("readSecretLine(oversize) error = %v, want size rejection", err)
	}
	if _, err := readProtectedFile(path, 4096); err == nil || !strings.Contains(err.Error(), "bounded") {
		t.Fatalf("readProtectedFile(oversize) error = %v, want size rejection", err)
	}
}

func TestBoundedProviderReadRejectsGrowthAfterStat(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "growing-provider-secret")
	writeProtectedTestFile(t, path, []byte(strings.Repeat("x", minimumBearerSecretBytes)))
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() != minimumBearerSecretBytes {
		t.Fatalf("initial provider secret stat = %+v, %v", info, err)
	}
	if _, err := file.WriteAt(bytes.Repeat([]byte("y"), 4097), 0); err != nil {
		t.Fatal(err)
	}
	contents, err := readBoundedProviderContents(file, 4096)
	if !errors.Is(err, errProviderReferenceOversized) || contents != nil {
		t.Fatalf("readBoundedProviderContents(grown file) = %d bytes, %v", len(contents), err)
	}
}

func TestBearerCredentialStrengthAndIdentity(t *testing.T) {
	t.Parallel()
	if err := validateBearerSecret(strings.Repeat("x", minimumBearerSecretBytes-1)); err == nil {
		t.Fatal("short bearer credential was accepted")
	}
	secret := strings.Repeat("x", minimumBearerSecretBytes)
	if err := validateBearerSecret(secret); err != nil {
		t.Fatalf("production-strength bearer credential was rejected: %v", err)
	}
	openCLIP := bearerCredentialIdentity(ProviderConfig{Kind: search.ProviderOpenCLIP}, secret)
	if openCLIP != bearerCredentialIdentity(ProviderConfig{Kind: search.ProviderOpenCLIP}, secret) ||
		!lowerSHA256Pattern.MatchString(openCLIP) {
		t.Fatalf("bearer credential identity is unstable or malformed: %q", openCLIP)
	}
	if openCLIP == bearerCredentialIdentity(ProviderConfig{Kind: search.ProviderOpenCLIP}, strings.Repeat("y", minimumBearerSecretBytes)) {
		t.Fatal("bearer credential identity ignored rotated secret material")
	}
	if openCLIP == bearerCredentialIdentity(ProviderConfig{Kind: search.ProviderLlamaCPP}, secret) {
		t.Fatal("bearer credential identity was not provider-kind domain separated")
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

func TestVertexRegistryDigestBindsSamePathPublicKeyRotation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("provider credential mode enforcement requires POSIX file permissions")
	}
	firstKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	credentialPath := filepath.Join(t.TempDir(), "vertex.json")
	writeVertexCredential(t, credentialPath, firstKey, false)
	manifest := testManifest("", search.ProviderVertex)
	manifest.Providers[0].CredentialFile = credentialPath
	manifest.Providers[0].Spaces[0].ModelID = "gemini-embedding-2"
	firstRegistry, firstSpace := testRegistryAndSpace(t, manifest)

	writeVertexCredential(t, credentialPath, firstKey, true)
	_, equivalentSpace := testRegistryAndSpace(t, manifest)
	if equivalentSpace.ProviderConfigDigest != firstSpace.ProviderConfigDigest {
		t.Fatal("equivalent Vertex credential formatting changed provider config digest")
	}
	writeVertexCredential(t, credentialPath, secondKey, false)
	_, rotatedSpace := testRegistryAndSpace(t, manifest)
	if rotatedSpace.ProviderConfigDigest == firstSpace.ProviderConfigDigest {
		t.Fatal("same-path Vertex public-key rotation did not change provider config digest")
	}
	transport := &countingRoundTripper{}
	firstRegistry.providers[manifest.Providers[0].Key].adapter.(*vertexAdapter).client.Transport = transport
	_, err = firstRegistry.EmbedText(context.Background(), rotatedSpace, "flower")
	if !errors.Is(err, ErrProviderConfigMismatch) {
		t.Fatalf("stale Vertex registry EmbedText() error = %v, want config mismatch", err)
	}
	if transport.calls.Load() != 0 {
		t.Fatalf("stale Vertex registry made %d adapter requests, want 0", transport.calls.Load())
	}
}

func testRegistryAndSpace(t *testing.T, manifest Manifest) (*Registry, search.Space) {
	t.Helper()
	registry, err := NewRegistry(manifest)
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	return registry, testSpaceForRegistry(t, registry, manifest)
}

func testSpaceForRegistry(t *testing.T, registry *Registry, manifest Manifest) search.Space {
	t.Helper()
	_, providerDefinitions, definitions := registry.Definitions()
	definition := definitions[0]
	provider := manifest.Providers[0]
	return search.Space{
		ProviderKey: provider.Key, ProviderKind: provider.Kind,
		ProviderConfigDigest: providerDefinitions[0].ConfigDigest,
		Key:                  definition.Key, Version: definition.Version, DisplayName: definition.DisplayName,
		ModelID: definition.ModelID, ModelRevision: definition.ModelRevision,
		Dimension: definition.Dimension, NativeDimension: definition.NativeDimension,
		AdapterContract: definition.AdapterContract, PreprocessingDigest: definition.PreprocessingDigest,
		InputRecipeKey: definition.InputRecipeKey, InputFormatKey: definition.InputFormatKey,
		QueryInstruction: definition.QueryInstruction, DocumentInstruction: definition.DocumentInstruction,
		DefinitionDigest: definition.DefinitionDigest,
	}
}

func writeProtectedTestFile(t *testing.T, path string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeVertexCredential(t *testing.T, path string, key *rsa.PrivateKey, indented bool) {
	t.Helper()
	privateKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	document := vertexCredentialFile{
		Type: "service_account", ProjectID: "example-project", PrivateKeyID: "key-one",
		PrivateKey:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey})),
		ClientEmail: "gallery@example-project.iam.gserviceaccount.com", TokenURI: googleTokenURI,
	}
	var encoded []byte
	if indented {
		encoded, err = json.MarshalIndent(document, "", "  ")
	} else {
		encoded, err = json.Marshal(document)
	}
	clear(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	writeProtectedTestFile(t, path, encoded)
	clear(encoded)
}

type countingRoundTripper struct{ calls atomic.Int32 }

func (transport *countingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	transport.calls.Add(1)
	return nil, errors.New("unexpected provider request")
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
