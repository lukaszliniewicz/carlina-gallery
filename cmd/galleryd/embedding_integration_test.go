//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/aisettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/app"
	"github.com/lukaszliniewicz/carlina-gallery/internal/buildinfo"
	"github.com/lukaszliniewicz/carlina-gallery/internal/config"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
	"github.com/lukaszliniewicz/carlina-gallery/internal/workers"
)

func TestARunningGalleryUsesAProviderThatAnotherProcessConnects(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	directory := t.TempDir()
	for name, contents := range map[string]string{"encryption.key": strings.Repeat("k", 32), "index.html": "carlina"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(directory, "previews", ".staging"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CARLINA_ENVIRONMENT", "test")
	t.Setenv("CARLINA_DATABASE_URL", testdb.URL(t))
	t.Setenv("CARLINA_CREDENTIAL_KEY_FILE", filepath.Join(directory, "encryption.key"))
	t.Setenv("CARLINA_PREVIEW_DIRECTORY", filepath.Join(directory, "previews"))
	t.Setenv("CARLINA_WEB_DIRECTORY", directory)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	dependencies, err := openEmbeddingDependencies(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dependencies.Close)
	fixture, err := testsupport.NewSchema54Fixture(ctx, dependencies.pool, testsupport.Schema54Suffix("provider"))
	if err != nil {
		t.Fatal(err)
	}
	if err := runEmbeddingDoctor(nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "no AI provider is connected") {
		t.Fatalf("doctor without a provider: %v", err)
	}
	// Settings that cannot be read do not keep the gallery from starting.
	if _, err := dependencies.pool.Exec(ctx, `INSERT INTO carlina.settings (topic, value) VALUES ('ai', '{"providers": "broken"}')`); err != nil {
		t.Fatal(err)
	}
	// Nothing that opens photos starts if it would run with all rights of the gallery.
	for name, start := range map[string]func() error{
		"the server": func() error {
			return app.Run(ctx, cfg, buildinfo.New("test", "none", "unknown"), slog.New(slog.NewTextHandler(io.Discard, nil)))
		},
		"the worker for vectors": func() error { return runEmbeddingWorker([]string{"--json"}, io.Discard, io.Discard) },
	} {
		if err := start(); err == nil || !strings.Contains(err.Error(), "carlina-confine was not found") {
			t.Fatalf("%s without carlina-confine: %v", name, err)
		}
	}
	testsupport.ConfineProgram(t)
	stop := startGallery(t, cfg)
	if _, err := dependencies.pool.Exec(ctx, `DELETE FROM carlina.settings WHERE topic = 'ai'`); err != nil {
		t.Fatal(err)
	}

	model := testsupport.EmbeddingModel{Name: "model", Key: "secret-key"}
	server := testsupport.NewEmbeddingServer(t, model)
	provider, err := dependencies.ai.Connect(ctx, settings.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
	}, aisettings.NewProvider{
		Kind: search.ProviderOpenAIMultimodal, Endpoint: server.URL, Credential: "secret-key",
		Model: &aisettings.NewModel{ID: "model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	expect := func(want aisettings.State, problem aisettings.Problem) {
		t.Helper()
		for {
			connected, err := dependencies.ai.Providers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if model := connected[0].Models[0]; model.State == want && model.Problem == problem {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	model.Key = "another"
	server.Load(model)
	expect(aisettings.StateUnavailable, aisettings.ProblemRejectedKey)
	model.Key = "secret-key"
	server.Load(model)
	expect(aisettings.StateReady, "")
	stop()

	var output bytes.Buffer
	if err := runEmbeddingDoctor([]string{"--json"}, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	var report embeddingDoctorReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil || !report.Healthy() || len(report.Spaces) != 1 ||
		report.Spaces[0].ProviderKey != provider.Key || strings.Contains(output.String(), "secret-key") {
		t.Fatalf("doctor report = %s, %v", output.String(), err)
	}
	output.Reset()
	if err := runEmbeddingWorker([]string{"--json"}, &output, io.Discard); err != nil {
		t.Fatal(err)
	}
	var summary workers.EmbeddingSummary
	if err := json.Unmarshal(output.Bytes(), &summary); err != nil || summary != (workers.EmbeddingSummary{}) {
		t.Fatalf("worker without photos = %s, %v", output.String(), err)
	}
}

// startGallery runs the server and returns a function that stops it.
func startGallery(t *testing.T, cfg config.Config) func() {
	t.Helper()
	reservation, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ListenAddress = reservation.Addr().String()
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	cfg.DatabaseMinConns = 0
	cfg.EmbeddingProbeInterval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- app.Run(ctx, cfg, buildinfo.New("test", "none", "unknown"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(cancel)
	client := http.Client{Timeout: 5 * time.Second}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("the server stopped: %v", err)
		default:
		}
		response, err := client.Get("http://" + cfg.ListenAddress + "/api/v1/config/public")
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the server did not start")
		}
	}
	return func() {
		t.Helper()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("stop the server: %v", err)
		}
	}
}
