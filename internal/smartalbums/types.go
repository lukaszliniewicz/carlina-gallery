// Package smartalbums owns library-scoped, append-only collaborative smart
// album definitions. It stores typed predicates only; catalog execution and
// browser/API projections are deliberately separate seams.
package smartalbums

import (
	"context"
	"errors"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
)

var (
	ErrAccessDenied   = errors.New("smart album access is not permitted")
	ErrNotFound       = errors.New("smart album target was not found")
	ErrInvalidInput   = errors.New("smart album input is invalid")
	ErrGeneration     = errors.New("smart album generation does not match")
	ErrReplayConflict = errors.New("smart album idempotency replay conflicts")
	ErrCursor         = errors.New("smart album cursor is invalid or stale")
)

// Actor is the full session witness retained in audit provenance but never
// returned by this package.
type Actor struct{ UserID, SessionID, CSRFHash, RequestID string }

type Operation string

const (
	Create            Operation = "create"
	Rename            Operation = "rename"
	UpdateExpression  Operation = "update_expression"
	Archive           Operation = "archive"
	Reactivate        Operation = "reactivate"
	RestoreExpression Operation = "restore_expression"
)

type Sort string

const (
	SortCaptureNewest     Sort = "capture_newest"
	SortCaptureOldest     Sort = "capture_oldest"
	SortImportNewest      Sort = "import_newest"
	SortImportOldest      Sort = "import_oldest"
	SortFilenameAscending Sort = "filename_ascending"
)

// Expression v1 is deliberately a narrow typed catalog vocabulary. Absence
// of preference, source/path, location and cursor fields is intentional.
type Expression struct {
	FilenameTerms    []string   `json:"filename_terms,omitempty"`
	CaptureAfter     *time.Time `json:"capture_after,omitempty"`
	CaptureBefore    *time.Time `json:"capture_before,omitempty"`
	ExactTagNodeIDs  []string   `json:"exact_tag_node_ids,omitempty"`
	TagBranchNodeIDs []string   `json:"tag_branch_node_ids,omitempty"`
	StaticAlbumID    string     `json:"static_album_id,omitempty"`
	Sort             Sort       `json:"sort"`
}

type Input struct {
	LibraryID          string     `json:"library_id,omitempty"`
	SmartAlbumID       string     `json:"smart_album_id,omitempty"`
	ExpectedGeneration int64      `json:"expected_generation"`
	Operation          Operation  `json:"operation"`
	Name               string     `json:"name,omitempty"`
	Expression         Expression `json:"expression"`
	RestoreRevisionID  string     `json:"restore_revision_id,omitempty"`
	IdempotencyKey     string     `json:"idempotency_key"`
}

type SmartAlbum struct {
	ID             string     `json:"id"`
	LibraryID      string     `json:"library_id"`
	Name           string     `json:"name"`
	Archived       bool       `json:"archived,omitempty"`
	Generation     int64      `json:"generation"`
	HeadRevisionID string     `json:"head_revision_id"`
	Expression     Expression `json:"expression"`
	CreatedAt      time.Time  `json:"created_at"`
}

type History struct {
	RevisionID string     `json:"revision_id"`
	Generation int64      `json:"generation"`
	Operation  Operation  `json:"operation"`
	Name       string     `json:"name"`
	Archived   bool       `json:"archived,omitempty"`
	Expression Expression `json:"expression"`
	CreatedAt  time.Time  `json:"created_at"`
	CreatedBy  string     `json:"created_by"`
}

type Status struct {
	Album             SmartAlbum `json:"album"`
	LibraryGeneration int64      `json:"library_generation"`
	History           []History  `json:"history"`
	Replayed          bool       `json:"replayed,omitempty"`
}

type Page struct {
	Albums            []SmartAlbum `json:"albums"`
	LibraryGeneration int64        `json:"library_generation"`
	NextCursor        string       `json:"next_cursor,omitempty"`
}

// ItemPage is intentionally an opt-in projection. It exposes the existing
// safe Timeline item shape; it never makes a smart expression or source path
// into a browser-specific projection contract.
type ItemPage struct {
	Album      SmartAlbum             `json:"album"`
	Items      []catalog.TimelineItem `json:"items"`
	NextCursor string                 `json:"next_cursor,omitempty"`
}

type Service interface {
	List(context.Context, Actor, string, string, int) (Page, error)
	Status(context.Context, Actor, string) (Status, error)
	Apply(context.Context, Actor, Input) (Status, error)
}

type ItemService interface {
	Items(context.Context, Actor, string, string, int) (ItemPage, error)
}
