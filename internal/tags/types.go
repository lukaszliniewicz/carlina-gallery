// Package tags owns the versioned tags of a library. Which photos have them is the
// matter of photochanges and phototags.
package tags

import (
	"context"
	"errors"
	"time"
)

var (
	ErrAccessDenied   = errors.New("taxonomy access is not permitted")
	ErrNotFound       = errors.New("taxonomy target was not found")
	ErrInvalidInput   = errors.New("taxonomy input is invalid")
	ErrGeneration     = errors.New("taxonomy generation does not match")
	ErrReplayConflict = errors.New("taxonomy idempotency replay conflicts")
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

// Service is the narrow API-facing core contract.
type Service interface {
	TaxonomyStatus(context.Context, Actor, string) (TaxonomyStatus, error)
	ApplyTaxonomy(context.Context, Actor, TaxonomyInput) (TaxonomyStatus, error)
}
