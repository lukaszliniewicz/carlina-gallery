package runtimeconfig

import (
	"bytes"
	"context"
	"errors"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

func TestInitialBrowserRuntimeVertexDocumentMatchesFixedExampleProfile(t *testing.T) {
	t.Parallel()
	const slotID = "11111111-1111-4111-8111-111111111111"
	actual, err := initialBrowserRuntimeVertexDocument(slotID)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := providers.LoadManifest(filepath.Join("..", "..", "deploy", "systemd", "embedding-providers.json.example"))
	if err != nil {
		t.Fatal(err)
	}
	var vertex providers.ProviderConfig
	for _, provider := range manifest.Providers {
		if provider.Key == initialBrowserRuntimeVertexProviderKey {
			vertex = provider
			break
		}
	}
	if vertex.Key == "" {
		t.Fatal("example omitted fixed initial Vertex provider")
	}
	expectedDocument, err := documentFromManifest(providers.Manifest{
		Version: manifest.Version, Generation: manifest.Generation, Providers: []providers.ProviderConfig{vertex},
	}, map[string]string{initialBrowserRuntimeVertexProviderKey: slotID})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := CanonicalizeDocument(expectedDocument)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual.JSON(), expected.JSON()) {
		t.Fatalf("initial Vertex profile differs from deployment example\nactual: %s\nexpected: %s", actual.JSON(), expected.JSON())
	}
	document, err := DecodeDocument(actual.JSON())
	if err != nil {
		t.Fatal(err)
	}
	if len(document.Providers) != 1 || document.Providers[0].Key != initialBrowserRuntimeVertexProviderKey ||
		document.Providers[0].CredentialSlotID != slotID || len(document.Providers[0].Spaces) != 1 ||
		document.Providers[0].Spaces[0].Dimension != 768 || document.Providers[0].Spaces[0].Key != "gemini-embedding-2-global-768-raw" {
		t.Fatalf("initial document does not retain the fixed Vertex 768 raw profile: %#v", document)
	}
}

func TestStageBrowserRuntimeInitialWipesBorrowedCredentialBeforeDependencyFailure(t *testing.T) {
	t.Parallel()
	credential := []byte("initial-runtime-credential-must-be-wiped")
	_, err := (*Service)(nil).StageBrowserRuntimeInitial(context.Background(), "", "", InitialBrowserRuntimePresetVertex, credential, "")
	if !errors.Is(err, ErrBrowserStageFailed) {
		t.Fatalf("nil initial browser stage error = %v, want ErrBrowserStageFailed", err)
	}
	for _, value := range credential {
		if value != 0 {
			t.Fatal("initial browser stage did not wipe borrowed credential")
		}
	}
}

func TestInitialBrowserRuntimeCPUDocumentMatchesFixedExampleProfile(t *testing.T) {
	t.Parallel()
	const slotID = "11111111-1111-4111-8111-111111111111"
	actual, err := initialBrowserRuntimeDocument(InitialBrowserRuntimePresetSigLIP2CPU, slotID)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := providers.LoadManifest(filepath.Join("..", "..", "deploy", "systemd", "embedding-providers.cpu.json.example"))
	if err != nil {
		t.Fatal(err)
	}
	document, err := documentFromManifest(manifest, map[string]string{initialBrowserRuntimeCPUProviderKey: slotID})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := CanonicalizeDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(actual.JSON(), expected.JSON()) {
		t.Fatal("initial CPU profile differs from canonical example")
	}
	slot, err := slotMetadata(document.Providers[0].Kind, initialBrowserRuntimeCPUProviderKey)
	if err != nil {
		t.Fatal(err)
	}
	if slot.Key != runtimeSlotKey(initialBrowserRuntimeCPUProviderKey) || slot.Purpose != "embedding.api_key" || slot.Kind != "api_key" {
		t.Fatalf("CPU slot identity differs: %+v", slot)
	}
}

func TestStageBrowserRuntimeInitialInvalidPresetAndCredentialWipe(t *testing.T) {
	t.Parallel()
	service := &Service{settings: &settings.Repository{}}
	for _, test := range []struct{ preset, credential string }{{"", strings.Repeat("x", 32)}, {"unknown", strings.Repeat("x", 32)}, {InitialBrowserRuntimePresetSigLIP2CPU, "short"}} {
		credential := []byte(test.credential)
		_, err := service.StageBrowserRuntimeInitial(context.Background(), "", "", test.preset, credential, "")
		if !errors.Is(err, ErrInvalidDocument) {
			t.Fatalf("invalid preset/credential error = %v", err)
		}
		for _, value := range credential {
			if value != 0 {
				t.Fatal("invalid preset credential not wiped")
			}
		}
	}
}
