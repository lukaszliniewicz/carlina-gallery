package database

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

func TestMigrationErrorsKeepTheirCausePrivate(t *testing.T) {
	sentinel := errors.New("private migration detail")
	err := &migrationApplyError{version: 58, err: sentinel}
	if !errors.Is(err, sentinel) || strings.Contains(err.Error(), "private") {
		t.Fatalf("message %q, keeps its cause: %t", err, errors.Is(err, sentinel))
	}
}

// Somebody's gallery has been through these steps, so they never change again.
func TestLoadMigrations(t *testing.T) {
	t.Parallel()
	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	released := []Migration{
		{Version: 1, Name: "gallery", Checksum: "5add3156485befedf492c255f5a9944f5403cbf5bd1821875cf880d103ef8694"},
		{Version: 2, Name: "camera_pictures", Checksum: "7efc5f6a04dc116486754c8b8d8cf4db7581018511a1b8e0c848fb094c2ed1e5"},
		{Version: 3, Name: "own_quality", Checksum: "1ae2141701ef0b555d9f64aba0694502d7e1094546250719cec063a3ff86710d"},
		{Version: 4, Name: "full_size_previews", Checksum: "ba21f100bfc99a8c95c7cb92423ab94a405d7e324d2bfc3235b51eea32ef1daa"},
		{Version: 5, Name: "second_look", Checksum: "5e832a1c94ea5b0af65f44351538b0a7e4da1a29352adfc086f98e1d2a02098f"},
		{Version: 6, Name: "captions_from_files", Checksum: "1b7e3f027074b0827fbaff7121510040e0f37e942033986b3fff32d2396c964f"},
	}
	if len(migrations) != len(released) {
		t.Fatalf("there are %d steps, and this test knows %d", len(migrations), len(released))
	}
	for index, want := range released {
		got := migrations[index]
		if got.Version != want.Version || got.Name != want.Name || got.Checksum != want.Checksum {
			t.Errorf("step %d is %q with the checksum %s, want %q with %s", got.Version, got.Name, got.Checksum, want.Name, want.Checksum)
		}
	}
}

func TestLoadMigrationsRejectsInvalidSets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		files   fstest.MapFS
		wantErr string
	}{
		{name: "empty", files: fstest.MapFS{}, wantErr: "no embedded migrations"},
		{
			name: "invalid name",
			files: fstest.MapFS{
				"migrations/not-valid.sql": {Data: []byte("SELECT 1")},
			},
			wantErr: "invalid migration filename",
		},
		{
			name: "gap",
			files: fstest.MapFS{
				"migrations/000002_second.sql": {Data: []byte("SELECT 1")},
			},
			wantErr: "want contiguous version 1",
		},
		{
			name: "empty SQL",
			files: fstest.MapFS{
				"migrations/000001_first.sql": {Data: []byte(" \n")},
			},
			wantErr: "is empty",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := loadMigrations(test.files)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}

func TestPlanMigrations(t *testing.T) {
	t.Parallel()

	available := []Migration{
		{Version: 1, Name: "first", Checksum: "aaa"},
		{Version: 2, Name: "second", Checksum: "bbb"},
	}
	plan, err := PlanMigrations(available, []AppliedMigration{{Version: 1, Name: "first", Checksum: "aaa"}})
	if err != nil {
		t.Fatalf("PlanMigrations() error = %v", err)
	}
	if plan.CurrentVersion != 1 || plan.LatestVersion != 2 || len(plan.Pending) != 1 || plan.Pending[0].Version != 2 {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestPlanMigrationsRejectsDrift(t *testing.T) {
	t.Parallel()

	available := []Migration{{Version: 1, Name: "first", Checksum: "aaa"}}
	tests := []struct {
		name    string
		applied []AppliedMigration
		wantErr string
	}{
		{name: "before the first release", applied: []AppliedMigration{{Version: 1, Name: "installation"}, {Version: 2, Name: "jobs_and_outbox"}}, wantErr: "before the first release"},
		{name: "ahead", applied: []AppliedMigration{{Version: 1}, {Version: 2}}, wantErr: "newer than this binary"},
		{name: "version", applied: []AppliedMigration{{Version: 2, Name: "first", Checksum: "aaa"}}, wantErr: "want 1"},
		{name: "name", applied: []AppliedMigration{{Version: 1, Name: "renamed", Checksum: "aaa"}}, wantErr: "binary expects"},
		{name: "checksum", applied: []AppliedMigration{{Version: 1, Name: "first", Checksum: "changed"}}, wantErr: "checksum differs"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := PlanMigrations(available, test.applied)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}
