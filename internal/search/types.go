package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	Queue                       = "embedding"
	JobKindBuildRun             = "embedding.run_build"
	JobKindEmbedAsset           = "embedding.asset"
	JobKindPurgeRun             = "embedding.purge"
	DefaultExpansionLimit       = 250
	DefaultSearchLimit          = 60
	MaximumSearchLimit          = 200
	ResultScopeTTL              = 5 * time.Minute
	MaximumResultScopeItems     = 200
	MaximumResultScopeLibraries = 64
)

var (
	ErrInvalidInput       = errors.New("semantic-search input is invalid")
	ErrNotFound           = errors.New("semantic-search record was not found")
	ErrForbidden          = errors.New("semantic-search operation is forbidden")
	ErrConflict           = errors.New("semantic-search state conflicts with the request")
	ErrRunNotReady        = errors.New("embedding run is not ready")
	ErrRunFenced          = errors.New("embedding run generation is no longer current")
	ErrEmbeddingTargetOld = errors.New("embedding target revision is no longer current")
	// ErrSourceAuthorityLost means the asset's current source-backed authority
	// is no longer live. It is a neutral work fence, rather than a provider or
	// input failure: callers must discard any bytes/vector and skip the item.
	ErrSourceAuthorityLost   = errors.New("embedding asset source authority is no longer live")
	ErrInputUnavailable      = errors.New("embedding input derivative is not available")
	ErrInputConfiguration    = errors.New("embedding input derivative cannot be produced")
	ErrEmbeddingUnavailable  = errors.New("one or more selected embedding spaces are unavailable")
	ErrEmbeddingRetired      = errors.New("embedding provider or space is no longer configured")
	ErrProviderConfigChanged = errors.New("embedding provider configuration changed during work")

	identifierPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	uuidPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	digestPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

type ProviderKind string

const (
	ProviderOpenCLIP         ProviderKind = "openclip"
	ProviderVertex           ProviderKind = "vertex"
	ProviderLlamaCPP         ProviderKind = "llama_cpp"
	ProviderOpenAIMultimodal ProviderKind = "openai_multimodal"
)

func (kind ProviderKind) valid() bool {
	return kind == ProviderOpenCLIP || kind == ProviderVertex || kind == ProviderLlamaCPP ||
		kind == ProviderOpenAIMultimodal
}

type ProviderDefinition struct {
	RequiresDisclosure bool
	Key                string
	Kind               ProviderKind
	DisplayName        string
	ConfigDigest       string
	Capabilities       json.RawMessage
}

type SpaceDefinition struct {
	ProviderKey         string
	Key                 string
	Version             int
	DisplayName         string
	ModelID             string
	ModelRevision       string
	Dimension           int
	NativeDimension     int
	AdapterContract     string
	PreprocessingDigest string
	InputRecipeKey      string
	InputFormatKey      string
	QueryInstruction    string
	DocumentInstruction string
	DefinitionDigest    string
}

type ProviderProfile struct {
	RequiresDisclosure bool            `json:"requires_disclosure"`
	ID                 string          `json:"id"`
	Key                string          `json:"key"`
	Kind               ProviderKind    `json:"kind"`
	DisplayName        string          `json:"display_name"`
	Capabilities       json.RawMessage `json:"capabilities"`
	State              string          `json:"state"`
	LastSeenAt         time.Time       `json:"last_seen_at"`
	LastProbeAt        *time.Time      `json:"last_probe_at,omitempty"`
	LastProbeStatus    string          `json:"last_probe_status,omitempty"`
}

type Space struct {
	ID           string       `json:"id"`
	ProviderID   string       `json:"provider_id"`
	ProviderKey  string       `json:"provider_key"`
	ProviderKind ProviderKind `json:"provider_kind"`
	// ProviderConfigDigest is an internal generation fence. It is never exposed
	// through API, doctor, or durable job payloads.
	ProviderConfigDigest string    `json:"-"`
	Key                  string    `json:"key"`
	Version              int       `json:"version"`
	DisplayName          string    `json:"display_name"`
	ModelID              string    `json:"model_id"`
	ModelRevision        string    `json:"model_revision"`
	Dimension            int       `json:"dimension"`
	NativeDimension      int       `json:"native_dimension"`
	Normalization        string    `json:"normalization"`
	Distance             string    `json:"distance"`
	AdapterContract      string    `json:"adapter_contract"`
	PreprocessingDigest  string    `json:"preprocessing_digest"`
	InputRecipeKey       string    `json:"input_recipe_key"`
	InputFormatKey       string    `json:"input_format_key"`
	QueryInstruction     string    `json:"query_instruction,omitempty"`
	DocumentInstruction  string    `json:"document_instruction,omitempty"`
	DefinitionDigest     string    `json:"definition_digest"`
	State                string    `json:"state"`
	CreatedAt            time.Time `json:"created_at"`
}

// RememberedSpace is a space that is or was connected.
type RememberedSpace struct {
	Version             int
	QueryInstruction    string
	DocumentInstruction string
	DefinitionDigest    string
}

// CheckedSpace is a connected space with the outcome of its last check.
type CheckedSpace struct {
	ID          string
	ProviderKey string
	Key         string
	Version     int
	Works       bool
	Checked     bool // false until the first check after a start
	Problem     string
}

type RunState string

const (
	RunBuilding     RunState = "building"
	RunReady        RunState = "ready"
	RunReadyPartial RunState = "ready_partial"
	RunFailed       RunState = "failed"
	RunCancelled    RunState = "cancelled"
	RunPurging      RunState = "purging"
	RunPurged       RunState = "purged"
)

type Run struct {
	ProcessingScopeVersion int        `json:"processing_scope_version"`
	AllowManaged           bool       `json:"allow_managed"`
	DisclosureApproved     bool       `json:"disclosure_approved"`
	ID                     string     `json:"id"`
	LibraryID              string     `json:"library_id"`
	DerivativePolicyID     string     `json:"derivative_policy_id"`
	Space                  Space      `json:"space"`
	Generation             int64      `json:"generation"`
	State                  RunState   `json:"state"`
	ActivateWhenReady      bool       `json:"activate_when_ready"`
	EnumerationComplete    bool       `json:"enumeration_complete"`
	TargetsSnapshottedAt   *time.Time `json:"targets_snapshotted_at,omitempty"`
	TotalItems             int        `json:"total_items"`
	SucceededItems         int        `json:"succeeded_items"`
	ReusedItems            int        `json:"reused_items"`
	FailedItems            int        `json:"failed_items"`
	SkippedItems           int        `json:"skipped_items"`
	Active                 bool       `json:"active"`
	CreatedBy              string     `json:"created_by"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
	FinishedAt             *time.Time `json:"finished_at,omitempty"`
	ActivatedAt            *time.Time `json:"activated_at,omitempty"`
	PurgeRequestedAt       *time.Time `json:"purge_requested_at,omitempty"`
	PurgedAt               *time.Time `json:"purged_at,omitempty"`
}

type CreateRunRequest struct {
	AllowManaged              bool
	SourceBindingIDs          []string
	ApproveExternalProcessing bool
	LibraryID                 string
	SpaceID                   string
	CreatedBy                 string
	ActivateWhenReady         bool
	RequestID                 string
}

type RunPayload struct {
	RunID           string `json:"run_id"`
	GenerationToken string `json:"generation_token"`
}

type AssetPayload struct {
	RunID           string `json:"run_id"`
	GenerationToken string `json:"generation_token"`
	AssetID         string `json:"asset_id"`
	RevisionID      string `json:"revision_id"`
}

type EmbeddingInput struct {
	RunID           string
	GenerationToken string
	AssetID         string
	RevisionID      string
	LibraryID       string
	BackendKey      string
	ObjectKey       string
	ByteLength      int64
	FocalRevision   int64
	MediaType       string
	SHA256          string
	Space           Space
}

type ExpansionResult struct {
	RunID               string `json:"run_id"`
	CreatedItems        int    `json:"created_items"`
	ReusedItems         int    `json:"reused_items"`
	EnumerationComplete bool   `json:"enumeration_complete"`
	ContinuationJobID   string `json:"continuation_job_id,omitempty"`
}

type ActiveScope struct {
	LibraryID     string `json:"library_id"`
	RunID         string `json:"run_id"`
	Space         Space  `json:"space"`
	ProviderState string `json:"-"`
}

type SearchOptions struct {
	LibraryIDs []string
	Limit      int
}

// ResultScopeActor is the session witness for an opaque saved semantic result.
// It intentionally has no serialized fields: the HTTP layer obtains it from
// authenticated state, never a request body.
type ResultScopeActor struct{ UserID, SessionID string }

// ResultScopeCreateInput has private query text. Query and selected runtime
// identities never appear in ResultScope or a catalog page.
type ResultScopeCreateInput struct {
	Actor   ResultScopeActor
	Query   string
	Options SearchOptions
}

// ResultScope is the sole browser-safe creation projection.
type ResultScope struct {
	ID string `json:"result_id"`
}

// ResultTimelineScope is the trusted private bridge used by catalog in the
// same repeatable-read transaction as a page read.
type ResultTimelineScope struct {
	ResultID       string `json:"-"`
	UserID         string `json:"-"`
	SessionID      string `json:"-"`
	SelectorDigest string `json:"-"`
}

// ResultScopeService is API-facing without making the HTTP package depend on
// repository internals. Pagination is deliberately catalog-owned.
type ResultScopeService interface {
	CreateResultScope(context.Context, ResultScopeCreateInput) (ResultScope, error)
	CleanupExpiredResultScopes(context.Context, int) (int, error)
}

func normalizeResultScopeActor(actor ResultScopeActor) (ResultScopeActor, error) {
	actor.UserID = strings.ToLower(strings.TrimSpace(actor.UserID))
	actor.SessionID = strings.ToLower(strings.TrimSpace(actor.SessionID))
	if !uuidPattern.MatchString(actor.UserID) || !uuidPattern.MatchString(actor.SessionID) {
		return ResultScopeActor{}, ErrInvalidInput
	}
	return actor, nil
}

// normalizeResultScopeQuery uses Unicode NFC so semantically identical input
// has one selector identity. Control code points and NUL are rejected before
// embedding, logging, or persistence.
func normalizeResultScopeQuery(query string) (string, error) {
	query = strings.TrimSpace(norm.NFC.String(query))
	if query == "" || len(query) > 1_024 || utf8.RuneCountInString(query) > 256 || strings.IndexByte(query, 0) >= 0 || strings.IndexFunc(query, unicode.IsControl) >= 0 {
		return "", ErrInvalidInput
	}
	return query, nil
}

type Result struct {
	AssetID     string       `json:"asset_id"`
	RevisionID  string       `json:"revision_id"`
	LibraryID   string       `json:"library_id"`
	LibraryName string       `json:"library_name"`
	Filename    string       `json:"filename"`
	Width       int          `json:"width"`
	Height      int          `json:"height"`
	CapturedAt  *time.Time   `json:"captured_at,omitempty"`
	FocalX      float64      `json:"focal_x"`
	FocalY      float64      `json:"focal_y"`
	Similarity  float64      `json:"similarity"`
	RankScore   float64      `json:"rank_score"`
	SpaceID     string       `json:"space_id"`
	RunID       string       `json:"run_id"`
	Derivatives []Derivative `json:"derivatives"`
}

type Derivative struct {
	ID        string `json:"id"`
	Recipe    string `json:"recipe"`
	Format    string `json:"format"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Bytes     int64  `json:"bytes"`
}

func normalizeProviderDefinition(value ProviderDefinition) (ProviderDefinition, error) {
	if value.Kind != ProviderOpenCLIP {
		value.RequiresDisclosure = true
	}
	value.Key = strings.TrimSpace(value.Key)
	value.DisplayName = strings.TrimSpace(value.DisplayName)
	value.ConfigDigest = strings.ToLower(strings.TrimSpace(value.ConfigDigest))
	if !identifierPattern.MatchString(value.Key) || !value.Kind.valid() || value.DisplayName == "" || len([]rune(value.DisplayName)) > 200 || !digestPattern.MatchString(value.ConfigDigest) {
		return ProviderDefinition{}, ErrInvalidInput
	}
	if len(value.Capabilities) == 0 {
		value.Capabilities = json.RawMessage(`{}`)
	}
	var capabilities map[string]any
	if len(value.Capabilities) > 65_536 || json.Unmarshal(value.Capabilities, &capabilities) != nil || capabilities == nil {
		return ProviderDefinition{}, ErrInvalidInput
	}
	normalized, err := json.Marshal(capabilities)
	if err != nil {
		return ProviderDefinition{}, ErrInvalidInput
	}
	value.Capabilities = normalized
	return value, nil
}

func normalizeSpaceDefinition(value SpaceDefinition) (SpaceDefinition, error) {
	value.ProviderKey = strings.TrimSpace(value.ProviderKey)
	value.Key = strings.TrimSpace(value.Key)
	value.DisplayName = strings.TrimSpace(value.DisplayName)
	value.ModelID = strings.TrimSpace(value.ModelID)
	value.ModelRevision = strings.TrimSpace(value.ModelRevision)
	value.AdapterContract = strings.TrimSpace(value.AdapterContract)
	value.PreprocessingDigest = strings.ToLower(strings.TrimSpace(value.PreprocessingDigest))
	value.InputRecipeKey = strings.TrimSpace(value.InputRecipeKey)
	value.InputFormatKey = strings.TrimSpace(value.InputFormatKey)
	value.DefinitionDigest = strings.ToLower(strings.TrimSpace(value.DefinitionDigest))
	value.QueryInstruction = strings.TrimSpace(value.QueryInstruction)
	value.DocumentInstruction = strings.TrimSpace(value.DocumentInstruction)
	if !identifierPattern.MatchString(value.ProviderKey) || !identifierPattern.MatchString(value.Key) ||
		value.Version < 1 || value.DisplayName == "" || len([]rune(value.DisplayName)) > 200 ||
		value.ModelID == "" || len(value.ModelID) > 300 || value.ModelRevision == "" || len(value.ModelRevision) > 300 ||
		value.Dimension < 128 || value.Dimension > 4096 || value.NativeDimension < value.Dimension || value.NativeDimension > 8192 ||
		!identifierPattern.MatchString(value.AdapterContract) || !digestPattern.MatchString(value.PreprocessingDigest) ||
		!identifierPattern.MatchString(value.InputRecipeKey) || !identifierPattern.MatchString(value.InputFormatKey) ||
		!digestPattern.MatchString(value.DefinitionDigest) || len(value.QueryInstruction) > 2000 || len(value.DocumentInstruction) > 2000 {
		return SpaceDefinition{}, ErrInvalidInput
	}
	return value, nil
}

func normalizeCreateRun(value CreateRunRequest) (CreateRunRequest, error) {
	value.LibraryID = strings.ToLower(strings.TrimSpace(value.LibraryID))
	value.SpaceID = strings.ToLower(strings.TrimSpace(value.SpaceID))
	value.CreatedBy = strings.ToLower(strings.TrimSpace(value.CreatedBy))
	value.RequestID = strings.TrimSpace(value.RequestID)
	if !uuidPattern.MatchString(value.LibraryID) || !uuidPattern.MatchString(value.SpaceID) || !uuidPattern.MatchString(value.CreatedBy) || len(value.RequestID) > 128 {
		return CreateRunRequest{}, ErrInvalidInput
	}

	if len(value.SourceBindingIDs) > 256 {
		return CreateRunRequest{}, ErrInvalidInput
	}
	if value.SourceBindingIDs != nil {
		ids := make([]string, len(value.SourceBindingIDs))
		seen := make(map[string]bool, len(ids))
		for i, id := range value.SourceBindingIDs {
			id = strings.ToLower(strings.TrimSpace(id))
			if !uuidPattern.MatchString(id) || seen[id] {
				return CreateRunRequest{}, ErrInvalidInput
			}
			seen[id] = true
			ids[i] = id
		}
		sort.Strings(ids)
		value.SourceBindingIDs = ids
	}
	return value, nil
}

func normalizeVector(values []float32, dimension int) ([]float32, error) {
	if dimension < 1 || len(values) != dimension {
		return nil, fmt.Errorf("%w: embedding dimension mismatch", ErrInvalidInput)
	}
	result := append([]float32(nil), values...)
	var squared float64
	for _, value := range result {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, fmt.Errorf("%w: embedding contains a non-finite value", ErrInvalidInput)
		}
		squared += float64(value) * float64(value)
	}
	if squared == 0 {
		return nil, fmt.Errorf("%w: embedding has zero norm", ErrInvalidInput)
	}
	norm := float32(math.Sqrt(squared))
	for index := range result {
		result[index] /= norm
	}
	return result, nil
}

func normalizeSearchOptions(options SearchOptions) (SearchOptions, error) {
	if options.Limit == 0 {
		options.Limit = DefaultSearchLimit
	}
	if options.Limit < 1 || options.Limit > MaximumSearchLimit || len(options.LibraryIDs) > 1000 {
		return SearchOptions{}, ErrInvalidInput
	}
	seen := make(map[string]struct{}, len(options.LibraryIDs))
	result := make([]string, 0, len(options.LibraryIDs))
	for _, libraryID := range options.LibraryIDs {
		libraryID = strings.ToLower(strings.TrimSpace(libraryID))
		if !uuidPattern.MatchString(libraryID) {
			return SearchOptions{}, ErrInvalidInput
		}
		if _, exists := seen[libraryID]; exists {
			continue
		}
		seen[libraryID] = struct{}{}
		result = append(result, libraryID)
	}
	options.LibraryIDs = result
	return options, nil
}
