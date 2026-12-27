//go:build integration

package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

const settingsIntegrationTestActiveKeyID = "settings-test-active-2026"

func TestInitialBrowserRuntimeStageAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertSettingsTestUser(t, ctx, pool, "initial.browser.admin."+suffix, "admin")
	cipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, keyring.ActiveKeyID())
	var authRevision int64
	if err := pool.QueryRow(ctx, `SELECT auth_revision FROM carlina.users WHERE user_id = $1::uuid`, adminID).Scan(&authRevision); err != nil {
		t.Fatal(err)
	}
	deniedCredential := []byte("initial-browser-runtime-denied-credential")
	_, err = repository.StageBrowserRuntimeInitial(ctx, adminID, "00000000-0000-4000-8000-000000000000", InitialBrowserRuntimeStageInput{
		Preset:        InitialBrowserRuntimePresetSigLIP2CPU,
		Credential:    deniedCredential,
		BuildDocument: func(string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
	}, "initial-browser-runtime-denied-"+suffix)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("session-fenced StageBrowserRuntimeInitial() error = %v, want ErrForbidden", err)
	}
	for _, value := range deniedCredential {
		if value != 0 {
			t.Fatal("denied initial browser runtime stage did not wipe credential")
		}
	}
	assertStageSlotAbsent(t, ctx, pool, initialBrowserRuntimeVertexSlotKey)
	assertStageRevisionCount(t, ctx, pool, 0)
	expiredSessionID := insertActivationSessionForTest(t, ctx, pool, adminID, authRevision, time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour), time.Now().UTC().Add(-30*time.Minute))
	expiredCredential := []byte("initial-browser-runtime-expired-credential")
	_, err = repository.StageBrowserRuntimeInitial(ctx, adminID, expiredSessionID, InitialBrowserRuntimeStageInput{
		Preset:        InitialBrowserRuntimePresetSigLIP2CPU,
		Credential:    expiredCredential,
		BuildDocument: func(string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
	}, "initial-browser-runtime-expired-"+suffix)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expired-session StageBrowserRuntimeInitial() error = %v, want ErrForbidden", err)
	}
	for _, value := range expiredCredential {
		if value != 0 {
			t.Fatal("expired initial browser runtime stage did not wipe credential")
		}
	}
	assertStageSlotAbsent(t, ctx, pool, initialBrowserRuntimeVertexSlotKey)
	assertStageRevisionCount(t, ctx, pool, 0)
	now := time.Now().UTC()
	sessionID := insertActivationSessionForTest(t, ctx, pool, adminID, authRevision, now, now.Add(time.Hour), now.Add(2*time.Hour))
	presets := []string{InitialBrowserRuntimePresetSigLIP2CPU, InitialBrowserRuntimePresetVertex}
	revokedSessionID := insertActivationSessionForTest(t, ctx, pool, adminID, authRevision, now, now.Add(time.Hour), now.Add(2*time.Hour))
	if _, err := pool.Exec(ctx, `UPDATE carlina.sessions SET revoked_at=clock_timestamp(),revocation_reason='test_revoked' WHERE session_id=$1::uuid`, revokedSessionID); err != nil {
		t.Fatal(err)
	}
	revokedCredential := []byte("initial-browser-runtime-revoked-credential")
	_, err = repository.StageBrowserRuntimeInitial(ctx, adminID, revokedSessionID, InitialBrowserRuntimeStageInput{
		Preset: InitialBrowserRuntimePresetSigLIP2CPU, Credential: revokedCredential, BuildDocument: func(string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
	}, "initial-revoked-"+suffix)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("revoked stage error = %v", err)
	}
	for _, value := range revokedCredential {
		if value != 0 {
			t.Fatal("revoked credential not wiped")
		}
	}
	rollbackCredential := []byte("initial-browser-runtime-rollback-credential")
	_, err = repository.StageBrowserRuntimeInitial(ctx, adminID, sessionID, InitialBrowserRuntimeStageInput{
		Preset: InitialBrowserRuntimePresetSigLIP2CPU, Credential: rollbackCredential, BuildDocument: func(string) (CanonicalDocument, error) {
			return CanonicalDocument{}, errors.New("private-builder-detail")
		},
	}, "initial-rollback-"+suffix)
	if !errors.Is(err, ErrRuntimeUse) || strings.Contains(err.Error(), "private-builder-detail") {
		t.Fatalf("builder rollback error = %v", err)
	}
	for _, value := range rollbackCredential {
		if value != 0 {
			t.Fatal("rollback credential not wiped")
		}
	}
	assertStageSlotAbsent(t, ctx, pool, initialBrowserRuntimeCPUSlotKey)
	assertStageSlotAbsent(t, ctx, pool, initialBrowserRuntimeVertexSlotKey)
	assertStageRevisionCount(t, ctx, pool, 0)
	var rollbackMaterials int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_secret_materials`).Scan(&rollbackMaterials); err != nil {
		t.Fatal(err)
	}
	if rollbackMaterials != 0 {
		t.Fatal("builder failure retained secret material")
	}
	type initialStageResult struct {
		preset string
		staged StagedInitialBrowserRuntime
		err    error
	}
	start := make(chan struct{})
	results := make(chan initialStageResult, 2)
	credentials := [][]byte{
		[]byte("initial-browser-runtime-concurrent-credential-one"),
		[]byte("initial-browser-runtime-concurrent-credential-two"),
	}
	var workers sync.WaitGroup
	for index := range credentials {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			<-start
			staged, stageErr := repository.StageBrowserRuntimeInitial(ctx, adminID, sessionID, InitialBrowserRuntimeStageInput{
				Preset:     presets[index],
				Credential: credentials[index],
				BuildDocument: func(slotID string) (CanonicalDocument, error) {
					return CanonicalizeTypedDocument(struct {
						Domain string `json:"domain"`
						Slot   string `json:"slot"`
					}{Domain: "initial-browser-runtime-test", Slot: slotID})
				},
			}, "initial-browser-runtime-concurrent-"+suffix+"-"+strconv.Itoa(index))
			results <- initialStageResult{preset: presets[index], staged: staged, err: stageErr}
		}(index)
	}
	close(start)
	workers.Wait()
	close(results)
	var staged StagedInitialBrowserRuntime
	var selectedPreset string
	successes, conflicts := 0, 0
	for result := range results {
		if result.err == nil {
			successes++
			staged = result.staged
			selectedPreset = result.preset
		} else if errors.Is(result.err, ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("concurrent StageBrowserRuntimeInitial() error = %v", result.err)
		}
	}
	if successes != 1 || conflicts != 1 || staged.Revision.ID == "" || staged.Revision.SupersedesID != nil || len(staged.CredentialStates) != 1 {
		t.Fatalf("concurrent initial stage = successes=%d conflicts=%d staged=%+v", successes, conflicts, staged)
	}
	for _, credential := range credentials {
		for _, value := range credential {
			if value != 0 {
				t.Fatal("concurrent initial browser runtime stage did not wipe credential")
			}
		}
	}
	selected, _ := initialBrowserRuntimePreset(selectedPreset)
	var slotID, state, purpose, kind string
	var materialVersion *int64
	if err := pool.QueryRow(ctx, `
		SELECT secret_slot_id::text, state, active_material_version, purpose, kind
		FROM carlina.runtime_secret_slots WHERE slot_key = $1`, selected.slotKey).Scan(&slotID, &state, &materialVersion, &purpose, &kind); err != nil {
		t.Fatal(err)
	}
	metadata, found := staged.CredentialStates[slotID]
	if purpose != selected.purpose || kind != selected.kind || !found || metadata.State != "set" || metadata.Fingerprint == nil || metadata.CreatedAt == nil || state != "set" || materialVersion == nil || *materialVersion != 1 {
		t.Fatalf("initial slot/metadata = slot=%q state=%q material=%v metadata=%+v", slotID, state, materialVersion, metadata)
	}
	var auditSessionID, auditPreset string
	if err := pool.QueryRow(ctx, `
		SELECT actor_session_id::text, details->>'preset'
		FROM carlina.audit_events
		WHERE event_type = 'settings.runtime_browser_initial_staged'
		LIMIT 1`).Scan(&auditSessionID, &auditPreset); err != nil {
		t.Fatal(err)
	}
	var initialAuditCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE event_type = 'settings.runtime_browser_initial_staged'`).Scan(&initialAuditCount); err != nil {
		t.Fatal(err)
	}
	if auditSessionID != sessionID || initialAuditCount != 1 || auditPreset != selectedPreset {
		t.Fatalf("initial stage audit = session=%q count=%d", auditSessionID, initialAuditCount)
	}
	var revisionCount, materialCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_configuration_revisions`).Scan(&revisionCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_secret_materials WHERE secret_slot_id = $1::uuid`, slotID).Scan(&materialCount); err != nil {
		t.Fatal(err)
	}
	if revisionCount != 1 || materialCount != 1 {
		t.Fatalf("concurrent initial stage persisted revisions/materials = %d/%d, want 1/1", revisionCount, materialCount)
	}
	var slotCount, referenceCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_secret_slots`).Scan(&slotCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_revision_secret_materials`).Scan(&referenceCount); err != nil {
		t.Fatal(err)
	}
	var ciphertext []byte
	var keyID string
	if err := pool.QueryRow(ctx, `SELECT ciphertext, key_id FROM carlina.runtime_secret_materials WHERE secret_slot_id=$1::uuid`, slotID).Scan(&ciphertext, &keyID); err != nil {
		t.Fatal(err)
	}
	defer clear(ciphertext)
	if slotCount != 1 || referenceCount != 1 || keyID != keyring.ActiveKeyID() || bytes.Contains(ciphertext, []byte("initial-browser-runtime-concurrent-credential")) {
		t.Fatal("initial persistence/encryption invariant failed")
	}
	secondCredential := []byte("initial-browser-runtime-second-credential")
	_, err = repository.StageBrowserRuntimeInitial(ctx, adminID, sessionID, InitialBrowserRuntimeStageInput{
		Preset:        InitialBrowserRuntimePresetSigLIP2CPU,
		Credential:    secondCredential,
		BuildDocument: func(string) (CanonicalDocument, error) { return CanonicalDocument{}, nil },
	}, "initial-browser-runtime-second-"+suffix)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("second StageBrowserRuntimeInitial() error = %v, want ErrConflict", err)
	}
	for _, value := range secondCredential {
		if value != 0 {
			t.Fatal("conflicting initial browser stage did not wipe credential")
		}
	}
}

func TestRuntimeSettingsFoundationAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertSettingsTestUser(t, ctx, pool, "settings.admin."+suffix, "admin")
	ordinaryID := insertSettingsTestUser(t, ctx, pool, "settings.user."+suffix, "user")
	activeCipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(activeCipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, keyring.ActiveKeyID())
	if err := repository.RequireAdministrator(ctx, adminID); err != nil {
		t.Fatalf("RequireAdministrator(admin) error = %v", err)
	}
	for _, deniedUserID := range []string{
		ordinaryID,
		"00000000-0000-4000-8000-000000000000",
	} {
		if err := repository.RequireAdministrator(ctx, deniedUserID); !errors.Is(err, ErrForbidden) {
			t.Fatalf("RequireAdministrator(%q) error = %v, want ErrForbidden", deniedUserID, err)
		}
	}
	disabledAdminID := insertSettingsTestUser(t, ctx, pool, "settings.disabled.admin."+suffix, "admin")
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.users
		SET state = 'disabled', disabled_at = clock_timestamp()
		WHERE user_id = $1::uuid`, disabledAdminID); err != nil {
		t.Fatal(err)
	}
	if err := repository.RequireAdministrator(ctx, disabledAdminID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("RequireAdministrator(disabled admin) error = %v, want ErrForbidden", err)
	}
	input := CreateSecretSlotInput{Key: "settings-test-" + suffix, Purpose: "embedding.api_key", Kind: "api_key"}
	if _, err := repository.CreateOrReuseSecretSlot(ctx, ordinaryID, input, "settings-integration-"+suffix); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ordinary CreateOrReuseSecretSlot() error = %v, want ErrForbidden", err)
	}
	slot, err := repository.CreateOrReuseSecretSlot(ctx, adminID, input, "settings-integration-"+suffix)
	if err != nil || slot.State != "unset" || slot.ActiveMaterialVersion != nil || slot.Revision != 1 {
		t.Fatalf("CreateOrReuseSecretSlot() = %+v, %v", slot, err)
	}
	reused, err := repository.CreateOrReuseSecretSlot(ctx, adminID, input, "settings-integration-"+suffix)
	if err != nil || reused.ID != slot.ID || reused.Revision != 1 {
		t.Fatalf("idempotent CreateOrReuseSecretSlot() = %+v, %v", reused, err)
	}
	conflicting := input
	conflicting.Kind = "refresh_token"
	if _, err := repository.CreateOrReuseSecretSlot(ctx, adminID, conflicting, "settings-integration-"+suffix); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting CreateOrReuseSecretSlot() error = %v, want ErrConflict", err)
	}
	concurrentInput := CreateSecretSlotInput{
		Key: "settings-concurrent-" + suffix, Purpose: "embedding.api_key", Kind: "api_key",
	}
	started := make(chan struct{})
	results := make(chan struct {
		slot SecretSlot
		err  error
	}, 2)
	var concurrent sync.WaitGroup
	for range 2 {
		concurrent.Add(1)
		go func() {
			defer concurrent.Done()
			<-started
			created, createErr := repository.CreateOrReuseSecretSlot(ctx, adminID, concurrentInput,
				"settings-integration-"+suffix)
			results <- struct {
				slot SecretSlot
				err  error
			}{slot: created, err: createErr}
		}()
	}
	close(started)
	concurrent.Wait()
	close(results)
	var concurrentIDs []string
	for result := range results {
		if result.err != nil {
			t.Fatalf("concurrent CreateOrReuseSecretSlot() error = %v", result.err)
		}
		concurrentIDs = append(concurrentIDs, result.slot.ID)
	}
	if len(concurrentIDs) != 2 || concurrentIDs[0] == "" || concurrentIDs[0] != concurrentIDs[1] {
		t.Fatalf("concurrent slot IDs = %q, want one reused slot", concurrentIDs)
	}

	plaintext := []byte("integration secret value")
	if _, err := repository.AddSecretMaterial(ctx, ordinaryID, AddSecretMaterialInput{
		SecretSlotID: slot.ID, ExpectedSlotRevision: slot.Revision,
	}, []byte("ordinary user secret"), "settings-integration-"+suffix); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ordinary AddSecretMaterial() error = %v, want ErrForbidden", err)
	}
	updated, err := repository.AddSecretMaterial(ctx, adminID, AddSecretMaterialInput{
		SecretSlotID: slot.ID, ExpectedSlotRevision: slot.Revision,
	}, plaintext, "settings-integration-"+suffix)
	wipeBytes(plaintext)
	if err != nil || updated.State != "set" || updated.ActiveMaterialVersion == nil ||
		*updated.ActiveMaterialVersion != 1 || updated.PublicFingerprint == nil || updated.Revision != 2 {
		t.Fatalf("AddSecretMaterial() = %+v, %v", updated, err)
	}
	if _, err := repository.AddSecretMaterial(ctx, adminID, AddSecretMaterialInput{
		SecretSlotID: slot.ID, ExpectedSlotRevision: slot.Revision,
	}, []byte("stale update"), "settings-integration-"+suffix); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale AddSecretMaterial() error = %v, want ErrConflict", err)
	}
	if err := repository.WithSecretMaterial(ctx, SecretMaterialReference{
		SecretSlotID: slot.ID, MaterialVersion: 1,
	}, func(opened []byte) error {
		if string(opened) != "integration secret value" {
			return fmt.Errorf("unexpected opened value")
		}
		return nil
	}); err != nil {
		t.Fatalf("WithSecretMaterial() error = %v", err)
	}

	document, err := CanonicalizeTypedDocument(struct {
		Domain  string `json:"domain"`
		Profile string `json:"profile"`
	}{Domain: "settings-integration", Profile: "safe-profile"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CreateRevision(ctx, ordinaryID, CreateRevisionInput{
		SchemaVersion: 1, Document: document,
		SecretMaterials: []SecretMaterialReference{{SecretSlotID: slot.ID, MaterialVersion: 1}},
	}, "settings-integration-"+suffix); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ordinary CreateRevision() error = %v, want ErrForbidden", err)
	}
	revision, err := repository.CreateRevision(ctx, adminID, CreateRevisionInput{
		SchemaVersion: 1, Document: document,
		SecretMaterials: []SecretMaterialReference{{SecretSlotID: slot.ID, MaterialVersion: 1}},
	}, "settings-integration-"+suffix)
	if err != nil || revision.CreationSequence < 1 || revision.Digest != document.Digest() {
		t.Fatalf("CreateRevision() = %+v, %v", revision, err)
	}
	reusedRevision, err := repository.CreateRevision(ctx, adminID, CreateRevisionInput{
		SchemaVersion: 1, Document: document,
		SecretMaterials: []SecretMaterialReference{{SecretSlotID: slot.ID, MaterialVersion: 1}},
	}, "settings-integration-"+suffix)
	if err != nil || reusedRevision.ID != revision.ID {
		t.Fatalf("idempotent CreateRevision() = %+v, %v", reusedRevision, err)
	}
	if _, err := repository.CreateRevision(ctx, adminID, CreateRevisionInput{
		SchemaVersion: 1, Document: document,
		SecretMaterials:    []SecretMaterialReference{{SecretSlotID: slot.ID, MaterialVersion: 1}},
		SupersedesRevision: revision.ID,
	}, "settings-integration-"+suffix); !errors.Is(err, ErrConflict) {
		t.Fatalf("supersession-mismatched CreateRevision() error = %v, want ErrConflict", err)
	}
	definitionSetDigest := strings.Repeat("d", 64)
	validation, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revision.ID, AdapterBuild: "integration-v1", Status: "ok",
		DefinitionSetDigest: definitionSetDigest, Details: ValidationDetails{Code: "adapter.ready"},
	}, "settings-integration-"+suffix)
	if err != nil || validation.Status != "ok" || validation.Details.Code != "adapter.ready" ||
		validation.DefinitionSetDigest == nil || *validation.DefinitionSetDigest != definitionSetDigest {
		t.Fatalf("RecordValidation() = %+v, %v", validation, err)
	}
	if _, err := repository.RecordValidation(ctx, ordinaryID, RecordValidationInput{
		RevisionID: revision.ID, AdapterBuild: "integration-v1", Status: "ok",
		DefinitionSetDigest: definitionSetDigest, Details: ValidationDetails{Code: "adapter.ready"},
	}, "settings-integration-"+suffix); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ordinary RecordValidation() error = %v, want ErrForbidden", err)
	}
	errorValidation, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revision.ID, AdapterBuild: "integration-v1", Status: "error",
		Details: ValidationDetails{Code: "adapter.failed"},
	}, "settings-integration-"+suffix)
	if err != nil || errorValidation.DefinitionSetDigest != nil || errorValidation.Details.Code != "adapter.failed" {
		t.Fatalf("error RecordValidation() = %+v, %v", errorValidation, err)
	}

	safeJSON, err := json.Marshal(struct {
		Slot       SecretSlot        `json:"slot"`
		Revision   RuntimeRevision   `json:"revision"`
		Validation RuntimeValidation `json:"validation"`
	}{Slot: updated, Revision: revision, Validation: validation})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"integration secret value", keyring.ActiveKeyID(), "ciphertext", "nonce", "summary"} {
		if strings.Contains(string(safeJSON), forbidden) {
			t.Fatalf("safe projection disclosed %q", forbidden)
		}
	}
	var auditDetails string
	if err := pool.QueryRow(ctx, `
		SELECT string_agg(details::text, ' ')
		FROM carlina.audit_events
		WHERE request_id = $1`, "settings-integration-"+suffix).Scan(&auditDetails); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(auditDetails, "integration secret value") || strings.Contains(auditDetails, keyring.ActiveKeyID()) ||
		strings.Contains(auditDetails, "ciphertext") || strings.Contains(auditDetails, "nonce") {
		t.Fatal("settings audit disclosed secret or envelope key metadata")
	}
	var storedKeyID string
	var storedNonceBytes int
	var storedCiphertextBytes int
	var storedEnvelopeVersion int64
	if err := pool.QueryRow(ctx, `
		SELECT key_id, octet_length(nonce), octet_length(ciphertext), envelope_version
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, slot.ID).Scan(
		&storedKeyID, &storedNonceBytes, &storedCiphertextBytes, &storedEnvelopeVersion,
	); err != nil {
		t.Fatal(err)
	}
	if storedKeyID != keyring.ActiveKeyID() || storedNonceBytes < 12 || storedCiphertextBytes < 17 ||
		storedEnvelopeVersion != 1 {
		t.Fatal("runtime secret material was not stored as an AES-GCM envelope")
	}
	safeSlot, err := repository.GetSecretSlot(ctx, slot.ID)
	if err != nil {
		t.Fatal(err)
	}
	safeSlotJSON, err := json.Marshal(safeSlot)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{keyring.ActiveKeyID(), "integration secret value", "ciphertext", "nonce"} {
		if strings.Contains(string(safeSlotJSON), forbidden) {
			t.Fatalf("safe slot query disclosed %q", forbidden)
		}
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.runtime_configuration_validations (
			revision_id, revision_digest, secret_material_set_digest, adapter_build, status, safe_details, created_by
		)
		SELECT revision_id, document_digest, secret_material_set_digest, 'integration-v1', 'error',
			'{"code":"adapter.failed","summary":"must-not-persist"}'::jsonb, $2::uuid
		FROM carlina.runtime_configuration_revisions WHERE revision_id = $1::uuid`, revision.ID, adminID)
	assertSettingsPostgresCode(t, err, "23514")
	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.runtime_configuration_validations (
			revision_id, revision_digest, secret_material_set_digest, adapter_build, status, safe_details, created_by
		)
		SELECT revision_id, document_digest, secret_material_set_digest, 'integration-v1', 'error',
			'{"code":"contains whitespace"}'::jsonb, $2::uuid
		FROM carlina.runtime_configuration_revisions WHERE revision_id = $1::uuid`, revision.ID, adminID)
	assertSettingsPostgresCode(t, err, "23514")

	_, err = pool.Exec(ctx, `
		INSERT INTO carlina.runtime_revision_secret_materials (revision_id, secret_slot_id, material_version)
		VALUES ($1::uuid, gen_random_uuid(), 1)`, revision.ID)
	assertSettingsPostgresCode(t, err, "23503")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.runtime_configuration_revisions
		SET schema_version = 2 WHERE revision_id = $1::uuid`, revision.ID)
	assertSettingsPostgresCode(t, err, "55000")
	_, err = pool.Exec(ctx, `
		UPDATE carlina.runtime_secret_materials
		SET key_id = 'other-key' WHERE secret_slot_id = $1::uuid AND material_version = 1`, slot.ID)
	assertSettingsPostgresCode(t, err, "55000")
	assertDeferredSecretSetDigestFailures(t, ctx, pool, adminID, slot.ID, suffix)

	var secretSetDigest string
	if err := pool.QueryRow(ctx, `
		SELECT secret_material_set_digest
		FROM carlina.runtime_configuration_revisions WHERE revision_id = $1::uuid`, revision.ID).Scan(&secretSetDigest); err != nil {
		t.Fatal(err)
	}
	activationTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var activationGeneration int64
	if err := activationTransaction.QueryRow(ctx, `
		SELECT COALESCE(max(activation_generation), 0) + 1
		FROM carlina.runtime_configuration_activations`).Scan(&activationGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := activationTransaction.Exec(ctx, `
		INSERT INTO carlina.runtime_configuration_activations (
			activation_generation, validation_id, revision_id, revision_digest,
			secret_material_set_digest, definition_set_digest, actor_user_id
		) VALUES ($1, $2, $3::uuid, $4, $5, $6, $7::uuid)`,
		activationGeneration, validation.ID, revision.ID, revision.Digest, secretSetDigest, definitionSetDigest, adminID); err != nil {
		t.Fatal(err)
	}
	if _, err := activationTransaction.Exec(ctx, `
		UPDATE carlina.installation
		SET runtime_configuration_activation_generation = $1,
			runtime_configuration_revision_id = $2::uuid,
			runtime_configuration_digest = $3,
			runtime_configuration_definition_set_digest = $4
		WHERE singleton`, activationGeneration, revision.ID, revision.Digest, definitionSetDigest); err != nil {
		t.Fatal(err)
	}
	_, err = activationTransaction.Exec(ctx, `
		UPDATE carlina.installation
		SET runtime_configuration_definition_set_digest = $1
		WHERE singleton`, strings.Repeat("e", 64))
	assertSettingsPostgresCode(t, err, "23503")
	if err := activationTransaction.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	bootstrapTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	proofExpiresAt := time.Now().UTC().Add(5 * time.Minute)
	bootstrapProofHash := fmt.Sprintf("%064x", time.Now().UnixNano())
	bootstrapCookieHash := fmt.Sprintf("%064x", time.Now().UnixNano()+1)
	var proofID string
	if err := bootstrapTransaction.QueryRow(ctx, `
		INSERT INTO carlina.bootstrap_proofs (proof_hash, proof_expires_at)
		VALUES ($1, $2) RETURNING bootstrap_proof_id::text`,
		bootstrapProofHash, proofExpiresAt).Scan(&proofID); err != nil {
		t.Fatal(err)
	}
	sessionExpiresAt := proofExpiresAt.Add(-time.Minute)
	var bootstrapSessionID string
	var claimedAt time.Time
	if err := bootstrapTransaction.QueryRow(ctx, `
		INSERT INTO carlina.bootstrap_sessions (bootstrap_proof_id, cookie_hash, expires_at)
		VALUES ($1::uuid, $2, $3)
		RETURNING bootstrap_session_id::text, claimed_at`,
		proofID, bootstrapCookieHash, sessionExpiresAt).Scan(&bootstrapSessionID, &claimedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := bootstrapTransaction.Exec(ctx, `
		UPDATE carlina.bootstrap_proofs
		SET state = 'claimed', bootstrap_session_id = $2::uuid, claimed_at = $3,
			session_expires_at = $4
		WHERE bootstrap_proof_id = $1::uuid`, proofID, bootstrapSessionID, claimedAt, sessionExpiresAt); err != nil {
		t.Fatal(err)
	}
	if err := bootstrapTransaction.Commit(ctx); err != nil {
		t.Fatalf("pre-auth bootstrap claim commit failed: %v", err)
	}
	assertBootstrapPairCannotBeCrossWired(t, ctx, pool)

	active, err := repository.ReadActiveRuntime(ctx)
	if err != nil || active.ActivationGeneration != 0 || active.RevisionID != nil ||
		active.RuntimeDigest != nil || active.DefinitionSetDigest != nil || active.AdapterBuild != nil {
		t.Fatalf("ReadActiveRuntime() = %+v, %v", active, err)
	}
}

func TestRuntimeSettingsRuntimePrimitivesAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertSettingsTestUser(t, ctx, pool, "runtime.admin."+suffix, "admin")
	ordinaryID := insertSettingsTestUser(t, ctx, pool, "runtime.user."+suffix, "user")
	activeCipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(activeCipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, keyring.ActiveKeyID())
	input := CreateSecretSlotInput{Key: "runtime-material-" + suffix, Purpose: "embedding.api_key", Kind: "api_key"}
	if _, _, err := repository.EnsureSecretMaterial(ctx, ordinaryID, input, []byte("ordinary-secret"), "runtime-"+suffix); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ordinary EnsureSecretMaterial() error = %v, want ErrForbidden", err)
	}
	emptySlot, emptyReference, err := repository.EnsureSecretMaterial(ctx, adminID, input, nil, "runtime-"+suffix)
	if err != nil || emptyReference != nil || emptySlot.State != "unset" || emptySlot.ActiveMaterialVersion != nil {
		t.Fatalf("empty EnsureSecretMaterial() = %+v, %+v, %v", emptySlot, emptyReference, err)
	}
	firstPlaintext := []byte("runtime material one")
	firstSlot, firstReference, err := repository.EnsureSecretMaterial(ctx, adminID, input, firstPlaintext, "runtime-"+suffix)
	wipeBytes(firstPlaintext)
	if err != nil || firstReference == nil || firstReference.MaterialVersion != 1 || firstSlot.State != "set" {
		t.Fatalf("initial EnsureSecretMaterial() = %+v, %+v, %v", firstSlot, firstReference, err)
	}
	unchangedPlaintext := []byte("runtime material one")
	unchangedSlot, unchangedReference, err := repository.EnsureSecretMaterial(ctx, adminID, input, unchangedPlaintext, "runtime-"+suffix)
	wipeBytes(unchangedPlaintext)
	if err != nil || unchangedReference == nil || *unchangedReference != *firstReference ||
		unchangedSlot.Revision != firstSlot.Revision {
		t.Fatalf("unchanged EnsureSecretMaterial() = %+v, %+v, %v", unchangedSlot, unchangedReference, err)
	}
	secondPlaintext := []byte("runtime material two")
	secondSlot, secondReference, err := repository.EnsureSecretMaterial(ctx, adminID, input, secondPlaintext, "runtime-"+suffix)
	wipeBytes(secondPlaintext)
	if err != nil || secondReference == nil || secondReference.MaterialVersion != 2 || secondSlot.Revision != firstSlot.Revision+1 {
		t.Fatalf("changed EnsureSecretMaterial() = %+v, %+v, %v", secondSlot, secondReference, err)
	}
	afterEmpty, afterEmptyReference, err := repository.EnsureSecretMaterial(ctx, adminID, input, nil, "runtime-"+suffix)
	if err != nil || afterEmptyReference != nil || afterEmpty.ActiveMaterialVersion == nil ||
		*afterEmpty.ActiveMaterialVersion != secondReference.MaterialVersion {
		t.Fatalf("empty preserved EnsureSecretMaterial() = %+v, %+v, %v", afterEmpty, afterEmptyReference, err)
	}
	conflictingInput := input
	conflictingInput.Kind = "refresh_token"
	if _, _, err := repository.EnsureSecretMaterial(ctx, adminID, conflictingInput, nil, "runtime-"+suffix); !errors.Is(err, ErrConflict) {
		t.Fatalf("semantically conflicting EnsureSecretMaterial() error = %v, want ErrConflict", err)
	}

	concurrentInput := CreateSecretSlotInput{Key: "runtime-concurrent-" + suffix, Purpose: "embedding.api_key", Kind: "api_key"}
	started := make(chan struct{})
	type ensureResult struct {
		reference *SecretMaterialReference
		err       error
	}
	results := make(chan ensureResult, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-started
			plaintext := []byte("same concurrent runtime material")
			_, reference, ensureErr := repository.EnsureSecretMaterial(ctx, adminID, concurrentInput, plaintext, "runtime-"+suffix)
			wipeBytes(plaintext)
			results <- ensureResult{reference: reference, err: ensureErr}
		}()
	}
	close(started)
	workers.Wait()
	close(results)
	var concurrentReferences []*SecretMaterialReference
	for result := range results {
		if result.err != nil || result.reference == nil {
			t.Fatalf("concurrent EnsureSecretMaterial() = %+v, %v", result.reference, result.err)
		}
		concurrentReferences = append(concurrentReferences, result.reference)
	}
	if len(concurrentReferences) != 2 || *concurrentReferences[0] != *concurrentReferences[1] ||
		concurrentReferences[0].MaterialVersion != 1 {
		t.Fatalf("concurrent material references = %+v, want one version", concurrentReferences)
	}
	var concurrentMaterialCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid`, concurrentReferences[0].SecretSlotID).Scan(&concurrentMaterialCount); err != nil {
		t.Fatal(err)
	}
	if concurrentMaterialCount != 1 {
		t.Fatalf("concurrent material count = %d, want 1", concurrentMaterialCount)
	}

	documentOne, err := CanonicalizeTypedDocument(struct {
		Domain string `json:"domain"`
		Name   string `json:"name"`
	}{Domain: "runtime-primitives", Name: "one"})
	if err != nil {
		t.Fatal(err)
	}
	revisionOne, err := repository.CreateRevision(ctx, adminID, CreateRevisionInput{
		SchemaVersion: 1, Document: documentOne, SecretMaterials: []SecretMaterialReference{*firstReference},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	definitionOne := strings.Repeat("a", 64)
	validationOne, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revisionOne.ID, AdapterBuild: "runtime-primitives-v1", Status: "ok",
		DefinitionSetDigest: definitionOne, Details: ValidationDetails{Code: "adapter.ready"},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	// The same successful runtime identity may be validated by two adapter
	// builds. Active reads must follow the activation's validation_id, rather
	// than selecting an arbitrary validation with the same digest tuple.
	validationOneOtherBuild, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revisionOne.ID, AdapterBuild: "runtime-primitives-v2", Status: "ok",
		DefinitionSetDigest: definitionOne, Details: ValidationDetails{Code: "adapter.ready"},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	definitionOneSameBuild := strings.Repeat("f", 64)
	validationOneSameBuild, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revisionOne.ID, AdapterBuild: "runtime-primitives-v1", Status: "ok",
		DefinitionSetDigest: definitionOneSameBuild, Details: ValidationDetails{Code: "adapter.ready"},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	definitionOneLater := strings.Repeat("e", 64)
	validationOneLater, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revisionOne.ID, AdapterBuild: "runtime-primitives-v2", Status: "ok",
		DefinitionSetDigest: definitionOneLater, Details: ValidationDetails{Code: "adapter.ready"},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	if validationOneOtherBuild.ID <= validationOne.ID || validationOneSameBuild.ID <= validationOneOtherBuild.ID ||
		validationOneLater.ID <= validationOneSameBuild.ID {
		t.Fatalf("successful validation IDs = %d, %d, %d, %d; want strict creation order",
			validationOne.ID, validationOneOtherBuild.ID, validationOneSameBuild.ID, validationOneLater.ID)
	}

	if err := repository.WithActiveRuntime(ctx, func(ResolvedRuntime, []RuntimeSecretMaterial) error { return nil }); !errors.Is(err, ErrInactive) {
		t.Fatalf("inactive WithActiveRuntime() error = %v, want ErrInactive", err)
	}
	var retainedDraftPlaintext []byte
	if err := repository.WithRuntimeRevision(ctx, revisionOne.ID, func(runtime ResolvedRuntime, materials []RuntimeSecretMaterial) error {
		revision := runtime.Revision()
		if revision.ID != revisionOne.ID || revision.Digest != revisionOne.Digest || len(materials) != 1 ||
			runtime.ActivationGeneration() != 0 || runtime.RuntimeDigest() != revisionOne.Digest ||
			runtime.DefinitionSetDigest() != "" ||
			materials[0].SecretSlotID() != firstReference.SecretSlotID ||
			materials[0].MaterialVersion() != firstReference.MaterialVersion ||
			materials[0].Purpose() != input.Purpose || materials[0].Kind() != input.Kind ||
			string(materials[0].Plaintext()) != "runtime material one" {
			return fmt.Errorf("unexpected staged runtime material")
		}
		retainedDraftPlaintext = materials[0].Plaintext()
		return nil
	}); err != nil {
		t.Fatalf("WithRuntimeRevision() error = %v", err)
	}
	assertWipedRuntimePlaintext(t, retainedDraftPlaintext)
	if err := repository.WithRuntimeRevision(ctx, revisionOne.ID, func(ResolvedRuntime, []RuntimeSecretMaterial) error {
		return fmt.Errorf("runtime material one must not escape a callback")
	}); !errors.Is(err, ErrRuntimeUse) || strings.Contains(err.Error(), "runtime material one") {
		t.Fatalf("runtime callback error = %v, want redacted ErrRuntimeUse", err)
	}

	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET embedding_manifest_generation = 7, embedding_manifest_digest = repeat('b', 64)
		WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	activationCallbackCalled := false
	if err := repository.ActivateRuntime(ctx, ordinaryID, 0, revisionOne.ID, validationOne.ID,
		validationOne.AdapterBuild, "", "", "runtime-"+suffix,
		func(context.Context, database.Transaction, ActivationCandidate) (string, error) {
			activationCallbackCalled = true
			return "", nil
		}); !errors.Is(err, ErrForbidden) || activationCallbackCalled {
		t.Fatalf("ordinary ActivateRuntime() error = %v, callback=%t; want pre-callback ErrForbidden", err, activationCallbackCalled)
	}
	reconcileStopped := errors.New("stop reconciliation")
	if err := repository.ActivateRuntime(ctx, adminID, 0, revisionOne.ID, validationOne.ID,
		validationOne.AdapterBuild, "", "", "runtime-"+suffix,
		func(callbackContext context.Context, transaction database.Transaction, candidate ActivationCandidate) (string, error) {
			setReconciledDefinitionSetForTest(t, callbackContext, transaction, candidate)
			return "", reconcileStopped
		}); !errors.Is(err, reconcileStopped) {
		t.Fatalf("reconciler rollback error = %v, want wrapped sentinel", err)
	}
	var rolledBackRuntimeGeneration, rolledBackManifestGeneration int64
	var rolledBackManifestDigest string
	if err := pool.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation, embedding_manifest_generation, embedding_manifest_digest
		FROM carlina.installation WHERE singleton`).Scan(
		&rolledBackRuntimeGeneration, &rolledBackManifestGeneration, &rolledBackManifestDigest); err != nil {
		t.Fatal(err)
	}
	if rolledBackRuntimeGeneration != 0 || rolledBackManifestGeneration != 7 || rolledBackManifestDigest != strings.Repeat("b", 64) {
		t.Fatalf("reconciler error leaked partial activation: runtime=%d manifest=%d digest=%q",
			rolledBackRuntimeGeneration, rolledBackManifestGeneration, rolledBackManifestDigest)
	}
	assertSessionCannotFinalizeActivation := func(name, actorSessionID string) {
		t.Helper()
		callbackCalled := false
		err := repository.ActivateRuntime(ctx, adminID, 0, revisionOne.ID, validationOne.ID,
			validationOne.AdapterBuild, actorSessionID, "", "runtime-"+suffix,
			func(callbackContext context.Context, transaction database.Transaction, candidate ActivationCandidate) (string, error) {
				callbackCalled = true
				setReconciledDefinitionSetForTest(t, callbackContext, transaction, candidate)
				return candidate.DefinitionSetDigest(), nil
			})
		if !errors.Is(err, ErrForbidden) || !callbackCalled {
			t.Fatalf("%s activation session error = %v, callback=%t; want post-reconciliation ErrForbidden", name, err, callbackCalled)
		}
		var runtimeGeneration, manifestGeneration int64
		var manifestDigest string
		if err := pool.QueryRow(ctx, `
			SELECT runtime_configuration_activation_generation, embedding_manifest_generation, embedding_manifest_digest
			FROM carlina.installation WHERE singleton`).Scan(&runtimeGeneration, &manifestGeneration, &manifestDigest); err != nil {
			t.Fatal(err)
		}
		if runtimeGeneration != 0 || manifestGeneration != 7 || manifestDigest != strings.Repeat("b", 64) {
			t.Fatalf("%s activation session leaked a partial commit: runtime=%d manifest=%d digest=%q",
				name, runtimeGeneration, manifestGeneration, manifestDigest)
		}
	}
	var currentAuthRevision int64
	if err := pool.QueryRow(ctx, `SELECT auth_revision FROM carlina.users WHERE user_id = $1::uuid`, adminID).Scan(&currentAuthRevision); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	revokedSessionID := insertActivationSessionForTest(t, ctx, pool, adminID, currentAuthRevision,
		now.Add(-time.Minute), now.Add(time.Minute), now.Add(2*time.Minute))
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.sessions
		SET revoked_at = clock_timestamp(), revocation_reason = 'test_revoked'
		WHERE session_id = $1::uuid`, revokedSessionID); err != nil {
		t.Fatal(err)
	}
	assertSessionCannotFinalizeActivation("revoked", revokedSessionID)

	staleSessionID := insertActivationSessionForTest(t, ctx, pool, adminID, currentAuthRevision,
		now.Add(-time.Minute), now.Add(time.Minute), now.Add(2*time.Minute))
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.users SET auth_revision = auth_revision + 1
		WHERE user_id = $1::uuid`, adminID); err != nil {
		t.Fatal(err)
	}
	currentAuthRevision++
	assertSessionCannotFinalizeActivation("auth-revision-stale", staleSessionID)

	idleExpiredSessionID := insertActivationSessionForTest(t, ctx, pool, adminID, currentAuthRevision,
		now.Add(-2*time.Hour), now.Add(-time.Minute), now.Add(time.Hour))
	assertSessionCannotFinalizeActivation("idle-expired", idleExpiredSessionID)
	absoluteExpiredSessionID := insertActivationSessionForTest(t, ctx, pool, adminID, currentAuthRevision,
		now.Add(-3*time.Hour), now.Add(-2*time.Hour), now.Add(-time.Hour))
	assertSessionCannotFinalizeActivation("absolute-expired", absoluteExpiredSessionID)

	callbackCalled := false
	if err := repository.ActivateRuntime(ctx, adminID, 0, revisionOne.ID, validationOneLater.ID+1000,
		validationOneLater.AdapterBuild, "", "", "runtime-"+suffix,
		func(context.Context, database.Transaction, ActivationCandidate) (string, error) {
			callbackCalled = true
			return "", nil
		}); !errors.Is(err, ErrConflict) || callbackCalled {
		t.Fatalf("invalid validation ID error = %v, callback=%t; want pre-callback ErrConflict", err, callbackCalled)
	}
	var candidateOneGeneration int64
	var candidateOneDefinitionSetDigest string
	if err := repository.ActivateRuntime(ctx, adminID, 0, revisionOne.ID, validationOne.ID,
		validationOne.AdapterBuild, "", "", "runtime-"+suffix,
		func(callbackContext context.Context, transaction database.Transaction, candidate ActivationCandidate) (string, error) {
			candidateOneGeneration = candidate.NextGeneration()
			candidateOneDefinitionSetDigest = candidate.DefinitionSetDigest()
			setReconciledDefinitionSetForTest(t, callbackContext, transaction, candidate)
			return strings.Repeat("c", 64), nil
		}); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched reconciled digest error = %v, want ErrConflict", err)
	}
	if candidateOneGeneration != 8 || candidateOneDefinitionSetDigest != definitionOne ||
		candidateOneDefinitionSetDigest == definitionOneSameBuild ||
		candidateOneDefinitionSetDigest == definitionOneLater {
		t.Fatalf("legacy-aware activation candidate = generation %d, digest %q", candidateOneGeneration, candidateOneDefinitionSetDigest)
	}
	activateRuntimeForTest(t, ctx, repository, adminID, 0, 8, revisionOne.ID, validationOneOtherBuild.ID,
		validationOneOtherBuild.AdapterBuild, definitionOne, "runtime-"+suffix)
	active, err := repository.ReadActiveRuntime(ctx)
	if err != nil || active.ActivationGeneration != 8 || active.RevisionID == nil || *active.RevisionID != revisionOne.ID ||
		active.AdapterBuild == nil || *active.AdapterBuild != validationOneOtherBuild.AdapterBuild {
		t.Fatalf("first activated runtime = %+v, %v", active, err)
	}
	// Activation history is append-only, so even a same-revision validation
	// relink is rejected before it could weaken the active adapter-build tuple.
	_, err = pool.Exec(ctx, `
		UPDATE carlina.runtime_configuration_activations
		SET validation_id = $1
		WHERE activation_generation = 8`, validationOneSameBuild.ID)
	assertSettingsPostgresCode(t, err, "55000")
	if err := repository.WithActiveRuntime(ctx, func(runtime ResolvedRuntime, materials []RuntimeSecretMaterial) error {
		if runtime.ActivationGeneration() != 8 || runtime.AdapterBuild() != validationOneOtherBuild.AdapterBuild ||
			runtime.Revision().ID != revisionOne.ID || len(materials) != 1 {
			return fmt.Errorf("activation-specific adapter build did not load")
		}
		return nil
	}); err != nil {
		t.Fatalf("activation-specific WithActiveRuntime() error = %v", err)
	}

	if err := repository.ActivateRuntime(ctx, adminID, 0, revisionOne.ID, validationOne.ID,
		validationOne.AdapterBuild, "", "", "runtime-"+suffix,
		func(context.Context, database.Transaction, ActivationCandidate) (string, error) { return "", nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale expected generation error = %v, want ErrConflict", err)
	}

	documentTwo, err := CanonicalizeTypedDocument(struct {
		Domain string `json:"domain"`
		Name   string `json:"name"`
	}{Domain: "runtime-primitives", Name: "two"})
	if err != nil {
		t.Fatal(err)
	}
	revisionTwo, err := repository.CreateRevision(ctx, adminID, CreateRevisionInput{
		SchemaVersion: 1, Document: documentTwo, SecretMaterials: []SecretMaterialReference{*secondReference},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	definitionTwo := strings.Repeat("d", 64)
	validationTwo, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revisionTwo.ID, AdapterBuild: "runtime-primitives-v1", Status: "ok",
		DefinitionSetDigest: definitionTwo, Details: ValidationDetails{Code: "adapter.ready"},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	validationTwoOtherBuild, err := repository.RecordValidation(ctx, adminID, RecordValidationInput{
		RevisionID: revisionTwo.ID, AdapterBuild: "runtime-primitives-v2", Status: "ok",
		DefinitionSetDigest: strings.Repeat("9", 64), Details: ValidationDetails{Code: "adapter.ready"},
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.ActivateRuntime(ctx, adminID, 8, revisionTwo.ID, validationOne.ID,
		validationOne.AdapterBuild, "", "", "runtime-"+suffix,
		func(context.Context, database.Transaction, ActivationCandidate) (string, error) { return "", nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched validation ID error = %v, want ErrConflict", err)
	}
	if err := repository.ActivateRuntime(ctx, adminID, 8, revisionTwo.ID, validationTwo.ID,
		"runtime-primitives-v2", "", "", "runtime-"+suffix,
		func(context.Context, database.Transaction, ActivationCandidate) (string, error) { return "", nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-build validation activation error = %v, want ErrConflict", err)
	}
	if err := repository.ActivateRuntime(ctx, adminID, 8, revisionTwo.ID, validationTwoOtherBuild.ID,
		validationTwo.AdapterBuild, "", "", "runtime-"+suffix,
		func(context.Context, database.Transaction, ActivationCandidate) (string, error) { return "", nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-build validation ID activation error = %v, want ErrConflict", err)
	}
	activateRuntimeForTest(t, ctx, repository, adminID, 8, 9, revisionTwo.ID, validationTwo.ID,
		validationTwo.AdapterBuild, definitionTwo, "runtime-"+suffix)
	// A rollback is another append-only activation. The old revision's creation
	// sequence is unchanged; its active generation advances monotonically.
	activateRuntimeForTest(t, ctx, repository, adminID, 9, 10, revisionOne.ID, validationOne.ID,
		validationOne.AdapterBuild, definitionOne, "runtime-"+suffix)

	var retainedActivePlaintext []byte
	if err := repository.WithActiveRuntime(ctx, func(runtime ResolvedRuntime, materials []RuntimeSecretMaterial) error {
		revision := runtime.Revision()
		if revision.ID != revisionOne.ID || len(materials) != 1 ||
			runtime.ActivationGeneration() != 10 || runtime.RuntimeDigest() != revisionOne.Digest ||
			runtime.DefinitionSetDigest() != definitionOne || runtime.AdapterBuild() != validationOne.AdapterBuild ||
			string(materials[0].Plaintext()) != "runtime material one" {
			return fmt.Errorf("unexpected active runtime")
		}
		retainedActivePlaintext = materials[0].Plaintext()
		return nil
	}); err != nil {
		t.Fatalf("WithActiveRuntime() error = %v", err)
	}
	assertWipedRuntimePlaintext(t, retainedActivePlaintext)
	active, err = repository.ReadActiveRuntime(ctx)
	if err != nil || active.ActivationGeneration != 10 || active.RevisionID == nil || *active.RevisionID != revisionOne.ID ||
		active.AdapterBuild == nil || *active.AdapterBuild != validationOne.AdapterBuild {
		t.Fatalf("rollback active runtime = %+v, %v", active, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET embedding_manifest_generation = 11, embedding_manifest_digest = repeat('f', 64)
		WHERE singleton`); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ReadActiveRuntime(ctx); !errors.Is(err, ErrConflict) {
		t.Fatalf("manifest-mismatched ReadActiveRuntime() error = %v, want ErrConflict", err)
	}
	if err := repository.WithActiveRuntime(ctx, func(ResolvedRuntime, []RuntimeSecretMaterial) error { return nil }); !errors.Is(err, ErrConflict) {
		t.Fatalf("manifest-mismatched WithActiveRuntime() error = %v, want ErrConflict", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET embedding_manifest_generation = 10, embedding_manifest_digest = $1
		WHERE singleton`, definitionOne); err != nil {
		t.Fatal(err)
	}

	draftDocument, err := CanonicalizeTypedDocument(struct {
		Domain string `json:"domain"`
		Name   string `json:"name"`
	}{Domain: "runtime-primitives", Name: "draft"})
	if err != nil {
		t.Fatal(err)
	}
	draftRevision, err := repository.CreateRevision(ctx, adminID, CreateRevisionInput{
		SchemaVersion: 1, Document: draftDocument,
	}, "runtime-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.WithRuntimeRevision(ctx, draftRevision.ID, func(runtime ResolvedRuntime, materials []RuntimeSecretMaterial) error {
		if runtime.Revision().ID != draftRevision.ID || runtime.ActivationGeneration() != 0 ||
			runtime.RuntimeDigest() != draftRevision.Digest || runtime.DefinitionSetDigest() != "" ||
			runtime.AdapterBuild() != "" || len(materials) != 0 {
			return fmt.Errorf("draft runtime did not load its exact immutable state")
		}
		return nil
	}); err != nil {
		t.Fatalf("draft WithRuntimeRevision() error = %v", err)
	}

	var auditDetails string
	if err := pool.QueryRow(ctx, `
		SELECT coalesce(string_agg(details::text, ' '), '')
		FROM carlina.audit_events
		WHERE request_id = $1`, "runtime-"+suffix).Scan(&auditDetails); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"runtime material one", "runtime material two", keyring.ActiveKeyID(), "ciphertext", "nonce"} {
		if strings.Contains(auditDetails, forbidden) {
			t.Fatalf("runtime primitive audit disclosed %q", forbidden)
		}
	}
}

func TestRuntimeSecretMaterialWriterAuthorityFenceAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertSettingsTestUser(t, ctx, pool, "authority.admin."+suffix, "admin")
	cipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, keyring.ActiveKeyID())
	input := CreateSecretSlotInput{Key: "authority-slot-" + suffix, Purpose: "embedding.api_key", Kind: "api_key"}
	initialPlaintext := []byte("authority-initial-material")
	slot, reference, err := repository.EnsureSecretMaterial(ctx, adminID, input, initialPlaintext, "authority-initial-"+suffix)
	wipeBytes(initialPlaintext)
	if err != nil || reference == nil || reference.MaterialVersion != 1 {
		t.Fatalf("initial EnsureSecretMaterial() = %+v, %+v, %v", slot, reference, err)
	}

	authorityGeneration, authorityKeyID := settingsTestCredentialAuthority(t, ctx, pool)
	if authorityKeyID == nil {
		t.Fatal("test authority is unexpectedly unset")
	}
	var materialCount, envelopeVersion int64
	var materialKeyID string
	if err := pool.QueryRow(ctx, `
		SELECT count(*), min(envelope_version), min(key_id)
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid`, slot.ID).Scan(&materialCount, &envelopeVersion, &materialKeyID); err != nil {
		t.Fatal(err)
	}
	if materialCount != 1 || envelopeVersion != 1 || materialKeyID != keyring.ActiveKeyID() {
		t.Fatalf("initial material state = count=%d version=%d key=%q", materialCount, envelopeVersion, materialKeyID)
	}
	mismatchCipher, err := identity.NewCredentialCipher("authority-mismatch-"+suffix, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	mismatchKeyring, err := identity.NewCredentialKeyring(mismatchCipher)
	if err != nil {
		t.Fatal(err)
	}
	mismatchRepository, err := NewRepository(pool, mismatchKeyring)
	if err != nil {
		t.Fatal(err)
	}
	mismatchPlaintext := []byte("authority-mismatch-material")
	_, _, err = mismatchRepository.EnsureSecretMaterial(ctx, adminID, input, mismatchPlaintext, "authority-mismatch-"+suffix)
	wipeBytes(mismatchPlaintext)
	if !errors.Is(err, ErrConflict) || err.Error() != ErrConflict.Error() || strings.Contains(err.Error(), *authorityKeyID) {
		t.Fatalf("mismatched EnsureSecretMaterial() error = %v, want stable redacted ErrConflict", err)
	}
	afterGeneration, afterKeyID := settingsTestCredentialAuthority(t, ctx, pool)
	if afterGeneration != authorityGeneration || afterKeyID == nil || *afterKeyID != *authorityKeyID {
		t.Fatalf("authority changed after rejected writer: before=(%d,%q) after=(%d,%v)",
			authorityGeneration, *authorityKeyID, afterGeneration, afterKeyID)
	}
	var afterCount, afterVersion int64
	var afterMaterialKeyID string
	if err := pool.QueryRow(ctx, `
		SELECT count(*), min(envelope_version), min(key_id)
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid`, slot.ID).Scan(&afterCount, &afterVersion, &afterMaterialKeyID); err != nil {
		t.Fatal(err)
	}
	if afterCount != materialCount || afterVersion != envelopeVersion || afterMaterialKeyID != materialKeyID {
		t.Fatalf("rejected writer changed materials: before=(%d,%d,%q) after=(%d,%d,%q)",
			materialCount, envelopeVersion, materialKeyID, afterCount, afterVersion, afterMaterialKeyID)
	}

	addPlaintext := []byte("authority-current-material")
	updated, err := repository.AddSecretMaterial(ctx, adminID, AddSecretMaterialInput{
		SecretSlotID: slot.ID, ExpectedSlotRevision: slot.Revision,
	}, addPlaintext, "authority-add-"+suffix)
	wipeBytes(addPlaintext)
	if err != nil || updated.ActiveMaterialVersion == nil || *updated.ActiveMaterialVersion != 2 {
		t.Fatalf("current-authority AddSecretMaterial() = %+v, %v", updated, err)
	}
	var insertedVersion int64
	var insertedKeyID string
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version, key_id
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid AND material_version = 2`, slot.ID).Scan(&insertedVersion, &insertedKeyID); err != nil {
		t.Fatal(err)
	}
	if insertedVersion != 1 || insertedKeyID != keyring.ActiveKeyID() {
		t.Fatalf("current-authority material = version=%d key=%q", insertedVersion, insertedKeyID)
	}
}

func TestRuntimeSecretMaterialWriterTakesInstallationLockBeforeAuthorizationAndSlotAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertSettingsTestUser(t, ctx, pool, "authority-order.admin."+suffix, "admin")
	cipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, keyring.ActiveKeyID())

	installationTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	committedInstallationTransaction := false
	defer func() {
		if !committedInstallationTransaction {
			rollback(installationTransaction)
		}
	}()
	if _, err := installationTransaction.Exec(ctx, `
		SELECT 1 FROM carlina.installation WHERE singleton FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	writerContext, writerCancel := context.WithTimeout(ctx, 15*time.Second)
	defer writerCancel()
	input := CreateSecretSlotInput{Key: "authority-order-slot-" + suffix, Purpose: "embedding.api_key", Kind: "api_key"}
	writerDone := make(chan error, 1)
	go func() {
		plaintext := []byte("authority-order-material")
		_, _, ensureErr := repository.EnsureSecretMaterial(writerContext, adminID, input, plaintext, "authority-order-"+suffix)
		wipeBytes(plaintext)
		writerDone <- ensureErr
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		var waitingForAuthority bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_stat_activity
				WHERE datname = current_database()
				  AND pid <> pg_backend_pid()
				  AND wait_event_type = 'Lock'
				  AND query LIKE '%credential_key_generation%'
				  AND query LIKE '%FOR SHARE%'
			)`).Scan(&waitingForAuthority); err != nil {
			t.Fatal(err)
		}
		if waitingForAuthority {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("runtime-secret writer did not block on the installation FOR SHARE authority lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertStageSlotAbsent(t, ctx, pool, input.Key)
	if err := installationTransaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	committedInstallationTransaction = true
	if err := <-writerDone; err != nil {
		t.Fatalf("writer released after installation lock = %v", err)
	}
	assertStageMaterialCountForKey(t, ctx, pool, input.Key, 1)
}

func TestRuntimeImportStagingIsAtomicAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertSettingsTestUser(t, ctx, pool, "stage.admin."+suffix, "admin")
	cipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, keyring.ActiveKeyID())

	firstKey := "stage-a-" + suffix
	conflictKey := "stage-z-" + suffix
	if _, err := repository.CreateOrReuseSecretSlot(ctx, adminID, CreateSecretSlotInput{
		Key: conflictKey, Purpose: "embedding.api_key", Kind: "api_key",
	}, "stage-setup-"+suffix); err != nil {
		t.Fatal(err)
	}
	var revisionCountBefore int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_configuration_revisions`).Scan(&revisionCountBefore); err != nil {
		t.Fatal(err)
	}
	failureRequestID := "stage-second-slot-failure-" + suffix
	_, err = repository.StageRuntimeImport(ctx, adminID, stageImportInputForTest("second-slot-failure", []RuntimeImportSecretSlotInput{
		{Key: firstKey, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: []byte("first-stage-secret")},
		{Key: conflictKey, Purpose: "embedding.other", Kind: "api_key", Plaintext: []byte("second-stage-secret")},
	}), failureRequestID)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("second-slot StageRuntimeImport() error = %v, want ErrConflict", err)
	}
	assertStageSlotAbsent(t, ctx, pool, firstKey)
	assertStageMaterialCountForKey(t, ctx, pool, conflictKey, 0)
	assertStageAuditCount(t, ctx, pool, failureRequestID, 0)
	assertStageRevisionCount(t, ctx, pool, revisionCountBefore)

	builderFailureKeyA := "stage-builder-a-" + suffix
	builderFailureKeyB := "stage-builder-b-" + suffix
	builderSentinel := errors.New("builder must not disclose /private/path stage-builder-sentinel")
	builderFailureRequestID := "stage-builder-failure-" + suffix
	_, err = repository.StageRuntimeImport(ctx, adminID, StageRuntimeImportInput{
		SchemaVersion: 1,
		Slots: []RuntimeImportSecretSlotInput{
			{Key: builderFailureKeyB, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: []byte("builder-secret-b")},
			{Key: builderFailureKeyA, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: []byte("builder-secret-a")},
		},
		BuildDocument: func(map[string]string) (CanonicalDocument, error) { return CanonicalDocument{}, builderSentinel },
	}, builderFailureRequestID)
	if !errors.Is(err, ErrRuntimeUse) || strings.Contains(err.Error(), builderSentinel.Error()) {
		t.Fatalf("builder-failure StageRuntimeImport() error = %v, want redacted ErrRuntimeUse", err)
	}
	for _, key := range []string{builderFailureKeyA, builderFailureKeyB} {
		assertStageSlotAbsent(t, ctx, pool, key)
	}
	assertStageAuditCount(t, ctx, pool, builderFailureRequestID, 0)
	assertStageRevisionCount(t, ctx, pool, revisionCountBefore)

	stableKey := "stage-stable-" + suffix
	firstPlaintext := []byte("stage-stable-material-one")
	first, err := repository.StageRuntimeImport(ctx, adminID, stageImportInputForTest("stable", []RuntimeImportSecretSlotInput{
		{Key: stableKey, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: firstPlaintext},
	}), "stage-first-"+suffix)
	if err != nil || len(first.Slots) != 1 || first.Slots[0].State != "set" {
		t.Fatalf("first StageRuntimeImport() = %+v, %v", first, err)
	}
	wipeBytes(firstPlaintext)
	stableSlotID := first.Slots[0].ID
	assertStageMaterialCountForKey(t, ctx, pool, stableKey, 1)

	samePlaintext := []byte("stage-stable-material-one")
	same, err := repository.StageRuntimeImport(ctx, adminID, stageImportInputForTest("stable", []RuntimeImportSecretSlotInput{
		{Key: stableKey, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: samePlaintext},
	}), "stage-same-"+suffix)
	wipeBytes(samePlaintext)
	if err != nil || same.Revision.ID != first.Revision.ID || same.Slots[0].ID != stableSlotID || same.Slots[0].State != "set" {
		t.Fatalf("same StageRuntimeImport() = %+v, %v; want reused revision and slot", same, err)
	}
	assertStageMaterialCountForKey(t, ctx, pool, stableKey, 1)

	rotatedPlaintext := []byte("stage-stable-material-two")
	rotated, err := repository.StageRuntimeImport(ctx, adminID, stageImportInputForTest("stable", []RuntimeImportSecretSlotInput{
		{Key: stableKey, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: rotatedPlaintext},
	}), "stage-rotate-"+suffix)
	wipeBytes(rotatedPlaintext)
	if err != nil || rotated.Revision.ID == first.Revision.ID || rotated.Slots[0].ID != stableSlotID {
		t.Fatalf("rotated StageRuntimeImport() = %+v, %v", rotated, err)
	}
	assertStageMaterialCountForKey(t, ctx, pool, stableKey, 2)

	failedRotationPlaintext := []byte("stage-stable-material-three")
	_, err = repository.StageRuntimeImport(ctx, adminID, StageRuntimeImportInput{
		SchemaVersion: 1,
		Slots: []RuntimeImportSecretSlotInput{
			{Key: stableKey, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: failedRotationPlaintext},
		},
		BuildDocument: func(map[string]string) (CanonicalDocument, error) { return CanonicalDocument{}, builderSentinel },
	}, "stage-rotate-failure-"+suffix)
	wipeBytes(failedRotationPlaintext)
	if !errors.Is(err, ErrRuntimeUse) || strings.Contains(err.Error(), builderSentinel.Error()) {
		t.Fatalf("failed rotation StageRuntimeImport() error = %v, want redacted ErrRuntimeUse", err)
	}
	assertStageMaterialCountForKey(t, ctx, pool, stableKey, 2)
	if err := repository.WithSecretMaterial(ctx, SecretMaterialReference{SecretSlotID: stableSlotID, MaterialVersion: 2}, func(plaintext []byte) error {
		if string(plaintext) != "stage-stable-material-two" {
			return fmt.Errorf("rotation rollback left wrong active material")
		}
		return nil
	}); err != nil {
		t.Fatalf("rotation rollback active material = %v", err)
	}

	empty, err := repository.StageRuntimeImport(ctx, adminID, stageImportInputForTest("stable", []RuntimeImportSecretSlotInput{
		{Key: stableKey, Purpose: "embedding.api_key", Kind: "api_key"},
	}), "stage-empty-"+suffix)
	if err != nil || empty.Slots[0].State != "unset" || empty.Slots[0].ID != stableSlotID {
		t.Fatalf("empty StageRuntimeImport() = %+v, %v; want historical material retained but projection unset", empty, err)
	}
	assertStageMaterialCountForKey(t, ctx, pool, stableKey, 2)

	concurrentKey := "stage-concurrent-" + suffix
	concurrentContext, concurrentCancel := context.WithTimeout(ctx, 20*time.Second)
	defer concurrentCancel()
	type concurrentResult struct {
		result StagedRuntimeImport
		err    error
	}
	start := make(chan struct{})
	results := make(chan concurrentResult, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			plaintext := []byte("stage-concurrent-material")
			result, stageErr := repository.StageRuntimeImport(concurrentContext, adminID, stageImportInputForTest("concurrent", []RuntimeImportSecretSlotInput{
				{Key: concurrentKey, Purpose: "embedding.api_key", Kind: "api_key", Plaintext: plaintext},
			}), "stage-concurrent-"+suffix)
			wipeBytes(plaintext)
			results <- concurrentResult{result: result, err: stageErr}
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	var concurrentRevisionID, concurrentSlotID string
	for result := range results {
		if result.err != nil || len(result.result.Slots) != 1 {
			t.Fatalf("concurrent StageRuntimeImport() = %+v, %v", result.result, result.err)
		}
		if concurrentRevisionID == "" {
			concurrentRevisionID, concurrentSlotID = result.result.Revision.ID, result.result.Slots[0].ID
			continue
		}
		if result.result.Revision.ID != concurrentRevisionID || result.result.Slots[0].ID != concurrentSlotID {
			t.Fatalf("concurrent stage results diverged: first revision=%s slot=%s next=%+v", concurrentRevisionID, concurrentSlotID, result.result)
		}
	}
	assertStageMaterialCountForKey(t, ctx, pool, concurrentKey, 1)
}

func TestBrowserRuntimeStageUsesCurrentAuthorityAndClearsOnlySlotPointerAgainstPostgreSQL(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 4, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	adminID := insertSettingsTestUser(t, ctx, pool, "browser-stage.admin."+suffix, "admin")
	cipher, err := identity.NewCredentialCipher(settingsIntegrationTestActiveKeyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, keyring)
	if err != nil {
		t.Fatal(err)
	}
	setSettingsTestCredentialAuthority(t, ctx, pool, keyring.ActiveKeyID())
	slot, err := repository.CreateOrReuseSecretSlot(ctx, adminID, CreateSecretSlotInput{
		Key: "browser-stage-slot-" + suffix, Purpose: "embedding.api_key", Kind: "api_key",
	}, "browser-stage-slot-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	type browserProvider struct {
		CredentialSlotID string `json:"credential_slot_id"`
		Endpoint         string `json:"endpoint"`
	}
	makeDocument := func(revision int) CanonicalDocument {
		document, documentErr := CanonicalizeTypedDocument(struct {
			Domain    string            `json:"domain"`
			Revision  int               `json:"revision"`
			Providers []browserProvider `json:"providers"`
		}{
			Domain:   "browser-stage-" + suffix,
			Revision: revision,
			Providers: []browserProvider{{
				CredentialSlotID: slot.ID, Endpoint: "https://embedding.example.test",
			}},
		})
		if documentErr != nil {
			t.Fatal(documentErr)
		}
		return document
	}
	baseDocument := makeDocument(1)
	base, err := repository.CreateRevision(ctx, adminID, CreateRevisionInput{
		SchemaVersion: 1, Document: baseDocument,
	}, "browser-stage-base-"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	var expectedGeneration, authRevision int64
	if err := pool.QueryRow(ctx, `
		SELECT installation.runtime_configuration_activation_generation, user_account.auth_revision
		FROM carlina.installation AS installation
		CROSS JOIN carlina.users AS user_account
		WHERE installation.singleton AND user_account.user_id = $1::uuid`, adminID).Scan(&expectedGeneration, &authRevision); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sessionID := insertActivationSessionForTest(t, ctx, pool, adminID, authRevision, now, now.Add(time.Hour), now.Add(2*time.Hour))
	setPlaintext := []byte("browser-stage-current-authority")
	staged, err := repository.StageBrowserRuntime(ctx, adminID, sessionID, StageBrowserRuntimeInput{
		ExpectedActivationGeneration: expectedGeneration,
		ExpectedBaseRevisionID:       base.ID,
		SchemaVersion:                1,
		Document:                     makeDocument(2),
		Secrets: []BrowserSecretStageInput{{
			SecretSlotID: slot.ID, Action: BrowserCredentialSet, Plaintext: setPlaintext,
		}},
	}, "browser-stage-set-"+suffix)
	wipeBytes(setPlaintext)
	if err != nil || staged.CredentialStates[slot.ID].State != "set" {
		t.Fatalf("current-authority StageBrowserRuntime(set) = %+v, %v", staged, err)
	}
	var beforeEnvelopeVersion int64
	var beforeKeyID string
	var beforeNonce, beforeCiphertext []byte
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version, key_id, nonce, ciphertext
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, slot.ID).Scan(
		&beforeEnvelopeVersion, &beforeKeyID, &beforeNonce, &beforeCiphertext,
	); err != nil {
		t.Fatal(err)
	}
	defer wipeBytes(beforeNonce)
	defer wipeBytes(beforeCiphertext)
	if beforeEnvelopeVersion != 1 || beforeKeyID != keyring.ActiveKeyID() {
		t.Fatalf("browser material = version=%d key=%q", beforeEnvelopeVersion, beforeKeyID)
	}

	cleared, err := repository.StageBrowserRuntime(ctx, adminID, sessionID, StageBrowserRuntimeInput{
		ExpectedActivationGeneration: expectedGeneration,
		ExpectedBaseRevisionID:       staged.Revision.ID,
		SchemaVersion:                1,
		Document:                     makeDocument(3),
		Secrets: []BrowserSecretStageInput{{
			SecretSlotID: slot.ID, Action: BrowserCredentialClear,
		}},
	}, "browser-stage-clear-"+suffix)
	if err != nil || cleared.CredentialStates[slot.ID].State != "unset" {
		t.Fatalf("StageBrowserRuntime(clear) = %+v, %v", cleared, err)
	}
	var activeVersion *int64
	var state string
	if err := pool.QueryRow(ctx, `
		SELECT active_material_version, state
		FROM carlina.runtime_secret_slots
		WHERE secret_slot_id = $1::uuid`, slot.ID).Scan(&activeVersion, &state); err != nil {
		t.Fatal(err)
	}
	if activeVersion != nil || state != "unset" {
		t.Fatalf("cleared browser slot = active=%v state=%q", activeVersion, state)
	}
	var afterEnvelopeVersion int64
	var afterKeyID string
	var afterNonce, afterCiphertext []byte
	if err := pool.QueryRow(ctx, `
		SELECT envelope_version, key_id, nonce, ciphertext
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid AND material_version = 1`, slot.ID).Scan(
		&afterEnvelopeVersion, &afterKeyID, &afterNonce, &afterCiphertext,
	); err != nil {
		t.Fatal(err)
	}
	defer wipeBytes(afterNonce)
	defer wipeBytes(afterCiphertext)
	if afterEnvelopeVersion != beforeEnvelopeVersion || afterKeyID != beforeKeyID ||
		!bytes.Equal(afterNonce, beforeNonce) || !bytes.Equal(afterCiphertext, beforeCiphertext) {
		t.Fatalf("clear rewrote historical material: before=(%d,%q) after=(%d,%q)",
			beforeEnvelopeVersion, beforeKeyID, afterEnvelopeVersion, afterKeyID)
	}
}

func stageImportInputForTest(domain string, slots []RuntimeImportSecretSlotInput) StageRuntimeImportInput {
	return StageRuntimeImportInput{
		SchemaVersion: 1,
		Slots:         slots,
		BuildDocument: func(slotIDs map[string]string) (CanonicalDocument, error) {
			return CanonicalizeTypedDocument(struct {
				Domain string            `json:"domain"`
				Slots  map[string]string `json:"slots"`
			}{Domain: "stage-import-" + domain, Slots: slotIDs})
		},
	}
}

func assertStageSlotAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_secret_slots WHERE slot_key = $1`, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("runtime import failure left %d slot rows for %q", count, key)
	}
}

func assertStageMaterialCountForKey(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string, want int) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.runtime_secret_materials AS material
		JOIN carlina.runtime_secret_slots AS slot ON slot.secret_slot_id = material.secret_slot_id
		WHERE slot.slot_key = $1`, key).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("runtime import material count for %q = %d, want %d", key, count, want)
	}
}

func assertStageAuditCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, requestID string, want int) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.audit_events WHERE request_id = $1`, requestID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("runtime import audit count for %q = %d, want %d", requestID, count, want)
	}
}

func assertStageRevisionCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, want int) {
	t.Helper()
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.runtime_configuration_revisions`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("runtime import failure left %d revisions, want %d", count, want)
	}
}

func activateRuntimeForTest(t *testing.T, ctx context.Context, repository *Repository,
	adminID string, expectedGeneration, expectedNextGeneration int64, revisionID string, validationID int64, expectedAdapterBuild,
	definitionSetDigest, requestID string,
) {
	t.Helper()
	if err := repository.ActivateRuntime(ctx, adminID, expectedGeneration, revisionID, validationID,
		expectedAdapterBuild, "", "test activation", requestID,
		func(callbackContext context.Context, transaction database.Transaction, candidate ActivationCandidate) (string, error) {
			if candidate.NextGeneration() != expectedNextGeneration || candidate.DefinitionSetDigest() != definitionSetDigest {
				t.Fatalf("activation candidate = generation %d, digest %q", candidate.NextGeneration(), candidate.DefinitionSetDigest())
			}
			setReconciledDefinitionSetForTest(t, callbackContext, transaction, candidate)
			return definitionSetDigest, nil
		}); err != nil {
		t.Fatal(err)
	}
}

func setReconciledDefinitionSetForTest(t *testing.T, ctx context.Context, transaction database.Transaction,
	candidate ActivationCandidate,
) {
	t.Helper()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET embedding_manifest_generation = $1, embedding_manifest_digest = $2
		WHERE singleton`, candidate.NextGeneration(), candidate.DefinitionSetDigest()); err != nil {
		t.Fatal(err)
	}
}

func assertWipedRuntimePlaintext(t *testing.T, plaintext []byte) {
	t.Helper()
	if len(plaintext) == 0 {
		t.Fatal("expected callback-scoped plaintext")
	}
	for _, value := range plaintext {
		if value != 0 {
			t.Fatal("callback-scoped plaintext was not wiped")
		}
	}
}

func assertBootstrapPairCannotBeCrossWired(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(transaction)
	claimedAt := time.Now().UTC()
	expiresAt := claimedAt.Add(time.Minute)
	proofExpiresAt := expiresAt.Add(time.Minute)
	proofIDs := make([]string, 2)
	for index := range proofIDs {
		proofHash := fmt.Sprintf("%064x", time.Now().UnixNano()+int64(10+index))
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.bootstrap_proofs (proof_hash, proof_expires_at)
			VALUES ($1, $2) RETURNING bootstrap_proof_id::text`,
			proofHash, proofExpiresAt).Scan(&proofIDs[index]); err != nil {
			t.Fatal(err)
		}
	}
	sessionIDs := make([]string, 2)
	for index := range sessionIDs {
		cookieHash := fmt.Sprintf("%064x", time.Now().UnixNano()+int64(20+index))
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.bootstrap_sessions (
				bootstrap_proof_id, cookie_hash, claimed_at, expires_at
			) VALUES ($1::uuid, $2, $3, $4)
			RETURNING bootstrap_session_id::text`,
			proofIDs[index], cookieHash, claimedAt, expiresAt).Scan(&sessionIDs[index]); err != nil {
			t.Fatal(err)
		}
	}
	for index := range proofIDs {
		crossedSessionID := sessionIDs[1-index]
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.bootstrap_proofs
			SET state = 'claimed', bootstrap_session_id = $2::uuid, claimed_at = $3,
				session_expires_at = $4
			WHERE bootstrap_proof_id = $1::uuid`,
			proofIDs[index], crossedSessionID, claimedAt, expiresAt); err != nil {
			t.Fatal(err)
		}
	}
	err = transaction.Commit(ctx)
	assertSettingsPostgresCode(t, err, "23503")
}

func insertSettingsTestUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, username, role string) string {
	t.Helper()
	var userID string
	err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, state, system_role)
		VALUES ($1, $2, 'active', $3)
		RETURNING user_id::text`, username, "Settings integration "+role, role).Scan(&userID)
	if err != nil {
		t.Fatal(err)
	}
	return userID
}

// setSettingsTestCredentialAuthority is test-only migration-15 bootstrap. It
// initializes a fresh singleton once and otherwise requires the shared test
// authority to match the configured test key. It never simulates a rotation:
// those are covered by the authority/identity suites and have retirement rules.
func setSettingsTestCredentialAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool, activeKeyID string) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(transaction)
	var currentGeneration int64
	var currentKeyID *string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&currentGeneration, &currentKeyID); err != nil {
		t.Fatal(err)
	}
	if currentGeneration < 0 || (currentGeneration == 0 && currentKeyID != nil) ||
		(currentGeneration > 0 && currentKeyID == nil) {
		t.Fatalf("invalid test credential authority state: generation=%d key-present=%t", currentGeneration, currentKeyID != nil)
	}
	if currentGeneration == 0 {
		result, updateErr := transaction.Exec(ctx, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = 1
			WHERE singleton`, activeKeyID)
		if updateErr != nil || result.RowsAffected() != 1 {
			t.Fatalf("initialize test credential authority: result=%v error=%v", result, updateErr)
		}
	} else if *currentKeyID != activeKeyID {
		t.Fatalf("settings test authority key does not match the configured test key")
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func settingsTestCredentialAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (int64, *string) {
	t.Helper()
	var generation int64
	var activeKeyID *string
	if err := pool.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton`).Scan(&generation, &activeKeyID); err != nil {
		t.Fatal(err)
	}
	return generation, activeKeyID
}

func insertActivationSessionForTest(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	userID string, authRevision int64, createdAt, idleExpiresAt, absoluteExpiresAt time.Time,
) string {
	t.Helper()
	seed := time.Now().UnixNano()
	var sessionID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.sessions (
			user_id, token_hash, csrf_hash, auth_revision, client_label, created_at, last_seen_at,
			rotated_at, idle_expires_at, absolute_expires_at
		) VALUES ($1::uuid, $2, $3, $4, 'settings-activation-test', $5, $5, $5, $6, $7)
		RETURNING session_id::text`, userID, fmt.Sprintf("%064x", seed), fmt.Sprintf("%064x", seed+1), authRevision,
		createdAt, idleExpiresAt, absoluteExpiresAt).Scan(&sessionID); err != nil {
		t.Fatal(err)
	}
	return sessionID
}

func assertDeferredSecretSetDigestFailures(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	adminID, secretSlotID, suffix string,
) {
	t.Helper()
	zeroReferences, zeroDigest, err := normalizeSecretMaterialReferences(nil)
	if err != nil || len(zeroReferences) != 0 {
		t.Fatalf("zero-reference digest = %q, %v", zeroDigest, err)
	}
	wrongZeroDocument, err := CanonicalizeTypedDocument(struct {
		Domain string `json:"domain"`
		Case   string `json:"case"`
	}{Domain: "settings-integration", Case: "wrong-zero-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_configuration_revisions (
			schema_version, document, canonical_document, document_digest,
			secret_material_set_digest, created_by
		) VALUES (1, $1::jsonb, $2, $3, $4, $5::uuid)`,
		wrongZeroDocument.JSON(), string(wrongZeroDocument.JSON()), wrongZeroDocument.Digest(),
		strings.Repeat("a", 64), adminID)
	if err != nil {
		t.Fatal(err)
	}
	err = transaction.Commit(ctx)
	assertSettingsPostgresCode(t, err, "23514")

	boundReferenceDocument, err := CanonicalizeTypedDocument(struct {
		Domain string `json:"domain"`
		Case   string `json:"case"`
	}{Domain: "settings-integration", Case: "bound-reference-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	transaction, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var revisionID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_configuration_revisions (
			schema_version, document, canonical_document, document_digest,
			secret_material_set_digest, created_by
		) VALUES (1, $1::jsonb, $2, $3, $4, $5::uuid)
		RETURNING revision_id::text`,
		boundReferenceDocument.JSON(), string(boundReferenceDocument.JSON()), boundReferenceDocument.Digest(),
		zeroDigest, adminID).Scan(&revisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_revision_secret_materials (revision_id, secret_slot_id, material_version)
		VALUES ($1::uuid, $2::uuid, 1)`, revisionID, secretSlotID); err != nil {
		t.Fatal(err)
	}
	err = transaction.Commit(ctx)
	assertSettingsPostgresCode(t, err, "23514")
}

func assertSettingsPostgresCode(t *testing.T, err error, want string) {
	t.Helper()
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != want {
		t.Fatalf("database error = %v, want PostgreSQL code %s", err, want)
	}
}
