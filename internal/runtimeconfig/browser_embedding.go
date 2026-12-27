package runtimeconfig

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// BrowserAddEmbeddingInput borrows Credential and wipes it on every return path.
type BrowserAddEmbeddingInput struct {
	ExpectedActivationGeneration int64            `json:"expected_activation_generation"`
	ExpectedBaseRevisionID       string           `json:"expected_base_revision_id"`
	Profile                      EmbeddingProfile `json:"profile"`
	Credential                   []byte           `json:"-"`
}

func (BrowserAddEmbeddingInput) String() string { return "BrowserAddEmbeddingInput(redacted)" }
func (BrowserAddEmbeddingInput) GoString() string {
	return "runtimeconfig.BrowserAddEmbeddingInput(redacted)"
}

// StageBrowserEmbedding appends a draft without validation, activation, or jobs.
func (service *Service) StageBrowserEmbedding(ctx context.Context, actorUserID, actorSessionID string, input BrowserAddEmbeddingInput, requestID string) (BrowserRevision, error) {
	defer clear(input.Credential)
	if service == nil || service.settings == nil {
		return BrowserRevision{}, ErrBrowserStageFailed
	}
	profile, err := NormalizeEmbeddingProfile(input.Profile)
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	staged, err := service.settings.StageBrowserRuntimeProvider(ctx, actorUserID, actorSessionID, settings.BrowserRuntimeProviderInput{
		ExpectedActivationGeneration: input.ExpectedActivationGeneration, ExpectedBaseRevisionID: input.ExpectedBaseRevisionID,
		ProviderKey: profile.Key, Credential: input.Credential,
		BuildDocument: func(base settings.RuntimeRevision, slot string) (settings.CanonicalDocument, error) {
			return appendBrowserEmbeddingDocument(base, slot, profile)
		},
	}, requestID)
	if err != nil {
		return BrowserRevision{}, safeBrowserStageError(err)
	}
	document, err := DecodeDocument(staged.Revision.Document)
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	_, available := service.trustedAdapterBuild()
	return browserRevisionProjection(staged.Revision, document, staged.CredentialStates, nil, available)
}

func appendBrowserEmbeddingDocument(base settings.RuntimeRevision, slotID string, profile EmbeddingProfile) (settings.CanonicalDocument, error) {
	profile, err := NormalizeEmbeddingProfile(profile)
	if err != nil {
		return settings.CanonicalDocument{}, err
	}
	document, err := DecodeDocument(base.Document)
	if err != nil {
		return settings.CanonicalDocument{}, err
	}
	if len(document.Providers) >= 32 {
		return settings.CanonicalDocument{}, settings.ErrConflict
	}
	for _, provider := range document.Providers {
		if provider.Key == profile.Key || provider.CredentialSlotID == slotID {
			return settings.CanonicalDocument{}, settings.ErrConflict
		}
	}
	addition, err := documentFromManifest(providers.Manifest{Version: 1, Generation: 1, Providers: []providers.ProviderConfig{{
		Key: profile.Key, Kind: profile.Kind, DisplayName: profile.DisplayName, Endpoint: profile.Endpoint,
		RequestTimeout: profile.RequestTimeout, MaxImageBytes: profile.MaxImageBytes, Spaces: profile.Spaces,
	}}}, map[string]string{profile.Key: slotID})
	if err != nil {
		return settings.CanonicalDocument{}, err
	}
	document.Providers = append(document.Providers, addition.Providers[0])
	return CanonicalizeDocument(document)
}
