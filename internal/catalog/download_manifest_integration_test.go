//go:build integration

package catalog

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestDownloadManifestProjectsOnlyCurrentDeliverableExecutableV3FullFrameChoices(t *testing.T) {
	ctx, _, pool := openSchema59Catalog(t)
	fixture, _ := setupSchema59V3Fixture(t, ctx, pool, "download-manifest")
	suffix := testsupport.Schema54Suffix("download-manifest")
	asset := insertSchema54ReadyAsset(t, ctx, pool, fixture.LibraryID, fixture.OriginalStoreID, suffix+"-asset")
	var backendKey string
	if err := pool.QueryRow(ctx, `SELECT backend_key FROM carlina.stores WHERE store_id=$1::uuid`, fixture.DerivativeStoreID).Scan(&backendKey); err != nil {
		t.Fatal(err)
	}
	derivativeStore, err := storage.NewLocalStore(backendKey, filepath.Join(t.TempDir(), "derivatives"))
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
	if _, err := pool.Exec(ctx, `UPDATE carlina.jobs SET state='waiting' WHERE job_id=$1::uuid AND state='queued'`, waitingJobID); err != nil {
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

	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := policyRepository.Activate(ctx, derivativepolicy.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "download.manifest.reactivate",
	}, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 2,
		Selection:      derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		IdempotencyKey: "download-manifest-reactivate-" + suffix,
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
