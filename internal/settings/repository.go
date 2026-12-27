package settings

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

var (
	settingsUUIDPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	settingsIdentifierPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	settingsBuildPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9._:+-]{0,199}$`)
)

// Repository owns runtime-setting persistence and the transaction boundary for
// atomic activation. Provider adapters, manifest import, API, and UI behavior
// remain in their dedicated layers.
type Repository struct {
	pool    *pgxpool.Pool
	keyring *identity.CredentialKeyring
}

// activationTransaction intentionally exposes only the lifecycle-free
// database.Transaction surface to an activation reconciler. Its wrapped pgx
// transaction remains private to ActivateRuntime, which is solely responsible
// for commit and rollback.
type activationTransaction struct {
	transaction pgx.Tx
}

func (transaction *activationTransaction) Exec(ctx context.Context, query string, arguments ...any) (pgconn.CommandTag, error) {
	return transaction.transaction.Exec(ctx, query, arguments...)
}

func (transaction *activationTransaction) Query(ctx context.Context, query string, arguments ...any) (pgx.Rows, error) {
	return transaction.transaction.Query(ctx, query, arguments...)
}

func (transaction *activationTransaction) QueryRow(ctx context.Context, query string, arguments ...any) pgx.Row {
	return transaction.transaction.QueryRow(ctx, query, arguments...)
}

func NewRepository(pool *pgxpool.Pool, keyring *identity.CredentialKeyring) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("settings database pool is required")
	}
	if keyring == nil || keyring.ActiveKeyID() == "" {
		return nil, fmt.Errorf("settings credential keyring is required")
	}
	return &Repository{pool: pool, keyring: keyring}, nil
}

// RequireAdministrator performs a read-only authorization check for an
// orchestration boundary that must reject unauthorized work before it reads
// files, decrypts material, or invokes a provider. Mutation methods still
// repeat this check while holding their own transaction locks.
func (repository *Repository) RequireAdministrator(ctx context.Context, actorUserID string) error {
	if !validSettingsUUID(actorUserID) {
		return ErrForbidden
	}
	var authorized bool
	if err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.users
			WHERE user_id = $1::uuid AND state = 'active' AND system_role = 'admin'
		)`, actorUserID).Scan(&authorized); err != nil {
		return fmt.Errorf("authorize settings administrator: %w", err)
	}
	if !authorized {
		return ErrForbidden
	}
	return nil
}

// RequireCurrentAdministratorSession is the browser authorization gate. It is
// intentionally separate from RequireAdministrator so protected CLI recovery
// operations remain possible without a browser session.
func (repository *Repository) RequireCurrentAdministratorSession(ctx context.Context, actorUserID, actorSessionID string) error {
	if !validSettingsUUID(actorUserID) || !validSettingsUUID(actorSessionID) {
		return ErrForbidden
	}
	var authorized bool
	if err := repository.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM carlina.sessions AS session
			JOIN carlina.users AS actor ON actor.user_id = session.user_id
			WHERE session.session_id = $1::uuid AND session.user_id = $2::uuid
			  AND session.revoked_at IS NULL AND session.auth_revision = actor.auth_revision
			  AND actor.state = 'active' AND actor.system_role = 'admin'
			  AND session.idle_expires_at > clock_timestamp()
			  AND session.absolute_expires_at > clock_timestamp()
		)`, actorSessionID, actorUserID).Scan(&authorized); err != nil {
		return fmt.Errorf("authorize current settings session: %w", err)
	}
	if !authorized {
		return ErrForbidden
	}
	return nil
}

type CreateSecretSlotInput struct {
	Key     string
	Purpose string
	Kind    string
}

// SecretSlot is deliberately an envelope-free, safe projection.
type SecretSlot struct {
	ID                    string    `json:"id"`
	Key                   string    `json:"key"`
	Purpose               string    `json:"purpose"`
	Kind                  string    `json:"kind"`
	State                 string    `json:"state"`
	ActiveMaterialVersion *int64    `json:"active_material_version,omitempty"`
	PublicFingerprint     *string   `json:"public_fingerprint,omitempty"`
	Revision              int64     `json:"revision"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

type AddSecretMaterialInput struct {
	SecretSlotID         string
	ExpectedSlotRevision int64
}

// SecretMaterialReference is the exact immutable material identity that a
// revision binds. It does not contain an envelope, fingerprint, or plaintext.
type SecretMaterialReference struct {
	SecretSlotID    string `json:"secret_slot_id"`
	MaterialVersion int64  `json:"material_version"`
}

type CreateRevisionInput struct {
	SchemaVersion      int
	Document           CanonicalDocument
	SecretMaterials    []SecretMaterialReference
	SupersedesRevision string
}

// RuntimeImportSecretSlotInput is one borrowed, mutable secret value needed
// while staging a complete runtime import. Plaintext remains caller-owned: the
// repository neither retains nor wipes it. It is deliberately omitted from
// JSON and redacted from formatting so this input cannot accidentally become a
// logging DTO.
//
// The slot metadata is stable and public; it is normalized and locked by Key
// inside StageRuntimeImport before any revision is created.
type RuntimeImportSecretSlotInput struct {
	Key       string `json:"key"`
	Purpose   string `json:"purpose"`
	Kind      string `json:"kind"`
	Plaintext []byte `json:"-"`
}

func (RuntimeImportSecretSlotInput) String() string {
	return "RuntimeImportSecretSlotInput(redacted)"
}

func (RuntimeImportSecretSlotInput) GoString() string {
	return "settings.RuntimeImportSecretSlotInput(redacted)"
}

// RuntimeImportSlotProjection is the safe outcome for one staged slot. It
// intentionally contains no material version, fingerprint, envelope, or
// plaintext. State describes the imported revision reference, rather than a
// historical active value retained on an empty import.
type RuntimeImportSlotProjection struct {
	Key   string `json:"key"`
	ID    string `json:"id"`
	State string `json:"state"`
}

// StageRuntimeImportInput makes one fully staged runtime revision atomic with
// all slot/material changes. BuildDocument receives a new map containing only
// stable slot keys and opaque IDs allocated or reread inside the transaction.
// It must be deterministic and must not perform I/O or retain the map.
//
// Plaintext buffers in Slots are borrowed. The provider/import bridge owns and
// wipes them after this method returns, including when it returns an error.
type StageRuntimeImportInput struct {
	SchemaVersion      int                                                `json:"-"`
	Slots              []RuntimeImportSecretSlotInput                     `json:"-"`
	BuildDocument      func(map[string]string) (CanonicalDocument, error) `json:"-"`
	SupersedesRevision string                                             `json:"-"`
}

func (StageRuntimeImportInput) String() string {
	return "StageRuntimeImportInput(redacted)"
}

func (StageRuntimeImportInput) GoString() string {
	return "settings.StageRuntimeImportInput(redacted)"
}

// StagedRuntimeImport is the safe result of StageRuntimeImport. Slots are
// sorted by stable slot key and Revision is the ordinary safe immutable
// revision projection.
type StagedRuntimeImport struct {
	Revision RuntimeRevision               `json:"revision"`
	Slots    []RuntimeImportSlotProjection `json:"slots"`
}

// BrowserCredentialAction is a closed vocabulary. Browser callers cannot name
// slots, material versions, or arbitrary document fields; runtimeconfig
// derives private slot identities from the immutable base revision.
type BrowserCredentialAction string

const (
	BrowserCredentialUnchanged BrowserCredentialAction = "unchanged"
	BrowserCredentialSet       BrowserCredentialAction = "set"
	BrowserCredentialRotate    BrowserCredentialAction = "rotate"
	BrowserCredentialClear     BrowserCredentialAction = "clear"
)

// BrowserSecretStageInput is an internal runtimeconfig-to-settings hand-off.
// SecretSlotID is never returned to a browser. Plaintext is borrowed and the
// runtimeconfig caller owns wiping it after StageBrowserRuntime returns.
type BrowserSecretStageInput struct {
	SecretSlotID string                  `json:"-"`
	Action       BrowserCredentialAction `json:"action"`
	Plaintext    []byte                  `json:"-"`
}

func (BrowserSecretStageInput) String() string { return "BrowserSecretStageInput(redacted)" }

func (BrowserSecretStageInput) GoString() string { return "settings.BrowserSecretStageInput(redacted)" }

// StageBrowserRuntimeInput creates exactly one successor of the current
// linear draft head. Document is built from a typed runtimeconfig patch, never
// arbitrary browser JSON. Each base provider must have one secret action;
// unchanged actions bind the exact immutable base material reference.
type StageBrowserRuntimeInput struct {
	ExpectedActivationGeneration int64                     `json:"-"`
	ExpectedBaseRevisionID       string                    `json:"-"`
	SchemaVersion                int                       `json:"-"`
	Document                     CanonicalDocument         `json:"-"`
	Secrets                      []BrowserSecretStageInput `json:"-"`
}

func (StageBrowserRuntimeInput) String() string { return "StageBrowserRuntimeInput(redacted)" }

func (StageBrowserRuntimeInput) GoString() string {
	return "settings.StageBrowserRuntimeInput(redacted)"
}

// BrowserRuntimeStatus is a shallow persistence projection used only to build
// runtimeconfig browser DTOs. It excludes documents, digests, adapter builds,
// slot/material identities, and all encrypted material facts.
type BrowserRuntimeStatus struct {
	ActivationGeneration int64
	ActiveRevisionID     *string
	LatestRevisionID     *string
	Revisions            []BrowserRuntimeRevisionSummary
}

type BrowserRuntimeRevisionSummary struct {
	RevisionID       string
	CreationSequence int64
	CreatedAt        time.Time
	Validation       *BrowserRuntimeValidation
}

// BrowserRuntimeValidation is internal metadata used to render a revision's
// validation state. It is always queried for one supplied adapter build, so a
// successful validation from an old binary can never be projected as current.
// AdapterBuild itself remains private to settings/runtimeconfig.
type BrowserRuntimeValidation struct {
	ID        int64
	Status    string
	Code      string
	CreatedAt time.Time
}

// BrowserRuntimeCredentialMetadata is an internal, revision-scoped fact. Its
// map key is a slot ID only while runtimeconfig translates it into a provider
// projection; neither that key nor material versions leave the browser DTO.
type BrowserRuntimeCredentialMetadata struct {
	State       string
	Fingerprint *string
	CreatedAt   *time.Time
}

// StagedBrowserRuntime is the transaction-captured outcome of browser staging.
// CredentialStates are keyed only by internal slots while runtimeconfig turns
// them into provider projections; every set value was read through the new
// revision's immutable material reference before the transaction committed.
// This lets a successful browser stage return deterministically even if its
// session is revoked immediately after commit.
type StagedBrowserRuntime struct {
	Revision         RuntimeRevision
	CredentialStates map[string]BrowserRuntimeCredentialMetadata
}

// InitialBrowserRuntimeStageInput is the one-time, browser-session-fenced
// runtime genesis hand-off. Credential is borrowed and wiped by settings on
// every return path. BuildDocument receives only the newly allocated fixed
// preset slot ID; it cannot choose the slot, material, or revision lineage.
type InitialBrowserRuntimeStageInput struct {
	Preset        string                                               `json:"-"`
	Credential    []byte                                               `json:"-"`
	BuildDocument func(secretSlotID string) (CanonicalDocument, error) `json:"-"`
}

func (InitialBrowserRuntimeStageInput) String() string {
	return "settings.InitialBrowserRuntimeStageInput(redacted)"
}

func (InitialBrowserRuntimeStageInput) GoString() string {
	return "settings.InitialBrowserRuntimeStageInput(redacted)"
}

// StagedInitialBrowserRuntime remains an internal cross-package result. The
// browser-facing runtimeconfig service projects the contained revision into
// its existing safe BrowserRevision before it can reach HTTP.
type StagedInitialBrowserRuntime struct {
	Revision         RuntimeRevision
	CredentialStates map[string]BrowserRuntimeCredentialMetadata
}

// RuntimeRevision is the safe semantic configuration projection. The secret
// material-set digest is intentionally not returned because it names private
// credential versions; the resolver can obtain it through a later internal
// path without exposing it to Settings responses.
type RuntimeRevision struct {
	ID               string          `json:"id"`
	CreationSequence int64           `json:"creation_sequence"`
	SchemaVersion    int             `json:"schema_version"`
	Document         json.RawMessage `json:"document"`
	Digest           string          `json:"digest"`
	CreatedAt        time.Time       `json:"created_at"`
	SupersedesID     *string         `json:"supersedes_id,omitempty"`
}

type ValidationDetails struct {
	Code string `json:"code"`
}

type RecordValidationInput struct {
	RevisionID          string
	AdapterBuild        string
	Status              string
	DefinitionSetDigest string
	Details             ValidationDetails
}

type RuntimeValidation struct {
	ID                  int64             `json:"id"`
	RevisionID          string            `json:"revision_id"`
	AdapterBuild        string            `json:"adapter_build"`
	Status              string            `json:"status"`
	DefinitionSetDigest *string           `json:"definition_set_digest,omitempty"`
	Details             ValidationDetails `json:"details"`
	CreatedAt           time.Time         `json:"created_at"`
}

type ActiveRuntime struct {
	ActivationGeneration int64   `json:"activation_generation"`
	RevisionID           *string `json:"revision_id,omitempty"`
	RuntimeDigest        *string `json:"runtime_digest,omitempty"`
	DefinitionSetDigest  *string `json:"definition_set_digest,omitempty"`
	// AdapterBuild is the safe adapter identity recorded by the successful
	// validation selected by the active activation. It deliberately does not
	// expose provider configuration or any secret-material identity.
	AdapterBuild *string `json:"adapter_build,omitempty"`
}

// ActivationCandidate is an opaque, transaction-scoped activation fact. It is
// created only after the installation pointer, immutable revision, successful
// validation, and referenced secret metadata have been locked. It is supplied
// only to ActivateRuntime's reconciliation callback and cannot finalize or
// control the surrounding transaction.
//
// Its fields intentionally remain private: this is an internal concurrency
// fence, not a settings or API response type.
type ActivationCandidate struct {
	repository              *Repository
	actorUserID             string
	expectedGeneration      int64
	nextGeneration          int64
	validationID            int64
	adapterBuild            string
	revisionID              string
	revisionDigest          string
	secretMaterialSetDigest string
	definitionSetDigest     string
	materialReferences      []SecretMaterialReference
}

func (candidate ActivationCandidate) NextGeneration() int64 {
	return candidate.nextGeneration
}

func (candidate ActivationCandidate) DefinitionSetDigest() string {
	return candidate.definitionSetDigest
}

func (ActivationCandidate) String() string {
	return "ActivationCandidate(redacted)"
}

func (ActivationCandidate) GoString() string {
	return "settings.ActivationCandidate(redacted)"
}

// ResolvedRuntime is the immutable runtime snapshot supplied to a loader
// callback. It is intentionally not an API projection: its private fields
// prevent accidental JSON or formatting disclosure, while its accessors give
// a resolver the exact identity required for coherent adapter construction and
// cache keys.
type ResolvedRuntime struct {
	revision             RuntimeRevision
	activationGeneration int64
	runtimeDigest        string
	definitionSetDigest  string
	adapterBuild         string
}

func (runtime ResolvedRuntime) Revision() RuntimeRevision {
	revision := runtime.revision
	revision.Document = append(json.RawMessage(nil), runtime.revision.Document...)
	return revision
}

func (runtime ResolvedRuntime) ActivationGeneration() int64 {
	return runtime.activationGeneration
}

func (runtime ResolvedRuntime) RuntimeDigest() string {
	return runtime.runtimeDigest
}

func (runtime ResolvedRuntime) DefinitionSetDigest() string {
	return runtime.definitionSetDigest
}

// AdapterBuild returns the adapter implementation identity that successfully
// validated this active runtime. It is empty for an unactivated draft loaded
// with WithRuntimeRevision.
func (runtime ResolvedRuntime) AdapterBuild() string {
	return runtime.adapterBuild
}

func (ResolvedRuntime) String() string {
	return "ResolvedRuntime(redacted)"
}

func (ResolvedRuntime) GoString() string {
	return "settings.ResolvedRuntime(redacted)"
}

// RuntimeSecretMaterial is available only while a WithRuntimeRevision or
// WithActiveRuntime callback runs. Plaintext returns the callback-scoped
// buffer directly so a decoder can avoid a second, longer-lived copy. The
// repository wipes that buffer immediately after the callback returns; callers
// must not retain it.
//
// The identifying facts map an immutable runtime document to the exact secret
// material it references without exposing envelope data or making this an API
// response DTO.
type RuntimeSecretMaterial struct {
	secretSlotID    string
	purpose         string
	kind            string
	materialVersion int64
	plaintext       []byte
}

func (material RuntimeSecretMaterial) SecretSlotID() string {
	return material.secretSlotID
}

func (material RuntimeSecretMaterial) Purpose() string {
	return material.purpose
}

func (material RuntimeSecretMaterial) Kind() string {
	return material.kind
}

func (material RuntimeSecretMaterial) MaterialVersion() int64 {
	return material.materialVersion
}

func (material RuntimeSecretMaterial) Plaintext() []byte {
	return material.plaintext
}

func (RuntimeSecretMaterial) String() string {
	return "RuntimeSecretMaterial(redacted)"
}

func (RuntimeSecretMaterial) GoString() string {
	return "settings.RuntimeSecretMaterial(redacted)"
}

func (repository *Repository) CreateOrReuseSecretSlot(ctx context.Context, actorUserID string,
	input CreateSecretSlotInput, requestID string,
) (SecretSlot, error) {
	normalized, err := normalizeSecretSlotInput(input)
	if err != nil {
		return SecretSlot{}, err
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return SecretSlot{}, fmt.Errorf("begin secret slot creation: %w", err)
	}
	defer rollback(transaction)
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return SecretSlot{}, err
	}

	row := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ($1, $2, $3, $4::uuid)
		ON CONFLICT (slot_key) DO NOTHING
		RETURNING secret_slot_id::text, slot_key, purpose, kind, state,
			active_material_version, NULL::text, slot_revision, created_at, updated_at`,
		normalized.Key, normalized.Purpose, normalized.Kind, actorUserID)
	slot, err := scanSecretSlot(row)
	inserted := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		slot, err = querySecretSlotByKey(ctx, transaction, normalized.Key, true)
	}
	if err != nil {
		return SecretSlot{}, mapSettingsDatabaseError("create or reread secret slot", err)
	}
	if slot.Purpose != normalized.Purpose || slot.Kind != normalized.Kind {
		return SecretSlot{}, fmt.Errorf("%w: secret slot key is already assigned", ErrConflict)
	}
	if inserted {
		if err := insertAudit(ctx, transaction, actorUserID, "settings.secret_slot_created", "runtime_secret_slot",
			slot.ID, requestID, map[string]any{"key": slot.Key, "purpose": slot.Purpose, "kind": slot.Kind}); err != nil {
			return SecretSlot{}, err
		}
	}
	if err := transaction.Commit(ctx); err != nil {
		return SecretSlot{}, fmt.Errorf("commit secret slot creation: %w", err)
	}
	return slot, nil
}

// EnsureSecretMaterial atomically creates or reuses a stable secret slot and
// makes its active material match plaintext. An empty plaintext deliberately
// means "no imported material": it creates or reuses the stable slot but
// never clears or retires a historical/current material. The caller owns and
// wipes plaintext; this method keeps no plaintext field or cache.
func (repository *Repository) EnsureSecretMaterial(ctx context.Context, actorUserID string,
	input CreateSecretSlotInput, plaintext []byte, requestID string,
) (SecretSlot, *SecretMaterialReference, error) {
	normalized, err := normalizeSecretSlotInput(input)
	if err != nil {
		return SecretSlot{}, nil, err
	}
	if len(plaintext) > 16368 {
		return SecretSlot{}, nil, fmt.Errorf("%w: secret material is too large", ErrInvalidInput)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return SecretSlot{}, nil, fmt.Errorf("begin secret material ensure: %w", err)
	}
	defer rollback(transaction)
	if _, err := repository.lockRuntimeSecretMaterialWriteAuthority(ctx, transaction); err != nil {
		return SecretSlot{}, nil, err
	}
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return SecretSlot{}, nil, err
	}
	slot, err := repository.ensureSecretSlotLocked(ctx, transaction, actorUserID, normalized, requestID)
	if err != nil {
		return SecretSlot{}, nil, err
	}
	updated, reference, err := repository.ensureSecretMaterialLocked(ctx, transaction, actorUserID, slot, plaintext, requestID)
	if err != nil {
		return SecretSlot{}, nil, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return SecretSlot{}, nil, fmt.Errorf("commit secret material ensure: %w", err)
	}
	return updated, reference, nil
}

// ensureSecretSlotLocked creates or rereads one slot while the caller owns a
// larger transaction. Its insert audit is part of that same transaction, so a
// later material, document, or revision failure cannot leave an orphan slot or
// audit record behind.
func (repository *Repository) ensureSecretSlotLocked(ctx context.Context, transaction database.Transaction,
	actorUserID string, input CreateSecretSlotInput, requestID string,
) (SecretSlot, error) {
	row := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ($1, $2, $3, $4::uuid)
		ON CONFLICT (slot_key) DO NOTHING
		RETURNING secret_slot_id::text, slot_key, purpose, kind, state,
			active_material_version, NULL::text, slot_revision, created_at, updated_at`,
		input.Key, input.Purpose, input.Kind, actorUserID)
	slot, err := scanSecretSlot(row)
	inserted := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		slot, err = querySecretSlotByKey(ctx, transaction, input.Key, true)
	}
	if err != nil {
		return SecretSlot{}, mapSettingsDatabaseError("create or reread secret slot", err)
	}
	if slot.Purpose != input.Purpose || slot.Kind != input.Kind {
		return SecretSlot{}, fmt.Errorf("%w: secret slot key is already assigned", ErrConflict)
	}
	if inserted {
		if err := insertAudit(ctx, transaction, actorUserID, "settings.secret_slot_created", "runtime_secret_slot",
			slot.ID, requestID, map[string]any{"key": slot.Key, "purpose": slot.Purpose, "kind": slot.Kind}); err != nil {
			return SecretSlot{}, err
		}
	}
	return slot, nil
}

// ensureSecretMaterialLocked reuses the currently active material only after
// a constant-time comparison; otherwise it appends exactly one encrypted
// version and advances the slot in the caller's transaction. Empty plaintext
// deliberately retains historical active material but returns no reference,
// which lets an import project that credential as unset.
func (repository *Repository) ensureSecretMaterialLocked(ctx context.Context, transaction database.Transaction,
	actorUserID string, slot SecretSlot, plaintext []byte, requestID string,
) (SecretSlot, *SecretMaterialReference, error) {
	if len(plaintext) == 0 {
		return slot, nil, nil
	}
	if slot.State == "retired" {
		return SecretSlot{}, nil, ErrConflict
	}
	if slot.ActiveMaterialVersion != nil {
		current, err := repository.openSecretMaterialLocked(ctx, transaction, slot.ID, *slot.ActiveMaterialVersion)
		if err != nil {
			return SecretSlot{}, nil, err
		}
		equal := subtle.ConstantTimeCompare(current, plaintext) == 1
		wipeBytes(current)
		if equal {
			return slot, &SecretMaterialReference{SecretSlotID: slot.ID, MaterialVersion: *slot.ActiveMaterialVersion}, nil
		}
	}

	var nextVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(max(material_version), 0) + 1
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid`, slot.ID).Scan(&nextVersion); err != nil {
		return SecretSlot{}, nil, fmt.Errorf("allocate secret material version: %w", err)
	}
	envelope, err := repository.keyring.Seal(secretMaterialPurpose(slot.ID, nextVersion), plaintext)
	if err != nil {
		return SecretSlot{}, nil, fmt.Errorf("seal runtime secret material: %w", err)
	}
	defer envelope.Wipe()
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials (
			secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, envelope_version, created_by
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, 1, $7::uuid)`,
		slot.ID, nextVersion, slot.Purpose, envelope.KeyID, envelope.Nonce, envelope.Ciphertext, actorUserID); err != nil {
		return SecretSlot{}, nil, mapSettingsDatabaseError("store ensured secret material", err)
	}
	updated, err := advanceSecretSlotMaterial(ctx, transaction, slot, nextVersion)
	if err != nil {
		return SecretSlot{}, nil, err
	}
	if err := insertAudit(ctx, transaction, actorUserID, "settings.secret_material_ensured", "runtime_secret_slot",
		updated.ID, requestID, map[string]any{"material_changed": true}); err != nil {
		return SecretSlot{}, nil, err
	}
	return updated, &SecretMaterialReference{SecretSlotID: updated.ID, MaterialVersion: nextVersion}, nil
}

// AddSecretMaterial encrypts one new material version and atomically advances
// its slot's public pointer. The caller owns plaintext and must wipe its slice
// after this call returns; the repository retains no plaintext field or cache.
func (repository *Repository) AddSecretMaterial(ctx context.Context, actorUserID string,
	input AddSecretMaterialInput, plaintext []byte, requestID string,
) (SecretSlot, error) {
	if !validSettingsUUID(input.SecretSlotID) || input.ExpectedSlotRevision < 1 ||
		len(plaintext) < 1 || len(plaintext) > 16368 {
		return SecretSlot{}, fmt.Errorf("%w: invalid secret material request", ErrInvalidInput)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return SecretSlot{}, fmt.Errorf("begin secret material creation: %w", err)
	}
	defer rollback(transaction)
	if _, err := repository.lockRuntimeSecretMaterialWriteAuthority(ctx, transaction); err != nil {
		return SecretSlot{}, err
	}
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return SecretSlot{}, err
	}

	slot, err := querySecretSlotByID(ctx, transaction, input.SecretSlotID, true)
	if err != nil {
		return SecretSlot{}, err
	}
	if slot.Revision != input.ExpectedSlotRevision || slot.State == "retired" {
		return SecretSlot{}, ErrConflict
	}
	var nextVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(max(material_version), 0) + 1
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid`, slot.ID).Scan(&nextVersion); err != nil {
		return SecretSlot{}, fmt.Errorf("allocate secret material version: %w", err)
	}
	envelope, err := repository.keyring.Seal(secretMaterialPurpose(slot.ID, nextVersion), plaintext)
	if err != nil {
		return SecretSlot{}, fmt.Errorf("seal runtime secret material: %w", err)
	}
	defer envelope.Wipe()
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials (
			secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, envelope_version, created_by
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, 1, $7::uuid)`,
		slot.ID, nextVersion, slot.Purpose, envelope.KeyID, envelope.Nonce, envelope.Ciphertext, actorUserID); err != nil {
		return SecretSlot{}, mapSettingsDatabaseError("store secret material", err)
	}
	row := transaction.QueryRow(ctx, `
		WITH updated AS (
			UPDATE carlina.runtime_secret_slots
			SET active_material_version = $2, state = 'set', slot_revision = slot_revision + 1,
				updated_at = clock_timestamp()
			WHERE secret_slot_id = $1::uuid AND slot_revision = $3
			RETURNING secret_slot_id, slot_key, purpose, kind, state, active_material_version,
				slot_revision, created_at, updated_at
		)
		SELECT updated.secret_slot_id::text, updated.slot_key, updated.purpose, updated.kind, updated.state,
			updated.active_material_version, material.public_fingerprint::text, updated.slot_revision,
			updated.created_at, updated.updated_at
		FROM updated
		JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = updated.secret_slot_id
		 AND material.material_version = updated.active_material_version`, slot.ID, nextVersion, input.ExpectedSlotRevision)
	updated, err := scanSecretSlot(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return SecretSlot{}, ErrConflict
	}
	if err != nil {
		return SecretSlot{}, mapSettingsDatabaseError("advance secret slot", err)
	}
	if err := insertAudit(ctx, transaction, actorUserID, "settings.secret_material_added", "runtime_secret_slot",
		updated.ID, requestID, map[string]any{"material_changed": true}); err != nil {
		return SecretSlot{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return SecretSlot{}, fmt.Errorf("commit secret material creation: %w", err)
	}
	return updated, nil
}

// WithSecretMaterial opens exactly one persisted material for an internal
// caller, wipes it when the callback returns, and never places plaintext in an
// exported result. Future resolver code uses this boundary to build adapters.
func (repository *Repository) WithSecretMaterial(ctx context.Context, reference SecretMaterialReference,
	use func([]byte) error,
) error {
	if !validSecretMaterialReference(reference) || use == nil {
		return fmt.Errorf("%w: invalid secret material read", ErrInvalidInput)
	}
	var keyID string
	var nonce, ciphertext []byte
	err := repository.pool.QueryRow(ctx, `
		SELECT key_id, nonce, ciphertext
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid AND material_version = $2`,
		reference.SecretSlotID, reference.MaterialVersion).Scan(&keyID, &nonce, &ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("load runtime secret material: %w", err)
	}
	defer wipeBytes(nonce)
	defer wipeBytes(ciphertext)
	plaintext, err := repository.keyring.Open(secretMaterialPurpose(reference.SecretSlotID, reference.MaterialVersion), keyID, nonce, ciphertext)
	if err != nil {
		return fmt.Errorf("open runtime secret material: %w", err)
	}
	defer wipeBytes(plaintext)
	return use(plaintext)
}

func (repository *Repository) openSecretMaterialLocked(ctx context.Context, transaction database.Transaction,
	secretSlotID string, materialVersion int64,
) ([]byte, error) {
	var keyID string
	var nonce, ciphertext []byte
	err := transaction.QueryRow(ctx, `
		SELECT key_id, nonce, ciphertext
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid AND material_version = $2
		FOR SHARE`, secretSlotID, materialVersion).Scan(&keyID, &nonce, &ciphertext)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, fmt.Errorf("load current runtime secret material: %w", err)
	}
	defer wipeBytes(nonce)
	defer wipeBytes(ciphertext)
	plaintext, err := repository.keyring.Open(secretMaterialPurpose(secretSlotID, materialVersion), keyID, nonce, ciphertext)
	if err != nil {
		return nil, fmt.Errorf("open current runtime secret material: %w", err)
	}
	return plaintext, nil
}

func advanceSecretSlotMaterial(ctx context.Context, transaction database.Transaction, slot SecretSlot,
	nextVersion int64,
) (SecretSlot, error) {
	row := transaction.QueryRow(ctx, `
		WITH updated AS (
			UPDATE carlina.runtime_secret_slots
			SET active_material_version = $2, state = 'set', slot_revision = slot_revision + 1,
				updated_at = clock_timestamp()
			WHERE secret_slot_id = $1::uuid AND slot_revision = $3 AND state <> 'retired'
			RETURNING secret_slot_id, slot_key, purpose, kind, state, active_material_version,
				slot_revision, created_at, updated_at
		)
		SELECT updated.secret_slot_id::text, updated.slot_key, updated.purpose, updated.kind, updated.state,
			updated.active_material_version, material.public_fingerprint::text, updated.slot_revision,
			updated.created_at, updated.updated_at
		FROM updated
		JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = updated.secret_slot_id
		 AND material.material_version = updated.active_material_version`, slot.ID, nextVersion, slot.Revision)
	updated, err := scanSecretSlot(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return SecretSlot{}, ErrConflict
	}
	if err != nil {
		return SecretSlot{}, mapSettingsDatabaseError("advance secret slot", err)
	}
	return updated, nil
}

func (repository *Repository) CreateRevision(ctx context.Context, actorUserID string,
	input CreateRevisionInput, requestID string,
) (RuntimeRevision, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return RuntimeRevision{}, fmt.Errorf("begin runtime revision creation: %w", err)
	}
	defer rollback(transaction)
	if err := lockRuntimeRevisionCreation(ctx, transaction); err != nil {
		return RuntimeRevision{}, err
	}
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return RuntimeRevision{}, err
	}
	revision, err := repository.createRevisionLocked(ctx, transaction, actorUserID, input, requestID)
	if err != nil {
		return RuntimeRevision{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return RuntimeRevision{}, fmt.Errorf("commit runtime revision creation: %w", err)
	}
	return revision, nil
}

// lockRuntimeRevisionCreation serializes every draft-head writer before
// administrator, session, revision and secret-slot locks. A browser's expected
// predecessor is checked only after this fence, so another writer cannot append
// a successor between that check and commit. Taking this lock inside the insert
// helper would invert the installation-before-slot order.
func lockRuntimeRevisionCreation(ctx context.Context, transaction database.Transaction) error {
	var singleton bool
	if err := transaction.QueryRow(ctx, `
		SELECT singleton FROM carlina.installation WHERE singleton FOR UPDATE`).Scan(&singleton); err != nil || !singleton {
		if database.IsTransactionConflict(err) {
			return fmt.Errorf("%w: %w", ErrConflict, err)
		}
		return ErrConflict
	}
	return nil
}

// createRevisionLocked persists or exactly reuses one immutable revision in a
// caller-owned transaction. Both the public CreateRevision operation and the
// all-or-nothing import staging path use this single implementation so their
// digest, reference, and audit semantics cannot drift.
func (repository *Repository) createRevisionLocked(ctx context.Context, transaction database.Transaction,
	actorUserID string, input CreateRevisionInput, requestID string,
) (RuntimeRevision, error) {
	input.SupersedesRevision = strings.ToLower(strings.TrimSpace(input.SupersedesRevision))
	if input.SchemaVersion < 1 || input.SchemaVersion > 1000 || len(input.Document.encoded) == 0 ||
		!validLowerSHA256(input.Document.digest) ||
		(input.SupersedesRevision != "" && !validSettingsUUID(input.SupersedesRevision)) {
		return RuntimeRevision{}, fmt.Errorf("%w: invalid runtime revision", ErrInvalidInput)
	}
	references, secretSetDigest, err := normalizeSecretMaterialReferences(input.SecretMaterials)
	if err != nil {
		return RuntimeRevision{}, err
	}
	for _, reference := range references {
		var found bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM carlina.runtime_secret_materials
				WHERE secret_slot_id = $1::uuid AND material_version = $2
			)`, reference.SecretSlotID, reference.MaterialVersion).Scan(&found); err != nil {
			return RuntimeRevision{}, fmt.Errorf("check revision secret material: %w", err)
		}
		if !found {
			return RuntimeRevision{}, fmt.Errorf("%w: referenced secret material is unavailable", ErrConflict)
		}
	}

	var revision RuntimeRevision
	inserted := true
	row := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_configuration_revisions (
			schema_version, document, canonical_document, document_digest,
			secret_material_set_digest, created_by, supersedes_revision_id
		) VALUES ($1, $2::jsonb, $3, $4, $5, $6::uuid, NULLIF($7, '')::uuid)
		ON CONFLICT (document_digest, secret_material_set_digest) DO NOTHING
		RETURNING revision_id::text, creation_sequence, schema_version,
			canonical_document, document_digest, created_at, supersedes_revision_id::text`,
		input.SchemaVersion, input.Document.encoded, string(input.Document.encoded), input.Document.digest,
		secretSetDigest, actorUserID, input.SupersedesRevision)
	revision, err = scanRuntimeRevision(row)
	if errors.Is(err, pgx.ErrNoRows) {
		inserted = false
		revision, err = queryRuntimeRevisionByDigests(ctx, transaction, input.Document.digest, secretSetDigest, true)
	}
	if err != nil {
		return RuntimeRevision{}, mapSettingsDatabaseError("create runtime revision", err)
	}
	if revision.SchemaVersion != input.SchemaVersion || string(revision.Document) != string(input.Document.encoded) {
		return RuntimeRevision{}, fmt.Errorf("%w: existing runtime revision has incompatible semantics", ErrConflict)
	}
	if !sameOptionalID(revision.SupersedesID, input.SupersedesRevision) {
		return RuntimeRevision{}, fmt.Errorf("%w: existing runtime revision has different supersession", ErrConflict)
	}
	if inserted {
		for _, reference := range references {
			if _, err := transaction.Exec(ctx, `
				INSERT INTO carlina.runtime_revision_secret_materials (
					revision_id, secret_slot_id, material_version
				) VALUES ($1::uuid, $2::uuid, $3)`,
				revision.ID, reference.SecretSlotID, reference.MaterialVersion); err != nil {
				return RuntimeRevision{}, mapSettingsDatabaseError("bind revision secret material", err)
			}
		}
	}
	if err := assertRevisionReferences(ctx, transaction, revision.ID, references); err != nil {
		return RuntimeRevision{}, err
	}
	if inserted {
		if err := insertAudit(ctx, transaction, actorUserID, "settings.runtime_revision_created", "runtime_configuration_revision",
			revision.ID, requestID, map[string]any{"schema_version": revision.SchemaVersion, "secret_material_count": len(references)}); err != nil {
			return RuntimeRevision{}, err
		}
	}
	return revision, nil
}

// StageRuntimeImport atomically creates/reuses every normalized secret slot,
// appends only changed material, builds the path-free document from opaque
// IDs, and creates/reuses its exact immutable revision. All file and provider
// work must already have completed before this method is called: the supplied
// document builder receives only a fresh slot-key-to-ID map and runs inside the
// database transaction solely so its failure can roll back the whole stage.
func (repository *Repository) StageRuntimeImport(ctx context.Context, actorUserID string,
	input StageRuntimeImportInput, requestID string,
) (StagedRuntimeImport, error) {
	slots, err := normalizeRuntimeImportSlots(input.Slots)
	if err != nil {
		return StagedRuntimeImport{}, err
	}
	defer discardRuntimeImportSlotHeaders(slots)
	if input.BuildDocument == nil {
		return StagedRuntimeImport{}, fmt.Errorf("%w: runtime import document builder is required", ErrInvalidInput)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return StagedRuntimeImport{}, fmt.Errorf("begin runtime import staging: %w", err)
	}
	defer rollback(transaction)
	if err := lockRuntimeRevisionCreation(ctx, transaction); err != nil {
		return StagedRuntimeImport{}, err
	}
	if _, err := repository.lockRuntimeSecretMaterialWriteAuthority(ctx, transaction); err != nil {
		return StagedRuntimeImport{}, err
	}
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return StagedRuntimeImport{}, err
	}

	slotIDs := make(map[string]string, len(slots))
	projections := make([]RuntimeImportSlotProjection, 0, len(slots))
	references := make([]SecretMaterialReference, 0, len(slots))
	for _, imported := range slots {
		slotInput := CreateSecretSlotInput{Key: imported.Key, Purpose: imported.Purpose, Kind: imported.Kind}
		slot, slotErr := repository.ensureSecretSlotLocked(ctx, transaction, actorUserID, slotInput, requestID)
		if slotErr != nil {
			return StagedRuntimeImport{}, slotErr
		}
		updated, reference, materialErr := repository.ensureSecretMaterialLocked(ctx, transaction, actorUserID,
			slot, imported.Plaintext, requestID)
		if materialErr != nil {
			return StagedRuntimeImport{}, materialErr
		}
		state := "unset"
		if reference != nil {
			state = "set"
			references = append(references, *reference)
		}
		slotIDs[updated.Key] = updated.ID
		projections = append(projections, RuntimeImportSlotProjection{Key: updated.Key, ID: updated.ID, State: state})
	}

	document, err := input.BuildDocument(freshSlotIDMap(slotIDs))
	if err != nil {
		// Builder implementations may include a protected legacy fact in their
		// own error. This public persistence boundary must not propagate it; the
		// caller gets the same stable callback failure used by runtime readers.
		return StagedRuntimeImport{}, ErrRuntimeUse
	}
	revision, err := repository.createRevisionLocked(ctx, transaction, actorUserID, CreateRevisionInput{
		SchemaVersion: input.SchemaVersion, Document: document, SecretMaterials: references,
		SupersedesRevision: input.SupersedesRevision,
	}, requestID)
	if err != nil {
		return StagedRuntimeImport{}, err
	}
	if err := insertAudit(ctx, transaction, actorUserID, "settings.runtime_import_staged", "runtime_configuration_revision",
		revision.ID, requestID, map[string]any{
			"schema_version": input.SchemaVersion,
			"slot_count":     len(projections),
			"material_count": len(references),
		}); err != nil {
		return StagedRuntimeImport{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return StagedRuntimeImport{}, fmt.Errorf("commit runtime import staging: %w", err)
	}
	return StagedRuntimeImport{Revision: revision, Slots: projections}, nil
}

const (
	initialBrowserRuntimeVertexSlotKey = "embedding.provider.a961d89075890806ba6041b85144c059caea18a9b087b8f5a3c3666de4d313e2"
	initialBrowserRuntimeVertexPurpose = "embedding.runtime.vertex"
	initialBrowserRuntimeVertexKind    = "service_account"
)

// Initial browser presets name closed, server-owned profiles. Slot metadata is
// never accepted from browser callers.
const (
	InitialBrowserRuntimePresetSigLIP2CPU = "siglip2_cpu"
	InitialBrowserRuntimePresetVertex     = "vertex_gemini_embedding_2_global_768_raw"
	initialBrowserRuntimeCPUSlotKey       = "embedding.provider.1d0ed5fcf46d313517ee8ee71c19649547dbb7a7260b4476b86d92621c1c846e"
)

type initialBrowserRuntimePresetDescriptor struct{ slotKey, purpose, kind string }

func initialBrowserRuntimePreset(preset string) (initialBrowserRuntimePresetDescriptor, bool) {
	switch preset {
	case InitialBrowserRuntimePresetSigLIP2CPU:
		return initialBrowserRuntimePresetDescriptor{initialBrowserRuntimeCPUSlotKey, "embedding.api_key", "api_key"}, true
	case InitialBrowserRuntimePresetVertex:
		return initialBrowserRuntimePresetDescriptor{initialBrowserRuntimeVertexSlotKey, initialBrowserRuntimeVertexPurpose, initialBrowserRuntimeVertexKind}, true
	default:
		return initialBrowserRuntimePresetDescriptor{}, false
	}
}

// ValidInitialBrowserRuntimeCredential checks the explicit preset and its bounded
// write-only credential without constructing a runtime or contacting a provider.
func ValidInitialBrowserRuntimeCredential(preset string, credential []byte) bool {
	if _, valid := initialBrowserRuntimePreset(preset); !valid || len(bytes.TrimSpace(credential)) == 0 {
		return false
	}
	if preset == InitialBrowserRuntimePresetSigLIP2CPU {
		return len(bytes.TrimSpace(credential)) >= 32 && len(credential) <= 4096 && !bytes.ContainsAny(credential, "\r\n\x00")
	}
	return len(credential) <= 16_368
}

// StageBrowserRuntimeInitial creates the only permitted browser-owned runtime
// genesis. It is deliberately separate from StageRuntimeImport and ordinary
// browser staging: it can run only before any runtime revision or activation
// exists, always creates the selected fixed preset credential slot, and
// records a session-bound audit. It never validates, resolves, or activates a
// runtime.
func (repository *Repository) StageBrowserRuntimeInitial(ctx context.Context, actorUserID, actorSessionID string,
	input InitialBrowserRuntimeStageInput, requestID string,
) (StagedInitialBrowserRuntime, error) {
	defer wipeBytes(input.Credential)
	if !ValidInitialBrowserRuntimeCredential(input.Preset, input.Credential) || input.BuildDocument == nil {
		return StagedInitialBrowserRuntime{}, fmt.Errorf("%w: invalid initial browser runtime stage", ErrInvalidInput)
	}
	result, err := database.Retry(ctx, func() (StagedInitialBrowserRuntime, error) {
		return repository.stageBrowserRuntimeInitialOnce(ctx, actorUserID, actorSessionID, input, requestID)
	})
	// The PostgreSQL cause stays inside this package.
	if database.IsTransactionConflict(err) {
		err = ErrConflict
	}
	return result, err
}

func (repository *Repository) stageBrowserRuntimeInitialOnce(ctx context.Context, actorUserID, actorSessionID string,
	input InitialBrowserRuntimeStageInput, requestID string,
) (StagedInitialBrowserRuntime, error) {
	preset, _ := initialBrowserRuntimePreset(input.Preset)
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return StagedInitialBrowserRuntime{}, fmt.Errorf("begin initial browser runtime staging: %w", err)
	}
	defer rollback(transaction)
	if err := lockRuntimeRevisionCreation(ctx, transaction); err != nil {
		return StagedInitialBrowserRuntime{}, err
	}

	generation, err := repository.lockRuntimeSecretMaterialWriteAuthority(ctx, transaction)
	if err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	if generation != 0 {
		return StagedInitialBrowserRuntime{}, ErrConflict
	}
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	if err := requireCurrentAdministratorSessionLocked(ctx, transaction, actorUserID, actorSessionID); err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	if err := assertInitialBrowserRuntimeVacantLocked(ctx, transaction); err != nil {
		return StagedInitialBrowserRuntime{}, err
	}

	slot, err := repository.createInitialBrowserRuntimeSlotLocked(ctx, transaction, actorUserID, preset)
	if err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	// The global revision-creation fence serializes both presets. Take the slot
	// FOR UPDATE lock even on the inserting path, then recheck so no writer can
	// turn a stale empty observation into a second genesis revision.
	lockedSlot, err := querySecretSlotByKey(ctx, transaction, preset.slotKey, true)
	if err != nil || lockedSlot.ID != slot.ID || lockedSlot.State != "unset" || lockedSlot.ActiveMaterialVersion != nil || lockedSlot.Revision != 1 {
		if err != nil {
			return StagedInitialBrowserRuntime{}, err
		}
		return StagedInitialBrowserRuntime{}, ErrConflict
	}
	slot = lockedSlot
	if err := assertInitialBrowserRuntimeVacantLocked(ctx, transaction); err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	updated, reference, err := repository.ensureSecretMaterialLocked(ctx, transaction, actorUserID, slot, input.Credential, requestID)
	if err != nil || reference == nil || updated.ID != slot.ID || reference.SecretSlotID != slot.ID || reference.MaterialVersion != 1 {
		if err != nil {
			return StagedInitialBrowserRuntime{}, err
		}
		return StagedInitialBrowserRuntime{}, ErrConflict
	}
	document, err := input.BuildDocument(slot.ID)
	if err != nil {
		// Runtimeconfig owns document construction. Its errors must never carry
		// through a persistence or HTTP boundary.
		return StagedInitialBrowserRuntime{}, ErrRuntimeUse
	}
	revision, err := repository.createRevisionLocked(ctx, transaction, actorUserID, CreateRevisionInput{
		SchemaVersion: 1, Document: document, SecretMaterials: []SecretMaterialReference{*reference},
	}, requestID)
	if err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	if revision.SupersedesID != nil {
		return StagedInitialBrowserRuntime{}, ErrConflict
	}
	credentialStates, err := browserStageCredentialMetadataLocked(ctx, transaction,
		[]BrowserSecretStageInput{{SecretSlotID: slot.ID, Action: BrowserCredentialSet}},
		[]SecretMaterialReference{*reference})
	if err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	if err := insertAuditWithSession(ctx, transaction, actorUserID, actorSessionID,
		"settings.runtime_browser_initial_staged", "runtime_configuration_revision", revision.ID, requestID,
		map[string]any{"preset": input.Preset}); err != nil {
		return StagedInitialBrowserRuntime{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return StagedInitialBrowserRuntime{}, mapSettingsDatabaseError("commit initial browser runtime staging", err)
	}
	return StagedInitialBrowserRuntime{Revision: revision, CredentialStates: credentialStates}, nil
}

// assertInitialBrowserRuntimeVacantLocked validates both sides of the initial
// sentinel: no activated pointer and no draft/latest revision. The caller
// already holds the credential-authority fence; serializable staging plus the
// global revision-creation fence makes the empty predicate durable through commit.
func assertInitialBrowserRuntimeVacantLocked(ctx context.Context, transaction database.Transaction) error {
	if transaction == nil {
		return ErrConflict
	}
	var generation int64
	var activeRevisionID *string
	if err := transaction.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation, runtime_configuration_revision_id::text
		FROM carlina.installation
		WHERE singleton
		FOR SHARE`).Scan(&generation, &activeRevisionID); err != nil {
		if database.IsTransactionConflict(err) {
			return fmt.Errorf("%w: %w", ErrConflict, err)
		}
		return ErrConflict
	}
	if generation != 0 || activeRevisionID != nil {
		return ErrConflict
	}
	var latestRevisionID string
	err := transaction.QueryRow(ctx, `
		SELECT revision_id::text
		FROM carlina.runtime_configuration_revisions
		ORDER BY creation_sequence DESC, revision_id DESC
		LIMIT 1
		FOR SHARE`).Scan(&latestRevisionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if database.IsTransactionConflict(err) {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	if err != nil || !validSettingsUUID(latestRevisionID) {
		return ErrConflict
	}
	return ErrConflict
}

// createInitialBrowserRuntimeSlotLocked creates precisely one
// server-owned preset credential slot. An existing fixed slot is a conflict even
// if it is empty: this stage is all-or-nothing, so any persisted predecessor
// means another actor already used or reserved the one-time genesis path.
func (repository *Repository) createInitialBrowserRuntimeSlotLocked(ctx context.Context,
	transaction database.Transaction, actorUserID string, preset initialBrowserRuntimePresetDescriptor,
) (SecretSlot, error) {
	row := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ($1, $2, $3, $4::uuid)
		ON CONFLICT (slot_key) DO NOTHING
		RETURNING secret_slot_id::text, slot_key, purpose, kind, state,
			active_material_version, NULL::text, slot_revision, created_at, updated_at`,
		preset.slotKey, preset.purpose, preset.kind, actorUserID)
	slot, err := scanSecretSlot(row)
	if err == nil {
		if slot.Key != preset.slotKey || slot.Purpose != preset.purpose ||
			slot.Kind != preset.kind || slot.State != "unset" || slot.ActiveMaterialVersion != nil || slot.Revision != 1 {
			return SecretSlot{}, ErrConflict
		}
		return slot, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return SecretSlot{}, mapSettingsDatabaseError("create initial browser runtime secret slot", err)
	}
	// Querying the fixed key FOR UPDATE is intentional even though the answer
	// is a conflict: it serializes a simultaneous creator and closes the empty
	// observation/revision race before the caller rechecks state.
	_, existingErr := querySecretSlotByKey(ctx, transaction, preset.slotKey, true)
	if existingErr != nil && !errors.Is(existingErr, ErrNotFound) {
		return SecretSlot{}, existingErr
	}
	return SecretSlot{}, ErrConflict
}

// StageBrowserRuntime creates one immutable successor of the current draft
// head. It is intentionally a narrower primitive than StageRuntimeImport:
// browser callers can only mutate a document already canonicalized by
// runtimeconfig and one credential action for each provider. The transaction
// locks the installation before administration/session state and all later
// revision/slot records, avoiding an inversion with activation's global fence.
func (repository *Repository) StageBrowserRuntime(ctx context.Context, actorUserID, actorSessionID string,
	input StageBrowserRuntimeInput, requestID string,
) (StagedBrowserRuntime, error) {
	secrets, err := normalizeBrowserStageSecrets(input.Secrets)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	defer discardBrowserStageSecrets(secrets)
	if input.ExpectedActivationGeneration < 0 || !validSettingsUUID(input.ExpectedBaseRevisionID) ||
		input.SchemaVersion < 1 || input.SchemaVersion > 1000 || len(input.Document.encoded) == 0 ||
		!validLowerSHA256(input.Document.digest) {
		return StagedBrowserRuntime{}, fmt.Errorf("%w: invalid browser runtime stage", ErrInvalidInput)
	}
	// Waiting for the draft writer fence must not retain a snapshot taken before
	// the preceding writer commits, even if the database default is stricter.
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return StagedBrowserRuntime{}, fmt.Errorf("begin browser runtime staging: %w", err)
	}
	defer rollback(transaction)
	if err := lockRuntimeRevisionCreation(ctx, transaction); err != nil {
		return StagedBrowserRuntime{}, err
	}

	currentGeneration, err := repository.lockRuntimeSecretMaterialWriteAuthority(ctx, transaction)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if currentGeneration != input.ExpectedActivationGeneration {
		return StagedBrowserRuntime{}, ErrConflict
	}
	// Keep the user-before-session order after the installation lock, matching
	// activation's final authorization fence.
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err := requireCurrentAdministratorSessionLocked(ctx, transaction, actorUserID, actorSessionID); err != nil {
		return StagedBrowserRuntime{}, err
	}

	base, err := latestRuntimeRevisionLocked(ctx, transaction)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if base.ID != input.ExpectedBaseRevisionID {
		return StagedBrowserRuntime{}, ErrConflict
	}
	baseReferences, err := revisionSecretReferencesLocked(ctx, transaction, base.ID)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	baseEndpoints, err := browserRuntimeEndpointsBySlot(base.Document)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	candidateEndpoints, err := browserRuntimeEndpointsBySlot(input.Document.encoded)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if len(baseEndpoints) != len(secrets) || len(candidateEndpoints) != len(secrets) {
		return StagedBrowserRuntime{}, fmt.Errorf("%w: browser provider endpoint set does not match credentials", ErrInvalidInput)
	}
	baseBySlot := make(map[string]SecretMaterialReference, len(baseReferences))
	for _, reference := range baseReferences {
		baseBySlot[reference.SecretSlotID] = reference
	}

	references := make([]SecretMaterialReference, 0, len(secrets))
	changed := false
	setCount, rotateCount, clearCount := 0, 0, 0
	for _, secret := range secrets {
		slot, slotErr := querySecretSlotByID(ctx, transaction, secret.SecretSlotID, true)
		if slotErr != nil {
			return StagedBrowserRuntime{}, slotErr
		}
		baseReference, baseSet := baseBySlot[slot.ID]
		baseEndpoint, baseProvider := baseEndpoints[slot.ID]
		candidateEndpoint, candidateProvider := candidateEndpoints[slot.ID]
		if !baseProvider || !candidateProvider {
			return StagedBrowserRuntime{}, fmt.Errorf("%w: browser provider endpoint is missing", ErrInvalidInput)
		}
		switch secret.Action {
		case BrowserCredentialUnchanged:
			if len(secret.Plaintext) != 0 {
				return StagedBrowserRuntime{}, fmt.Errorf("%w: unchanged browser credential has plaintext", ErrInvalidInput)
			}
			// A set base reference is a bearer bound to its exact canonical
			// endpoint. Never carry it to a different origin: callers must rotate
			// it explicitly or clear it. Endpoint strings here are both persisted
			// canonical documents, so harmless spelling normalization is not a
			// transport change.
			if baseSet && baseEndpoint != candidateEndpoint {
				return StagedBrowserRuntime{}, ErrConflict
			}
			if baseSet {
				references = append(references, baseReference)
			} else if slot.Kind != "api_key" || slot.Purpose != "embedding.api_key" {
				// Vertex credentials are mandatory. A legacy/corrupt unset Vertex
				// slot must be repaired with set, never carried forward unchanged.
				return StagedBrowserRuntime{}, ErrInvalidInput
			}
		case BrowserCredentialSet:
			if baseSet || len(secret.Plaintext) == 0 {
				return StagedBrowserRuntime{}, ErrConflict
			}
			reference, appendErr := repository.appendBrowserSecretMaterialLocked(ctx, transaction, actorUserID, slot, secret.Plaintext)
			if appendErr != nil {
				return StagedBrowserRuntime{}, appendErr
			}
			references = append(references, reference)
			changed, setCount = true, setCount+1
		case BrowserCredentialRotate:
			if !baseSet || len(secret.Plaintext) == 0 {
				return StagedBrowserRuntime{}, ErrConflict
			}
			reference, appendErr := repository.appendBrowserSecretMaterialLocked(ctx, transaction, actorUserID, slot, secret.Plaintext)
			if appendErr != nil {
				return StagedBrowserRuntime{}, appendErr
			}
			references = append(references, reference)
			changed, rotateCount = true, rotateCount+1
		case BrowserCredentialClear:
			if !baseSet {
				return StagedBrowserRuntime{}, ErrConflict
			}
			if len(secret.Plaintext) != 0 {
				return StagedBrowserRuntime{}, fmt.Errorf("%w: clear browser credential has plaintext", ErrInvalidInput)
			}
			// The non-HTTP Vertex service-account slot is intentionally never
			// clearable: an unset Vertex credential cannot form a runtime.
			if slot.Kind != "api_key" || slot.Purpose != "embedding.api_key" {
				return StagedBrowserRuntime{}, ErrInvalidInput
			}
			if err := clearBrowserSecretSlotLocked(ctx, transaction, slot); err != nil {
				return StagedBrowserRuntime{}, err
			}
			changed, clearCount = true, clearCount+1
		default:
			return StagedBrowserRuntime{}, fmt.Errorf("%w: unsupported browser credential action", ErrInvalidInput)
		}
		delete(baseBySlot, slot.ID)
		delete(baseEndpoints, slot.ID)
		delete(candidateEndpoints, slot.ID)
	}
	// A browser stage must account for every credential material referenced by
	// the base revision. This prevents an internal caller from silently
	// dropping an unrelated configured provider while retaining its document.
	if len(baseBySlot) != 0 {
		return StagedBrowserRuntime{}, fmt.Errorf("%w: browser stage omits base credential", ErrInvalidInput)
	}
	if len(baseEndpoints) != 0 || len(candidateEndpoints) != 0 {
		return StagedBrowserRuntime{}, fmt.Errorf("%w: browser stage omits provider endpoint", ErrInvalidInput)
	}
	if !changed && string(input.Document.encoded) == string(base.Document) {
		return StagedBrowserRuntime{}, ErrConflict
	}

	revision, err := repository.createRevisionLocked(ctx, transaction, actorUserID, CreateRevisionInput{
		SchemaVersion: input.SchemaVersion, Document: input.Document, SecretMaterials: references,
		SupersedesRevision: base.ID,
	}, requestID)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	credentialStates, err := browserStageCredentialMetadataLocked(ctx, transaction, secrets, references)
	if err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err := insertAuditWithSession(ctx, transaction, actorUserID, actorSessionID,
		"settings.runtime_browser_staged", "runtime_configuration_revision", revision.ID, requestID,
		map[string]any{
			"provider_count": len(secrets), "credential_set_count": setCount,
			"credential_rotate_count": rotateCount, "credential_clear_count": clearCount,
		}); err != nil {
		return StagedBrowserRuntime{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return StagedBrowserRuntime{}, fmt.Errorf("commit browser runtime staging: %w", err)
	}
	return StagedBrowserRuntime{Revision: revision, CredentialStates: credentialStates}, nil
}

func (repository *Repository) RecordValidation(ctx context.Context, actorUserID string,
	input RecordValidationInput, requestID string,
) (RuntimeValidation, error) {
	return repository.recordValidation(ctx, actorUserID, "", input, requestID, false)
}

// RecordBrowserValidation rechecks the current session in the same transaction
// that records the post-network observation. A revoked or expired browser
// session can therefore never leave behind a validation audit or result.
func (repository *Repository) RecordBrowserValidation(ctx context.Context, actorUserID, actorSessionID string,
	input RecordValidationInput, requestID string,
) (RuntimeValidation, error) {
	return repository.recordValidation(ctx, actorUserID, actorSessionID, input, requestID, true)
}

func (repository *Repository) recordValidation(ctx context.Context, actorUserID, actorSessionID string,
	input RecordValidationInput, requestID string, requireSession bool,
) (RuntimeValidation, error) {
	input.DefinitionSetDigest = strings.TrimSpace(input.DefinitionSetDigest)
	if !validSettingsUUID(input.RevisionID) || !settingsBuildPattern.MatchString(input.AdapterBuild) ||
		(input.Status != "ok" && input.Status != "error") ||
		(input.Status == "ok" && !validNonzeroLowerSHA256(input.DefinitionSetDigest)) ||
		(input.Status == "error" && input.DefinitionSetDigest != "") {
		return RuntimeValidation{}, fmt.Errorf("%w: invalid validation request", ErrInvalidInput)
	}
	details, err := normalizeValidationDetails(input.Details)
	if err != nil {
		return RuntimeValidation{}, err
	}
	detailsDocument, err := json.Marshal(details)
	if err != nil {
		return RuntimeValidation{}, fmt.Errorf("encode validation details: %w", err)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return RuntimeValidation{}, fmt.Errorf("begin runtime validation: %w", err)
	}
	defer rollback(transaction)
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return RuntimeValidation{}, err
	}
	if requireSession {
		if err := requireCurrentAdministratorSessionLocked(ctx, transaction, actorUserID, actorSessionID); err != nil {
			return RuntimeValidation{}, err
		}
	}
	var revisionDigest, secretSetDigest string
	if err := transaction.QueryRow(ctx, `
		SELECT document_digest, secret_material_set_digest
		FROM carlina.runtime_configuration_revisions
		WHERE revision_id = $1::uuid`, input.RevisionID).Scan(&revisionDigest, &secretSetDigest); errors.Is(err, pgx.ErrNoRows) {
		return RuntimeValidation{}, ErrNotFound
	} else if err != nil {
		return RuntimeValidation{}, fmt.Errorf("load runtime revision for validation: %w", err)
	}
	row := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_configuration_validations (
			revision_id, revision_digest, secret_material_set_digest, definition_set_digest, adapter_build,
			status, safe_details, created_by
		) VALUES ($1::uuid, $2, $3, NULLIF($4, ''), $5, $6, $7::jsonb, $8::uuid)
		RETURNING validation_id, revision_id::text, adapter_build, status, definition_set_digest, safe_details, created_at`,
		input.RevisionID, revisionDigest, secretSetDigest, input.DefinitionSetDigest,
		input.AdapterBuild, input.Status, detailsDocument, actorUserID)
	validation, err := scanRuntimeValidation(row)
	if err != nil {
		return RuntimeValidation{}, mapSettingsDatabaseError("record runtime validation", err)
	}
	if err := insertAuditWithSession(ctx, transaction, actorUserID, actorSessionID, "settings.runtime_validation_recorded", "runtime_configuration_revision",
		input.RevisionID, requestID, map[string]any{"status": validation.Status, "code": validation.Details.Code}); err != nil {
		return RuntimeValidation{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return RuntimeValidation{}, fmt.Errorf("commit runtime validation: %w", err)
	}
	return validation, nil
}

func (repository *Repository) GetSecretSlot(ctx context.Context, secretSlotID string) (SecretSlot, error) {
	if !validSettingsUUID(secretSlotID) {
		return SecretSlot{}, fmt.Errorf("%w: invalid secret slot ID", ErrInvalidInput)
	}
	return querySecretSlotByID(ctx, repository.pool, secretSlotID, false)
}

func (repository *Repository) GetRevision(ctx context.Context, revisionID string) (RuntimeRevision, error) {
	if !validSettingsUUID(revisionID) {
		return RuntimeRevision{}, fmt.Errorf("%w: invalid runtime revision ID", ErrInvalidInput)
	}
	row := repository.pool.QueryRow(ctx, `
		SELECT revision_id::text, creation_sequence, schema_version, canonical_document,
			document_digest, created_at, supersedes_revision_id::text
		FROM carlina.runtime_configuration_revisions
		WHERE revision_id = $1::uuid`, revisionID)
	revision, err := scanRuntimeRevision(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return RuntimeRevision{}, ErrNotFound
	}
	if err != nil {
		return RuntimeRevision{}, fmt.Errorf("read runtime revision: %w", err)
	}
	return revision, nil
}

// ReadBrowserRuntimeStatus returns only the browser-safe revision timeline.
// It deliberately avoids ReadActiveRuntime because a status page must remain
// observable when no adapter build is trusted or an activation is otherwise
// not currently resolvable.
func (repository *Repository) ReadBrowserRuntimeStatus(ctx context.Context, actorUserID, actorSessionID, adapterBuild string) (BrowserRuntimeStatus, error) {
	if err := repository.RequireCurrentAdministratorSession(ctx, actorUserID, actorSessionID); err != nil {
		return BrowserRuntimeStatus{}, err
	}
	adapterBuild = strings.TrimSpace(adapterBuild)
	if adapterBuild != "" && !settingsBuildPattern.MatchString(adapterBuild) {
		return BrowserRuntimeStatus{}, ErrInvalidInput
	}
	var status BrowserRuntimeStatus
	if err := repository.pool.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation,
			runtime_configuration_revision_id::text
		FROM carlina.installation
		WHERE singleton`).Scan(&status.ActivationGeneration, &status.ActiveRevisionID); err != nil {
		return BrowserRuntimeStatus{}, fmt.Errorf("read browser runtime installation: %w", err)
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT revision.revision_id::text, revision.creation_sequence, revision.created_at,
			validation.validation_id, validation.status, validation.safe_details ->> 'code', validation.created_at
		FROM carlina.runtime_configuration_revisions AS revision
		LEFT JOIN LATERAL (
			SELECT validation_id, status, safe_details, created_at
			FROM carlina.runtime_configuration_validations
			WHERE revision_id = revision.revision_id AND adapter_build = NULLIF($1, '')
			ORDER BY created_at DESC, validation_id DESC
			LIMIT 1
		) AS validation ON true
		ORDER BY revision.creation_sequence DESC, revision.revision_id DESC
		LIMIT 24`, adapterBuild)
	if err != nil {
		return BrowserRuntimeStatus{}, fmt.Errorf("read browser runtime revisions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var summary BrowserRuntimeRevisionSummary
		var validationID *int64
		var validationStatus, validationCode *string
		var validationCreatedAt *time.Time
		if err := rows.Scan(&summary.RevisionID, &summary.CreationSequence, &summary.CreatedAt,
			&validationID, &validationStatus, &validationCode, &validationCreatedAt); err != nil {
			return BrowserRuntimeStatus{}, fmt.Errorf("scan browser runtime revision: %w", err)
		}
		if !validSettingsUUID(summary.RevisionID) || summary.CreationSequence < 1 {
			return BrowserRuntimeStatus{}, ErrConflict
		}
		validation, validationErr := browserRuntimeValidationFromFields(validationID, validationStatus, validationCode, validationCreatedAt)
		if validationErr != nil {
			return BrowserRuntimeStatus{}, validationErr
		}
		summary.Validation = validation
		status.Revisions = append(status.Revisions, summary)
	}
	if err := rows.Err(); err != nil {
		return BrowserRuntimeStatus{}, fmt.Errorf("iterate browser runtime revisions: %w", err)
	}
	if len(status.Revisions) > 0 {
		latest := status.Revisions[0].RevisionID
		status.LatestRevisionID = &latest
	}
	return status, nil
}

// GetBrowserRuntimeRevision checks the current administrator session before
// loading a raw immutable document for runtimeconfig to decode internally.
// Runtimeconfig must project it before any value reaches an API response.
func (repository *Repository) GetBrowserRuntimeRevision(ctx context.Context, actorUserID, actorSessionID, revisionID string) (RuntimeRevision, error) {
	if err := repository.RequireCurrentAdministratorSession(ctx, actorUserID, actorSessionID); err != nil {
		return RuntimeRevision{}, err
	}
	return repository.GetRevision(ctx, revisionID)
}

// ReadBrowserRuntimeValidation returns the most recent validation for exactly
// one trusted adapter build. An empty build intentionally yields no metadata:
// the browser can distinguish adapter-unavailable from an old-build success
// without learning any build identity.
func (repository *Repository) ReadBrowserRuntimeValidation(ctx context.Context, actorUserID, actorSessionID,
	revisionID, adapterBuild string,
) (*BrowserRuntimeValidation, error) {
	if err := repository.RequireCurrentAdministratorSession(ctx, actorUserID, actorSessionID); err != nil {
		return nil, err
	}
	if !validSettingsUUID(revisionID) {
		return nil, ErrInvalidInput
	}
	adapterBuild = strings.TrimSpace(adapterBuild)
	if adapterBuild == "" {
		return nil, nil
	}
	if !settingsBuildPattern.MatchString(adapterBuild) {
		return nil, ErrInvalidInput
	}
	var id int64
	var status, code string
	var createdAt time.Time
	err := repository.pool.QueryRow(ctx, `
		SELECT validation_id, status, safe_details ->> 'code', created_at
		FROM carlina.runtime_configuration_validations
		WHERE revision_id = $1::uuid AND adapter_build = $2
		ORDER BY created_at DESC, validation_id DESC
		LIMIT 1`, revisionID, adapterBuild).Scan(&id, &status, &code, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read browser runtime validation: %w", err)
	}
	return browserRuntimeValidationFromFields(&id, &status, &code, &createdAt)
}

// BrowserRuntimeCredentialStates returns private slot-keyed state only to
// runtimeconfig while it constructs a public provider-keyed projection. Slot
// IDs and material references must not cross that projection boundary.
func (repository *Repository) BrowserRuntimeCredentialStates(ctx context.Context, actorUserID, actorSessionID,
	revisionID string, secretSlotIDs []string,
) (map[string]BrowserRuntimeCredentialMetadata, error) {
	if err := repository.RequireCurrentAdministratorSession(ctx, actorUserID, actorSessionID); err != nil {
		return nil, err
	}
	if !validSettingsUUID(revisionID) || len(secretSlotIDs) < 1 || len(secretSlotIDs) > 32 {
		return nil, ErrInvalidInput
	}
	ids := append([]string(nil), secretSlotIDs...)
	for index := range ids {
		ids[index] = strings.ToLower(strings.TrimSpace(ids[index]))
		if !validSettingsUUID(ids[index]) {
			return nil, ErrInvalidInput
		}
	}
	sort.Strings(ids)
	for index := 1; index < len(ids); index++ {
		if ids[index-1] == ids[index] {
			return nil, ErrInvalidInput
		}
	}
	rows, err := repository.pool.Query(ctx, `
		SELECT requested.secret_slot_id::text,
			CASE WHEN reference.secret_slot_id IS NULL THEN 'unset' ELSE 'set' END,
			material.public_fingerprint::text, material.created_at
		FROM unnest($2::uuid[]) AS requested(secret_slot_id)
		LEFT JOIN carlina.runtime_revision_secret_materials AS reference
		  ON reference.revision_id = $1::uuid AND reference.secret_slot_id = requested.secret_slot_id
		LEFT JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = reference.secret_slot_id AND material.material_version = reference.material_version
		ORDER BY requested.secret_slot_id`, revisionID, ids)
	if err != nil {
		return nil, fmt.Errorf("read browser runtime credential states: %w", err)
	}
	defer rows.Close()
	states := make(map[string]BrowserRuntimeCredentialMetadata, len(ids))
	for rows.Next() {
		var slotID, state string
		var fingerprint *string
		var createdAt *time.Time
		if err := rows.Scan(&slotID, &state, &fingerprint, &createdAt); err != nil {
			return nil, fmt.Errorf("scan browser runtime credential state: %w", err)
		}
		if !validSettingsUUID(slotID) || (state != "set" && state != "unset") ||
			(state == "set" && (fingerprint == nil || createdAt == nil || !validSettingsUUID(*fingerprint))) ||
			(state == "unset" && (fingerprint != nil || createdAt != nil)) {
			return nil, ErrConflict
		}
		states[slotID] = BrowserRuntimeCredentialMetadata{State: state, Fingerprint: fingerprint, CreatedAt: createdAt}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate browser runtime credential states: %w", err)
	}
	if len(states) != len(ids) {
		return nil, ErrConflict
	}
	return states, nil
}

func browserRuntimeValidationFromFields(id *int64, status, code *string, createdAt *time.Time) (*BrowserRuntimeValidation, error) {
	if id == nil || status == nil || code == nil || createdAt == nil {
		if id == nil && status == nil && code == nil && createdAt == nil {
			return nil, nil
		}
		return nil, ErrConflict
	}
	if *id < 1 || (*status != "ok" && *status != "error") || !settingsIdentifierPattern.MatchString(*code) {
		return nil, ErrConflict
	}
	return &BrowserRuntimeValidation{ID: *id, Status: *status, Code: *code, CreatedAt: *createdAt}, nil
}

func (repository *Repository) ReadActiveRuntime(ctx context.Context) (ActiveRuntime, error) {
	var active ActiveRuntime
	var embeddingManifestGeneration int64
	var embeddingManifestDigest string
	err := repository.pool.QueryRow(ctx, `
		SELECT installation.runtime_configuration_activation_generation,
			installation.runtime_configuration_revision_id::text, installation.runtime_configuration_digest,
			installation.runtime_configuration_definition_set_digest, installation.embedding_manifest_generation,
			installation.embedding_manifest_digest, validation.adapter_build
		FROM carlina.installation AS installation
		LEFT JOIN carlina.runtime_configuration_activations AS activation
		  ON activation.activation_generation = installation.runtime_configuration_activation_generation
		 AND activation.revision_id = installation.runtime_configuration_revision_id
		 AND activation.revision_digest = installation.runtime_configuration_digest
		 AND activation.definition_set_digest = installation.runtime_configuration_definition_set_digest
		 AND activation.validation_status = 'ok'
		LEFT JOIN carlina.runtime_configuration_validations AS validation
		  ON validation.validation_id = activation.validation_id
		 AND validation.revision_id = activation.revision_id
		 AND validation.revision_digest = activation.revision_digest
		 AND validation.secret_material_set_digest = activation.secret_material_set_digest
		 AND validation.definition_set_digest = activation.definition_set_digest
		 AND validation.status = 'ok'
		WHERE installation.singleton`).Scan(
		&active.ActivationGeneration, &active.RevisionID, &active.RuntimeDigest, &active.DefinitionSetDigest,
		&embeddingManifestGeneration, &embeddingManifestDigest, &active.AdapterBuild)
	if err != nil {
		return ActiveRuntime{}, fmt.Errorf("read active runtime configuration: %w", err)
	}
	if active.ActivationGeneration > 0 && (active.RevisionID == nil || active.RuntimeDigest == nil ||
		active.DefinitionSetDigest == nil || active.AdapterBuild == nil ||
		!validSettingsUUID(*active.RevisionID) || !validNonzeroLowerSHA256(*active.RuntimeDigest) ||
		!validNonzeroLowerSHA256(*active.DefinitionSetDigest) || !settingsBuildPattern.MatchString(*active.AdapterBuild) ||
		embeddingManifestGeneration != active.ActivationGeneration ||
		embeddingManifestDigest != *active.DefinitionSetDigest) {
		return ActiveRuntime{}, ErrConflict
	}
	return active, nil
}

// ActivateRuntime owns one complete runtime activation transaction. The
// reconciler receives only the lifecycle-free database.Transaction interface
// and opaque candidate, so it can reconcile definitions but cannot commit or
// roll back a partial activation. Any reconciliation or finalization error
// rolls back the complete sequence.
func (repository *Repository) ActivateRuntime(ctx context.Context, actorUserID string,
	expectedGeneration int64, revisionID string, validationID int64, expectedAdapterBuild,
	actorSessionID, reason, requestID string,
	reconcile func(context.Context, database.Transaction, ActivationCandidate) (string, error),
) error {
	if reconcile == nil {
		return fmt.Errorf("%w: runtime activation reconciler is required", ErrInvalidInput)
	}
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin runtime activation: %w", err)
	}
	defer rollback(transaction)
	callbackTransaction := &activationTransaction{transaction: transaction}
	candidate, err := repository.lockActivationCandidate(ctx, callbackTransaction, actorUserID,
		expectedGeneration, revisionID, validationID, expectedAdapterBuild)
	if err != nil {
		return err
	}
	reconciledDefinitionSetDigest, err := reconcile(ctx, callbackTransaction, candidate)
	if err != nil {
		return fmt.Errorf("reconcile runtime activation: %w", err)
	}
	if err := repository.finalizeActivation(ctx, callbackTransaction, candidate, reconciledDefinitionSetDigest,
		actorSessionID, reason, requestID); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit runtime activation: %w", err)
	}
	return nil
}

// lockActivationCandidate prepares one selected successful validation while
// the private activation transaction remains open. It performs no provider
// work; ActivateRuntime owns both its lifecycle and finalization.
func (repository *Repository) lockActivationCandidate(ctx context.Context, transaction database.Transaction,
	actorUserID string, expectedGeneration int64, revisionID string, validationID int64, expectedAdapterBuild string,
) (ActivationCandidate, error) {
	expectedAdapterBuild = strings.TrimSpace(expectedAdapterBuild)
	if transaction == nil || expectedGeneration < 0 || !validSettingsUUID(revisionID) || validationID < 1 ||
		!settingsBuildPattern.MatchString(expectedAdapterBuild) {
		return ActivationCandidate{}, fmt.Errorf("%w: invalid activation candidate request", ErrInvalidInput)
	}
	// Search.SyncDefinitionsTx uses this advisory lock before locking the
	// installation singleton. Take the same lock first so a runtime activation
	// can safely call that reconciliation method in this transaction without
	// creating an advisory-lock/row-lock inversion with a concurrent worker.
	if _, err := transaction.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended('carlina.embedding-definitions', 0))
	`); err != nil {
		return ActivationCandidate{}, fmt.Errorf("lock runtime activation definition sync: %w", err)
	}
	var currentGeneration, embeddingManifestGeneration int64
	if err := transaction.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation, embedding_manifest_generation
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&currentGeneration, &embeddingManifestGeneration); err != nil {
		return ActivationCandidate{}, fmt.Errorf("lock runtime activation pointer: %w", err)
	}
	if currentGeneration != expectedGeneration {
		return ActivationCandidate{}, ErrConflict
	}
	// Administration state is deliberately locked after the global
	// definition-sync advisory lock and installation singleton, matching the
	// lock order used by the reconciliation path.
	if err := requireAdminLocked(ctx, transaction, actorUserID); err != nil {
		return ActivationCandidate{}, err
	}

	candidate := ActivationCandidate{
		repository:         repository,
		actorUserID:        actorUserID,
		expectedGeneration: expectedGeneration,
		nextGeneration:     maxActivationGeneration(currentGeneration, embeddingManifestGeneration) + 1,
		validationID:       validationID,
		adapterBuild:       expectedAdapterBuild,
	}
	if err := transaction.QueryRow(ctx, `
		SELECT validation.validation_id, revision.revision_id::text, revision.document_digest,
			revision.secret_material_set_digest, validation.definition_set_digest
		FROM carlina.runtime_configuration_revisions AS revision
		JOIN carlina.runtime_configuration_validations AS validation
		  ON validation.revision_id = revision.revision_id
		 AND validation.revision_digest = revision.document_digest
		 AND validation.secret_material_set_digest = revision.secret_material_set_digest
		WHERE revision.revision_id = $1::uuid
		  AND validation.validation_id = $2
		  AND validation.adapter_build = $3
		  AND validation.status = 'ok'
		FOR SHARE OF revision, validation`, revisionID, validationID, expectedAdapterBuild).Scan(
		&candidate.validationID, &candidate.revisionID, &candidate.revisionDigest,
		&candidate.secretMaterialSetDigest, &candidate.definitionSetDigest,
	); errors.Is(err, pgx.ErrNoRows) {
		return ActivationCandidate{}, ErrConflict
	} else if err != nil {
		return ActivationCandidate{}, fmt.Errorf("lock successful runtime validation: %w", err)
	}
	if !validNonzeroLowerSHA256(candidate.revisionDigest) ||
		!validNonzeroLowerSHA256(candidate.secretMaterialSetDigest) ||
		!validNonzeroLowerSHA256(candidate.definitionSetDigest) {
		return ActivationCandidate{}, ErrConflict
	}
	materialReferences, err := lockRuntimeRevisionMaterialReferences(ctx, transaction, candidate.revisionID)
	if err != nil {
		return ActivationCandidate{}, err
	}
	candidate.materialReferences = materialReferences
	return candidate, nil
}

// finalizeActivation records an append-only activation and advances the
// installation pointer only when the private candidate transaction's expected
// generation and reconciled definition set still match. ActivateRuntime owns
// the transaction; no network or provider calls occur here.
func (repository *Repository) finalizeActivation(ctx context.Context, transaction database.Transaction,
	candidate ActivationCandidate, reconciledDefinitionSetDigest, actorSessionID, reason, requestID string,
) error {
	if transaction == nil || candidate.repository != repository || !validActivationCandidate(candidate) {
		return fmt.Errorf("%w: invalid activation candidate", ErrInvalidInput)
	}
	reconciledDefinitionSetDigest = strings.TrimSpace(reconciledDefinitionSetDigest)
	if !validNonzeroLowerSHA256(reconciledDefinitionSetDigest) ||
		reconciledDefinitionSetDigest != candidate.definitionSetDigest {
		return ErrConflict
	}
	normalizedReason, err := normalizeActivationReason(reason)
	if err != nil {
		return err
	}
	actorSessionID = strings.ToLower(strings.TrimSpace(actorSessionID))
	if actorSessionID != "" && !validSettingsUUID(actorSessionID) {
		return fmt.Errorf("%w: invalid activation session", ErrInvalidInput)
	}

	var currentGeneration, embeddingManifestGeneration int64
	var embeddingManifestDigest string
	if err := transaction.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation, embedding_manifest_generation, embedding_manifest_digest
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&currentGeneration, &embeddingManifestGeneration, &embeddingManifestDigest); err != nil {
		return fmt.Errorf("lock runtime activation pointer for finalization: %w", err)
	}
	if currentGeneration != candidate.expectedGeneration ||
		embeddingManifestGeneration != candidate.nextGeneration ||
		embeddingManifestDigest != candidate.definitionSetDigest {
		return ErrConflict
	}
	if err := requireAdminLocked(ctx, transaction, candidate.actorUserID); err != nil {
		return err
	}
	if err := verifyActivationValidation(ctx, transaction, candidate); err != nil {
		return err
	}
	references, err := lockRuntimeRevisionMaterialReferences(ctx, transaction, candidate.revisionID)
	if err != nil {
		return err
	}
	if !sameSecretMaterialReferences(references, candidate.materialReferences) {
		return ErrConflict
	}
	if actorSessionID != "" {
		var sessionMatches bool
		if err := transaction.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM carlina.sessions AS session
				JOIN carlina.users AS actor ON actor.user_id = session.user_id
				WHERE session.session_id = $1::uuid AND session.user_id = $2::uuid
				  AND session.revoked_at IS NULL AND session.auth_revision = actor.auth_revision
				  AND actor.state = 'active'
				  AND session.idle_expires_at > clock_timestamp()
				  AND session.absolute_expires_at > clock_timestamp()
			)`, actorSessionID, candidate.actorUserID).Scan(&sessionMatches); err != nil {
			return fmt.Errorf("validate activation session: %w", err)
		}
		if !sessionMatches {
			return ErrForbidden
		}
	}

	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_configuration_activations (
			activation_generation, validation_id, revision_id, revision_digest,
			secret_material_set_digest, definition_set_digest, actor_user_id, actor_session_id, reason
		) VALUES ($1, $2, $3::uuid, $4, $5, $6, $7::uuid, NULLIF($8, '')::uuid, $9)`,
		candidate.nextGeneration, candidate.validationID, candidate.revisionID, candidate.revisionDigest,
		candidate.secretMaterialSetDigest, candidate.definitionSetDigest, candidate.actorUserID,
		actorSessionID, normalizedReason); err != nil {
		return mapSettingsDatabaseError("record runtime activation", err)
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET runtime_configuration_activation_generation = $1,
			runtime_configuration_revision_id = $2::uuid,
			runtime_configuration_digest = $3,
			runtime_configuration_definition_set_digest = $4
		WHERE singleton AND runtime_configuration_activation_generation = $5`,
		candidate.nextGeneration, candidate.revisionID, candidate.revisionDigest,
		candidate.definitionSetDigest, candidate.expectedGeneration)
	if err != nil {
		return mapSettingsDatabaseError("advance runtime activation pointer", err)
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	if err := insertAuditWithSession(ctx, transaction, candidate.actorUserID, actorSessionID,
		"settings.runtime_activated", "runtime_configuration_revision", candidate.revisionID, requestID,
		map[string]any{"activation_generation": candidate.nextGeneration, "reason_provided": normalizedReason != nil}); err != nil {
		return err
	}
	return nil
}

func verifyActivationValidation(ctx context.Context, transaction database.Transaction, candidate ActivationCandidate) error {
	var validationID int64
	var revisionID, revisionDigest, secretMaterialSetDigest, definitionSetDigest, adapterBuild, status string
	err := transaction.QueryRow(ctx, `
		SELECT validation.validation_id, validation.revision_id::text, validation.revision_digest,
			validation.secret_material_set_digest, validation.definition_set_digest, validation.adapter_build, validation.status
		FROM carlina.runtime_configuration_validations AS validation
		JOIN carlina.runtime_configuration_revisions AS revision
		  ON revision.revision_id = validation.revision_id
		 AND revision.document_digest = validation.revision_digest
		 AND revision.secret_material_set_digest = validation.secret_material_set_digest
		WHERE validation.validation_id = $1
		FOR SHARE OF validation, revision`, candidate.validationID).Scan(
		&validationID, &revisionID, &revisionDigest, &secretMaterialSetDigest, &definitionSetDigest, &adapterBuild, &status,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return fmt.Errorf("verify runtime activation validation: %w", err)
	}
	if validationID != candidate.validationID || revisionID != candidate.revisionID ||
		revisionDigest != candidate.revisionDigest || secretMaterialSetDigest != candidate.secretMaterialSetDigest ||
		definitionSetDigest != candidate.definitionSetDigest || adapterBuild != candidate.adapterBuild || status != "ok" {
		return ErrConflict
	}
	return nil
}

func lockRuntimeRevisionMaterialReferences(ctx context.Context, transaction database.Transaction,
	revisionID string,
) ([]SecretMaterialReference, error) {
	rows, err := transaction.Query(ctx, `
		SELECT reference.secret_slot_id::text, reference.material_version,
			slot.purpose, slot.kind, slot.state, material.purpose
		FROM carlina.runtime_revision_secret_materials AS reference
		JOIN carlina.runtime_secret_slots AS slot ON slot.secret_slot_id = reference.secret_slot_id
		JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = reference.secret_slot_id
		 AND material.material_version = reference.material_version
		WHERE reference.revision_id = $1::uuid
		ORDER BY reference.secret_slot_id, reference.material_version
		FOR SHARE OF reference, slot, material`, revisionID)
	if err != nil {
		return nil, fmt.Errorf("lock runtime revision secret metadata: %w", err)
	}
	defer rows.Close()
	references := make([]SecretMaterialReference, 0)
	for rows.Next() {
		var reference SecretMaterialReference
		var slotPurpose, kind, state, materialPurpose string
		if err := rows.Scan(&reference.SecretSlotID, &reference.MaterialVersion,
			&slotPurpose, &kind, &state, &materialPurpose); err != nil {
			return nil, fmt.Errorf("scan runtime revision secret metadata: %w", err)
		}
		if !validSecretMaterialReference(reference) || !settingsIdentifierPattern.MatchString(slotPurpose) ||
			!settingsIdentifierPattern.MatchString(kind) || materialPurpose != slotPurpose || state == "retired" {
			return nil, ErrConflict
		}
		references = append(references, reference)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate runtime revision secret metadata: %w", err)
	}
	return references, nil
}

func validActivationCandidate(candidate ActivationCandidate) bool {
	return candidate.repository != nil && validSettingsUUID(candidate.actorUserID) &&
		candidate.expectedGeneration >= 0 && candidate.nextGeneration > candidate.expectedGeneration &&
		candidate.validationID > 0 && settingsBuildPattern.MatchString(candidate.adapterBuild) && validSettingsUUID(candidate.revisionID) &&
		validNonzeroLowerSHA256(candidate.revisionDigest) &&
		validNonzeroLowerSHA256(candidate.secretMaterialSetDigest) &&
		validNonzeroLowerSHA256(candidate.definitionSetDigest)
}

func maxActivationGeneration(runtimeGeneration, embeddingManifestGeneration int64) int64 {
	if embeddingManifestGeneration > runtimeGeneration {
		return embeddingManifestGeneration
	}
	return runtimeGeneration
}

func sameSecretMaterialReferences(left, right []SecretMaterialReference) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func normalizeActivationReason(value string) (*string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if !utf8.ValidString(value) || len([]rune(value)) > 300 {
		return nil, fmt.Errorf("%w: invalid activation reason", ErrInvalidInput)
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return nil, fmt.Errorf("%w: invalid activation reason", ErrInvalidInput)
		}
	}
	return &value, nil
}

// WithRuntimeRevision opens one exact immutable revision in a repeatable-read,
// read-only transaction. It is intentionally available for a draft revision:
// staged validation must be able to construct a provider-neutral runtime
// before the revision becomes active. Its ResolvedRuntime has the explicit
// draft sentinel: activation generation 0, the revision digest, and no
// definition-set digest.
func (repository *Repository) WithRuntimeRevision(ctx context.Context, revisionID string,
	use func(ResolvedRuntime, []RuntimeSecretMaterial) error,
) error {
	if !validSettingsUUID(revisionID) || use == nil {
		return fmt.Errorf("%w: invalid runtime revision load", ErrInvalidInput)
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return fmt.Errorf("begin runtime revision load: %w", err)
	}
	defer rollback(transaction)
	revision, materials, err := repository.loadRuntimeRevision(ctx, transaction, revisionID, "", "")
	if err != nil {
		return err
	}
	defer wipeRuntimeSecretMaterials(materials)
	return invokeRuntimeUse(newResolvedRuntime(revision, 0, revision.Digest, ""), materials, use)
}

// WithActiveRuntime opens the exact immutable revision referenced by the
// installation pointer in a repeatable-read, read-only transaction. It
// refuses a torn or stale pointer rather than guessing a runtime. As with the
// draft loader, material plaintext exists only while use runs.
func (repository *Repository) WithActiveRuntime(ctx context.Context,
	use func(ResolvedRuntime, []RuntimeSecretMaterial) error,
) error {
	if use == nil {
		return fmt.Errorf("%w: invalid active runtime load", ErrInvalidInput)
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return fmt.Errorf("begin active runtime load: %w", err)
	}
	defer rollback(transaction)

	var generation, embeddingManifestGeneration int64
	var revisionID, runtimeDigest, definitionSetDigest *string
	var embeddingManifestDigest string
	var validationID *int64
	var activationRevisionID, activationRuntimeDigest, activationSecretMaterialSetDigest,
		activationDefinitionSetDigest, adapterBuild *string
	if err := transaction.QueryRow(ctx, `
		SELECT installation.runtime_configuration_activation_generation,
			installation.runtime_configuration_revision_id::text, installation.runtime_configuration_digest,
			installation.runtime_configuration_definition_set_digest, installation.embedding_manifest_generation,
			installation.embedding_manifest_digest, activation.validation_id,
			activation.revision_id::text, activation.revision_digest, activation.secret_material_set_digest,
			activation.definition_set_digest, validation.adapter_build
		FROM carlina.installation AS installation
		LEFT JOIN carlina.runtime_configuration_activations AS activation
		  ON activation.activation_generation = installation.runtime_configuration_activation_generation
		 AND activation.revision_id = installation.runtime_configuration_revision_id
		 AND activation.revision_digest = installation.runtime_configuration_digest
		 AND activation.definition_set_digest = installation.runtime_configuration_definition_set_digest
		 AND activation.validation_status = 'ok'
		LEFT JOIN carlina.runtime_configuration_validations AS validation
		  ON validation.validation_id = activation.validation_id
		 AND validation.revision_id = activation.revision_id
		 AND validation.revision_digest = activation.revision_digest
		 AND validation.secret_material_set_digest = activation.secret_material_set_digest
		 AND validation.definition_set_digest = activation.definition_set_digest
		 AND validation.status = 'ok'
		WHERE installation.singleton`,
	).Scan(&generation, &revisionID, &runtimeDigest, &definitionSetDigest,
		&embeddingManifestGeneration, &embeddingManifestDigest, &validationID,
		&activationRevisionID, &activationRuntimeDigest, &activationSecretMaterialSetDigest,
		&activationDefinitionSetDigest, &adapterBuild); err != nil {
		return fmt.Errorf("read active runtime pointer: %w", err)
	}
	if generation == 0 {
		return ErrInactive
	}
	if revisionID == nil || runtimeDigest == nil || definitionSetDigest == nil || validationID == nil || *validationID < 1 ||
		activationRevisionID == nil || activationRuntimeDigest == nil || activationSecretMaterialSetDigest == nil ||
		activationDefinitionSetDigest == nil || adapterBuild == nil ||
		!validSettingsUUID(*revisionID) || !validNonzeroLowerSHA256(*runtimeDigest) ||
		!validNonzeroLowerSHA256(*definitionSetDigest) ||
		!validSettingsUUID(*activationRevisionID) || !validNonzeroLowerSHA256(*activationRuntimeDigest) ||
		!validNonzeroLowerSHA256(*activationSecretMaterialSetDigest) ||
		!validNonzeroLowerSHA256(*activationDefinitionSetDigest) ||
		!settingsBuildPattern.MatchString(*adapterBuild) ||
		*activationRevisionID != *revisionID || *activationRuntimeDigest != *runtimeDigest ||
		*activationDefinitionSetDigest != *definitionSetDigest {
		return ErrConflict
	}
	if embeddingManifestGeneration != generation || embeddingManifestDigest != *definitionSetDigest {
		return ErrConflict
	}
	revision, materials, err := repository.loadRuntimeRevision(ctx, transaction, *revisionID, *runtimeDigest,
		*activationSecretMaterialSetDigest)
	if err != nil {
		return err
	}
	defer wipeRuntimeSecretMaterials(materials)
	return invokeRuntimeUse(newActiveResolvedRuntime(revision, generation, *runtimeDigest, *definitionSetDigest,
		*adapterBuild), materials, use)
}

func newResolvedRuntime(revision RuntimeRevision, activationGeneration int64, runtimeDigest, definitionSetDigest string) ResolvedRuntime {
	return ResolvedRuntime{
		revision:             revision,
		activationGeneration: activationGeneration,
		runtimeDigest:        runtimeDigest,
		definitionSetDigest:  definitionSetDigest,
	}
}

func newActiveResolvedRuntime(revision RuntimeRevision, activationGeneration int64, runtimeDigest,
	definitionSetDigest, adapterBuild string,
) ResolvedRuntime {
	runtime := newResolvedRuntime(revision, activationGeneration, runtimeDigest, definitionSetDigest)
	runtime.adapterBuild = adapterBuild
	return runtime
}

func invokeRuntimeUse(runtime ResolvedRuntime, materials []RuntimeSecretMaterial,
	use func(ResolvedRuntime, []RuntimeSecretMaterial) error,
) error {
	if err := use(runtime, materials); err != nil {
		// A callback receives plaintext. Its raw error can therefore never be a
		// safe repository return value, even when the current caller happens to
		// use an innocuous message.
		return ErrRuntimeUse
	}
	return nil
}

func (repository *Repository) loadRuntimeRevision(ctx context.Context, transaction database.Transaction,
	revisionID, expectedDigest, expectedSecretMaterialSetDigest string,
) (RuntimeRevision, []RuntimeSecretMaterial, error) {
	var revision RuntimeRevision
	var secretMaterialSetDigest string
	query := `
		SELECT revision_id::text, creation_sequence, schema_version, canonical_document,
			document_digest, created_at, supersedes_revision_id::text, secret_material_set_digest
		FROM carlina.runtime_configuration_revisions
		WHERE revision_id = $1::uuid`
	arguments := []any{revisionID}
	if expectedDigest != "" {
		query += " AND document_digest = $2"
		arguments = append(arguments, expectedDigest)
	}
	var document string
	err := transaction.QueryRow(ctx, query, arguments...).Scan(
		&revision.ID, &revision.CreationSequence, &revision.SchemaVersion, &document,
		&revision.Digest, &revision.CreatedAt, &revision.SupersedesID, &secretMaterialSetDigest,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return RuntimeRevision{}, nil, ErrConflict
	}
	if err != nil {
		return RuntimeRevision{}, nil, fmt.Errorf("load immutable runtime revision: %w", err)
	}
	revision.Document = json.RawMessage(document)
	if !validNonzeroLowerSHA256(revision.Digest) || !validNonzeroLowerSHA256(secretMaterialSetDigest) {
		return RuntimeRevision{}, nil, ErrConflict
	}

	rows, err := transaction.Query(ctx, `
		SELECT reference.secret_slot_id::text, reference.material_version,
			slot.purpose, slot.kind, slot.state, material.purpose,
			material.key_id, material.nonce, material.ciphertext
		FROM carlina.runtime_revision_secret_materials AS reference
		JOIN carlina.runtime_secret_slots AS slot ON slot.secret_slot_id = reference.secret_slot_id
		JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = reference.secret_slot_id
		 AND material.material_version = reference.material_version
		WHERE reference.revision_id = $1::uuid
		ORDER BY reference.secret_slot_id, reference.material_version`, revision.ID)
	if err != nil {
		return RuntimeRevision{}, nil, fmt.Errorf("load runtime revision secret materials: %w", err)
	}
	defer rows.Close()
	materials := make([]RuntimeSecretMaterial, 0)
	references := make([]SecretMaterialReference, 0)
	for rows.Next() {
		var material RuntimeSecretMaterial
		var state, materialPurpose, keyID string
		var nonce, ciphertext []byte
		if err := rows.Scan(&material.secretSlotID, &material.materialVersion,
			&material.purpose, &material.kind, &state, &materialPurpose,
			&keyID, &nonce, &ciphertext); err != nil {
			wipeBytes(nonce)
			wipeBytes(ciphertext)
			wipeRuntimeSecretMaterials(materials)
			return RuntimeRevision{}, nil, fmt.Errorf("scan runtime revision secret material: %w", err)
		}
		if !validSettingsUUID(material.secretSlotID) || material.materialVersion < 1 ||
			!settingsIdentifierPattern.MatchString(material.purpose) || !settingsIdentifierPattern.MatchString(material.kind) ||
			materialPurpose != material.purpose || state == "retired" {
			wipeBytes(nonce)
			wipeBytes(ciphertext)
			wipeRuntimeSecretMaterials(materials)
			return RuntimeRevision{}, nil, ErrConflict
		}
		plaintext, openErr := repository.keyring.Open(
			secretMaterialPurpose(material.secretSlotID, material.materialVersion), keyID, nonce, ciphertext,
		)
		wipeBytes(nonce)
		wipeBytes(ciphertext)
		if openErr != nil {
			wipeRuntimeSecretMaterials(materials)
			return RuntimeRevision{}, nil, fmt.Errorf("open runtime revision secret material: %w", openErr)
		}
		material.plaintext = plaintext
		materials = append(materials, material)
		references = append(references, SecretMaterialReference{
			SecretSlotID: material.secretSlotID, MaterialVersion: material.materialVersion,
		})
	}
	if err := rows.Err(); err != nil {
		wipeRuntimeSecretMaterials(materials)
		return RuntimeRevision{}, nil, fmt.Errorf("iterate runtime revision secret materials: %w", err)
	}
	_, computedSecretMaterialSetDigest, err := normalizeSecretMaterialReferences(references)
	if err != nil {
		wipeRuntimeSecretMaterials(materials)
		return RuntimeRevision{}, nil, err
	}
	if computedSecretMaterialSetDigest != secretMaterialSetDigest ||
		(expectedSecretMaterialSetDigest != "" && expectedSecretMaterialSetDigest != secretMaterialSetDigest) {
		wipeRuntimeSecretMaterials(materials)
		return RuntimeRevision{}, nil, ErrConflict
	}
	return revision, materials, nil
}

func wipeRuntimeSecretMaterials(materials []RuntimeSecretMaterial) {
	for index := range materials {
		wipeBytes(materials[index].plaintext)
		materials[index].plaintext = nil
	}
}

type settingsRow interface {
	Scan(...any) error
}

type settingsQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func querySecretSlotByKey(ctx context.Context, querier settingsQuerier, key string, lock bool) (SecretSlot, error) {
	query := `
		SELECT slot.secret_slot_id::text, slot.slot_key, slot.purpose, slot.kind, slot.state,
			slot.active_material_version, material.public_fingerprint::text, slot.slot_revision,
			slot.created_at, slot.updated_at
		FROM carlina.runtime_secret_slots AS slot
		LEFT JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = slot.secret_slot_id
		 AND material.material_version = slot.active_material_version
		WHERE slot.slot_key = $1`
	if lock {
		query += " FOR UPDATE OF slot"
	}
	slot, err := scanSecretSlot(querier.QueryRow(ctx, query, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return SecretSlot{}, ErrNotFound
	}
	if err != nil {
		return SecretSlot{}, fmt.Errorf("read secret slot: %w", err)
	}
	return slot, nil
}

func querySecretSlotByID(ctx context.Context, querier settingsQuerier, id string, lock bool) (SecretSlot, error) {
	query := `
		SELECT slot.secret_slot_id::text, slot.slot_key, slot.purpose, slot.kind, slot.state,
			slot.active_material_version, material.public_fingerprint::text, slot.slot_revision,
			slot.created_at, slot.updated_at
		FROM carlina.runtime_secret_slots AS slot
		LEFT JOIN carlina.runtime_secret_materials AS material
		  ON material.secret_slot_id = slot.secret_slot_id
		 AND material.material_version = slot.active_material_version
		WHERE slot.secret_slot_id = $1::uuid`
	if lock {
		query += " FOR UPDATE OF slot"
	}
	slot, err := scanSecretSlot(querier.QueryRow(ctx, query, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return SecretSlot{}, ErrNotFound
	}
	if err != nil {
		return SecretSlot{}, fmt.Errorf("read secret slot: %w", err)
	}
	return slot, nil
}

func queryRuntimeRevisionByDigests(ctx context.Context, querier settingsQuerier, documentDigest, secretSetDigest string,
	lock bool,
) (RuntimeRevision, error) {
	query := `
		SELECT revision_id::text, creation_sequence, schema_version, canonical_document,
			document_digest, created_at, supersedes_revision_id::text
		FROM carlina.runtime_configuration_revisions
		WHERE document_digest = $1 AND secret_material_set_digest = $2`
	if lock {
		query += " FOR SHARE"
	}
	revision, err := scanRuntimeRevision(querier.QueryRow(ctx, query, documentDigest, secretSetDigest))
	if errors.Is(err, pgx.ErrNoRows) {
		return RuntimeRevision{}, ErrNotFound
	}
	if err != nil {
		return RuntimeRevision{}, fmt.Errorf("read runtime revision: %w", err)
	}
	return revision, nil
}

func scanSecretSlot(row settingsRow) (SecretSlot, error) {
	var slot SecretSlot
	err := row.Scan(&slot.ID, &slot.Key, &slot.Purpose, &slot.Kind, &slot.State,
		&slot.ActiveMaterialVersion, &slot.PublicFingerprint, &slot.Revision, &slot.CreatedAt, &slot.UpdatedAt)
	return slot, err
}

func scanRuntimeRevision(row settingsRow) (RuntimeRevision, error) {
	var revision RuntimeRevision
	var document string
	err := row.Scan(&revision.ID, &revision.CreationSequence, &revision.SchemaVersion, &document,
		&revision.Digest, &revision.CreatedAt, &revision.SupersedesID)
	if err != nil {
		return RuntimeRevision{}, err
	}
	revision.Document = json.RawMessage(document)
	return revision, nil
}

func scanRuntimeValidation(row settingsRow) (RuntimeValidation, error) {
	var validation RuntimeValidation
	var detailsDocument []byte
	if err := row.Scan(&validation.ID, &validation.RevisionID, &validation.AdapterBuild, &validation.Status,
		&validation.DefinitionSetDigest, &detailsDocument, &validation.CreatedAt); err != nil {
		return RuntimeValidation{}, err
	}
	if err := json.Unmarshal(detailsDocument, &validation.Details); err != nil {
		return RuntimeValidation{}, fmt.Errorf("decode safe validation details: %w", err)
	}
	return validation, nil
}

func assertRevisionReferences(ctx context.Context, transaction database.Transaction, revisionID string,
	expected []SecretMaterialReference,
) error {
	rows, err := transaction.Query(ctx, `
		SELECT secret_slot_id::text, material_version
		FROM carlina.runtime_revision_secret_materials
		WHERE revision_id = $1::uuid
		ORDER BY secret_slot_id, material_version`, revisionID)
	if err != nil {
		return fmt.Errorf("read runtime revision secret references: %w", err)
	}
	defer rows.Close()
	actual := make([]SecretMaterialReference, 0, len(expected))
	for rows.Next() {
		var reference SecretMaterialReference
		if err := rows.Scan(&reference.SecretSlotID, &reference.MaterialVersion); err != nil {
			return fmt.Errorf("scan runtime revision secret reference: %w", err)
		}
		actual = append(actual, reference)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate runtime revision secret references: %w", err)
	}
	if len(actual) != len(expected) {
		return fmt.Errorf("%w: existing runtime revision has different secret material references", ErrConflict)
	}
	for index := range actual {
		if actual[index] != expected[index] {
			return fmt.Errorf("%w: existing runtime revision has different secret material references", ErrConflict)
		}
	}
	return nil
}

func normalizeSecretSlotInput(input CreateSecretSlotInput) (CreateSecretSlotInput, error) {
	input.Key = strings.TrimSpace(input.Key)
	input.Purpose = strings.TrimSpace(input.Purpose)
	input.Kind = strings.TrimSpace(input.Kind)
	if !settingsIdentifierPattern.MatchString(input.Key) || !settingsIdentifierPattern.MatchString(input.Purpose) ||
		!settingsIdentifierPattern.MatchString(input.Kind) {
		return CreateSecretSlotInput{}, fmt.Errorf("%w: secret slot key, purpose, and kind must be stable identifiers", ErrInvalidInput)
	}
	return input, nil
}

func normalizeRuntimeImportSlots(input []RuntimeImportSecretSlotInput) ([]RuntimeImportSecretSlotInput, error) {
	if len(input) < 1 || len(input) > 64 {
		return nil, fmt.Errorf("%w: runtime import must contain between 1 and 64 secret slots", ErrInvalidInput)
	}
	slots := append([]RuntimeImportSecretSlotInput(nil), input...)
	for index := range slots {
		normalized, err := normalizeSecretSlotInput(CreateSecretSlotInput{
			Key: slots[index].Key, Purpose: slots[index].Purpose, Kind: slots[index].Kind,
		})
		if err != nil {
			discardRuntimeImportSlotHeaders(slots)
			return nil, err
		}
		if len(slots[index].Plaintext) > 16368 {
			discardRuntimeImportSlotHeaders(slots)
			return nil, fmt.Errorf("%w: secret material is too large", ErrInvalidInput)
		}
		slots[index].Key = normalized.Key
		slots[index].Purpose = normalized.Purpose
		slots[index].Kind = normalized.Kind
	}
	sort.Slice(slots, func(left, right int) bool { return slots[left].Key < slots[right].Key })
	for index := 1; index < len(slots); index++ {
		if slots[index-1].Key == slots[index].Key {
			discardRuntimeImportSlotHeaders(slots)
			return nil, fmt.Errorf("%w: duplicate runtime import secret slot key", ErrInvalidInput)
		}
	}
	return slots, nil
}

func normalizeBrowserStageSecrets(input []BrowserSecretStageInput) ([]BrowserSecretStageInput, error) {
	if len(input) < 1 || len(input) > 32 {
		return nil, fmt.Errorf("%w: browser runtime stage must contain between 1 and 32 credentials", ErrInvalidInput)
	}
	secrets := append([]BrowserSecretStageInput(nil), input...)
	for index := range secrets {
		secrets[index].SecretSlotID = strings.ToLower(strings.TrimSpace(secrets[index].SecretSlotID))
		if !validSettingsUUID(secrets[index].SecretSlotID) ||
			(secrets[index].Action != BrowserCredentialUnchanged &&
				secrets[index].Action != BrowserCredentialSet &&
				secrets[index].Action != BrowserCredentialRotate &&
				secrets[index].Action != BrowserCredentialClear) ||
			len(secrets[index].Plaintext) > 16368 {
			discardBrowserStageSecrets(secrets)
			return nil, fmt.Errorf("%w: invalid browser runtime credential", ErrInvalidInput)
		}
	}
	sort.Slice(secrets, func(left, right int) bool { return secrets[left].SecretSlotID < secrets[right].SecretSlotID })
	for index := 1; index < len(secrets); index++ {
		if secrets[index-1].SecretSlotID == secrets[index].SecretSlotID {
			discardBrowserStageSecrets(secrets)
			return nil, fmt.Errorf("%w: duplicate browser runtime credential", ErrInvalidInput)
		}
	}
	return secrets, nil
}

// discardBrowserStageSecrets drops the repository's copied slice headers. The
// buffers remain caller-owned and are wiped by runtimeconfig's browser method.
func discardBrowserStageSecrets(secrets []BrowserSecretStageInput) {
	for index := range secrets {
		secrets[index].Plaintext = nil
	}
	clear(secrets)
}

func requireCurrentAdministratorSessionLocked(ctx context.Context, transaction database.Transaction,
	actorUserID, actorSessionID string,
) error {
	actorSessionID = strings.ToLower(strings.TrimSpace(actorSessionID))
	if !validSettingsUUID(actorSessionID) {
		return ErrForbidden
	}
	var sessionUserID string
	var sessionRevision, userRevision int64
	err := transaction.QueryRow(ctx, `
		SELECT session.user_id::text, session.auth_revision, actor.auth_revision
		FROM carlina.sessions AS session
		JOIN carlina.users AS actor ON actor.user_id = session.user_id
		WHERE session.session_id = $1::uuid
		  AND session.revoked_at IS NULL
		  AND session.idle_expires_at > clock_timestamp()
		  AND session.absolute_expires_at > clock_timestamp()
		FOR SHARE OF session`, actorSessionID).Scan(&sessionUserID, &sessionRevision, &userRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return fmt.Errorf("lock current settings session: %w", err)
	}
	if sessionUserID != actorUserID || sessionRevision != userRevision {
		return ErrForbidden
	}
	return nil
}

func latestRuntimeRevisionLocked(ctx context.Context, transaction database.Transaction) (RuntimeRevision, error) {
	row := transaction.QueryRow(ctx, `
		SELECT revision_id::text, creation_sequence, schema_version, canonical_document,
			document_digest, created_at, supersedes_revision_id::text
		FROM carlina.runtime_configuration_revisions
		ORDER BY creation_sequence DESC, revision_id DESC
		LIMIT 1
		FOR SHARE`)
	revision, err := scanRuntimeRevision(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return RuntimeRevision{}, ErrConflict
	}
	if err != nil {
		return RuntimeRevision{}, fmt.Errorf("lock latest runtime revision: %w", err)
	}
	return revision, nil
}

func revisionSecretReferencesLocked(ctx context.Context, transaction database.Transaction,
	revisionID string,
) ([]SecretMaterialReference, error) {
	rows, err := transaction.Query(ctx, `
		SELECT secret_slot_id::text, material_version
		FROM carlina.runtime_revision_secret_materials
		WHERE revision_id = $1::uuid
		ORDER BY secret_slot_id, material_version
		FOR SHARE`, revisionID)
	if err != nil {
		return nil, fmt.Errorf("lock browser base secret references: %w", err)
	}
	defer rows.Close()
	references := make([]SecretMaterialReference, 0)
	for rows.Next() {
		var reference SecretMaterialReference
		if err := rows.Scan(&reference.SecretSlotID, &reference.MaterialVersion); err != nil {
			return nil, fmt.Errorf("scan browser base secret reference: %w", err)
		}
		if !validSecretMaterialReference(reference) {
			return nil, ErrConflict
		}
		references = append(references, reference)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate browser base secret references: %w", err)
	}
	return references, nil
}

// browserRuntimeEndpointsBySlot reads only the stable transport fact needed
// for browser credential binding. Its inputs are canonical documents produced
// by runtimeconfig; this repository deliberately does not expose or interpret
// the rest of their provider bodies.
func browserRuntimeEndpointsBySlot(document []byte) (map[string]string, error) {
	var decoded struct {
		Providers []struct {
			CredentialSlotID string `json:"credential_slot_id"`
			Endpoint         string `json:"endpoint"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(document, &decoded); err != nil || len(decoded.Providers) < 1 || len(decoded.Providers) > 32 {
		return nil, fmt.Errorf("%w: browser provider endpoint document", ErrInvalidInput)
	}
	endpoints := make(map[string]string, len(decoded.Providers))
	for _, provider := range decoded.Providers {
		if !validSettingsUUID(provider.CredentialSlotID) || provider.Endpoint != strings.TrimSpace(provider.Endpoint) {
			return nil, fmt.Errorf("%w: browser provider endpoint", ErrInvalidInput)
		}
		if _, duplicate := endpoints[provider.CredentialSlotID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate browser provider endpoint", ErrInvalidInput)
		}
		endpoints[provider.CredentialSlotID] = provider.Endpoint
	}
	return endpoints, nil
}

// browserStageCredentialMetadataLocked freezes only the browser-safe material
// facts required to render a newly committed revision. It follows the exact
// reference set that will be inserted with that revision rather than a slot's
// mutable active pointer.
func browserStageCredentialMetadataLocked(ctx context.Context, transaction database.Transaction,
	secrets []BrowserSecretStageInput, references []SecretMaterialReference,
) (map[string]BrowserRuntimeCredentialMetadata, error) {
	if transaction == nil || len(secrets) < 1 || len(secrets) > 32 {
		return nil, ErrConflict
	}
	referencesBySlot := make(map[string]SecretMaterialReference, len(references))
	for _, reference := range references {
		if !validSecretMaterialReference(reference) {
			return nil, ErrConflict
		}
		if _, duplicate := referencesBySlot[reference.SecretSlotID]; duplicate {
			return nil, ErrConflict
		}
		referencesBySlot[reference.SecretSlotID] = reference
	}
	states := make(map[string]BrowserRuntimeCredentialMetadata, len(secrets))
	setCount := 0
	for _, secret := range secrets {
		if !validSettingsUUID(secret.SecretSlotID) {
			return nil, ErrConflict
		}
		if _, duplicate := states[secret.SecretSlotID]; duplicate {
			return nil, ErrConflict
		}
		reference, set := referencesBySlot[secret.SecretSlotID]
		if !set {
			states[secret.SecretSlotID] = BrowserRuntimeCredentialMetadata{State: "unset"}
			continue
		}
		setCount++
		var fingerprint string
		var createdAt time.Time
		if err := transaction.QueryRow(ctx, `
			SELECT public_fingerprint::text, created_at
			FROM carlina.runtime_secret_materials
			WHERE secret_slot_id = $1::uuid AND material_version = $2
			FOR SHARE`, reference.SecretSlotID, reference.MaterialVersion).Scan(&fingerprint, &createdAt); errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrConflict
		} else if err != nil {
			return nil, fmt.Errorf("read staged browser credential material: %w", err)
		}
		if !validSettingsUUID(fingerprint) || createdAt.IsZero() {
			return nil, ErrConflict
		}
		fingerprintCopy, createdAtCopy := fingerprint, createdAt
		states[secret.SecretSlotID] = BrowserRuntimeCredentialMetadata{
			State: "set", Fingerprint: &fingerprintCopy, CreatedAt: &createdAtCopy,
		}
	}
	if setCount != len(referencesBySlot) {
		return nil, ErrConflict
	}
	return states, nil
}

func (repository *Repository) appendBrowserSecretMaterialLocked(ctx context.Context, transaction database.Transaction,
	actorUserID string, slot SecretSlot, plaintext []byte,
) (SecretMaterialReference, error) {
	if slot.State == "retired" || len(plaintext) == 0 || len(plaintext) > 16368 {
		return SecretMaterialReference{}, ErrConflict
	}
	var nextVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT COALESCE(max(material_version), 0) + 1
		FROM carlina.runtime_secret_materials
		WHERE secret_slot_id = $1::uuid`, slot.ID).Scan(&nextVersion); err != nil {
		return SecretMaterialReference{}, fmt.Errorf("allocate browser secret material version: %w", err)
	}
	envelope, err := repository.keyring.Seal(secretMaterialPurpose(slot.ID, nextVersion), plaintext)
	if err != nil {
		return SecretMaterialReference{}, fmt.Errorf("seal browser runtime secret material: %w", err)
	}
	defer envelope.Wipe()
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials (
			secret_slot_id, material_version, purpose, key_id, nonce, ciphertext, envelope_version, created_by
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, 1, $7::uuid)`,
		slot.ID, nextVersion, slot.Purpose, envelope.KeyID, envelope.Nonce, envelope.Ciphertext, actorUserID); err != nil {
		return SecretMaterialReference{}, mapSettingsDatabaseError("store browser secret material", err)
	}
	if _, err := advanceSecretSlotMaterial(ctx, transaction, slot, nextVersion); err != nil {
		return SecretMaterialReference{}, err
	}
	return SecretMaterialReference{SecretSlotID: slot.ID, MaterialVersion: nextVersion}, nil
}

func clearBrowserSecretSlotLocked(ctx context.Context, transaction database.Transaction, slot SecretSlot) error {
	if slot.State != "set" || slot.ActiveMaterialVersion == nil {
		return ErrConflict
	}
	result, err := transaction.Exec(ctx, `
		UPDATE carlina.runtime_secret_slots
		SET active_material_version = NULL, state = 'unset', slot_revision = slot_revision + 1,
			updated_at = clock_timestamp()
		WHERE secret_slot_id = $1::uuid AND slot_revision = $2 AND state = 'set'`, slot.ID, slot.Revision)
	if err != nil {
		return mapSettingsDatabaseError("clear browser secret slot", err)
	}
	if result.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// discardRuntimeImportSlotHeaders deliberately does not wipe borrowed caller
// plaintext. It only drops the repository's temporary slice headers, avoiding
// an accidental later use while preserving the provider bridge's ownership.
func discardRuntimeImportSlotHeaders(slots []RuntimeImportSecretSlotInput) {
	for index := range slots {
		slots[index].Plaintext = nil
	}
	clear(slots)
}

func freshSlotIDMap(slotIDs map[string]string) map[string]string {
	copy := make(map[string]string, len(slotIDs))
	for key, id := range slotIDs {
		copy[key] = id
	}
	return copy
}

func normalizeSecretMaterialReferences(input []SecretMaterialReference) ([]SecretMaterialReference, string, error) {
	if len(input) > 64 {
		return nil, "", fmt.Errorf("%w: runtime revision has too many secret material references", ErrInvalidInput)
	}
	// Preserve an empty array, rather than JSON null, for the persisted
	// zero-reference digest. The deferred PostgreSQL constraint computes the
	// same explicit `materials:[]` payload.
	references := append([]SecretMaterialReference{}, input...)
	for _, reference := range references {
		if !validSecretMaterialReference(reference) {
			return nil, "", fmt.Errorf("%w: invalid secret material reference", ErrInvalidInput)
		}
	}
	sort.Slice(references, func(left, right int) bool {
		if references[left].SecretSlotID != references[right].SecretSlotID {
			return references[left].SecretSlotID < references[right].SecretSlotID
		}
		return references[left].MaterialVersion < references[right].MaterialVersion
	})
	for index := 1; index < len(references); index++ {
		if references[index-1].SecretSlotID == references[index].SecretSlotID {
			return nil, "", fmt.Errorf("%w: duplicate secret slot reference", ErrInvalidInput)
		}
	}
	payload, err := json.Marshal(struct {
		Domain    string                    `json:"domain"`
		Materials []SecretMaterialReference `json:"materials"`
	}{Domain: "carlina.runtime-secret-material-set.v1", Materials: references})
	if err != nil {
		return nil, "", fmt.Errorf("encode secret material set: %w", err)
	}
	document, err := canonicalizeDocument(payload, true)
	if err != nil {
		return nil, "", fmt.Errorf("canonicalize secret material set: %w", err)
	}
	return references, document.Digest(), nil
}

func normalizeValidationDetails(details ValidationDetails) (ValidationDetails, error) {
	details.Code = strings.TrimSpace(details.Code)
	if !settingsIdentifierPattern.MatchString(details.Code) {
		return ValidationDetails{}, fmt.Errorf("%w: validation details are not safe", ErrInvalidInput)
	}
	return details, nil
}

// lockRuntimeSecretMaterialWriteAuthority takes the global credential-authority
// fence before any authorization, session, slot, or material row used by a
// runtime-secret writer. It returns the activation generation needed by the
// browser staging path without exposing the persisted credential key ID. The
// callers of the append helpers own this lock; taking it inside those helpers
// would invert the required installation-before-slot order.
func (repository *Repository) lockRuntimeSecretMaterialWriteAuthority(ctx context.Context,
	transaction database.Transaction,
) (int64, error) {
	if repository == nil || repository.keyring == nil || repository.keyring.ActiveKeyID() == "" || transaction == nil {
		return 0, ErrConflict
	}
	var activationGeneration, credentialKeyGeneration int64
	var activeKeyID string
	if err := transaction.QueryRow(ctx, `
		SELECT runtime_configuration_activation_generation, credential_key_generation,
			COALESCE(credential_active_key_id, '')
		FROM carlina.installation
		WHERE singleton
		FOR SHARE`).Scan(&activationGeneration, &credentialKeyGeneration, &activeKeyID); err != nil {
		if database.IsTransactionConflict(err) {
			return 0, fmt.Errorf("%w: %w", ErrConflict, err)
		}
		// Deliberately collapse missing, unavailable, and malformed authority
		// state into one stable result. Neither database nor configured key IDs
		// may reach an API or audit caller.
		return 0, ErrConflict
	}
	if credentialKeyGeneration < 1 || activeKeyID != repository.keyring.ActiveKeyID() {
		return 0, ErrConflict
	}
	return activationGeneration, nil
}

func requireAdminLocked(ctx context.Context, transaction database.Transaction, actorUserID string) error {
	if !validSettingsUUID(actorUserID) {
		return ErrForbidden
	}
	var state, role string
	if err := transaction.QueryRow(ctx, `
		SELECT state, system_role
		FROM carlina.users
		WHERE user_id = $1::uuid
		FOR SHARE`, actorUserID).Scan(&state, &role); errors.Is(err, pgx.ErrNoRows) {
		return ErrForbidden
	} else if err != nil {
		return fmt.Errorf("authorize settings administrator: %w", err)
	}
	if state != "active" || role != "admin" {
		return ErrForbidden
	}
	return nil
}

func insertAudit(ctx context.Context, transaction database.Transaction, actorUserID, eventType, subjectType,
	subjectID, requestID string, details map[string]any,
) error {
	return insertAuditWithSession(ctx, transaction, actorUserID, "", eventType, subjectType, subjectID, requestID, details)
}

func insertAuditWithSession(ctx context.Context, transaction database.Transaction, actorUserID, actorSessionID,
	eventType, subjectType, subjectID, requestID string, details map[string]any,
) error {
	document, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encode settings audit details: %w", err)
	}
	requestID = normalizeRequestID(requestID)
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, actor_session_id, event_type, subject_type, subject_id, outcome, request_id, details
		) VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, 'success', NULLIF($6, ''), $7::jsonb)`,
		actorUserID, actorSessionID, eventType, subjectType, subjectID, requestID, document); err != nil {
		return fmt.Errorf("record settings audit event: %w", err)
	}
	return nil
}

func normalizeRequestID(value string) string {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) || strings.ContainsAny(value, "\r\n\t") {
		return ""
	}
	if len([]rune(value)) > 128 {
		value = string([]rune(value)[:128])
	}
	return value
}

func mapSettingsDatabaseError(operation string, err error) error {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		switch postgresError.Code {
		case "23505":
			return ErrConflict
		case "40001", "40P01":
			// The cause stays in the chain, so that Retry can see it.
			return fmt.Errorf("%w: %w", ErrConflict, err)
		case "23503", "23514", "22001", "22P02":
			return ErrInvalidInput
		}
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func secretMaterialPurpose(secretSlotID string, materialVersion int64) string {
	return fmt.Sprintf("runtime-secret:%s:material:%d", secretSlotID, materialVersion)
}

func validSettingsUUID(value string) bool {
	return settingsUUIDPattern.MatchString(value)
}

func validSecretMaterialReference(reference SecretMaterialReference) bool {
	return validSettingsUUID(reference.SecretSlotID) && reference.MaterialVersion > 0
}

func validLowerSHA256(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func validNonzeroLowerSHA256(value string) bool {
	return validLowerSHA256(value) && value != strings.Repeat("0", 64)
}

func sameOptionalID(stored *string, requested string) bool {
	if requested == "" {
		return stored == nil
	}
	return stored != nil && *stored == requested
}

func wipeBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func rollback(transaction pgx.Tx) {
	rollbackContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = transaction.Rollback(rollbackContext)
}
