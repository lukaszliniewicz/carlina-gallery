// Package tags owns versioned library taxonomy snapshots and exact-revision,
// user-authored tag snapshots. It deliberately does not own model suggestions,
// aliases, catalog filtering, or any source metadata projection.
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

// Service is the narrow API-facing core contract.
type Service interface {
	TaxonomyStatus(context.Context, Actor, string) (TaxonomyStatus, error)
	ApplyTaxonomy(context.Context, Actor, TaxonomyInput) (TaxonomyStatus, error)
	UserTagStatus(context.Context, Actor, string) (UserTagStatus, error)
	ApplyUserTags(context.Context, Actor, UserTagInput) (UserTagStatus, error)
}
