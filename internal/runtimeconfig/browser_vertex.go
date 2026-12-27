package runtimeconfig

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

// BrowserAddVertexInput carries a borrowed, write-only credential.
type BrowserAddVertexInput struct {
	ExpectedActivationGeneration int64  `json:"expected_activation_generation"`
	ExpectedBaseRevisionID       string `json:"expected_base_revision_id"`
	Credential                   []byte `json:"-"`
}

func (BrowserAddVertexInput) String() string { return "BrowserAddVertexInput(redacted)" }
func (BrowserAddVertexInput) GoString() string {
	return "runtimeconfig.BrowserAddVertexInput(redacted)"
}

// StageBrowserVertex adds the server-owned preset without validating or activating it.
func (service *Service) StageBrowserVertex(ctx context.Context, actorUserID, actorSessionID string, input BrowserAddVertexInput, requestID string) (BrowserRevision, error) {
	defer clear(input.Credential)
	if service == nil || service.settings == nil {
		return BrowserRevision{}, ErrBrowserStageFailed
	}
	staged, err := service.settings.StageBrowserRuntimeVertex(ctx, actorUserID, actorSessionID, settings.BrowserRuntimeVertexInput{
		ExpectedActivationGeneration: input.ExpectedActivationGeneration, ExpectedBaseRevisionID: input.ExpectedBaseRevisionID, Credential: input.Credential,
		BuildDocument: appendBrowserVertexDocument,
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

func appendBrowserVertexDocument(base settings.RuntimeRevision, slotID string) (settings.CanonicalDocument, error) {
	document, err := DecodeDocument(base.Document)
	if err != nil {
		return settings.CanonicalDocument{}, err
	}
	for _, provider := range document.Providers {
		if provider.Kind == search.ProviderVertex {
			return settings.CanonicalDocument{}, settings.ErrConflict
		}
	}
	preset, err := initialBrowserRuntimeVertexDocument(slotID)
	if err != nil {
		return settings.CanonicalDocument{}, err
	}
	vertex, err := DecodeDocument(preset.JSON())
	if err != nil || len(vertex.Providers) != 1 {
		return settings.CanonicalDocument{}, ErrInvalidDocument
	}
	document.Providers = append(append([]Provider(nil), document.Providers...), vertex.Providers[0])
	return CanonicalizeDocument(document)
}
