package settings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// BrowserRuntimeVertexInput borrows Credential; staging wipes it on every path.
type BrowserRuntimeVertexInput struct {
	ExpectedActivationGeneration int64
	ExpectedBaseRevisionID       string
	Credential                   []byte
	BuildDocument                func(base RuntimeRevision, secretSlotID string) (CanonicalDocument, error)
}

func (BrowserRuntimeVertexInput) String() string { return "BrowserRuntimeVertexInput(redacted)" }
func (BrowserRuntimeVertexInput) GoString() string {
	return "settings.BrowserRuntimeVertexInput(redacted)"
}

// StageBrowserRuntimeVertex atomically appends a fixed Vertex credential and successor draft.
func (repository *Repository) StageBrowserRuntimeVertex(ctx context.Context, actorUserID, actorSessionID string, input BrowserRuntimeVertexInput, requestID string) (StagedBrowserRuntime, error) {
	defer wipeBytes(input.Credential)
	raw := bytes.TrimSpace(input.Credential)
	if input.ExpectedActivationGeneration < 0 || !validSettingsUUID(input.ExpectedBaseRevisionID) || input.BuildDocument == nil || len(input.Credential) > 16368 || !json.Valid(raw) || len(raw) == 0 || raw[0] != '{' || raw[len(raw)-1] != '}' {
		return StagedBrowserRuntime{}, fmt.Errorf("%w: invalid Vertex browser runtime stage", ErrInvalidInput)
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return StagedBrowserRuntime{}, fmt.Errorf("begin Vertex browser runtime staging: %w", err)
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
	preset, _ := initialBrowserRuntimePreset(InitialBrowserRuntimePresetVertex)
	_, err = tx.Exec(ctx, `INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by) VALUES ($1,$2,$3,$4::uuid) ON CONFLICT (slot_key) DO NOTHING`, preset.slotKey, preset.purpose, preset.kind, actorUserID)
	if err != nil {
		return StagedBrowserRuntime{}, mapSettingsDatabaseError("create Vertex browser secret slot", err)
	}
	slot, err := querySecretSlotByKey(ctx, tx, preset.slotKey, true)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if slot.Purpose != preset.purpose || slot.Kind != preset.kind || slot.State == "retired" {
		return StagedBrowserRuntime{}, ErrConflict
	}
	for _, reference := range references {
		if reference.SecretSlotID == slot.ID {
			return StagedBrowserRuntime{}, ErrConflict
		}
	}
	reference, err := repository.appendBrowserSecretMaterialLocked(ctx, tx, actorUserID, slot, input.Credential)
	if err != nil {
		return StagedBrowserRuntime{}, err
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
	references = append(references, reference)
	revision, err := repository.createRevisionLocked(ctx, tx, actorUserID, CreateRevisionInput{SchemaVersion: base.SchemaVersion, Document: document, SecretMaterials: references, SupersedesRevision: base.ID}, requestID)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	states, err := browserStageCredentialMetadataLocked(ctx, tx, secrets, references)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err = insertAuditWithSession(ctx, tx, actorUserID, actorSessionID, "settings.runtime_browser_staged", "runtime_configuration_revision", revision.ID, requestID, map[string]any{"provider_count": len(secrets), "credential_set_count": 1, "credential_rotate_count": 0, "credential_clear_count": 0}); err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return StagedBrowserRuntime{}, mapSettingsDatabaseError("commit Vertex browser runtime staging", err)
	}
	return StagedBrowserRuntime{Revision: revision, CredentialStates: states}, nil
}
