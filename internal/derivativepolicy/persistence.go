package derivativepolicy

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ensureStoredDefinition persists the one closed v3 root (or proves the
// existing immutable root and typed sidecar are exactly the requested one).
func ensureStoredDefinition(ctx context.Context, tx pgx.Tx, definition Definition) (string, error) {
	var policyID string
	err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_policies(policy_key,version,name,definition_digest)
		VALUES($1,$2,$3,$4) ON CONFLICT(definition_digest) DO NOTHING RETURNING policy_id::text`,
		definition.Key, Version, definition.Name, definition.Digest).Scan(&policyID)
	if err == nil {
		if err := persistStoredDefinition(ctx, tx, policyID, definition); err != nil {
			return "", err
		}
		return policyID, verifyStoredDefinition(ctx, tx, policyID, definition)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("create v3 derivative policy root: %w", err)
	}
	err = tx.QueryRow(ctx, `SELECT policy_id::text FROM carlina.derivative_policies WHERE definition_digest=$1 FOR SHARE`, definition.Digest).Scan(&policyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrConflict
	}
	if err != nil {
		return "", fmt.Errorf("load v3 derivative policy root: %w", err)
	}
	return policyID, verifyStoredDefinition(ctx, tx, policyID, definition)
}

func persistStoredDefinition(ctx context.Context, tx pgx.Tx, policyID string, definition Definition) error {
	recipeIDs := map[string]string{}
	for _, recipe := range definition.Recipes {
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_recipes(policy_id,recipe_key,width,height,fit,allow_upscale,sort_order)
			VALUES($1::uuid,$2,$3,$4,$5,$6,$7) RETURNING recipe_id::text`, policyID, recipe.Key, recipe.Width, recipe.Height, recipe.Fit, recipe.AllowUpscale, recipe.SortOrder).Scan(&id); err != nil {
			return fmt.Errorf("persist v3 recipe: %w", err)
		}
		recipeIDs[recipe.Key] = id
	}
	formatIDs := map[OutputFormat]string{}
	for _, format := range definition.Formats {
		var effort any
		if format.HasEffort {
			effort = format.Effort
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO carlina.derivative_formats(policy_id,format_key,media_type,file_extension,quality,effort,lossless,progressive,sort_order)
			VALUES($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING format_id::text`, policyID, string(format.Key), format.MediaType, format.Extension, format.Quality, effort, format.Lossless, format.Progressive, format.SortOrder).Scan(&id); err != nil {
			return fmt.Errorf("persist v3 format: %w", err)
		}
		formatIDs[format.Key] = id
	}
	for _, variant := range definition.Variants {
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.derivative_variants(policy_id,recipe_id,format_id,generation_mode,priority,generator_contract)
			VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6)`, policyID, recipeIDs[variant.RecipeKey], formatIDs[variant.Format], variant.GenerationMode, variant.Priority, variant.RenderContract); err != nil {
			return fmt.Errorf("persist v3 variant: %w", err)
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO carlina.derivative_policy_v3_definitions(policy_id,selection_mode,preferred_format,catalogue_format,jpeg_compatibility,fallback_formats,quality,definition,canonical_definition,definition_digest)
		VALUES($1::uuid,$2,$3,$4,$5,$6,$7,$8::jsonb,$9,$10)`, policyID, string(definition.Mode), string(definition.Policy.PreferredBrowsingFormat), string(definition.Policy.CatalogueFormat), string(definition.Policy.JPEGCompatibility), definition.FallbackKey(), string(definition.Policy.Quality), string(definition.CanonicalJSON), string(definition.CanonicalJSON), definition.Digest)
	if err != nil {
		return fmt.Errorf("persist v3 policy sidecar: %w", err)
	}
	return nil
}

func verifyStoredDefinition(ctx context.Context, tx pgx.Tx, policyID string, expected Definition) error {
	var version int
	var rootDigest string
	if err := tx.QueryRow(ctx, `SELECT version,definition_digest FROM carlina.derivative_policies WHERE policy_id=$1::uuid FOR SHARE`, policyID).Scan(&version, &rootDigest); err != nil {
		return fmt.Errorf("verify v3 policy root: %w", err)
	}
	var sidecarPolicyID, mode, preferred, catalogue, compatibility, fallbacks, quality, canonical, digest string
	err := tx.QueryRow(ctx, `SELECT definition.policy_id::text,definition.selection_mode,definition.preferred_format,definition.catalogue_format,definition.jpeg_compatibility,definition.fallback_formats,definition.quality,definition.canonical_definition,definition.definition_digest
		FROM carlina.derivative_policy_v3_definitions definition WHERE definition.policy_id=$1::uuid FOR SHARE`, policyID).Scan(&sidecarPolicyID, &mode, &preferred, &catalogue, &compatibility, &fallbacks, &quality, &canonical, &digest)
	if err != nil {
		return fmt.Errorf("verify v3 policy sidecar: %w", err)
	}
	if version != Version || rootDigest != expected.Digest || sidecarPolicyID != policyID || digest != expected.Digest || canonical != string(expected.CanonicalJSON) ||
		mode != string(expected.Mode) || preferred != string(expected.Policy.PreferredBrowsingFormat) || catalogue != string(expected.Policy.CatalogueFormat) ||
		compatibility != string(expected.Policy.JPEGCompatibility) || fallbacks != expected.FallbackKey() || quality != string(expected.Policy.Quality) {
		return ErrConflict
	}
	return nil
}
