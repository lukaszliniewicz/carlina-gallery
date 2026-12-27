//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

func TestStartCreatesAKeyOnlyForAGalleryWithoutOne(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	path := filepath.Join(t.TempDir(), "credential.key")
	cfg := config.Config{DatabaseURL: testdb.URL(t), DatabaseConnect: 5 * time.Second, CredentialKeyFile: path}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := prepareCredentialKey(ctx, cfg, logger); err != nil {
		t.Fatalf("first start: %v", err)
	}
	key, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareCredentialKey(ctx, cfg, logger); err != nil {
		t.Fatalf("second start: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := prepareCredentialKey(ctx, cfg, logger); !errors.Is(err, encryptionkey.ErrMissingKey) {
		t.Fatalf("start without the key file: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a new key was created next to the values of the old one: %v", err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("w", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareCredentialKey(ctx, cfg, logger); !errors.Is(err, encryptionkey.ErrWrongKey) {
		t.Fatalf("start with another key: %v", err)
	}
	if err := os.WriteFile(path, key, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareCredentialKey(ctx, cfg, logger); err != nil {
		t.Fatalf("start with the key from the backup: %v", err)
	}
}

func TestForgetSecretsAsksFirstAndNeedsAStoppedGallery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	databaseURL := testdb.URL(t)
	path := filepath.Join(t.TempDir(), "credential.key")
	if err := os.WriteFile(path, []byte(strings.Repeat("k", 32)), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARLINA_ENVIRONMENT", "test")
	t.Setenv("CARLINA_DATABASE_URL", databaseURL)
	t.Setenv("CARLINA_CREDENTIAL_KEY_FILE", path)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := encryptionkey.Load(ctx, pool, path); err != nil {
		t.Fatal(err)
	}
	assertKnown := func(want bool) {
		t.Helper()
		if known, err := encryptionkey.Known(ctx, pool); err != nil || known != want {
			t.Fatalf("the gallery knows its key: %t, %v, want %t", known, err, want)
		}
	}

	var output bytes.Buffer
	if err := runForgetSecrets(nil, &output, io.Discard); err != nil || !strings.Contains(output.String(), "Nothing has been changed") {
		t.Fatalf("without --yes: %v, %s", err, output.String())
	}
	assertKnown(true)
	// The pool of this test looks like a running gallery.
	if err := runForgetSecrets([]string{"--yes"}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("while the gallery runs: %v", err)
	}
	assertKnown(true)

	// PostgreSQL needs a moment to notice that a connection was closed.
	pool.Reset()
	output.Reset()
	for {
		err := runForgetSecrets([]string{"--yes"}, &output, io.Discard)
		if err == nil {
			break
		}
		if ctx.Err() != nil || !strings.Contains(err.Error(), "still running") {
			t.Fatalf("after the gallery stopped: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(output.String(), "Removed keys of AI services: 0") {
		t.Fatalf("output: %s", output.String())
	}
	assertKnown(false)
}
