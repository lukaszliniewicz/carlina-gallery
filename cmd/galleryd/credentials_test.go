package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const credentialCommandTestAdministratorID = "11111111-1111-1111-8111-111111111111"

func TestCredentialCommandDispatchUsageAndArgumentRedaction(t *testing.T) {
	// Do not parallelize: the deliberately invalid configuration proves all
	// parser failures return before protected configuration or key I/O.
	t.Setenv("CARLINA_ENVIRONMENT", "not-a-valid-environment")

	const protectedInput = "/private/credential-proof-and-key-id"
	var stdout, stderr bytes.Buffer
	if err := runArgs([]string{"--help"}, buildinfo.New("test", "none", "unknown"), &stdout, &stderr); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("runArgs(--help) = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(stderr.String(), "galleryd credentials rotate") ||
		!strings.Contains(stderr.String(), "galleryd credentials verify-restore") {
		t.Fatalf("usage does not advertise credential commands: %q", stderr.String())
	}

	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing target", args: nil, want: "requires a target"},
		{name: "unsupported target", args: []string{protectedInput}, want: "unsupported credentials target"},
		{name: "status positional", args: []string{"status", protectedInput}, want: "does not accept positional"},
		{name: "status bad timeout", args: []string{"status", "--timeout", "0s"}, want: "--timeout"},
		{name: "status excessive timeout", args: []string{"status", "--timeout", "31m"}, want: "--timeout"},
		{name: "flag parser redacts value", args: []string{"status", "--timeout", protectedInput}, want: "arguments are invalid"},
		{name: "rotate actor", args: []string{"rotate"}, want: "--actor-user-id"},
		{name: "rotate generation", args: []string{"rotate", "--actor-user-id", credentialCommandTestAdministratorID}, want: "--expected-generation"},
		{name: "rotate source", args: []string{"rotate", "--actor-user-id", credentialCommandTestAdministratorID, "--expected-generation", "1"}, want: "--expected-source-key-id"},
		{name: "rotate request", args: []string{"rotate", "--actor-user-id", credentialCommandTestAdministratorID, "--expected-generation", "1", "--expected-source-key-id", "previous-key"}, want: "--request-id"},
		{name: "rotate source invalid", args: []string{"rotate", "--actor-user-id", credentialCommandTestAdministratorID, "--expected-generation", "1", "--expected-source-key-id", "not a key", "--request-id", "request"}, want: "--expected-source-key-id"},
		{name: "verify proof", args: []string{"verify-restore", "--proof-file", "relative-proof"}, want: "--proof-file"},
		{name: "retire generation", args: []string{"retire", "--actor-user-id", credentialCommandTestAdministratorID, "--expected-generation", "1", "--proof-file", "/private/proof", "--request-id", "request"}, want: "--expected-generation"},
		{name: "retire request", args: []string{"retire", "--actor-user-id", credentialCommandTestAdministratorID, "--expected-generation", "2", "--proof-file", "/private/proof"}, want: "--request-id"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			err := runCredentials(test.args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("runCredentials(%q) error = %v, want %q", test.args, err, test.want)
			}
			for _, output := range []string{err.Error(), stdout.String(), stderr.String()} {
				if strings.Contains(output, protectedInput) {
					t.Fatalf("credentials command disclosed protected input in %q", output)
				}
			}
		})
	}
}

func TestCredentialCommandLoadsFullAndActiveOnlyKeyringsExplicitly(t *testing.T) {
	directory := t.TempDir()
	activePath := writeCredentialCommandKey(t, directory, "active.key", 0x31)
	previousPath := writeCredentialCommandKey(t, directory, "previous.key", 0x32)
	manifestPath := filepath.Join(directory, "previous.json")
	manifest := `{"version":1,"keys":[{"key_id":"previous-key","file":"` + previousPath + `"}]}`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		CredentialKeyFile: activePath, CredentialKeyID: "active-key", CredentialPreviousKeysFile: manifestPath,
	}

	full, err := loadCredentialCommandKeyring(cfg, credentialKeyringFull)
	if err != nil {
		t.Fatal(err)
	}
	if !full.ContainsKey("active-key") || !full.ContainsKey("previous-key") || len(full.PreviousKeyIDs()) != 1 {
		t.Fatalf("full command keyring did not include active and previous keys")
	}
	activeOnly, err := loadCredentialCommandKeyring(cfg, credentialKeyringActiveOnly)
	if err != nil {
		t.Fatal(err)
	}
	if !activeOnly.ContainsKey("active-key") || activeOnly.ContainsKey("previous-key") || len(activeOnly.PreviousKeyIDs()) != 0 {
		t.Fatalf("active-only command keyring retained a previous key")
	}

	originalLoader := credentialCommandKeyringLoader
	originalPoolOpener := credentialCommandPoolOpener
	originalSchemaCheck := credentialCommandSchemaCheck
	t.Cleanup(func() {
		credentialCommandKeyringLoader = originalLoader
		credentialCommandPoolOpener = originalPoolOpener
		credentialCommandSchemaCheck = originalSchemaCheck
	})
	var modes []credentialKeyringLoadMode
	credentialCommandPoolOpener = func(context.Context, string, database.PoolSettings) (*pgxpool.Pool, error) {
		return nil, nil
	}
	credentialCommandSchemaCheck = func(context.Context, *pgxpool.Pool) error { return nil }
	credentialCommandKeyringLoader = func(_ config.Config, mode credentialKeyringLoadMode) (*identity.CredentialKeyring, error) {
		modes = append(modes, mode)
		return nil, errors.New("stop before database assembly")
	}
	for _, mode := range []credentialKeyringLoadMode{credentialKeyringFull, credentialKeyringActiveOnly} {
		if _, err := openCredentialCommandDependencies(context.Background(), cfg, mode); !errors.Is(err, errCredentialCommandKeyMaterial) {
			t.Fatalf("openCredentialCommandDependencies(%d) = %v, want key material boundary", mode, err)
		}
	}
	if len(modes) != 2 || modes[0] != credentialKeyringFull || modes[1] != credentialKeyringActiveOnly {
		t.Fatalf("credential keyring load modes = %v, want full then active-only", modes)
	}
}

func TestCredentialCommandRotatePassesExpectedSourceAndSafeProjections(t *testing.T) {
	started := time.Date(2026, 8, 11, 13, 0, 0, 0, time.UTC)
	stub := &credentialCommandServiceStub{
		rotation: credentialkeys.Rotation{
			Generation: 2,
			Rewrap: credentialkeys.RewrapStatus{
				State: "queued", CreatedAt: started, UpdatedAt: started,
			},
			Replayed: true,
		},
	}
	rotation, err := executeCredentialRotate(context.Background(), stub, credentialRotateRequest{
		ActorUserID: credentialCommandTestAdministratorID, ExpectedGeneration: 1,
		ExpectedSourceKeyID: "source-key", RequestID: "rotation-request",
	})
	if err != nil {
		t.Fatal(err)
	}
	if stub.actorUserID != credentialCommandTestAdministratorID || stub.expectedGeneration != 1 ||
		stub.expectedSourceKeyID != "source-key" || stub.requestID != "rotation-request" {
		t.Fatalf("Rotate arguments were not passed through exactly: %+v", stub)
	}
	if rotation.Generation != 2 || rotation.Rewrap.State != "queued" || !rotation.Replayed {
		t.Fatalf("safe rotation projection = %+v", rotation)
	}

	finished := started.Add(time.Minute)
	status := safeCredentialStatusProjection(credentialkeys.Status{
		Initialized: true, Generation: 2, ConfiguredAuthorityMatches: true,
		ReferencedKeyCount: 5, MissingReferencedKeyCount: 0, RetiredPreviousKeyCount: 0,
		AttestationReady: true,
		CurrentRewrap: &credentialkeys.RewrapStatus{
			State: "succeeded", CreatedAt: started, UpdatedAt: finished, StartedAt: &started, FinishedAt: &finished,
		},
	})
	verification := safeCredentialRestoreVerificationProjection(credentialkeys.RestoreVerification{
		Generation: 2, VerifiedEnvelopeCount: 5,
	})
	retirement := safeCredentialRetirementProjection(credentialkeys.Retirement{
		Generation: 2, RetiredAt: finished, Replayed: false,
	})
	document, err := json.Marshal(struct {
		Status       credentialStatusProjection              `json:"status"`
		Rotation     credentialRotationProjection            `json:"rotation"`
		Verification credentialRestoreVerificationProjection `json:"verification"`
		Retirement   credentialRetirementProjection          `json:"retirement"`
	}{status, rotation, verification, retirement})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"active-key", "source-key", "previous-key", "job_id", "payload", "idempotency", "key_id",
		"proof", "path", "database", "digest", "nonce", "ciphertext", "plaintext", "provider",
	} {
		if strings.Contains(string(document), forbidden) {
			t.Fatalf("safe credential command JSON disclosed %q: %s", forbidden, document)
		}
	}
	var text bytes.Buffer
	if err := writeCredentialStatus(&text, status, false); err != nil {
		t.Fatal(err)
	}
	if err := writeCredentialRotation(&text, rotation, false); err != nil {
		t.Fatal(err)
	}
	if err := writeCredentialRestoreVerification(&text, verification, false); err != nil {
		t.Fatal(err)
	}
	if err := writeCredentialRetirement(&text, retirement, false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text.String(), "source-key") || strings.Contains(text.String(), "active-key") {
		t.Fatalf("safe credential command text disclosed key material: %q", text.String())
	}
}

func writeCredentialCommandKey(t *testing.T, directory, name string, value byte) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, bytes.Repeat([]byte{value}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type credentialCommandServiceStub struct {
	status       credentialkeys.Status
	statusErr    error
	rotation     credentialkeys.Rotation
	rotationErr  error
	verification credentialkeys.RestoreVerification
	verifyErr    error
	retirement   credentialkeys.Retirement
	retireErr    error

	actorUserID         string
	expectedGeneration  int64
	expectedSourceKeyID string
	requestID           string
}

func (stub *credentialCommandServiceStub) Status(context.Context) (credentialkeys.Status, error) {
	return stub.status, stub.statusErr
}

func (stub *credentialCommandServiceStub) Rotate(_ context.Context, actorUserID string, expectedGeneration int64, expectedSourceKeyID, requestID string) (credentialkeys.Rotation, error) {
	stub.actorUserID = actorUserID
	stub.expectedGeneration = expectedGeneration
	stub.expectedSourceKeyID = expectedSourceKeyID
	stub.requestID = requestID
	return stub.rotation, stub.rotationErr
}

func (stub *credentialCommandServiceStub) VerifyRestoreToFile(context.Context, string) (credentialkeys.RestoreVerification, error) {
	return stub.verification, stub.verifyErr
}

func (stub *credentialCommandServiceStub) Retire(context.Context, string, int64, string, string) (credentialkeys.Retirement, error) {
	return stub.retirement, stub.retireErr
}
