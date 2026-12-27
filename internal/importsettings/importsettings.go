// Package importsettings keeps the limits for importing that an administrator chose.
package importsettings

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

const topic = "importing"

const (
	// LargestAllowedBytes is the highest value of either size limit.
	LargestAllowedBytes int64 = 1 << 40

	smallestFileBytes    int64 = 1 << 20
	longestRescanMinutes       = 7 * 24 * 60
)

// ErrInvalidLimits means that a limit is out of range.
var ErrInvalidLimits = errors.New("the limits for importing are not valid")

// Limits applies to every way a photo comes in.
type Limits struct {
	LargestFileBytes int64 `json:"largest_file_bytes"`
	// TemporarySpaceBytes bounds the copies of source originals that are on the
	// disk at the same time.
	TemporarySpaceBytes int64 `json:"temporary_space_bytes"`
	RescanMinutes       int   `json:"rescan_minutes"`
}

// Default returns the limits that apply until an administrator saves others.
func Default() Limits {
	return Limits{LargestFileBytes: 2 << 30, TemporarySpaceBytes: 4 << 30, RescanMinutes: 15}
}

// Validate reports whether the limits can be used. The space has to hold at
// least one file of the largest size.
func (limits Limits) Validate() error {
	if limits.LargestFileBytes < smallestFileBytes || limits.LargestFileBytes > LargestAllowedBytes ||
		limits.TemporarySpaceBytes < limits.LargestFileBytes || limits.TemporarySpaceBytes > LargestAllowedBytes ||
		limits.RescanMinutes < 1 || limits.RescanMinutes > longestRescanMinutes {
		return ErrInvalidLimits
	}
	return nil
}

// RescanInterval is the time between two scans of a folder.
func (limits Limits) RescanInterval() time.Duration {
	return time.Duration(limits.RescanMinutes) * time.Minute
}

// Service reads and saves the limits. Whoever needs one reads it when the work
// starts, so that a change applies in all processes without a restart.
type Service struct {
	records *settings.Records
}

func New(records *settings.Records) *Service {
	return &Service{records: records}
}

func (service *Service) Limits(ctx context.Context) (Limits, error) {
	limits := Default()
	err := service.records.Read(ctx, topic, &limits)
	return limits, err
}

func (service *Service) SaveLimits(ctx context.Context, actor settings.Actor, limits Limits) error {
	if err := limits.Validate(); err != nil {
		return err
	}
	return service.records.Write(ctx, actor, topic, limits)
}

// ReadForShare reads the limits as part of a transaction, see
// settings.ReadForShare.
func ReadForShare(ctx context.Context, transaction pgx.Tx) (Limits, error) {
	limits := Default()
	err := settings.ReadForShare(ctx, transaction, topic, &limits)
	return limits, err
}
