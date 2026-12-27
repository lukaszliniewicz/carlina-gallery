// Package tags owns the versioned tags of a library and what people have tagged.
// The tags of a photo stay when its file changes. It does not own the
// suggestions of AI services or the filters of the lists.
package tags

import (
	"context"
	"errors"
	"time"
)

var (
	ErrAccessDenied   = errors.New("taxonomy or user tag access is not permitted")
	ErrNotFound       = errors.New("taxonomy or user tag target was not found")
	ErrInvalidInput   = errors.New("taxonomy or user tag input is invalid")
	ErrGeneration     = errors.New("taxonomy or user tag generation does not match")
	ErrRevision       = errors.New("user tag revision does not match")
	ErrReplayConflict = errors.New("taxonomy or user tag idempotency replay conflicts")
)

// Actor carries only established browser authority. CSRFHash is the stored
// hash, never a raw browser token, and is fenced again transactionally.
type Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
	RequestID string
}

type TaxonomyOperation string

const (
	TaxonomyCreate     TaxonomyOperation = "create"
	TaxonomyRename     TaxonomyOperation = "rename"
	TaxonomyMove       TaxonomyOperation = "move"
	TaxonomyDeprecate  TaxonomyOperation = "deprecate"
	TaxonomyReactivate TaxonomyOperation = "reactivate"
	TaxonomyRestore    TaxonomyOperation = "restore"
)

type TaxonomyInput struct {
	LibraryID          string
	ExpectedGeneration int64
	Operation          TaxonomyOperation
	NodeID             string
	ParentNodeID       string
	Label              string
	RestoreVersionID   string
	IdempotencyKey     string
}

// TaxonomyNode is a browser-safe snapshot node. IDs are stable inside a
// library and never reveal provider paths or metadata.
type TaxonomyNode struct {
	ID          string `json:"id"`
	ParentID    string `json:"parent_id,omitempty"`
	Label       string `json:"label"`
	Slug        string `json:"slug"`
	Cardinality string `json:"cardinality"`
	Deprecated  bool   `json:"deprecated,omitempty"`
}

type TaxonomyHistory struct {
	VersionID  string            `json:"version_id"`
	Generation int64             `json:"generation"`
	Operation  TaxonomyOperation `json:"operation"`
	CreatedAt  time.Time         `json:"created_at"`
	CreatedBy  string            `json:"created_by"`
}

type TaxonomyStatus struct {
	LibraryID  string            `json:"library_id"`
	Generation int64             `json:"generation"`
	VersionID  string            `json:"version_id"`
	Nodes      []TaxonomyNode    `json:"nodes"`
	History    []TaxonomyHistory `json:"history"`
	Replayed   bool              `json:"replayed,omitempty"`
}

type TagOperation string

const (
	TagSet     TagOperation = "set"
	TagRestore TagOperation = "restore"
)

type UserTagInput struct {
	AssetID                    string
	RevisionID                 string
	ExpectedGeneration         int64
	ExpectedTaxonomyGeneration int64
	Operation                  TagOperation
	NodeIDs                    []string
	RestoreRevisionID          string
	IdempotencyKey             string
}

// Tag includes only taxonomy-derived labels, stable identifiers, and the
// safe ancestor chain. It contains no source paths, metadata, or evidence.
type Tag struct {
	NodeID     string         `json:"node_id"`
	Label      string         `json:"label"`
	Slug       string         `json:"slug"`
	Path       string         `json:"path"`
	Ancestors  []TaxonomyNode `json:"ancestors"`
	Deprecated bool           `json:"deprecated,omitempty"`
}

type UserTagHistory struct {
	RevisionID string       `json:"revision_id"`
	Generation int64        `json:"generation"`
	Operation  TagOperation `json:"operation"`
	NodeIDs    []string     `json:"node_ids"`
	CreatedAt  time.Time    `json:"created_at"`
	CreatedBy  string       `json:"created_by"`
}

type UserTagStatus struct {
	AssetID            string           `json:"asset_id"`
	RevisionID         string           `json:"revision_id"`
	LibraryID          string           `json:"library_id"`
	Generation         int64            `json:"generation"`
	TaxonomyGeneration int64            `json:"taxonomy_generation"`
	TaxonomyVersionID  string           `json:"taxonomy_version_id"`
	Tags               []Tag            `json:"tags"`
	History            []UserTagHistory `json:"history"`
	Replayed           bool             `json:"replayed,omitempty"`
}

// FileKeyword is a keyword that other programs wrote into files. It can be used
// in a filter like the ID of a tag.
type FileKeyword struct {
	NodeID string   `json:"node_id"`
	Label  string   `json:"label"`
	Path   []string `json:"path"`
}

// FileKeywordPage holds the first keywords in the order of the alphabet. A
// longer search finds the others.
type FileKeywordPage struct {
	Keywords []FileKeyword `json:"keywords"`
	More     bool          `json:"more"`
}

// Service is the narrow API-facing core contract.
type Service interface {
	FileKeywords(ctx context.Context, actor Actor, libraryID, search string) (FileKeywordPage, error)
	TaxonomyStatus(context.Context, Actor, string) (TaxonomyStatus, error)
	ApplyTaxonomy(context.Context, Actor, TaxonomyInput) (TaxonomyStatus, error)
	UserTagStatus(context.Context, Actor, string) (UserTagStatus, error)
	ApplyUserTags(context.Context, Actor, UserTagInput) (UserTagStatus, error)
}
