//go:build integration

package catalog

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func openSchema59Catalog(t *testing.T) (context.Context, context.CancelFunc, *pgxpool.Pool) {
	t.Helper()
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 8, MinConnections: 2, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		cancel()
	})
	return ctx, cancel, pool
}

func setupSchema59V3Fixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool, prefix string) (testsupport.Schema54Fixture, *Repository) {
	t.Helper()
	fixture, err := testsupport.NewSchema54Fixture(ctx, pool, testsupport.Schema54Suffix(prefix))
	if err != nil {
		t.Fatal(err)
	}
	policyID := ensureV3Policy(t, ctx, pool)
	if err = testsupport.SetLibraryPolicyWithMigrationBinding(ctx, pool, fixture.LibraryID, policyID); err != nil {
		t.Fatal(err)
	}
	policyRepository, err := derivativepolicy.NewRepository(pool)
	if err != nil {
		t.Fatal(err)
	}
	actor := derivativepolicy.Actor{
		UserID: fixture.Actor.UserID, SessionID: fixture.Actor.SessionID,
		CSRFHash: fixture.Actor.CSRFHash, RequestID: "schema59.policy." + prefix,
	}
	if _, err = policyRepository.Activate(ctx, actor, derivativepolicy.ActivationInput{
		LibraryID: fixture.LibraryID, ExpectedGeneration: 1,
		Selection:      derivativepolicy.Selection{Mode: derivativepolicy.SelectionRecommended},
		IdempotencyKey: "schema59-policy." + prefix,
	}); err != nil {
		t.Fatal(err)
	}
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	return fixture, repository
}

func ensureV3Policy(t *testing.T, ctx context.Context, pool *pgxpool.Pool) string {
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
	persistV3Policy(t, ctx, transaction, policyID, definition)
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return policyID
}

func persistV3Policy(t *testing.T, ctx context.Context, transaction pgx.Tx, policyID string, definition derivativepolicy.Definition) {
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

func loadVariant(t *testing.T, ctx context.Context, pool *pgxpool.Pool, policyID, recipe, format string) derivativeVariant {
	t.Helper()
	return derivativeVariant{
		ID: derivativeVariantForTest(t, ctx, pool, policyID, recipe, format), Priority: derivativeDependencyPriority,
		RecipeKey: recipe, FormatKey: format,
	}
}
