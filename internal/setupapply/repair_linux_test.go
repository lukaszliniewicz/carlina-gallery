//go:build linux

package setupapply

import (
	"errors"
	"testing"
)

func TestParseRepairServiceObservation(t *testing.T) {
	for _, test := range []struct {
		name    string
		output  string
		healthy bool
		wantErr error
	}{
		{name: "healthy", output: "ActiveState=active\nLoadState=loaded\nUnitFileState=enabled\n", healthy: true},
		{name: "inactive", output: "LoadState=loaded\nUnitFileState=enabled\nActiveState=inactive\n"},
		{name: "disabled", output: "LoadState=loaded\nUnitFileState=disabled\nActiveState=active\n"},
		{name: "not found", output: "LoadState=not-found\nUnitFileState=\nActiveState=inactive\n"},
		{name: "missing", output: "LoadState=loaded\nActiveState=active\n", wantErr: ErrUnavailable},
		{name: "duplicate", output: "LoadState=loaded\nLoadState=loaded\nUnitFileState=enabled\nActiveState=active\n", wantErr: ErrUnavailable},
		{name: "unknown", output: "LoadState=loaded\nUnitFileState=enabled\nPrivate=value\n", wantErr: ErrUnavailable},
		{name: "no newline", output: "LoadState=loaded\nUnitFileState=enabled\nActiveState=active", wantErr: ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			healthy, err := parseRepairServiceObservation([]byte(test.output))
			if healthy != test.healthy || !errors.Is(err, test.wantErr) {
				t.Fatalf("observation = %t/%v, want %t/%v", healthy, err, test.healthy, test.wantErr)
			}
		})
	}
}

func TestRepairRuntimeStatusIsClosed(t *testing.T) {
	unchanged := RuntimeFilesResult{Environment: RuntimeStatusUnchanged, APIUnit: RuntimeStatusUnchanged,
		SourceWorkerUnit: RuntimeStatusUnchanged, MediaWorkerUnit: RuntimeStatusUnchanged, CredentialUnit: RuntimeStatusUnchanged}
	if status, err := repairRuntimeStatus(unchanged); err != nil || status != RepairStageUnchanged {
		t.Fatalf("unchanged runtime status = %q/%v", status, err)
	}
	changed := unchanged
	changed.SourceWorkerUnit = RuntimeStatusUpdated
	if status, err := repairRuntimeStatus(changed); err != nil || status != RepairStageCompleted {
		t.Fatalf("changed runtime status = %q/%v", status, err)
	}
	changed.SourceWorkerUnit = "private"
	if status, err := repairRuntimeStatus(changed); !errors.Is(err, ErrUnavailable) || status != RepairStageNotApplicable {
		t.Fatalf("unknown runtime status = %q/%v", status, err)
	}
}
