package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
	"github.com/lukaszliniewicz/carlina-gallery/internal/runtimeconfig"
	"github.com/lukaszliniewicz/carlina-gallery/internal/search"
	"github.com/lukaszliniewicz/carlina-gallery/internal/settings"
)

func TestEmbeddingProbeLoopObservesActivationsBeforePeriodicHealthTick(t *testing.T) {
	t.Parallel()
	registry, repository, providerCalls := newEmbeddingProbeLoopFixture(t)
	loop := newEmbeddingProbeLoopHarness(t, repository, slog.New(slog.NewTextHandler(io.Discard, nil)))
	snapshot := runtimeconfig.Snapshot{ActivationGeneration: 1, Registry: registry}
	loop.reply(runtimeconfig.Snapshot{}, settings.ErrInactive)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 0, 0)
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 1, 1)
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 1, 1)
	snapshot.ActivationGeneration = 2
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 2, 2)
	loop.reply(snapshot, nil)
	loop.advance(true) // Only now deliver the configured one-hour health tick.
	assertEmbeddingProbeCounts(t, repository, providerCalls, 2, 2)
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 3, 3)
	loop.reply(runtimeconfig.Snapshot{}, settings.ErrInactive)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 3, 3)
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 4, 4)
	repository.mutex.Lock()
	defer repository.mutex.Unlock()
	for index, want := range []int64{1, 2, 2, 2} {
		got := repository.publications[index]
		if got.generation != want || !got.healthy || got.providerDigest != repository.space.ProviderConfigDigest || got.definitionDigest != repository.space.DefinitionDigest {
			t.Fatalf("probe publication %d lost snapshot authority: %+v", index, got)
		}
	}
}

func TestEmbeddingProbeLoopProbesActiveStartupAndFencesStalePublication(t *testing.T) {
	t.Parallel()
	registry, repository, providerCalls := newEmbeddingProbeLoopFixture(t)
	repository.requiredGeneration = 2
	loop := newEmbeddingProbeLoopHarness(t, repository, slog.New(slog.NewTextHandler(io.Discard, nil)))
	snapshot := runtimeconfig.Snapshot{ActivationGeneration: 1, Registry: registry}
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 1, 1)
	repository.mutex.Lock()
	if len(repository.publications) != 0 {
		t.Fatal("stale generation published provider health")
	}
	repository.mutex.Unlock()
	loop.reply(snapshot, nil)
	loop.advance(true)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 1, 1)
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 2, 2)
	snapshot.ActivationGeneration = 2
	loop.reply(snapshot, nil)
	loop.advance(false)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 3, 3)
	repository.mutex.Lock()
	if len(repository.publications) != 1 || repository.publications[0].generation != 2 {
		t.Fatal("fresh generation did not publish after stale rejection")
	}
	repository.mutex.Unlock()
	loop.stop()
}

func TestEmbeddingProbeLoopResolutionFailuresRemainIdleAndPeriodicallyRedacted(t *testing.T) {
	t.Parallel()
	_, repository, providerCalls := newEmbeddingProbeLoopFixture(t)
	var logs bytes.Buffer
	loop := newEmbeddingProbeLoopHarness(t, repository, slog.New(slog.NewTextHandler(&logs, nil)))
	failure := errors.New("protected-resolution-detail")
	loop.reply(runtimeconfig.Snapshot{}, failure)
	loop.advance(false)
	initialLog := logs.String()
	if !strings.Contains(initialLog, "embedding provider health cycle failed") || strings.Contains(initialLog, failure.Error()) {
		t.Fatalf("unsafe resolution failure log: %s", initialLog)
	}
	loop.reply(runtimeconfig.Snapshot{}, failure)
	loop.advance(false)
	if logs.String() != initialLog {
		t.Fatal("authority observation repeated the resolution failure log")
	}
	loop.reply(runtimeconfig.Snapshot{ActivationGeneration: 1}, nil) // Invalid registry must also stay idle.
	loop.advance(false)
	loop.reply(runtimeconfig.Snapshot{}, settings.ErrInactive)
	loop.advance(true)
	assertEmbeddingProbeCounts(t, repository, providerCalls, 0, 0)
	loop.reply(runtimeconfig.Snapshot{}, failure)
	loop.advance(false)
	if strings.Count(logs.String(), "embedding provider health cycle failed") != 2 || strings.Contains(logs.String(), failure.Error()) {
		t.Fatalf("periodic error reporting is missing or unsafe: %s", logs.String())
	}
	assertEmbeddingProbeCounts(t, repository, providerCalls, 0, 0)
	loop.stop()
}

func TestEmbeddingProbeLoopAlreadyCancelledDoesNotResolveOrProbe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resolver := &controlledEmbeddingProbeResolver{requests: make(chan chan embeddingProbeResolution)}
	repository := &fakeEmbeddingProbeRepository{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runEmbeddingProbeLoopTicks(ctx, repository, resolver, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled probe loop did not exit")
	}
	if repository.listCalls != 0 || repository.recordCalls != 0 {
		t.Fatal("cancelled loop touched repository")
	}
}

type embeddingProbePublication struct {
	generation                       int64
	providerDigest, definitionDigest string
	healthy                          bool
}

type controlledEmbeddingProbeRepository struct {
	mutex                  sync.Mutex
	space                  search.Space
	listCalls, recordCalls int
	requiredGeneration     int64
	publications           []embeddingProbePublication
}

func (repository *controlledEmbeddingProbeRepository) ListSpaces(context.Context) ([]search.Space, error) {
	repository.mutex.Lock()
	defer repository.mutex.Unlock()
	repository.listCalls++
	return []search.Space{repository.space}, nil
}

func (repository *controlledEmbeddingProbeRepository) RecordSpaceProbe(_ context.Context, generation int64, _ string, providerDigest, definitionDigest string, healthy bool) error {
	repository.mutex.Lock()
	defer repository.mutex.Unlock()
	repository.recordCalls++
	if generation < repository.requiredGeneration {
		return search.ErrProviderConfigChanged
	}
	repository.publications = append(repository.publications, embeddingProbePublication{generation: generation, providerDigest: providerDigest, definitionDigest: definitionDigest, healthy: healthy})
	return nil
}

func newEmbeddingProbeLoopFixture(t *testing.T) (*providers.Registry, *controlledEmbeddingProbeRepository, *atomic.Int64) {
	t.Helper()
	calls := new(atomic.Int64)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if request.Method != http.MethodGet || request.URL.Path != "/v1/models" {
			http.Error(writer, "unexpected fixture request", http.StatusBadRequest)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(writer, `{"models":[{"id":"probe-test-model","revision":"test-revision","dimension":128}]}`)
	}))
	t.Cleanup(server.Close)
	registry, err := providers.NewRegistryWithCredentials(providers.Manifest{Version: 1, Generation: 1, Providers: []providers.ProviderConfig{{
		Key: "probe-loop", Kind: search.ProviderOpenCLIP, DisplayName: "Probe loop fixture", Endpoint: server.URL,
		Spaces: []providers.SpaceConfig{{Key: "probe-space", Version: 1, DisplayName: "Probe space", ModelID: "probe-test-model", ModelRevision: "test-revision", Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1", Preprocessing: json.RawMessage(`{"size":224}`)}},
	}}}, []providers.ProviderCredential{{ProviderKey: "probe-loop", Kind: search.ProviderOpenCLIP}})
	if err != nil {
		t.Fatal(err)
	}
	_, providerDefinitions, spaces := registry.Definitions()
	space := spaces[0]
	return registry, &controlledEmbeddingProbeRepository{space: search.Space{
		ID: "11111111-1111-4111-8111-111111111111", ProviderKey: space.ProviderKey, ProviderKind: providerDefinitions[0].Kind, ProviderConfigDigest: providerDefinitions[0].ConfigDigest,
		Key: space.Key, Version: space.Version, ModelID: space.ModelID, ModelRevision: space.ModelRevision, Dimension: space.Dimension, NativeDimension: space.NativeDimension,
		AdapterContract: space.AdapterContract, PreprocessingDigest: space.PreprocessingDigest, InputRecipeKey: space.InputRecipeKey, InputFormatKey: space.InputFormatKey, DefinitionDigest: space.DefinitionDigest,
	}}, calls
}

func assertEmbeddingProbeCounts(t *testing.T, repository *controlledEmbeddingProbeRepository, providerCalls *atomic.Int64, wantLists, wantProbes int) {
	t.Helper()
	repository.mutex.Lock()
	defer repository.mutex.Unlock()
	if repository.listCalls != wantLists || repository.recordCalls != wantProbes || providerCalls.Load() != int64(wantProbes) {
		t.Fatalf("probe counts list/record/provider=%d/%d/%d, want %d/%d/%d", repository.listCalls, repository.recordCalls, providerCalls.Load(), wantLists, wantProbes, wantProbes)
	}
}

type embeddingProbeResolution struct {
	snapshot runtimeconfig.Snapshot
	err      error
}
type controlledEmbeddingProbeResolver struct {
	requests chan chan embeddingProbeResolution
}

func (resolver *controlledEmbeddingProbeResolver) Resolve(ctx context.Context) (runtimeconfig.Snapshot, error) {
	reply := make(chan embeddingProbeResolution)
	select {
	case resolver.requests <- reply:
	case <-ctx.Done():
		return runtimeconfig.Snapshot{}, ctx.Err()
	}
	select {
	case result := <-reply:
		return result.snapshot, result.err
	case <-ctx.Done():
		return runtimeconfig.Snapshot{}, ctx.Err()
	}
}

type embeddingProbeLoopHarness struct {
	test              *testing.T
	cancel            context.CancelFunc
	done              chan struct{}
	health, authority chan time.Time
	requests          chan chan embeddingProbeResolution
	pending           chan embeddingProbeResolution
	authorityTime     time.Time
}

func newEmbeddingProbeLoopHarness(t *testing.T, repository embeddingProbeRepository, logger *slog.Logger) *embeddingProbeLoopHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	loop := &embeddingProbeLoopHarness{test: t, cancel: cancel, done: make(chan struct{}), health: make(chan time.Time), authority: make(chan time.Time), requests: make(chan chan embeddingProbeResolution), authorityTime: time.Unix(0, 0)}
	t.Cleanup(loop.stop)
	go func() {
		defer close(loop.done)
		runEmbeddingProbeLoopTicks(ctx, repository, &controlledEmbeddingProbeResolver{requests: loop.requests}, loop.health, loop.authority, logger)
	}()
	loop.receiveResolution()
	return loop
}
func (loop *embeddingProbeLoopHarness) receiveResolution() {
	loop.test.Helper()
	select {
	case loop.pending = <-loop.requests:
	case <-time.After(2 * time.Second):
		loop.test.Fatal("probe loop did not observe runtime authority")
	}
}
func (loop *embeddingProbeLoopHarness) reply(snapshot runtimeconfig.Snapshot, err error) {
	loop.test.Helper()
	select {
	case loop.pending <- embeddingProbeResolution{snapshot: snapshot, err: err}:
	case <-time.After(2 * time.Second):
		loop.test.Fatal("probe loop did not accept runtime snapshot")
	}
}
func (loop *embeddingProbeLoopHarness) advance(periodic bool) {
	loop.test.Helper()
	ticks := loop.authority
	loop.authorityTime = loop.authorityTime.Add(5 * time.Second)
	tickTime := loop.authorityTime
	if periodic {
		ticks = loop.health
		tickTime = time.Unix(0, 0).Add(time.Hour)
	}
	select {
	case ticks <- tickTime:
	case <-time.After(2 * time.Second):
		loop.test.Fatal("previous probe cycle did not finish")
	}
	// The next blocked resolution is a deterministic completion barrier for the
	// preceding cycle, so negative count assertions need no sleeps.
	loop.receiveResolution()
}
func (loop *embeddingProbeLoopHarness) stop() {
	loop.test.Helper()
	loop.cancel()
	select {
	case <-loop.done:
	case <-time.After(2 * time.Second):
		loop.test.Error("probe loop did not exit on cancellation")
	}
}
