//go:build integration

package search

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestEmbeddingManifestGenerationFencesDefinitionSet(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	providerA1 := ProviderDefinition{
		Key: "manifest-a." + suffix, Kind: ProviderOpenCLIP,
		DisplayName:  "Manifest A generation 1 " + suffix,
		ConfigDigest: strings.Repeat("1", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	providerB := ProviderDefinition{
		Key: "manifest-b." + suffix, Kind: ProviderLlamaCPP,
		DisplayName:  "Manifest B " + suffix,
		ConfigDigest: strings.Repeat("2", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceA := SpaceDefinition{
		ProviderKey: providerA1.Key, Key: "manifest-space-a." + suffix, Version: 1,
		DisplayName: "Manifest space A " + suffix, ModelID: "manifest-model-a",
		ModelRevision: "manifest-revision-a", Dimension: 128, NativeDimension: 128,
		AdapterContract: "manifest-test-v1", PreprocessingDigest: strings.Repeat("3", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		DefinitionDigest: hexDigest("manifest-space-a:" + suffix),
	}
	spaceB := SpaceDefinition{
		ProviderKey: providerB.Key, Key: "manifest-space-b." + suffix, Version: 1,
		DisplayName: "Manifest space B " + suffix, ModelID: "manifest-model-b",
		ModelRevision: "manifest-revision-b", Dimension: 128, NativeDimension: 128,
		AdapterContract: "manifest-test-v1", PreprocessingDigest: strings.Repeat("4", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		DefinitionDigest: hexDigest("manifest-space-b:" + suffix),
	}

	generation1 := nextEmbeddingManifestGeneration(t, ctx, pool)
	if spaces, syncErr := repository.SyncDefinitions(ctx, generation1,
		[]ProviderDefinition{providerA1, providerB}, []SpaceDefinition{spaceA, spaceB}); syncErr != nil || len(spaces) != 2 {
		t.Fatalf("SyncDefinitions(generation 1) = %+v, %v", spaces, syncErr)
	}
	providerA2 := providerA1
	providerA2.DisplayName = "Manifest A generation 2 " + suffix
	providerA2.ConfigDigest = strings.Repeat("5", 64)
	generation2 := generation1 + 1
	providers2 := []ProviderDefinition{providerA2, providerB}
	spaces2 := []SpaceDefinition{spaceA, spaceB}
	if spaces, syncErr := repository.SyncDefinitions(ctx, generation2, providers2, spaces2); syncErr != nil || len(spaces) != 2 {
		t.Fatalf("SyncDefinitions(generation 2) = %+v, %v", spaces, syncErr)
	}
	wantDigest2, err := canonicalDefinitionSetDigest(providers2, spaces2)
	if err != nil {
		t.Fatal(err)
	}

	assertDefinitionState := func(wantGeneration int64, wantDigest, wantProviderADigest,
		wantProviderBState, wantSpaceBState string,
	) {
		t.Helper()
		var generation int64
		var digest, providerADigest, providerBState, spaceBState string
		if err := pool.QueryRow(ctx, `
			SELECT installation.embedding_manifest_generation,
				installation.embedding_manifest_digest,
				provider_a.config_digest,
				provider_b.state,
				space_b.state
			FROM carlina.installation AS installation
			JOIN carlina.embedding_provider_profiles AS provider_a
				ON provider_a.provider_key = $1
			JOIN carlina.embedding_provider_profiles AS provider_b
				ON provider_b.provider_key = $2
			JOIN carlina.embedding_spaces AS space_b
				ON space_b.provider_id = provider_b.provider_id
				AND space_b.space_key = $3 AND space_b.version = 1
			WHERE installation.singleton
		`, providerA1.Key, providerB.Key, spaceB.Key).Scan(
			&generation, &digest, &providerADigest, &providerBState, &spaceBState); err != nil {
			t.Fatalf("read embedding definition state: %v", err)
		}
		if generation != wantGeneration || digest != wantDigest || providerADigest != wantProviderADigest ||
			providerBState != wantProviderBState || spaceBState != wantSpaceBState {
			t.Fatalf("definition state = generation %d digest %q provider A %q provider B %q space B %q",
				generation, digest, providerADigest, providerBState, spaceBState)
		}
	}
	assertDefinitionState(generation2, wantDigest2, providerA2.ConfigDigest, "unavailable", "unavailable")

	if _, syncErr := repository.SyncDefinitions(ctx, generation1,
		[]ProviderDefinition{providerA1, providerB}, spaces2); !errors.Is(syncErr, ErrConflict) {
		t.Fatalf("late generation 1 error = %v, want ErrConflict", syncErr)
	}
	assertDefinitionState(generation2, wantDigest2, providerA2.ConfigDigest, "unavailable", "unavailable")

	if spaces, syncErr := repository.SyncDefinitions(ctx, generation2,
		[]ProviderDefinition{providerB, providerA2}, []SpaceDefinition{spaceB, spaceA}); syncErr != nil || len(spaces) != 2 {
		t.Fatalf("reordered idempotent generation 2 = %+v, %v", spaces, syncErr)
	}
	for name, changedProviders := range map[string][]ProviderDefinition{
		"display name": func() []ProviderDefinition {
			changed := append([]ProviderDefinition(nil), providers2...)
			changed[0].DisplayName = "Equivocating display " + suffix
			return changed
		}(),
		"capabilities": func() []ProviderDefinition {
			changed := append([]ProviderDefinition(nil), providers2...)
			changed[0].Capabilities = json.RawMessage(`{"image":false,"text":true}`)
			return changed
		}(),
	} {
		t.Run("same generation changed "+name, func(t *testing.T) {
			if _, syncErr := repository.SyncDefinitions(ctx, generation2, changedProviders, spaces2); !errors.Is(syncErr, ErrConflict) {
				t.Fatalf("SyncDefinitions() error = %v, want ErrConflict", syncErr)
			}
		})
	}
	assertDefinitionState(generation2, wantDigest2, providerA2.ConfigDigest, "unavailable", "unavailable")

	generation3 := generation2 + 1
	if spaces, syncErr := repository.SyncDefinitions(ctx, generation3,
		[]ProviderDefinition{providerA2}, []SpaceDefinition{spaceA}); syncErr != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions(generation 3 removal) = %+v, %v", spaces, syncErr)
	}
	wantDigest3, err := canonicalDefinitionSetDigest([]ProviderDefinition{providerA2}, []SpaceDefinition{spaceA})
	if err != nil {
		t.Fatal(err)
	}
	assertDefinitionState(generation3, wantDigest3, providerA2.ConfigDigest, "disabled", "retired")
	if _, syncErr := repository.SyncDefinitions(ctx, generation2, providers2, spaces2); !errors.Is(syncErr, ErrConflict) {
		t.Fatalf("late generation 2 resurrection error = %v, want ErrConflict", syncErr)
	}
	if _, syncErr := repository.SyncDefinitions(ctx, generation3, providers2, spaces2); !errors.Is(syncErr, ErrConflict) {
		t.Fatalf("same-generation re-add error = %v, want ErrConflict", syncErr)
	}
	assertDefinitionState(generation3, wantDigest3, providerA2.ConfigDigest, "disabled", "retired")

	generation4 := generation3 + 1
	if spaces, syncErr := repository.SyncDefinitions(ctx, generation4, providers2, spaces2); syncErr != nil || len(spaces) != 2 {
		t.Fatalf("SyncDefinitions(generation 4 re-add) = %+v, %v", spaces, syncErr)
	}
	wantDigest4, err := canonicalDefinitionSetDigest(providers2, spaces2)
	if err != nil {
		t.Fatal(err)
	}
	assertDefinitionState(generation4, wantDigest4, providerA2.ConfigDigest, "unavailable", "unavailable")
}

func TestSyncDefinitionsTxReturnsDigestAndMatchesWrapperSpaces(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	provider := ProviderDefinition{
		Key: "tx-sync." + suffix, Kind: ProviderOpenCLIP, DisplayName: "Transaction sync " + suffix,
		ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	space := SpaceDefinition{
		ProviderKey: provider.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Transaction sync space " + suffix, ModelID: "tx-sync-model",
		ModelRevision: "tx-sync-revision", Dimension: 128, NativeDimension: 128,
		AdapterContract: "tx-sync-v1", PreprocessingDigest: strings.Repeat("b", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: hexDigest("tx-sync:" + suffix),
	}
	wantDigest, err := DefinitionSetDigest([]ProviderDefinition{provider}, []SpaceDefinition{space})
	if err != nil {
		t.Fatal(err)
	}
	generation := nextEmbeddingManifestGeneration(t, ctx, pool)
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	result, err := repository.SyncDefinitionsTx(ctx, transaction, generation,
		[]ProviderDefinition{provider}, []SpaceDefinition{space}, nil)
	if err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatal(err)
	}
	if result.DefinitionSetDigest != wantDigest || len(result.ConfiguredSpaceIDs) != 1 ||
		!uuidPattern.MatchString(result.ConfiguredSpaceIDs[0]) {
		_ = transaction.Rollback(ctx)
		t.Fatalf("SyncDefinitionsTx() result = %+v, want digest %q and one UUID", result, wantDigest)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	configured, err := repository.SyncDefinitions(ctx, generation+1,
		[]ProviderDefinition{provider}, []SpaceDefinition{space})
	if err != nil {
		t.Fatal(err)
	}
	if len(configured) != 1 || configured[0].ID != result.ConfiguredSpaceIDs[0] {
		t.Fatalf("SyncDefinitions() spaces = %+v, want configured ID %q", configured, result.ConfiguredSpaceIDs[0])
	}
}

func TestSyncDefinitionsTxHookRunsBetweenInstallationAndProviderLocksAndRollsBack(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	provider := ProviderDefinition{
		Key: "tx-hook." + suffix, Kind: ProviderOpenCLIP, DisplayName: "Transaction hook " + suffix,
		ConfigDigest: strings.Repeat("c", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	space := SpaceDefinition{
		ProviderKey: provider.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Transaction hook space " + suffix, ModelID: "tx-hook-model",
		ModelRevision: "tx-hook-revision", Dimension: 128, NativeDimension: 128,
		AdapterContract: "tx-hook-v1", PreprocessingDigest: strings.Repeat("d", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg", DefinitionDigest: hexDigest("tx-hook:" + suffix),
	}
	initialDigest, err := DefinitionSetDigest([]ProviderDefinition{provider}, []SpaceDefinition{space})
	if err != nil {
		t.Fatal(err)
	}
	generation := nextEmbeddingManifestGeneration(t, ctx, pool)
	if _, err := repository.SyncDefinitions(ctx, generation, []ProviderDefinition{provider}, []SpaceDefinition{space}); err != nil {
		t.Fatal(err)
	}
	duplicateProvider := provider
	duplicateProvider.Key = "tx-hook-duplicate." + suffix
	duplicateProvider.DisplayName = "Transaction hook duplicate " + suffix
	duplicateSpace := space
	duplicateSpace.ProviderKey = duplicateProvider.Key
	duplicateSpace.Key = "duplicate-space." + suffix
	invalidHookCalls := 0
	invalidTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = repository.SyncDefinitionsTx(ctx, invalidTransaction, generation+1,
		[]ProviderDefinition{provider, duplicateProvider}, []SpaceDefinition{space, duplicateSpace},
		func(context.Context, database.Transaction) error {
			invalidHookCalls++
			return nil
		})
	if !errors.Is(err, ErrInvalidInput) || invalidHookCalls != 0 {
		_ = invalidTransaction.Rollback(ctx)
		t.Fatalf("duplicate digest SyncDefinitionsTx() = %v with %d hook calls, want ErrInvalidInput before hook", err, invalidHookCalls)
	}
	if err := invalidTransaction.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	changedProvider := provider
	changedProvider.ConfigDigest = strings.Repeat("e", 64)
	hookError := errors.New("hook failed deliberately")
	fencedHookCalls := 0
	fencedTransaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = repository.SyncDefinitionsTx(ctx, fencedTransaction, generation,
		[]ProviderDefinition{changedProvider}, []SpaceDefinition{space}, func(context.Context, database.Transaction) error {
			fencedHookCalls++
			return nil
		})
	if !errors.Is(err, ErrConflict) || fencedHookCalls != 0 {
		_ = fencedTransaction.Rollback(ctx)
		t.Fatalf("fenced SyncDefinitionsTx() = %v with %d hook calls, want ErrConflict before hook", err, fencedHookCalls)
	}
	if err := fencedTransaction.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	hookCalls := 0
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, err = repository.SyncDefinitionsTx(ctx, transaction, generation+1,
		[]ProviderDefinition{changedProvider}, []SpaceDefinition{space}, func(ctx context.Context, _ database.Transaction) error {
			hookCalls++
			installationProbe, probeErr := pool.Begin(ctx)
			if probeErr != nil {
				return probeErr
			}
			defer func() { _ = installationProbe.Rollback(ctx) }()
			var installationID string
			probeErr = installationProbe.QueryRow(ctx, `
				SELECT installation_id::text FROM carlina.installation WHERE singleton FOR UPDATE NOWAIT
			`).Scan(&installationID)
			var pgError *pgconn.PgError
			if !errors.As(probeErr, &pgError) || pgError.Code != "55P03" {
				return fmt.Errorf("installation lock probe = %v, want lock_not_available", probeErr)
			}

			providerProbe, probeErr := pool.Begin(ctx)
			if probeErr != nil {
				return probeErr
			}
			defer func() { _ = providerProbe.Rollback(ctx) }()
			var providerID string
			if probeErr := providerProbe.QueryRow(ctx, `
				SELECT provider_id::text
				FROM carlina.embedding_provider_profiles
				WHERE provider_key = $1
				FOR UPDATE NOWAIT
			`, provider.Key).Scan(&providerID); probeErr != nil {
				return fmt.Errorf("provider lock probe = %w, want unlocked provider", probeErr)
			}
			return hookError
		})
	if !errors.Is(err, hookError) {
		_ = transaction.Rollback(ctx)
		t.Fatalf("SyncDefinitionsTx() error = %v, want hook error", err)
	}
	if hookCalls != 1 {
		_ = transaction.Rollback(ctx)
		t.Fatalf("hook calls = %d, want 1", hookCalls)
	}
	if err := transaction.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	var storedGeneration int64
	var storedDigest, storedProviderDigest string
	var spaceCount int
	if err := pool.QueryRow(ctx, `
		SELECT installation.embedding_manifest_generation,
			installation.embedding_manifest_digest,
			provider.config_digest,
			(SELECT count(*) FROM carlina.embedding_spaces AS space WHERE space.provider_id = provider.provider_id)
		FROM carlina.installation AS installation
		JOIN carlina.embedding_provider_profiles AS provider ON provider.provider_key = $1
		WHERE installation.singleton
	`, provider.Key).Scan(&storedGeneration, &storedDigest, &storedProviderDigest, &spaceCount); err != nil {
		t.Fatal(err)
	}
	if storedGeneration != generation || storedDigest != initialDigest || storedProviderDigest != provider.ConfigDigest || spaceCount != 1 {
		t.Fatalf("rollback state = generation %d digest %q provider digest %q spaces %d",
			storedGeneration, storedDigest, storedProviderDigest, spaceCount)
	}
}

func TestEmbeddingWaitWakesOnDerivativePublication(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	catalogRepository, err := catalog.New(pool)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, "wait."+suffix)
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool), []ProviderDefinition{{
		Key: "wait." + suffix, Kind: ProviderOpenCLIP, DisplayName: "Wait " + suffix,
		ConfigDigest: strings.Repeat("8", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}}, []SpaceDefinition{{
		ProviderKey: "wait." + suffix, Key: "space." + suffix, Version: 1,
		DisplayName: "Wait space " + suffix, ModelID: "test-model", ModelRevision: "test-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("9", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: hexDigest("wait:" + suffix),
	}})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		strings.Repeat("8", 64), hexDigest("wait:"+suffix), true); err != nil {
		t.Fatal(err)
	}

	derivativeByJob := make(map[string]string, len(fixture.RevisionIDs))
	for index, revisionID := range fixture.RevisionIDs {
		enqueued, err := jobRepository.Enqueue(ctx, jobs.EnqueueRequest{
			Queue: "media", Kind: "media.derivative", Payload: json.RawMessage(`{}`),
			IdempotencyKey: fmt.Sprintf("integration-wait:%s:%d", suffix, index),
		})
		if err != nil {
			t.Fatal(err)
		}
		var derivativeID string
		if err := pool.QueryRow(ctx, `
			UPDATE carlina.derivatives
			SET job_id = $2::uuid, blob_id = NULL, output_width = NULL, output_height = NULL,
				encoder = NULL, encoder_version = NULL, color_profile_sha256 = NULL,
				completed_at = NULL
			WHERE revision_id = $1::uuid
			RETURNING derivative_id::text
		`, revisionID, enqueued.Job.ID).Scan(&derivativeID); err != nil {
			t.Fatal(err)
		}
		derivativeByJob[enqueued.Job.ID] = derivativeID
	}

	waitRun, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, false)
	for _, job := range assetJobs {
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.BeginAsset(ctx, job.CurrentLease(), payload); !errors.Is(err, ErrInputUnavailable) {
			t.Fatalf("BeginAsset(pending derivative) error = %v, want ErrInputUnavailable", err)
		}
		waiting, parked, err := repository.WaitAsset(ctx, job.CurrentLease(), payload)
		if err != nil || !parked || waiting.State != jobs.StateWaiting {
			t.Fatalf("WaitAsset() = %+v, %t, %v", waiting, parked, err)
		}
	}
	// An unchanged dependency wait must not monopolize a reconciliation pass of
	// one run and hide later terminal work.
	_, terminalJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, false)
	for _, job := range terminalJobs {
		if _, err := jobRepository.Fail(ctx, job.CurrentLease(), jobs.Failure{
			Code: "embedding.test_terminal", Message: "fixture terminal embedding work", Retryable: false,
		}); err != nil {
			t.Fatalf("dead-letter terminal embedding fixture: %v", err)
		}
	}
	if count, err := repository.WakeReadyInputs(ctx, 1); err != nil || count != int64(len(terminalJobs)) {
		t.Fatalf("limited terminal reconciliation behind unchanged wait = %d, %v", count, err)
	}

	mediaJob, found, err := jobRepository.Claim(ctx, "media", "integration-media-publisher")
	if err != nil || !found {
		t.Fatalf("claim media derivative = %+v, %t, %v", mediaJob, found, err)
	}
	derivativeID := derivativeByJob[mediaJob.ID]
	if derivativeID == "" {
		t.Fatalf("claimed unknown media job %s", mediaJob.ID)
	}
	target, err := catalogRepository.LoadDerivativeTarget(ctx, mediaJob.CurrentLease(), derivativeID)
	if err != nil {
		t.Fatal(err)
	}
	artifactSHA := hexDigest("published:" + suffix)
	objectKey, err := storage.DerivativeObjectKey(target.LibraryID, target.Format.Key,
		target.Format.Extension, artifactSHA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalogRepository.CompleteDerivative(ctx, mediaJob.CurrentLease(), target, catalog.DerivativeArtifact{
		BackendKey: target.DestinationBackendKey, ObjectKey: objectKey,
		SHA256: artifactSHA, Bytes: 64, MediaType: target.Format.MediaType,
		Width: 32, Height: 24, Encoder: "test", EncoderVersion: "1",
		ProfileSHA256: strings.Repeat("7", 64),
	}); err != nil {
		t.Fatal(err)
	}
	// Schema 55 keeps wakeup bounded and scope-revalidated in the embedding
	// maintenance pass; media publication does not retain an inverse direct
	// callback into Search.
	if count, err := repository.WakeReadyInputs(ctx, 100); err != nil || count != 1 {
		t.Fatalf("published derivative reconciliation = %d, %v", count, err)
	}
	var durableState, itemState string
	if err := pool.QueryRow(ctx, `
		SELECT job.state, item.state
		FROM carlina.embedding_run_items AS item
		JOIN carlina.jobs AS job ON job.job_id = item.job_id
		WHERE item.revision_id = $1::uuid AND item.run_id = $2::uuid
	`, target.RevisionID, waitRun.ID).Scan(&durableState, &itemState); err != nil {
		t.Fatal(err)
	}
	if durableState != "queued" || itemState != "queued" {
		t.Fatalf("published derivative wake states = job %q, item %q", durableState, itemState)
	}
	if count, err := repository.WakeReadyInputs(ctx, 100); err != nil || count != 0 {
		t.Fatalf("reconciliation after transactional wake = %d, %v", count, err)
	}
	wokenEmbedding, found, err := jobRepository.Claim(ctx, Queue, "integration-woken-embedder")
	if err != nil || !found || wokenEmbedding.Kind != JobKindEmbedAsset {
		t.Fatalf("claim woken embedding = %+v, %t, %v", wokenEmbedding, found, err)
	}
	completeEmbeddingJob(t, ctx, repository, fixture, wokenEmbedding)

	failedMediaJob, found, err := jobRepository.Claim(ctx, "media", "integration-media-failer")
	if err != nil || !found {
		t.Fatalf("claim failed media derivative = %+v, %t, %v", failedMediaJob, found, err)
	}
	if _, err := catalogRepository.FailDerivative(ctx, failedMediaJob.CurrentLease(), jobs.Failure{
		Code: "media.test_terminal", Message: "fixture derivative failed permanently", Retryable: false,
	}); err != nil {
		t.Fatalf("fail media derivative dependency: %v", err)
	}
	if count, err := repository.WakeReadyInputs(ctx, 100); err != nil || count != 1 {
		t.Fatalf("terminal derivative reconciliation = %d, %v", count, err)
	}
	waitRun, err = repository.GetRun(ctx, fixture.UserID, waitRun.ID)
	if err != nil || waitRun.State != RunReadyPartial || waitRun.SucceededItems != 1 || waitRun.FailedItems != 1 {
		t.Fatalf("run after terminal derivative dependency = %+v, %v", waitRun, err)
	}

	var failedRevisionID string
	if err := pool.QueryRow(ctx, `
		SELECT revision_id::text FROM carlina.derivatives WHERE job_id = $1::uuid
	`, failedMediaJob.ID).Scan(&failedRevisionID); err != nil {
		t.Fatal(err)
	}
	staleRun, staleJobs := expandEmbeddingRun(t, ctx, repository, jobRepository,
		fixture, spaces[0].ID, false)
	var stalePayload AssetPayload
	for _, embeddingJob := range staleJobs {
		var payload AssetPayload
		if err := json.Unmarshal(embeddingJob.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.RevisionID != failedRevisionID {
			completeEmbeddingJob(t, ctx, repository, fixture, embeddingJob)
			continue
		}
		stalePayload = payload
		if _, err := repository.BeginAsset(ctx, embeddingJob.CurrentLease(), payload); !errors.Is(err, ErrInputUnavailable) {
			t.Fatalf("BeginAsset(stale fixture) error = %v", err)
		}
		if waiting, parked, err := repository.WaitAsset(ctx, embeddingJob.CurrentLease(), payload); err != nil ||
			!parked || waiting.State != jobs.StateWaiting {
			t.Fatalf("WaitAsset(stale fixture) = %+v, %t, %v", waiting, parked, err)
		}
	}
	if stalePayload.AssetID == "" {
		t.Fatal("failed derivative revision had no embedding job")
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.assets SET focal_revision = focal_revision + 1,
			updated_at = clock_timestamp() WHERE asset_id = $1::uuid
	`, stalePayload.AssetID); err != nil {
		t.Fatal(err)
	}
	if count, err := repository.WakeReadyInputs(ctx, 100); err != nil || count != 1 {
		t.Fatalf("focal-stale waiting target reconciliation = %d, %v", count, err)
	}
	staleRun, err = repository.GetRun(ctx, fixture.UserID, staleRun.ID)
	if err != nil || staleRun.State != RunReadyPartial || staleRun.SucceededItems != 1 || staleRun.SkippedItems != 1 {
		t.Fatalf("run after stale waiting target = %+v, %v", staleRun, err)
	}
}

func TestEmbeddingWaitFailsForTerminalDerivativeOperationMembers(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, "operation-wait."+suffix)
	policyID, variantID, definitionDigest := installEmbeddingOperationTestPolicy(t, ctx, pool, fixture, suffix)
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool), []ProviderDefinition{{
		Key: "operation-wait." + suffix, Kind: ProviderOpenCLIP,
		DisplayName: "Operation wait " + suffix, ConfigDigest: strings.Repeat("8", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}}, []SpaceDefinition{{
		ProviderKey: "operation-wait." + suffix, Key: "operation-wait-space." + suffix, Version: 1,
		DisplayName: "Operation wait space " + suffix, ModelID: "test-model", ModelRevision: "test-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("9", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: hexDigest("operation-wait:" + suffix),
	}})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		strings.Repeat("8", 64), hexDigest("operation-wait:"+suffix), true); err != nil {
		t.Fatal(err)
	}
	// Replace the fixture's ready catalogue artifact with the operation-owned
	// pending member below; otherwise BeginAsset correctly consumes the older
	// ready derivative and never exercises terminal operation reconciliation.
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.derivatives
		SET blob_id=NULL, output_width=NULL, output_height=NULL, encoder=NULL,
			encoder_version=NULL, color_profile_sha256=NULL, completed_at=NULL
		WHERE revision_id::text = ANY($1::text[])
	`, fixture.RevisionIDs); err != nil {
		t.Fatal(err)
	}

	terminalStates := []string{"dead", "cancelled"}
	operationJobIDs := make([]string, 0, len(fixture.RevisionIDs))
	for index, revisionID := range fixture.RevisionIDs {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin derivative operation fixture transaction: %v", err)
		}
		defer tx.Rollback(ctx)

		var operationJobID, operationID string
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.jobs (queue, kind, payload, priority)
			VALUES ('media', 'media.derivative_operation', '{}'::jsonb, 700)
			RETURNING job_id::text
		`).Scan(&operationJobID); err != nil {
			t.Fatalf("insert derivative operation fixture job: %v", err)
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO carlina.derivative_operations (
				revision_id, asset_id, library_id, policy_id, policy_version,
				policy_definition_digest, plan_digest, render_contract, source_focal_revision,
				source_blob_id, source_sha256, generation, memory_mib, target_count, job_id,
				derivative_policy_binding_id, derivative_policy_binding_generation
			)
			SELECT revision.revision_id, revision.asset_id, revision.library_id, $2::uuid, 2,
				$3, $4, 'libvips-v1', asset.focal_revision,
				revision.blob_id, revision.sha256, 1, 512, 1, $5::uuid, $6::uuid, $7
			FROM carlina.asset_revisions AS revision
			JOIN carlina.assets AS asset
			  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
			WHERE revision.revision_id = $1::uuid
			RETURNING operation_id::text
		`, revisionID, policyID, definitionDigest, hexDigest("operation-wait-plan:"+suffix+":"+strconv.Itoa(index)),
			operationJobID, fixture.DerivativePolicyBindingID, fixture.DerivativePolicyBindingGeneration).Scan(&operationID); err != nil {
			t.Fatalf("insert derivative operation fixture: %v", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO carlina.derivatives (
				revision_id, asset_id, library_id, variant_id, generation, source_focal_revision,
				operation_id, ordinal, service_level, derivative_policy_binding_id,
				derivative_policy_binding_generation
			)
			SELECT revision.revision_id, revision.asset_id, revision.library_id, $2::uuid, 2,
				asset.focal_revision, $3::uuid, 0, 'immediate_catalogue', $4::uuid, $5
			FROM carlina.asset_revisions AS revision
			JOIN carlina.assets AS asset
			  ON asset.asset_id = revision.asset_id AND asset.library_id = revision.library_id
			WHERE revision.revision_id = $1::uuid
		`, revisionID, variantID, operationID, fixture.DerivativePolicyBindingID,
			fixture.DerivativePolicyBindingGeneration); err != nil {
			t.Fatalf("insert derivative operation member fixture: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit derivative operation fixture transaction: %v", err)
		}
		operationJobIDs = append(operationJobIDs, operationJobID)
	}

	run, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, false)
	for _, job := range assetJobs {
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.BeginAsset(ctx, job.CurrentLease(), payload); !errors.Is(err, ErrInputUnavailable) {
			t.Fatalf("BeginAsset(grouped derivative) error = %v, want ErrInputUnavailable", err)
		}
		waiting, parked, err := repository.WaitAsset(ctx, job.CurrentLease(), payload)
		if err != nil || !parked || waiting.State != jobs.StateWaiting {
			t.Fatalf("WaitAsset(grouped derivative) = %+v, %t, %v", waiting, parked, err)
		}
	}
	for index, operationJobID := range operationJobIDs {
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.jobs
			SET state = $2,
				cancel_requested_at = CASE WHEN $2 = 'cancelled' THEN clock_timestamp() ELSE NULL END,
				finished_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE job_id = $1::uuid AND state = 'queued'
		`, operationJobID, terminalStates[index]); err != nil {
			t.Fatal(err)
		}
	}

	if count, err := repository.WakeReadyInputs(ctx, 100); err != nil || count != int64(len(assetJobs)) {
		t.Fatalf("terminal grouped derivative reconciliation = %d, %v", count, err)
	}
	var failedItems, failedJobs, terminalParents int
	if err := pool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE item.state = 'failed'),
			count(*) FILTER (WHERE job.state = 'dead' AND job.last_error_code = 'embedding.input_failed'),
			count(*) FILTER (WHERE parent.state IN ('dead', 'cancelled'))
		FROM carlina.embedding_run_items AS item
		JOIN carlina.jobs AS job ON job.job_id = item.job_id
		JOIN carlina.derivatives AS derivative
		  ON derivative.revision_id = item.revision_id AND derivative.asset_id = item.asset_id
		 AND derivative.library_id = item.library_id
		JOIN carlina.derivative_operations AS operation ON operation.operation_id = derivative.operation_id
		JOIN carlina.jobs AS parent ON parent.job_id = operation.job_id
		WHERE item.run_id = $1::uuid AND derivative.variant_id = $2::uuid
	`, run.ID, variantID).Scan(&failedItems, &failedJobs, &terminalParents); err != nil {
		t.Fatal(err)
	}
	if failedItems != len(assetJobs) || failedJobs != len(assetJobs) || terminalParents != len(assetJobs) {
		t.Fatalf("grouped terminal dependency outcomes = failed items %d jobs %d parents %d, want %d each",
			failedItems, failedJobs, terminalParents, len(assetJobs))
	}
	run, err = repository.GetRun(ctx, fixture.UserID, run.ID)
	if err != nil || run.State != RunFailed || run.FailedItems != len(assetJobs) || run.SucceededItems != 0 {
		t.Fatalf("run after grouped terminal dependencies = %+v, %v", run, err)
	}
}

func installEmbeddingOperationTestPolicy(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture embeddingFixture, suffix string,
) (string, string, string) {
	t.Helper()
	var policyID, variantID, definitionDigest string
	err := pool.QueryRow(ctx, `
		SELECT executable.policy_id::text, variant.variant_id::text,
			executable.policy_definition_digest
		FROM carlina.library_derivative_policy_executable_current AS executable
		JOIN carlina.derivative_variants AS variant
		  ON variant.policy_id=executable.policy_id
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id=variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id=variant.format_id
		WHERE executable.library_id=$1::uuid
		  AND executable.binding_id=$2::uuid
		  AND executable.generation=$3
		  AND recipe.recipe_key='catalogue' AND format.format_key='jpeg'
		LIMIT 1`, fixture.LibraryID, fixture.DerivativePolicyBindingID,
		fixture.DerivativePolicyBindingGeneration).Scan(&policyID, &variantID, &definitionDigest)
	if err != nil {
		t.Fatalf("load executable fixture operation policy: %v", err)
	}
	return policyID, variantID, definitionDigest
}

func TestEmbeddingProviderConfigDigestFencesCompletion(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{
		LeaseDuration: 5 * time.Minute, RetryBase: time.Millisecond, RetryMax: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, "digest-fence."+suffix)
	providerA := ProviderDefinition{
		Key: "digest-fence." + suffix, Kind: ProviderOpenCLIP,
		DisplayName: "Digest fence " + suffix, ConfigDigest: strings.Repeat("a", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceDefinition := SpaceDefinition{
		ProviderKey: providerA.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Digest fence space " + suffix, ModelID: "test-model",
		ModelRevision: "test-revision", Dimension: 128, NativeDimension: 128,
		AdapterContract: "test-embedding-v1", PreprocessingDigest: strings.Repeat("b", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		DefinitionDigest: hexDigest("digest-fence:" + suffix),
	}
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerA}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(spaces) != 1 || spaces[0].ProviderConfigDigest != providerA.ConfigDigest {
		t.Fatalf("SyncDefinitions(A) = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerA.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	baseline := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	if baseline.Space.ProviderConfigDigest != providerA.ConfigDigest {
		t.Fatalf("run provider digest = %q, want A", baseline.Space.ProviderConfigDigest)
	}
	listed, err := repository.ListSpaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var listedDigest string
	for _, space := range listed {
		if space.ID == spaces[0].ID {
			listedDigest = space.ProviderConfigDigest
		}
	}
	if listedDigest != providerA.ConfigDigest {
		t.Fatalf("listed provider digest = %q, want A", listedDigest)
	}
	scopes, err := repository.ActiveScopes(ctx, fixture.UserID,
		SearchOptions{LibraryIDs: []string{fixture.LibraryID}})
	if err != nil || len(scopes) != 1 || scopes[0].Space.ProviderConfigDigest != providerA.ConfigDigest {
		t.Fatalf("active scopes provider digest = %+v, %v", scopes, err)
	}

	run, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository,
		fixture, spaces[0].ID, false)
	var payload AssetPayload
	if err := json.Unmarshal(assetJobs[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	input, err := repository.BeginAsset(ctx, assetJobs[0].CurrentLease(), payload)
	if err != nil || input.Space.ProviderConfigDigest != providerA.ConfigDigest {
		t.Fatalf("BeginAsset(A) = %+v, %v", input, err)
	}
	providerB := providerA
	providerB.ConfigDigest = strings.Repeat("c", 64)
	resynced, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerB}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(resynced) != 1 || resynced[0].ProviderConfigDigest != providerB.ConfigDigest {
		t.Fatalf("SyncDefinitions(B) = %+v, %v", resynced, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerB.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	vector := make([]float32, 128)
	vector[0] = 1
	if err := repository.CompleteAsset(ctx, assetJobs[0].CurrentLease(), payload,
		0, input.Space.ProviderConfigDigest, vector); !errors.Is(err, ErrProviderConfigChanged) {
		t.Fatalf("CompleteAsset(A after B) error = %v, want ErrProviderConfigChanged", err)
	}
	var stored int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.asset_embeddings
		WHERE run_id = $1::uuid AND revision_id = $2::uuid
	`, run.ID, payload.RevisionID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("stale provider completion persisted %d embeddings", stored)
	}
	deferred, err := repository.DeferAsset(ctx, assetJobs[0].CurrentLease(), payload)
	if err != nil || deferred.State != jobs.StateQueued || deferred.FailureCount != 0 ||
		deferred.AttemptCount != 1 {
		t.Fatalf("DeferAsset(A after B) = %+v, %v", deferred, err)
	}
	var itemState, attemptStatus string
	if err := pool.QueryRow(ctx, `
		SELECT item.state, attempt.status
		FROM carlina.embedding_run_items AS item
		JOIN carlina.job_attempts AS attempt ON attempt.job_id = item.job_id
		WHERE item.job_id = $1::uuid AND attempt.attempt_number = 1
	`, deferred.ID).Scan(&itemState, &attemptStatus); err != nil {
		t.Fatal(err)
	}
	if itemState != "queued" || attemptStatus != "retryable" {
		t.Fatalf("deferred item state=%q attempt status=%q", itemState, attemptStatus)
	}
	deadline := time.Now().Add(2 * time.Second)
	var reclaimed jobs.Job
	for {
		var found bool
		reclaimed, found, err = jobRepository.Claim(ctx, Queue, "integration-provider-b")
		if err != nil {
			t.Fatal(err)
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("deferred embedding job was not reclaimable")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if reclaimed.ID != deferred.ID || reclaimed.AttemptCount != 2 || reclaimed.FailureCount != 0 {
		t.Fatalf("reclaimed provider-B job = %+v, want %s", reclaimed, deferred.ID)
	}
	inputB, err := repository.BeginAsset(ctx, reclaimed.CurrentLease(), payload)
	if err != nil || inputB.Space.ProviderConfigDigest != providerB.ConfigDigest {
		t.Fatalf("BeginAsset(B) = %+v, %v", inputB, err)
	}
	if err := repository.CompleteAsset(ctx, reclaimed.CurrentLease(), payload,
		0, inputB.Space.ProviderConfigDigest, vector); err != nil {
		t.Fatalf("CompleteAsset(B) error = %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.asset_embeddings
		WHERE run_id = $1::uuid AND revision_id = $2::uuid
	`, run.ID, payload.RevisionID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Fatalf("provider-B completion persisted %d embeddings, want 1", stored)
	}
	var attemptStatuses []string
	rows, err := pool.Query(ctx, `
		SELECT status FROM carlina.job_attempts
		WHERE job_id = $1::uuid ORDER BY attempt_number
	`, reclaimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		attemptStatuses = append(attemptStatuses, status)
	}
	rows.Close()
	if fmt.Sprint(attemptStatuses) != "[retryable succeeded]" {
		t.Fatalf("provider handoff attempt statuses = %v", attemptStatuses)
	}
}

func TestRuntimeActivationGenerationFencesProviderPublication(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, "runtime-fence."+suffix)
	provider := ProviderDefinition{
		Key: "runtime-fence." + suffix, Kind: ProviderOpenCLIP,
		DisplayName:  "Runtime fence " + suffix,
		ConfigDigest: strings.Repeat("a", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceDefinition := SpaceDefinition{
		ProviderKey: provider.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Runtime fence space " + suffix, ModelID: "test-model",
		ModelRevision: "test-revision", Dimension: 128, NativeDimension: 128,
		AdapterContract: "test-embedding-v1", PreprocessingDigest: strings.Repeat("b", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		DefinitionDigest: hexDigest("runtime-fence:" + suffix),
	}
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{provider}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	definitionSetDigest, err := DefinitionSetDigest([]ProviderDefinition{provider}, []SpaceDefinition{spaceDefinition})
	if err != nil {
		t.Fatal(err)
	}
	generation1 := nextRuntimeActivationGeneration(t, ctx, pool)
	activateRuntimeForSearchTest(t, ctx, pool, fixture.UserID, generation1, definitionSetDigest)
	defer resetRuntimeActivationForSearchTest(t, ctx, pool)
	if err := repository.RecordSpaceProbe(ctx, generation1, spaces[0].ID,
		provider.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatalf("RecordSpaceProbe(generation 1) = %v", err)
	}
	_, assetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, false)
	var payload AssetPayload
	if err := json.Unmarshal(assetJobs[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	input, err := repository.BeginAsset(ctx, assetJobs[0].CurrentLease(), payload)
	if err != nil {
		t.Fatalf("BeginAsset(generation 1) = %v", err)
	}
	generation2 := nextRuntimeActivationGeneration(t, ctx, pool)
	activateRuntimeForSearchTest(t, ctx, pool, fixture.UserID, generation2, definitionSetDigest)

	if err := repository.RecordSpaceProbe(ctx, generation1, spaces[0].ID,
		provider.ConfigDigest, spaceDefinition.DefinitionDigest, false); !errors.Is(err, ErrProviderConfigChanged) {
		t.Fatalf("RecordSpaceProbe(stale same-digest generation) = %v, want ErrProviderConfigChanged", err)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM carlina.embedding_spaces WHERE space_id = $1::uuid`, spaces[0].ID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "active" {
		t.Fatalf("stale probe changed space state to %q, want active", state)
	}
	vector := make([]float32, input.Space.Dimension)
	vector[0] = 1
	if err := repository.CompleteAsset(ctx, assetJobs[0].CurrentLease(), payload,
		generation1, input.Space.ProviderConfigDigest, vector); !errors.Is(err, ErrProviderConfigChanged) {
		t.Fatalf("CompleteAsset(stale same-digest generation) = %v, want ErrProviderConfigChanged", err)
	}
	var stored int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.asset_embeddings
		WHERE run_id = $1::uuid AND revision_id = $2::uuid
	`, payload.RunID, payload.RevisionID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("stale completion persisted %d embeddings", stored)
	}
	if err := repository.RecordSpaceProbe(ctx, generation2, spaces[0].ID,
		provider.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatalf("RecordSpaceProbe(current generation) = %v", err)
	}
	if err := repository.CompleteAsset(ctx, assetJobs[0].CurrentLease(), payload,
		generation2, input.Space.ProviderConfigDigest, vector); err != nil {
		t.Fatalf("CompleteAsset(current generation) = %v", err)
	}
}

func TestRuntimeActivationFenceLocksInstallationBeforeProvider(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	provider := ProviderDefinition{
		Key: "runtime-lock-order." + suffix, Kind: ProviderOpenCLIP,
		DisplayName:  "Runtime lock order " + suffix,
		ConfigDigest: strings.Repeat("c", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceDefinition := SpaceDefinition{
		ProviderKey: provider.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Runtime lock order space " + suffix, ModelID: "test-model",
		ModelRevision: "test-revision", Dimension: 128, NativeDimension: 128,
		AdapterContract: "test-embedding-v1", PreprocessingDigest: strings.Repeat("d", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		DefinitionDigest: hexDigest("runtime-lock-order:" + suffix),
	}
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{provider}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	providerLock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = providerLock.Rollback(ctx) }()
	if _, err := providerLock.Exec(ctx, `
		SELECT provider_id
		FROM carlina.embedding_provider_profiles
		WHERE provider_id = $1::uuid
		FOR UPDATE
	`, spaces[0].ProviderID); err != nil {
		t.Fatalf("lock provider before probe: %v", err)
	}
	probeDone := make(chan error, 1)
	go func() {
		probeDone <- repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
			provider.ConfigDigest, spaceDefinition.DefinitionDigest, false)
	}()
	waitForRuntimeInstallationShareLock(t, ctx, pool)
	activationDone := make(chan error, 1)
	go func() {
		transaction, beginErr := pool.Begin(ctx)
		if beginErr != nil {
			activationDone <- beginErr
			return
		}
		defer func() { _ = transaction.Rollback(ctx) }()
		_, lockErr := transaction.Exec(ctx, `
			SELECT runtime_configuration_activation_generation
			FROM carlina.installation
			WHERE singleton
			FOR UPDATE
		`)
		activationDone <- lockErr
	}()
	if err := providerLock.Rollback(ctx); err != nil {
		t.Fatalf("release provider lock: %v", err)
	}
	select {
	case err := <-probeDone:
		if err != nil {
			t.Fatalf("RecordSpaceProbe(lock order) = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("probe did not finish after provider lock release")
	}
	select {
	case err := <-activationDone:
		if err != nil {
			t.Fatalf("activation installation lock = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("activation-style installation lock deadlocked behind probe")
	}
}

func TestEmbeddingCreatorRevocationCancelsBuildingWork(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, "creator-revoke."+suffix)
	providerDefinition := ProviderDefinition{
		Key: "creator-revoke." + suffix, Kind: ProviderOpenCLIP,
		DisplayName: "Creator revoke " + suffix, ConfigDigest: strings.Repeat("d", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceDefinition := SpaceDefinition{
		ProviderKey: providerDefinition.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Creator revoke space " + suffix, ModelID: "test-model",
		ModelRevision: "test-revision", Dimension: 128, NativeDimension: 128,
		AdapterContract: "test-embedding-v1", PreprocessingDigest: strings.Repeat("e", 64),
		InputRecipeKey: "catalogue", InputFormatKey: "jpeg",
		DefinitionDigest: hexDigest("creator-revoke:" + suffix),
	}
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerDefinition}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	var managerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $2, 'user') RETURNING user_id::text
	`, "embed-manager."+suffix, "Embedding manager "+suffix).Scan(&managerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'manager', $3::uuid)
	`, fixture.LibraryID, managerID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	setManagerActive := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.library_memberships
			SET state = 'active', role = 'manager', revoked_at = NULL,
				membership_revision = membership_revision + 1, updated_at = clock_timestamp()
			WHERE library_id = $1::uuid AND user_id = $2::uuid
		`, fixture.LibraryID, managerID); err != nil {
			t.Fatal(err)
		}
	}
	revokeManager := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			UPDATE carlina.library_memberships
			SET state = 'revoked', revoked_at = clock_timestamp(),
				membership_revision = membership_revision + 1, updated_at = clock_timestamp()
			WHERE library_id = $1::uuid AND user_id = $2::uuid
		`, fixture.LibraryID, managerID); err != nil {
			t.Fatal(err)
		}
	}
	assertCancelledWithoutVector := func(run Run, payload AssetPayload) {
		t.Helper()
		var state string
		var generationToken string
		var stored int
		if err := pool.QueryRow(ctx, `
			SELECT state, generation_token::text,
				(SELECT count(*) FROM carlina.asset_embeddings WHERE run_id = $1::uuid)
			FROM carlina.embedding_runs WHERE run_id = $1::uuid
		`, run.ID).Scan(&state, &generationToken, &stored); err != nil {
			t.Fatal(err)
		}
		if state != "cancelled" || generationToken == payload.GenerationToken || stored != 0 {
			t.Fatalf("revoked run state=%q token=%q old=%q vectors=%d payload=%+v",
				state, generationToken, payload.GenerationToken, stored, payload)
		}
	}

	expansionRun, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaces[0].ID, CreatedBy: managerID,
		RequestID: "integration-revoked-expansion",
	})
	if err != nil {
		t.Fatal(err)
	}
	expansionJob, found, err := jobRepository.Claim(ctx, Queue, "integration-revoked-expander")
	if err != nil || !found || expansionJob.Kind != JobKindBuildRun {
		t.Fatalf("claim revoked expansion = %+v, %t, %v", expansionJob, found, err)
	}
	var expansionPayload RunPayload
	if err := json.Unmarshal(expansionJob.Payload, &expansionPayload); err != nil {
		t.Fatal(err)
	}
	revokeManager()
	if _, err := repository.ExpandRun(ctx, expansionJob.CurrentLease(), expansionPayload, 250); !errors.Is(err, ErrRunFenced) {
		t.Fatalf("ExpandRun(after revoke) error = %v, want ErrRunFenced", err)
	}
	var expansionState string
	var expansionItems int
	if err := pool.QueryRow(ctx, `
		SELECT state, (SELECT count(*) FROM carlina.embedding_run_items WHERE run_id = $1::uuid)
		FROM carlina.embedding_runs WHERE run_id = $1::uuid
	`, expansionRun.ID).Scan(&expansionState, &expansionItems); err != nil {
		t.Fatal(err)
	}
	if expansionState != "cancelled" || expansionItems != 0 {
		t.Fatalf("revoked expansion state=%q items=%d", expansionState, expansionItems)
	}

	setManagerActive()
	beginRun, beginJobs := expandEmbeddingRunAs(t, ctx, repository, jobRepository,
		fixture, spaces[0].ID, managerID, false)
	var beginPayload AssetPayload
	if err := json.Unmarshal(beginJobs[0].Payload, &beginPayload); err != nil {
		t.Fatal(err)
	}
	revokeManager()
	input, err := repository.BeginAsset(ctx, beginJobs[0].CurrentLease(), beginPayload)
	if !errors.Is(err, ErrRunFenced) || input.ObjectKey != "" || input.Space.ID != "" {
		t.Fatalf("BeginAsset(after revoke) = %+v, %v", input, err)
	}
	assertCancelledWithoutVector(beginRun, beginPayload)

	setManagerActive()
	waitRun, waitJobs := expandEmbeddingRunAs(t, ctx, repository, jobRepository,
		fixture, spaces[0].ID, managerID, false)
	var waitPayload AssetPayload
	if err := json.Unmarshal(waitJobs[0].Payload, &waitPayload); err != nil {
		t.Fatal(err)
	}
	revokeManager()
	if waitingJob, parked, err := repository.WaitAsset(ctx, waitJobs[0].CurrentLease(), waitPayload); !errors.Is(err, ErrRunFenced) || parked || waitingJob.State == jobs.StateWaiting {
		t.Fatalf("WaitAsset(after revoke) = %+v, %t, %v", waitingJob, parked, err)
	}
	assertCancelledWithoutVector(waitRun, waitPayload)

	setManagerActive()
	completeRun, completeJobs := expandEmbeddingRunAs(t, ctx, repository, jobRepository,
		fixture, spaces[0].ID, managerID, false)
	var completePayload AssetPayload
	if err := json.Unmarshal(completeJobs[0].Payload, &completePayload); err != nil {
		t.Fatal(err)
	}
	completeInput, err := repository.BeginAsset(ctx, completeJobs[0].CurrentLease(), completePayload)
	if err != nil || completeInput.Space.ProviderConfigDigest != providerDefinition.ConfigDigest {
		t.Fatalf("BeginAsset(before revoke) = %+v, %v", completeInput, err)
	}
	revokeManager()
	vector := make([]float32, 128)
	vector[0] = 1
	if err := repository.CompleteAsset(ctx, completeJobs[0].CurrentLease(), completePayload,
		0, completeInput.Space.ProviderConfigDigest, vector); !errors.Is(err, ErrRunFenced) {
		t.Fatalf("CompleteAsset(after revoke) error = %v, want ErrRunFenced", err)
	}
	assertCancelledWithoutVector(completeRun, completePayload)
}

func TestEmbeddingRunOrderingFailureRecoveryAndSpaceRetirement(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, suffix)
	providerDefinition := ProviderDefinition{
		Key: "ordering." + suffix, Kind: ProviderOpenCLIP, DisplayName: "Ordering " + suffix,
		ConfigDigest: strings.Repeat("e", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceDefinition := SpaceDefinition{
		ProviderKey: providerDefinition.Key, Key: "space." + suffix, Version: 1,
		DisplayName: "Ordering space " + suffix, ModelID: "test-model", ModelRevision: "test-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("f", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: hexDigest("ordering:" + suffix),
	}
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerDefinition}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if spaces[0].State != "unavailable" {
		t.Fatalf("new embedding space state = %q, want unavailable before probe", spaces[0].State)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatalf("RecordSpaceProbe() = %v", err)
	}

	oldRun, oldJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	middleRun, middleJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	newRun, newJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	for _, job := range newJobs {
		completeEmbeddingJob(t, ctx, repository, fixture, job)
	}
	active, err := repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || active.RunID != newRun.ID {
		t.Fatalf("new run activation = %+v, %v", active, err)
	}
	for _, job := range oldJobs[:len(oldJobs)-1] {
		completeEmbeddingJob(t, ctx, repository, fixture, job)
	}
	lastOldJob := oldJobs[len(oldJobs)-1]
	var lastOldPayload AssetPayload
	if err := json.Unmarshal(lastOldJob.Payload, &lastOldPayload); err != nil {
		t.Fatal(err)
	}
	if input, err := repository.BeginAsset(ctx, lastOldJob.CurrentLease(), lastOldPayload); err != nil || input.SHA256 == "" {
		t.Fatalf("begin late old embedding before outage = %+v, %v", input, err)
	}
	middlePayloads := make([]AssetPayload, len(middleJobs))
	for index, job := range middleJobs {
		if err := json.Unmarshal(job.Payload, &middlePayloads[index]); err != nil {
			t.Fatal(err)
		}
		if input, err := repository.BeginAsset(ctx, job.CurrentLease(), middlePayloads[index]); err != nil || input.SHA256 == "" {
			t.Fatalf("begin middle embedding before outage = %+v, %v", input, err)
		}
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, false); err != nil {
		t.Fatalf("make provider unavailable before late old finalization: %v", err)
	}
	lastOldVector := make([]float32, 128)
	if lastOldPayload.AssetID == fixture.AssetIDs[0] {
		lastOldVector[0] = 1
	} else {
		lastOldVector[1] = 1
	}
	if err := repository.CompleteAsset(ctx, lastOldJob.CurrentLease(), lastOldPayload,
		0, providerDefinition.ConfigDigest, lastOldVector); err != nil {
		t.Fatalf("complete late old embedding during outage: %v", err)
	}
	for index, job := range middleJobs {
		vector := make([]float32, 128)
		if middlePayloads[index].AssetID == fixture.AssetIDs[0] {
			vector[0] = 1
		} else {
			vector[1] = 1
		}
		if err := repository.CompleteAsset(ctx, job.CurrentLease(), middlePayloads[index],
			0, providerDefinition.ConfigDigest, vector); err != nil {
			t.Fatalf("complete middle embedding during outage: %v", err)
		}
	}
	oldRun, err = repository.GetRun(ctx, fixture.UserID, oldRun.ID)
	if err != nil || oldRun.State != RunReady || oldRun.Active || !oldRun.ActivateWhenReady {
		t.Fatalf("old run ready during outage = %+v, %v", oldRun, err)
	}
	middleRun, err = repository.GetRun(ctx, fixture.UserID, middleRun.ID)
	if err != nil || middleRun.State != RunReady || middleRun.Active || !middleRun.ActivateWhenReady {
		t.Fatalf("middle run ready during outage = %+v, %v", middleRun, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatalf("first health recovery for late old run: %v", err)
	}
	active, err = repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || active.RunID != newRun.ID {
		t.Fatalf("late old run replaced newer binding: scope=%+v err=%v old=%s new=%s", active, err, oldRun.ID, newRun.ID)
	}
	oldRun, err = repository.GetRun(ctx, fixture.UserID, oldRun.ID)
	if err != nil || oldRun.ActivateWhenReady {
		t.Fatalf("late losing auto run retained resurrection intent: %+v, %v", oldRun, err)
	}
	middleRun, err = repository.GetRun(ctx, fixture.UserID, middleRun.ID)
	if err != nil || middleRun.ActivateWhenReady {
		t.Fatalf("stacked losing auto run retained resurrection intent: %+v, %v", middleRun, err)
	}
	newRun, err = repository.PurgeRun(ctx, fixture.UserID, newRun.ID, "integration-purge-newer-auto")
	if err != nil || newRun.State != RunPurging {
		t.Fatalf("PurgeRun(newer auto) = %+v, %v", newRun, err)
	}
	newerPurgeJob, found, err := jobRepository.Claim(ctx, Queue, "integration-purge-newer-auto")
	if err != nil || !found || newerPurgeJob.Kind != JobKindPurgeRun {
		t.Fatalf("claim newer auto purge = %+v, %t, %v", newerPurgeJob, found, err)
	}
	var newerPurgePayload RunPayload
	if err := json.Unmarshal(newerPurgeJob.Payload, &newerPurgePayload); err != nil {
		t.Fatal(err)
	}
	if complete, _, err := repository.PurgeChunk(ctx, newerPurgeJob.CurrentLease(), newerPurgePayload, 1000); err != nil || !complete {
		t.Fatalf("purge newer auto run = %t, %v", complete, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, false); err != nil {
		t.Fatalf("make provider unavailable after newer purge: %v", err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatalf("recover provider after newer purge: %v", err)
	}
	if _, err := repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("purged newer binding resurrected old auto run: %v", err)
	}

	recoveryRun, recoveryJobs := expandEmbeddingRun(t, ctx, repository, jobRepository,
		fixture, spaces[0].ID, true)
	if len(recoveryJobs) < 1 {
		t.Fatal("provider recovery fixture created no asset jobs")
	}
	for _, job := range recoveryJobs[:len(recoveryJobs)-1] {
		completeEmbeddingJob(t, ctx, repository, fixture, job)
	}
	lastRecoveryJob := recoveryJobs[len(recoveryJobs)-1]
	var lastRecoveryPayload AssetPayload
	if err := json.Unmarshal(lastRecoveryJob.Payload, &lastRecoveryPayload); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.BeginAsset(ctx, lastRecoveryJob.CurrentLease(), lastRecoveryPayload); err != nil {
		t.Fatalf("begin final recovery asset: %v", err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, false); err != nil {
		t.Fatalf("make provider unavailable during finalization: %v", err)
	}
	lastVector := make([]float32, 128)
	if lastRecoveryPayload.AssetID == fixture.AssetIDs[0] {
		lastVector[0] = 1
	} else {
		lastVector[1] = 1
	}
	if err := repository.CompleteAsset(ctx, lastRecoveryJob.CurrentLease(),
		lastRecoveryPayload, 0, providerDefinition.ConfigDigest, lastVector); err != nil {
		t.Fatalf("complete final recovery asset: %v", err)
	}
	recoveryRun, err = repository.GetRun(ctx, fixture.UserID, recoveryRun.ID)
	if err != nil || recoveryRun.State != RunReady || recoveryRun.Active {
		t.Fatalf("run finalized during provider outage = %+v, %v", recoveryRun, err)
	}
	// Simulate a manual binding written after this pending auto candidate became
	// ready. Health recovery must respect that later user intent even though the
	// candidate itself has never been activated.
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_embedding_bindings (library_id, run_id, space_id, activated_by)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid)
		ON CONFLICT (library_id) DO UPDATE
		SET run_id = EXCLUDED.run_id, space_id = EXCLUDED.space_id,
			activated_by = EXCLUDED.activated_by, activated_at = clock_timestamp()
	`, fixture.LibraryID, oldRun.ID, spaces[0].ID, fixture.UserID); err != nil {
		t.Fatalf("write later manual binding: %v", err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatalf("recover provider health: %v", err)
	}
	active, err = repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || active.RunID != oldRun.ID {
		t.Fatalf("health recovery overwrote later manual binding: %+v, %v", active, err)
	}

	emptyRun, emptyJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	for _, job := range emptyJobs {
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if err := repository.SkipAsset(ctx, job.CurrentLease(), payload, "revision_changed"); err != nil {
			t.Fatal(err)
		}
	}
	emptyRun, err = repository.GetRun(ctx, fixture.UserID, emptyRun.ID)
	if err != nil || emptyRun.State != RunFailed || emptyRun.SucceededItems != 0 {
		t.Fatalf("zero-vector run = %+v, %v", emptyRun, err)
	}
	if _, err := repository.ActivateRun(ctx, fixture.UserID, emptyRun.ID, "integration-empty-activate"); !errors.Is(err, ErrRunNotReady) {
		t.Fatalf("ActivateRun(zero-vector) error = %v, want ErrRunNotReady", err)
	}

	failedRun, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaces[0].ID, CreatedBy: fixture.UserID,
		RequestID: "integration-terminal-failure",
	})
	if err != nil {
		t.Fatal(err)
	}
	buildJob, found, err := jobRepository.Claim(ctx, Queue, "integration-failing-builder")
	if err != nil || !found || buildJob.Kind != JobKindBuildRun {
		t.Fatalf("claim failing build = %+v, %t, %v", buildJob, found, err)
	}
	var buildPayload RunPayload
	if err := json.Unmarshal(buildJob.Payload, &buildPayload); err != nil {
		t.Fatal(err)
	}
	failedJob, err := repository.FailRun(ctx, buildJob.CurrentLease(), buildPayload, jobs.Failure{
		Code: "embedding.test_terminal", Message: "test terminal build failure", Retryable: false,
	})
	if err != nil || failedJob.State != jobs.StateDead {
		t.Fatalf("FailRun(build) = %+v, %v", failedJob, err)
	}
	failedRun, err = repository.GetRun(ctx, fixture.UserID, failedRun.ID)
	if err != nil || failedRun.State != RunFailed {
		t.Fatalf("failed build run = %+v, %v", failedRun, err)
	}

	reapedRun, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaces[0].ID, CreatedBy: fixture.UserID,
		RequestID: "integration-reaped-build",
	})
	if err != nil {
		t.Fatal(err)
	}
	reapedBuildJob, found, err := jobRepository.Claim(ctx, Queue, "integration-expired-builder")
	if err != nil || !found || reapedBuildJob.Kind != JobKindBuildRun {
		t.Fatalf("claim reaped build = %+v, %t, %v", reapedBuildJob, found, err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET failure_count = max_attempts - 1,
			lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid
	`, reapedBuildJob.ID); err != nil {
		t.Fatal(err)
	}
	if unexpected, found, err := jobRepository.Claim(ctx, Queue, "integration-reaper-trigger"); err != nil || found {
		t.Fatalf("claim after terminal lease expiry = %+v, %t, %v", unexpected, found, err)
	}
	// WakeReadyInputs is intentionally package-wide maintenance. Other tests in
	// the shared integration database may leave additional stale work for the
	// same bounded pass, so assert this target was included and verify its exact
	// terminal state below instead of asserting global database cardinality.
	if count, err := repository.WakeReadyInputs(ctx, 100); err != nil || count < 1 {
		t.Fatalf("reconcile dead-lettered build = %d, %v", count, err)
	}
	reapedRun, err = repository.GetRun(ctx, fixture.UserID, reapedRun.ID)
	if err != nil || reapedRun.State != RunFailed {
		t.Fatalf("run after generic lease reaper = %+v, %v", reapedRun, err)
	}
	reapedAssetRun, reapedAssetJobs := expandEmbeddingRun(t, ctx, repository, jobRepository,
		fixture, spaces[0].ID, false)
	if len(reapedAssetJobs) != 2 {
		t.Fatalf("reaped asset fixture jobs = %d, want 2", len(reapedAssetJobs))
	}
	completeEmbeddingJob(t, ctx, repository, fixture, reapedAssetJobs[1])
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.jobs
		SET failure_count = max_attempts - 1,
			lease_expires_at = clock_timestamp() - interval '1 second'
		WHERE job_id = $1::uuid
	`, reapedAssetJobs[0].ID); err != nil {
		t.Fatal(err)
	}
	if unexpected, found, err := jobRepository.Claim(ctx, Queue, "integration-asset-reaper-trigger"); err != nil || found {
		t.Fatalf("claim after terminal asset lease expiry = %+v, %t, %v", unexpected, found, err)
	}
	if count, err := repository.WakeReadyInputs(ctx, 100); err != nil || count < 1 {
		t.Fatalf("reconcile dead-lettered asset = %d, %v", count, err)
	}
	reapedAssetRun, err = repository.GetRun(ctx, fixture.UserID, reapedAssetRun.ID)
	if err != nil || reapedAssetRun.State != RunReadyPartial ||
		reapedAssetRun.SucceededItems != 1 || reapedAssetRun.FailedItems != 1 {
		t.Fatalf("run after generic asset reaper = %+v, %v", reapedAssetRun, err)
	}

	failedRun, err = repository.PurgeRun(ctx, fixture.UserID, failedRun.ID, "integration-purge-failure")
	if err != nil || failedRun.State != RunPurging {
		t.Fatalf("PurgeRun(failed build) = %+v, %v", failedRun, err)
	}
	purgeJob, found, err := jobRepository.Claim(ctx, Queue, "integration-failing-purger")
	if err != nil || !found || purgeJob.Kind != JobKindPurgeRun {
		t.Fatalf("claim failing purge = %+v, %t, %v", purgeJob, found, err)
	}
	var purgePayload RunPayload
	if err := json.Unmarshal(purgeJob.Payload, &purgePayload); err != nil {
		t.Fatal(err)
	}
	failedJob, err = repository.FailRun(ctx, purgeJob.CurrentLease(), purgePayload, jobs.Failure{
		Code: "embedding.test_terminal", Message: "test terminal purge failure", Retryable: false,
	})
	if err != nil || failedJob.State != jobs.StateDead {
		t.Fatalf("FailRun(purge) = %+v, %v", failedJob, err)
	}
	failedRun, err = repository.GetRun(ctx, fixture.UserID, failedRun.ID)
	if err != nil || failedRun.State != RunFailed {
		t.Fatalf("failed purge run = %+v, %v", failedRun, err)
	}
	failedRun, err = repository.PurgeRun(ctx, fixture.UserID, failedRun.ID, "integration-purge-recovery")
	if err != nil || failedRun.State != RunPurging {
		t.Fatalf("PurgeRun(recovery) = %+v, %v", failedRun, err)
	}
	recoveryJob, found, err := jobRepository.Claim(ctx, Queue, "integration-recovery-purger")
	if err != nil || !found || recoveryJob.Kind != JobKindPurgeRun {
		t.Fatalf("claim recovery purge = %+v, %t, %v", recoveryJob, found, err)
	}
	if err := json.Unmarshal(recoveryJob.Payload, &purgePayload); err != nil {
		t.Fatal(err)
	}
	complete, deleted, err := repository.PurgeChunk(ctx, recoveryJob.CurrentLease(), purgePayload, 1000)
	if err != nil || !complete || deleted != 0 {
		t.Fatalf("PurgeChunk(recovery) = %t, %d, %v", complete, deleted, err)
	}
	secondSpaceDefinition := spaceDefinition
	secondSpaceDefinition.Key = "space-alt." + suffix
	secondSpaceDefinition.Version = 2
	secondSpaceDefinition.DisplayName = "Ordering alternate space " + suffix
	secondSpaceDefinition.DefinitionDigest = hexDigest("ordering-alternate:" + suffix)
	configured, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerDefinition},
		[]SpaceDefinition{spaceDefinition, secondSpaceDefinition})
	if err != nil || len(configured) != 2 {
		t.Fatalf("add second provider space = %+v, %v", configured, err)
	}
	var alternateID string
	for _, candidate := range configured {
		if candidate.Key == secondSpaceDefinition.Key {
			alternateID = candidate.ID
		}
	}
	if alternateID == "" {
		t.Fatal("second provider space was not listed")
	}
	if err := repository.RecordSpaceProbe(ctx, 0, alternateID,
		providerDefinition.ConfigDigest, secondSpaceDefinition.DefinitionDigest, false); err != nil {
		t.Fatalf("RecordSpaceProbe(alternate) = %v", err)
	}
	profiles, err := repository.ListProviders(ctx)
	providerState := ""
	for _, profile := range profiles {
		if profile.Key == providerDefinition.Key {
			providerState = profile.State
		}
	}
	if err != nil || providerState != "active" {
		t.Fatalf("one failed space disabled its healthy sibling: %+v, %v", profiles, err)
	}
	updatedProviderDefinition := providerDefinition
	updatedProviderDefinition.ConfigDigest = strings.Repeat("d", 64)
	_, err = repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{updatedProviderDefinition},
		[]SpaceDefinition{spaceDefinition, secondSpaceDefinition})
	if err != nil {
		t.Fatalf("change provider configuration: %v", err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		providerDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale provider probe error = %v, want ErrConflict", err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		updatedProviderDefinition.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatalf("current provider probe: %v", err)
	}
	providerDefinition = updatedProviderDefinition
	configured, err = repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerDefinition},
		[]SpaceDefinition{spaceDefinition, secondSpaceDefinition})
	if err != nil {
		t.Fatal(err)
	}
	for _, candidate := range configured {
		if candidate.ID == spaces[0].ID && candidate.State != "active" {
			t.Fatalf("definition resync reset healthy space to %q", candidate.State)
		}
		if candidate.ID == alternateID && candidate.State != "unavailable" {
			t.Fatalf("definition resync reset failed space to %q", candidate.State)
		}
	}

	listed, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerDefinition}, nil)
	if err != nil || len(listed) != 0 {
		t.Fatalf("retire space definitions = %+v, %v", listed, err)
	}
	if _, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaces[0].ID, CreatedBy: fixture.UserID,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("CreateRun(retired space) error = %v, want ErrNotFound", err)
	}
	if _, err := repository.ActivateRun(ctx, fixture.UserID, oldRun.ID, "integration-retired-activate"); !errors.Is(err, ErrConflict) {
		t.Fatalf("ActivateRun(retired space) error = %v, want ErrConflict", err)
	}
	if _, err := repository.ActiveScopes(ctx, fixture.UserID, SearchOptions{LibraryIDs: []string{fixture.LibraryID}}); !errors.Is(err, ErrEmbeddingUnavailable) {
		t.Fatalf("ActiveScopes(retired space) error = %v, want ErrEmbeddingUnavailable", err)
	}
}

func TestEmbeddingCrossSpaceRecoveryIsGenerationOrdered(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	providerDefinition := ProviderDefinition{
		Key: "cross." + suffix, Kind: ProviderOpenCLIP, DisplayName: "Cross-space " + suffix,
		ConfigDigest: strings.Repeat("4", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceA := SpaceDefinition{
		ProviderKey: providerDefinition.Key, Key: "space-a." + suffix, Version: 1,
		DisplayName: "Cross-space A " + suffix, ModelID: "test-model-a", ModelRevision: "test-revision-a",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("5", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: hexDigest("cross-a:" + suffix),
	}
	spaceB := SpaceDefinition{
		ProviderKey: providerDefinition.Key, Key: "space-b." + suffix, Version: 1,
		DisplayName: "Cross-space B " + suffix, ModelID: "test-model-b", ModelRevision: "test-revision-b",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("6", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: hexDigest("cross-b:" + suffix),
	}
	configured, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{providerDefinition},
		[]SpaceDefinition{spaceA, spaceB})
	if err != nil || len(configured) != 2 {
		t.Fatalf("SyncDefinitions(cross-space) = %+v, %v", configured, err)
	}
	spaceIDs := make(map[string]string, 2)
	for _, configuredSpace := range configured {
		spaceIDs[configuredSpace.Key] = configuredSpace.ID
	}
	spaceAID, spaceBID := spaceIDs[spaceA.Key], spaceIDs[spaceB.Key]
	if spaceAID == "" || spaceBID == "" {
		t.Fatalf("cross-space IDs = A %q, B %q", spaceAID, spaceBID)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaceAID,
		providerDefinition.ConfigDigest, spaceA.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaceBID,
		providerDefinition.ConfigDigest, spaceB.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}

	type begunCompletion struct {
		job     jobs.Job
		payload AssetPayload
		digest  string
		vector  []float32
	}
	type recoveryScenario struct {
		fixture                          embeddingFixture
		olderRun, newerRun               Run
		olderCompletion, newerCompletion begunCompletion
	}
	prepareScenario := func(fixture embeddingFixture) recoveryScenario {
		t.Helper()
		baseline := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceAID, true)
		if !baseline.Active {
			t.Fatalf("cross-space baseline is not active: %+v", baseline)
		}
		olderRun, olderJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceAID, true)
		newerRun, newerJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaceBID, true)
		for _, job := range olderJobs[:len(olderJobs)-1] {
			completeEmbeddingJob(t, ctx, repository, fixture, job)
		}
		for _, job := range newerJobs[:len(newerJobs)-1] {
			completeEmbeddingJob(t, ctx, repository, fixture, job)
		}
		begin := func(job jobs.Job) begunCompletion {
			var payload AssetPayload
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				t.Fatal(err)
			}
			input, err := repository.BeginAsset(ctx, job.CurrentLease(), payload)
			if err != nil || input.SHA256 == "" {
				t.Fatalf("begin cross-space final asset = %+v, %v", input, err)
			}
			vector := make([]float32, 128)
			if payload.AssetID == fixture.AssetIDs[0] {
				vector[0] = 1
			} else {
				vector[1] = 1
			}
			return begunCompletion{job: job, payload: payload,
				digest: input.Space.ProviderConfigDigest, vector: vector}
		}
		return recoveryScenario{
			fixture: fixture, olderRun: olderRun, newerRun: newerRun,
			olderCompletion: begin(olderJobs[len(olderJobs)-1]),
			newerCompletion: begin(newerJobs[len(newerJobs)-1]),
		}
	}
	finishDuringOutage := func(scenario recoveryScenario) {
		t.Helper()
		if err := repository.CompleteAsset(ctx, scenario.olderCompletion.job.CurrentLease(),
			scenario.olderCompletion.payload, 0, scenario.olderCompletion.digest,
			scenario.olderCompletion.vector); err != nil {
			t.Fatalf("finish older cross-space run during outage: %v", err)
		}
		if err := repository.CompleteAsset(ctx, scenario.newerCompletion.job.CurrentLease(),
			scenario.newerCompletion.payload, 0, scenario.newerCompletion.digest,
			scenario.newerCompletion.vector); err != nil {
			t.Fatalf("finish newer cross-space run during outage: %v", err)
		}
	}
	setBothUnhealthy := func() {
		t.Helper()
		if err := repository.RecordSpaceProbe(ctx, 0, spaceAID,
			providerDefinition.ConfigDigest, spaceA.DefinitionDigest, false); err != nil {
			t.Fatal(err)
		}
		if err := repository.RecordSpaceProbe(ctx, 0, spaceBID,
			providerDefinition.ConfigDigest, spaceB.DefinitionDigest, false); err != nil {
			t.Fatal(err)
		}
	}

	first := prepareScenario(insertEmbeddingFixture(t, ctx, pool, "cross-first."+suffix))
	setBothUnhealthy()
	finishDuringOutage(first)
	if err := repository.RecordSpaceProbe(ctx, 0, spaceAID,
		providerDefinition.ConfigDigest, spaceA.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	active, err := repository.ActiveRunForLibrary(ctx, first.fixture.UserID, first.fixture.LibraryID)
	if err != nil || active.RunID != first.olderRun.ID {
		t.Fatalf("first recovered space binding = %+v, %v", active, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaceBID,
		providerDefinition.ConfigDigest, spaceB.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	active, err = repository.ActiveRunForLibrary(ctx, first.fixture.UserID, first.fixture.LibraryID)
	if err != nil || active.RunID != first.newerRun.ID {
		t.Fatalf("newer cross-space run did not replace automatic binding = %+v, %v", active, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaceAID,
		providerDefinition.ConfigDigest, spaceA.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	active, err = repository.ActiveRunForLibrary(ctx, first.fixture.UserID, first.fixture.LibraryID)
	if err != nil || active.RunID != first.newerRun.ID {
		t.Fatalf("later older-space probe rolled binding back = %+v, %v", active, err)
	}

	second := prepareScenario(insertEmbeddingFixture(t, ctx, pool, "cross-second."+suffix))
	setBothUnhealthy()
	finishDuringOutage(second)
	if err := repository.RecordSpaceProbe(ctx, 0, spaceBID,
		providerDefinition.ConfigDigest, spaceB.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaceAID,
		providerDefinition.ConfigDigest, spaceA.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	active, err = repository.ActiveRunForLibrary(ctx, second.fixture.UserID, second.fixture.LibraryID)
	if err != nil || active.RunID != second.newerRun.ID {
		t.Fatalf("reverse probe order selected an older generation = %+v, %v", active, err)
	}
	second.olderRun, err = repository.GetRun(ctx, second.fixture.UserID, second.olderRun.ID)
	if err != nil || second.olderRun.ActivateWhenReady {
		t.Fatalf("reverse-order older candidate retained intent = %+v, %v", second.olderRun, err)
	}
}

func TestEmbeddingRunLifecycleAndExactSearch(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, suffix)
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool), []ProviderDefinition{{
		Key: "clip." + suffix, Kind: ProviderOpenCLIP, DisplayName: "CLIP " + suffix,
		ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}}, []SpaceDefinition{{
		ProviderKey: "clip." + suffix, Key: "space." + suffix, Version: 1,
		DisplayName: "Space " + suffix, ModelID: "test-model", ModelRevision: "test-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("b", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: strings.Repeat("c", 64),
	}})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	listedSpaces, err := repository.ListSpaces(ctx)
	if err != nil || len(listedSpaces) == 0 {
		t.Fatalf("ListSpaces() = %+v, %v", listedSpaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		strings.Repeat("a", 64), strings.Repeat("c", 64), true); err != nil {
		t.Fatalf("RecordSpaceProbe() = %v", err)
	}

	first := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	if first.State != RunReady || !first.Active || first.SucceededItems != 2 {
		t.Fatalf("first run = %+v", first)
	}
	if _, err := repository.PurgeInactiveRun(ctx, fixture.UserID, first.ID, "refuse-current-index"); !errors.Is(err, ErrConflict) {
		t.Fatalf("retained-only purge removed or accepted current index: %v", err)
	}
	scopes, err := repository.ActiveScopes(ctx, fixture.UserID, SearchOptions{LibraryIDs: []string{fixture.LibraryID}})
	if err != nil || len(scopes) != 1 || scopes[0].RunID != first.ID {
		t.Fatalf("active scopes = %+v, %v", scopes, err)
	}
	query := make([]float32, 128)
	query[0] = 1
	results, err := repository.SearchExact(ctx, fixture.UserID, scopes[0], query, 2)
	if err != nil || len(results) != 2 || results[0].AssetID != fixture.AssetIDs[0] ||
		results[0].Similarity < 0.999 || len(results[0].Derivatives) != 1 {
		t.Fatalf("SearchExact() = %+v, %v", results, err)
	}

	second := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, false)
	if second.Active {
		t.Fatal("second run activated without a request")
	}
	second, err = repository.ActivateRun(ctx, fixture.UserID, second.ID, "integration-activate")
	if err != nil || !second.Active {
		t.Fatalf("ActivateRun() = %+v, %v", second, err)
	}
	scope, err := repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || scope.RunID != second.ID {
		t.Fatalf("active run after switch = %+v, %v", scope, err)
	}
	pendingAuto, pendingAutoJobs := expandEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	// Re-affirming the manual choice after the auto run was requested must fence
	// direct finalization, not only later provider-recovery activation.
	if _, err := repository.ActivateRun(ctx, fixture.UserID, second.ID, "integration-manual-after-auto-request"); err != nil {
		t.Fatalf("reaffirm manual binding: %v", err)
	}
	for _, job := range pendingAutoJobs {
		completeEmbeddingJob(t, ctx, repository, fixture, job)
	}
	pendingAuto, err = repository.GetRun(ctx, fixture.UserID, pendingAuto.ID)
	if err != nil || pendingAuto.Active || pendingAuto.ActivateWhenReady {
		t.Fatalf("manual binding lost to direct auto finalization: %+v, %v", pendingAuto, err)
	}
	scope, err = repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || scope.RunID != second.ID {
		t.Fatalf("manual binding after direct auto completion = %+v, %v", scope, err)
	}

	third, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaces[0].ID, CreatedBy: fixture.UserID,
		RequestID: "integration-cancel",
	})
	if err != nil {
		t.Fatal(err)
	}
	third, err = repository.CancelRun(ctx, fixture.UserID, third.ID, "integration-cancel")
	if err != nil || third.State != RunCancelled {
		t.Fatalf("CancelRun() = %+v, %v", third, err)
	}

	first, err = repository.PurgeInactiveRun(ctx, fixture.UserID, first.ID, "integration-purge")
	if err != nil || first.State != RunPurging || first.Active {
		t.Fatalf("PurgeRun() = %+v, %v", first, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		strings.Repeat("a", 64), strings.Repeat("c", 64), false); err != nil {
		t.Fatalf("make provider unavailable during purge: %v", err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID,
		strings.Repeat("a", 64), strings.Repeat("c", 64), true); err != nil {
		t.Fatalf("restore provider during purge: %v", err)
	}
	scope, err = repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || scope.RunID != second.ID {
		t.Fatalf("provider recovery resurrected purging auto run: %+v, %v", scope, err)
	}
	purgeJob, found, err := jobRepository.Claim(ctx, Queue, "integration-purger")
	if err != nil || !found || purgeJob.Kind != JobKindPurgeRun {
		t.Fatalf("claim purge = %+v, %t, %v", purgeJob, found, err)
	}
	var purgePayload RunPayload
	if err := json.Unmarshal(purgeJob.Payload, &purgePayload); err != nil {
		t.Fatal(err)
	}
	complete, deleted, err := repository.PurgeChunk(ctx, purgeJob.CurrentLease(), purgePayload, 1000)
	if err != nil || !complete || deleted != 2 {
		t.Fatalf("PurgeChunk() = %t, %d, %v", complete, deleted, err)
	}
	first, err = repository.GetRun(ctx, fixture.UserID, first.ID)
	if err != nil || first.State != RunPurged {
		t.Fatalf("purged run = %+v, %v", first, err)
	}
}

func TestSearchExactRequiresLiveSourceAuthorityForUsersAndAdmins(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Source-authority setup installs credential cleanup with t.Cleanup; keep
	// the pool alive until that cleanup has released the fixture credentials.
	t.Cleanup(pool.Close)
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	fixture := insertEmbeddingFixture(t, ctx, pool, "authority."+suffix)
	var sourceBlobID string
	if err := pool.QueryRow(ctx, `
		SELECT blob.blob_id::text
		FROM carlina.blobs AS blob
		JOIN carlina.asset_revisions AS revision ON revision.blob_id = blob.blob_id
		WHERE revision.revision_id = $1::uuid
	`, fixture.RevisionIDs[1]).Scan(&sourceBlobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.blobs SET purpose = 'cache' WHERE blob_id = $1::uuid
	`, sourceBlobID); err != nil {
		t.Fatal(err)
	}
	var sourceOwnerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, 'Search source authority owner') RETURNING user_id::text
	`, "search.authority.owner."+suffix).Scan(&sourceOwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'contributor', $3::uuid)
	`, fixture.LibraryID, sourceOwnerID, fixture.UserID); err != nil {
		t.Fatal(err)
	}
	authority := insertSearchSourceAuthority(t, ctx, pool, fixture, suffix, sourceOwnerID)

	adminID := ""
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, 'Search authority admin', 'admin') RETURNING user_id::text
	`, "search.authority.admin."+suffix).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	provider := ProviderDefinition{
		Key: "authority." + suffix, Kind: ProviderOpenCLIP, DisplayName: "Authority " + suffix,
		ConfigDigest: strings.Repeat("a", 64), Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceDefinition := SpaceDefinition{
		ProviderKey: provider.Key, Key: "authority-space." + suffix, Version: 1,
		DisplayName: "Authority space " + suffix, ModelID: "test-model", ModelRevision: "test-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("b", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: hexDigest("search-authority:" + suffix),
	}
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{provider}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID, provider.ConfigDigest,
		spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	run := buildEmbeddingRun(t, ctx, repository, jobRepository, fixture, spaces[0].ID, true)
	userScope, err := repository.ActiveRunForLibrary(ctx, fixture.UserID, fixture.LibraryID)
	if err != nil || userScope.RunID != run.ID {
		t.Fatalf("ActiveRunForLibrary(user) = %+v, %v", userScope, err)
	}
	adminScope, err := repository.ActiveRunForLibrary(ctx, adminID, fixture.LibraryID)
	if err != nil || adminScope.RunID != run.ID {
		t.Fatalf("ActiveRunForLibrary(admin) = %+v, %v", adminScope, err)
	}
	query := make([]float32, 128)
	query[0] = 1
	assertExactSourceAuthority(t, ctx, repository, fixture, adminID, userScope, adminScope, query, true)

	for _, test := range []struct {
		name    string
		disable func()
		restore func()
	}{
		{
			name: "source owner is disabled",
			disable: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.users
					SET state = 'disabled', disabled_at = clock_timestamp()
					WHERE user_id = $1::uuid`, authority.SourceOwnerID)
			},
			restore: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.users
					SET state = 'active', disabled_at = NULL
					WHERE user_id = $1::uuid`, authority.SourceOwnerID)
			},
		},
		{
			name: "source owner membership is revoked",
			disable: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships
					SET state = 'revoked', revoked_at = clock_timestamp()
					WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.LibraryID, authority.SourceOwnerID)
			},
			restore: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships
					SET state = 'active', revoked_at = NULL
					WHERE library_id = $1::uuid AND user_id = $2::uuid`, fixture.LibraryID, authority.SourceOwnerID)
			},
		},
		{
			name: "source object missing",
			disable: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET state = 'missing', missing_at = clock_timestamp() WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
			restore: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET state = 'active', missing_at = NULL WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
		},
		{
			name: "cached materialization pin mismatches source object",
			disable: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET etag = '"search-v2"' WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
			restore: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET etag = '"search-v1"' WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
		},
		{
			name: "source grant revoked",
			disable: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.source_grants
					SET state = 'revoked', revoked_at = clock_timestamp() WHERE source_grant_id = $1::uuid`, authority.SourceGrantID)
			},
			restore: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.source_grants
					SET state = 'active', revoked_at = NULL WHERE source_grant_id = $1::uuid`, authority.SourceGrantID)
			},
		},
		{
			name: "connector account is non-active",
			disable: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.connector_accounts
					SET state = 'reauthorization_required' WHERE connector_account_id = $1::uuid`, authority.ConnectorAccountID)
			},
			restore: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.connector_accounts
					SET state = 'active' WHERE connector_account_id = $1::uuid`, authority.ConnectorAccountID)
			},
		},
		{
			name: "app password credential is non-active",
			disable: func() {
				mustSearchAuthorityExec(t, ctx, pool, `UPDATE carlina.connector_credentials
					SET state = 'superseded', revoked_at = clock_timestamp() WHERE credential_id = $1::uuid`, authority.CredentialID)
			},
			restore: func() {
				authority.CredentialID = replaceSearchSourceCredential(t, ctx, pool,
					authority.CredentialID, authority.ConnectorAccountID)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.disable()
			assertExactSourceAuthority(t, ctx, repository, fixture, adminID, userScope, adminScope, query, false)
			test.restore()
			assertExactSourceAuthority(t, ctx, repository, fixture, adminID, userScope, adminScope, query, true)
		})
	}
	mustSearchAuthorityExec(t, ctx, pool, `
		DELETE FROM carlina.source_objects WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
	assertExactSourceAuthority(t, ctx, repository, fixture, adminID, userScope, adminScope, query, false)
}

func TestEmbeddingWorkSourceAuthorityFences(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	for _, test := range []struct {
		name string
		run  func(t *testing.T, work sourceAuthorityEmbeddingWork)
	}{
		{
			name: "revoked after expansion before begin",
			run: func(t *testing.T, work sourceAuthorityEmbeddingWork) {
				t.Helper()
				revokeSearchSourceGrant(t, ctx, pool, work.authority.SourceGrantID)
				if input, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload); !errors.Is(err, ErrSourceAuthorityLost) {
					t.Fatalf("BeginAsset(source after revoke) = %+v, %v, want ErrSourceAuthorityLost", input, err)
				}
				if err := work.repository.SkipAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, "source_authority_lost"); err != nil {
					t.Fatalf("SkipAsset(source after Begin fence) = %v", err)
				}
				assertSourceAuthorityEmbeddingSkipped(t, ctx, pool, work, work.sourceJob)
				finishAuthorityManagedEmbedding(t, ctx, work)
				assertAuthorityRunPartial(t, ctx, work)
			},
		},
		{
			name: "revoked after begin before completion",
			run: func(t *testing.T, work sourceAuthorityEmbeddingWork) {
				t.Helper()
				input, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
				if err != nil {
					t.Fatalf("BeginAsset(source) = %v", err)
				}
				revokeSearchSourceGrant(t, ctx, pool, work.authority.SourceGrantID)
				vector := make([]float32, input.Space.Dimension)
				vector[0] = 1
				if err := work.repository.CompleteAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload,
					0, input.Space.ProviderConfigDigest, vector); !errors.Is(err, ErrSourceAuthorityLost) {
					t.Fatalf("CompleteAsset(source after revoke) = %v, want ErrSourceAuthorityLost", err)
				}
				if err := work.repository.SkipAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload, "source_authority_lost"); err != nil {
					t.Fatalf("SkipAsset(source after Complete fence) = %v", err)
				}
				assertSourceAuthorityEmbeddingSkipped(t, ctx, pool, work, work.sourceJob)
				finishAuthorityManagedEmbedding(t, ctx, work)
				assertAuthorityRunPartial(t, ctx, work)
			},
		},
		{
			name: "revoked waiting input is terminally skipped rather than woken",
			run: func(t *testing.T, work sourceAuthorityEmbeddingWork) {
				t.Helper()
				mustSearchAuthorityExec(t, ctx, pool, `
					DELETE FROM carlina.derivatives
					WHERE asset_id = $1::uuid AND revision_id = $2::uuid`, work.sourcePayload.AssetID, work.sourcePayload.RevisionID)
				if _, err := work.repository.BeginAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload); !errors.Is(err, ErrInputUnavailable) {
					t.Fatalf("BeginAsset(source waiting fixture) error = %v, want ErrInputUnavailable", err)
				}
				waiting, parked, err := work.repository.WaitAsset(ctx, work.sourceJob.CurrentLease(), work.sourcePayload)
				if err != nil || !parked || waiting.State != jobs.StateWaiting {
					t.Fatalf("WaitAsset(source waiting fixture) = %+v, %t, %v", waiting, parked, err)
				}
				revokeSearchSourceGrant(t, ctx, pool, work.authority.SourceGrantID)
				if changed, err := work.repository.WakeReadyInputs(ctx, 100); err != nil || changed < 1 {
					t.Fatalf("WakeReadyInputs(source revoke) = %d, %v, want at least 1, nil", changed, err)
				}
				assertSourceAuthorityEmbeddingSkipped(t, ctx, pool, work, work.sourceJob)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			suffix := "embedding-source-fence." + strconv.FormatInt(time.Now().UnixNano(), 36)
			test.run(t, prepareSourceAuthorityEmbeddingWork(t, ctx, pool, suffix))
		})
	}
}

type sourceAuthorityEmbeddingWork struct {
	repository    *Repository
	fixture       embeddingFixture
	authority     searchSourceAuthority
	run           Run
	sourceJob     jobs.Job
	sourcePayload AssetPayload
	localJob      jobs.Job
	localPayload  AssetPayload
}

func prepareSourceAuthorityEmbeddingWork(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	suffix string,
) sourceAuthorityEmbeddingWork {
	t.Helper()
	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	repository, err := NewRepository(pool, jobRepository)
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertEmbeddingFixture(t, ctx, pool, suffix)
	var sourceBlobID string
	if err := pool.QueryRow(ctx, `
		SELECT revision.blob_id::text
		FROM carlina.asset_revisions AS revision
		WHERE revision.revision_id = $1::uuid
	`, fixture.RevisionIDs[1]).Scan(&sourceBlobID); err != nil {
		t.Fatal(err)
	}
	mustSearchAuthorityExec(t, ctx, pool, `
		UPDATE carlina.blobs SET purpose = 'cache' WHERE blob_id = $1::uuid`, sourceBlobID)
	var sourceOwnerID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, 'Embedding source authority owner') RETURNING user_id::text
	`, "embedding.authority.owner."+suffix).Scan(&sourceOwnerID); err != nil {
		t.Fatal(err)
	}
	mustSearchAuthorityExec(t, ctx, pool, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'contributor', $3::uuid)`, fixture.LibraryID, sourceOwnerID, fixture.UserID)
	authority := insertSearchSourceAuthority(t, ctx, pool, fixture, suffix, sourceOwnerID)
	provider := ProviderDefinition{
		Key: "embedding-authority." + suffix, Kind: ProviderOpenCLIP,
		DisplayName: "Embedding authority " + suffix, ConfigDigest: strings.Repeat("a", 64),
		Capabilities: json.RawMessage(`{"image":true,"text":true}`),
	}
	spaceDefinition := SpaceDefinition{
		ProviderKey: provider.Key, Key: "embedding-authority-space." + suffix, Version: 1,
		DisplayName: "Embedding authority space " + suffix, ModelID: "test-model", ModelRevision: "test-revision",
		Dimension: 128, NativeDimension: 128, AdapterContract: "test-embedding-v1",
		PreprocessingDigest: strings.Repeat("b", 64), InputRecipeKey: "catalogue",
		InputFormatKey: "jpeg", DefinitionDigest: hexDigest("embedding-authority:" + suffix),
	}
	spaces, err := repository.SyncDefinitions(ctx, nextEmbeddingManifestGeneration(t, ctx, pool),
		[]ProviderDefinition{provider}, []SpaceDefinition{spaceDefinition})
	if err != nil || len(spaces) != 1 {
		t.Fatalf("SyncDefinitions() = %+v, %v", spaces, err)
	}
	if err := repository.RecordSpaceProbe(ctx, 0, spaces[0].ID, provider.ConfigDigest, spaceDefinition.DefinitionDigest, true); err != nil {
		t.Fatal(err)
	}
	run, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaces[0].ID, CreatedBy: fixture.UserID,
		RequestID: "embedding-authority-create-" + suffix,
	})
	if err != nil {
		t.Fatal(err)
	}
	root, found, err := jobRepository.Claim(ctx, Queue, "embedding-authority-builder")
	if err != nil || !found || root.Kind != JobKindBuildRun {
		t.Fatalf("claim source-authority root = %+v, %t, %v", root, found, err)
	}
	var rootPayload RunPayload
	if err := json.Unmarshal(root.Payload, &rootPayload); err != nil {
		t.Fatal(err)
	}
	expansion, err := repository.ExpandRun(ctx, root.CurrentLease(), rootPayload, 250)
	if err != nil || !expansion.EnumerationComplete || expansion.CreatedItems != 2 {
		t.Fatalf("ExpandRun(source authority) = %+v, %v", expansion, err)
	}
	result := sourceAuthorityEmbeddingWork{
		repository: repository, fixture: fixture, authority: authority, run: run,
	}
	for range 2 {
		job, found, err := jobRepository.Claim(ctx, Queue, "embedding-authority-asset")
		if err != nil || !found || job.Kind != JobKindEmbedAsset {
			t.Fatalf("claim source-authority asset = %+v, %t, %v", job, found, err)
		}
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		switch payload.AssetID {
		case fixture.AssetIDs[1]:
			result.sourceJob, result.sourcePayload = job, payload
		case fixture.AssetIDs[0]:
			result.localJob, result.localPayload = job, payload
		default:
			t.Fatalf("unexpected source-authority asset payload %+v", payload)
		}
	}
	if result.sourceJob.ID == "" || result.localJob.ID == "" {
		t.Fatalf("source-authority jobs = %+v", result)
	}
	return result
}

func revokeSearchSourceGrant(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sourceGrantID string) {
	t.Helper()
	mustSearchAuthorityExec(t, ctx, pool, `
		UPDATE carlina.source_grants
		SET state = 'revoked', revoked_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid`, sourceGrantID)
}

func assertSourceAuthorityEmbeddingSkipped(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	work sourceAuthorityEmbeddingWork, job jobs.Job,
) {
	t.Helper()
	var vectorCount, failureCount int
	var itemState, jobState string
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.asset_embeddings
		WHERE run_id = $1::uuid AND asset_id = $2::uuid
	`, work.run.ID, work.sourcePayload.AssetID).Scan(&vectorCount); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT item.state, job.state, job.failure_count
		FROM carlina.embedding_run_items AS item
		JOIN carlina.jobs AS job ON job.job_id = item.job_id
		WHERE item.run_id = $1::uuid AND item.asset_id = $2::uuid AND job.job_id = $3::uuid
	`, work.run.ID, work.sourcePayload.AssetID, job.ID).Scan(&itemState, &jobState, &failureCount); err != nil {
		t.Fatal(err)
	}
	if vectorCount != 0 || itemState != "skipped" || jobState != string(jobs.StateSucceeded) || failureCount != 0 {
		t.Fatalf("source authority outcome = vectors %d item %q job %q failures %d",
			vectorCount, itemState, jobState, failureCount)
	}
}

func finishAuthorityManagedEmbedding(t *testing.T, ctx context.Context, work sourceAuthorityEmbeddingWork) {
	t.Helper()
	input, err := work.repository.BeginAsset(ctx, work.localJob.CurrentLease(), work.localPayload)
	if err != nil {
		t.Fatalf("BeginAsset(managed local) = %v", err)
	}
	vector := make([]float32, input.Space.Dimension)
	vector[0] = 1
	if err := work.repository.CompleteAsset(ctx, work.localJob.CurrentLease(), work.localPayload,
		0, input.Space.ProviderConfigDigest, vector); err != nil {
		t.Fatalf("CompleteAsset(managed local) = %v", err)
	}
}

func assertAuthorityRunPartial(t *testing.T, ctx context.Context, work sourceAuthorityEmbeddingWork) {
	t.Helper()
	run, err := work.repository.GetRun(ctx, work.fixture.UserID, work.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if run.State != RunReadyPartial || run.SucceededItems != 1 || run.SkippedItems != 1 || run.FailedItems != 0 {
		t.Fatalf("source-authority run = %+v", run)
	}
}

type searchSourceAuthority struct {
	SourceObjectID     string
	SourceGrantID      string
	ConnectorAccountID string
	CredentialID       string
	SourceOwnerID      string
}

const searchIntegrationCredentialKeyID = "search-test-key"

func assertExactSourceAuthority(t *testing.T, ctx context.Context, repository *Repository,
	fixture embeddingFixture, adminID string, userScope, adminScope ActiveScope, query []float32, sourceVisible bool,
) {
	t.Helper()
	var embeddingCount int
	if err := repository.pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.asset_embeddings
		WHERE run_id = $1::uuid AND asset_id = $2::uuid
	`, userScope.RunID, fixture.AssetIDs[1]).Scan(&embeddingCount); err != nil || embeddingCount != 1 {
		t.Fatalf("source embedding remains stored = %d, %v", embeddingCount, err)
	}
	for _, actor := range []struct {
		name  string
		user  string
		scope ActiveScope
	}{
		{name: "member", user: fixture.UserID, scope: userScope},
		{name: "admin", user: adminID, scope: adminScope},
	} {
		results, err := repository.SearchExact(ctx, actor.user, actor.scope, query, 10)
		if err != nil {
			t.Fatalf("SearchExact(%s) error = %v", actor.name, err)
		}
		got := make(map[string]struct{}, len(results))
		for _, result := range results {
			got[result.AssetID] = struct{}{}
		}
		if _, exists := got[fixture.AssetIDs[0]]; !exists {
			t.Fatalf("SearchExact(%s) lost managed-local result: %+v", actor.name, results)
		}
		_, sourceFound := got[fixture.AssetIDs[1]]
		if sourceFound != sourceVisible {
			t.Fatalf("SearchExact(%s) source visibility = %t, want %t; results=%+v", actor.name, sourceFound, sourceVisible, results)
		}
	}
}

func insertSearchSourceAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	fixture embeddingFixture, suffix, sourceOwnerID string,
) searchSourceAuthority {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	ensureSearchCredentialAuthority(t, ctx, transaction)
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, transaction, "https://cloud.example.test")
	if err != nil {
		t.Fatal(err)
	}
	result := searchSourceAuthority{SourceOwnerID: sourceOwnerID}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, origin_revision_id, external_subject, login_name
		) VALUES ($1::uuid, 'nextcloud', 'https://cloud.example.test', $2::uuid, $3, $3)
		RETURNING connector_account_id::text
	`, sourceOwnerID, originRevisionID, "search-authority-"+suffix).Scan(&result.ConnectorAccountID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('n', 12)::bytea, repeat('c', 17)::bytea, 1)
		RETURNING credential_id::text
	`, result.ConnectorAccountID, searchIntegrationCredentialKeyID).Scan(&result.CredentialID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos') RETURNING source_grant_id::text
	`, result.ConnectorAccountID, fixture.LibraryID).Scan(&result.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	var scanID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (
			source_grant_id, grant_revision, source_binding_id, authority_revision,
			pending_paths, started_by, state, completed_at
		) VALUES ($1::uuid, 1, $1::uuid, 1, ARRAY[]::text[], $2::uuid, 'completed', clock_timestamp())
		RETURNING scan_id::text
	`, result.SourceGrantID, fixture.UserID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_grant_id, source_binding_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, is_collection, media_type, etag, content_length, seen_scan_id
		) VALUES (
			$1::uuid, $1::uuid, $2::uuid, $3::uuid, $4, 'fileid', '/Photos/embed-1.jpg', 'embed-1.jpg',
			false, 'image/jpeg', '"search-v1"', 128, $5::uuid
		) RETURNING source_object_id::text
	`, result.SourceGrantID, result.ConnectorAccountID, fixture.LibraryID,
		"search-source-"+suffix, scanID).Scan(&result.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_grant_id, source_binding_id, connector_account_id, library_id, asset_id
		) VALUES ($1::uuid, $2::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid)
	`, result.SourceObjectID, result.SourceGrantID, result.ConnectorAccountID,
		fixture.LibraryID, fixture.AssetIDs[1]); err != nil {
		t.Fatal(err)
	}
	var cacheBlobID, inspectionJobID string
	if err := transaction.QueryRow(ctx, `
		SELECT revision.blob_id::text, revision.inspection_job_id::text
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.current_revision_id = revision.revision_id
		WHERE revision.asset_id = $1::uuid
		  AND revision.library_id = $2::uuid
		  AND revision.revision_id = $3::uuid
	`, fixture.AssetIDs[1], fixture.LibraryID, fixture.RevisionIDs[1]).Scan(&cacheBlobID, &inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			source_object_id, asset_id, library_id, requested_by, materialization_job_id,
			source_etag, source_byte_length, source_media_type, state,
			cache_blob_id, revision_id, inspection_job_id, source_binding_id,
			selection_policy_id, selection_generation, selection_digest,
			source_name, source_modified_at, completed_at
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid,
			'"search-v1"', 128, 'image/jpeg', 'cached',
			$6::uuid, $7::uuid, $5::uuid,
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid))),
			(SELECT name FROM carlina.source_objects WHERE source_object_id=$1::uuid),
			(SELECT modified_at FROM carlina.source_objects WHERE source_object_id=$1::uuid),
			clock_timestamp()
		)
	`, result.SourceObjectID, fixture.AssetIDs[1], fixture.LibraryID, sourceOwnerID,
		inspectionJobID, cacheBlobID, fixture.RevisionIDs[1]); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupSearchSourceCredentials(t, pool, result.ConnectorAccountID)
	return result
}

func ensureSearchCredentialAuthority(t *testing.T, ctx context.Context, transaction pgx.Tx) {
	t.Helper()
	var generation int64
	var activeKeyID *string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&generation, &activeKeyID); err != nil {
		t.Fatal(err)
	}
	switch {
	case generation == 0 && activeKeyID == nil:
		result, err := transaction.Exec(ctx, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = 1
			WHERE singleton`, searchIntegrationCredentialKeyID)
		if err != nil {
			t.Fatal(err)
		}
		if result.RowsAffected() != 1 {
			t.Fatalf("initialize search test credential authority affected %d rows, want 1", result.RowsAffected())
		}
	case generation == 1 && activeKeyID != nil && *activeKeyID == searchIntegrationCredentialKeyID:
	default:
		t.Fatalf("unexpected search test credential authority state: generation=%d key-present=%t", generation, activeKeyID != nil)
	}
	var initializedGeneration int64
	var initializedKeyID string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton`).Scan(&initializedGeneration, &initializedKeyID); err != nil {
		t.Fatal(err)
	}
	if initializedGeneration != 1 || initializedKeyID != searchIntegrationCredentialKeyID {
		t.Fatalf("search test credential authority was not initialized at generation one with the configured key")
	}
}

func replaceSearchSourceCredential(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	credentialID, connectorAccountID string,
) string {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	ensureSearchCredentialAuthority(t, ctx, transaction)
	var previousState, previousKeyID string
	var previousEnvelopeVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT state, key_id, envelope_version
		FROM carlina.connector_credentials
		WHERE credential_id = $1::uuid
		FOR UPDATE`, credentialID).Scan(&previousState, &previousKeyID, &previousEnvelopeVersion); err != nil {
		t.Fatal(err)
	}
	if previousState != "superseded" || previousKeyID != searchIntegrationCredentialKeyID || previousEnvelopeVersion != 1 {
		t.Fatalf("superseded search credential did not retain its original authority envelope")
	}
	var replacementID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('n', 12)::bytea, repeat('c', 17)::bytea, 1)
		RETURNING credential_id::text
	`, connectorAccountID, searchIntegrationCredentialKeyID).Scan(&replacementID); err != nil {
		t.Fatal(err)
	}
	var replacementState, replacementKeyID string
	var replacementEnvelopeVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT state, key_id, envelope_version
		FROM carlina.connector_credentials
		WHERE credential_id = $1::uuid`, replacementID).Scan(&replacementState, &replacementKeyID, &replacementEnvelopeVersion); err != nil {
		t.Fatal(err)
	}
	if replacementState != "active" || replacementKeyID != searchIntegrationCredentialKeyID || replacementEnvelopeVersion != 1 {
		t.Fatalf("replacement search credential did not begin as an active generation-one envelope")
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return replacementID
}

func cleanupSearchSourceCredentials(t *testing.T, pool *pgxpool.Pool, connectorAccountID string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanupContext, `
			DELETE FROM carlina.connector_credentials
			WHERE connector_account_id = $1::uuid`, connectorAccountID); err != nil {
			t.Errorf("cleanup search source credentials: %v", err)
		}
	})
}

func mustSearchAuthorityExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	statement string, arguments ...any,
) {
	t.Helper()
	if _, err := pool.Exec(ctx, statement, arguments...); err != nil {
		t.Fatal(err)
	}
}

type embeddingFixture struct {
	UserID                            string
	LibraryID                         string
	DerivativePolicyID                string
	DerivativePolicyBindingID         string
	DerivativePolicyBindingGeneration int64
	AssetIDs                          []string
	RevisionIDs                       []string
}

func insertEmbeddingFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, suffix string) embeddingFixture {
	t.Helper()
	// Schema 54 rejects new automatic rows unless the fixture is attached to a
	// real active runtime-pinned v2 library binding. Keep the authority setup in
	// testsupport/public repositories; the fixture only inserts immutable test
	// media after the exact executable scope has been published.
	schemaFixture, err := testsupport.NewSchema54Fixture(ctx, pool, suffix)
	if err != nil {
		t.Fatalf("create schema54 fixture: %v", err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatalf("create derivative policy repository: %v", err)
	}
	policyActor := derivativepolicy.Actor{
		UserID: schemaFixture.Actor.UserID, SessionID: schemaFixture.Actor.SessionID,
		CSRFHash: schemaFixture.Actor.CSRFHash, RequestID: "search.policy." + suffix,
	}
	if _, err := policyRepository.Activate(ctx, policyActor, derivativepolicy.ActivationInput{
		LibraryID: schemaFixture.LibraryID, ExpectedGeneration: 1,
		Selection:      derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		IdempotencyKey: "search.policy." + suffix,
	}); err != nil {
		t.Fatalf("activate fixture derivative policy: %v", err)
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	fixture := embeddingFixture{UserID: schemaFixture.Actor.UserID, LibraryID: schemaFixture.LibraryID}
	var originalStoreID, derivativeStoreID string
	if err := transaction.QueryRow(ctx, `
		SELECT original_store_id::text, derivative_store_id::text,
			derivative_policy_id::text
		FROM carlina.libraries WHERE library_id = $1::uuid
	`, fixture.LibraryID).Scan(&originalStoreID, &derivativeStoreID, &fixture.DerivativePolicyID); err != nil {
		t.Fatalf("load fixture library: %v", err)
	}
	if err := transaction.QueryRow(ctx, `
		SELECT binding_id::text, generation
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id = $1::uuid
	`, fixture.LibraryID).Scan(&fixture.DerivativePolicyBindingID, &fixture.DerivativePolicyBindingGeneration); err != nil {
		t.Fatalf("load fixture executable binding: %v", err)
	}
	// Use a separate ordinary owner for the embedding tests. The administrator
	// session above exists only to publish the v2 activation; tests that revoke
	// the run creator must still exercise ordinary membership authority.
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name, system_role)
		VALUES ($1, $2, 'user') RETURNING user_id::text
	`, "embed."+suffix, "Embedding "+suffix).Scan(&fixture.UserID); err != nil {
		t.Fatalf("insert fixture user: %v", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)
	`, fixture.LibraryID, fixture.UserID); err != nil {
		t.Fatalf("insert fixture membership: %v", err)
	}
	var variantID string
	if err := transaction.QueryRow(ctx, `
		SELECT variant.variant_id::text
		FROM carlina.derivative_variants AS variant
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id = variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id = variant.format_id
		WHERE variant.policy_id = $1::uuid
		  AND recipe.recipe_key = 'catalogue' AND format.format_key = 'jpeg'
	`, fixture.DerivativePolicyID).Scan(&variantID); err != nil {
		t.Fatalf("load fixture variant: %v", err)
	}
	for index := 0; index < 2; index++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", suffix, index)))
		sha := hex.EncodeToString(digest[:])
		var originalBlobID, derivativeBlobID, assetID, revisionID, inspectJobID, derivativeJobID string
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.blobs (
				library_id, store_id, purpose, object_key, sha256, byte_length, media_type
			) VALUES ($1::uuid, $2::uuid, 'original', $3, $4, 128, 'image/jpeg')
			RETURNING blob_id::text
			`, fixture.LibraryID, originalStoreID, "embed/original/"+sha, sha).Scan(&originalBlobID); err != nil {
			t.Fatalf("insert fixture original blob: %v", err)
		}
		derivativeDigest := sha256.Sum256([]byte("derivative:" + sha))
		derivativeSHA := hex.EncodeToString(derivativeDigest[:])
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.blobs (
				library_id, store_id, purpose, object_key, sha256, byte_length, media_type
			) VALUES ($1::uuid, $2::uuid, 'derivative', $3, $4, 64, 'image/jpeg')
			RETURNING blob_id::text
			`, fixture.LibraryID, derivativeStoreID, "embed/derivative/"+derivativeSHA, derivativeSHA).Scan(&derivativeBlobID); err != nil {
			t.Fatalf("insert fixture derivative blob: %v", err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.assets (library_id) VALUES ($1::uuid) RETURNING asset_id::text
			`, fixture.LibraryID).Scan(&assetID); err != nil {
			t.Fatalf("insert fixture asset: %v", err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
			VALUES ('media', 'media.inspect', 'succeeded', '{}'::jsonb, clock_timestamp())
			RETURNING job_id::text
			`).Scan(&inspectJobID); err != nil {
			t.Fatalf("insert fixture inspect job: %v", err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.asset_revisions (
				asset_id, library_id, blob_id, revision_number, source_filename,
				media_type, byte_length, sha256, state, width, height,
				source_width, source_height, orientation, inspection_version,
				inspected_at, inspection_job_id
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, 1, $4, 'image/jpeg', 128, $5,
				'ready', 32, 24, 32, 24, 1, 'test-v1', clock_timestamp(), $6::uuid
			) RETURNING revision_id::text
		`, assetID, fixture.LibraryID, originalBlobID, fmt.Sprintf("embed-%d.jpg", index),
			sha, inspectJobID).Scan(&revisionID); err != nil {
			t.Fatalf("insert fixture revision: %v", err)
		}
		if _, err := transaction.Exec(ctx, `
			UPDATE carlina.assets SET current_revision_id = $2::uuid WHERE asset_id = $1::uuid
		`, assetID, revisionID); err != nil {
			t.Fatalf("update fixture asset revision: %v", err)
		}
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
			VALUES ('media', 'media.derivative', 'succeeded', '{}'::jsonb, clock_timestamp())
			RETURNING job_id::text
			`).Scan(&derivativeJobID); err != nil {
			t.Fatalf("insert fixture derivative job: %v", err)
		}
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.derivatives (
				revision_id, asset_id, library_id, variant_id, source_focal_revision,
				job_id, blob_id, output_width, output_height, encoder,
				encoder_version, color_profile_sha256, completed_at,
				derivative_policy_binding_id, derivative_policy_binding_generation
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, $5::uuid, $6::uuid,
				32, 24, 'test', '1', $7, clock_timestamp(), $8::uuid, $9
			)
		`, revisionID, assetID, fixture.LibraryID, variantID, derivativeJobID,
			derivativeBlobID, strings.Repeat("d", 64), fixture.DerivativePolicyBindingID,
			fixture.DerivativePolicyBindingGeneration); err != nil {
			t.Fatalf("insert fixture derivative: %v", err)
		}
		fixture.AssetIDs = append(fixture.AssetIDs, assetID)
		fixture.RevisionIDs = append(fixture.RevisionIDs, revisionID)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func buildEmbeddingRun(t *testing.T, ctx context.Context, repository *Repository,
	jobRepository *jobs.Repository, fixture embeddingFixture, spaceID string,
	autoActivate bool,
) Run {
	t.Helper()
	run, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaceID, CreatedBy: fixture.UserID,
		ActivateWhenReady: autoActivate, RequestID: "integration-create",
	})
	if err != nil {
		t.Fatal(err)
	}
	root, found, err := jobRepository.Claim(ctx, Queue, "integration-builder")
	if err != nil || !found || root.Kind != JobKindBuildRun {
		t.Fatalf("claim root = %+v, %t, %v", root, found, err)
	}
	var runPayload RunPayload
	if err := json.Unmarshal(root.Payload, &runPayload); err != nil {
		t.Fatal(err)
	}
	expansion, err := repository.ExpandRun(ctx, root.CurrentLease(), runPayload, 250)
	if err != nil || !expansion.EnumerationComplete || expansion.CreatedItems+expansion.ReusedItems != 2 {
		t.Fatalf("ExpandRun() = %+v, %v", expansion, err)
	}
	for range expansion.CreatedItems {
		job, found, err := jobRepository.Claim(ctx, Queue, "integration-embedder")
		if err != nil || !found || job.Kind != JobKindEmbedAsset {
			t.Fatalf("claim asset = %+v, %t, %v", job, found, err)
		}
		var payload AssetPayload
		if err := json.Unmarshal(job.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		input, err := repository.BeginAsset(ctx, job.CurrentLease(), payload)
		if err != nil || input.BackendKey == "" || input.SHA256 == "" || input.Space.Dimension != 128 ||
			input.Space.InputRecipeKey != "catalogue" || input.Space.InputFormatKey != "jpeg" {
			t.Fatalf("BeginAsset() = %+v, %v", input, err)
		}
		vector := make([]float32, 128)
		if payload.AssetID == fixture.AssetIDs[0] {
			vector[0] = 1
		} else {
			vector[1] = 1
		}
		if err := repository.CompleteAsset(ctx, job.CurrentLease(), payload,
			0, input.Space.ProviderConfigDigest, vector); err != nil {
			t.Fatal(err)
		}
	}
	run, err = repository.GetRun(ctx, fixture.UserID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func expandEmbeddingRun(t *testing.T, ctx context.Context, repository *Repository,
	jobRepository *jobs.Repository, fixture embeddingFixture, spaceID string,
	autoActivate bool,
) (Run, []jobs.Job) {
	return expandEmbeddingRunAs(t, ctx, repository, jobRepository, fixture, spaceID,
		fixture.UserID, autoActivate)
}

func expandEmbeddingRunAs(t *testing.T, ctx context.Context, repository *Repository,
	jobRepository *jobs.Repository, fixture embeddingFixture, spaceID, creatorID string,
	autoActivate bool,
) (Run, []jobs.Job) {
	t.Helper()
	run, err := repository.CreateRun(ctx, CreateRunRequest{AllowManaged: true, ApproveExternalProcessing: true,
		LibraryID: fixture.LibraryID, SpaceID: spaceID, CreatedBy: creatorID,
		ActivateWhenReady: autoActivate, RequestID: "integration-expand",
	})
	if err != nil {
		t.Fatal(err)
	}
	root, found, err := jobRepository.Claim(ctx, Queue, "integration-ordering-builder")
	if err != nil || !found || root.Kind != JobKindBuildRun {
		t.Fatalf("claim ordering root = %+v, %t, %v", root, found, err)
	}
	var payload RunPayload
	if err := json.Unmarshal(root.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.RunID != run.ID {
		t.Fatalf("claimed build for run %s, want %s", payload.RunID, run.ID)
	}
	// These callers exercise leaf-stage publication. A temporarily unavailable
	// provider keeps expansion on its ordinary queued path rather than root reuse.
	var providerState string
	if err := repository.pool.QueryRow(ctx, `SELECT p.state FROM carlina.embedding_provider_profiles p JOIN carlina.embedding_spaces s ON s.provider_id=p.provider_id WHERE s.space_id=$1::uuid`, spaceID).Scan(&providerState); err != nil {
		t.Fatal(err)
	}
	mustSearchAuthorityExec(t, ctx, repository.pool, `UPDATE carlina.embedding_provider_profiles p SET state='unavailable' FROM carlina.embedding_spaces s WHERE s.space_id=$1::uuid AND s.provider_id=p.provider_id`, spaceID)
	expansion, err := repository.ExpandRun(ctx, root.CurrentLease(), payload, 250)
	mustSearchAuthorityExec(t, ctx, repository.pool, `UPDATE carlina.embedding_provider_profiles p SET state=$2 FROM carlina.embedding_spaces s WHERE s.space_id=$1::uuid AND s.provider_id=p.provider_id`, spaceID, providerState)
	if err != nil || !expansion.EnumerationComplete || expansion.CreatedItems != len(fixture.AssetIDs) {
		t.Fatalf("ExpandRun() = %+v, %v", expansion, err)
	}
	assetJobs := make([]jobs.Job, 0, len(fixture.AssetIDs))
	for range fixture.AssetIDs {
		job, found, err := jobRepository.Claim(ctx, Queue, "integration-ordering-embedder")
		if err != nil || !found || job.Kind != JobKindEmbedAsset {
			t.Fatalf("claim ordering asset = %+v, %t, %v", job, found, err)
		}
		assetJobs = append(assetJobs, job)
	}
	return run, assetJobs
}

func completeEmbeddingJob(t *testing.T, ctx context.Context, repository *Repository,
	fixture embeddingFixture, job jobs.Job,
) {
	t.Helper()
	var payload AssetPayload
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	input, err := repository.BeginAsset(ctx, job.CurrentLease(), payload)
	if err != nil || input.SHA256 == "" || input.Space.InputRecipeKey != "catalogue" ||
		input.Space.InputFormatKey != "jpeg" {
		t.Fatalf("BeginAsset() = %+v, %v", input, err)
	}
	vector := make([]float32, 128)
	if payload.AssetID == fixture.AssetIDs[0] {
		vector[0] = 1
	} else {
		vector[1] = 1
	}
	if err := repository.CompleteAsset(ctx, job.CurrentLease(), payload,
		0, input.Space.ProviderConfigDigest, vector); err != nil {
		t.Fatal(err)
	}
}

func nextEmbeddingManifestGeneration(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	// Search integration tests deliberately run serially. This helper reads the
	// next global generation outside SyncDefinitions' transaction and must not
	// be used from t.Parallel tests.
	var generation int64
	if err := pool.QueryRow(ctx, `
		SELECT embedding_manifest_generation + 1
		FROM carlina.installation
		WHERE singleton
	`).Scan(&generation); err != nil {
		t.Fatalf("read next embedding manifest generation: %v", err)
	}
	return generation
}

func waitForRuntimeInstallationShareLock(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		transaction, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, lockErr := transaction.Exec(ctx, `
			SELECT runtime_configuration_activation_generation
			FROM carlina.installation
			WHERE singleton
			FOR UPDATE NOWAIT
		`)
		rollbackErr := transaction.Rollback(ctx)
		if rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			t.Fatalf("release installation lock probe: %v", rollbackErr)
		}
		var databaseErr *pgconn.PgError
		if errors.As(lockErr, &databaseErr) && databaseErr.Code == "55P03" {
			return
		}
		if lockErr != nil {
			t.Fatalf("probe installation lock state: %v", lockErr)
		}
		if time.Now().After(deadline) {
			t.Fatal("probe did not acquire the installation FOR SHARE lock before provider lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func nextRuntimeActivationGeneration(t *testing.T, ctx context.Context, pool *pgxpool.Pool) int64 {
	t.Helper()
	var generation int64
	if err := pool.QueryRow(ctx, `
		SELECT GREATEST(
			(SELECT runtime_configuration_activation_generation FROM carlina.installation WHERE singleton),
			(SELECT COALESCE(max(activation_generation), 0) FROM carlina.runtime_configuration_activations)
		) + 1
	`).Scan(&generation); err != nil {
		t.Fatalf("read next runtime activation generation: %v", err)
	}
	return generation
}

// activateRuntimeForSearchTest writes the minimum valid runtime activation
// chain needed to exercise search's activation-generation publication fence.
// The search integration suite is serial; resetRuntimeActivationForSearchTest
// restores its legacy direct-manifest baseline after the calling test.
func activateRuntimeForSearchTest(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	actorUserID string, generation int64, definitionSetDigest string,
) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	canonicalDocument := fmt.Sprintf(`{"runtime_generation":%d}`, generation)
	// This minimal search fixture has no secret references. Use the same
	// canonical empty-reference payload as settings and migration 14's deferred
	// integrity trigger rather than inventing an unattached material-set digest.
	secretMaterialSetDigest := hexDigest(`{"domain":"carlina.runtime-secret-material-set.v1","materials":[]}`)
	var revisionID, revisionDigest, storedSecretMaterialSetDigest string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_configuration_revisions (
			schema_version, document, canonical_document, document_digest,
			secret_material_set_digest, created_by
		) VALUES (
			1, $1::jsonb, $1, encode(sha256(convert_to($1::text, 'UTF8')), 'hex'), $2, $3::uuid
		) RETURNING revision_id::text, document_digest, secret_material_set_digest
	`, canonicalDocument, secretMaterialSetDigest, actorUserID).Scan(
		&revisionID, &revisionDigest, &storedSecretMaterialSetDigest); err != nil {
		t.Fatalf("insert search runtime revision: %v", err)
	}
	var validationID int64
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.runtime_configuration_validations (
			revision_id, revision_digest, secret_material_set_digest, definition_set_digest,
			adapter_build, status, safe_details, created_by
		) VALUES (
			$1::uuid, $2, $3, $4, 'search-test', 'ok', '{"code":"test"}'::jsonb, $5::uuid
		) RETURNING validation_id
	`, revisionID, revisionDigest, storedSecretMaterialSetDigest, definitionSetDigest, actorUserID).Scan(&validationID); err != nil {
		t.Fatalf("insert search runtime validation: %v", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.runtime_configuration_activations (
			activation_generation, validation_id, revision_id, revision_digest,
			secret_material_set_digest, definition_set_digest, actor_user_id
		) VALUES ($1, $2, $3::uuid, $4, $5, $6, $7::uuid)
	`, generation, validationID, revisionID, revisionDigest, storedSecretMaterialSetDigest,
		definitionSetDigest, actorUserID); err != nil {
		t.Fatalf("insert search runtime activation: %v", err)
	}
	if command, err := transaction.Exec(ctx, `
		UPDATE carlina.installation
		SET runtime_configuration_activation_generation = $1,
			runtime_configuration_revision_id = $2::uuid,
			runtime_configuration_digest = $3,
			runtime_configuration_definition_set_digest = $4
		WHERE singleton
	`, generation, revisionID, revisionDigest, definitionSetDigest); err != nil {
		t.Fatalf("advance search runtime activation: %v", err)
	} else if command.RowsAffected() != 1 {
		t.Fatal("advance search runtime activation: installation singleton is missing")
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatalf("commit search runtime activation: %v", err)
	}
}

func resetRuntimeActivationForSearchTest(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	if command, err := pool.Exec(ctx, `
		UPDATE carlina.installation
		SET runtime_configuration_activation_generation = 0,
			runtime_configuration_revision_id = NULL,
			runtime_configuration_digest = NULL,
			runtime_configuration_definition_set_digest = NULL
		WHERE singleton
	`); err != nil {
		t.Fatalf("reset search runtime activation: %v", err)
	} else if command.RowsAffected() != 1 {
		t.Fatal("reset search runtime activation: installation singleton is missing")
	}
}

func hexDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
