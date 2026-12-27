// Package source owns authorized external-source grants and their durable,
// resumable discovery inventory.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

var (
	ErrInvalidInput = errors.New("source input is invalid")
	ErrForbidden    = errors.New("source operation is forbidden")
	ErrNotFound     = errors.New("source record was not found")
	ErrConflict     = errors.New("source state conflicts with the requested operation")
	ErrBusy         = errors.New("source scan is already being processed")
	ErrRemote       = errors.New("external source is unavailable")
	ErrChanged      = errors.New("source object changed since discovery")
	ErrTooLarge     = errors.New("source object exceeds the configured byte limit")
	ErrInvalidRange = errors.New("source byte range is not satisfiable")
	// ErrDirectoryBrowseCursor is deliberately shared by expired, evicted,
	// mismatched, and malformed folder-picker cursors.  Callers must not be
	// able to distinguish cache state or authorization details.
	ErrDirectoryBrowseCursor   = errors.New("source directory browse cursor is invalid or stale")
	ErrDirectoryBrowseTooLarge = errors.New("source directory browse result exceeds the configured cache limit")
)

// RangeError carries the discovered object size needed for an RFC 9110
// unsatisfied Content-Range response.
type RangeError struct {
	Size int64
}

func (err RangeError) Error() string {
	return fmt.Sprintf("%s for %d bytes", ErrInvalidRange, err.Size)
}
func (err RangeError) Unwrap() error { return ErrInvalidRange }

// Binding is the provider-neutral runtime source identity. DAV compatibility
// fields remain populated only for nextcloud_dav bindings.
type Binding struct {
	ID                   string    `json:"id"`
	SourceBindingID      string    `json:"source_binding_id"`
	Kind                 string    `json:"kind"`
	ConnectorAccountID   string    `json:"connector_account_id,omitempty"`
	ConnectorDisplayName string    `json:"connector_display_name,omitempty"`
	ConnectorLoginName   string    `json:"connector_login_name,omitempty"`
	LibraryID            string    `json:"library_id"`
	LibraryKey           string    `json:"library_key"`
	LibraryName          string    `json:"library_name"`
	RootPath             string    `json:"root_path,omitempty"`
	RootReference        string    `json:"root_reference,omitempty"`
	RootLabel            string    `json:"root_label,omitempty"`
	State                string    `json:"state"`
	RuntimeAvailable     bool      `json:"runtime_available"`
	Revision             int64     `json:"revision"`
	AuthorityRevision    int64     `json:"authority_revision"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
	NextReconcileAt      time.Time `json:"next_reconcile_at"`
	ReconcileGeneration  int64     `json:"reconcile_generation"`
	ReconcileJobState    string    `json:"reconcile_job_state,omitempty"`
	LatestScan           *Scan     `json:"latest_scan,omitempty"`
}

// Grant is kept as an alias for existing DAV callers. Its ID is also the
// binding ID for DAV, while local callers should use Binding terminology.
type Grant = Binding

type CreateGrantInput struct {
	ConnectorAccountID string `json:"connector_account_id"`
	LibraryID          string `json:"library_id"`
	RootPath           string `json:"root_path"`
	Kind               string `json:"kind,omitempty"`
	RootID             string `json:"root_id,omitempty"`
}

type CreateGrantResult struct {
	Grant   Grant `json:"grant"`
	Created bool  `json:"created"`
}

type CreateLocalBindingInput struct {
	LibraryID                string `json:"library_id"`
	RootID                   string `json:"root_id"`
	RootPath                 string `json:"root_path"`
	RootDirectoryFingerprint string `json:"-"`
}

type CreateBindingResult struct {
	Binding Binding `json:"binding"`
	Created bool    `json:"created"`
}

// SelectionLimits exposes the bounded policy, preview, and synchronous
// activation contract to callers. Large activations use durable bounded batches.
type SelectionLimits struct {
	MaxRules                  int  `json:"max_rules"`
	MaxPreviewSamples         int  `json:"max_preview_samples"`
	MaxPreviewObjects         int  `json:"max_preview_objects"`
	MaxActivationBatchObjects int  `json:"max_activation_batch_objects"`
	AsyncActivation           bool `json:"async_activation"`
	MaxPathSamples            int  `json:"max_path_samples"`
}

const (
	maximumPreviewSelectionSamples = 256
	maximumPreviewSelectionObjects = 10000
	maximumPreviewSelectionPaths   = 256
)

// CurrentSelectionLimits is stable for one server build and documents every
// caller-visible selection bound, including synchronous activation work.
func CurrentSelectionLimits() SelectionLimits {
	return SelectionLimits{
		MaxRules:                  maximumSelectionRules,
		MaxPreviewSamples:         maximumPreviewSelectionSamples,
		MaxPreviewObjects:         maximumPreviewSelectionObjects,
		MaxActivationBatchObjects: selectionActivationPage,
		AsyncActivation:           true,
		MaxPathSamples:            maximumPreviewSelectionPaths,
	}
}

// SelectionPolicyRule is one immutable persisted rule. Ordinal is its
// zero-based evaluation order; the last matching rule wins.
type SelectionPolicyRule struct {
	Ordinal int              `json:"ordinal"`
	Action  SelectionAction  `json:"action"`
	Matcher SelectionMatcher `json:"matcher"`
	Pattern string           `json:"pattern"`
}

// SelectionPolicyVersion is a complete immutable selection definition for one
// source binding. Its digest excludes Name so semantically equivalent creates
// converge even when their display labels differ.
type SelectionPolicyVersion struct {
	ID              string                `json:"id"`
	SourceBindingID string                `json:"source_binding_id"`
	Version         int                   `json:"version"`
	Name            string                `json:"name"`
	DefaultAction   SelectionAction       `json:"default_action"`
	CaseMode        SelectionCaseMode     `json:"case_mode"`
	Digest          string                `json:"digest"`
	Rules           []SelectionPolicyRule `json:"rules"`
	CreatedBy       string                `json:"created_by"`
	CreatedAt       time.Time             `json:"created_at"`
}

// SelectionState is the currently active immutable policy snapshot for a DAV
// grant/binding. Bindings deliberately share their identity with DAV grants.
type SelectionState struct {
	GrantID             string                   `json:"grant_id,omitempty"`
	SourceBindingID     string                   `json:"source_binding_id"`
	State               string                   `json:"state"`
	SelectionGeneration int64                    `json:"selection_generation"`
	ActivePolicy        SelectionPolicyVersion   `json:"active_policy"`
	Policies            []SelectionPolicyVersion `json:"policies"`
	ActivatedAt         time.Time                `json:"activated_at"`
	Activation          *SelectionActivationWork `json:"activation,omitempty"`
}

// CreateSelectionPolicyInput accepts a complete new immutable definition. It
// never mutates a prior version.
type CreateSelectionPolicyInput struct {
	Definition SelectionDefinition `json:"definition"`
}

type CreateSelectionPolicyResult struct {
	Policy  SelectionPolicyVersion `json:"policy"`
	Created bool                   `json:"created"`
}

// PreviewSelectionInput has one unambiguous definition source: exactly one of
// PolicyID (an existing policy in this grant) and Definition (a complete
// unsaved candidate) must be supplied. Samples are root-relative paths; DAV is
// never crawled for caller samples.
type PreviewSelectionInput struct {
	PolicyID   string               `json:"policy_id,omitempty"`
	Definition *SelectionDefinition `json:"definition,omitempty"`
	Samples    []string             `json:"samples,omitempty"`
}

// SelectionPreviewPath is one bounded inventory sample. Path is always the
// canonical root-relative output, never an upstream absolute DAV path.
type SelectionPreviewPath struct {
	SourceObjectID string            `json:"source_object_id,omitempty"`
	Decision       SelectionDecision `json:"decision"`
	PreviousAction SelectionAction   `json:"previous_action,omitempty"`
}

// SelectionEvaluation gives aggregate policy effects over the current source
// inventory. Truncated means more than MaxPreviewObjects were present.
type SelectionEvaluation struct {
	Included    int  `json:"included"`
	Excluded    int  `json:"excluded"`
	Changed     int  `json:"changed"`
	Hidden      int  `json:"hidden"`
	Reactivated int  `json:"reactivated"`
	Evaluated   int  `json:"evaluated"`
	Truncated   bool `json:"truncated"`
}

type PreviewSelectionResult struct {
	PolicyID         string                 `json:"policy_id,omitempty"`
	Definition       SelectionDefinition    `json:"definition"`
	Digest           string                 `json:"digest"`
	CallerDecisions  []SelectionDecision    `json:"caller_decisions"`
	InventorySamples []SelectionPreviewPath `json:"inventory_samples"`
	Evaluation       SelectionEvaluation    `json:"evaluation"`
}

type SelectionActivationResult struct {
	State            SelectionState           `json:"state"`
	Activated        bool                     `json:"activated"`
	PreviousPolicyID string                   `json:"previous_policy_id,omitempty"`
	Evaluation       SelectionEvaluation      `json:"evaluation"`
	Activation       *SelectionActivationWork `json:"activation,omitempty"`
}

type Scan struct {
	ID                   string     `json:"id"`
	GrantID              string     `json:"grant_id,omitempty"`
	SourceBindingID      string     `json:"source_binding_id"`
	State                string     `json:"state"`
	PendingDirectories   int        `json:"pending_directories"`
	DirectoriesProcessed int        `json:"directories_processed"`
	ObjectsSeen          int        `json:"objects_seen"`
	IgnoredSeen          int        `json:"ignored_seen"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	CompletedAt          *time.Time `json:"completed_at,omitempty"`
	FailureCode          string     `json:"failure_code,omitempty"`
}

// StartPreparationInput accepts exactly one completed scan snapshot.  The
// server derives the selection and authority facts; callers cannot supply
// paths, object identities, provider settings, or batch sizes.
type StartPreparationInput struct {
	ScanID string `json:"scan_id"`
}

// Preparation is the safe aggregate progress projection for one bounded
// source-preparation frontier. It deliberately excludes the internal cursor,
// job ID, source-object IDs, paths, and all connector facts.
type Preparation struct {
	ID             string     `json:"id"`
	ScanID         string     `json:"scan_id"`
	State          string     `json:"state"`
	EligibleCount  int64      `json:"eligible_count"`
	ProcessedCount int64      `json:"processed_count"`
	EnqueuedCount  int64      `json:"enqueued_count"`
	ReplayedCount  int64      `json:"replayed_count"`
	SkippedCount   int64      `json:"skipped_count"`
	RunRevision    int64      `json:"run_revision"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	CompletedAt    *time.Time `json:"completed_at,omitempty"`
	FailureCode    string     `json:"failure_code,omitempty"`
}

type PreparationResult struct {
	Preparation Preparation `json:"preparation"`
	Created     bool        `json:"created"`
}

// PreparationStages is an aggregate-only, revision-fenced view of the exact
// observation scope pinned by one preparation. The counters are independent
// evidence facts, not a progress partition: a cached item can also have a
// failed inspection, for example. While ProjectionState is refreshing every
// dynamic counter is zero so callers cannot mistake stale evidence for a
// current result.
type PreparationStages struct {
	Preparation     Preparation `json:"preparation"`
	ProjectionState string      `json:"projection_state"`
	Queued          int64       `json:"queued"`
	Cached          int64       `json:"cached"`
	Inspecting      int64       `json:"inspecting"`
	CatalogueReady  int64       `json:"catalogue_ready"`
	Failed          int64       `json:"failed"`
}

// IntakeActivityState is the deliberately small, library-scoped projection
// used by Timeline while source intake is in flight. It is not a readiness,
// byte, count, or scheduling authority: each value says only what can safely
// be concluded from the caller's current source visibility.
type IntakeActivityState string

const (
	IntakeActivityNoSource                IntakeActivityState = "no_source"
	IntakeActivityDiscovery               IntakeActivityState = "discovery"
	IntakeActivityDiscoveredNotStarted    IntakeActivityState = "discovered_not_started"
	IntakeActivityCaching                 IntakeActivityState = "caching"
	IntakeActivityInspecting              IntakeActivityState = "inspecting"
	IntakeActivityPartialReady            IntakeActivityState = "partial_ready"
	IntakeActivityComplete                IntakeActivityState = "complete"
	IntakeActivityFailed                  IntakeActivityState = "failed"
	IntakeActivityReauthorizationRequired IntakeActivityState = "reauthorization_required"
	IntakeActivityLimited                 IntakeActivityState = "limited"
)

// IntakeActivity contains no source, binding, path, object, count, failure,
// or derivative data. In particular, limited never tells a caller whether a
// collaborator has a DAV source which the caller cannot inspect.
type IntakeActivity struct {
	State IntakeActivityState `json:"state"`
}

// PreparationJob is the closed, non-secret durable source.prepare payload.
// The revision and sequence fence stale worker retries after a successor has
// committed.
type PreparationJob struct {
	PreparationID string `json:"preparation_id"`
	RunRevision   int64  `json:"run_revision"`
	Sequence      int64  `json:"sequence"`
}

// PreparationBatch is returned only to the source worker. It has no source
// object, path, credential, or provider facts.
type PreparationBatch struct {
	State string
}

// ReconcileScheduleResult reports only aggregate scheduler activity. Source
// roots and object paths never leave the repository through this surface.
type ReconcileScheduleResult struct {
	Eligible int `json:"eligible"`
	Created  int `json:"created"`
}

// ScheduledReconcile is the immutable, non-secret payload of one durable
// source.reconcile job. Generation fences superseded schedules for a grant.
type ScheduledReconcile struct {
	SourceBindingID   string `json:"source_binding_id,omitempty"`
	AuthorityRevision int64  `json:"authority_revision,omitempty"`
	// GrantID and GrantRevision are accepted only for pre-13 queued DAV jobs.
	GrantID         string `json:"source_grant_id,omitempty"`
	GrantRevision   int64  `json:"grant_revision,omitempty"`
	Generation      int64  `json:"generation"`
	IntervalSeconds int64  `json:"interval_seconds"`
}

type Object struct {
	ID              string           `json:"id"`
	GrantID         string           `json:"grant_id,omitempty"`
	SourceBindingID string           `json:"source_binding_id"`
	LibraryID       string           `json:"library_id"`
	ExternalID      string           `json:"external_id"`
	IdentityKind    string           `json:"identity_kind"`
	Path            string           `json:"path"`
	Name            string           `json:"name"`
	IsCollection    bool             `json:"is_collection"`
	MediaType       string           `json:"media_type,omitempty"`
	ETag            string           `json:"etag,omitempty"`
	ContentLength   *int64           `json:"content_length,omitempty"`
	ModifiedAt      *time.Time       `json:"modified_at,omitempty"`
	Permissions     string           `json:"permissions,omitempty"`
	OwnerID         string           `json:"owner_id,omitempty"`
	MountType       string           `json:"mount_type,omitempty"`
	Encrypted       *bool            `json:"encrypted,omitempty"`
	State           string           `json:"state"`
	FirstSeenAt     time.Time        `json:"first_seen_at"`
	UpdatedAt       time.Time        `json:"updated_at"`
	Materialization *Materialization `json:"materialization,omitempty"`
}

// OriginalRequest contains the small, sanitized subset of request conditions
// accepted by the source delivery boundary.
type OriginalRequest struct {
	Method  string
	Range   string
	IfRange string
}

// Original is an authorized, scan-pinned upstream response. The API caller
// owns Body and must close it on every path.
type Original struct {
	ObjectID      string
	Name          string
	MediaType     string
	StatusCode    int
	ContentLength int64
	TotalLength   int64
	ContentRange  string
	ETag          string
	ModifiedAt    *time.Time
	Body          io.ReadCloser
}

// Materialization is one immutable source version's durable cache/catalog
// lifecycle. It deliberately excludes source paths and connector credentials.
type Materialization struct {
	ID              string     `json:"id"`
	SourceObjectID  string     `json:"source_object_id"`
	AssetID         string     `json:"asset_id"`
	LibraryID       string     `json:"library_id"`
	JobID           string     `json:"job_id"`
	RequestRevision int64      `json:"request_revision"`
	Bytes           int64      `json:"bytes"`
	MediaType       string     `json:"media_type"`
	State           string     `json:"state"`
	BlobID          string     `json:"blob_id,omitempty"`
	RevisionID      string     `json:"revision_id,omitempty"`
	InspectionJobID string     `json:"inspection_job_id,omitempty"`
	InspectionState string     `json:"inspection_state,omitempty"`
	FailureCode     string     `json:"failure_code,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

type MaterializationResult struct {
	Materialization Materialization `json:"materialization"`
	Created         bool            `json:"created"`
	Requeued        bool            `json:"requeued"`
}

// MaterializationOriginal is an internal-worker stream whose authorization
// and immutable source facts were revalidated against a fenced durable job.
type MaterializationOriginal struct {
	MaterializationID string
	SourceObjectID    string
	AssetID           string
	LibraryID         string
	BackendKey        string
	Name              string
	MediaType         string
	ETag              string
	Bytes             int64
	// SourceModifiedAt is the nullable source-object instant revalidated by the
	// materialization target. It is copied to the immutable revision; a DAV
	// response header must not replace this persisted source fact.
	SourceModifiedAt *time.Time
	// Publication is an opaque server-only capability. The worker must pass it
	// to the source-owned terminal writer before publishing cache/catalog facts
	// derived from this DAV stream. Local sources carry its zero value.
	Publication OriginPublication
	Body        io.ReadCloser
}

// OriginPublication is a server-private authority witness returned only after
// an exact origin-bound remote operation. It intentionally exposes no DAV
// client, origin, policy, credential, or serializable state. A caller-owned
// transaction may use Publish before its ordinary durable locks and writes.
type OriginPublication struct{ binding nextcloudBinding }

func (publication OriginPublication) Valid() bool { return publication.binding != nil }

func (publication OriginPublication) Publish(ctx context.Context, transaction pgx.Tx) error {
	if publication.binding == nil {
		return ErrRemote
	}
	if err := publication.binding.Publish(ctx, transaction); err != nil {
		// A cancelled transaction keeps its cause, so that it can run again.
		if database.IsTransactionConflict(err) {
			return fmt.Errorf("%w: %w", ErrRemote, err)
		}
		return ErrRemote
	}
	return nil
}

// NextcloudDirectory is the deliberately small folder-picker projection of a
// Nextcloud DAV collection. It never exposes DAV metadata, file identifiers,
// or credential-backed account details.
type NextcloudDirectory struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// BrowseNextcloudDirectoryResult is one bounded, depth-one folder-picker
// response. Path is the canonical selected directory; Directories contains
// only its immediate child collections, ordered by canonical path. Cursors
// are opaque process-local capabilities for the same stable listing snapshot.
type BrowseNextcloudDirectoryResult struct {
	Path           string               `json:"path"`
	Directories    []NextcloudDirectory `json:"directories"`
	NextCursor     string               `json:"next_cursor,omitempty"`
	PreviousCursor string               `json:"previous_cursor,omitempty"`
}

// LocalDirectory is the deliberately small folder-picker projection of one
// configured local-root child. It carries neither host metadata nor any local
// filesystem identity.
type LocalDirectory struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// BrowseLocalDirectoryResult is one bounded, current-root-fenced configured
// local-root folder-picker response. Cursors are opaque process-local
// capabilities for a stable directory listing snapshot.
type BrowseLocalDirectoryResult struct {
	Path           string           `json:"path"`
	Directories    []LocalDirectory `json:"directories"`
	NextCursor     string           `json:"next_cursor,omitempty"`
	PreviousCursor string           `json:"previous_cursor,omitempty"`
}

// NextcloudUploadDestination is the deliberately small browser-facing
// projection of one connector-owner-owned Nextcloud source binding. ID is an
// opaque stable capability name; it is never a root path, connector ID, DAV
// URL, or credential reference.
type NextcloudUploadDestination struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	LibraryID   string `json:"library_id"`
	LibraryName string `json:"library_name"`
}

// NextcloudUploadTargetInput is the untrusted, root-relative location chosen
// by a browser upload. RelativeChild is a directory below the already-bound
// source root; Filename is exactly one child name.
type NextcloudUploadTargetInput struct {
	DestinationID string `json:"destination_id"`
	RelativeChild string `json:"relative_child"`
	Filename      string `json:"filename"`
}

// NextcloudUploadTarget is an internal upload boundary value. It may be
// passed between Carlina packages but must never be serialized to the browser:
// FinalPath and ParentPath are provider paths, while the source binding,
// authority, and selection snapshot are revalidated before reconciliation.
type NextcloudUploadTarget struct {
	DestinationID       string `json:"-"`
	SourceBindingID     string `json:"-"`
	LibraryID           string `json:"-"`
	RelativeChild       string `json:"-"`
	Filename            string `json:"-"`
	ParentPath          string `json:"-"`
	FinalPath           string `json:"-"`
	AuthorityRevision   int64  `json:"-"`
	SelectionPolicyID   string `json:"-"`
	SelectionGeneration int64  `json:"-"`
	SelectionDigest     string `json:"-"`
}

// NextcloudUploadPublishMode chooses the closed DAV publishing primitive.
// Chunked v2 is for one persisted, high-entropy upload collection; ordinary
// publishing is for one similarly unique staging child below ParentPath.
type NextcloudUploadPublishMode string

const (
	NextcloudUploadPublishOrdinary  NextcloudUploadPublishMode = "ordinary"
	NextcloudUploadPublishChunkedV2 NextcloudUploadPublishMode = "chunked_v2"
)

// NextcloudUploadPublishRequest carries browser bytes only after the upload
// package has staged and verified them. It cannot carry a DAV URL, root,
// connector ID, login name, or credential. The source coordinator resolves
// and revalidates all of those before it invokes a private DAV publisher.
type NextcloudUploadPublishRequest struct {
	Mode NextcloudUploadPublishMode `json:"-"`
	// Resume permits adoption/finalization only for this durable intent's
	// persisted staging or upload identity. A fresh intent keeps it false so a
	// pre-existing final is always a visible conflict.
	Resume        bool      `json:"-"`
	StagingName   string    `json:"-"`
	StagingSuffix string    `json:"-"`
	UploadID      string    `json:"-"`
	Content       io.Reader `json:"-"`
	Bytes         int64     `json:"-"`
	MediaType     string    `json:"-"`
	SHA256        string    `json:"-"`
	ChunkBytes    int64     `json:"-"`
}

// VerifiedNextcloudUploadObject contains only the exact remote facts obtained
// by Carlina's authenticated upload transport after it has finalized and
// verified the file. It is intentionally an internal trust boundary, not a
// browser request DTO. FileID may be empty only when the DAV server does not
// expose one, in which case the canonical Path is the source identity.
type VerifiedNextcloudUploadObject struct {
	Path        string     `json:"-"`
	FileID      string     `json:"-"`
	ETag        string     `json:"-"`
	Bytes       int64      `json:"-"`
	MediaType   string     `json:"-"`
	ModifiedAt  *time.Time `json:"-"`
	Permissions string     `json:"-"`
	// Publication survives only process-local hand-off to the upload writer.
	// It is deliberately never part of an API or persisted object projection.
	Publication OriginPublication `json:"-"`
}

// NextcloudUploadReconcileResult reports the single source object and normal
// materialization requested by a targeted remote upload observation.
type NextcloudUploadReconcileResult struct {
	SourceObjectID  string          `json:"-"`
	Materialization Materialization `json:"-"`
	Created         bool            `json:"-"`
	Requeued        bool            `json:"-"`
}

// NextcloudUploadAuthority is deliberately separate from Service so existing
// source HTTP consumers do not accidentally gain provider upload authority.
// The upload package receives this internal coordinator contract directly.
type NextcloudUploadAuthority interface {
	ListNextcloudUploadDestinations(context.Context, identity.Session) ([]NextcloudUploadDestination, error)
	ResolveNextcloudUploadTarget(context.Context, identity.Session, NextcloudUploadTargetInput) (NextcloudUploadTarget, error)
	PublishNextcloudUpload(context.Context, identity.Session, NextcloudUploadTarget, NextcloudUploadPublishRequest) (VerifiedNextcloudUploadObject, error)
	ReconcileUploadedNextcloudObject(context.Context, identity.Session, NextcloudUploadTarget, VerifiedNextcloudUploadObject, string) (NextcloudUploadReconcileResult, error)
}

// Service is the source contract consumed by the same-origin HTTP API.
type Service interface {
	ListGrants(context.Context, identity.Session) ([]Grant, error)
	CreateGrant(context.Context, identity.Session, CreateGrantInput, string) (CreateGrantResult, error)
	RevokeGrant(context.Context, identity.Session, string, string) error
	ListBindings(context.Context, identity.Session) ([]Binding, error)
	CreateLocalBinding(context.Context, identity.Session, CreateLocalBindingInput, string) (CreateBindingResult, error)
	RevokeBinding(context.Context, identity.Session, string, string) error
	ListConfiguredLocalRoots(context.Context, identity.Session) ([]LocalRoot, error)
	BrowseLocalRootDirectory(context.Context, identity.Session, string, string) (BrowseLocalDirectoryResult, error)
	ContinueLocalRootDirectory(context.Context, identity.Session, string, string) (BrowseLocalDirectoryResult, error)
	BrowseNextcloudDirectory(context.Context, identity.Session, string, string) (BrowseNextcloudDirectoryResult, error)
	ContinueNextcloudDirectory(context.Context, identity.Session, string, string) (BrowseNextcloudDirectoryResult, error)
	GetSelection(context.Context, identity.Session, string) (SelectionState, error)
	CreateSelectionPolicy(context.Context, identity.Session, string, CreateSelectionPolicyInput, string) (CreateSelectionPolicyResult, error)
	PreviewSelection(context.Context, identity.Session, string, PreviewSelectionInput) (PreviewSelectionResult, error)
	ActivateSelectionPolicy(context.Context, identity.Session, string, string, string) (SelectionActivationResult, error)
	ReconcileBatch(context.Context, identity.Session, string, string) (Scan, error)
	ListObjects(context.Context, identity.Session, string, int) ([]Object, error)
	OpenOriginal(context.Context, identity.Session, string, string, OriginalRequest) (Original, error)
	RequestMaterialization(context.Context, identity.Session, string, string, string) (MaterializationResult, error)
	ListMaterializations(context.Context, identity.Session, string, string, int) ([]Materialization, error)
	StartPreparation(context.Context, identity.Session, string, StartPreparationInput, string) (PreparationResult, error)
	GetLatestPreparation(context.Context, identity.Session, string) (Preparation, error)
	GetPreparation(context.Context, identity.Session, string, string) (Preparation, error)
	GetPreparationStages(context.Context, identity.Session, string, string) (PreparationStages, error)
	GetIntakeActivity(context.Context, identity.Session) (IntakeActivity, error)
	CancelPreparation(context.Context, identity.Session, string, string, string) (Preparation, error)
	RetryPreparation(context.Context, identity.Session, string, string, string) (Preparation, error)
}
