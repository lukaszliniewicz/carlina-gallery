package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
)

const derivativePregeneratePriority int16 = 850

var ErrUnsupportedDerivativeVariant = errors.New("derivative recipe or format is not available in the active policy")

type GalleryDerivative struct {
	ID        string `json:"id"`
	Recipe    string `json:"recipe"`
	Format    string `json:"format"`
	MediaType string `json:"media_type"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Bytes     int64  `json:"bytes"`
}

// DerivativeNegotiation is the safe policy projection a browser uses to
// select one allowed derivative format for a named recipe class. It contains
// no policy digest, storage, scheduler, or encoder details.
type DerivativeNegotiation struct {
	PolicyVersion    int      `json:"policy_version"`
	CatalogueFormats []string `json:"catalogue_formats"`
	BrowsingFormats  []string `json:"browsing_formats"`
}

type DerivativeRequest struct {
	Recipe  string   `json:"recipe"`
	Formats []string `json:"formats,omitempty"`
	// Intent is absent for the compatibility/default visible request. An
	// explicitly supplied intent must be one of the closed values accepted by
	// the active derivative-policy generation.
	Intent                   *string `json:"intent,omitempty"`
	ClientNegotiationVersion int     `json:"-"`
}

type DerivativeRequestItem struct {
	Format     string             `json:"format"`
	MediaType  string             `json:"media_type"`
	State      string             `json:"state"`
	Derivative *GalleryDerivative `json:"derivative,omitempty"`
}

type DerivativeRequestResult struct {
	AssetID    string                  `json:"asset_id"`
	RevisionID string                  `json:"revision_id"`
	Recipe     string                  `json:"recipe"`
	Created    bool                    `json:"created"`
	Items      []DerivativeRequestItem `json:"items"`
}

type requestedVariant struct {
	derivativeVariant
	Format    string
	MediaType string
}

// RequestDerivatives authorizes one current asset and converges requested
// named policy variants on durable jobs. Clients cannot supply dimensions,
// encoder settings, object keys, or arbitrary formats.
func (catalog *BrowserCatalog) RequestDerivatives(
	ctx context.Context,
	userID string,
	assetID string,
	request DerivativeRequest,
) (DerivativeRequestResult, error) {
	userID = strings.ToLower(strings.TrimSpace(userID))
	assetID = strings.ToLower(strings.TrimSpace(assetID))
	request.Recipe = strings.ToLower(strings.TrimSpace(request.Recipe))
	if !uuidPattern.MatchString(userID) || !uuidPattern.MatchString(assetID) {
		return DerivativeRequestResult{}, ErrNotFound
	}
	if !identifierPattern.MatchString(request.Recipe) {
		return DerivativeRequestResult{}, ErrUnsupportedDerivativeVariant
	}
	formats, err := normalizeRequestedFormats(request.Formats)
	if err != nil {
		return DerivativeRequestResult{}, err
	}

	transaction, err := catalog.pool.Begin(ctx)
	if err != nil {
		return DerivativeRequestResult{}, fmt.Errorf("begin derivative request: %w", err)
	}
	defer rollback(transaction)
	// Discover the authorized library without row locks. This only chooses the
	// canonical source lock; the authorization query below rechecks current state.
	var discoveredLibraryID string
	err = transaction.QueryRow(ctx, `
		SELECT asset.library_id::text
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id
		 AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active'
		  AND revision.state = 'ready'
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
	`, assetID, userID).Scan(&discoveredLibraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return DerivativeRequestResult{}, ErrNotFound
	}
	if err != nil {
		return DerivativeRequestResult{}, fmt.Errorf("identify derivative request library: %w", err)
	}
	// Source-backed assets take the binding lock before the helper can lock a
	// managed-local asset. Keep this before the full query's asset rowmarks.
	if _, err := lockDerivativeSourceBinding(ctx, transaction, assetID, discoveredLibraryID); errors.Is(err, ErrSourceAuthorityLost) || errors.Is(err, pgx.ErrNoRows) {
		return DerivativeRequestResult{}, ErrNotFound
	} else if err != nil {
		return DerivativeRequestResult{}, fmt.Errorf("lock derivative request source binding: %w", err)
	}

	revision := derivativeRevision{AssetID: assetID}
	var scope derivativePolicyScope
	err = transaction.QueryRow(ctx, `
		SELECT revision.revision_id::text, revision.library_id::text,
			asset.focal_revision, binding.binding_id::text, binding.generation,
			binding.policy_id::text, binding.policy_definition_digest
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id
		 AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.libraries AS library ON library.library_id = asset.library_id
		JOIN carlina.library_derivative_policy_executable_current AS binding ON binding.library_id = library.library_id
		JOIN carlina.stores AS store ON store.store_id = library.derivative_store_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = asset.library_id
		 AND membership.user_id = $2::uuid AND membership.state = 'active'
		JOIN carlina.users AS gallery_user
		  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
		WHERE asset.asset_id = $1::uuid AND asset.state = 'active'
		  AND revision.state = 'ready' AND store.state = 'active'
		  AND `+access.CurrentAssetSourceVisibilitySQL+`
		FOR SHARE OF asset, revision, current_revision_blob, library, store, membership, gallery_user
	`, assetID, userID).Scan(
		&revision.RevisionID, &revision.LibraryID, &revision.FocalRevision, &scope.BindingID, &scope.Generation, &scope.PolicyID, &scope.DefinitionDigest,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return DerivativeRequestResult{}, ErrNotFound
	}
	if err != nil {
		return DerivativeRequestResult{}, fmt.Errorf("authorize derivative request: %w", err)
	}
	// Do not let an unlocked discovery authorize a different library if an
	// asset's immutable library identity ever changes between the two queries.
	if revision.LibraryID != discoveredLibraryID {
		return DerivativeRequestResult{}, ErrNotFound
	}
	policies, err := loadBrowserDerivativePolicies(ctx, transaction, []string{revision.LibraryID})
	if err != nil {
		return DerivativeRequestResult{}, err
	}
	activePolicy, exists := policies[revision.LibraryID]
	if !exists || activePolicy.PolicyID != scope.PolicyID {
		return DerivativeRequestResult{}, fmt.Errorf("%w: browser derivative policy changed during authorization", ErrConfigurationConflict)
	}
	if activePolicy.Negotiation.PolicyVersion == derivativepolicy.Version {
		formats, err = browserRequestedV2Formats(request, formats, activePolicy.Negotiation)
		if err != nil {
			return DerivativeRequestResult{}, ErrUnsupportedDerivativeVariant
		}
	}
	requestPriority, err := derivativeRequestPriority(activePolicy.Negotiation.PolicyVersion, request.Intent)
	if err != nil {
		return DerivativeRequestResult{}, ErrUnsupportedDerivativeVariant
	}

	variants, err := loadRequestedVariants(ctx, transaction, scope.PolicyID, request.Recipe, formats)
	if err != nil {
		return DerivativeRequestResult{}, err
	}
	if len(variants) == 0 || (len(formats) > 0 && len(variants) != len(formats)) {
		return DerivativeRequestResult{}, ErrUnsupportedDerivativeVariant
	}

	variantIDs := make([]string, 0, len(variants))
	created := false
	for _, variant := range variants {
		if activePolicy.Negotiation.PolicyVersion == derivativepolicy.Version {
			variant.Priority = requestPriority
		}
		variantIDs = append(variantIDs, variant.ID)
		_, wasCreated, err := scheduleDerivativeAttempt(
			ctx, transaction, catalog.jobs, revision, variant.derivativeVariant, scope, 0,
		)
		if err != nil {
			return DerivativeRequestResult{}, fmt.Errorf("schedule requested media derivative: %w", err)
		}
		created = created || wasCreated
	}

	items, err := loadRequestedDerivativeStates(ctx, transaction, revision.RevisionID, variantIDs, scope)
	if err != nil {
		return DerivativeRequestResult{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return DerivativeRequestResult{}, fmt.Errorf("commit derivative request: %w", err)
	}
	return DerivativeRequestResult{
		AssetID: assetID, RevisionID: revision.RevisionID, Recipe: request.Recipe,
		Created: created, Items: items,
	}, nil
}

// derivativeRequestPriority keeps the established v1 request shape and
// scheduling priority intact. V3 admits only the two browser intents: an
// absent intent is visible, while pregenerate is deliberately below visible but
// above every automatic derivative request. The exact strings are closed so a
// future intent cannot silently acquire scheduling semantics.
func derivativeRequestPriority(policyVersion int, intent *string) (int16, error) {
	if policyVersion != derivativepolicy.Version {
		return 0, nil
	}
	if intent == nil || *intent == "visible" {
		return derivativeInteractivePriority, nil
	}
	if *intent == "pregenerate" {
		return derivativePregeneratePriority, nil
	}
	return 0, ErrUnsupportedDerivativeVariant
}

func browserRequestedV2Formats(
	request DerivativeRequest,
	formats []string,
	negotiation derivativepolicy.BrowserDerivativeNegotiation,
) ([]string, error) {
	if request.ClientNegotiationVersion == derivativepolicy.Version {
		if len(request.Formats) == 1 && len(formats) == 1 &&
			negotiation.AllowsRecipeFormat(request.Recipe, derivativepolicy.OutputFormat(formats[0])) {
			return formats, nil
		}
		return nil, ErrUnsupportedDerivativeVariant
	}
	if request.ClientNegotiationVersion != 0 {
		return nil, ErrUnsupportedDerivativeVariant
	}
	if len(formats) == 1 && negotiation.AllowsRecipeFormat(request.Recipe, derivativepolicy.OutputFormat(formats[0])) {
		// This also keeps a new same-origin client functional if an intermediary
		// strips the opt-in header; it still schedules exactly the requested item.
		return formats, nil
	}
	for _, format := range formats {
		if format == string(derivativepolicy.FormatJPEG) {
			// Cached pre-negotiation SPAs require a JPEG <img> fallback and ask for
			// all three historic formats. Translate that exact compatibility lane
			// to one JPEG instead of restoring the old three-encode fanout.
			return []string{format}, nil
		}
	}
	return nil, ErrUnsupportedDerivativeVariant
}

func normalizeRequestedFormats(values []string) ([]string, error) {
	if len(values) > 16 {
		return nil, ErrUnsupportedDerivativeVariant
	}
	seen := make(map[string]struct{}, len(values))
	formats := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.ToLower(strings.TrimSpace(value))
		if !identifierPattern.MatchString(value) {
			return nil, ErrUnsupportedDerivativeVariant
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		formats = append(formats, value)
	}
	sort.Strings(formats)
	return formats, nil
}

func loadRequestedVariants(
	ctx context.Context,
	transaction pgx.Tx,
	policyID string,
	recipe string,
	formats []string,
) ([]requestedVariant, error) {
	rows, err := transaction.Query(ctx, `
		SELECT variant.variant_id::text, variant.priority,
			recipe.recipe_key, format.format_key, format.media_type
		FROM carlina.derivative_variants AS variant
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		WHERE variant.policy_id = $1::uuid AND recipe.recipe_key = $2
		  AND (cardinality($3::text[]) = 0 OR format.format_key = ANY($3::text[]))
		ORDER BY format.sort_order, format.format_key
	`, policyID, recipe, formats)
	if err != nil {
		return nil, fmt.Errorf("list requested derivative variants: %w", err)
	}
	defer rows.Close()
	variants := make([]requestedVariant, 0, 4)
	for rows.Next() {
		var variant requestedVariant
		if err := rows.Scan(&variant.ID, &variant.Priority, &variant.RecipeKey, &variant.Format, &variant.MediaType); err != nil {
			return nil, fmt.Errorf("scan requested derivative variant: %w", err)
		}
		variants = append(variants, variant)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate requested derivative variants: %w", err)
	}
	return variants, nil
}

func loadRequestedDerivativeStates(
	ctx context.Context,
	transaction pgx.Tx,
	revisionID string,
	variantIDs []string,
	scope derivativePolicyScope,
) ([]DerivativeRequestItem, error) {
	rows, err := transaction.Query(ctx, `
		SELECT DISTINCT ON (variant.variant_id)
			format.format_key, format.media_type, COALESCE(job.state, operation_job.state),
			derivative.derivative_id::text, recipe.recipe_key,
			derivative.output_width, derivative.output_height, blob.byte_length
		FROM carlina.derivatives AS derivative
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id=derivative.revision_id AND revision.asset_id=derivative.asset_id
		 AND revision.library_id=derivative.library_id
		JOIN carlina.assets AS asset
		  ON asset.asset_id=revision.asset_id AND asset.library_id=revision.library_id
		 AND asset.current_revision_id=revision.revision_id
		JOIN carlina.derivative_variants AS variant ON variant.variant_id = derivative.variant_id
		JOIN carlina.derivative_recipes AS recipe
		  ON recipe.recipe_id = variant.recipe_id AND recipe.policy_id = variant.policy_id
		JOIN carlina.derivative_formats AS format
		  ON format.format_id = variant.format_id AND format.policy_id = variant.policy_id
		LEFT JOIN carlina.jobs AS job ON job.job_id = derivative.job_id
		LEFT JOIN carlina.derivative_operations AS operation
		  ON operation.operation_id = derivative.operation_id
		LEFT JOIN carlina.jobs AS operation_job ON operation_job.job_id = operation.job_id
		LEFT JOIN carlina.blobs AS blob
		  ON blob.blob_id = derivative.blob_id AND blob.state = 'available'
		WHERE derivative.revision_id = $1::uuid
		  AND revision.state='ready' AND asset.state='active'
		  AND derivative.source_focal_revision=asset.focal_revision
		  AND variant.variant_id::text = ANY($2::text[])
		  AND derivative.derivative_policy_binding_id = $3::uuid
		  AND derivative.derivative_policy_binding_generation = $4
		ORDER BY variant.variant_id, derivative.generation DESC
	`, revisionID, variantIDs, scope.BindingID, scope.Generation)
	if err != nil {
		return nil, fmt.Errorf("query requested derivative states: %w", err)
	}
	defer rows.Close()
	items := make([]DerivativeRequestItem, 0, len(variantIDs))
	for rows.Next() {
		var item DerivativeRequestItem
		var jobState, derivativeID, recipe string
		var width, height sql.NullInt32
		var bytes sql.NullInt64
		if err := rows.Scan(&item.Format, &item.MediaType, &jobState,
			&derivativeID, &recipe, &width, &height, &bytes); err != nil {
			return nil, fmt.Errorf("scan requested derivative state: %w", err)
		}
		if width.Valid && width.Int32 > 0 && height.Valid && height.Int32 > 0 && bytes.Valid && bytes.Int64 > 0 {
			// Operation members publish independently while their shared parent
			// remains running. An available attached blob is ready regardless of
			// whether later members in that operation are still being rendered.
			item.State = "ready"
			item.Derivative = &GalleryDerivative{
				ID: derivativeID, Recipe: recipe, Format: item.Format, MediaType: item.MediaType,
				Width: int(width.Int32), Height: int(height.Int32), Bytes: bytes.Int64,
			}
		} else {
			switch jobState {
			case "queued", "waiting":
				item.State = "queued"
			case "running":
				item.State = "processing"
			default:
				item.State = "failed"
			}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate requested derivative states: %w", err)
	}
	if len(items) != len(variantIDs) {
		return nil, fmt.Errorf("requested derivative state is incomplete")
	}
	sort.Slice(items, func(left, right int) bool { return items[left].Format < items[right].Format })
	return items, nil
}
