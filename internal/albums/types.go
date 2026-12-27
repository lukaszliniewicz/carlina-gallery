// Package albums owns library-scoped, append-only static collaborative albums.
// It intentionally stores logical asset membership only; current revisions and
// source visibility are re-evaluated for every read and mutation.
package albums

import (
	"context"
	"errors"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
)

var (
	ErrAccessDenied   = errors.New("album access is not permitted")
	ErrNotFound       = errors.New("album target was not found")
	ErrInvalidInput   = errors.New("album input is invalid")
	ErrGeneration     = errors.New("album generation does not match")
	ErrRevision       = errors.New("album revision does not match")
	ErrReplayConflict = errors.New("album idempotency replay conflicts")
	ErrCursor         = errors.New("album cursor is invalid or stale")
)

type Actor struct{ UserID, SessionID, CSRFHash, RequestID string }
type Operation string

const (
	Create         Operation = "create"
	Rename         Operation = "rename"
	Archive        Operation = "archive"
	Reactivate     Operation = "reactivate"
	Add            Operation = "add"
	Remove         Operation = "remove"
	SetCover       Operation = "set_cover"
	ClearCover     Operation = "clear_cover"
	SetCaption     Operation = "set_caption"
	ClearCaption   Operation = "clear_caption"
	RestoreCaption Operation = "restore_caption"
	MoveMember     Operation = "move_member"
)

type Input struct {
	LibraryID                 string    `json:"library_id"`
	AlbumID                   string    `json:"album_id,omitempty"`
	AssetID                   string    `json:"asset_id,omitempty"`
	RevisionID                string    `json:"revision_id,omitempty"`
	ExpectedGeneration        int64     `json:"expected_generation"`
	ExpectedCaptionGeneration int64     `json:"expected_caption_generation,omitempty"`
	Operation                 Operation `json:"operation"`
	Name                      string    `json:"name,omitempty"`
	Caption                   string    `json:"caption,omitempty"`
	RestoreCaptionRevisionID  string    `json:"restore_caption_revision_id,omitempty"`
	// BeforeOrdinal names one current, included membership incarnation. Zero
	// means append at the end; the private numeric rank is always computed by
	// the repository and never forms part of a public projection.
	BeforeOrdinal  int64  `json:"before_ordinal,omitempty"`
	IdempotencyKey string `json:"idempotency_key"`
}
type Album struct {
	ID             string `json:"id"`
	LibraryID      string `json:"library_id"`
	Name           string `json:"name"`
	Archived       bool   `json:"archived,omitempty"`
	Generation     int64  `json:"generation"`
	HeadRevisionID string `json:"head_revision_id"`
	NextOrdinal    int64  `json:"next_ordinal"`
	// CoverAssetID is an internal logical identity. The API v2 projection must
	// hydrate a newly-authorized safe TimelineItem instead of serializing it.
	CoverAssetID string                `json:"-"`
	Cover        *catalog.TimelineItem `json:"cover,omitempty"`
	CreatedAt    time.Time             `json:"created_at"`
}
type History struct {
	RevisionID string    `json:"revision_id"`
	Generation int64     `json:"generation"`
	Operation  Operation `json:"operation"`
	Ordinal    int64     `json:"ordinal,omitempty"`
	Name       string    `json:"name"`
	Archived   bool      `json:"archived,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	CreatedBy  string    `json:"created_by"`
}
type Status struct {
	Album             Album     `json:"album"`
	LibraryGeneration int64     `json:"library_generation"`
	History           []History `json:"history"`
	Replayed          bool      `json:"replayed,omitempty"`
}
type AlbumPage struct {
	Albums            []Album `json:"albums"`
	LibraryGeneration int64   `json:"library_generation"`
	NextCursor        string  `json:"next_cursor,omitempty"`
}

// AlbumItem decorates the existing safe TimelineItem projection with the
// album-only ordering identity. It never discloses hidden historical members.
type AlbumItem struct {
	Ordinal int64                `json:"ordinal"`
	Item    catalog.TimelineItem `json:"item"`
	Caption *string              `json:"caption,omitempty"`
}
type ItemPage struct {
	Album      Album       `json:"album"`
	Items      []AlbumItem `json:"items"`
	NextCursor string      `json:"next_cursor,omitempty"`
}
type AssetMembership struct {
	AlbumID    string `json:"album_id"`
	Name       string `json:"name"`
	Archived   bool   `json:"archived,omitempty"`
	Generation int64  `json:"generation"`
	Ordinal    int64  `json:"ordinal"`
}
type Service interface {
	List(context.Context, Actor, string, string, int) (AlbumPage, error)
	Status(context.Context, Actor, string) (Status, error)
	Items(context.Context, Actor, string, string, int) (ItemPage, error)
	Apply(context.Context, Actor, Input) (Status, error)
	AssetMemberships(context.Context, Actor, string) ([]AssetMembership, error)
}

// CoverProjectionService is opt-in so existing v1 album reads retain their
// shape and cost. The API uses it only for its explicitly negotiated v2 view.
type CoverProjectionService interface {
	ListWithCovers(context.Context, Actor, string, string, int) (AlbumPage, error)
	StatusWithCover(context.Context, Actor, string) (Status, error)
}

// CaptionProjectionService is opt-in for the same reason as covers: v1 item
// reads retain their original byte shape and cost. Caption authority is tied
// to one current member incarnation and is rechecked at every projection.
type CaptionProjectionService interface {
	ItemsWithCaptions(context.Context, Actor, string, string, int) (ItemPage, error)
	CaptionStatus(context.Context, Actor, string, string) (MemberCaptionStatus, error)
}

// MemberCaptionStatus names only safe logical identities. Caption revision
// provenance comes from its parent album command, but no session/user IDs,
// observed revision, raw metadata, or source details are public.
type MemberCaptionStatus struct {
	AlbumID           string                 `json:"album_id"`
	AssetID           string                 `json:"asset_id"`
	Generation        int64                  `json:"generation"`
	Caption           *string                `json:"caption,omitempty"`
	CaptionRevisionID string                 `json:"caption_revision_id,omitempty"`
	History           []MemberCaptionHistory `json:"history"`
}
type MemberCaptionHistory struct {
	RevisionID string    `json:"revision_id"`
	Generation int64     `json:"generation"`
	Operation  Operation `json:"operation"`
	Caption    *string   `json:"caption,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	CreatedBy  string    `json:"created_by"`
}
