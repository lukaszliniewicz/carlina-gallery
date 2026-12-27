//go:build linux

package main

import (
	"bytes"
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestSetupBackupDatabaseChildOrdersStableSnapshotAroundDump(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	destination, err := os.CreateTemp(t.TempDir(), "archive-")
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	var calls []string
	snapshot := setupBackupDatabaseSnapshot{InstallationID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", SchemaVersion: 16,
		MigrationDigest: strings.Repeat("a", 64), CredentialGeneration: 1, ActiveKeyID: document.ActiveKeyID,
		Extensions: []setupapply.BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}}
	dependencies := setupBackupDatabaseDependencies{
		openPool: func(context.Context) (*pgxpool.Pool, error) {
			calls = append(calls, "open")
			return &pgxpool.Pool{}, nil
		},
		closePool: func(*pgxpool.Pool) { calls = append(calls, "close") },
		topology: func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
			calls = append(calls, "topology")
			return database.SetupTopologyReport{Status: database.SetupTopologyStatusPass}
		},
		requireCurrent: func(context.Context, *pgxpool.Pool) error { calls = append(calls, "current"); return nil },
		archiveSnapshot: func(_ context.Context, _ *pgxpool.Pool, file *os.File) (setupBackupDatabaseSnapshot, error) {
			calls = append(calls, "snapshot-archive")
			if _, err := file.Write([]byte("PGDMP")); err != nil {
				return setupBackupDatabaseSnapshot{}, err
			}
			return snapshot, nil
		},
	}
	var stdout bytes.Buffer
	err = runSetupBackupDatabaseWithDependencies(nil, &stdout, func() bool { return true },
		func() (setup.InstallationDocument, bool) { return document, true }, func() bool { return true },
		func() (*os.File, bool) { return destination, true }, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(calls, ","), "open,topology,current,snapshot-archive,topology,current,close"; got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
	if dto, ok := decodeSetupBackupDatabaseDTO(stdout.Bytes()); !ok || dto.SchemaVersion != 16 || dto.InstallationID != snapshot.InstallationID {
		t.Fatalf("DTO = %#v / %t", dto, ok)
	}
}

func TestSetupBackupDatabaseChildRejectsDirectOrDriftedInvocation(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	base := setupBackupDatabaseDependencies{
		openPool: func(context.Context) (*pgxpool.Pool, error) { return &pgxpool.Pool{}, nil }, closePool: func(*pgxpool.Pool) {},
		topology: func(context.Context, *pgxpool.Pool) database.SetupTopologyReport {
			return database.SetupTopologyReport{Status: database.SetupTopologyStatusPass}
		},
		requireCurrent: func(context.Context, *pgxpool.Pool) error { return nil },
		archiveSnapshot: func(context.Context, *pgxpool.Pool, *os.File) (setupBackupDatabaseSnapshot, error) {
			t.Fatal("archive called")
			return setupBackupDatabaseSnapshot{}, nil
		},
	}
	if err := runSetupBackupDatabaseWithDependencies(nil, &bytes.Buffer{}, func() bool { return false },
		func() (setup.InstallationDocument, bool) { return document, true }, func() bool { return true }, func() (*os.File, bool) { return nil, false }, base); err == nil {
		t.Fatal("direct invocation succeeded")
	}
}

func TestSetupBackupPGDumpArgumentsAreFixedAndSnapshotBound(t *testing.T) {
	snapshot := "00000003-0000001B-1"
	want := []string{"--format=custom", "--no-owner", "--no-acl", "--no-comments", "--no-publications", "--no-security-labels",
		"--no-subscriptions", "--no-tablespaces", "--schema=carlina", "--snapshot=" + snapshot, setupDatabaseDSN}
	if got := setupBackupPGDumpArguments(snapshot); !reflect.DeepEqual(got, want) {
		t.Fatalf("pg_dump args = %#v, want %#v", got, want)
	}
	for _, argument := range want {
		if argument == "--no-sync" {
			t.Fatal("backup must not disable archive durability")
		}
	}
}
