// Package analysis owns bounded visual-analysis runs and independently published
// results. Executors and protocol adapters do not own its durable authority.
package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/previews"
)

const (
	SchemaVersion         = "gallery-analysis-v1"
	MaxRunItems           = 1000
	MaxBatchItems         = 8
	MaxInFlight           = 4
	MaxInputBytes   int64 = 4 << 20
	MaxBatchBytes   int64 = 8 << 20
	MaxBatchPixels  int64 = 16 << 20
	MaxRequestBytes int64 = 512 << 10
	MaxCaptionRunes       = 2048
	MaxTextRunes          = 8192
)

var (
	ErrAccessDenied  = errors.New("analysis access is not permitted")
	ErrNotFound      = errors.New("analysis target was not found")
	ErrInvalidInput  = errors.New("analysis input is invalid")
	ErrConflict      = errors.New("analysis state or replay does not match")
	ErrLeaseLost     = errors.New("analysis claim is no longer valid")
	ErrInputNotReady = errors.New("analysis input is not ready")
	ErrLimit         = errors.New("analysis limit was reached")
)

type Component string

const (
	Tags      Component = "tags"
	Caption   Component = "caption"
	OCR       Component = "ocr"
	Landmarks Component = "landmarks"
)

// Actor contains a one-way credential hash, never the bearer credential itself.
// Transport adapters obtain it with ActorForToken and never serialize it.
type Actor struct {
	TokenHash string `json:"-"`
	direct    *directStamp
}

type HumanActor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

// AccessSpec is an explicit disclosure envelope. A local MCP process is still
// external processing when its executing model is remote. Nextcloud bindings
// require the current connector owner; managed inputs need an explicit opt-in.
type AccessSpec struct {
	LibraryID        string            `json:"library_id"`
	Destination      string            `json:"destination"`
	ApproveExternal  bool              `json:"approve_external_processing"`
	AllowManaged     bool              `json:"allow_managed"`
	SourceBindingIDs []string          `json:"source_binding_ids"`
	Picture          media.PreviewSize `json:"picture"`
	ExpiresInSeconds int               `json:"expires_in_seconds"`
}

type AccessContext struct {
	AccessID       string            `json:"access_id"`
	LibraryID      string            `json:"library_id"`
	Destination    string            `json:"destination"`
	Picture        media.PreviewSize `json:"picture"`
	SchemaVersion  string            `json:"schema_version"`
	ExpiresAt      time.Time         `json:"expires_at"`
	MaxRunItems    int               `json:"max_run_items"`
	MaxBatchItems  int               `json:"max_batch_items"`
	MaxInFlight    int               `json:"max_in_flight"`
	MaxBatchBytes  int64             `json:"max_batch_bytes"`
	MaxBatchPixels int64             `json:"max_batch_pixels"`
}

type IssuedAccess struct {
	Context AccessContext
	Token   string `json:"-"`
}

type AssetListInput struct {
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

// Asset is deliberately path-, filename-, EXIF- and coordinate-free.
type Asset struct {
	AssetID    string `json:"asset_id"`
	RevisionID string `json:"revision_id"`
	InputReady bool   `json:"input_ready"`
}

type AssetPage struct {
	Assets     []Asset `json:"assets"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

type CreateRunInput struct {
	RequestKey   string      `json:"request_key"`
	AssetIDs     []string    `json:"asset_ids"`
	Model        string      `json:"model"`
	Instructions string      `json:"instructions,omitempty"`
	Components   []Component `json:"components,omitempty"`
	BatchSize    int         `json:"batch_size,omitempty"`
	MaxInFlight  int         `json:"max_in_flight,omitempty"`
	LeaseSeconds int         `json:"lease_seconds,omitempty"`
}

type Counts struct {
	Total     int `json:"total"`
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
	Partial   int `json:"partial"`
}

type Run struct {
	ID                string            `json:"run_id"`
	LibraryID         string            `json:"library_id"`
	Model             string            `json:"model"`
	Destination       string            `json:"destination"`
	Picture           media.PreviewSize `json:"picture"`
	State             string            `json:"state"`
	Generation        int64             `json:"generation"`
	ManifestHash      string            `json:"manifest_hash"`
	TaxonomyVersionID string            `json:"taxonomy_version_id"`
	Components        []Component       `json:"components"`
	BatchSize         int               `json:"batch_size"`
	MaxInFlight       int               `json:"max_in_flight"`
	LeaseSeconds      int               `json:"lease_seconds"`
	Counts            Counts            `json:"counts"`
	CreatedAt         time.Time         `json:"created_at"`
}

type Node struct {
	ID         string   `json:"node_id"`
	Key        string   `json:"key"`
	Label      string   `json:"label"`
	Definition string   `json:"definition"`
	Ancestors  []string `json:"ancestors"`
	Facet      string   `json:"facet"`
}

type Manifest struct {
	Version            string            `json:"version"`
	Hash               string            `json:"hash"`
	TaxonomyVersionID  string            `json:"taxonomy_version_id"`
	Instructions       string            `json:"instructions"`
	Components         []Component       `json:"components"`
	Nodes              []Node            `json:"allowed_nodes"`
	ResultSchema       json.RawMessage   `json:"result_schema"`
	Picture            media.PreviewSize `json:"picture"`
	MaximumInputBytes  int64             `json:"maximum_input_bytes"`
	MaximumBatchBytes  int64             `json:"maximum_batch_bytes"`
	MaximumBatchPixels int64             `json:"maximum_batch_pixels"`
}

type ClaimInput struct {
	RunID             string `json:"run_id"`
	RequestKey        string `json:"request_key"`
	WorkerID          string `json:"worker_id"`
	Limit             int    `json:"limit,omitempty"`
	KnownManifestHash string `json:"known_manifest_hash,omitempty"`
}

type Item struct {
	ID             string    `json:"item_id"`
	AssetID        string    `json:"asset_id"`
	RevisionID     string    `json:"revision_id"`
	InputSHA256    string    `json:"input_sha256"`
	InputBytes     int64     `json:"input_bytes"`
	Width          int       `json:"width"`
	Height         int       `json:"height"`
	LeaseToken     string    `json:"lease_token"`
	LeaseExpiresAt time.Time `json:"lease_expires_at"`
	Attempt        int       `json:"attempt"`
}

type Batch struct {
	ID         string    `json:"batch_id,omitempty"`
	RunID      string    `json:"run_id"`
	Token      string    `json:"batch_token,omitempty"`
	WorkerID   string    `json:"worker_id,omitempty"`
	Items      []Item    `json:"items"`
	LeaseValid bool      `json:"lease_valid"`
	Replay     bool      `json:"replay"`
	Reason     string    `json:"reason,omitempty"`
	Complete   bool      `json:"complete"`
	Manifest   *Manifest `json:"manifest,omitempty"`
}

type BatchInput struct {
	RunID      string `json:"run_id"`
	BatchID    string `json:"batch_id"`
	BatchToken string `json:"batch_token"`
}

type InputRequest struct {
	RunID       string `json:"run_id"`
	BatchID     string `json:"batch_id"`
	ItemID      string `json:"item_id"`
	LeaseToken  string `json:"lease_token"`
	InputSHA256 string `json:"input_sha256"`
}

// InputTicket is the picture that a claim was given.
type InputTicket struct {
	Picture previews.File
}

type Image struct {
	ItemID string `json:"item_id"`
	SHA256 string `json:"sha256"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Data   []byte `json:"-"`
}

type ItemSubmission struct {
	ItemID      string                        `json:"item_id"`
	LeaseToken  string                        `json:"lease_token"`
	InputSHA256 string                        `json:"input_sha256"`
	Components  map[Component]json.RawMessage `json:"components"`
}

type SubmitInput struct {
	RunID      string           `json:"run_id"`
	BatchID    string           `json:"batch_id"`
	BatchToken string           `json:"batch_token"`
	RequestKey string           `json:"request_key"`
	Items      []ItemSubmission `json:"items"`
}

type ComponentResult struct {
	Status string          `json:"status"`
	Source string          `json:"source"`
	Code   string          `json:"code,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

type TagAssertion struct {
	NodeID     string   `json:"node_id"`
	Confidence *float64 `json:"confidence,omitempty"`
	Salience   *float64 `json:"salience,omitempty"`
}

type Proposal struct {
	Label        string `json:"label"`
	ParentNodeID string `json:"parent_node_id,omitempty"`
	Evidence     string `json:"evidence,omitempty"`
}

type TagPayload struct {
	Status     string         `json:"status"`
	Assertions []TagAssertion `json:"assertions"`
	Proposals  []Proposal     `json:"proposals,omitempty"`
}

type CaptionPayload struct {
	Status string `json:"status"`
	Text   string `json:"text"`
}

type OCRPayload struct {
	Status     string   `json:"status"`
	Assessment string   `json:"assessment"`
	Text       string   `json:"text"`
	Languages  []string `json:"languages"`
	Truncated  bool     `json:"truncated"`
}

type Landmark struct {
	Name       string   `json:"name"`
	Context    string   `json:"context"`
	Confidence *float64 `json:"confidence,omitempty"`
}

type LandmarkPayload struct {
	Status     string     `json:"status"`
	Candidates []Landmark `json:"candidates"`
}

type UserTag struct {
	NodeID    string   `json:"node_id"`
	Label     string   `json:"label"`
	Ancestors []string `json:"ancestors"`
	Facet     string   `json:"facet"`
}

type ItemReceipt struct {
	ItemID    string      `json:"item_id"`
	Published []Component `json:"published"`
	Failed    []Component `json:"failed"`
}

type Submission struct {
	ID     string        `json:"submission_id"`
	RunID  string        `json:"run_id"`
	Replay bool          `json:"replay"`
	Items  []ItemReceipt `json:"items"`
}

type ResultsInput struct {
	RunID  string `json:"run_id"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type AssetResult struct {
	ItemID           string                        `json:"item_id"`
	AssetID          string                        `json:"asset_id"`
	RevisionID       string                        `json:"revision_id"`
	Components       map[Component]ComponentResult `json:"components"`
	UserTags         []UserTag                     `json:"user_tags"`
	ReviewGeneration int64                         `json:"review_generation"`
}

type ResultPage struct {
	Items      []AssetResult `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

type SearchInput struct {
	RunID  string `json:"run_id"`
	Query  string `json:"query"`
	Limit  int    `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type SearchHit struct {
	ItemID     string `json:"item_id"`
	AssetID    string `json:"asset_id"`
	RevisionID string `json:"revision_id"`
	Snippet    string `json:"snippet"`
}

type SearchPage struct {
	Hits       []SearchHit `json:"hits"`
	NextCursor string      `json:"next_cursor,omitempty"`
}

type RunCommand struct {
	RunID string `json:"run_id"`
}

type ReviewTarget struct {
	AssetID    string `json:"asset_id"`
	RevisionID string `json:"revision_id"`
}

// ReviewInput replaces the complete human review snapshot. Nil text/landmark
// overrides mean inherit; a present empty value intentionally suppresses output.
// Blocked tag concepts mask machine assertions at that node and descendants.
type ReviewInput struct {
	AssetID              string    `json:"asset_id"`
	RevisionID           string    `json:"revision_id"`
	ExpectedGeneration   int64     `json:"expected_generation"`
	RequestKey           string    `json:"request_key"`
	BlockedNodeIDs       []string  `json:"blocked_node_ids"`
	BlockedLandmarkNames []string  `json:"blocked_landmark_names"`
	CaptionOverride      *string   `json:"caption_override"`
	TextOverride         *string   `json:"text_override"`
	LandmarkOverride     *[]string `json:"landmark_override"`
}

type Review struct {
	Generation int64       `json:"generation"`
	Input      ReviewInput `json:"input"`
}

type Service interface {
	Context(context.Context, Actor) (AccessContext, error)
	ListAssets(context.Context, Actor, AssetListInput) (AssetPage, error)
	CreateRun(context.Context, Actor, CreateRunInput) (Run, error)
	GetRun(context.Context, Actor, string) (Run, error)
	GetManifest(context.Context, Actor, string) (Manifest, error)
	Claim(context.Context, Actor, ClaimInput) (Batch, error)
	Renew(context.Context, Actor, BatchInput) (Batch, error)
	Release(context.Context, Actor, BatchInput) (Batch, error)
	Input(context.Context, Actor, InputRequest) (Image, error)
	Submit(context.Context, Actor, SubmitInput) (Submission, error)
	Results(context.Context, Actor, ResultsInput) (ResultPage, error)
	Search(context.Context, Actor, SearchInput) (SearchPage, error)
	Cancel(context.Context, Actor, RunCommand) (Run, error)
	ReadReview(context.Context, HumanActor, ReviewTarget) (Review, error)
	WriteReview(context.Context, HumanActor, ReviewInput) (Review, error)
}
