package settings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// BrowserRuntimeProviderInput borrows Credential; staging wipes it on every path.
type BrowserRuntimeProviderInput struct {
	ExpectedActivationGeneration int64
	ExpectedBaseRevisionID       string
	ProviderKey                  string
	Credential                   []byte
	BuildDocument                func(base RuntimeRevision, secretSlotID string) (CanonicalDocument, error)
}

func (BrowserRuntimeProviderInput) String() string { return "BrowserRuntimeProviderInput(redacted)" }
func (BrowserRuntimeProviderInput) GoString() string {
	return "settings.BrowserRuntimeProviderInput(redacted)"
}

// StageBrowserRuntimeProvider atomically appends one server-bound HTTP provider slot and draft.
func (repository *Repository) StageBrowserRuntimeProvider(ctx context.Context, actorUserID, actorSessionID string, input BrowserRuntimeProviderInput, requestID string) (StagedBrowserRuntime, error) {
	defer wipeBytes(input.Credential)
	if input.ExpectedActivationGeneration < 0 || !validSettingsUUID(input.ExpectedBaseRevisionID) || input.BuildDocument == nil || !settingsIdentifierPattern.MatchString(input.ProviderKey) || !ValidBrowserRuntimeProviderCredential(input.Credential) {
		return StagedBrowserRuntime{}, fmt.Errorf("%w: invalid embedding browser runtime stage", ErrInvalidInput)
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return StagedBrowserRuntime{}, fmt.Errorf("begin embedding browser runtime staging: %w", err)
	}
	defer rollback(tx)
	if err = lockRuntimeRevisionCreation(ctx, tx); err != nil {
		return StagedBrowserRuntime{}, err
	}
	generation, err := repository.lockRuntimeSecretMaterialWriteAuthority(ctx, tx)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if generation != input.ExpectedActivationGeneration {
		return StagedBrowserRuntime{}, ErrConflict
	}
	if err = requireAdminLocked(ctx, tx, actorUserID); err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err = requireCurrentAdministratorSessionLocked(ctx, tx, actorUserID, actorSessionID); err != nil {
		return StagedBrowserRuntime{}, err
	}
	base, err := latestRuntimeRevisionLocked(ctx, tx)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if base.ID != input.ExpectedBaseRevisionID {
		return StagedBrowserRuntime{}, ErrConflict
	}
	references, err := revisionSecretReferencesLocked(ctx, tx, base.ID)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	var baseDocument struct {
		Providers []struct {
			Key              string `json:"key"`
			CredentialSlotID string `json:"credential_slot_id"`
		} `json:"providers"`
	}
	if json.Unmarshal(base.Document, &baseDocument) != nil || len(baseDocument.Providers) < 1 {
		return StagedBrowserRuntime{}, ErrRuntimeUse
	}
	if len(baseDocument.Providers) >= 32 {
		return StagedBrowserRuntime{}, ErrConflict
	}
	for _, provider := range baseDocument.Providers {
		if provider.Key == input.ProviderKey {
			return StagedBrowserRuntime{}, ErrConflict
		}
	}
	slotKey := browserRuntimeProviderSlotKey(input.ProviderKey)
	created, err := tx.Exec(ctx, `INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by) VALUES ($1,$2,$3,$4::uuid) ON CONFLICT (slot_key) DO NOTHING`, slotKey, "embedding.api_key", "api_key", actorUserID)
	if err != nil {
		return StagedBrowserRuntime{}, mapSettingsDatabaseError("create embedding browser secret slot", err)
	}
	if created.RowsAffected() != 1 {
		return StagedBrowserRuntime{}, ErrConflict
	}
	slot, err := querySecretSlotByKey(ctx, tx, slotKey, true)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if slot.Purpose != "embedding.api_key" || slot.Kind != "api_key" || slot.State == "retired" {
		return StagedBrowserRuntime{}, ErrConflict
	}
	for _, provider := range baseDocument.Providers {
		if provider.CredentialSlotID == slot.ID {
			return StagedBrowserRuntime{}, ErrConflict
		}
	}
	for _, reference := range references {
		if reference.SecretSlotID == slot.ID {
			return StagedBrowserRuntime{}, ErrConflict
		}
	}
	credentialSetCount := 0
	if len(input.Credential) > 0 {
		reference, err := repository.appendBrowserSecretMaterialLocked(ctx, tx, actorUserID, slot, input.Credential)
		if err != nil {
			return StagedBrowserRuntime{}, err
		}
		references = append(references, reference)
		credentialSetCount = 1
	}
	document, err := input.BuildDocument(base, slot.ID)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return StagedBrowserRuntime{}, ErrConflict
		}
		return StagedBrowserRuntime{}, ErrRuntimeUse
	}
	endpoints, err := browserRuntimeEndpointsBySlot(document.JSON())
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	secrets := make([]BrowserSecretStageInput, 0, len(endpoints))
	for id := range endpoints {
		secrets = append(secrets, BrowserSecretStageInput{SecretSlotID: id})
	}
	revision, err := repository.createRevisionLocked(ctx, tx, actorUserID, CreateRevisionInput{SchemaVersion: base.SchemaVersion, Document: document, SecretMaterials: references, SupersedesRevision: base.ID}, requestID)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	states, err := browserStageCredentialMetadataLocked(ctx, tx, secrets, references)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err = insertAuditWithSession(ctx, tx, actorUserID, actorSessionID, "settings.runtime_browser_staged", "runtime_configuration_revision", revision.ID, requestID, map[string]any{"provider_count": len(secrets), "credential_set_count": credentialSetCount, "credential_rotate_count": 0, "credential_clear_count": 0}); err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return StagedBrowserRuntime{}, mapSettingsDatabaseError("commit embedding browser runtime staging", err)
	}
	return StagedBrowserRuntime{Revision: revision, CredentialStates: states}, nil
}

// ValidBrowserRuntimeProviderCredential accepts an optional bearer, without
// imposing the managed CPU preset's unrelated minimum key length.
func ValidBrowserRuntimeProviderCredential(credential []byte) bool {
	return len(credential) <= 4096 && !bytes.ContainsAny(credential, "\r\n\x00") && (len(credential) == 0 || len(bytes.TrimSpace(credential)) > 0)
}

func browserRuntimeProviderSlotKey(key string) string {
	hash := sha256.Sum256([]byte("carlina.embedding-runtime.slot.v1\x00" + key))
	return "embedding.provider." + hex.EncodeToString(hash[:])
}
