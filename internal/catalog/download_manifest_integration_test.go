//go:build integration

package catalog

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/mediaruntime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestDownloadManifestProjectsOnlyCurrentDeliverableExecutableV3FullFrameChoices(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := "download-manifest-" + testsupport.Schema54Suffix("v3")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	derivativeStore, err := storage.NewLocalStore("schema54.derivative."+suffix, filepath.Join(t.TempDir(), "derivatives"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{derivativeStore})
	if err != nil {
		t.Fatal(err)
	}

	manifest, err := browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.RevisionID != asset.RevisionID || manifest.DerivativeDownloadsState != "available" || len(manifest.Derivatives) == 0 {
		t.Fatalf("manifest = %+v, want current executable v3 choices", manifest)
	}
	for _, choice := range manifest.Derivatives {
		if choice.Recipe != "catalogue" && choice.Recipe != "lightbox" && choice.Recipe != "screen" {
			t.Fatalf("manifest leaked non-full-frame recipe %+v", choice)
		}
		if choice.State != "queueable" || choice.URL != "" || choice.Bytes != 0 {
			t.Fatalf("missing enabled output = %+v, want queueable without delivery facts", choice)
		}
	}

	requested, err := browser.RequestDerivatives(ctx, fixture.Actor.UserID, asset.AssetID, DerivativeRequest{
		Recipe: "lightbox", Formats: []string{"jpeg"}, ClientNegotiationVersion: derivativepolicy.Version,
	})
	if err != nil || requested.RevisionID != asset.RevisionID || len(requested.Items) != 1 || requested.Items[0].State != "queued" {
		t.Fatalf("RequestDerivatives = %+v, %v", requested, err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, choice := range manifest.Derivatives {
		if choice.Recipe == "lightbox" && choice.Format == "jpeg" {
			found = choice.State == "queued" && choice.URL == ""
		}
	}
	if !found {
		t.Fatalf("manifest after visible request = %+v, want queued lightbox/jpeg without URL", manifest)
	}
	var waitingJobID string
	if err := pool.QueryRow(ctx, `
		SELECT job.job_id::text
		FROM carlina.derivatives AS derivative
		JOIN carlina.jobs AS job ON job.job_id=derivative.job_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id=derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe ON recipe.recipe_id=variant.recipe_id
		JOIN carlina.derivative_formats AS format ON format.format_id=variant.format_id
		WHERE derivative.revision_id=$1::uuid AND recipe.recipe_key='lightbox' AND format.format_key='jpeg'
		ORDER BY derivative.generation DESC LIMIT 1
	`, asset.RevisionID).Scan(&waitingJobID); err != nil {
		t.Fatal(err)
	}
	if err := schema57MarkJobWaiting(ctx, pool, waitingJobID); err != nil {
		t.Fatal(err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, choice := range manifest.Derivatives {
		if choice.Recipe == "lightbox" && choice.Format == "jpeg" {
			found = choice.State == "queued"
		}
	}
	if !found {
		t.Fatalf("waiting manifest = %+v, want queued lightbox/jpeg choice", manifest)
	}
	waitingRequest, err := browser.RequestDerivatives(ctx, fixture.Actor.UserID, asset.AssetID, DerivativeRequest{
		Recipe: "lightbox", Formats: []string{"jpeg"}, ClientNegotiationVersion: derivativepolicy.Version,
	})
	if err != nil || waitingRequest.Created || len(waitingRequest.Items) != 1 || waitingRequest.Items[0].State != "queued" {
		t.Fatalf("RequestDerivatives(waiting) = %+v, %v; want reused queued projection", waitingRequest, err)
	}

	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	readyDerivativeID := insertCatalogVisibilityDerivative(t, ctx, transaction,
		fixture.LibraryID, fixture.DerivativeStoreID, asset.AssetID, suffix+"-ready")
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	var readyChoice *DerivativeDownloadChoice
	for index := range manifest.Derivatives {
		choice := &manifest.Derivatives[index]
		if choice.Recipe == "catalogue" && choice.Format == "jpeg" {
			readyChoice = choice
			break
		}
	}
	if readyChoice == nil || readyChoice.State != "ready" || readyChoice.URL != "/api/v1/gallery/derivatives/"+readyDerivativeID ||
		readyChoice.Width != 32 || readyChoice.Height != 24 || readyChoice.Bytes != 64 {
		t.Fatalf("published catalogue/jpeg choice = %+v, want exact ready delivery facts", readyChoice)
	}
	if _, err := browser.AuthorizeDerivative(ctx, fixture.Actor.UserID, readyDerivativeID, ByteRange{}); err != nil {
		t.Fatalf("ready manifest derivative is not deliverable: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.stores SET state='read_only' WHERE store_id=$1::uuid`, fixture.DerivativeStoreID); err != nil {
		t.Fatal(err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.DerivativeDownloadsState != "available" || len(manifest.Derivatives) != 1 ||
		manifest.Derivatives[0].State != "ready" || manifest.Derivatives[0].URL != "/api/v1/gallery/derivatives/"+readyDerivativeID {
		t.Fatalf("read-only derivative store manifest = %+v, want the sole deliverable published choice", manifest)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.stores SET state='active' WHERE store_id=$1::uuid`, fixture.DerivativeStoreID); err != nil {
		t.Fatal(err)
	}

	if _, err := pool.Exec(ctx, `UPDATE carlina.assets SET focal_revision=focal_revision+1 WHERE asset_id=$1::uuid`, asset.AssetID); err != nil {
		t.Fatal(err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range manifest.Derivatives {
		if choice.Recipe == "catalogue" && choice.Format == "jpeg" && (choice.State != "queueable" || choice.URL != "") {
			t.Fatalf("focal-stale catalogue/jpeg choice = %+v, want queueable without stale delivery URL", choice)
		}
	}
	if _, err := browser.AuthorizeDerivative(ctx, fixture.Actor.UserID, readyDerivativeID, ByteRange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AuthorizeDerivative(focal-stale) error = %v, want ErrNotFound", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE carlina.stores SET state='offline' WHERE store_id=$1::uuid`, fixture.DerivativeStoreID); err != nil {
		t.Fatal(err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.DerivativeDownloadsState != "unavailable" || len(manifest.Derivatives) != 0 {
		t.Fatalf("offline derivative store manifest = %+v, want explicit unavailable empty projection", manifest)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.stores SET state='active' WHERE store_id=$1::uuid`, fixture.DerivativeStoreID); err != nil {
		t.Fatal(err)
	}

	// Moving the installation runtime head makes the prior library binding
	// deliberately non-executable. Original metadata remains authorized, but
	// the manifest must not infer queueable choices from the stale binding.
	if _, err := testsupport.NewSchema54Fixture(ctx, pool, suffix+"-runtime-successor"); err != nil {
		t.Fatal(err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.DerivativeDownloadsState != "unavailable" || len(manifest.Derivatives) != 0 {
		t.Fatalf("runtime-stale policy manifest = %+v, want explicit unavailable empty projection", manifest)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, derivativepolicy.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "download.manifest.runtime.reactivate",
	}, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 2,
		Selection:      derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		IdempotencyKey: "download-manifest-runtime-reactivate-" + suffix,
	}); err != nil {
		t.Fatal(err)
	}
	manifest, err = browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.DerivativeDownloadsState != "available" || len(manifest.Derivatives) == 0 {
		t.Fatalf("reactivated current policy manifest = %+v, want current executable choices", manifest)
	}
}

func TestDownloadManifestPinsRuntimeBeforeLibraryAuthorizationPostgreSQL(t *testing.T) {
	ctx, pool := openSchema56AcceptanceDatabase(t)
	suffix := "download-manifest-lock-" + testsupport.Schema54Suffix("v3")
	fixture, _ := newSchema56PolicyFixture(t, ctx, pool, suffix)
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	store, err := storage.NewLocalStore("schema54.derivative."+suffix, filepath.Join(t.TempDir(), "derivatives"))
	if err != nil {
		t.Fatal(err)
	}
	browser, err := NewBrowserCatalog(pool, []storage.ObjectStore{store})
	if err != nil {
		t.Fatal(err)
	}

	runtimeRepository, err := mediaruntime.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	runtimeActor := mediaruntime.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		RequestID: "download.manifest.runtime.interleaving",
	}
	profile, err := runtimeRepository.StageProfile(ctx, runtimeActor, mediaruntime.ProfileInput{
		MediaStackIdentity: "galleryd.download-manifest-interleaving-v1",
		Limits: mediaruntime.Limits{
			MaximumInspectionSourceBytes: mediaruntime.DefaultMaximumInspectionSourceBytes,
			MaximumSourcePixels:          mediaruntime.DefaultMaximumSourcePixels,
			MaximumSourceDimension:       mediaruntime.DefaultMaximumSourceDimension,
			MaximumDerivativeBytes:       mediaruntime.DefaultMaximumDerivativeBytes,
			MaximumDecodeBytes:           mediaruntime.DefaultMaximumDecodeBytes,
			MaximumActiveMediaJobs:       mediaruntime.DefaultMaximumActiveMediaJobs,
			MaximumNativeThreadsPerJob:   mediaruntime.DefaultMaximumNativeThreadsPerJob,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	validation, err := runtimeRepository.RecordValidation(ctx, runtimeActor, mediaruntime.ValidationInput{
		ProfileID: profile.ProfileID, ExpectedMediaStackIdentity: profile.MediaStackIdentity,
		Status: "ok", ArtifactDigest: testsupport.SyntheticMediaRuntimeArtifactDigest, Facts: mediaruntime.CapabilityFacts{
			ReleaseSuiteSuccess: true, JPEGQualified: true, WebPQualified: true,
			AVIFQualified: true, JPEGXLQualified: true, ICCQualified: true, RAWQualified: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback(ctx) //nolint:errcheck
	if _, err := blocker.Exec(ctx, `
		SELECT library_id FROM carlina.libraries WHERE library_id=$1::uuid FOR UPDATE
	`, fixture.LibraryID); err != nil {
		t.Fatal(err)
	}

	type manifestResult struct {
		manifest DownloadOptions
		err      error
	}
	manifestDone := make(chan manifestResult, 1)
	go func() {
		manifest, manifestErr := browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
		manifestDone <- manifestResult{manifest: manifest, err: manifestErr}
	}()
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := waitForDownloadManifestDatabaseWaiter(waitCtx, pool,
		"SELECT asset.asset_id::text, revision.revision_id::text"); err != nil {
		t.Fatal(err)
	}

	type activationResult struct {
		snapshot mediaruntime.Snapshot
		err      error
	}
	activationDone := make(chan activationResult, 1)
	go func() {
		snapshot, activateErr := runtimeRepository.Activate(ctx, runtimeActor, mediaruntime.ActivateInput{
			ExpectedGeneration: fixture.RuntimeGeneration, ProfileID: profile.ProfileID,
			ValidationID: validation.ValidationID, Reason: "download manifest interleaving acceptance",
		})
		activationDone <- activationResult{snapshot: snapshot, err: activateErr}
	}()
	if err := waitForDownloadManifestDatabaseWaiter(waitCtx, pool,
		"SELECT media_runtime_activation_generation FROM carlina.installation WHERE singleton FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	select {
	case result := <-manifestDone:
		if result.err != nil || result.manifest.DerivativeDownloadsState != "available" || len(result.manifest.Derivatives) == 0 {
			t.Fatalf("manifest serialized before runtime activation = %+v, %v; want old executable scope", result.manifest, result.err)
		}
	case <-waitCtx.Done():
		t.Fatalf("download manifest did not finish after library release: %v", waitCtx.Err())
	}
	select {
	case result := <-activationDone:
		if result.err != nil || result.snapshot.ActivationGeneration != fixture.RuntimeGeneration+1 {
			t.Fatalf("runtime activation after manifest = %+v, %v", result.snapshot, result.err)
		}
	case <-waitCtx.Done():
		t.Fatalf("runtime activation did not finish after manifest: %v", waitCtx.Err())
	}

	manifest, err := browser.DownloadOptions(ctx, fixture.Actor.UserID, asset.AssetID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.DerivativeDownloadsState != "unavailable" || len(manifest.Derivatives) != 0 {
		t.Fatalf("manifest after runtime activation = %+v, want stale binding unavailable", manifest)
	}
}

func waitForDownloadManifestDatabaseWaiter(ctx context.Context, pool *pgxpool.Pool, queryNeedle string) error {
	for {
		var waiting bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_stat_activity
				WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE $1
			)
		`, "%"+queryNeedle+"%").Scan(&waiting); err != nil {
			return fmt.Errorf("inspect download manifest database waiter: %w", err)
		}
		if waiting {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for download manifest database waiter: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}
