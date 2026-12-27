//go:build integration

package catalog

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestBrowserDerivativeNegotiationProjectsMixedPoliciesAndRejectsV3RequestsBeforeScheduling(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	storeKey := "catalog.negotiation." + suffix
	store, err := storage.NewLocalStore(storeKey, filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := insertCatalogSourceVisibilityFixture(t, ctx, pool, suffix, storeKey)
	legacyLibraryID := insertBrowserNegotiationLegacyLibrary(t, ctx, pool, fixture.UserID, fixture.LibraryID, suffix)
	browser, err := NewBrowserCatalogWithOptions(pool, []storage.ObjectStore{store}, BrowserCatalogOptions{})
	if err != nil {
		t.Fatal(err)
	}

	v3PolicyID := ensureBrowserNegotiationV3Policy(t, ctx, pool)
	if err := testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, v3PolicyID); err != nil {
		t.Fatal(err)
	}

	page, err := browser.Timeline(ctx, fixture.UserID, TimelineOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range page.Items {
		switch item.LibraryID {
		case fixture.LibraryID:
			if item.DerivativeNegotiation == nil || item.DerivativeNegotiation.PolicyVersion != derivativepolicy.Version ||
				!sameNegotiatedFormats(item.DerivativeNegotiation.CatalogueFormats, []string{"avif", "jpeg"}) ||
				!sameNegotiatedFormats(item.DerivativeNegotiation.BrowsingFormats, []string{"avif", "jpeg"}) {
				t.Fatalf("v3 timeline negotiation for %s = %+v", item.AssetID, item.DerivativeNegotiation)
			}
		case legacyLibraryID:
			if item.DerivativeNegotiation != nil {
				t.Fatalf("pending historical v1 timeline negotiation for %s = %+v", item.AssetID, item.DerivativeNegotiation)
			}
		default:
			t.Fatalf("timeline returned unexpected library %s", item.LibraryID)
		}
	}

	before := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID)
	for _, request := range []DerivativeRequest{
		{Recipe: "micro", Formats: []string{"jxl"}, ClientNegotiationVersion: derivativepolicy.Version},
		{Recipe: "screen", Formats: []string{"jxl"}, ClientNegotiationVersion: derivativepolicy.Version},
		{Recipe: "catalogue", Formats: []string{"jpeg", "avif"}, ClientNegotiationVersion: derivativepolicy.Version},
		{Recipe: "zoom", Formats: nil, ClientNegotiationVersion: derivativepolicy.Version},
		{Recipe: "screen", Formats: []string{"avif"}, Intent: derivativeRequestIntent(""), ClientNegotiationVersion: derivativepolicy.Version},
	} {
		if _, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, request); !errors.Is(err, ErrUnsupportedDerivativeVariant) {
			t.Fatalf("RequestDerivatives(%+v) error = %v, want unsupported variant", request, err)
		}
		if got := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); got != before {
			t.Fatalf("RequestDerivatives(%+v) scheduled %d attempts, want %d", request, got, before)
		}
	}

	legacyResult, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, DerivativeRequest{
		Recipe: "screen", Formats: []string{"jxl", "avif", "jpeg"},
	})
	if err != nil || len(legacyResult.Items) != 1 || legacyResult.Items[0].Format != "jpeg" {
		t.Fatalf("legacy compatibility request result/error = %+v/%v, want one JPEG", legacyResult, err)
	}
	if got := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); got != before+1 {
		t.Fatalf("legacy compatibility request attempts = %d, want %d", got, before+1)
	}
	var browserPriority int16
	if err := pool.QueryRow(ctx, `
		SELECT job.priority
		FROM carlina.derivatives AS derivative
		JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE derivative.revision_id = $1::uuid AND recipe.recipe_key = 'screen' AND format.format_key = 'jpeg'
		ORDER BY derivative.generation DESC LIMIT 1
	`, fixture.SourceRevisionID).Scan(&browserPriority); err != nil {
		t.Fatal(err)
	}
	if browserPriority != derivativeInteractivePriority {
		t.Fatalf("v3 browser derivative priority = %d, want %d", browserPriority, derivativeInteractivePriority)
	}

	pregenerateResult, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, DerivativeRequest{
		Recipe: "screen", Formats: []string{"avif"}, Intent: derivativeRequestIntent("pregenerate"),
		ClientNegotiationVersion: derivativepolicy.Version,
	})
	if err != nil || !pregenerateResult.Created || len(pregenerateResult.Items) != 1 || pregenerateResult.Items[0].Format != "avif" {
		t.Fatalf("pregenerate RequestDerivatives() = %+v, %v", pregenerateResult, err)
	}
	var pregeneratePriority int16
	if err := pool.QueryRow(ctx, `
		SELECT job.priority
		FROM carlina.derivatives AS derivative
		JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE derivative.revision_id = $1::uuid AND recipe.recipe_key = 'screen' AND format.format_key = 'avif'
		ORDER BY derivative.generation DESC LIMIT 1
	`, fixture.SourceRevisionID).Scan(&pregeneratePriority); err != nil {
		t.Fatal(err)
	}
	if pregeneratePriority != derivativePregeneratePriority || pregeneratePriority >= derivativeInteractivePriority || pregeneratePriority <= 700 {
		t.Fatalf("v3 pregenerate priority = %d, want %d between automatic and visible", pregeneratePriority, derivativePregeneratePriority)
	}

	visibleResult, err := browser.RequestDerivatives(ctx, fixture.UserID, fixture.SourceAssetID, DerivativeRequest{
		Recipe: "screen", Formats: []string{"avif"}, Intent: derivativeRequestIntent("visible"),
		ClientNegotiationVersion: derivativepolicy.Version,
	})
	if err != nil || visibleResult.Created || len(visibleResult.Items) != 1 || visibleResult.Items[0].Format != "avif" {
		t.Fatalf("visible RequestDerivatives() = %+v, %v", visibleResult, err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT job.priority
		FROM carlina.derivatives AS derivative
		JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE derivative.revision_id = $1::uuid AND recipe.recipe_key = 'screen' AND format.format_key = 'avif'
		ORDER BY derivative.generation DESC LIMIT 1
	`, fixture.SourceRevisionID).Scan(&pregeneratePriority); err != nil {
		t.Fatal(err)
	}
	if pregeneratePriority != derivativeInteractivePriority {
		t.Fatalf("visible promotion priority = %d, want %d", pregeneratePriority, derivativeInteractivePriority)
	}
	if got := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); got != before+2 {
		t.Fatalf("v3 visible promotion attempts = %d, want %d", got, before+2)
	}

	jobRepository, err := jobs.New(pool, jobs.Options{LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	dependencyScope := dependencyTestScope(t, ctx, pool, fixture.LibraryID)
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scheduled, err := EnsureDerivativeDependencyTx(ctx, transaction, jobRepository, DerivativeDependencyRequest{
		RevisionID: fixture.SourceRevisionID, AssetID: fixture.SourceAssetID, LibraryID: fixture.LibraryID,
		PolicyID: dependencyScope.PolicyID, PolicyBindingID: dependencyScope.BindingID,
		PolicyBindingGeneration: dependencyScope.Generation, PolicyDefinitionDigest: dependencyScope.DefinitionDigest,
		RecipeKey: "lightbox", FormatKey: "jpeg",
	})
	if !scheduled || err != nil {
		_ = transaction.Rollback(ctx)
		t.Fatalf("EnsureDerivativeDependencyTx(v3) = %t, %v; want current exact dependency", scheduled, err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := derivativeRevisionAttemptCount(t, ctx, pool, fixture.SourceRevisionID); got != before+3 {
		t.Fatalf("v3 dependency attempts = %d, want %d", got, before+3)
	}
}

func insertBrowserNegotiationLegacyLibrary(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, sourceLibraryID, suffix string) string {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var storeID, libraryID string
	if err := transaction.QueryRow(ctx, `
		SELECT original_store_id::text FROM carlina.libraries WHERE library_id = $1::uuid
	`, sourceLibraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, transaction,
		"catalog.negotiation.legacy."+suffix, "Catalog negotiation legacy "+suffix, storeID, storeID, ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'viewer', $2::uuid)
	`, libraryID, userID); err != nil {
		t.Fatal(err)
	}
	insertCatalogVisibilityAsset(t, ctx, transaction, libraryID, storeID, "original", "negotiation-legacy-"+suffix, "legacy.jpg")
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return libraryID
}

func ensureBrowserNegotiationV3Policy(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
	t.Helper()
	definition, err := derivativepolicy.Build(derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended})
	if err != nil {
		t.Fatal(err)
	}
	var policyID string
	err = pool.QueryRow(ctx, `
		INSERT INTO carlina.derivative_policies (policy_key, version, name, definition_digest)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (definition_digest) DO NOTHING
		RETURNING policy_id::text
	`, definition.Key, derivativepolicy.Version, definition.Name, definition.Digest).Scan(&policyID)
	created := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		err = pool.QueryRow(ctx, `
			SELECT policy_id::text FROM carlina.derivative_policies WHERE definition_digest = $1
		`, definition.Digest).Scan(&policyID)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		return policyID
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	persistBrowserNegotiationV3Shape(t, ctx, transaction, policyID, definition)
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return policyID
}

func persistBrowserNegotiationV3Shape(t *testing.T, ctx context.Context, transaction pgx.Tx, policyID string, definition derivativepolicy.Definition) {
	t.Helper()
	recipeIDs := make(map[string]string, len(definition.Recipes))
	for _, recipe := range definition.Recipes {
		var recipeID string
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.derivative_recipes
				(policy_id, recipe_key, width, height, fit, allow_upscale, sort_order)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7)
			RETURNING recipe_id::text
		`, policyID, recipe.Key, recipe.Width, recipe.Height, recipe.Fit, recipe.AllowUpscale, recipe.SortOrder).Scan(&recipeID); err != nil {
			t.Fatal(err)
		}
		recipeIDs[recipe.Key] = recipeID
	}
	formatIDs := make(map[derivativepolicy.OutputFormat]string, len(definition.Formats))
	for _, format := range definition.Formats {
		var effort any
		if format.HasEffort {
			effort = format.Effort
		}
		var formatID string
		if err := transaction.QueryRow(ctx, `
			INSERT INTO carlina.derivative_formats
				(policy_id, format_key, media_type, file_extension, quality, effort, lossless, progressive, sort_order)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING format_id::text
		`, policyID, string(format.Key), format.MediaType, format.Extension, format.Quality, effort,
			format.Lossless, format.Progressive, format.SortOrder).Scan(&formatID); err != nil {
			t.Fatal(err)
		}
		formatIDs[format.Key] = formatID
	}
	for _, variant := range definition.Variants {
		if _, err := transaction.Exec(ctx, `
			INSERT INTO carlina.derivative_variants
				(policy_id, recipe_id, format_id, generation_mode, priority, generator_contract)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6)
		`, policyID, recipeIDs[variant.RecipeKey], formatIDs[variant.Format], variant.GenerationMode,
			variant.Priority, variant.RenderContract); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.derivative_policy_v3_definitions (
			policy_id, selection_mode, preferred_format, catalogue_format,
			jpeg_compatibility, fallback_formats, quality, definition,
			canonical_definition, definition_digest
		) VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10)
		ON CONFLICT (policy_id) DO NOTHING
	`, policyID, string(definition.Mode), string(definition.Policy.PreferredBrowsingFormat),
		string(definition.Policy.CatalogueFormat), string(definition.Policy.JPEGCompatibility),
		definition.FallbackKey(), string(definition.Policy.Quality), string(definition.CanonicalJSON),
		string(definition.CanonicalJSON), definition.Digest); err != nil {
		t.Fatal(err)
	}
}

func sameNegotiatedFormats(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for index := range got {
		if got[index] != want[index] {
			return false
		}
	}
	return true
}
