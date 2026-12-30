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
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

var (
	ErrInvalidInput = errors.New("source input is invalid")
	ErrForbidden    = errors.New("source operation is forbidden")
	ErrNotFound     = errors.New("source record was not found")
	ErrConflict     = errors.New("source state conflicts with the requested operation")
	ErrRemote       = errors.New("external source is unavailable")
	ErrChanged      = errors.New("source object changed since discovery")
	ErrTooLarge     = errors.New("source object exceeds the configured byte limit")
	ErrInvalidRange = errors.New("source byte range is not satisfiable")
	// ErrDirectoryBrowseCursor is deliberately shared by expired, evicted,
	// mismatched, and malformed folder-picker cursors.  Callers must not be
	// able to distinguish cache state or authorization details.
	ErrDirectoryBrowseCursor   = errors.New("source directory browse cursor is invalid or stale")
	ErrDirectoryBrowseTooLarge = errors.New("source directory browse result exceeds the configured cache limit")
	ErrStillBusy               = errors.New("source is still busy")
	ErrTrashNotEmpty           = errors.New("the trash of the source is not empty")
	ErrNotTheSame              = errors.New("the folder does not hold the same files")
	ErrNothingToCompare        = errors.New("the source knows no file to compare")
)

// UnusableNamesError says how many active files have names that a local folder
// cannot keep. It deliberately contains no names or paths.
type UnusableNamesError struct {
	Files int
}

func (err *UnusableNamesError) Error() string {
	return fmt.Sprintf("%d files have names that cannot be used on this server", err.Files)
}

// ChangeOverInput names the folder on this server from which a Nextcloud source
// is read from now on.
type ChangeOverInput struct {
	RootID string `json:"root_id"`
	Path   string `json:"path"`
}

// DiskCopyInput names the folder on this server with the same files as a Nextcloud
// source. OnlyLook asks what the comparison found without saving anything.
type DiskCopyInput struct {
	RootID   string `json:"root_id"`
	Path     string `json:"path"`
	OnlyLook bool   `json:"only_look"`
}

// ChangeOverLook is what the comparison of a Nextcloud folder with a folder on
// this server found. LookedAt is the number of files that were compared.
type ChangeOverLook struct {
	LookedAt  int `json:"looked_at"`
	Same      int `json:"same"`
	Missing   int `json:"missing"`
	Different int `json:"different"`
}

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
	ID                   string `json:"id"`
	SourceBindingID      string `json:"source_binding_id"`
	Kind                 string `json:"kind"`
	ConnectorAccountID   string `json:"connector_account_id,omitempty"`
	ConnectorDisplayName string `json:"connector_display_name,omitempty"`
	ConnectorLoginName   string `json:"connector_login_name,omitempty"`
	LibraryID            string `json:"library_id"`
	LibraryKey           string `json:"library_key"`
	LibraryName          string `json:"library_name"`
	// RootPath is the chosen folder: from the top of the Nextcloud account, or from
	// the folder that the operator offers, whose name is RootLabel.
	RootPath      string `json:"root_path,omitempty"`
	RootReference string `json:"root_reference,omitempty"`
	RootLabel     string `json:"root_label,omitempty"`
	State         string `json:"state"`
	// MayChange is true for a folder on this server that the gallery may upload into
	// and whose photos it may move to the trash.
	MayChange bool `json:"may_change"`
	// AlsoIn has the names of other libraries with this folder, a part of it or one
	// around it. Only somebody who decides about MayChange sees them.
	AlsoIn []string `json:"also_in,omitempty"`
	// NextcloudFolder is there if Nextcloud shows the same folder and hears of changes.
	// Only somebody who decides about MayChange sees it.
	NextcloudFolder *NextcloudFolder `json:"nextcloud_folder,omitempty"`
	// DiskCopy is there if this Nextcloud source reads the same files from a folder
	// on this server. Only somebody who may change it sees it.
	DiskCopy          *DiskCopy `json:"disk_copy,omitempty"`
	Revision          int64     `json:"revision"`
	AuthorityRevision int64     `json:"authority_revision"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	Status            Status    `json:"status"`
	// Yours is true for the person who added the source. Only they see names of
	// files that were left out or failed.
	Yours bool `json:"yours"`

	createdBy string
}

// DiskCopy says which folder on this server holds the same files as a Nextcloud
// source. RootLabel is the name of the configured root, never its host path.
type DiskCopy struct {
	RootLabel string `json:"root_label"`
	Path      string `json:"path"`
}

// NextcloudFolder says which folder of a Nextcloud account shows the same files as
// a folder on this server, and how telling it went the last time.
type NextcloudFolder struct {
	ConnectorAccountID string     `json:"connector_account_id"`
	Account            string     `json:"account"`
	Path               string     `json:"path"`
	WorkedAt           *time.Time `json:"worked_at,omitempty"`
	Problem            string     `json:"problem,omitempty"`
}

// Why a Nextcloud folder was not linked to a folder on this server.
const (
	NextcloudFolderNotTheSame       = "not_the_same"
	NextcloudFolderNothingToCompare = "nothing_to_compare"
	NextcloudFolderMayNotChange     = "may_not_change"
)

// Grant is kept as an alias for existing DAV callers. Its ID is also the
// binding ID for DAV, while local callers should use Binding terminology.
type Grant = Binding

type CreateGrantInput struct {
	ConnectorAccountID string `json:"connector_account_id"`
	LibraryID          string `json:"library_id"`
	RootPath           string `json:"root_path"`
	Kind               string `json:"kind,omitempty"`
	RootID             string `json:"root_id,omitempty"`
	// Selection says what of the new folder comes in. Without it, everything does.
	Selection *SelectionDefinition `json:"selection,omitempty"`
}

type CreateGrantResult struct {
	Grant   Grant `json:"grant"`
	Created bool  `json:"created"`
}

type CreateLocalBindingInput struct {
	LibraryID string `json:"library_id"`
	RootID    string `json:"root_id"`
	RootPath  string `json:"root_path"`
	// Selection says what of the new folder comes in. Without it, everything does.
	Selection *SelectionDefinition `json:"selection,omitempty"`
	// folderIdentity is what the folder was when it was chosen.
	folderIdentity string
}

type CreateBindingResult struct {
	Binding Binding `json:"binding"`
	Created bool    `json:"created"`
}

const (
	maximumPreviewSelectionSamples = 256
)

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

// SelectionEvaluation counts what rules do with the files of a source.
type SelectionEvaluation struct {
	Included    int `json:"included"`
	Excluded    int `json:"excluded"`
	Changed     int `json:"changed"`
	Hidden      int `json:"hidden"`
	Reactivated int `json:"reactivated"`
	Evaluated   int `json:"evaluated"`
}

type PreviewSelectionResult struct {
	PolicyID        string              `json:"policy_id,omitempty"`
	Definition      SelectionDefinition `json:"definition"`
	Digest          string              `json:"digest"`
	CallerDecisions []SelectionDecision `json:"caller_decisions"`
	SelectionEffect
}

type SelectionActivationResult struct {
	State            SelectionState           `json:"state"`
	Activated        bool                     `json:"activated"`
	PreviousPolicyID string                   `json:"previous_policy_id,omitempty"`
	Evaluation       SelectionEvaluation      `json:"evaluation"`
	Activation       *SelectionActivationWork `json:"activation,omitempty"`
}

// OriginalRequest is a GET or HEAD request for an original or a part of it.
type OriginalRequest struct {
	Method string
	Range  string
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

// Materialization is the import of one version of a file.
type Materialization struct {
	ID              string
	AssetID         string
	State           string
	RevisionID      string
	InspectionJobID string
	InspectionState string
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
	// Version is carlina.source_objects.version of the opened file.
	Version string
	// ETag is what the file had when it was opened, or could not be opened.
	ETag  string
	Bytes int64
	// Publication has to be published before anything that was read from Body is
	// stored. Local sources carry its zero value.
	Publication NextcloudPublication
	Body        io.ReadCloser
}

// NextcloudPublication belongs to something that was read from Nextcloud or
// written to it. Whoever stores the result calls Publish as the first statement
// of the transaction. It fails when another server has been saved meanwhile.
// The zero value, which local sources use, always fails.
type NextcloudPublication struct{ binding nextcloudBinding }

func (publication NextcloudPublication) Valid() bool { return publication.binding != nil }

func (publication NextcloudPublication) Publish(ctx context.Context, transaction pgx.Tx) error {
	if publication.binding == nil {
		return ErrRemote
	}
	if err := publication.binding.Publish(ctx, transaction); err != nil {
		return fmt.Errorf("%w: %w", ErrRemote, err)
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

// UploadDestination is a source to which somebody can add photos: a folder of their own
// Nextcloud account, or one on this server that the gallery may change.
type UploadDestination struct {
	LibraryID   string
	LibraryName string
	// The chosen folder. Both are empty before the first scan.
	FolderID   string
	FolderName string
}

// UploadTargetInput is the untrusted, root-relative location chosen
// by a browser upload. RelativeChild is a directory below the already-bound
// source root; Filename is exactly one child name.
type UploadTargetInput struct {
	DestinationID string
	RelativeChild string
	Filename      string
}

// UploadTarget is an internal upload boundary value. It may be
// passed between Carlina packages but must never be serialized to the browser:
// FinalPath and ParentPath are paths of the source. Whether the person may still
// upload there, and whether the folder still belongs to the library, is asked again
// before each step.
type UploadTarget struct {
	DestinationID   string `json:"-"`
	SourceBindingID string `json:"-"`
	LibraryID       string `json:"-"`
	RelativeChild   string `json:"-"`
	Filename        string `json:"-"`
	ParentPath      string `json:"-"`
	FinalPath       string `json:"-"`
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
	Publication NextcloudPublication `json:"-"`
}

// UploadReconcileResult has the file that an upload has become, and its import.
type UploadReconcileResult struct {
	// Publication is only there with ErrChanged, to write down that the file is gone.
	Publication     NextcloudPublication `json:"-"`
	SourceObjectID  string               `json:"-"`
	Materialization Materialization      `json:"-"`
}

// NextcloudUploadAuthority is deliberately separate from Service so existing
// source HTTP consumers do not accidentally gain provider upload authority.
// The upload package receives this internal coordinator contract directly.
type NextcloudUploadAuthority interface {
	ListNextcloudUploadDestinations(context.Context, identity.Session) ([]UploadDestination, error)
	UploadFolder(ctx context.Context, session identity.Session, libraryID, folderID string) (UploadTargetInput, error)
	ResolveNextcloudUploadTarget(context.Context, identity.Session, UploadTargetInput) (UploadTarget, error)
	PublishNextcloudUpload(context.Context, identity.Session, UploadTarget, NextcloudUploadPublishRequest) (VerifiedNextcloudUploadObject, error)
	ReconcileUploadedNextcloudObject(context.Context, identity.Session, UploadTarget, VerifiedNextcloudUploadObject, string) (UploadReconcileResult, error)
}

// FolderUploads puts new photos into folders on this server that the gallery may
// change. The upload package keeps the record of each upload.
type FolderUploads interface {
	FolderUploadDestinations(context.Context, identity.Session) ([]UploadDestination, error)
	ResolveFolderUpload(context.Context, identity.Session, UploadTargetInput) (UploadTarget, error)
	// WriteUpload writes a file. It has the name of a part until ready has agreed.
	// ready gets what has been written: its ETag, its length and its SHA-256.
	WriteUpload(ctx context.Context, target UploadTarget, part string, content io.Reader, ready func(etag string, bytes int64, sha256 string) error) error
	// HasUpload finds out whether a file with this ETag is where the upload was to go.
	HasUpload(ctx context.Context, target UploadTarget, etag string) (bool, error)
	// RemovePart deletes what an upload to this path has left behind.
	RemovePart(ctx context.Context, sourceID, finalPath, part string) error
	RecordFolderUpload(ctx context.Context, session identity.Session, target UploadTarget, etag, requestID string) (UploadReconcileResult, error)
}

// Service is the source contract consumed by the same-origin HTTP API.
type Service interface {
	CreateGrant(context.Context, identity.Session, CreateGrantInput, string) (CreateGrantResult, error)
	RevokeGrant(context.Context, identity.Session, string, string) error
	ListBindings(context.Context, identity.Session) ([]Binding, error)
	CreateLocalBinding(context.Context, identity.Session, CreateLocalBindingInput, string) (CreateBindingResult, error)
	ChangeOver(context.Context, identity.Session, string, ChangeOverInput, string) (ChangeOverLook, Binding, error)
	SetDiskCopy(context.Context, identity.Session, string, DiskCopyInput, string) (ChangeOverLook, Binding, error)
	ClearDiskCopy(context.Context, identity.Session, string, string) (Binding, error)
	RevokeBinding(context.Context, identity.Session, string, string) error
	SetMayChange(ctx context.Context, session identity.Session, bindingID string, mayChange bool, requestID string) (Binding, error)
	SetNextcloudFolder(ctx context.Context, session identity.Session, bindingID, connectorAccountID, path, requestID string) (Binding, error)
	ClearNextcloudFolder(ctx context.Context, session identity.Session, bindingID, requestID string) error
	ManagesFiles(ctx context.Context) (bool, error)
	MakeFolder(ctx context.Context, session identity.Session, aboveID, name, requestID string) (FolderChange, error)
	ChangeFolder(ctx context.Context, session identity.Session, folderID, name, aboveID, requestID string) (FolderChange, error)
	TrashFolder(ctx context.Context, session identity.Session, folderID string, confirmed Confirmed, requestID string) (TrashedFolder, error)
	TakeBackFolder(ctx context.Context, session identity.Session, change changelog.Entry, requestID string) error
	ListConfiguredLocalRoots(context.Context, identity.Session) ([]LocalRoot, error)
	BrowseLocalRootDirectory(context.Context, identity.Session, string, string) (BrowseLocalDirectoryResult, error)
	ContinueLocalRootDirectory(context.Context, identity.Session, string, string) (BrowseLocalDirectoryResult, error)
	BrowseNextcloudDirectory(context.Context, identity.Session, string, string) (BrowseNextcloudDirectoryResult, error)
	ContinueNextcloudDirectory(context.Context, identity.Session, string, string) (BrowseNextcloudDirectoryResult, error)
	GetSelection(context.Context, identity.Session, string) (SelectionState, error)
	CreateSelectionPolicy(context.Context, identity.Session, string, CreateSelectionPolicyInput, string) (CreateSelectionPolicyResult, error)
	PreviewSelection(context.Context, identity.Session, string, PreviewSelectionInput) (PreviewSelectionResult, error)
	ActivateSelectionPolicy(context.Context, identity.Session, string, string, string, *int64) (SelectionActivationResult, error)
	LookNow(context.Context, identity.Session, string) error
	RetryFailed(context.Context, identity.Session, string) error
	ListFailed(context.Context, identity.Session, string) ([]FailedPhoto, error)
	OpenOriginal(context.Context, identity.Session, string, string, OriginalRequest) (Original, error)
}
