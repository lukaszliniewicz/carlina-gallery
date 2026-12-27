package runtimeconfig

import (
	"context"
	"encoding/json"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const (
	InitialBrowserRuntimePresetSigLIP2CPU  = settings.InitialBrowserRuntimePresetSigLIP2CPU
	InitialBrowserRuntimePresetVertex      = settings.InitialBrowserRuntimePresetVertex
	initialBrowserRuntimeVertexProviderKey = "vertex-gemini-embedding-2-global"
	initialBrowserRuntimeCPUProviderKey    = "openclip-siglip2-local"
)

// StageBrowserRuntimeInitial stores exactly one selected server-owned baseline.
// It does not validate, call, resolve, or activate that runtime. The credential buffer is borrowed and wiped on every
// path, including dependency and input failures.
func (service *Service) StageBrowserRuntimeInitial(ctx context.Context, actorUserID, actorSessionID, preset string,
	credential []byte, requestID string,
) (BrowserRevision, error) {
	defer clear(credential)
	if service == nil || service.settings == nil {
		return BrowserRevision{}, ErrBrowserStageFailed
	}
	if !settings.ValidInitialBrowserRuntimeCredential(preset, credential) {
		return BrowserRevision{}, ErrInvalidDocument
	}
	staged, err := service.settings.StageBrowserRuntimeInitial(ctx, actorUserID, actorSessionID,
		settings.InitialBrowserRuntimeStageInput{
			Preset: preset, Credential: credential,
			BuildDocument: func(secretSlotID string) (settings.CanonicalDocument, error) {
				return initialBrowserRuntimeDocument(preset, secretSlotID)
			},
		}, requestID)
	if err != nil {
		return BrowserRevision{}, safeBrowserStageError(err)
	}
	document, err := DecodeDocument(staged.Revision.Document)
	if err != nil {
		return BrowserRevision{}, ErrInvalidDocument
	}
	_, adapterAvailable := service.trustedAdapterBuild()
	return browserRevisionProjection(staged.Revision, document, staged.CredentialStates, nil, adapterAvailable)
}

// initialBrowserRuntimeVertexDocument is intentionally a closed profile rather
// than a browser-provided provider document. Its semantic content is kept in
// lockstep with deploy/systemd/embedding-providers.json.example and converted
// through the usual runtime-document canonicalizer before persistence.
func initialBrowserRuntimeVertexDocument(secretSlotID string) (settings.CanonicalDocument, error) {
	manifest := providers.Manifest{
		Version: 1, Generation: 1,
		Providers: []providers.ProviderConfig{{
			Key: initialBrowserRuntimeVertexProviderKey, Kind: search.ProviderVertex,
			DisplayName: "Vertex Gemini Embedding 2 (global)", Location: "global",
			RequestTimeout: "120s", MaxImageBytes: 16_777_216,
			Spaces: []providers.SpaceConfig{{
				Key: "gemini-embedding-2-global-768-raw", Version: 1,
				DisplayName: "Gemini Embedding 2 global 768 (raw baseline)", ModelID: "gemini-embedding-2",
				ModelRevision: "sha256:a9a344f657797f237751b317b5a913b00791ef56ad23aa86052b4add11430025",
				Dimension:     768, NativeDimension: 3072, AdapterContract: "vertex-gemini-embedding-2-v1",
				Preprocessing:  json.RawMessage(`{"api_version":"v1","canary_image_png_sha256":"257cb80dc4b54cbe0a9f8e165d1f3036fc21e0710825d16a01ea3af8ee2cfbae","capability_stage_only":true,"input_image":"single inline image part","input_text":"raw/unoptimized text","model_revision_canonicalization":"UTF-8 compact JSON with lexicographically sorted keys; SHA-256 of the documented preimage","normalization":"Registry float32 vector; float64 squared L2 accumulation; float32 norm and division; 1e-5 signed-int32 little-endian fingerprint","request":"embedContentConfig.outputDimensionality=768 and autoTruncate=false; no task_type or instruction; reject truncated response","resource_template":"https://aiplatform.googleapis.com/v1/projects/{project}/locations/global/publishers/google/models/gemini-embedding-2:embedContent","server_input_limit_tokens":8192,"stage_evidence":"capability only; not retrieval-quality evidence"}`),
				InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
				AttestationText:        "Carlina Gallery provider attestation v1",
				AttestationSHA256:      "259724844486b87e8711ab272450455ab9fd2bc71e2d50e530f846c47755388d",
				AttestationImageSHA256: "fa220fa754a3aca281bdd10182891b0234ad71c9b5652314787506b63028fc43",
			}},
		}},
	}
	document, err := documentFromManifest(manifest, map[string]string{initialBrowserRuntimeVertexProviderKey: secretSlotID})
	if err != nil {
		return settings.CanonicalDocument{}, ErrInvalidDocument
	}
	return CanonicalizeDocument(document)
}

func initialBrowserRuntimeDocument(preset, secretSlotID string) (settings.CanonicalDocument, error) {
	switch preset {
	case InitialBrowserRuntimePresetSigLIP2CPU:
		return initialBrowserRuntimeCPUDocument(secretSlotID)
	case InitialBrowserRuntimePresetVertex:
		return initialBrowserRuntimeVertexDocument(secretSlotID)
	default:
		return settings.CanonicalDocument{}, ErrInvalidDocument
	}
}

// initialBrowserRuntimeCPUDocument fixes the CPU profile to the canonical
// deployment example. It accepts only a new credential slot identifier.
func initialBrowserRuntimeCPUDocument(secretSlotID string) (settings.CanonicalDocument, error) {
	manifest := providers.Manifest{
		Version: 1, Generation: 1,
		Providers: []providers.ProviderConfig{{
			Key: initialBrowserRuntimeCPUProviderKey, Kind: search.ProviderOpenCLIP,
			DisplayName: "OpenCLIP SigLIP2-B on Ubuntu", Endpoint: "http://127.0.0.1:18096",
			RequestTimeout: "60s", MaxImageBytes: 16_777_216,
			Spaces: []providers.SpaceConfig{{
				Key: "siglip2-b-webli", Version: 1, DisplayName: "SigLIP2 ViT-B/16 WebLI (local CPU)",
				ModelID:       "timm/ViT-B-16-SigLIP2",
				ModelRevision: "sha256:3e9eb87df51fda673f6c59a3f9df4283dc208aba10eb0de1c05168eaeb9c7ba6",
				Dimension:     768, NativeDimension: 768, AdapterContract: "carlina-openclip-v1",
				Preprocessing:  json.RawMessage(`{"architecture":"ViT-B-16-SigLIP2","artifact_revision":"eee10eff6dd8cabae2d7f379d4e8cfcd352030aa","image_size":224,"interpolation":"bicubic","library":"open_clip_torch","library_version":"3.3.0","mean":[0.5,0.5,0.5],"output":"l2","preprocess_tag":"webli","resize_mode":"squash","std":[0.5,0.5,0.5],"tokenizer":"timm/ViT-B-16-SigLIP2"}`),
				InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
				AttestationText:        "Carlina Gallery provider attestation v1",
				AttestationSHA256:      "41c20ee47ee7ff322e4b652c9c3eea5ad37052fb8c9db1b5f894af5372dc27cf",
				AttestationImageSHA256: "2f749ed5c955376a4e87c883da023673572d0725fe3336eb720f62bead878f07",
			}},
		}},
	}
	document, err := documentFromManifest(manifest, map[string]string{initialBrowserRuntimeCPUProviderKey: secretSlotID})
	if err != nil {
		return settings.CanonicalDocument{}, ErrInvalidDocument
	}
	return CanonicalizeDocument(document)
}
