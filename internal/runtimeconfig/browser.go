package runtimeconfig

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

var (
	ErrBrowserStatusFailed = errors.New("runtime configuration browser status failed")
	ErrBrowserStageFailed  = errors.New("runtime configuration browser stage failed")
)

// BrowserStatus contains no runtime document or implementation identity. The
// recent timeline is bounded by settings and gives the browser enough identity
// to select a rollback candidate without exposing secret-material lineage.
type BrowserStatus struct {
	ActivationGeneration int64                    `json:"activation_generation"`
	ActiveRevisionID     string                   `json:"active_revision_id,omitempty"`
	LatestRevisionID     string                   `json:"latest_revision_id,omitempty"`
	AdapterAvailable     bool                     `json:"adapter_available"`
	Revisions            []BrowserRevisionSummary `json:"revisions"`
}

type BrowserRevisionSummary struct {
	RevisionID       string                    `json:"revision_id"`
	CreationSequence int64                     `json:"creation_sequence"`
	CreatedAt        time.Time                 `json:"created_at"`
	Validation       BrowserValidationMetadata `json:"validation"`
	Active           bool                      `json:"active"`
	Latest           bool                      `json:"latest"`
}

// BrowserRevision is the full safe typed projection of one immutable runtime
// revision. In particular, it contains neither the raw document nor opaque
// credential slot/material identity. Preprocessing is represented only by its
// digest; all mutable edits are intentionally absent from spaces.
type BrowserRevision struct {
	RevisionID       string                    `json:"revision_id"`
	CreationSequence int64                     `json:"creation_sequence"`
	CreatedAt        time.Time                 `json:"created_at"`
	SupersedesID     string                    `json:"supersedes_id,omitempty"`
	AdapterAvailable bool                      `json:"adapter_available"`
	Validation       BrowserValidationMetadata `json:"validation"`
	Providers        []BrowserProvider         `json:"providers"`
}

// BrowserValidationMetadata is always scoped to the current trusted adapter
// build. It never reveals that build's identity. Status is one of ok, error,
// unvalidated, or adapter_unavailable.
type BrowserValidationMetadata struct {
	ValidationID int64      `json:"validation_id,omitempty"`
	Status       string     `json:"status"`
	Code         string     `json:"code,omitempty"`
	CreatedAt    *time.Time `json:"created_at,omitempty"`
}

type BrowserProvider struct {
	Key                   string              `json:"key"`
	Kind                  search.ProviderKind `json:"kind"`
	DisplayName           string              `json:"display_name"`
	Endpoint              string              `json:"endpoint,omitempty"`
	Location              string              `json:"location,omitempty"`
	RequestTimeout        string              `json:"request_timeout"`
	MaxImageBytes         int64               `json:"max_image_bytes"`
	CredentialState       string              `json:"credential_state"`
	CredentialFingerprint string              `json:"credential_fingerprint,omitempty"`
	CredentialCreatedAt   *time.Time          `json:"credential_created_at,omitempty"`
	Spaces                []BrowserSpace      `json:"spaces"`
}

type BrowserSpace struct {
	Key                 string `json:"key"`
	Version             int    `json:"version"`
	DisplayName         string `json:"display_name"`
	ModelID             string `json:"model_id"`
	ModelRevision       string `json:"model_revision"`
	Dimension           int    `json:"dimension"`
	NativeDimension     int    `json:"native_dimension"`
	AdapterContract     string `json:"adapter_contract"`
	PreprocessingDigest string `json:"preprocessing_digest"`
	InputRecipeKey      string `json:"input_recipe_key"`
	InputFormatKey      string `json:"input_format_key"`
}

// BrowserValidationResult and BrowserActivationResult deliberately omit every
// digest and adapter identity. The browser needs only a stable observation
// outcome and the activation fence/revision it selected.
type BrowserValidationResult struct {
	ValidationID int64  `json:"validation_id"`
	RevisionID   string `json:"revision_id"`
	Status       string `json:"status"`
	Code         string `json:"code"`
}

type BrowserActivationResult struct {
	ActivationGeneration int64  `json:"activation_generation"`
	RevisionID           string `json:"revision_id"`
}

type BrowserCredentialAction string

const (
	BrowserCredentialUnchanged BrowserCredentialAction = "unchanged"
	BrowserCredentialSet       BrowserCredentialAction = "set"
	BrowserCredentialRotate    BrowserCredentialAction = "rotate"
	BrowserCredentialClear     BrowserCredentialAction = "clear"
)

// BrowserStageInput is a typed patch over the expected base revision. Provider
// key identity, kind, location, spaces and every hidden document field are
// copied from the base; callers can submit only the listed mutable fields.
type BrowserStageInput struct {
	ExpectedActivationGeneration int64                  `json:"expected_activation_generation"`
	ExpectedBaseRevisionID       string                 `json:"expected_base_revision_id"`
	Providers                    []BrowserProviderStage `json:"providers"`
}

func (BrowserStageInput) String() string { return "runtimeconfig.BrowserStageInput(redacted)" }

func (BrowserStageInput) GoString() string { return "runtimeconfig.BrowserStageInput(redacted)" }

type BrowserProviderStage struct {
	Key              string                  `json:"key"`
	DisplayName      string                  `json:"display_name"`
	Endpoint         string                  `json:"endpoint,omitempty"`
	RequestTimeout   string                  `json:"request_timeout"`
	MaxImageBytes    int64                   `json:"max_image_bytes"`
	CredentialAction BrowserCredentialAction `json:"credential_action"`
	Credential       []byte                  `json:"-"`
}

func (BrowserProviderStage) String() string { return "runtimeconfig.BrowserProviderStage(redacted)" }

func (BrowserProviderStage) GoString() string { return "runtimeconfig.BrowserProviderStage(redacted)" }

// BrowserStatus requires a live administrator browser session, but does not
// depend on a trusted adapter-build identity. It is safe to call while a new
// binary is awaiting validation.
func (service *Service) BrowserStatus(ctx context.Context, actorUserID, actorSessionID string) (BrowserStatus, error) {
	if service == nil || service.settings == nil {
		return BrowserStatus{}, ErrBrowserStatusFailed
	}
	adapterBuild, adapterAvailable := service.trustedAdapterBuild()
	status, err := service.settings.ReadBrowserRuntimeStatus(ctx, actorUserID, actorSessionID, adapterBuild)
	if err != nil {
		return BrowserStatus{}, safeBrowserStatusError(err)
	}
	result := BrowserStatus{ActivationGeneration: status.ActivationGeneration, AdapterAvailable: adapterAvailable, Revisions: make([]BrowserRevisionSummary, 0, len(status.Revisions))}
	if status.ActiveRevisionID != nil {
		result.ActiveRevisionID = *status.ActiveRevisionID
	}
	if status.LatestRevisionID != nil {
		result.LatestRevisionID = *status.LatestRevisionID
	}
	for _, revision := range status.Revisions {
		result.Revisions = append(result.Revisions, BrowserRevisionSummary{
			RevisionID: revision.RevisionID, CreationSequence: revision.CreationSequence, CreatedAt: revision.CreatedAt,
			Validation: browserValidationMetadata(revision.Validation, adapterAvailable),
			Active:     revision.RevisionID == result.ActiveRevisionID, Latest: revision.RevisionID == result.LatestRevisionID,
		})
	}
	return result, nil
}

// BrowserRevision returns one full safe typed projection after checking the
// current browser session. Raw document bytes never leave runtimeconfig.
func (service *Service) BrowserRevision(ctx context.Context, actorUserID, actorSessionID, revisionID string) (BrowserRevision, error) {
	if service == nil || service.settings == nil {
		return BrowserRevision{}, ErrBrowserStatusFailed
	}
	revision, err := service.settings.GetBrowserRuntimeRevision(ctx, actorUserID, actorSessionID, revisionID)
	if err != nil {
		return BrowserRevision{}, safeBrowserStatusError(err)
	}
	document, err := DecodeDocument(revision.Document)
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	states, err := service.browserCredentialStates(ctx, actorUserID, actorSessionID, revision.ID, document)
	if err != nil {
		return BrowserRevision{}, safeBrowserStatusError(err)
	}
	validation, adapterAvailable, err := service.browserValidation(ctx, actorUserID, actorSessionID, revision.ID)
	if err != nil {
		return BrowserRevision{}, safeBrowserStatusError(err)
	}
	return browserRevisionProjection(revision, document, states, validation, adapterAvailable)
}

// StageBrowser atomically stages a typed successor of the latest revision.
// Borrowed credential buffers are wiped on every return path, including input
// failures and database conflicts.
func (service *Service) StageBrowser(ctx context.Context, actorUserID, actorSessionID string,
	input BrowserStageInput, requestID string,
) (BrowserRevision, error) {
	defer wipeBrowserStageInput(&input)
	if service == nil || service.settings == nil {
		return BrowserRevision{}, ErrBrowserStageFailed
	}
	if input.ExpectedActivationGeneration < 0 || !runtimeUUIDPattern.MatchString(strings.ToLower(strings.TrimSpace(input.ExpectedBaseRevisionID))) {
		return BrowserRevision{}, settings.ErrInvalidInput
	}
	base, err := service.settings.GetBrowserRuntimeRevision(ctx, actorUserID, actorSessionID, input.ExpectedBaseRevisionID)
	if err != nil {
		return BrowserRevision{}, safeBrowserStageError(err)
	}
	baseDocument, err := DecodeDocument(base.Document)
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	document, secrets, err := buildBrowserStageDocument(baseDocument, input.Providers)
	if err != nil {
		return BrowserRevision{}, err
	}
	canonical, err := CanonicalizeDocument(document)
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	// Decode the exact canonical bytes that settings persists. A typed browser
	// patch may contain equivalent-but-noncanonical values (for example a
	// duration spelling), so returning the pre-canonical document could differ
	// from a later BrowserRevision GET.
	persistedDocument, err := DecodeDocument(canonical.JSON())
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	staged, err := service.settings.StageBrowserRuntime(ctx, actorUserID, actorSessionID, settings.StageBrowserRuntimeInput{
		ExpectedActivationGeneration: input.ExpectedActivationGeneration,
		ExpectedBaseRevisionID:       input.ExpectedBaseRevisionID,
		SchemaVersion:                SchemaVersion,
		Document:                     canonical,
		Secrets:                      secrets,
	}, requestID)
	if err != nil {
		return BrowserRevision{}, safeBrowserStageError(err)
	}
	if service.browserStageCommitted != nil {
		service.browserStageCommitted()
	}
	_, adapterAvailable := service.trustedAdapterBuild()
	return browserRevisionProjection(staged.Revision, persistedDocument, staged.CredentialStates, nil, adapterAvailable)
}

// ValidateBrowser authorizes the browser before any private material is read
// or provider probe is started, then RecordBrowserValidation checks the same
// session again in its post-network recording transaction.
func (service *Service) ValidateBrowser(ctx context.Context, actorUserID, actorSessionID, revisionID, requestID string) (BrowserValidationResult, error) {
	if service == nil || service.settings == nil {
		return BrowserValidationResult{}, ErrValidationFailed
	}
	if _, trusted := service.trustedAdapterBuild(); !trusted {
		return BrowserValidationResult{}, ErrAdapterBuildProvenance
	}
	if err := service.settings.RequireCurrentAdministratorSession(ctx, actorUserID, actorSessionID); err != nil {
		return BrowserValidationResult{}, safeBrowserValidationError(err)
	}
	candidate, buildErr := service.candidateForRevision(ctx, revisionID)
	status, code, definitionDigest := "ok", stableValidationSuccess, ""
	if buildErr == nil {
		definitionDigest = candidate.definitionSetDigest
		for _, space := range candidate.probeSpaces {
			if probe := candidate.registry.Probe(ctx, space); !probe.Healthy {
				status, code, definitionDigest = "error", stableValidationFailure, ""
				break
			}
		}
	} else {
		status, code = "error", stableValidationFailure
	}
	validation, recordErr := service.settings.RecordBrowserValidation(ctx, actorUserID, actorSessionID, settings.RecordValidationInput{
		RevisionID: revisionID, AdapterBuild: service.adapterBuild, Status: status,
		DefinitionSetDigest: definitionDigest, Details: settings.ValidationDetails{Code: code},
	}, requestID)
	if recordErr != nil {
		return BrowserValidationResult{}, safeBrowserValidationError(recordErr)
	}
	result := BrowserValidationResult{
		ValidationID: validation.ID, RevisionID: validation.RevisionID, Status: validation.Status, Code: validation.Details.Code,
	}
	if buildErr != nil || status != "ok" {
		return result, ErrValidationFailed
	}
	return result, nil
}

// ActivateBrowser retains the CLI's activation mechanics while requiring a
// live browser session both before private candidate construction and again in
// settings' final activation transaction.
func (service *Service) ActivateBrowser(ctx context.Context, actorUserID, actorSessionID string,
	expectedGeneration int64, revisionID string, validationID int64, reason, requestID string,
) (BrowserActivationResult, error) {
	if service == nil || service.settings == nil {
		return BrowserActivationResult{}, ErrActivationFailed
	}
	if _, trusted := service.trustedAdapterBuild(); !trusted {
		return BrowserActivationResult{}, ErrAdapterBuildProvenance
	}
	if err := service.settings.RequireCurrentAdministratorSession(ctx, actorUserID, actorSessionID); err != nil {
		return BrowserActivationResult{}, safeBrowserActivationError(err)
	}
	activated, err := service.Activate(ctx, actorUserID, actorSessionID, expectedGeneration, revisionID, validationID, reason, requestID)
	if err != nil {
		return BrowserActivationResult{}, err
	}
	return BrowserActivationResult{ActivationGeneration: activated.ActivationGeneration, RevisionID: activated.RevisionID}, nil
}

func buildBrowserStageDocument(base Document, patches []BrowserProviderStage) (Document, []settings.BrowserSecretStageInput, error) {
	if len(patches) != len(base.Providers) || len(patches) < 1 || len(patches) > 32 {
		return Document{}, nil, settings.ErrInvalidInput
	}
	byKey := make(map[string]BrowserProviderStage, len(patches))
	for _, patch := range patches {
		patch.Key = strings.TrimSpace(patch.Key)
		if patch.Key == "" {
			return Document{}, nil, settings.ErrInvalidInput
		}
		if _, duplicate := byKey[patch.Key]; duplicate {
			return Document{}, nil, settings.ErrInvalidInput
		}
		byKey[patch.Key] = patch
	}
	document := Document{Domain: base.Domain, SchemaVersion: base.SchemaVersion, Providers: make([]Provider, len(base.Providers))}
	secrets := make([]settings.BrowserSecretStageInput, 0, len(base.Providers))
	for index, provider := range base.Providers {
		patch, found := byKey[provider.Key]
		if !found {
			return Document{}, nil, settings.ErrInvalidInput
		}
		document.Providers[index] = Provider{
			Key: provider.Key, Kind: provider.Kind, DisplayName: patch.DisplayName, Endpoint: patch.Endpoint,
			Location: provider.Location, RequestTimeout: patch.RequestTimeout, MaxImageBytes: patch.MaxImageBytes,
			CredentialSlotID: provider.CredentialSlotID, Spaces: copySpaces(provider.Spaces),
		}
		action, err := settingsBrowserCredentialAction(patch.CredentialAction)
		if err != nil {
			return Document{}, nil, err
		}
		secrets = append(secrets, settings.BrowserSecretStageInput{
			SecretSlotID: provider.CredentialSlotID, Action: action, Plaintext: patch.Credential,
		})
	}
	return document, secrets, nil
}

func settingsBrowserCredentialAction(action BrowserCredentialAction) (settings.BrowserCredentialAction, error) {
	switch action {
	case BrowserCredentialUnchanged:
		return settings.BrowserCredentialUnchanged, nil
	case BrowserCredentialSet:
		return settings.BrowserCredentialSet, nil
	case BrowserCredentialRotate:
		return settings.BrowserCredentialRotate, nil
	case BrowserCredentialClear:
		return settings.BrowserCredentialClear, nil
	default:
		return "", settings.ErrInvalidInput
	}
}

func copySpaces(input []Space) []Space {
	spaces := make([]Space, len(input))
	for index, space := range input {
		spaces[index] = space
		spaces[index].Preprocessing = append([]byte(nil), space.Preprocessing...)
	}
	return spaces
}

func (service *Service) browserCredentialStates(ctx context.Context, actorUserID, actorSessionID, revisionID string,
	document Document,
) (map[string]settings.BrowserRuntimeCredentialMetadata, error) {
	ids := make([]string, 0, len(document.Providers))
	for _, provider := range document.Providers {
		ids = append(ids, provider.CredentialSlotID)
	}
	return service.settings.BrowserRuntimeCredentialStates(ctx, actorUserID, actorSessionID, revisionID, ids)
}

func (service *Service) browserValidation(ctx context.Context, actorUserID, actorSessionID, revisionID string) (*settings.BrowserRuntimeValidation, bool, error) {
	adapterBuild, adapterAvailable := service.trustedAdapterBuild()
	validation, err := service.settings.ReadBrowserRuntimeValidation(ctx, actorUserID, actorSessionID, revisionID, adapterBuild)
	return validation, adapterAvailable, err
}

func (service *Service) trustedAdapterBuild() (string, bool) {
	if service == nil || !adapterBuildPattern.MatchString(service.adapterBuild) {
		return "", false
	}
	return service.adapterBuild, true
}

func browserRevisionProjection(revision settings.RuntimeRevision, document Document, credentialStates map[string]settings.BrowserRuntimeCredentialMetadata,
	validation *settings.BrowserRuntimeValidation, adapterAvailable bool,
) (BrowserRevision, error) {
	manifest, err := providers.NormalizeRuntimeManifest(document.manifest())
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	_, _, definitions := manifest.Definitions()
	preprocessing := make(map[string]string, len(definitions))
	for _, definition := range definitions {
		preprocessing[spaceIdentity(definition.ProviderKey, definition.Key, definition.Version)] = definition.PreprocessingDigest
	}
	result := BrowserRevision{
		RevisionID: revision.ID, CreationSequence: revision.CreationSequence, CreatedAt: revision.CreatedAt, AdapterAvailable: adapterAvailable,
		Validation: browserValidationMetadata(validation, adapterAvailable),
		Providers:  make([]BrowserProvider, 0, len(document.Providers)),
	}
	if revision.SupersedesID != nil {
		result.SupersedesID = *revision.SupersedesID
	}
	for _, provider := range document.Providers {
		credential, found := credentialStates[provider.CredentialSlotID]
		if !found || (credential.State != "set" && credential.State != "unset") ||
			(credential.State == "set" && (credential.Fingerprint == nil || credential.CreatedAt == nil)) ||
			(credential.State == "unset" && (credential.Fingerprint != nil || credential.CreatedAt != nil)) {
			return BrowserRevision{}, ErrInvalidDocument
		}
		projected := BrowserProvider{
			Key: provider.Key, Kind: provider.Kind, DisplayName: provider.DisplayName, Endpoint: provider.Endpoint,
			Location: provider.Location, RequestTimeout: provider.RequestTimeout, MaxImageBytes: provider.MaxImageBytes,
			CredentialState: credential.State, Spaces: make([]BrowserSpace, 0, len(provider.Spaces)),
		}
		if credential.Fingerprint != nil {
			projected.CredentialFingerprint = *credential.Fingerprint
			projected.CredentialCreatedAt = credential.CreatedAt
		}
		for _, space := range provider.Spaces {
			digest, found := preprocessing[spaceIdentity(provider.Key, space.Key, space.Version)]
			if !found {
				return BrowserRevision{}, ErrInvalidDocument
			}
			projected.Spaces = append(projected.Spaces, BrowserSpace{
				Key: space.Key, Version: space.Version, DisplayName: space.DisplayName, ModelID: space.ModelID,
				ModelRevision: space.ModelRevision, Dimension: space.Dimension, NativeDimension: space.NativeDimension,
				AdapterContract: space.AdapterContract, PreprocessingDigest: digest,
				InputRecipeKey: space.InputRecipeKey, InputFormatKey: space.InputFormatKey,
			})
		}
		sort.Slice(projected.Spaces, func(left, right int) bool {
			if projected.Spaces[left].Key != projected.Spaces[right].Key {
				return projected.Spaces[left].Key < projected.Spaces[right].Key
			}
			return projected.Spaces[left].Version < projected.Spaces[right].Version
		})
		result.Providers = append(result.Providers, projected)
	}
	sort.Slice(result.Providers, func(left, right int) bool { return result.Providers[left].Key < result.Providers[right].Key })
	return result, nil
}

func browserValidationMetadata(validation *settings.BrowserRuntimeValidation, adapterAvailable bool) BrowserValidationMetadata {
	if !adapterAvailable {
		return BrowserValidationMetadata{Status: "adapter_unavailable"}
	}
	if validation == nil {
		return BrowserValidationMetadata{Status: "unvalidated"}
	}
	createdAt := validation.CreatedAt
	return BrowserValidationMetadata{
		ValidationID: validation.ID, Status: validation.Status, Code: validation.Code, CreatedAt: &createdAt,
	}
}

func spaceIdentity(providerKey, key string, version int) string {
	return providerKey + "\x00" + key + "\x00" + fmt.Sprint(version)
}

func wipeBrowserStageInput(input *BrowserStageInput) {
	if input == nil {
		return
	}
	for index := range input.Providers {
		clear(input.Providers[index].Credential)
		input.Providers[index].Credential = nil
	}
	clear(input.Providers)
	input.Providers = nil
}

func safeBrowserStatusError(err error) error {
	switch {
	case errors.Is(err, settings.ErrForbidden), errors.Is(err, settings.ErrNotFound), errors.Is(err, settings.ErrConflict), errors.Is(err, settings.ErrInvalidInput):
		return err
	default:
		return fmt.Errorf("%w: %w", ErrBrowserStatusFailed, err)
	}
}

func safeBrowserStageError(err error) error {
	switch {
	case errors.Is(err, settings.ErrForbidden), errors.Is(err, settings.ErrNotFound), errors.Is(err, settings.ErrConflict), errors.Is(err, settings.ErrInvalidInput):
		return err
	default:
		return fmt.Errorf("%w: %w", ErrBrowserStageFailed, err)
	}
}

func safeBrowserValidationError(err error) error {
	switch {
	case errors.Is(err, settings.ErrForbidden), errors.Is(err, settings.ErrNotFound), errors.Is(err, settings.ErrConflict), errors.Is(err, settings.ErrInvalidInput):
		return err
	default:
		return ErrValidationFailed
	}
}

func safeBrowserActivationError(err error) error {
	switch {
	case errors.Is(err, settings.ErrForbidden), errors.Is(err, settings.ErrNotFound), errors.Is(err, settings.ErrConflict), errors.Is(err, settings.ErrInvalidInput), errors.Is(err, search.ErrConflict):
		return err
	default:
		return ErrActivationFailed
	}
}
