package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
)

const (
	testAdministratorID = "11111111-1111-1111-8111-111111111111"
	testSecretSlotID    = "22222222-2222-2222-8222-222222222222"
)

func TestRunSettingsRejectsInvalidArgumentsBeforeConfiguration(t *testing.T) {
	// Do not parallelize: the deliberately invalid environment proves these
	// parser failures return before config.Load can read process configuration.
	t.Setenv("CARLINA_ENVIRONMENT", "not-a-valid-environment")

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing target", args: nil, want: "requires a target"},
		{name: "unknown target", args: []string{"/private/manifest.json"}, want: "unsupported settings target"},
		{name: "import missing actor", args: []string{"import-provider-manifest", "--file", "/private/manifest.json"}, want: "--actor-user-id"},
		{name: "import missing file", args: []string{"import-provider-manifest", "--actor-user-id", testAdministratorID}, want: "--file is required"},
		{name: "import bad timeout", args: []string{"import-provider-manifest", "--actor-user-id", testAdministratorID, "--file", "/private/manifest.json", "--timeout", "0s"}, want: "--timeout"},
		{name: "validate missing revision", args: []string{"validate", "--actor-user-id", testAdministratorID}, want: "--revision-id"},
		{name: "activate missing validation", args: []string{"activate", "--actor-user-id", testAdministratorID, "--revision-id", testAdministratorID, "--expected-generation", "0"}, want: "--validation-id"},
		{name: "activate bad generation", args: []string{"activate", "--actor-user-id", testAdministratorID, "--revision-id", testAdministratorID, "--validation-id", "1"}, want: "--expected-generation"},
		{name: "status bad timeout", args: []string{"status", "--timeout", "0s"}, want: "--timeout"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := runSettings(test.args, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("runSettings(%q) error = %v, want containing %q", test.args, err, test.want)
			}
			if strings.Contains(err.Error(), "/private/") {
				t.Fatalf("runSettings(%q) leaked a protected path in %q", test.args, err)
			}
		})
	}
}

func TestRuntimeCommandProjectionsLeaveSecretsOut(t *testing.T) {
	t.Parallel()
	result := runtimeconfig.ImportResult{
		RevisionID:       testAdministratorID,
		CreationSequence: 3,
		RuntimeDigest:    strings.Repeat("a", 64),
		CreatedAt:        time.Unix(0, 0).UTC(),
		Slots: []runtimeconfig.SlotProjection{{
			ProviderKey: "openclip", SlotID: testSecretSlotID, State: "set",
		}},
	}
	encoded, err := json.Marshal(safeImportProjection(result))
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, forbidden := range []string{"/private/manifest.json", "secret", "fingerprint", "material_version", testSecretSlotID} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("safe import JSON = %q, contains %q", text, forbidden)
		}
	}
	activation := safeActivationProjection(runtimeconfig.ActivationResult{
		ActivationGeneration: 7,
		RevisionID:           testAdministratorID,
		RuntimeDigest:        strings.Repeat("b", 64),
		DefinitionSetDigest:  strings.Repeat("c", 64),
	})
	if activation.RestartRequired || activation.ActivationGeneration != 7 || activation.RevisionID != testAdministratorID {
		t.Fatalf("safe activation projection = %+v", activation)
	}
	encoded, err = json.Marshal(activation)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"restart_required":false`) {
		t.Fatalf("safe activation JSON = %q, want generation-aware hot refresh", encoded)
	}
}

func TestProductionCommandFilesUseTheCredentialAuthority(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"main.go", "settings.go", "worker.go", "doctor_embeddings.go"} {
		contents, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{
			"identity.LoadCredentialCipher(", "identity.NewCredentialKeyring(",
		} {
			if strings.Contains(string(contents), forbidden) {
				t.Fatalf("%s retains active-only credential construction %q", name, forbidden)
			}
		}
	}
	for _, name := range []string{"settings.go"} {
		contents, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if count := strings.Count(string(contents), "identity.LoadCredentialKeyring("); count != 1 {
			t.Fatalf("%s credential keyring load count = %d, want exactly one", name, count)
		}
		if !strings.Contains(string(contents), "cfg.CredentialPreviousKeysFile") {
			t.Fatalf("%s does not propagate the configured previous-key manifest", name)
		}
		if count := strings.Count(string(contents), "credentialkeys.NewService("); count != 1 {
			t.Fatalf("%s credential authority construction count = %d, want exactly one", name, count)
		}
	}

	settingsSource, err := os.ReadFile("settings.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range []string{
		"jobs.New(pool, jobOptions)",
		"context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
	} {
		if count := strings.Count(string(settingsSource), call); count != 1 {
			t.Fatalf("settings runtime %s count = %d, want exactly one", call, count)
		}
	}
	assertGallerydSourceOrder(t, string(settingsSource),
		"identity.LoadCredentialKeyring(",
		"jobs.New(pool, jobOptions)",
		"credentialkeys.NewService(",
		"context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
		"search.NewRepository(",
		"settings.NewRepository(",
		"runtimeconfig.NewResolver(",
	)

	workerSource, err := os.ReadFile("worker.go")
	if err != nil {
		t.Fatal(err)
	}
	sourceWorker := gallerydFunctionSource(t, string(workerSource), "func runSourceWorker(", "func runMediaWorkerBatches(")
	for _, call := range []string{
		"identity.LoadCredentialKeyring(",
		"jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})",
		"credentialkeys.NewService(",
		"context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
	} {
		if count := strings.Count(sourceWorker, call); count != 1 {
			t.Fatalf("source worker %s count = %d, want exactly one", call, count)
		}
	}
	if strings.Contains(sourceWorker, "nextcloud.NewClient(") {
		t.Fatal("source worker retains a raw Nextcloud client construction")
	}
	if count := strings.Count(sourceWorker, "nextcloud.NewOriginGate("); count != 1 {
		t.Fatalf("source worker nextcloud.NewOriginGate count = %d, want exactly one", count)
	}
	assertGallerydSourceOrder(t, sourceWorker,
		"identity.LoadCredentialKeyring(",
		"jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})",
		"credentialkeys.NewService(",
		"context.WithTimeout(ctx, cfg.CredentialAuthorityTimeout)",
		"credentialKeyAuthority.Synchronize(synchronizeContext)",
		"identity.NewWithOptions(",
		"nextcloud.NewOriginGate(pool, cfg.NextcloudRequestTimeout, nextcloudRuntime.OriginRevisionID)",
		"gallerysource.NewRepository(",
		"gallerysource.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudOriginGate, options)",
	)
	mediaWorker := gallerydFunctionSource(t, string(workerSource), "func runMediaWorker(", "func runSourceWorker(")
	for _, forbidden := range []string{"identity.LoadCredentialKeyring(", "credentialkeys.NewService(", ".Synchronize(ctx)"} {
		if strings.Contains(mediaWorker, forbidden) {
			t.Fatalf("media worker unexpectedly depends on credential authority through %q", forbidden)
		}
	}
}

func assertGallerydSourceOrder(t *testing.T, source string, calls ...string) {
	t.Helper()
	from := 0
	for _, call := range calls {
		index := strings.Index(source[from:], call)
		if index < 0 {
			t.Fatalf("source does not contain %q", call)
		}
		from += index + len(call)
	}
}

func gallerydFunctionSource(t *testing.T, source, start, end string) string {
	t.Helper()
	startIndex := strings.Index(source, start)
	if startIndex < 0 {
		t.Fatalf("source does not contain function start %q", start)
	}
	endIndex := strings.Index(source[startIndex:], end)
	if endIndex < 0 {
		t.Fatalf("source does not contain function end %q", end)
	}
	return source[startIndex : startIndex+endIndex]
}
