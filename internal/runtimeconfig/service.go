package runtimeconfig

import (
	"context"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

var (
	ErrInvalidDocument  = errors.New("runtime configuration document is invalid")
	ErrImportFailed     = errors.New("runtime configuration legacy import failed")
	ErrImportVertex     = errors.New("runtime configuration legacy Vertex import is unsupported")
	ErrValidationFailed = errors.New("runtime configuration validation failed")
	ErrActivationFailed = errors.New("runtime configuration activation failed")
	ErrResolutionFailed = errors.New("runtime configuration resolution failed")
	// ErrRevalidationRequired is returned after an update that changed the
	// adapters: an administrator has to check and activate the settings again.
	ErrRevalidationRequired = errors.New("the search settings have to be checked and activated again for this version")
	adapterBuildPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._:+-]{0,199}$`)
	stableValidationSuccess = "runtime.ready"
	stableValidationFailure = "runtime.validation_failed"
)

// Service coordinates explicit import, validation, and activation. It has no
// filesystem reads except ImportLegacy's deliberately narrow provider bridge.
type Service struct {
	settings     *settings.Repository
	search       *search.Repository
	adapterBuild string

	// browserStageCommitted is test-only. StageBrowser invokes it only after
	// settings has committed and before its pure in-memory projection, proving
	// that no session-authorized repository read follows a successful stage.
	browserStageCommitted func()
}

func NewService(settingsRepository *settings.Repository, searchRepository *search.Repository, adapterBuild string) (*Service, error) {
	adapterBuild = strings.TrimSpace(adapterBuild)
	if settingsRepository == nil || searchRepository == nil {
		return nil, errors.New("runtime configuration service dependencies are invalid")
	}
	if adapterBuild != "" && !adapterBuildPattern.MatchString(adapterBuild) {
		return nil, ErrAdapterBuildProvenance
	}
	return &Service{settings: settingsRepository, search: searchRepository, adapterBuild: adapterBuild}, nil
}

// SlotProjection deliberately excludes material versions, public
// fingerprints, ciphertext and all legacy file facts.
type SlotProjection struct {
	ProviderKey string `json:"provider_key"`
	SlotID      string `json:"slot_id"`
	State       string `json:"state"`
}

// ImportResult is a safe staging result, not a runtime document response.
type ImportResult struct {
	RevisionID       string           `json:"revision_id"`
	CreationSequence int64            `json:"creation_sequence"`
	RuntimeDigest    string           `json:"runtime_digest"`
	CreatedAt        time.Time        `json:"created_at"`
	Slots            []SlotProjection `json:"slots"`
}

// ValidationResult contains only the validation identity and redacted stable
// status code. It never includes adapter responses, paths, or raw errors.
type ValidationResult struct {
	ValidationID        int64  `json:"validation_id"`
	RevisionID          string `json:"revision_id"`
	Status              string `json:"status"`
	Code                string `json:"code"`
	DefinitionSetDigest string `json:"definition_set_digest,omitempty"`
}

// ActivationResult reports immutable public activation identity without a
// document, secret-material identity, or registry implementation details.
type ActivationResult struct {
	ActivationGeneration int64  `json:"activation_generation"`
	RevisionID           string `json:"revision_id"`
	RuntimeDigest        string `json:"runtime_digest"`
	DefinitionSetDigest  string `json:"definition_set_digest"`
}

// ImportLegacy is the only runtimeconfig operation permitted to call the
// legacy file bridge. It stages a revision and never activates it.
func (service *Service) ImportLegacy(ctx context.Context, actorUserID, manifestPath, requestID string) (ImportResult, error) {
	if service == nil || service.settings == nil {
		return ImportResult{}, ErrImportFailed
	}
	if err := requireAdministrator(ctx, service.settings, actorUserID, ErrImportFailed); err != nil {
		return ImportResult{}, err
	}
	var result ImportResult
	err := providers.WithLegacyManifestForImport(manifestPath, func(manifest providers.Manifest, credentials []providers.ProviderCredential) error {
		credentialByKey := make(map[string]providers.ProviderCredential, len(credentials))
		for _, credential := range credentials {
			if _, exists := credentialByKey[credential.ProviderKey]; exists {
				return ErrImportFailed
			}
			credentialByKey[credential.ProviderKey] = credential
		}
		configured := append([]providers.ProviderConfig(nil), manifest.Providers...)
		sort.Slice(configured, func(left, right int) bool { return configured[left].Key < configured[right].Key })
		importSlots := make([]settings.RuntimeImportSecretSlotInput, 0, len(configured))
		defer func() {
			for index := range importSlots {
				importSlots[index].Plaintext = nil
			}
			clear(importSlots)
		}()
		providerSlotKeys := make(map[string]string, len(configured))
		providerCredentialSet := make(map[string]bool, len(configured))
		for _, provider := range configured {
			if provider.Kind == search.ProviderVertex {
				return ErrImportVertex
			}
			credential, found := credentialByKey[provider.Key]
			if !found || credential.Kind != provider.Kind {
				return ErrImportFailed
			}
			slotInput, err := slotMetadata(provider.Kind, provider.Key)
			if err != nil {
				return ErrImportFailed
			}
			importSlots = append(importSlots, settings.RuntimeImportSecretSlotInput{
				Key: slotInput.Key, Purpose: slotInput.Purpose, Kind: slotInput.Kind, Plaintext: credential.Bearer,
			})
			providerSlotKeys[provider.Key] = slotInput.Key
			providerCredentialSet[provider.Key] = len(credential.Bearer) != 0
		}
		// The database transaction below receives only borrowed plaintext buffers
		// and safe provider fields. The transient provider credential index is no
		// longer needed and must not be reachable by the document builder.
		clear(credentialByKey)
		credentialByKey = nil
		clear(credentials)
		for index := range configured {
			configured[index].APIKeyFile = ""
		}
		manifest.Providers = configured
		staged, err := service.settings.StageRuntimeImport(ctx, actorUserID, settings.StageRuntimeImportInput{
			SchemaVersion: SchemaVersion,
			Slots:         importSlots,
			BuildDocument: func(slotIDs map[string]string) (settings.CanonicalDocument, error) {
				providerSlotIDs := make(map[string]string, len(providerSlotKeys))
				for providerKey, slotKey := range providerSlotKeys {
					slotID, found := slotIDs[slotKey]
					if !found {
						return settings.CanonicalDocument{}, ErrInvalidDocument
					}
					providerSlotIDs[providerKey] = slotID
				}
				document, documentErr := documentFromManifest(manifest, providerSlotIDs)
				if documentErr != nil {
					return settings.CanonicalDocument{}, documentErr
				}
				canonical, canonicalErr := CanonicalizeDocument(document)
				if canonicalErr != nil {
					return settings.CanonicalDocument{}, canonicalErr
				}
				return canonical, nil
			},
		}, requestID)
		if err != nil {
			return ErrImportFailed
		}
		projectionsByKey := make(map[string]settings.RuntimeImportSlotProjection, len(staged.Slots))
		for _, slot := range staged.Slots {
			projectionsByKey[slot.Key] = slot
		}
		slots := make([]SlotProjection, 0, len(configured))
		for _, provider := range configured {
			projection, found := projectionsByKey[providerSlotKeys[provider.Key]]
			if !found || projection.ID == "" {
				return ErrImportFailed
			}
			state := "unset"
			if providerCredentialSet[provider.Key] {
				state = "set"
			}
			slots = append(slots, SlotProjection{
				ProviderKey: provider.Key, SlotID: projection.ID, State: state,
			})
		}
		result = ImportResult{
			RevisionID: staged.Revision.ID, CreationSequence: staged.Revision.CreationSequence,
			RuntimeDigest: staged.Revision.Digest, CreatedAt: staged.Revision.CreatedAt, Slots: slots,
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, providers.ErrLegacyProviderImportVertexUnsupported) || errors.Is(err, ErrImportVertex) {
			return ImportResult{}, ErrImportVertex
		}
		return ImportResult{}, ErrImportFailed
	}
	return result, nil
}

// Validate reconstructs one immutable revision inside settings' callback,
// then runs any provider network probes after that read transaction closes.
func (service *Service) Validate(ctx context.Context, actorUserID, revisionID, requestID string) (ValidationResult, error) {
	if service == nil || service.settings == nil {
		return ValidationResult{}, ErrValidationFailed
	}
	if !adapterBuildPattern.MatchString(service.adapterBuild) {
		return ValidationResult{}, ErrAdapterBuildProvenance
	}
	if err := requireAdministrator(ctx, service.settings, actorUserID, ErrValidationFailed); err != nil {
		return ValidationResult{}, err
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
	validation, recordErr := service.settings.RecordValidation(ctx, actorUserID, settings.RecordValidationInput{
		RevisionID: revisionID, AdapterBuild: service.adapterBuild, Status: status,
		DefinitionSetDigest: definitionDigest, Details: settings.ValidationDetails{Code: code},
	}, requestID)
	if recordErr != nil {
		return ValidationResult{}, ErrValidationFailed
	}
	result := ValidationResult{
		ValidationID: validation.ID, RevisionID: validation.RevisionID, Status: validation.Status,
		Code: validation.Details.Code,
	}
	if validation.DefinitionSetDigest != nil {
		result.DefinitionSetDigest = *validation.DefinitionSetDigest
	}
	if buildErr != nil || status != "ok" {
		return result, ErrValidationFailed
	}
	return result, nil
}

// Activate takes no network action. It builds deterministic candidate
// definitions before beginning the transaction, then atomically reconciles
// them and advances the settings pointer under the candidate lock.
func (service *Service) Activate(ctx context.Context, actorUserID, actorSessionID string,
	expectedGeneration int64, revisionID string, validationID int64, reason, requestID string,
) (ActivationResult, error) {
	if service == nil || service.settings == nil || service.search == nil {
		return ActivationResult{}, ErrActivationFailed
	}
	if !adapterBuildPattern.MatchString(service.adapterBuild) {
		return ActivationResult{}, ErrAdapterBuildProvenance
	}
	if err := requireAdministrator(ctx, service.settings, actorUserID, ErrActivationFailed); err != nil {
		return ActivationResult{}, err
	}
	runtime, err := service.candidateForRevision(ctx, revisionID)
	if err != nil {
		return ActivationResult{}, safeActivationError(err)
	}
	var nextGeneration int64
	err = service.settings.ActivateRuntime(ctx, actorUserID, expectedGeneration, revisionID, validationID,
		service.adapterBuild, actorSessionID, reason, requestID,
		func(activationContext context.Context, transaction database.Transaction, candidate settings.ActivationCandidate) (string, error) {
			if candidate.DefinitionSetDigest() != runtime.definitionSetDigest {
				return "", settings.ErrConflict
			}
			sync, syncErr := service.search.SyncDefinitionsTx(activationContext, transaction, candidate.NextGeneration(), runtime.providers, runtime.spaces, nil)
			if syncErr != nil {
				return "", syncErr
			}
			if sync.DefinitionSetDigest != runtime.definitionSetDigest || sync.DefinitionSetDigest != candidate.DefinitionSetDigest() {
				return "", settings.ErrConflict
			}
			nextGeneration = candidate.NextGeneration()
			return sync.DefinitionSetDigest, nil
		})
	if err != nil {
		return ActivationResult{}, safeActivationError(err)
	}
	return ActivationResult{
		ActivationGeneration: nextGeneration, RevisionID: runtime.revisionID,
		RuntimeDigest: runtime.runtimeDigest, DefinitionSetDigest: runtime.definitionSetDigest,
	}, nil
}

type runtimeCandidate struct {
	revisionID          string
	runtimeDigest       string
	registry            *providers.Registry
	providers           []search.ProviderDefinition
	spaces              []search.SpaceDefinition
	probeSpaces         []search.Space
	definitionSetDigest string
}

func (service *Service) candidateForRevision(ctx context.Context, revisionID string) (runtimeCandidate, error) {
	var candidate runtimeCandidate
	// WithRuntimeRevision intentionally reports a missing exact revision as a
	// conflict: activation candidates are immutable/fenced state, not a normal
	// browser GET lookup. This prevents a stale activation request from being
	// reclassified as a recoverable 404.
	err := service.settings.WithRuntimeRevision(ctx, revisionID, func(runtime settings.ResolvedRuntime, materials []settings.RuntimeSecretMaterial) error {
		built, err := buildRuntimeCandidate(runtime, materials)
		if err != nil {
			return err
		}
		candidate = built
		return nil
	})
	if err != nil {
		return runtimeCandidate{}, err
	}
	return candidate, nil
}

func buildRuntimeCandidate(runtime settings.ResolvedRuntime, materials []settings.RuntimeSecretMaterial) (runtimeCandidate, error) {
	revision := runtime.Revision()
	if revision.SchemaVersion != SchemaVersion || revision.Digest != runtime.RuntimeDigest() {
		return runtimeCandidate{}, ErrInvalidDocument
	}
	document, err := DecodeDocument(revision.Document)
	if err != nil {
		return runtimeCandidate{}, err
	}
	canonical, err := CanonicalizeDocument(document)
	if err != nil || canonical.Digest() != revision.Digest {
		return runtimeCandidate{}, ErrInvalidDocument
	}
	credentials, err := credentialsForDocument(document, materials)
	if err != nil {
		return runtimeCandidate{}, err
	}
	registry, err := providers.NewRegistryWithCredentials(document.manifest(), credentials)
	if err != nil {
		return runtimeCandidate{}, ErrInvalidDocument
	}
	_, providerDefinitions, spaceDefinitions := registry.Definitions()
	definitionSetDigest, err := search.DefinitionSetDigest(providerDefinitions, spaceDefinitions)
	if err != nil {
		return runtimeCandidate{}, ErrInvalidDocument
	}
	probeSpaces, err := syntheticSpaces(providerDefinitions, spaceDefinitions)
	if err != nil {
		return runtimeCandidate{}, ErrInvalidDocument
	}
	return runtimeCandidate{
		revisionID: revision.ID, runtimeDigest: revision.Digest, registry: registry,
		providers: providerDefinitions, spaces: spaceDefinitions, probeSpaces: probeSpaces,
		definitionSetDigest: definitionSetDigest,
	}, nil
}

func credentialsForDocument(document Document, materials []settings.RuntimeSecretMaterial) ([]providers.ProviderCredential, error) {
	bySlot := make(map[string]settings.RuntimeSecretMaterial, len(materials))
	for _, material := range materials {
		if !runtimeUUIDPattern.MatchString(material.SecretSlotID()) || material.MaterialVersion() < 1 {
			return nil, ErrInvalidDocument
		}
		if _, duplicate := bySlot[material.SecretSlotID()]; duplicate {
			return nil, ErrInvalidDocument
		}
		bySlot[material.SecretSlotID()] = material
	}
	credentials := make([]providers.ProviderCredential, 0, len(document.Providers))
	used := make(map[string]struct{}, len(materials))
	for _, provider := range document.Providers {
		slotInput, err := slotMetadata(provider.Kind, provider.Key)
		if err != nil {
			wipeCredentials(credentials)
			return nil, err
		}
		credential := providers.ProviderCredential{ProviderKey: provider.Key, Kind: provider.Kind}
		if material, exists := bySlot[provider.CredentialSlotID]; exists {
			if material.Purpose() != slotInput.Purpose || material.Kind() != slotInput.Kind {
				wipeCredentials(credentials)
				return nil, ErrInvalidDocument
			}
			used[provider.CredentialSlotID] = struct{}{}
			switch provider.Kind {
			case search.ProviderOpenCLIP, search.ProviderLlamaCPP, search.ProviderOpenAIMultimodal:
				credential.Bearer = append([]byte(nil), material.Plaintext()...)
			case search.ProviderVertex:
				credential.VertexServiceAccountJSON = append([]byte(nil), material.Plaintext()...)
			default:
				wipeCredentials(credentials)
				return nil, ErrInvalidDocument
			}
		} else if provider.Kind == search.ProviderVertex {
			wipeCredentials(credentials)
			return nil, ErrInvalidDocument
		}
		credentials = append(credentials, credential)
	}
	if len(used) != len(materials) {
		wipeCredentials(credentials)
		return nil, ErrInvalidDocument
	}
	return credentials, nil
}

func syntheticSpaces(providers []search.ProviderDefinition, spaces []search.SpaceDefinition) ([]search.Space, error) {
	byKey := make(map[string]search.ProviderDefinition, len(providers))
	for _, provider := range providers {
		if _, duplicate := byKey[provider.Key]; duplicate {
			return nil, ErrInvalidDocument
		}
		byKey[provider.Key] = provider
	}
	projected := make([]search.Space, 0, len(spaces))
	for _, definition := range spaces {
		provider, exists := byKey[definition.ProviderKey]
		if !exists {
			return nil, ErrInvalidDocument
		}
		projected = append(projected, search.Space{
			ProviderKey: definition.ProviderKey, ProviderKind: provider.Kind,
			ProviderConfigDigest: provider.ConfigDigest, Key: definition.Key, Version: definition.Version,
			DisplayName: definition.DisplayName, ModelID: definition.ModelID, ModelRevision: definition.ModelRevision,
			Dimension: definition.Dimension, NativeDimension: definition.NativeDimension,
			AdapterContract: definition.AdapterContract, PreprocessingDigest: definition.PreprocessingDigest,
			InputRecipeKey: definition.InputRecipeKey, InputFormatKey: definition.InputFormatKey,
			QueryInstruction: definition.QueryInstruction, DocumentInstruction: definition.DocumentInstruction,
			DefinitionDigest: definition.DefinitionDigest,
		})
	}
	return projected, nil
}

func wipeCredentials(credentials []providers.ProviderCredential) {
	for index := range credentials {
		clear(credentials[index].Bearer)
		clear(credentials[index].VertexServiceAccountJSON)
	}
}

func safeActivationError(err error) error {
	switch {
	case errors.Is(err, settings.ErrConflict):
		return settings.ErrConflict
	case errors.Is(err, settings.ErrForbidden):
		return settings.ErrForbidden
	case errors.Is(err, settings.ErrInvalidInput):
		return settings.ErrInvalidInput
	case errors.Is(err, settings.ErrNotFound):
		return settings.ErrNotFound
	case errors.Is(err, search.ErrConflict):
		return search.ErrConflict
	default:
		return ErrActivationFailed
	}
}

func requireAdministrator(ctx context.Context, repository *settings.Repository, actorUserID string, fallback error) error {
	if err := repository.RequireAdministrator(ctx, actorUserID); err != nil {
		if errors.Is(err, settings.ErrForbidden) {
			return settings.ErrForbidden
		}
		return fallback
	}
	return nil
}
