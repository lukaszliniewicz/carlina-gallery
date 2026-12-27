package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

type setupBackupArchiverStub struct{}

func (setupBackupArchiverStub) ArchiveDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File) (setupapply.BackupDatabaseFacts, error) {
	return setupapply.BackupDatabaseFacts{}, nil
}

func TestSetupBackupValidatesFlagsBeforeCallback(t *testing.T) {
	called := 0
	dependencies := setupBackupDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		archiver:       setupBackupArchiverStub{},
		backup: func(context.Context, string, setupapply.BackupDatabaseArchiver) (setupapply.BackupResult, error) {
			called++
			return setupapply.BackupResult{}, nil
		},
	}
	for _, args := range [][]string{nil, {"--receipt-file", ""}, {"--receipt-file", "/safe", "trailing"}, {"--receipt-file", "/safe", "--timeout", "0s"}, {"--receipt-file", "/safe", "--receipt-file", "/other"}} {
		var stdout bytes.Buffer
		err := runSetupBackupWithDependencies(args, &stdout, &bytes.Buffer{}, dependencies)
		if !errors.Is(err, setupapply.ErrInvalidInput) || called != 0 || !strings.Contains(stdout.String(), "setup_backup_invalid_input") {
			t.Fatalf("args=%q error/calls/output = %v/%d/%q", args, err, called, stdout.String())
		}
	}
}

func TestSetupBackupWritesClosedSuccessAndPendingJSON(t *testing.T) {
	result := setupapply.BackupResult{BackupID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		Database: setupapply.BackupStageCompleted, Files: setupapply.BackupStageCompleted, Manifest: setupapply.BackupStageCompleted,
		Receipt: setupapply.BackupStageCompleted, Lifecycle: setupapply.BackupStageCompleted}
	dependencies := setupBackupDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		archiver:       setupBackupArchiverStub{},
		backup: func(context.Context, string, setupapply.BackupDatabaseArchiver) (setupapply.BackupResult, error) {
			return result, nil
		},
	}
	var stdout bytes.Buffer
	if err := runSetupBackupWithDependencies([]string{"--receipt-file", "/safe", "--json"}, &stdout, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	var dto setupBackupDTO
	if json.Unmarshal(stdout.Bytes(), &dto) != nil || dto.Status != setupBackupStatusCompleted || dto.BackupID != result.BackupID || dto.Stages == nil {
		t.Fatalf("success DTO = %#v", dto)
	}

	dependencies.backup = func(context.Context, string, setupapply.BackupDatabaseArchiver) (setupapply.BackupResult, error) {
		result.Receipt = setupapply.BackupStageNotApplicable
		result.Lifecycle = setupapply.BackupStageNotApplicable
		return result, setupapply.ErrBackupPending
	}
	stdout.Reset()
	err := runSetupBackupWithDependencies([]string{"--receipt-file", "/safe", "--json"}, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrBackupPending) || strings.Contains(stdout.String(), "/safe") || !strings.Contains(stdout.String(), "setup_backup_pending_recovery") {
		t.Fatalf("pending result = %v / %q", err, stdout.String())
	}
}

func TestSetupBackupRedactsUnexpectedFailureAndStage(t *testing.T) {
	dependencies := setupBackupDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		archiver:       setupBackupArchiverStub{},
		backup: func(context.Context, string, setupapply.BackupDatabaseArchiver) (setupapply.BackupResult, error) {
			return setupapply.BackupResult{}, errors.New("private path /secret")
		},
	}
	var stdout bytes.Buffer
	err := runSetupBackupWithDependencies([]string{"--receipt-file", "/safe", "--json"}, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(stdout.String(), "private") || strings.Contains(stdout.String(), "/secret") {
		t.Fatalf("failure = %v / %q", err, stdout.String())
	}
}
