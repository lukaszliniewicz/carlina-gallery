package catalog

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
)

// derivativePolicyDefinitionRow holds the immutable root and exactly one
// supported typed sidecar together. Keeping this row typed lets scheduling and
// browser negotiation apply the same fail-closed sidecar validation.
type derivativePolicyDefinitionRow struct {
	PolicyID             string
	PolicyVersion        int
	RootDefinitionDigest string
	SidecarVersion       sql.NullInt64
	SidecarPolicyID      sql.NullString
	SelectionMode        sql.NullString
	PreferredFormat      sql.NullString
	CatalogueFormat      sql.NullString
	JPEGCompatibility    sql.NullString
	PrewarmBrowsing      sql.NullBool
	PrewarmFullScreen    sql.NullBool
	FallbackFormats      sql.NullString
	Quality              sql.NullString
	CanonicalDefinition  sql.NullString
	SidecarDigest        sql.NullString
	SidecarCount         int
}

func (row derivativePolicyDefinitionRow) policy() (derivativepolicy.Policy, bool, error) {
	if !row.SidecarVersion.Valid && !row.SidecarPolicyID.Valid && row.SidecarCount == 0 && row.PolicyVersion == 1 {
		return derivativepolicy.Policy{}, false, nil
	}
	if row.SidecarCount != 1 || !row.SidecarVersion.Valid || int(row.SidecarVersion.Int64) != row.PolicyVersion ||
		!row.SidecarPolicyID.Valid || row.SidecarPolicyID.String != row.PolicyID ||
		!row.SelectionMode.Valid || !row.PreferredFormat.Valid || !row.CatalogueFormat.Valid ||
		!row.JPEGCompatibility.Valid || !row.FallbackFormats.Valid || !row.Quality.Valid ||
		!row.CanonicalDefinition.Valid || !row.SidecarDigest.Valid || !digestPattern.MatchString(row.RootDefinitionDigest) {
		return derivativepolicy.Policy{}, false, invalidAutomaticV2Policy("sidecar fields are cross-wired or incomplete")
	}
	var definition derivativepolicy.Definition
	var err error
	switch row.PolicyVersion {
	case derivativepolicy.Version:
		if row.PrewarmBrowsing.Valid || row.PrewarmFullScreen.Valid {
			return derivativepolicy.Policy{}, false, invalidAutomaticV2Policy("v3 sidecar contains v2 performance identity")
		}
		definition, err = derivativepolicy.ValidateStoredV3(derivativepolicy.StoredV3Input{
			RootVersion: row.PolicyVersion, RootPolicyID: row.PolicyID, RootDefinitionDigest: row.RootDefinitionDigest,
			SidecarPolicyID: row.SidecarPolicyID.String, SelectionMode: row.SelectionMode.String,
			PreferredFormat: row.PreferredFormat.String, CatalogueFormat: row.CatalogueFormat.String,
			JPEGCompatibility: row.JPEGCompatibility.String, FallbackFormats: row.FallbackFormats.String,
			Quality: row.Quality.String, CanonicalDefinition: row.CanonicalDefinition.String,
			SidecarDigest: row.SidecarDigest.String,
		})
	case derivativepolicy.V2Version:
		if !row.PrewarmBrowsing.Valid || !row.PrewarmFullScreen.Valid {
			return derivativepolicy.Policy{}, false, invalidAutomaticV2Policy("v2 sidecar is incomplete")
		}
		definition, err = derivativepolicy.ValidateStoredV2(derivativepolicy.StoredV2Input{
			RootVersion: row.PolicyVersion, RootPolicyID: row.PolicyID, RootDefinitionDigest: row.RootDefinitionDigest,
			SidecarPolicyID: row.SidecarPolicyID.String, SelectionMode: row.SelectionMode.String,
			PreferredFormat: row.PreferredFormat.String, CatalogueFormat: row.CatalogueFormat.String,
			JPEGCompatibility: row.JPEGCompatibility.String, PrewarmBrowsing: row.PrewarmBrowsing.Bool,
			PrewarmFullScreen: row.PrewarmFullScreen.Bool, FallbackFormats: row.FallbackFormats.String,
			Quality: row.Quality.String, CanonicalDefinition: row.CanonicalDefinition.String,
			SidecarDigest: row.SidecarDigest.String,
		})
	default:
		return derivativepolicy.Policy{}, false, invalidAutomaticV2Policy("policy version is unsupported")
	}
	if err != nil {
		return derivativepolicy.Policy{}, false, invalidAutomaticV2Policy("stored definition is invalid: %v", err)
	}
	return definition.Policy, true, nil
}

type browserDerivativePolicy struct {
	PolicyID    string
	Negotiation derivativepolicy.BrowserDerivativeNegotiation
	Projection  DerivativeNegotiation
}

// loadBrowserDerivativePolicies reads every library root and typed sidecar in
// one transaction-scoped query. A missing v1 sidecar preserves the released
// legacy projection; any typed root without a complete valid sidecar is
// a configuration error.
func loadBrowserDerivativePolicies(ctx context.Context, transaction pgx.Tx, libraryIDs []string) (map[string]browserDerivativePolicy, error) {
	if len(libraryIDs) == 0 {
		return map[string]browserDerivativePolicy{}, nil
	}
	expected := make(map[string]struct{}, len(libraryIDs))
	for _, libraryID := range libraryIDs {
		expected[libraryID] = struct{}{}
	}
	rows, err := transaction.Query(ctx, `
		SELECT library.library_id::text, policy.policy_id::text, policy.version, policy.definition_digest,
			CASE WHEN definition_v3.policy_id IS NOT NULL THEN 3 WHEN definition_v2.policy_id IS NOT NULL THEN 2 END,
			COALESCE(definition_v3.policy_id::text, definition_v2.policy_id::text),
			COALESCE(definition_v3.selection_mode, definition_v2.selection_mode),
			COALESCE(definition_v3.preferred_format, definition_v2.preferred_format),
			COALESCE(definition_v3.catalogue_format, definition_v2.catalogue_format),
			COALESCE(definition_v3.jpeg_compatibility, definition_v2.jpeg_compatibility),
			definition_v2.prewarm_browsing, definition_v2.prewarm_full_screen,
			COALESCE(definition_v3.fallback_formats, definition_v2.fallback_formats),
			COALESCE(definition_v3.quality, definition_v2.quality),
			COALESCE(definition_v3.canonical_definition, definition_v2.canonical_definition),
			COALESCE(definition_v3.definition_digest, definition_v2.definition_digest),
			((definition_v3.policy_id IS NOT NULL)::int + (definition_v2.policy_id IS NOT NULL)::int)
		FROM carlina.libraries AS library
		JOIN carlina.library_derivative_policy_executable_current AS binding
		  ON binding.library_id = library.library_id
		JOIN carlina.derivative_policies AS policy
		  ON policy.policy_id = binding.policy_id
		 AND policy.definition_digest = binding.policy_definition_digest
		LEFT JOIN carlina.derivative_policy_v2_definitions AS definition_v2
		  ON definition_v2.policy_id = policy.policy_id
		LEFT JOIN carlina.derivative_policy_v3_definitions AS definition_v3
		  ON definition_v3.policy_id = policy.policy_id
		WHERE library.library_id::text = ANY($1::text[])
	`, libraryIDs)
	if err != nil {
		return nil, fmt.Errorf("load browser derivative policies: %w", err)
	}
	defer rows.Close()

	policies := make(map[string]browserDerivativePolicy, len(expected))
	for rows.Next() {
		var libraryID string
		var row derivativePolicyDefinitionRow
		if err := rows.Scan(
			&libraryID, &row.PolicyID, &row.PolicyVersion, &row.RootDefinitionDigest,
			&row.SidecarVersion, &row.SidecarPolicyID,
			&row.SelectionMode, &row.PreferredFormat, &row.CatalogueFormat,
			&row.JPEGCompatibility, &row.PrewarmBrowsing, &row.PrewarmFullScreen,
			&row.FallbackFormats, &row.Quality, &row.CanonicalDefinition, &row.SidecarDigest, &row.SidecarCount,
		); err != nil {
			return nil, fmt.Errorf("scan browser derivative policy: %w", err)
		}
		if _, wanted := expected[libraryID]; !wanted {
			return nil, invalidAutomaticV2Policy("browser policy query returned an unexpected library")
		}
		if _, duplicate := policies[libraryID]; duplicate {
			return nil, invalidAutomaticV2Policy("browser policy query returned a duplicate library")
		}
		policy, hasTypedPolicy, err := row.policy()
		if err != nil {
			return nil, err
		}
		if !hasTypedPolicy {
			return nil, ErrDerivativeTargetStale
		}
		negotiation, err := browserPreparationNegotiation(policy)
		if err != nil {
			return nil, invalidAutomaticV2Policy("browser negotiation fields are invalid: %v", err)
		}
		policies[libraryID] = browserDerivativePolicy{
			PolicyID: row.PolicyID, Negotiation: negotiation, Projection: derivativeNegotiationProjection(negotiation),
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate browser derivative policies: %w", err)
	}
	if len(policies) != len(expected) {
		return nil, fmt.Errorf("%w: browser derivative policy is missing", ErrConfigurationConflict)
	}
	return policies, nil
}

func loadTimelineDerivativeNegotiations(ctx context.Context, transaction pgx.Tx, items []TimelineItem) error {
	if len(items) == 0 {
		return nil
	}
	libraryIDs := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, exists := seen[item.LibraryID]; exists {
			continue
		}
		seen[item.LibraryID] = struct{}{}
		libraryIDs = append(libraryIDs, item.LibraryID)
	}
	// A library may deliberately be pending explicit activation. It remains
	// browsable, just without policy-derived media negotiation. Restrict the
	// policy loader to executable rows so its strict one-row-per-library
	// contract is retained for the scheduling path.
	rows, err := transaction.Query(ctx, `
		SELECT library_id::text
		FROM carlina.library_derivative_policy_executable_current
		WHERE library_id::text = ANY($1::text[])
	`, libraryIDs)
	if err != nil {
		return fmt.Errorf("list executable timeline derivative policies: %w", err)
	}
	executable := make([]string, 0, len(libraryIDs))
	for rows.Next() {
		var libraryID string
		if err := rows.Scan(&libraryID); err != nil {
			rows.Close()
			return fmt.Errorf("scan executable timeline derivative policy: %w", err)
		}
		executable = append(executable, libraryID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate executable timeline derivative policies: %w", err)
	}
	rows.Close()
	if len(executable) == 0 {
		return nil
	}
	policies, err := loadBrowserDerivativePolicies(ctx, transaction, executable)
	if err != nil {
		return err
	}
	for index := range items {
		policy, exists := policies[items[index].LibraryID]
		if !exists {
			continue
		}
		projection := policy.Projection
		items[index].DerivativeNegotiation = &projection
	}
	return nil
}

func derivativeNegotiationProjection(negotiation derivativepolicy.BrowserDerivativeNegotiation) DerivativeNegotiation {
	return DerivativeNegotiation{
		PolicyVersion:    negotiation.PolicyVersion,
		CatalogueFormats: outputFormatProjection(negotiation.CatalogueFormats),
		BrowsingFormats:  outputFormatProjection(negotiation.BrowsingFormats),
	}
}

func outputFormatProjection(formats []derivativepolicy.OutputFormat) []string {
	projected := make([]string, len(formats))
	for index, format := range formats {
		projected[index] = string(format)
	}
	return projected
}

// Preparation changes the read preference only. Policy identity and the pure
// versioned negotiation contract remain unchanged, including historical v2.
func browserPreparationNegotiation(policy derivativepolicy.Policy) (derivativepolicy.BrowserDerivativeNegotiation, error) {
	negotiation, err := derivativepolicy.DeriveBrowserDerivativeNegotiation(policy)
	if err != nil || policy.Version != derivativepolicy.Version {
		return negotiation, err
	}
	catalogue, browsing, err := derivativepolicy.PreparationFormatOrder(policy, derivativepolicy.PreparationFollowPolicy)
	if err != nil {
		return derivativepolicy.BrowserDerivativeNegotiation{}, err
	}
	negotiation.CatalogueFormats = catalogue
	negotiation.BrowsingFormats = browsing
	return negotiation, nil
}
