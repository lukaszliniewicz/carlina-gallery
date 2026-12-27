package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
)

func TestCanonicalDocumentIsStableAcrossEquivalentJSON(t *testing.T) {
	t.Parallel()
	first, err := CanonicalizeDocumentJSON([]byte(`{"b":1.0,"a":[true,null,"x"]}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := CanonicalizeDocumentJSON([]byte(` { "a" : [ true , null , "x" ], "b":1e0 } `))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(first.JSON()), `{"a":[true,null,"x"],"b":1}`; got != want {
		t.Fatalf("canonical JSON = %s, want %s", got, want)
	}
	if first.Digest() != second.Digest() || string(first.JSON()) != string(second.JSON()) {
		t.Fatalf("equivalent JSON was not stable: first=%s second=%s", first.JSON(), second.JSON())
	}
	typed, err := CanonicalizeTypedDocument(struct {
		A string `json:"a"`
		B int    `json:"b"`
	}{A: "value", B: 2})
	if err != nil || string(typed.JSON()) != `{"a":"value","b":2}` {
		t.Fatalf("CanonicalizeTypedDocument() = %s, %v", typed.JSON(), err)
	}
}

func TestBrowserRuntimeEndpointsBySlotReadsOnlyStableEndpointFacts(t *testing.T) {
	t.Parallel()
	endpoints, err := browserRuntimeEndpointsBySlot([]byte(`{
		"domain":"carlina.embedding-runtime.v1",
		"providers":[
			{"credential_slot_id":"11111111-1111-4111-8111-111111111111","endpoint":"https://alpha.example"},
			{"credential_slot_id":"22222222-2222-4222-8222-222222222222","endpoint":""}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(endpoints, map[string]string{
		"11111111-1111-4111-8111-111111111111": "https://alpha.example",
		"22222222-2222-4222-8222-222222222222": "",
	}) {
		t.Fatalf("browser endpoints = %#v", endpoints)
	}
	if _, err := browserRuntimeEndpointsBySlot([]byte(`{
		"providers":[
			{"credential_slot_id":"11111111-1111-4111-8111-111111111111","endpoint":"https://alpha.example"},
			{"credential_slot_id":"11111111-1111-4111-8111-111111111111","endpoint":"https://bravo.example"}
		]
	}`)); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("duplicate browser endpoint error = %v, want ErrInvalidInput", err)
	}
}

func TestCanonicalDocumentRejectsAdversarialInput(t *testing.T) {
	t.Parallel()
	deep := strings.Repeat(`{"x":`, maximumDocumentDepth) + `0` + strings.Repeat(`}`, maximumDocumentDepth)
	tooLarge := `{"x":"` + strings.Repeat("a", maximumDocumentBytes) + `"}`
	invalidUTF8 := append([]byte(`{"x":"`), 0xff)
	invalidUTF8 = append(invalidUTF8, []byte(`"}`)...)
	tests := []struct {
		name string
		raw  []byte
	}{
		{name: "non-object", raw: []byte(`[1,2]`)},
		{name: "duplicate key", raw: []byte(`{"x":1,"x":2}`)},
		{name: "trailing value", raw: []byte(`{"x":1} {}`)},
		{name: "invalid UTF-8", raw: invalidUTF8},
		{name: "non-finite", raw: []byte(`{"x":NaN}`)},
		{name: "too deep", raw: []byte(deep)},
		{name: "too large", raw: []byte(tooLarge)},
		{name: "exponent bomb", raw: []byte(`{"x":1e999999}`)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := CanonicalizeDocumentJSON(test.raw)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("CanonicalizeDocumentJSON(%q) error = %v, want ErrInvalidInput", test.raw, err)
			}
		})
	}
}

func TestSecretMaterialSetDigestUsesStableReferencePayload(t *testing.T) {
	t.Parallel()
	references, digest, err := normalizeSecretMaterialReferences([]SecretMaterialReference{
		{SecretSlotID: "22222222-2222-4222-8222-222222222222", MaterialVersion: 1},
		{SecretSlotID: "11111111-1111-4111-8111-111111111111", MaterialVersion: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := references[0].SecretSlotID, "11111111-1111-4111-8111-111111111111"; got != want {
		t.Fatalf("first sorted secret slot = %q, want %q", got, want)
	}
	expected, err := CanonicalizeDocumentJSON([]byte(`{"domain":"carlina.runtime-secret-material-set.v1","materials":[{"material_version":2,"secret_slot_id":"11111111-1111-4111-8111-111111111111"},{"material_version":1,"secret_slot_id":"22222222-2222-4222-8222-222222222222"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if digest != expected.Digest() {
		t.Fatalf("secret material set digest = %q, want %q", digest, expected.Digest())
	}

	_, zeroDigest, err := normalizeSecretMaterialReferences(nil)
	if err != nil {
		t.Fatal(err)
	}
	zeroExpected, err := CanonicalizeDocumentJSON([]byte(`{"domain":"carlina.runtime-secret-material-set.v1","materials":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if zeroDigest != zeroExpected.Digest() {
		t.Fatalf("zero-reference digest = %q, want %q", zeroDigest, zeroExpected.Digest())
	}
}

func TestRuntimePrimitiveFormattingIsRedacted(t *testing.T) {
	t.Parallel()
	material := RuntimeSecretMaterial{
		secretSlotID:    "11111111-1111-4111-8111-111111111111",
		purpose:         "embedding.api_key",
		kind:            "api_key",
		materialVersion: 2,
		plaintext:       []byte("must-not-be-rendered"),
	}
	candidate := ActivationCandidate{
		actorUserID:         "22222222-2222-4222-8222-222222222222",
		adapterBuild:        "runtime-primitives-v1",
		revisionID:          "33333333-3333-4333-8333-333333333333",
		definitionSetDigest: strings.Repeat("d", 64),
	}
	runtime := newActiveResolvedRuntime(RuntimeRevision{
		ID:       "44444444-4444-4444-8444-444444444444",
		Digest:   strings.Repeat("c", 64),
		Document: json.RawMessage(`{"domain":"safe"}`),
	}, 7, strings.Repeat("c", 64), strings.Repeat("d", 64), "runtime-primitives-v1")
	for _, value := range []any{material, candidate, runtime} {
		encoded, err := json.Marshal(value)
		if err != nil || string(encoded) != "{}" {
			t.Fatalf("JSON(%T) = %s, %v; internal primitive must not be an API DTO", value, encoded, err)
		}
		for _, rendered := range []string{
			fmt.Sprint(value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value),
		} {
			for _, forbidden := range []string{"must-not-be-rendered", "embedding.api_key", "runtime-primitives-v1", "22222222", "33333333", "44444444"} {
				if strings.Contains(rendered, forbidden) {
					t.Fatalf("formatting %q disclosed %q", rendered, forbidden)
				}
			}
		}
	}
	returnedRevision := runtime.Revision()
	returnedRevision.Document[0] = '['
	if got := string(runtime.Revision().Document); got != `{"domain":"safe"}` {
		t.Fatalf("ResolvedRuntime.Revision() exposed mutable document bytes: %s", got)
	}
	if got := runtime.AdapterBuild(); got != "runtime-primitives-v1" {
		t.Fatalf("ResolvedRuntime.AdapterBuild() = %q", got)
	}
}

func TestRuntimeImportInputRedactsBorrowedPlaintext(t *testing.T) {
	t.Parallel()
	plaintext := []byte("runtime-import-plaintext-must-not-render")
	slot := RuntimeImportSecretSlotInput{
		Key: "runtime-import-slot", Purpose: "embedding.api_key", Kind: "api_key", Plaintext: plaintext,
	}
	input := StageRuntimeImportInput{
		SchemaVersion: 1,
		Slots:         []RuntimeImportSecretSlotInput{slot},
		BuildDocument: func(map[string]string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
	}
	for _, value := range []any{slot, input} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("JSON(%T) error = %v", value, err)
		}
		for _, rendered := range []string{string(encoded), fmt.Sprint(value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value)} {
			if strings.Contains(rendered, string(plaintext)) {
				t.Fatalf("runtime import formatting disclosed borrowed plaintext: %q", rendered)
			}
		}
	}
	if string(plaintext) != "runtime-import-plaintext-must-not-render" {
		t.Fatal("redaction test unexpectedly mutated caller-owned plaintext")
	}

	normalized, err := normalizeRuntimeImportSlots([]RuntimeImportSecretSlotInput{
		{Key: "runtime-import-z", Purpose: "embedding.api_key", Kind: "api_key", Plaintext: plaintext},
		{Key: "runtime-import-a", Purpose: "embedding.api_key", Kind: "api_key"},
	})
	if err != nil || len(normalized) != 2 || normalized[0].Key != "runtime-import-a" || normalized[1].Key != "runtime-import-z" {
		t.Fatalf("normalizeRuntimeImportSlots() = %+v, %v", normalized, err)
	}
	discardRuntimeImportSlotHeaders(normalized)
	if string(plaintext) != "runtime-import-plaintext-must-not-render" {
		t.Fatal("discardRuntimeImportSlotHeaders unexpectedly wiped caller-owned plaintext")
	}
}

func TestBrowserStageInputRedactsBorrowedPlaintext(t *testing.T) {
	t.Parallel()
	plaintext := []byte("browser-settings-plaintext-must-not-render")
	input := StageBrowserRuntimeInput{
		ExpectedActivationGeneration: 3,
		ExpectedBaseRevisionID:       "11111111-1111-4111-8111-111111111111",
		SchemaVersion:                1,
		Secrets: []BrowserSecretStageInput{{
			SecretSlotID: "22222222-2222-4222-8222-222222222222", Action: BrowserCredentialRotate, Plaintext: plaintext,
		}},
	}
	for _, value := range []any{input, input.Secrets[0]} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("JSON(%T) error = %v", value, err)
		}
		for _, rendered := range []string{string(encoded), fmt.Sprint(value), fmt.Sprintf("%+v", value), fmt.Sprintf("%#v", value)} {
			if strings.Contains(rendered, string(plaintext)) {
				t.Fatalf("browser stage formatting disclosed plaintext: %q", rendered)
			}
		}
	}
	if string(plaintext) != "browser-settings-plaintext-must-not-render" {
		t.Fatal("settings redaction unexpectedly mutated caller-owned plaintext")
	}
}

func TestInitialBrowserRuntimeStageInputRedactsAndInvalidInputWipesCredential(t *testing.T) {
	t.Parallel()
	credential := []byte("initial-browser-runtime-credential-must-not-render")
	input := InitialBrowserRuntimeStageInput{
		Preset:        InitialBrowserRuntimePresetVertex,
		Credential:    credential,
		BuildDocument: func(string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, rendered := range []string{string(encoded), fmt.Sprint(input), fmt.Sprintf("%+v", input), fmt.Sprintf("%#v", input)} {
		if strings.Contains(rendered, string(credential)) {
			t.Fatalf("initial browser runtime input disclosed credential: %q", rendered)
		}
	}
	oversized := make([]byte, 16_369)
	copy(oversized, credential)
	_, err = (&Repository{}).StageBrowserRuntimeInitial(context.Background(), "", "", InitialBrowserRuntimeStageInput{
		Preset:        InitialBrowserRuntimePresetVertex,
		Credential:    oversized,
		BuildDocument: func(string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
	}, "")
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid initial browser stage error = %v, want ErrInvalidInput", err)
	}
	for _, value := range oversized {
		if value != 0 {
			t.Fatal("invalid initial browser stage did not wipe borrowed credential")
		}
	}
}

func TestRequireAdministratorRejectsInvalidIDBeforeDatabaseAccess(t *testing.T) {
	t.Parallel()
	if err := (&Repository{}).RequireAdministrator(context.Background(), "not-a-settings-uuid"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("RequireAdministrator() error = %v, want ErrForbidden", err)
	}
}

func TestLockActivationCandidateLocksGlobalFencesBeforeAdminValidation(t *testing.T) {
	t.Parallel()
	transaction := &lockOrderTransaction{}
	_, err := (&Repository{}).lockActivationCandidate(context.Background(), transaction,
		"not-a-settings-uuid", 0, "11111111-1111-4111-8111-111111111111", 1, "runtime-primitives-v1")
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("LockActivationCandidate() error = %v, want ErrForbidden", err)
	}
	if got, want := strings.Join(transaction.calls, ","), "advisory,installation"; got != want {
		t.Fatalf("activation candidate lock order = %q, want %q", got, want)
	}
}

type publicRuntimeActivator interface {
	ActivateRuntime(context.Context, string, int64, string, int64, string, string, string, string,
		func(context.Context, database.Transaction, ActivationCandidate) (string, error),
	) error
}

var _ publicRuntimeActivator = (*Repository)(nil)

func TestActivationTransactionIsTheOnlyPublicActivationSeam(t *testing.T) {
	t.Parallel()
	typeOfRepository := reflect.TypeOf(&Repository{})
	for _, forbidden := range []string{"LockActivationCandidate", "FinalizeActivation"} {
		if _, exposed := typeOfRepository.MethodByName(forbidden); exposed {
			t.Fatalf("Repository unexpectedly exposes %s", forbidden)
		}
	}
	if _, exposed := typeOfRepository.MethodByName("ActivateRuntime"); !exposed {
		t.Fatal("Repository does not expose ActivateRuntime")
	}
	var transaction database.Transaction = &activationTransaction{}
	if _, exposesLifecycle := transaction.(interface{ Commit(context.Context) error }); exposesLifecycle {
		t.Fatal("activation callback transaction exposes Commit")
	}
	if _, exposesLifecycle := transaction.(interface{ Rollback(context.Context) error }); exposesLifecycle {
		t.Fatal("activation callback transaction exposes Rollback")
	}
}

type lockOrderTransaction struct {
	calls []string
}

func (transaction *lockOrderTransaction) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(query, "pg_advisory_xact_lock") {
		transaction.calls = append(transaction.calls, "advisory")
		return pgconn.NewCommandTag("SELECT 1"), nil
	}
	return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec query")
}

func (transaction *lockOrderTransaction) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, fmt.Errorf("unexpected Query call")
}

func (transaction *lockOrderTransaction) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	if strings.Contains(query, "FROM carlina.installation") {
		transaction.calls = append(transaction.calls, "installation")
		return lockOrderRow{scan: func(destination ...any) error {
			if len(destination) != 2 {
				return fmt.Errorf("installation scan destinations = %d, want 2", len(destination))
			}
			generation, generationOK := destination[0].(*int64)
			manifestGeneration, manifestGenerationOK := destination[1].(*int64)
			if !generationOK || !manifestGenerationOK {
				return fmt.Errorf("installation scan has unexpected destination types")
			}
			*generation = 0
			*manifestGeneration = 0
			return nil
		}}
	}
	return lockOrderRow{scan: func(...any) error { return fmt.Errorf("unexpected QueryRow call") }}
}

type lockOrderRow struct {
	scan func(...any) error
}

func (row lockOrderRow) Scan(destination ...any) error {
	return row.scan(destination...)
}

func TestInitialBrowserRuntimePresetCredentialBoundsAndWipe(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ preset, credential string }{
		{"", strings.Repeat("a", 32)}, {"unknown", strings.Repeat("a", 32)},
		{InitialBrowserRuntimePresetSigLIP2CPU, "short"},
		{InitialBrowserRuntimePresetSigLIP2CPU, strings.Repeat(" ", 32)},
		{InitialBrowserRuntimePresetSigLIP2CPU, strings.Repeat("a", 4097)},
		{InitialBrowserRuntimePresetSigLIP2CPU, strings.Repeat("a", 32) + "\r"},
		{InitialBrowserRuntimePresetSigLIP2CPU, strings.Repeat("a", 32) + "\n"},
		{InitialBrowserRuntimePresetSigLIP2CPU, strings.Repeat("a", 32) + "\x00"},
	} {
		credential := []byte(test.credential)
		_, err := (&Repository{}).StageBrowserRuntimeInitial(context.Background(), "", "", InitialBrowserRuntimeStageInput{
			Preset: test.preset, Credential: credential,
			BuildDocument: func(string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
		}, "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid initial preset credential error = %v", err)
		}
		for _, value := range credential {
			if value != 0 {
				t.Fatal("rejected credential was not wiped")
			}
		}
	}
	for _, preset := range []string{InitialBrowserRuntimePresetSigLIP2CPU, InitialBrowserRuntimePresetVertex} {
		if !ValidInitialBrowserRuntimeCredential(preset, []byte(strings.Repeat("a", 32))) {
			t.Fatal("valid preset credential rejected")
		}
	}
}
