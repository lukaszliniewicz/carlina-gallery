package providers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestProviderHTTPClientDoesNotFollowRedirectsWithAuthorization(t *testing.T) {
	t.Parallel()

	var targetCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetCalls.Add(1)
	}))
	t.Cleanup(target.Close)

	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Location", target.URL)
		writer.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)

	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, redirect.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+strings.Repeat("r", minimumBearerSecretBytes))
	response, err := newProviderHTTPClient(time.Second).Do(request)
	if response != nil {
		response.Body.Close()
	}
	if err == nil || targetCalls.Load() != 0 {
		t.Fatalf("provider redirect error=%t target_calls=%d, want error and zero follow-up requests", err != nil, targetCalls.Load())
	}
}

func TestRegistryWithCredentialsMatchesFileDefinitionsExceptRuntimeDigest(t *testing.T) {
	secret := []byte(strings.Repeat("a", minimumBearerSecretBytes))
	path := filepath.Join(t.TempDir(), "legacy-api.key")
	writeProtectedTestFile(t, path, secret)
	manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
	manifest.Providers[0].APIKeyFile = path

	fileRegistry, err := NewRegistry(manifest)
	if err != nil {
		t.Fatalf("NewRegistry() error = %v", err)
	}
	runtimeBearer := append([]byte(nil), secret...)
	runtimeRegistry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: manifest.Providers[0].Kind, Bearer: runtimeBearer,
	}})
	if err != nil {
		t.Fatalf("NewRegistryWithCredentials() error = %v", err)
	}
	if !allZero(runtimeBearer) {
		t.Fatal("NewRegistryWithCredentials() did not wipe its bearer input")
	}

	fileGeneration, fileProviders, fileSpaces := fileRegistry.Definitions()
	runtimeGeneration, runtimeProviders, runtimeSpaces := runtimeRegistry.Definitions()
	if fileGeneration != runtimeGeneration || len(fileProviders) != 1 || len(runtimeProviders) != 1 ||
		!reflect.DeepEqual(fileSpaces, runtimeSpaces) {
		t.Fatalf("file/runtime definitions differ beyond provider runtime digest: file=%+v/%+v runtime=%+v/%+v",
			fileProviders, fileSpaces, runtimeProviders, runtimeSpaces)
	}
	// File construction retains its legacy path-inclusive manifest identity.
	// Resolver construction deliberately uses a path-independent runtime base,
	// so equivalent definitions must differ only in ConfigDigest.
	fileProviders[0].ConfigDigest = ""
	runtimeProviders[0].ConfigDigest = ""
	if !reflect.DeepEqual(fileProviders, runtimeProviders) {
		t.Fatalf("file/runtime provider definitions differ beyond ConfigDigest: file=%+v runtime=%+v",
			fileProviders, runtimeProviders)
	}
}

func TestRegistryWithCredentialsDoesNotReopenPathAndUsesBearer(t *testing.T) {
	secret := []byte(strings.Repeat("b", minimumBearerSecretBytes))
	expectedAuthorization := "Bearer " + string(secret)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		if got := request.Header.Get("Authorization"); got != expectedAuthorization {
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		if request.URL.Path != "/v1/embeddings" {
			http.NotFound(writer, request)
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"model": "test-model", "revision": "sha256:test-revision", "dimension": 128,
			"data": []any{map[string]any{"index": 0, "embedding": testVector(128, 3, 4)}},
		})
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "legacy-api.key")
	writeProtectedTestFile(t, path, []byte(strings.Repeat("f", minimumBearerSecretBytes)))
	manifest := testManifest(server.URL, search.ProviderOpenCLIP)
	manifest.Providers[0].APIKeyFile = path
	registry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: manifest.Providers[0].Kind, Bearer: secret,
	}})
	if err != nil {
		t.Fatalf("NewRegistryWithCredentials() error = %v", err)
	}
	if !allZero(secret) {
		t.Fatal("NewRegistryWithCredentials() did not wipe the source bearer")
	}
	writeProtectedTestFile(t, path, []byte(strings.Repeat("z", minimumBearerSecretBytes)))
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove original credential path: %v", err)
	}
	space := testSpaceForRegistry(t, registry, manifest)
	if _, err := registry.EmbedText(context.Background(), space, "flower"); err != nil {
		t.Fatalf("EmbedText() after mutation/removal of credential path error = %v", err)
	}
	if requests != 1 {
		t.Fatalf("provider requests = %d, want 1", requests)
	}
}

func TestRegistryWithCredentialsAllowsEmptyHTTPBearer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if got := request.Header.Get("Authorization"); got != "" {
			http.Error(writer, "unexpected authorization", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"model": "test-model", "revision": "sha256:test-revision", "dimension": 128,
			"data": []any{map[string]any{"index": 0, "embedding": testVector(128, 3, 4)}},
		})
	}))
	defer server.Close()
	manifest := testManifest(server.URL, search.ProviderOpenCLIP)
	registry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: manifest.Providers[0].Kind,
	}})
	if err != nil {
		t.Fatalf("NewRegistryWithCredentials(empty bearer) error = %v", err)
	}
	space := testSpaceForRegistry(t, registry, manifest)
	if _, err := registry.EmbedText(context.Background(), space, "flower"); err != nil {
		t.Fatalf("EmbedText(empty bearer) error = %v", err)
	}
}

func TestRegistryWithCredentialsRejectsUnsafeBearerAndWipesInput(t *testing.T) {
	for _, test := range []struct {
		name     string
		material []byte
		needle   string
	}{
		{name: "short", material: []byte("short-secret-must-not-escape"), needle: "short-secret-must-not-escape"},
		{name: "oversized", material: bytes.Repeat([]byte("x"), 4097), needle: "xxxxxxxxxxxx"},
		{name: "multiline", material: append([]byte(strings.Repeat("m", minimumBearerSecretBytes)), []byte("\nsecond-line")...), needle: "second-line"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
			_, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
				ProviderKey: manifest.Providers[0].Key, Kind: manifest.Providers[0].Kind, Bearer: test.material,
			}})
			if err == nil {
				t.Fatal("NewRegistryWithCredentials() accepted unsafe bearer material")
			}
			if strings.Contains(err.Error(), test.needle) {
				t.Fatalf("NewRegistryWithCredentials() disclosed bearer material in error: %v", err)
			}
			if !allZero(test.material) {
				t.Fatal("NewRegistryWithCredentials() did not wipe rejected bearer material")
			}
		})
	}
}

func TestProviderCredentialNeverFormatsOrMarshalsSecretMaterial(t *testing.T) {
	secret := []byte("do-not-format-this-provider-secret")
	credential := ProviderCredential{
		ProviderKey: "provider-one", Kind: search.ProviderOpenCLIP, Bearer: secret,
	}
	encoded, err := json.Marshal(credential)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{
		string(encoded), credential.String(), fmt.Sprintf("%v", credential),
		fmt.Sprintf("%+v", credential), sprintfGo(credential),
	} {
		if strings.Contains(rendered, string(secret)) {
			t.Fatalf("credential formatter or JSON exposed secret material: %s", rendered)
		}
	}
}

func TestRegistryWithCredentialsVertexValidMalformedRotationAndWipe(t *testing.T) {
	firstKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	manifest := testManifest("", search.ProviderVertex)
	manifest.Providers[0].CredentialFile = filepath.Join(t.TempDir(), "never-opened-vertex.json")
	manifest.Providers[0].Spaces[0].ModelID = "gemini-embedding-2"

	first := vertexCredentialMaterial(t, firstKey)
	firstRegistry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: search.ProviderVertex, VertexServiceAccountJSON: first,
	}})
	if err != nil {
		t.Fatalf("NewRegistryWithCredentials(valid Vertex) error = %v", err)
	}
	if !allZero(first) {
		t.Fatal("NewRegistryWithCredentials() did not wipe valid Vertex material")
	}
	_, firstProviders, _ := firstRegistry.Definitions()

	equivalent := vertexCredentialMaterial(t, firstKey)
	equivalentRegistry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: search.ProviderVertex, VertexServiceAccountJSON: equivalent,
	}})
	if err != nil {
		t.Fatalf("NewRegistryWithCredentials(equivalent Vertex) error = %v", err)
	}
	_, equivalentProviders, _ := equivalentRegistry.Definitions()
	if firstProviders[0].ConfigDigest != equivalentProviders[0].ConfigDigest {
		t.Fatal("same Vertex credential material produced unstable runtime config digest")
	}
	if !allZero(equivalent) {
		t.Fatal("NewRegistryWithCredentials() did not wipe equivalent Vertex material")
	}

	rotated := vertexCredentialMaterial(t, secondKey)
	rotatedRegistry, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: search.ProviderVertex, VertexServiceAccountJSON: rotated,
	}})
	if err != nil {
		t.Fatalf("NewRegistryWithCredentials(rotated Vertex) error = %v", err)
	}
	_, rotatedProviders, _ := rotatedRegistry.Definitions()
	if firstProviders[0].ConfigDigest == rotatedProviders[0].ConfigDigest {
		t.Fatal("rotated Vertex credential did not change runtime config digest")
	}
	if !allZero(rotated) {
		t.Fatal("NewRegistryWithCredentials() did not wipe rotated Vertex material")
	}

	malformed := []byte(`{"private_key":"do-not-disclose-this-vertex-material"}`)
	_, err = NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: search.ProviderVertex, VertexServiceAccountJSON: malformed,
	}})
	if err == nil {
		t.Fatal("NewRegistryWithCredentials() accepted malformed Vertex material")
	}
	if strings.Contains(err.Error(), "do-not-disclose") || strings.Contains(err.Error(), manifest.Providers[0].CredentialFile) {
		t.Fatalf("NewRegistryWithCredentials() disclosed Vertex material or path: %v", err)
	}
	if !allZero(malformed) {
		t.Fatal("NewRegistryWithCredentials() did not wipe rejected Vertex material")
	}

	oversized := bytes.Repeat([]byte("x"), 128<<10+1)
	_, err = NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: search.ProviderVertex, VertexServiceAccountJSON: oversized,
	}})
	if err == nil || !strings.Contains(err.Error(), "size bounds") {
		t.Fatalf("NewRegistryWithCredentials(oversized Vertex) error = %v, want size bounds", err)
	}
	if !allZero(oversized) {
		t.Fatal("NewRegistryWithCredentials() did not wipe oversized Vertex material")
	}
}

func TestRegistryWithCredentialsRejectsCredentialPurposeAndKindMismatch(t *testing.T) {
	manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
	bearer := []byte(strings.Repeat("k", minimumBearerSecretBytes))
	_, err := NewRegistryWithCredentials(manifest, []ProviderCredential{{
		ProviderKey: manifest.Providers[0].Key, Kind: search.ProviderLlamaCPP, Bearer: bearer,
	}})
	if err == nil || !strings.Contains(err.Error(), "kind does not match") {
		t.Fatalf("NewRegistryWithCredentials(kind mismatch) error = %v, want kind mismatch", err)
	}
	if !allZero(bearer) {
		t.Fatal("NewRegistryWithCredentials() did not wipe kind-mismatched bearer")
	}

	vertexManifest := testManifest("", search.ProviderVertex)
	vertexManifest.Providers[0].Spaces[0].ModelID = "gemini-embedding-2"
	wrongPurpose := []byte(strings.Repeat("v", minimumBearerSecretBytes))
	_, err = NewRegistryWithCredentials(vertexManifest, []ProviderCredential{{
		ProviderKey: vertexManifest.Providers[0].Key, Kind: search.ProviderVertex, Bearer: wrongPurpose,
	}})
	if err == nil || !strings.Contains(err.Error(), "requires Vertex") {
		t.Fatalf("NewRegistryWithCredentials(purpose mismatch) error = %v, want Vertex material error", err)
	}
	if !allZero(wrongPurpose) {
		t.Fatal("NewRegistryWithCredentials() did not wipe purpose-mismatched bearer")
	}
}

func vertexCredentialMaterial(t *testing.T, key *rsa.PrivateKey) []byte {
	t.Helper()
	privateKey, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(privateKey)
	document := vertexCredentialFile{
		Type: "service_account", ProjectID: "example-project", PrivateKeyID: "key-one",
		PrivateKey:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey})),
		ClientEmail: "gallery@example-project.iam.gserviceaccount.com", TokenURI: googleTokenURI,
	}
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func allZero(value []byte) bool {
	for _, byteValue := range value {
		if byteValue != 0 {
			return false
		}
	}
	return true
}

func sprintfGo(credential ProviderCredential) string {
	return fmt.Sprintf("%#v", credential)
}
