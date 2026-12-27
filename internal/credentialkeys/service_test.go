package credentialkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const testInstallationID = "018f0c6e-6e55-7c68-91cc-9f50c5f09ba8"

func TestCanonicalAttestationIsClosedAndPurposeBound(t *testing.T) {
	t.Parallel()
	value := authority{
		installationID: testInstallationID,
		generation:     7,
		activeKeyID:    "authority-active",
	}
	purpose, plaintext, err := canonicalAttestation(value)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(plaintext)
	if want := "credential-key:attestation:" + testInstallationID + ":generation:7:active:authority-active"; purpose != want {
		t.Fatalf("purpose = %q, want %q", purpose, want)
	}
	if want := `{"schema_version":1,"installation_id":"018f0c6e-6e55-7c68-91cc-9f50c5f09ba8","key_generation":7,"active_key_id":"authority-active"}`; string(plaintext) != want {
		t.Fatalf("canonical plaintext = %q, want %q", plaintext, want)
	}

	cipher, err := identity.NewCredentialCipher("authority-active", bytes.Repeat([]byte{0x6a}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := keyring.Seal(purpose, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	defer envelope.Wipe()
	envelope.Ciphertext[len(envelope.Ciphertext)-1] ^= 0x01
	opened, err := keyring.Open(purpose, envelope.KeyID, envelope.Nonce, envelope.Ciphertext)
	if err == nil || opened != nil {
		t.Fatalf("tampered canonical attestation open = %q, %v; want closed failure", opened, err)
	}
}

func TestSafeProjectionsAndErrorsDoNotExposeCredentialMaterial(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 8, 11, 12, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	projection := struct {
		Status   Status   `json:"status"`
		Rotation Rotation `json:"rotation"`
	}{
		Status: Status{
			Initialized: true, Generation: 2, ConfiguredAuthorityMatches: true,
			ReferencedKeyCount: 2, MissingReferencedKeyCount: 0,
			RetiredPreviousKeyCount: 0, AttestationReady: true,
			CurrentRewrap: &RewrapStatus{State: "running", CreatedAt: started, UpdatedAt: started, StartedAt: &started},
		},
		Rotation: Rotation{
			Generation: 3,
			Rewrap:     RewrapStatus{State: "queued", CreatedAt: started, UpdatedAt: finished},
		},
	}
	document, err := json.Marshal(projection)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"authority-active", "authority-previous", "/protected/key", "ciphertext", "nonce",
		"idempotency", "payload", "job_id", testInstallationID,
	} {
		if strings.Contains(string(document), forbidden) {
			t.Fatalf("safe JSON disclosed %q: %s", forbidden, document)
		}
	}
	for _, err := range []error{
		ErrInvalidInput, ErrForbidden, ErrUnavailable, ErrConfigurationMismatch,
		ErrReferencedKeyUnavailable, ErrRetiredPreviousKey, ErrAttestationInvalid,
		ErrGenerationConflict, ErrAlreadyCurrent, ErrSourceKeyUnavailable,
		ErrTargetKeyRetired, ErrRetirementIncomplete, ErrRewrapInProgress,
	} {
		if !errors.Is(err, err) {
			t.Fatalf("sentinel error %v does not match itself", err)
		}
		for _, forbidden := range []string{"authority-active", "/protected/key", "ciphertext", "nonce"} {
			if strings.Contains(err.Error(), forbidden) {
				t.Fatalf("sentinel error disclosed %q: %v", forbidden, err)
			}
		}
	}
}

func TestSetSynchronizationLockTimeoutUsesDeadlineAndParameterizedSetting(t *testing.T) {
	t.Parallel()

	withoutDeadline := &recordingLockTimeoutSetter{}
	if err := setSynchronizationLockTimeout(context.Background(), withoutDeadline); err != nil {
		t.Fatalf("setSynchronizationLockTimeout(no deadline) = %v", err)
	}
	if withoutDeadline.calls != 0 {
		t.Fatalf("setSynchronizationLockTimeout(no deadline) calls = %d, want 0", withoutDeadline.calls)
	}

	expiredContext, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	expired := &recordingLockTimeoutSetter{}
	if err := setSynchronizationLockTimeout(expiredContext, expired); err != nil {
		t.Fatalf("setSynchronizationLockTimeout(expired deadline) = %v", err)
	}
	if expired.calls != 1 || expired.statement != "SELECT set_config('lock_timeout', $1, true)" {
		t.Fatalf("expired timeout statement = calls:%d statement:%q", expired.calls, expired.statement)
	}
	if len(expired.arguments) != 1 || expired.arguments[0] != "1ms" {
		t.Fatalf("expired timeout arguments = %#v, want [1ms]", expired.arguments)
	}

	boundedContext, cancelBounded := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelBounded()
	bounded := &recordingLockTimeoutSetter{}
	if err := setSynchronizationLockTimeout(boundedContext, bounded); err != nil {
		t.Fatalf("setSynchronizationLockTimeout(bounded deadline) = %v", err)
	}
	if len(bounded.arguments) != 1 {
		t.Fatalf("bounded timeout arguments = %#v, want one argument", bounded.arguments)
	}
	value, ok := bounded.arguments[0].(string)
	if !ok || !strings.HasSuffix(value, "ms") {
		t.Fatalf("bounded timeout argument = %#v, want millisecond string", bounded.arguments[0])
	}
	milliseconds, err := strconv.ParseInt(strings.TrimSuffix(value, "ms"), 10, 64)
	if err != nil || milliseconds < 1 || milliseconds > 100 {
		t.Fatalf("bounded timeout setting = %q, want integer within [1,100]ms", value)
	}
}

type recordingLockTimeoutSetter struct {
	calls     int
	statement string
	arguments []any
	err       error
}

func (setter *recordingLockTimeoutSetter) Exec(_ context.Context, statement string, arguments ...any) (pgconn.CommandTag, error) {
	setter.calls++
	setter.statement = statement
	setter.arguments = append([]any(nil), arguments...)
	return pgconn.CommandTag{}, setter.err
}

func TestOperatorInputAndPayloadAreBounded(t *testing.T) {
	t.Parallel()
	if !validRequestID("rotation-20260811") {
		t.Fatal("valid request ID was rejected")
	}
	for _, value := range []string{"", " request", "request ", "request\nline", strings.Repeat("a", 129)} {
		if validRequestID(value) {
			t.Fatalf("invalid request ID %q was accepted", value)
		}
	}
	payload, err := rewrapPayload("source-key", "target-key", 2)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"schema_version":1,"source_key_id":"source-key","target_key_id":"target-key","target_key_generation":2}`; string(payload) != want {
		t.Fatalf("rewrap payload = %s, want %s", payload, want)
	}
}
