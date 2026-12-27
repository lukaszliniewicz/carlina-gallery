package capturetime

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const (
	ResolverVersion                   = "tzif-v1"
	InterpretationScopeEXIFOnlyV1     = "exif-only-v1"
	InterpretationScopeEXIFFilenameV2 = "exif-filename-v2"
	ReprocessJobKind                  = "media.capture_date_reprocess"
	ReprocessJobPriority              = int16(750)
	maximumReprocessBatch             = 250
	reprocessJobMaxAttempts           = int16(5)
)

var (
	ErrAccessDenied = errors.New("capture timezone access is not permitted")
	ErrInvalidInput = errors.New("capture timezone input is invalid")
	ErrGeneration   = errors.New("capture timezone generation does not match")
	ErrPending      = errors.New("capture timezone policy is already pending")
	ErrNoPending    = errors.New("capture timezone policy has no pending run")
)

// Actor carries only already-validated browser session facts. The repository
// rechecks all of them in the mutation transaction; raw CSRF values never
// cross this package boundary or enter persistence.
type Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

// UpdateInput is the exact optimistic policy write. A nil Timezone means an
// explicit unknown policy rather than an omitted field.
type UpdateInput struct {
	Timezone           *string
	ExpectedGeneration int64
}

// Policy is the browser-safe policy revision projection.
type Policy struct {
	Generation          int64   `json:"generation"`
	Timezone            *string `json:"timezone"`
	TZDataVersion       string  `json:"tzdata_version,omitempty"`
	RebuildRequired     bool    `json:"rebuild_required,omitempty"`
	interpretationScope string
}

// Progress intentionally exposes aggregate state only: no fact IDs, job IDs,
// cursor values, or error text are browser data.
type Progress struct {
	Status      string `json:"status"`
	Eligible    int64  `json:"eligible"`
	Completed   int64  `json:"completed"`
	Resolved    int64  `json:"resolved"`
	Ambiguous   int64  `json:"ambiguous"`
	Nonexistent int64  `json:"nonexistent"`
}

// Status is the public capture-timezone policy/status document.
type Status struct {
	Generation int64     `json:"generation"`
	Active     *Policy   `json:"active,omitempty"`
	Pending    *Policy   `json:"pending,omitempty"`
	Progress   *Progress `json:"progress,omitempty"`
}

// TimezoneOptions is the browser-safe fixed timezone authority for one
// authorized library owner. Its zones are canonical members of the active
// resolver only; aliases, TZif bytes, and filesystem paths never leave this
// package.
type TimezoneOptions struct {
	TZDataVersion string   `json:"tzdata_version"`
	Timezones     []string `json:"timezones"`
}

// Service is the closed HTTP-facing policy contract.
type Service interface {
	Options(context.Context, Actor, string) (TimezoneOptions, error)
	Status(context.Context, Actor, string) (Status, error)
	Update(context.Context, Actor, string, UpdateInput) (Status, error)
	Cancel(context.Context, Actor, string) (Status, error)
	Retry(context.Context, Actor, string) (Status, error)
}

// MediaReprocessor is the narrow general-media-lane contract. It owns both
// policy/run/result mutation and the matching terminal-failure transition.
type MediaReprocessor interface {
	ProcessCaptureTimezoneReprocess(context.Context, jobs.Job) (jobs.State, error)
	FailCaptureTimezoneReprocess(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
}

// ActiveFactInput identifies an inspection revision whose immutable candidate
// and EXIF facts have already been appended in the caller transaction. It
// deliberately contains no raw metadata, filename, path, or wall time.
type ActiveFactInput struct {
	RevisionID string
	AssetID    string
	LibraryID  string
}

// ActiveFactPublisher derives every eligible immutable unresolved fact under
// the exact active/pending policy scope while the fact-publication transaction
// remains open.
type ActiveFactPublisher interface {
	// PublishActiveCaptureFact reports whether it appended any derived result.
	// Callers use that exact signal to advance a projection/cursor epoch once
	// per committing batch, without treating a replay as a publication.
	PublishActiveCaptureFact(context.Context, pgx.Tx, ActiveFactInput) (bool, error)
}

type policyStateRow struct {
	generation int64
	activeID   string
	pendingID  string
	pendingRun string
}

type reprocessPayload struct {
	RunID            string `json:"run_id"`
	LibraryID        string `json:"library_id"`
	PolicyRevisionID string `json:"policy_revision_id"`
}

type resultFact struct {
	revisionID string
	assetID    string
	libraryID  string
	source     string
	rule       string
	local      time.Time
}

type resultCounts struct {
	completed   int64
	resolved    int64
	ambiguous   int64
	nonexistent int64
}

func (counts *resultCounts) addStatus(status string) {
	counts.completed++
	switch status {
	case string(StatusResolved):
		counts.resolved++
	case string(StatusAmbiguous):
		counts.ambiguous++
	case string(StatusNonexistent):
		counts.nonexistent++
	}
}

func (counts resultCounts) plus(other resultCounts) resultCounts {
	return resultCounts{
		completed:   counts.completed + other.completed,
		resolved:    counts.resolved + other.resolved,
		ambiguous:   counts.ambiguous + other.ambiguous,
		nonexistent: counts.nonexistent + other.nonexistent,
	}
}

func (counts resultCounts) equal(other resultCounts) bool {
	return counts == other
}
