package search

import (
	"context"
	"time"
)

type CPUMaintenance struct {
	LibraryID    string     `json:"library_id"`
	Generation   int64      `json:"generation"`
	Enabled      bool       `json:"enabled"`
	State        string     `json:"state"`
	Reason       string     `json:"reason,omitempty"`
	SpaceID      string     `json:"space_id,omitempty"`
	CurrentRunID string     `json:"current_run_id,omitempty"`
	NextUpdateAt *time.Time `json:"next_update_at,omitempty"`
}
type SetCPUMaintenanceRequest struct {
	LibraryID, ActorID, FromRunID, RequestID string
	ExpectedGeneration                       int64
	Enabled                                  bool
}
type CPUMaintenanceService interface {
	GetCPUMaintenance(context.Context, string, string) (CPUMaintenance, error)
	SetCPUMaintenance(context.Context, SetCPUMaintenanceRequest) (CPUMaintenance, error)
}
