package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
)

func TestWithLegacyManifestForImportSuppliesHTTPCredentialsAndWipesOwnedBuffers(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()

	directory := t.TempDir()
	openCLIPBearer := []byte("  " + strings.Repeat("o", minimumBearerSecretBytes) + "\n")
	llamaBearer := []byte(strings.Repeat("l", minimumBearerSecretBytes))
	openCLIPPath := filepath.Join(directory, "openclip-api.key")
	llamaPath := filepath.Join(directory, "llama-api.key")
	writeProtectedTestFile(t, openCLIPPath, openCLIPBearer)
	writeProtectedTestFile(t, llamaPath, llamaBearer)

	manifest := testManifest(server.URL, search.ProviderOpenCLIP)
	manifest.Providers[0].APIKeyFile = openCLIPPath
	llamaManifest := testManifest(server.URL, search.ProviderLlamaCPP)
	llama := llamaManifest.Providers[0]
	llama.Key = "llama-provider"
	llama.DisplayName = "Llama provider"
	llama.APIKeyFile = llamaPath
	manifest.Providers = append(manifest.Providers, llama)
	manifestPath := writeLegacyImportManifest(t, directory, manifest)

	var retainedBearers [][]byte
	err := WithLegacyManifestForImport(manifestPath, func(got Manifest, credentials []ProviderCredential) error {
		if got.Version != 1 || got.Generation != 1 || len(got.Providers) != 2 || len(credentials) != 2 {
			t.Fatalf("callback manifest/credentials = %+v / %d credentials", got, len(credentials))
		}
		for index, want := range []struct {
			key    string
			kind   search.ProviderKind
			bearer string
		}{
			{key: "test-provider", kind: search.ProviderOpenCLIP, bearer: strings.Repeat("o", minimumBearerSecretBytes)},
			{key: "llama-provider", kind: search.ProviderLlamaCPP, bearer: strings.Repeat("l", minimumBearerSecretBytes)},
		} {
			credential := credentials[index]
			if credential.ProviderKey != want.key || credential.Kind != want.kind || string(credential.Bearer) != want.bearer ||
				len(credential.VertexServiceAccountJSON) != 0 {
				t.Fatalf("credential %d = %+v, want %q/%q/redacted bearer", index, credential, want.key, want.kind)
			}
			retainedBearers = append(retainedBearers, credential.Bearer)
		}
		encoded, marshalErr := json.Marshal(credentials)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		for _, secret := range []string{strings.Repeat("o", minimumBearerSecretBytes), strings.Repeat("l", minimumBearerSecretBytes)} {
			if strings.Contains(string(encoded), secret) || strings.Contains(fmt.Sprint(credentials), secret) {
				t.Fatal("legacy import credentials exposed bearer material through formatting")
			}
		}
		// The importer must have finished its single read before entering the
		// callback and must not reopen source files afterwards.
		if err := os.Remove(openCLIPPath); err != nil {
			t.Fatalf("remove OpenCLIP source after import read: %v", err)
		}
		if err := os.Remove(llamaPath); err != nil {
			t.Fatalf("remove llama source after import read: %v", err)
		}
		// Replacing the callback's view must not prevent the import boundary
		// from wiping its original caller-retained buffer.
		credentials[0].Bearer = []byte("callback-owned-replacement")
		return nil
	})
	if err != nil {
		t.Fatalf("WithLegacyManifestForImport() error = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("WithLegacyManifestForImport() made %d network requests, want 0", requests.Load())
	}
	for index, bearer := range retainedBearers {
		if !allZero(bearer) {
			t.Fatalf("retained bearer %d was not wiped after callback return", index)
		}
	}
}

func TestWithLegacyManifestForImportAllowsExplicitEmptyHTTPBearer(t *testing.T) {
	for _, kind := range []search.ProviderKind{search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal} {
		t.Run(string(kind), func(t *testing.T) {
			directory := t.TempDir()
			manifest := testManifest("http://127.0.0.1:18096", kind)
			manifestPath := writeLegacyImportManifest(t, directory, manifest)

			err := WithLegacyManifestForImport(manifestPath, func(_ Manifest, credentials []ProviderCredential) error {
				if len(credentials) != 1 || credentials[0].ProviderKey != "test-provider" || credentials[0].Kind != kind ||
					len(credentials[0].Bearer) != 0 || len(credentials[0].VertexServiceAccountJSON) != 0 {
					t.Fatalf("empty optional bearer credentials = %+v", credentials)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("WithLegacyManifestForImport(empty bearer) error = %v", err)
			}
		})
	}
}

func TestWithLegacyManifestForImportSupportsOpenAIMultimodalBearer(t *testing.T) {
	t.Parallel()
	for _, withBearer := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "configured"}[withBearer], func(t *testing.T) {
			directory := t.TempDir()
			manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenAIMultimodal)
			var source []byte
			if withBearer {
				source = []byte(strings.Repeat("m", minimumBearerSecretBytes))
				credentialPath := filepath.Join(directory, "multimodal-api.key")
				writeProtectedTestFile(t, credentialPath, source)
				manifest.Providers[0].APIKeyFile = credentialPath
			}
			manifestPath := writeLegacyImportManifest(t, directory, manifest)
			var retained []byte
			err := WithLegacyManifestForImport(manifestPath, func(_ Manifest, credentials []ProviderCredential) error {
				if len(credentials) != 1 || credentials[0].ProviderKey != "test-provider" ||
					credentials[0].Kind != search.ProviderOpenAIMultimodal {
					t.Fatalf("OpenAI multimodal credential identity = %+v", credentials)
				}
				retained = credentials[0].Bearer
				if withBearer && string(retained) != strings.Repeat("m", minimumBearerSecretBytes) {
					t.Fatal("OpenAI multimodal bearer was not loaded from its protected file")
				}
				if !withBearer && len(retained) != 0 {
					t.Fatalf("empty optional bearer length = %d", len(retained))
				}
				return nil
			})
			if err != nil {
				t.Fatalf("WithLegacyManifestForImport() error = %v", err)
			}
			if withBearer && !allZero(retained) {
				t.Fatal("WithLegacyManifestForImport() did not wipe the imported OpenAI bearer")
			}
		})
	}
}

func TestWithLegacyManifestForImportRejectsVertexBeforeCredentialAccess(t *testing.T) {
	directory := t.TempDir()
	credentialPath := filepath.Join(directory, "do-not-read-vertex.json")
	if err := os.Symlink(filepath.Join(directory, "secret-target"), credentialPath); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("creating a test symlink requires Windows Developer Mode or elevation: %v", err)
		}
		t.Fatal(err)
	}
	manifest := testManifest("", search.ProviderVertex)
	manifest.Providers[0].CredentialFile = credentialPath
	manifest.Providers[0].Spaces[0].ModelID = "gemini-embedding-2"
	manifestPath := writeLegacyImportManifest(t, directory, manifest)

	called := false
	err := WithLegacyManifestForImport(manifestPath, func(Manifest, []ProviderCredential) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrLegacyProviderImportVertexUnsupported) || err.Error() != ErrLegacyProviderImportVertexUnsupported.Error() {
		t.Fatalf("WithLegacyManifestForImport(Vertex) error = %v, want stable unsupported error", err)
	}
	if called {
		t.Fatal("WithLegacyManifestForImport(Vertex) invoked the callback")
	}
	if strings.Contains(err.Error(), credentialPath) || strings.Contains(err.Error(), "secret-target") {
		t.Fatalf("WithLegacyManifestForImport(Vertex) disclosed credential reference: %v", err)
	}
}

func TestWithLegacyManifestForImportWipesAfterCallbackError(t *testing.T) {
	directory := t.TempDir()
	secret := []byte(strings.Repeat("e", minimumBearerSecretBytes))
	secretPath := filepath.Join(directory, "callback-error-api.key")
	writeProtectedTestFile(t, secretPath, secret)
	manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
	manifest.Providers[0].APIKeyFile = secretPath
	manifestPath := writeLegacyImportManifest(t, directory, manifest)
	want := errors.New("callback rejected import")
	var retained []byte

	err := WithLegacyManifestForImport(manifestPath, func(_ Manifest, credentials []ProviderCredential) error {
		retained = credentials[0].Bearer
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("WithLegacyManifestForImport(callback error) = %v, want callback error", err)
	}
	if !allZero(retained) {
		t.Fatal("WithLegacyManifestForImport() did not wipe bearer after callback error")
	}
}

func TestWithLegacyManifestForImportWipesAfterCallbackPanic(t *testing.T) {
	directory := t.TempDir()
	secretPath := filepath.Join(directory, "callback-panic-api.key")
	writeProtectedTestFile(t, secretPath, []byte(strings.Repeat("p", minimumBearerSecretBytes)))
	manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
	manifest.Providers[0].APIKeyFile = secretPath
	manifestPath := writeLegacyImportManifest(t, directory, manifest)
	var retained []byte

	func() {
		defer func() {
			if recovered := recover(); recovered == nil {
				t.Fatal("WithLegacyManifestForImport() did not propagate callback panic")
			}
		}()
		_ = WithLegacyManifestForImport(manifestPath, func(_ Manifest, credentials []ProviderCredential) error {
			retained = credentials[0].Bearer
			panic("test callback panic")
		})
	}()
	if !allZero(retained) {
		t.Fatal("WithLegacyManifestForImport() did not wipe bearer after callback panic")
	}
}

func TestWithLegacyManifestForImportRejectsUnsafeBearerReferencesWithoutDisclosure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("provider credential mode enforcement requires POSIX file permissions")
	}
	tests := []struct {
		name    string
		prepare func(t *testing.T, path string)
		want    string
	}{
		{
			name: "symlink",
			prepare: func(t *testing.T, path string) {
				t.Helper()
				target := path + ".target"
				writeProtectedTestFile(t, target, []byte(strings.Repeat("s", minimumBearerSecretBytes)))
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			},
			want: "symbolic link",
		},
		{
			name: "oversize",
			prepare: func(t *testing.T, path string) {
				t.Helper()
				writeProtectedTestFile(t, path, bytes.Repeat([]byte("o"), 4097))
			},
			want: "at most 4096 bytes",
		},
		{
			name: "world-readable",
			prepare: func(t *testing.T, path string) {
				t.Helper()
				writeProtectedTestFile(t, path, []byte(strings.Repeat("w", minimumBearerSecretBytes)))
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: "non-world-accessible",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			secretPath := filepath.Join(directory, "operator-secret-reference-do-not-log")
			test.prepare(t, secretPath)
			manifest := testManifest("http://127.0.0.1:18096", search.ProviderOpenCLIP)
			manifest.Providers[0].APIKeyFile = secretPath
			manifestPath := writeLegacyImportManifest(t, directory, manifest)

			err := WithLegacyManifestForImport(manifestPath, func(Manifest, []ProviderCredential) error {
				t.Fatal("unsafe credential reference reached callback")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("WithLegacyManifestForImport() error = %v, want %q", err, test.want)
			}
			if strings.Contains(err.Error(), secretPath) || strings.Contains(err.Error(), "operator-secret-reference-do-not-log") {
				t.Fatalf("WithLegacyManifestForImport() disclosed credential path: %v", err)
			}
		})
	}
}

func TestWithLegacyManifestForImportRequiresCallback(t *testing.T) {
	if err := WithLegacyManifestForImport("/operator/private/providers.json", nil); err == nil ||
		strings.Contains(err.Error(), "/operator/private/providers.json") {
		t.Fatalf("WithLegacyManifestForImport(nil callback) error = %v", err)
	}
}

func writeLegacyImportManifest(t *testing.T, directory string, manifest Manifest) string {
	t.Helper()
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(encoded)
	path := filepath.Join(directory, "providers.json")
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
