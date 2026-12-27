package analysis

import (
	"context"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

// ConnectedProviders returns the AI providers that can be used now.
type ConnectedProviders interface {
	Registry(context.Context) (*providers.Registry, error)
}

type DirectProvider struct {
	Key         string `json:"provider_key"`
	DisplayName string `json:"display_name"`
}
type DirectSource struct {
	ID          string `json:"source_binding_id"`
	Kind        string `json:"kind"`
	DisplayName string `json:"display_name"`
}
type DirectOptions struct {
	LibraryID    string           `json:"library_id"`
	Providers    []DirectProvider `json:"providers"`
	Sources      []DirectSource   `json:"sources"`
	DefaultModel string           `json:"default_model"`
	MaxRunItems  int              `json:"max_run_items"`
}
type DirectRunInput struct {
	LibraryID        string            `json:"library_id"`
	RequestKey       string            `json:"request_key"`
	AssetIDs         []string          `json:"asset_ids"`
	ProviderKey      string            `json:"provider_key"`
	ModelID          string            `json:"model_id"`
	Picture          media.PreviewSize `json:"picture"`
	MediaResolution  string            `json:"media_resolution"`
	MaxOutputTokens  int               `json:"max_output_tokens,omitempty"`
	Components       []Component       `json:"components,omitempty"`
	Instructions     string            `json:"instructions,omitempty"`
	ApproveExternal  bool              `json:"approve_external_processing"`
	AllowManaged     bool              `json:"allow_managed"`
	SourceBindingIDs []string          `json:"source_binding_ids"`
}
type DirectListInput struct {
	LibraryID string `json:"library_id"`
	Limit     int    `json:"limit,omitempty"`
}
type DirectUsage struct {
	ObservedCalls  int      `json:"observed_calls"`
	KnownResponses int      `json:"known_responses"`
	PromptTokens   int64    `json:"prompt_tokens"`
	OutputTokens   int64    `json:"output_tokens"`
	TotalTokens    int64    `json:"total_tokens"`
	CachedTokens   int64    `json:"cached_tokens"`
	ThoughtTokens  int64    `json:"thought_tokens"`
	ImageTokens    int64    `json:"image_tokens"`
	ElapsedMS      int64    `json:"elapsed_ms"`
	ModelVersions  []string `json:"model_versions"`
}
type DirectRun struct {
	Run             Run         `json:"run"`
	ProviderKey     string      `json:"provider_key"`
	ModelID         string      `json:"model_id"`
	MediaResolution string      `json:"media_resolution"`
	MaxOutputTokens int         `json:"max_output_tokens"`
	Usage           DirectUsage `json:"usage"`
	LastErrorCode   string      `json:"last_error_code,omitempty"`
}
type DirectRunPage struct {
	Items []DirectRun `json:"items"`
}

type DirectService interface {
	Options(context.Context, HumanActor, string) (DirectOptions, error)
	Create(context.Context, HumanActor, DirectRunInput) (DirectRun, error)
	List(context.Context, HumanActor, DirectListInput) (DirectRunPage, error)
	Get(context.Context, HumanActor, string) (DirectRun, error)
	Manifest(context.Context, HumanActor, string) (Manifest, error)
	Results(context.Context, HumanActor, ResultsInput) (ResultPage, error)
	Search(context.Context, HumanActor, SearchInput) (SearchPage, error)
	Cancel(context.Context, HumanActor, RunCommand) (DirectRun, error)
	RunWorker(context.Context, string) error
}
