// Package photosurfacepreferences owns the durable current-user display
// snapshot shared by Carlina's photo surfaces.
package photosurfacepreferences

import (
	"context"
	"errors"
)

var (
	ErrUnauthenticated = errors.New("photo surface preference authentication is not current")
	ErrInvalidInput    = errors.New("photo surface preference input is invalid")
	ErrGeneration      = errors.New("photo surface preference generation does not match")
)

const (
	LayoutMosaic         Layout        = "mosaic"
	LayoutGrid           Layout        = "grid"
	ThumbnailCompact     ThumbnailSize = "compact"
	ThumbnailComfortable ThumbnailSize = "comfortable"
	ThumbnailSpacious    ThumbnailSize = "spacious"
)

type Layout string
type ThumbnailSize string

// Actor is derived from the current authenticated session by the HTTP layer.
// The repository revalidates every session authority field before reading or
// mutating state; no browser-supplied user or library identifier is accepted.
type Actor struct {
	UserID    string
	SessionID string
	CSRFHash  string
}

// Preferences is the complete browser-safe display snapshot.
type Preferences struct {
	Generation    int64         `json:"generation"`
	Layout        Layout        `json:"layout"`
	ThumbnailSize ThumbnailSize `json:"thumbnail_size"`
	ShowDetails   bool          `json:"show_details"`
}

// Input replaces the complete snapshot using optimistic generation fencing.
type Input struct {
	ExpectedGeneration int64
	Layout             Layout
	ThumbnailSize      ThumbnailSize
	ShowDetails        bool
}

type Service interface {
	PreferenceStatus(context.Context, Actor) (Preferences, error)
	ReplacePreference(context.Context, Actor, Input) (Preferences, error)
}

const (
	defaultLayout        = LayoutMosaic
	defaultThumbnailSize = ThumbnailComfortable
	defaultShowDetails   = true
)

func Defaults() Preferences {
	return Preferences{Layout: defaultLayout, ThumbnailSize: defaultThumbnailSize, ShowDetails: defaultShowDetails}
}

func (input Input) snapshot(generation int64) Preferences {
	return Preferences{Generation: generation, Layout: input.Layout, ThumbnailSize: input.ThumbnailSize, ShowDetails: input.ShowDetails}
}

func sameSnapshot(left Preferences, right Input) bool {
	return left.Layout == right.Layout && left.ThumbnailSize == right.ThumbnailSize && left.ShowDetails == right.ShowDetails
}
