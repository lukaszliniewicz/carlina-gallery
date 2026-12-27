package runtimeconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

func TestBrowserStageInputRedactsAndWipesBorrowedCredential(t *testing.T) {
	t.Parallel()
	credential := []byte("browser-secret-that-must-not-render")
	input := BrowserStageInput{
		ExpectedActivationGeneration: 7,
		ExpectedBaseRevisionID:       "11111111-1111-4111-8111-111111111111",
		Providers: []BrowserProviderStage{{
			Key: "alpha", DisplayName: "Alpha", Endpoint: "https://127.0.0.1:18097",
			RequestTimeout: "60s", MaxImageBytes: 1 << 20, CredentialAction: BrowserCredentialRotate,
			Credential: credential,
		}},
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{string(encoded), fmt.Sprint(input), fmt.Sprintf("%+v", input), fmt.Sprintf("%#v", input), fmt.Sprint(input.Providers[0])} {
		if strings.Contains(rendered, string(credential)) {
			t.Fatalf("browser stage rendering disclosed credential: %q", rendered)
		}
	}
	wipeBrowserStageInput(&input)
	for _, value := range credential {
		if value != 0 {
			t.Fatal("browser stage credential was not wiped")
		}
	}
}

func TestBuildBrowserStageDocumentPreservesImmutableProviderFields(t *testing.T) {
	t.Parallel()
	base := testDocument()
	patches := []BrowserProviderStage{
		{
			Key: "alpha", DisplayName: "New Alpha", Endpoint: "https://127.0.0.1:18097", RequestTimeout: "90s",
			MaxImageBytes: 2 << 20, CredentialAction: BrowserCredentialRotate, Credential: []byte("new-alpha"),
		},
		{
			Key: "zeta", DisplayName: "New Zeta", Endpoint: "https://zeta.example", RequestTimeout: "30s",
			MaxImageBytes: 3 << 20, CredentialAction: BrowserCredentialUnchanged,
		},
	}
	document, secrets, err := buildBrowserStageDocument(base, patches)
	if err != nil {
		t.Fatal(err)
	}
	if len(document.Providers) != len(base.Providers) || len(secrets) != len(base.Providers) {
		t.Fatalf("stage document/secrets count = %d/%d", len(document.Providers), len(secrets))
	}
	for index, provider := range document.Providers {
		original := base.Providers[index]
		if provider.Key != original.Key || provider.Kind != original.Kind || provider.Location != original.Location ||
			provider.CredentialSlotID != original.CredentialSlotID || string(provider.Spaces[0].Preprocessing) != string(original.Spaces[0].Preprocessing) {
			t.Fatalf("stage changed immutable provider fields: got %#v want %#v", provider, original)
		}
	}
	actions := make(map[string]settings.BrowserSecretStageInput, len(secrets))
	for _, secret := range secrets {
		actions[secret.SecretSlotID] = secret
	}
	if actions["11111111-1111-4111-8111-111111111111"].Action != settings.BrowserCredentialRotate ||
		string(actions["11111111-1111-4111-8111-111111111111"].Plaintext) != "new-alpha" ||
		actions["22222222-2222-4222-8222-222222222222"].Action != settings.BrowserCredentialUnchanged {
		t.Fatalf("secret action mapping is invalid")
	}
	if _, _, err := buildBrowserStageDocument(base, append(patches, patches[0])); err == nil {
		t.Fatal("stage accepted an added provider")
	}
}

func TestBrowserStageProjectionUsesPersistedCanonicalDocument(t *testing.T) {
	t.Parallel()
	document, _, err := buildBrowserStageDocument(testDocument(), []BrowserProviderStage{
		{
			Key: "alpha", DisplayName: "Alpha", Endpoint: "https://127.0.0.1:18097", RequestTimeout: "90s",
			MaxImageBytes: 1 << 20, CredentialAction: BrowserCredentialUnchanged,
		},
		{
			Key: "zeta", DisplayName: "Zeta", Endpoint: "https://zeta.example", RequestTimeout: "30s",
			MaxImageBytes: 1 << 20, CredentialAction: BrowserCredentialUnchanged,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := CanonicalizeDocument(document)
	if err != nil {
		t.Fatal(err)
	}
	persisted, err := DecodeDocument(canonical.JSON())
	if err != nil {
		t.Fatal(err)
	}
	fingerprintOne := "44444444-4444-4444-8444-444444444444"
	fingerprintTwo := "55555555-5555-4555-8555-555555555555"
	createdAt := time.Unix(3, 0).UTC()
	states := map[string]settings.BrowserRuntimeCredentialMetadata{
		"11111111-1111-4111-8111-111111111111": {State: "set", Fingerprint: &fingerprintOne, CreatedAt: &createdAt},
		"22222222-2222-4222-8222-222222222222": {State: "set", Fingerprint: &fingerprintTwo, CreatedAt: &createdAt},
	}
	projection, err := browserRevisionProjection(settings.RuntimeRevision{
		ID: "33333333-3333-4333-8333-333333333333", CreationSequence: 5, CreatedAt: createdAt,
	}, persisted, states, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if projection.Providers[0].RequestTimeout != "1m30s" {
		t.Fatalf("stage projection timeout = %q, want canonical 1m30s", projection.Providers[0].RequestTimeout)
	}
}

func TestBrowserRevisionProjectionExcludesDocumentAndSlotFacts(t *testing.T) {
	t.Parallel()
	document := testDocument()
	revision := settings.RuntimeRevision{
		ID: "33333333-3333-4333-8333-333333333333", CreationSequence: 4,
		CreatedAt: time.Unix(1, 0).UTC(), Document: []byte(`{"must_not":"be_used"}`),
	}
	fingerprint := "44444444-4444-4444-8444-444444444444"
	createdAt := time.Unix(2, 0).UTC()
	states := map[string]settings.BrowserRuntimeCredentialMetadata{
		"11111111-1111-4111-8111-111111111111": {State: "set", Fingerprint: &fingerprint, CreatedAt: &createdAt},
		"22222222-2222-4222-8222-222222222222": {State: "unset"},
	}
	projection, err := browserRevisionProjection(revision, document, states, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"credential_slot_id", "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "normalization", "resize", "must_not", "adapter_build", "material_version"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("browser projection exposed %q: %s", forbidden, encoded)
		}
	}
	if !strings.Contains(string(encoded), "preprocessing_digest") || !strings.Contains(string(encoded), "credential_state") {
		t.Fatalf("browser projection omitted safe profile state: %s", encoded)
	}
	if !strings.Contains(string(encoded), fingerprint) || !strings.Contains(string(encoded), "adapter_unavailable") {
		t.Fatalf("browser projection omitted safe credential/build state: %s", encoded)
	}
}

func TestNewServiceAllowsBrowserRecoveryBuildAndRejectsUntrustedOperations(t *testing.T) {
	t.Parallel()
	settingsRepository := &settings.Repository{}
	searchRepository := &search.Repository{}

	emptyBuild, err := NewService(settingsRepository, searchRepository, "")
	if err != nil {
		t.Fatalf("NewService(empty build) error = %v", err)
	}
	if _, err := NewService(settingsRepository, searchRepository, "Runtime Build!"); !errors.Is(err, ErrAdapterBuildProvenance) {
		t.Fatalf("NewService(invalid build) error = %v, want ErrAdapterBuildProvenance", err)
	}
	if _, err := NewService(settingsRepository, searchRepository, "runtimeconfig.test.v1"); err != nil {
		t.Fatalf("NewService(valid build) error = %v", err)
	}
	if _, err := emptyBuild.ValidateBrowser(context.Background(), "", "", "", "test"); !errors.Is(err, ErrAdapterBuildProvenance) {
		t.Fatalf("ValidateBrowser(empty build) error = %v, want ErrAdapterBuildProvenance", err)
	}
	if _, err := emptyBuild.ActivateBrowser(context.Background(), "", "", 0, "", 0, "", "test"); !errors.Is(err, ErrAdapterBuildProvenance) {
		t.Fatalf("ActivateBrowser(empty build) error = %v, want ErrAdapterBuildProvenance", err)
	}
}

func TestSafeActivationErrorPreservesOnlySafeSentinels(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		input error
		want  error
	}{
		{name: "invalid input", input: fmt.Errorf("candidate: %w", settings.ErrInvalidInput), want: settings.ErrInvalidInput},
		// Candidate loading maps a missing exact revision to ErrConflict; retain
		// this defensive case for another safe activation seam that returns 404.
		{name: "defensive not found passthrough", input: fmt.Errorf("activation: %w", settings.ErrNotFound), want: settings.ErrNotFound},
		{name: "forbidden", input: fmt.Errorf("candidate: %w", settings.ErrForbidden), want: settings.ErrForbidden},
		{name: "settings conflict", input: fmt.Errorf("activation: %w", settings.ErrConflict), want: settings.ErrConflict},
		{name: "search conflict", input: fmt.Errorf("sync: %w", search.ErrConflict), want: search.ErrConflict},
		{name: "private provider error", input: errors.New("provider returned a private endpoint detail"), want: ErrActivationFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := safeActivationError(test.input); !errors.Is(got, test.want) || got != test.want {
				t.Fatalf("safeActivationError(%v) = %v, want %v", test.input, got, test.want)
			}
		})
	}
}
