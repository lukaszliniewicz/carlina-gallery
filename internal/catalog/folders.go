package catalog

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"golang.org/x/text/unicode/norm"
)

const maximumFolderPage = 200

var ErrInvalidFolderQuery = errors.New("folder query is invalid")

// FolderOptions selects either the visible source roots or one safe,
// source-relative directory hierarchy.
type FolderOptions struct {
	LibraryIDs []string
	SourceID   string
	Path       string
	Limit      int
	Cursor     string
	Filter     CatalogFilter
	Expression *CatalogExpression
	// CaptureFactProjection is deliberately opt-in to preserve older browser
	// folder-item decoders during a rolling server/UI deployment.
	CaptureFactProjection   bool
	CaptureFactProjectionV2 bool
	CaptureFactProjectionV3 bool
}

type FolderPage struct {
	Sources     []FolderSource     `json:"sources"`
	Source      *FolderSource      `json:"source,omitempty"`
	Path        string             `json:"path"`
	Breadcrumbs []FolderBreadcrumb `json:"breadcrumbs"`
	Entries     []FolderEntry      `json:"entries"`
	NextCursor  string             `json:"next_cursor,omitempty"`
}

// FolderSource intentionally omits binding roots, connector identities, and
// every other management detail. ID is the opaque source-binding identity.
type FolderSource struct {
	ID          string `json:"source_id"`
	Kind        string `json:"kind"`
	LibraryID   string `json:"library_id"`
	LibraryName string `json:"library_name"`
	Label       string `json:"label"`
	PhotoCount  int64  `json:"photo_count"`
}

type FolderBreadcrumb struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type FolderEntry struct {
	Kind       string        `json:"kind"`
	Name       string        `json:"name"`
	Path       string        `json:"path"`
	PhotoCount int64         `json:"photo_count,omitempty"`
	Item       *TimelineItem `json:"item,omitempty"`
}

type folderCursor struct {
	Version   int    `json:"v"`
	Digest    string `json:"d"`
	Mode      string `json:"m"`
	Rank      int    `json:"r"`
	Name      string `json:"n"`
	LibraryID string `json:"l,omitempty"`
	SourceID  string `json:"s,omitempty"`
	AssetID   string `json:"a,omitempty"`
}

const folderCursorVersion = 12

func (catalog *BrowserCatalog) Folders(ctx context.Context, userID string, options FolderOptions) (FolderPage, error) {
	userID = strings.ToLower(strings.TrimSpace(userID))
	if !uuidPattern.MatchString(userID) {
		return FolderPage{}, ErrAccessDenied
	}
	normalized, err := normalizeFolderOptions(options)
	if err != nil {
		return FolderPage{}, err
	}

	mode := "sources"
	if normalized.SourceID != "" {
		mode = "entries"
	}
	transaction, err := catalog.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return FolderPage{}, fmt.Errorf("begin folders query: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := authorizeFolderLibraries(ctx, transaction, userID, normalized.LibraryIDs); err != nil {
		return FolderPage{}, err
	}

	page := FolderPage{
		Sources:     make([]FolderSource, 0),
		Path:        normalized.Path,
		Breadcrumbs: make([]FolderBreadcrumb, 0),
		Entries:     make([]FolderEntry, 0),
	}
	if normalized.SourceID == "" {
		dateScope, scopeErr := catalogCursorAuthorityScopeDigestWithExpression(ctx, transaction, userID, normalized.LibraryIDs, normalized.Filter, normalized.Expression)
		if scopeErr != nil {
			return FolderPage{}, scopeErr
		}
		digest, digestErr := folderQueryDigestWithFilterAndExpressionChecked(normalized.LibraryIDs, "", normalized.Path, mode, normalized.Filter, normalized.Expression, dateScope)
		if digestErr != nil {
			return FolderPage{}, fmt.Errorf("%w: catalog expression digest", ErrInvalidFolderQuery)
		}
		cursor, cursorErr := decodeFolderCursor(normalized.Cursor, digest, mode)
		if cursorErr != nil {
			return FolderPage{}, cursorErr
		}
		sources, hasMore, err := catalog.listFolderSources(ctx, transaction, userID, normalized.LibraryIDs, normalized.Filter, normalized.Expression, cursor, normalized.Limit)
		if err != nil {
			return FolderPage{}, err
		}
		page.Sources = sources
		if hasMore && len(sources) > 0 {
			last := sources[len(sources)-1]
			page.NextCursor = encodeFolderCursor(folderCursor{
				Digest: digest, Mode: mode,
				Rank: folderSourceRank(last.Kind), Name: last.LibraryName, LibraryID: last.LibraryID, SourceID: last.ID,
			})
		}
		if err := transaction.Commit(ctx); err != nil {
			return FolderPage{}, fmt.Errorf("commit folders query: %w", err)
		}
		return page, nil
	}

	source, err := catalog.folderSource(ctx, transaction, userID, normalized.LibraryIDs, normalized.SourceID, normalized.Filter, normalized.Expression)
	if err != nil {
		return FolderPage{}, err
	}
	page.Source = &source
	page.Breadcrumbs = folderBreadcrumbs(normalized.Path)
	dateScope, err := catalogCursorAuthorityScopeDigestWithExpression(ctx, transaction, userID, []string{source.LibraryID}, normalized.Filter, normalized.Expression)
	if err != nil {
		return FolderPage{}, err
	}
	digest, digestErr := folderQueryDigestWithFilterAndExpressionChecked([]string{source.LibraryID}, normalized.SourceID, normalized.Path, mode, normalized.Filter, normalized.Expression, dateScope)
	if digestErr != nil {
		return FolderPage{}, fmt.Errorf("%w: catalog expression digest", ErrInvalidFolderQuery)
	}
	cursor, err := decodeFolderCursor(normalized.Cursor, digest, mode)
	if err != nil {
		return FolderPage{}, err
	}
	entries, hasMore, err := catalog.folderEntries(ctx, transaction, userID, normalized.LibraryIDs, normalized.SourceID, normalized.Path, normalized.Filter, normalized.Expression, cursor, normalized.Limit, normalized.CaptureFactProjection, normalized.CaptureFactProjectionV2, normalized.CaptureFactProjectionV3)
	if err != nil {
		return FolderPage{}, err
	}
	page.Entries = entries
	if hasMore && len(entries) > 0 {
		last := entries[len(entries)-1]
		lastCursor := folderCursor{
			Digest: digest, Mode: mode,
			Rank: folderEntryRank(last.Kind), Name: last.Name,
		}
		if last.Item != nil {
			lastCursor.AssetID = last.Item.AssetID
		}
		page.NextCursor = encodeFolderCursor(lastCursor)
	}
	if err := transaction.Commit(ctx); err != nil {
		return FolderPage{}, fmt.Errorf("commit folders query: %w", err)
	}
	return page, nil
}

func normalizeFolderOptions(options FolderOptions) (FolderOptions, error) {
	if options.CaptureFactProjectionV3 {
		options.CaptureFactProjectionV2 = true
	}
	if options.CaptureFactProjectionV2 {
		options.CaptureFactProjection = true
	}
	if options.Limit == 0 {
		options.Limit = 60
	}
	if options.Limit < 1 || options.Limit > maximumFolderPage {
		return FolderOptions{}, fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidFolderQuery, maximumFolderPage)
	}
	libraryIDs, err := normalizeGalleryLibraryIDs(options.LibraryIDs)
	if err != nil {
		return FolderOptions{}, fmt.Errorf("%w: library selection", ErrInvalidFolderQuery)
	}
	options.LibraryIDs = libraryIDs
	options.SourceID = strings.ToLower(strings.TrimSpace(options.SourceID))
	if options.SourceID != "" && !uuidPattern.MatchString(options.SourceID) {
		return FolderOptions{}, fmt.Errorf("%w: source identity", ErrInvalidFolderQuery)
	}
	path, err := normalizeFolderPath(options.Path)
	if err != nil {
		return FolderOptions{}, err
	}
	if options.SourceID == "" && path != "/" {
		return FolderOptions{}, fmt.Errorf("%w: source path requires a source", ErrInvalidFolderQuery)
	}
	options.Path = path
	filter, err := NormalizeCatalogFilter(options.Filter)
	if err != nil {
		return FolderOptions{}, fmt.Errorf("%w: catalog filter", ErrInvalidFolderQuery)
	}
	options.Filter = filter
	if options.Expression != nil {
		if catalogFilterHasAnyPredicates(options.Filter) {
			return FolderOptions{}, fmt.Errorf("%w: catalog expression scalar filter", ErrInvalidFolderQuery)
		}
		expression, expressionErr := NormalizeCatalogExpression(*options.Expression)
		if expressionErr != nil {
			return FolderOptions{}, fmt.Errorf("%w: catalog expression", ErrInvalidFolderQuery)
		}
		options.Expression = &expression
	}
	options.Cursor = strings.TrimSpace(options.Cursor)
	return options, nil
}

// normalizeFolderPath mirrors source selection path normalization without
// importing internal/source (which already depends on catalog).
func normalizeFolderPath(value string) (string, error) {
	if value == "" {
		return "/", nil
	}
	if !utf8.ValidString(value) || !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") ||
		strings.Contains(value, "\\") || strings.ContainsRune(value, 0) {
		return "", fmt.Errorf("%w: path format", ErrInvalidFolderQuery)
	}
	if value != "/" {
		value = strings.TrimSuffix(value, "/")
	}
	if value == "/" {
		return "/", nil
	}
	segments := strings.Split(strings.TrimPrefix(value, "/"), "/")
	for index, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.IndexFunc(segment, unicode.IsControl) >= 0 {
			return "", fmt.Errorf("%w: path segment", ErrInvalidFolderQuery)
		}
		segments[index] = norm.NFC.String(segment)
	}
	canonical := "/" + strings.Join(segments, "/")
	if len(canonical) > 4096 {
		return "", fmt.Errorf("%w: path length", ErrInvalidFolderQuery)
	}
	return canonical, nil
}

func authorizeFolderLibraries(ctx context.Context, transaction pgx.Tx, userID string, libraryIDs []string) error {
	if len(libraryIDs) == 0 {
		return nil
	}
	var authorized int
	if err := transaction.QueryRow(ctx, `
		SELECT count(*)
		FROM carlina.library_memberships AS membership
		JOIN carlina.users AS gallery_user ON gallery_user.user_id = membership.user_id
		WHERE membership.user_id = $1::uuid AND membership.state = 'active'
		  AND gallery_user.state = 'active'
		  AND membership.library_id::text = ANY($2::text[])
	`, userID, libraryIDs).Scan(&authorized); err != nil {
		return fmt.Errorf("authorize folder libraries: %w", err)
	}
	if authorized != len(libraryIDs) {
		return ErrAccessDenied
	}
	return nil
}

// folderAuthorizedVisibleSourceAssetsSQL deliberately includes
// CurrentAssetSourceVisibilitySQL and binds the selected source row to the same
// live materialization and active policy facts. The latter prevents a malformed
// many-to-one source_assets graph from projecting a non-authoritative binding
// for an otherwise visible asset. It is intentionally an unfiltered source
// frontier: source identities and their ordinals must not change when a
// catalog predicate is selected, and effective capture-date hydration is
// deferred until after the selective catalog frontier.
const folderAuthorizedVisibleSourceAssetsSQLTemplate = `(
	SELECT DISTINCT asset.asset_id::text, revision.revision_id::text,
		library.library_id::text, library.name, revision.source_filename,
		revision.width, revision.height, asset.created_at,
		asset.focal_x, asset.focal_y,
		source_binding.source_binding_id::text AS source_id, source_binding.kind,
		source_selection_decision.normalized_path
	FROM __CARLINA_ASSET_FROM__
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = asset.current_revision_id
	 AND revision.asset_id = asset.asset_id
	 AND revision.library_id = asset.library_id
	JOIN carlina.blobs AS current_revision_blob
	  ON current_revision_blob.blob_id = revision.blob_id
	 AND current_revision_blob.library_id = revision.library_id
	JOIN carlina.libraries AS library ON library.library_id = asset.library_id
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	JOIN carlina.source_assets AS source_asset
	  ON source_asset.asset_id = asset.asset_id AND source_asset.library_id = asset.library_id
	JOIN carlina.source_objects AS source_object
	  ON source_object.source_object_id = source_asset.source_object_id
	 AND source_object.source_binding_id = source_asset.source_binding_id
	 AND source_object.library_id = source_asset.library_id
	JOIN carlina.source_materializations AS source_materialization
	  ON source_materialization.source_object_id = source_object.source_object_id
	 AND source_materialization.source_binding_id = source_asset.source_binding_id
	 AND source_materialization.asset_id = source_asset.asset_id
	 AND source_materialization.library_id = source_asset.library_id
	JOIN carlina.source_bindings AS source_binding
	  ON source_binding.source_binding_id = source_asset.source_binding_id
	 AND source_binding.library_id = source_asset.library_id
	JOIN carlina.source_selection_policies AS source_selection_policy
	  ON source_selection_policy.policy_id = source_binding.active_policy_id
	 AND source_selection_policy.source_binding_id = source_binding.source_binding_id
	JOIN carlina.source_selection_decisions AS source_selection_decision
	  ON source_selection_decision.source_object_id = source_object.source_object_id
	 AND source_selection_decision.policy_id = source_selection_policy.policy_id
	 AND source_selection_decision.source_binding_id = source_binding.source_binding_id
	LEFT JOIN carlina.source_grants AS source_grant
	  ON source_grant.source_grant_id = source_asset.source_grant_id
	 AND source_grant.connector_account_id = source_asset.connector_account_id
	 AND source_grant.library_id = source_asset.library_id
	LEFT JOIN carlina.connector_accounts AS connector_account
	  ON connector_account.connector_account_id = source_asset.connector_account_id
	LEFT JOIN carlina.users AS source_owner ON source_owner.user_id = connector_account.user_id
	LEFT JOIN carlina.library_memberships AS source_owner_membership
	  ON source_owner_membership.library_id = source_asset.library_id
	 AND source_owner_membership.user_id = connector_account.user_id
	LEFT JOIN carlina.users AS source_creator ON source_creator.user_id = source_binding.created_by
	LEFT JOIN carlina.library_memberships AS source_creator_membership
	  ON source_creator_membership.library_id = source_binding.library_id
	 AND source_creator_membership.user_id = source_binding.created_by
	WHERE asset.state = 'active' AND revision.state = 'ready'
	  AND ` + access.CurrentAssetSourceVisibilitySQL + `
	  AND (cardinality($2::text[]) = 0 OR asset.library_id = ANY($2::text[]::uuid[]))
	  AND source_object.state = 'active' AND source_object.mutation_state = 'active' AND NOT source_object.is_collection
	  AND source_materialization.state = 'cached'
	  AND source_materialization.revision_id = asset.current_revision_id
	  AND source_materialization.source_etag = source_object.etag
	  AND source_materialization.source_byte_length = source_object.content_length
	  AND source_materialization.source_media_type = source_object.media_type
	  AND source_binding.state = 'active'
	  AND source_selection_decision.action = 'include'
	  AND octet_length(source_selection_decision.normalized_path) BETWEEN 1 AND 4096
	  AND source_selection_decision.normalized_path LIKE '/%'
	  AND position(E'\\' IN source_selection_decision.normalized_path) = 0
	  AND source_selection_decision.normalized_path !~ '//'
	  AND source_selection_decision.normalized_path !~ E'(^|/)(\\.{1,2})(/|$)'
	  AND source_selection_decision.normalized_path !~ '[[:cntrl:]]'
	  AND (
		(source_binding.kind = 'nextcloud_dav'
		 AND source_binding.nextcloud_source_grant_id = source_grant.source_grant_id
		 AND source_grant.state = 'active'
		 AND connector_account.state = 'active'
		 AND source_owner.state = 'active'
		 AND source_owner_membership.state = 'active'
		 AND EXISTS (
			SELECT 1 FROM carlina.connector_credentials AS source_credential
			WHERE source_credential.connector_account_id = connector_account.connector_account_id
			  AND source_credential.secret_kind = 'app_password' AND source_credential.state = 'active'
		 ))
		OR
		(source_binding.kind = 'local_readonly' AND source_binding.runtime_available
		 AND source_creator.state = 'active' AND source_creator_membership.state = 'active'
		 AND source_creator_membership.role IN ('owner', 'manager', 'contributor'))
	  )
)
`

// folderAuthorizedVisibleSourceAssetsSQL returns the exact live source
// occurrence relation. The candidate form deliberately joins the compact
// current catalog frontier before any source graph work; both forms retain the
// same source/materialization/policy and canonical visibility proof.
func folderAuthorizedVisibleSourceAssetsSQL(candidate bool) string {
	assetFrom := "carlina.assets AS asset"
	if candidate {
		assetFrom = `catalog_filter_candidates AS candidate
	JOIN carlina.assets AS asset
	  ON asset.asset_id = candidate.asset_id
	 AND asset.library_id = candidate.library_id
	 AND asset.current_revision_id = candidate.revision_id`
	}
	return strings.Replace(folderAuthorizedVisibleSourceAssetsSQLTemplate, "__CARLINA_ASSET_FROM__", assetFrom, 1)
}

// folderVisibleSourceAssetsSQL preserves an unfiltered authorized relation for
// source identity/ordinal calculation, then applies the shared catalog filter
// before every count and entry projection. The caller supplies only fixed SQL
// placeholder positions; user values are always bound arguments.
func folderVisibleSourceAssetsSQL(patternFirst, captureAfter, captureBefore int, catalogFilter CatalogFilter, tagExact, tagBranch int) string {
	textArgument := catalogTextArgument(catalogFilter, tagExact)
	analysisTagArgument := catalogAnalysisTagArgument(catalogFilter, tagExact)
	albumArgument := 0
	if catalogFilterHasAlbumPredicate(catalogFilter) {
		albumArgument = tagExact
		tagExact++
		tagBranch++
	}
	filenameFilter := ""
	if patternFirst > 0 {
		filenameFilter = fmt.Sprintf(`
		AND lower(normalize(source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'
		AND lower(normalize(source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'
		AND lower(normalize(source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'
		AND lower(normalize(source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'`,
			patternFirst, patternFirst+1, patternFirst+2, patternFirst+3,
		)
	}
	captureFilter := ""
	if captureAfter > 0 {
		captureFilter = fmt.Sprintf(`
	WHERE ($%d::timestamptz IS NULL OR capture_effective.captured_at >= $%d::timestamptz)
	  AND ($%d::timestamptz IS NULL OR capture_effective.captured_at < $%d::timestamptz)`,
			captureAfter, captureAfter, captureBefore, captureBefore)
	}
	tagCTE := catalogTagMatchCTE(catalogFilter, 1, 2, tagExact, tagBranch)
	preferenceCTE := catalogPreferenceMatchCTE(catalogFilter, 1, 2)
	libraryPreferenceCTE := catalogLibraryPreferenceMatchCTE(catalogFilter, 1, 2)
	albumCTE := catalogAlbumMatchCTE(catalogFilter, 1, 2, albumArgument)
	projectionCTEs := ""
	if analysisCTE := catalogAnalysisTagMatchCTE(catalogFilter, 1, 2, analysisTagArgument); analysisCTE != "" {
		projectionCTEs += analysisCTE + ",\n"
	}
	if textCTE := catalogTextMatchCTE(catalogFilter, 1, 2, textArgument); textCTE != "" {
		projectionCTEs += textCTE + ",\n"
	}
	if albumCTE != "" {
		projectionCTEs += albumCTE + ",\n"
	}
	if tagCTE != "" {
		projectionCTEs += tagCTE + ",\n"
	}
	if preferenceCTE != "" {
		projectionCTEs += preferenceCTE + ",\n"
	}
	if libraryPreferenceCTE != "" {
		projectionCTEs += libraryPreferenceCTE + ",\n"
	}
	return `WITH RECURSIVE ` + projectionCTEs + `authorized_visible_source_assets AS ` + folderAuthorizedVisibleSourceAssetsSQL(false) + `,
filtered_authorized_source_assets AS MATERIALIZED (
	SELECT authorized.*
	FROM authorized_visible_source_assets AS authorized` + catalogAlbumMatchJoin(catalogFilter, "authorized.asset_id::uuid", "authorized.library_id::uuid") + catalogTagMatchJoin(catalogFilter, "authorized.asset_id::uuid", "authorized.revision_id::uuid", "authorized.library_id::uuid") + catalogTextMatchJoin(catalogFilter, "authorized.asset_id::uuid", "authorized.revision_id::uuid", "authorized.library_id::uuid") + catalogAnalysisTagMatchJoin(catalogFilter, "authorized.asset_id::uuid", "authorized.revision_id::uuid", "authorized.library_id::uuid") + catalogPreferenceMatchJoin(catalogFilter, "authorized.asset_id::uuid", "authorized.library_id::uuid") + catalogLibraryPreferenceMatchJoin(catalogFilter, "authorized.asset_id::uuid", "authorized.library_id::uuid") + `
	WHERE true` + filenameFilter + `
),
visible_source_assets AS (
	SELECT filtered.asset_id, filtered.revision_id, filtered.library_id,
		library.name, revision.source_filename, revision.width, revision.height,
		capture_effective.captured_at, asset.created_at,
		capture_effective.captured_local, capture_effective.capture_provenance,
		capture_effective.capture_timezone, capture_effective.precision,
		capture_effective.offset_minutes,
		COALESCE(capture_effective.captured_at, asset.created_at) AS sort_at,
		asset.focal_x, asset.focal_y,
		filtered.source_id, filtered.kind, filtered.normalized_path
	FROM filtered_authorized_source_assets AS filtered
	JOIN carlina.assets AS asset
	  ON asset.asset_id = filtered.asset_id::uuid
	 AND asset.library_id = filtered.library_id::uuid
	 AND asset.current_revision_id = filtered.revision_id::uuid
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = filtered.revision_id::uuid
	 AND revision.asset_id = filtered.asset_id::uuid
	 AND revision.library_id = filtered.library_id::uuid
	JOIN carlina.libraries AS library
	  ON library.library_id = filtered.library_id::uuid
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
` + effectiveCaptureDateSelectorSQL + captureFilter + `
)
`
}

// catalogFilterHasSelectiveFolderCandidate identifies predicates that can
// safely reduce current asset/revision identities before Folders traverses the
// comparatively expensive source-authority graph. Capture ranges deliberately
// remain downstream: unresolved local wall times must not enter UTC filtering.
func catalogFilterHasSelectiveFolderCandidate(filter CatalogFilter) bool {
	return catalogFilterHasAlbumPredicate(filter) || catalogFilterHasTagPredicates(filter) ||
		catalogFilterHasPrivatePreferencePredicates(filter) || catalogFilterHasLibraryPreferencePredicates(filter) ||
		len(filter.FilenameTerms) > 0 || filter.HasAnalysisPredicates()
}

func folderCandidateFilenameFilter(patternFirst int) string {
	if patternFirst == 0 {
		return ""
	}
	return fmt.Sprintf(`
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'
	  AND lower(normalize(revision.source_filename, NFC)) LIKE lower(normalize($%d::text, NFC)) ESCAPE '\'`,
		patternFirst, patternFirst+1, patternFirst+2, patternFirst+3)
}

// folderBindingAuthorizedSourceIdentitiesCTE proves an opaque source binding
// has at least one exact current visible occurrence without materializing its
// complete asset graph. The binding-level checks prevent source enumeration;
// the occurrence proof deliberately repeats the full source predicate used by
// Folders before an identity can affect a cursor ordinal or browser response.
func folderBindingAuthorizedSourceIdentitiesCTE() string {
	return `authorized_source_identities AS MATERIALIZED (
	SELECT source_binding.source_binding_id::text AS source_id, source_binding.kind,
		library.library_id::text AS library_id, library.name AS library_name
	FROM carlina.source_bindings AS source_binding
	JOIN carlina.libraries AS library ON library.library_id = source_binding.library_id
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = source_binding.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	WHERE source_binding.state = 'active'
	  AND (cardinality($2::text[]) = 0 OR source_binding.library_id::text = ANY($2::text[]))
	  AND (
		(source_binding.kind = 'nextcloud_dav' AND EXISTS (
			SELECT 1
			FROM carlina.source_grants AS source_grant
			JOIN carlina.connector_accounts AS connector_account
			  ON connector_account.connector_account_id = source_grant.connector_account_id
			JOIN carlina.users AS source_owner
			  ON source_owner.user_id = connector_account.user_id
			JOIN carlina.library_memberships AS source_owner_membership
			  ON source_owner_membership.library_id = source_grant.library_id
			 AND source_owner_membership.user_id = connector_account.user_id
			WHERE source_grant.source_grant_id = source_binding.nextcloud_source_grant_id
			  AND source_grant.library_id = source_binding.library_id
			  AND source_grant.state = 'active' AND connector_account.state = 'active'
			  AND source_owner.state = 'active' AND source_owner_membership.state = 'active'
			  AND EXISTS (
				SELECT 1 FROM carlina.connector_credentials AS source_credential
				WHERE source_credential.connector_account_id = connector_account.connector_account_id
				  AND source_credential.secret_kind = 'app_password' AND source_credential.state = 'active'
			  )
		))
		OR
		(source_binding.kind = 'local_readonly' AND source_binding.runtime_available AND EXISTS (
			SELECT 1
			FROM carlina.users AS source_creator
			JOIN carlina.library_memberships AS source_creator_membership
			  ON source_creator_membership.library_id = source_binding.library_id
			 AND source_creator_membership.user_id = source_binding.created_by
			WHERE source_creator.user_id = source_binding.created_by AND source_creator.state = 'active'
			  AND source_creator_membership.state = 'active'
			  AND source_creator_membership.role IN ('owner', 'manager', 'contributor')
		))
	  )
	  AND EXISTS (
		SELECT 1
		FROM carlina.source_assets AS source_asset
		JOIN carlina.assets AS asset
		  ON asset.asset_id = source_asset.asset_id AND asset.library_id = source_asset.library_id
		JOIN carlina.asset_revisions AS revision
		  ON revision.revision_id = asset.current_revision_id
		 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id
		JOIN carlina.blobs AS current_revision_blob
		  ON current_revision_blob.blob_id = revision.blob_id
		 AND current_revision_blob.library_id = revision.library_id
		JOIN carlina.source_objects AS source_object
		  ON source_object.source_object_id = source_asset.source_object_id
		 AND source_object.source_binding_id = source_asset.source_binding_id
		 AND source_object.library_id = source_asset.library_id
		JOIN carlina.source_materializations AS source_materialization
		  ON source_materialization.source_object_id = source_object.source_object_id
		 AND source_materialization.source_binding_id = source_asset.source_binding_id
		 AND source_materialization.asset_id = source_asset.asset_id
		 AND source_materialization.library_id = source_asset.library_id
		JOIN carlina.source_selection_policies AS source_selection_policy
		  ON source_selection_policy.policy_id = source_binding.active_policy_id
		 AND source_selection_policy.source_binding_id = source_binding.source_binding_id
		JOIN carlina.source_selection_decisions AS source_selection_decision
		  ON source_selection_decision.source_object_id = source_object.source_object_id
		 AND source_selection_decision.policy_id = source_selection_policy.policy_id
		 AND source_selection_decision.source_binding_id = source_binding.source_binding_id
		LEFT JOIN carlina.source_grants AS source_grant
		  ON source_grant.source_grant_id = source_asset.source_grant_id
		 AND source_grant.connector_account_id = source_asset.connector_account_id
		 AND source_grant.library_id = source_asset.library_id
		LEFT JOIN carlina.connector_accounts AS connector_account
		  ON connector_account.connector_account_id = source_asset.connector_account_id
		LEFT JOIN carlina.users AS source_owner ON source_owner.user_id = connector_account.user_id
		LEFT JOIN carlina.library_memberships AS source_owner_membership
		  ON source_owner_membership.library_id = source_asset.library_id
		 AND source_owner_membership.user_id = connector_account.user_id
		LEFT JOIN carlina.users AS source_creator ON source_creator.user_id = source_binding.created_by
		LEFT JOIN carlina.library_memberships AS source_creator_membership
		  ON source_creator_membership.library_id = source_binding.library_id
		 AND source_creator_membership.user_id = source_binding.created_by
		WHERE source_asset.source_binding_id = source_binding.source_binding_id
		  AND source_asset.library_id = source_binding.library_id
		  AND asset.state = 'active' AND revision.state = 'ready'
		  AND ` + access.CurrentAssetSourceVisibilitySQL + `
		  AND source_object.state = 'active' AND source_object.mutation_state = 'active' AND NOT source_object.is_collection
		  AND source_materialization.state = 'cached'
		  AND source_materialization.revision_id = asset.current_revision_id
		  AND source_materialization.source_etag = source_object.etag
		  AND source_materialization.source_byte_length = source_object.content_length
		  AND source_materialization.source_media_type = source_object.media_type
		  AND source_selection_decision.action = 'include'
		  AND octet_length(source_selection_decision.normalized_path) BETWEEN 1 AND 4096
		  AND source_selection_decision.normalized_path LIKE '/%'
		  AND position(E'\\' IN source_selection_decision.normalized_path) = 0
		  AND source_selection_decision.normalized_path !~ '//'
		  AND source_selection_decision.normalized_path !~ E'(^|/)(\\.{1,2})(/|$)'
		  AND source_selection_decision.normalized_path !~ '[[:cntrl:]]'
		  AND (
			(source_binding.kind = 'nextcloud_dav'
			 AND source_binding.nextcloud_source_grant_id = source_grant.source_grant_id
			 AND source_grant.state = 'active' AND connector_account.state = 'active'
			 AND source_owner.state = 'active' AND source_owner_membership.state = 'active'
			 AND EXISTS (
				SELECT 1 FROM carlina.connector_credentials AS source_credential
				WHERE source_credential.connector_account_id = connector_account.connector_account_id
				  AND source_credential.secret_kind = 'app_password' AND source_credential.state = 'active'
			 ))
			OR
			(source_binding.kind = 'local_readonly' AND source_binding.runtime_available
			 AND source_creator.state = 'active' AND source_creator_membership.state = 'active'
			 AND source_creator_membership.role IN ('owner', 'manager', 'contributor'))
		  )
	  )
)`
}

func folderSelectiveVisibleSourceAssetsSQL(patternFirst, captureAfter, captureBefore int, catalogFilter CatalogFilter, tagExact, tagBranch int, includeSourceIdentities bool) string {
	textArgument := catalogTextArgument(catalogFilter, tagExact)
	analysisTagArgument := catalogAnalysisTagArgument(catalogFilter, tagExact)
	albumArgument := 0
	if catalogFilterHasAlbumPredicate(catalogFilter) {
		albumArgument = tagExact
		tagExact++
		tagBranch++
	}
	projectionCTEs := ""
	for _, cte := range []string{
		catalogTextMatchCTE(catalogFilter, 1, 2, textArgument),
		catalogAnalysisTagMatchCTE(catalogFilter, 1, 2, analysisTagArgument),
		catalogAlbumMatchCTE(catalogFilter, 1, 2, albumArgument),
		catalogTagMatchCTE(catalogFilter, 1, 2, tagExact, tagBranch),
		catalogPreferenceMatchCTE(catalogFilter, 1, 2),
		catalogLibraryPreferenceMatchCTE(catalogFilter, 1, 2),
	} {
		if cte != "" {
			projectionCTEs += cte + ",\n"
		}
	}
	captureFilter := fmt.Sprintf(`
WHERE ($%d::timestamptz IS NULL OR capture_effective.captured_at >= $%d::timestamptz)
  AND ($%d::timestamptz IS NULL OR capture_effective.captured_at < $%d::timestamptz)`, captureAfter, captureAfter, captureBefore, captureBefore)
	identityCTE := ""
	if includeSourceIdentities {
		identityCTE = folderBindingAuthorizedSourceIdentitiesCTE() + ",\n"
	}
	return `WITH RECURSIVE ` + projectionCTEs + `catalog_filter_candidates AS MATERIALIZED (
	SELECT asset.asset_id, asset.library_id, revision.revision_id
	FROM carlina.assets AS asset
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = asset.current_revision_id
	 AND revision.asset_id = asset.asset_id AND revision.library_id = asset.library_id` +
		catalogAlbumMatchJoin(catalogFilter, "asset.asset_id", "asset.library_id") +
		catalogTagMatchJoin(catalogFilter, "asset.asset_id", "revision.revision_id", "asset.library_id") +
		catalogTextMatchJoin(catalogFilter, "asset.asset_id", "revision.revision_id", "asset.library_id") + catalogAnalysisTagMatchJoin(catalogFilter, "asset.asset_id", "revision.revision_id", "asset.library_id") +
		catalogPreferenceMatchJoin(catalogFilter, "asset.asset_id", "asset.library_id") +
		catalogLibraryPreferenceMatchJoin(catalogFilter, "asset.asset_id", "asset.library_id") + `
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
	WHERE asset.state = 'active' AND revision.state = 'ready'
	  AND (cardinality($2::text[]) = 0 OR asset.library_id = ANY($2::text[]::uuid[]))` + folderCandidateFilenameFilter(patternFirst) + `
),
` + identityCTE + `filtered_authorized_source_assets AS MATERIALIZED ` + folderAuthorizedVisibleSourceAssetsSQL(true) + `,
visible_source_assets AS (
	SELECT filtered.asset_id, filtered.revision_id, filtered.library_id,
		library.name, revision.source_filename, revision.width, revision.height,
		capture_effective.captured_at, asset.created_at,
		capture_effective.captured_local, capture_effective.capture_provenance,
		capture_effective.capture_timezone, capture_effective.precision,
		capture_effective.offset_minutes,
		COALESCE(capture_effective.captured_at, asset.created_at) AS sort_at,
		asset.focal_x, asset.focal_y,
		filtered.source_id, filtered.kind, filtered.normalized_path
	FROM filtered_authorized_source_assets AS filtered
	JOIN carlina.assets AS asset
	  ON asset.asset_id = filtered.asset_id::uuid
	 AND asset.library_id = filtered.library_id::uuid
	 AND asset.current_revision_id = filtered.revision_id::uuid
	JOIN carlina.asset_revisions AS revision
	  ON revision.revision_id = filtered.revision_id::uuid
	 AND revision.asset_id = filtered.asset_id::uuid
	 AND revision.library_id = filtered.library_id::uuid
	JOIN carlina.libraries AS library ON library.library_id = filtered.library_id::uuid
	JOIN carlina.library_memberships AS membership
	  ON membership.library_id = asset.library_id
	 AND membership.user_id = $1::uuid AND membership.state = 'active'
	JOIN carlina.users AS gallery_user
	  ON gallery_user.user_id = membership.user_id AND gallery_user.state = 'active'
` + effectiveCaptureDateSelectorSQL + captureFilter + `
)
`
}

func folderFoldersVisibleSourceAssetsSQL(patternFirst, captureAfter, captureBefore int, catalogFilter CatalogFilter, tagExact, tagBranch int, includeSourceIdentities bool) string {
	if catalogFilterHasSelectiveFolderCandidate(catalogFilter) {
		return folderSelectiveVisibleSourceAssetsSQL(patternFirst, captureAfter, captureBefore, catalogFilter, tagExact, tagBranch, includeSourceIdentities)
	}
	return folderVisibleSourceAssetsSQL(patternFirst, captureAfter, captureBefore, catalogFilter, tagExact, tagBranch)
}

// folderVisibleSourceAssetsSQLWithExpression layers the v1 expression over
// the already authorization-fenced source relation. Source identity discovery
// stays unfiltered; the OR only determines which otherwise visible assets
// contribute to counts and entries.
func folderVisibleSourceAssetsSQLWithExpression(base string, expression *CatalogExpression, firstArgument int) string {
	if expression == nil {
		return base
	}
	compiled := catalogExpressionCompiledSQL(expression, firstArgument,
		"candidate.source_filename", "candidate.captured_at", "candidate.asset_id::uuid", "candidate.revision_id::uuid", "candidate.library_id::uuid")
	base = catalogExpressionInjectCTEs(base, compiled.CTEs)
	base = strings.Replace(base, "\nvisible_source_assets AS (", "\nexpression_visible_source_assets AS (", 1)
	return strings.TrimSuffix(base, "\n") + `,
visible_source_assets AS (
	SELECT candidate.*
	FROM expression_visible_source_assets AS candidate
	WHERE true` + compiled.Predicate + `
)
`
}

func folderLegacyAuthorizedSourceIdentitiesCTE(catalogFilter CatalogFilter) string {
	if catalogFilterHasSelectiveFolderCandidate(catalogFilter) {
		return ""
	}
	return `,
authorized_source_identities AS (
	SELECT DISTINCT source_id, kind, library_id, name AS library_name
	FROM authorized_visible_source_assets
)`
}

func (catalog *BrowserCatalog) listFolderSources(ctx context.Context, transaction pgx.Tx, userID string,
	libraryIDs []string, filter CatalogFilter, expression *CatalogExpression, cursor *folderCursor, limit int,
) ([]FolderSource, bool, error) {
	var rank any
	var name, libraryID, sourceID any
	if cursor != nil {
		rank, name, libraryID, sourceID = cursor.Rank, cursor.Name, cursor.LibraryID, cursor.SourceID
	}
	patterns := catalogFilenameLikePatterns(filter)
	base := folderFoldersVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15, true)
	base = folderVisibleSourceAssetsSQLWithExpression(base, expression, 14+len(catalogPredicateArguments(filter)))
	rows, err := transaction.Query(ctx, base+folderLegacyAuthorizedSourceIdentitiesCTE(filter)+`
,
source_counts AS (
	SELECT source_id, kind, library_id, name AS library_name, count(DISTINCT asset_id)::bigint AS photo_count
	FROM visible_source_assets
	GROUP BY source_id, kind, library_id, name
),
numbered_authorized_source_identities AS (
	SELECT identity.*,
		row_number() OVER (PARTITION BY identity.kind ORDER BY identity.library_name, identity.library_id, identity.source_id) AS source_ordinal,
		CASE identity.kind WHEN 'nextcloud_dav' THEN 0 ELSE 1 END AS kind_rank
	FROM authorized_source_identities AS identity
),
numbered_sources AS (
	SELECT identity.source_id, identity.kind, identity.library_id, identity.library_name,
		counts.photo_count, identity.source_ordinal, identity.kind_rank
	FROM numbered_authorized_source_identities AS identity
	JOIN source_counts AS counts ON counts.source_id = identity.source_id
)
SELECT source_id, kind, library_id, library_name, photo_count, source_ordinal, kind_rank
FROM numbered_sources
WHERE $9::integer IS NULL
   OR (kind_rank, library_name, library_id, source_id) > ($9::integer, $10::text, $11::text, $12::text)
ORDER BY kind_rank, library_name, library_id, source_id
LIMIT $13
	`, append(append([]any{userID, libraryIDs, patterns[0], patterns[1], patterns[2], patterns[3], nullableTimelineTime(filter.CaptureAfter), nullableTimelineTime(filter.CaptureBefore), rank, name, libraryID, sourceID, limit + 1}, catalogPredicateArguments(filter)...), folderExpressionArguments(expression)...)...)
	if err != nil {
		return nil, false, fmt.Errorf("query folder sources: %w", err)
	}
	defer rows.Close()
	sources := make([]FolderSource, 0, limit+1)
	for rows.Next() {
		var source FolderSource
		var ordinal int64
		var kindRank int
		if err := rows.Scan(&source.ID, &source.Kind, &source.LibraryID, &source.LibraryName,
			&source.PhotoCount, &ordinal, &kindRank); err != nil {
			return nil, false, fmt.Errorf("scan folder source: %w", err)
		}
		source.Label = folderSourceLabel(source.Kind, ordinal)
		sources = append(sources, source)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate folder sources: %w", err)
	}
	hasMore := len(sources) > limit
	if hasMore {
		sources = sources[:limit]
	}
	return sources, hasMore, nil
}

func (catalog *BrowserCatalog) folderSource(ctx context.Context, transaction pgx.Tx, userID string,
	libraryIDs []string, sourceID string, filter CatalogFilter, expression *CatalogExpression,
) (FolderSource, error) {
	var source FolderSource
	var ordinal int64
	patterns := catalogFilenameLikePatterns(filter)
	base := folderFoldersVisibleSourceAssetsSQL(4, 8, 9, filter, 10, 11, true)
	base = folderVisibleSourceAssetsSQLWithExpression(base, expression, 10+len(catalogPredicateArguments(filter)))
	err := transaction.QueryRow(ctx, base+folderLegacyAuthorizedSourceIdentitiesCTE(filter)+`
,
source_counts AS (
	SELECT source_id, kind, library_id, name AS library_name, count(DISTINCT asset_id)::bigint AS photo_count
	FROM visible_source_assets
	GROUP BY source_id, kind, library_id, name
),
numbered_authorized_source_identities AS (
	SELECT identity.*,
		row_number() OVER (PARTITION BY identity.kind ORDER BY identity.library_name, identity.library_id, identity.source_id) AS source_ordinal
	FROM authorized_source_identities AS identity
),
numbered_sources AS (
	SELECT identity.source_id, identity.kind, identity.library_id, identity.library_name,
		COALESCE(counts.photo_count, 0)::bigint AS photo_count, identity.source_ordinal
	FROM numbered_authorized_source_identities AS identity
	LEFT JOIN source_counts AS counts ON counts.source_id = identity.source_id
)
SELECT source_id, kind, library_id, library_name, photo_count, source_ordinal
FROM numbered_sources
WHERE source_id = $3::text
	`, append(append([]any{userID, libraryIDs, sourceID, patterns[0], patterns[1], patterns[2], patterns[3], nullableTimelineTime(filter.CaptureAfter), nullableTimelineTime(filter.CaptureBefore)}, catalogPredicateArguments(filter)...), folderExpressionArguments(expression)...)...).Scan(&source.ID, &source.Kind, &source.LibraryID, &source.LibraryName,
		&source.PhotoCount, &ordinal)
	if errors.Is(err, pgx.ErrNoRows) {
		return FolderSource{}, ErrAccessDenied
	}
	if err != nil {
		return FolderSource{}, fmt.Errorf("authorize folder source: %w", err)
	}
	source.Label = folderSourceLabel(source.Kind, ordinal)
	return source, nil
}

func (catalog *BrowserCatalog) folderEntries(ctx context.Context, transaction pgx.Tx, userID string,
	libraryIDs []string, sourceID, path string, filter CatalogFilter, expression *CatalogExpression, cursor *folderCursor, limit int,
	captureFactProjection, captureFactProjectionV2, captureFactProjectionV3 bool,
) ([]FolderEntry, bool, error) {
	var rank any
	var name, assetID any
	if cursor != nil {
		rank, name, assetID = cursor.Rank, cursor.Name, cursor.AssetID
	}
	patterns := catalogFilenameLikePatterns(filter)
	base := folderFoldersVisibleSourceAssetsSQL(9, 13, 14, filter, 15, 16, false)
	base = folderVisibleSourceAssetsSQLWithExpression(base, expression, 15+len(catalogPredicateArguments(filter)))
	rows, err := transaction.Query(ctx, base+`
,
descendants AS (
	SELECT visible_source_assets.*,
		CASE WHEN $4::text = '/' THEN substr(normalized_path, 2)
			 ELSE substr(normalized_path, length($4::text) + 2)
		END AS tail
	FROM visible_source_assets
	WHERE source_id = $3::text
	  AND (
		$4::text = '/'
		OR left(normalized_path, length($4::text) + 1) = $4::text || '/'
	  )
),
folder_entries AS (
	SELECT
		CASE WHEN $4::text = '/' THEN '/' || split_part(tail, '/', 1)
			 ELSE $4::text || '/' || split_part(tail, '/', 1)
		END AS path,
		split_part(tail, '/', 1) AS name,
		count(DISTINCT asset_id)::bigint AS photo_count
	FROM descendants
	WHERE position('/' IN tail) > 0
	GROUP BY 1, 2
),
all_entries AS (
	SELECT 0 AS kind_rank, 'folder'::text AS kind, name, path, photo_count,
		''::text AS asset_id, NULL::text AS revision_id, NULL::text AS library_id,
		NULL::text AS library_name, NULL::text AS filename, NULL::integer AS width,
		NULL::integer AS height, NULL::timestamptz AS captured_at,
		NULL::timestamptz AS created_at, NULL::timestamp without time zone AS captured_local,
		NULL::text AS capture_provenance, NULL::text AS capture_timezone, NULL::text AS precision,
		NULL::smallint AS offset_minutes,
		NULL::timestamptz AS sort_at,
		NULL::double precision AS focal_x, NULL::double precision AS focal_y
	FROM folder_entries
	UNION ALL
	SELECT 1 AS kind_rank, 'photo'::text AS kind, tail AS name,
		normalized_path AS path, 0::bigint AS photo_count,
		asset_id, revision_id, library_id, name AS library_name, source_filename, width, height,
		captured_at, created_at, captured_local, capture_provenance, capture_timezone, precision, offset_minutes, sort_at, focal_x, focal_y
	FROM descendants
	WHERE position('/' IN tail) = 0 AND tail <> ''
)
SELECT kind_rank, kind, name, path, photo_count, asset_id, revision_id, library_id, library_name,
	filename, width, height, captured_at, created_at, captured_local, capture_provenance, capture_timezone, precision, offset_minutes, sort_at, focal_x, focal_y
FROM all_entries
WHERE $5::integer IS NULL
   OR (kind_rank, name, asset_id) > ($5::integer, $6::text, $7::text)
ORDER BY kind_rank, name, asset_id
LIMIT $8
	`, append(append([]any{userID, libraryIDs, sourceID, path, rank, name, assetID, limit + 1, patterns[0], patterns[1], patterns[2], patterns[3], nullableTimelineTime(filter.CaptureAfter), nullableTimelineTime(filter.CaptureBefore)}, catalogPredicateArguments(filter)...), folderExpressionArguments(expression)...)...)
	if err != nil {
		return nil, false, fmt.Errorf("query folder entries: %w", err)
	}
	defer rows.Close()
	entries := make([]FolderEntry, 0, limit+1)
	for rows.Next() {
		entry, err := scanFolderEntry(rows, captureFactProjection, captureFactProjectionV2, captureFactProjectionV3)
		if err != nil {
			return nil, false, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate folder entries: %w", err)
	}
	hasMore := len(entries) > limit
	if hasMore {
		entries = entries[:limit]
	}
	if err := loadFolderEntryDerivatives(ctx, transaction, entries); err != nil {
		return nil, false, err
	}
	return entries, hasMore, nil
}

func scanFolderEntry(rows pgx.Rows, captureFactProjection, captureFactProjectionV2, captureFactProjectionV3 bool) (FolderEntry, error) {
	var (
		kindRank            int
		photoCount          int64
		entry               FolderEntry
		assetID, revisionID pgtype.Text
		libraryID           pgtype.Text
		libraryName         pgtype.Text
		filename            pgtype.Text
		width, height       pgtype.Int4
		capturedAt          pgtype.Timestamptz
		capturedLocal       pgtype.Timestamp
		captureProvenance   pgtype.Text
		captureTimezone     pgtype.Text
		capturePrecision    pgtype.Text
		captureOffset       pgtype.Int2
		createdAt, sortAt   pgtype.Timestamptz
		focalX, focalY      pgtype.Float8
	)
	if err := rows.Scan(&kindRank, &entry.Kind, &entry.Name, &entry.Path, &photoCount,
		&assetID, &revisionID, &libraryID, &libraryName, &filename, &width, &height,
		&capturedAt, &createdAt, &capturedLocal, &captureProvenance, &captureTimezone, &capturePrecision, &captureOffset, &sortAt, &focalX, &focalY); err != nil {
		return FolderEntry{}, fmt.Errorf("scan folder entry: %w", err)
	}
	if kindRank == 0 && entry.Kind == "folder" {
		entry.PhotoCount = photoCount
		return entry, nil
	}
	if kindRank != 1 || entry.Kind != "photo" || !assetID.Valid || !revisionID.Valid || !libraryID.Valid ||
		!libraryName.Valid || !filename.Valid || !width.Valid || !height.Valid || !createdAt.Valid || !sortAt.Valid ||
		!focalX.Valid || !focalY.Valid {
		return FolderEntry{}, fmt.Errorf("scan folder entry: invalid photo projection")
	}
	item := TimelineItem{
		AssetID: assetID.String, RevisionID: revisionID.String, LibraryID: libraryID.String, LibraryName: libraryName.String,
		Filename: filename.String, Width: int(width.Int32), Height: int(height.Int32), CreatedAt: createdAt.Time,
		SortAt: sortAt.Time, FocalX: focalX.Float64, FocalY: focalY.Float64, Derivatives: make([]GalleryDerivative, 0),
		DateBasis: timelineItemDateImportFallback, CaptureRank: 1,
	}
	if capturedAt.Valid {
		captured := capturedAt.Time
		item.CapturedAt = &captured
		item.DateBasis = timelineItemDateCapture
		item.CaptureRank = 0
	}
	projectionAllowed := captureProvenance.Valid && captureFactProjectionAllowed(
		captureProvenance.String, captureFactProjectionV2, captureFactProjectionV3,
	)
	if captureFactProjection && capturedLocal.Valid && projectionAllowed {
		item.CapturedLocal = capturedLocal.Time.Format("2006-01-02T15:04:05.999999999")
	}
	if captureFactProjection && projectionAllowed {
		item.CaptureProvenance = captureProvenance.String
	}
	if captureFactProjectionV2 && projectionAllowed && captureTimezone.Valid {
		item.CaptureTimezone = captureTimezone.String
	}
	if captureFactProjectionV2 && projectionAllowed && capturePrecision.Valid {
		item.CapturePrecision = capturePrecision.String
	}
	if captureFactProjectionV3 && projectionAllowed && captureOffset.Valid {
		offset := captureOffset.Int16
		item.CaptureOffsetMinutes = &offset
	}
	entry.Item = &item
	return entry, nil
}

func loadFolderEntryDerivatives(ctx context.Context, transaction pgx.Tx, entries []FolderEntry) error {
	items := make([]TimelineItem, 0, len(entries))
	entryIndexes := make([]int, 0, len(entries))
	for index := range entries {
		if entries[index].Item == nil {
			continue
		}
		items = append(items, *entries[index].Item)
		entryIndexes = append(entryIndexes, index)
	}
	if err := loadTimelineDerivatives(ctx, transaction, items); err != nil {
		return err
	}
	for itemIndex, entryIndex := range entryIndexes {
		item := items[itemIndex]
		entries[entryIndex].Item = &item
	}
	return nil
}

func folderBreadcrumbs(path string) []FolderBreadcrumb {
	if path == "/" {
		return []FolderBreadcrumb{}
	}
	breadcrumbs := make([]FolderBreadcrumb, 0, strings.Count(path, "/"))
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	current := ""
	for _, part := range parts {
		current += "/" + part
		breadcrumbs = append(breadcrumbs, FolderBreadcrumb{Name: part, Path: current})
	}
	return breadcrumbs
}

func folderSourceLabel(kind string, ordinal int64) string {
	if kind == "local_readonly" {
		return fmt.Sprintf("Local source %d", ordinal)
	}
	return fmt.Sprintf("Nextcloud source %d", ordinal)
}

func folderSourceRank(kind string) int {
	if kind == "local_readonly" {
		return 1
	}
	return 0
}

func folderEntryRank(kind string) int {
	if kind == "folder" {
		return 0
	}
	return 1
}

func folderQueryDigest(libraryIDs []string, sourceID, path, mode string, scopes ...string) string {
	return folderQueryDigestWithFilter(libraryIDs, sourceID, path, mode, CatalogFilter{}, scopes...)
}

func folderQueryDigestWithFilter(libraryIDs []string, sourceID, path, mode string, filter CatalogFilter, scopes ...string) string {
	return folderQueryDigestWithFilterAndExpression(libraryIDs, sourceID, path, mode, filter, nil, scopes...)
}

func folderQueryDigestWithFilterAndExpression(libraryIDs []string, sourceID, path, mode string, filter CatalogFilter, expression *CatalogExpression, scopes ...string) string {
	digest, err := folderQueryDigestWithFilterAndExpressionChecked(libraryIDs, sourceID, path, mode, filter, expression, scopes...)
	if err != nil {
		return ""
	}
	return digest
}

func folderQueryDigestWithFilterAndExpressionChecked(libraryIDs []string, sourceID, path, mode string, filter CatalogFilter, expression *CatalogExpression, scopes ...string) (string, error) {
	policyScope := ""
	if len(scopes) == 1 {
		policyScope = scopes[0]
	}
	expressionDigest, err := catalogExpressionDigestPart(expression)
	if err != nil {
		return "", err
	}
	document := strings.Join([]string{"folders-v12", effectiveCaptureDateSelectorVersion, mode, strings.Join(libraryIDs, ","), sourceID, path,
		strings.Join(catalogFilterDigestParts(filter), "\x00"), expressionDigest, policyScope}, "\x00")
	digest := sha256.Sum256([]byte(document))
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

func encodeFolderCursor(cursor folderCursor) string {
	cursor.Version = folderCursorVersion
	document, err := json.Marshal(cursor)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(document)
}

func decodeFolderCursor(value, expectedDigest, expectedMode string) (*folderCursor, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) == 0 || len(decoded) > 16_384 {
		return nil, fmt.Errorf("%w: cursor encoding", ErrInvalidFolderQuery)
	}
	decoder := json.NewDecoder(strings.NewReader(string(decoded)))
	decoder.DisallowUnknownFields()
	var cursor folderCursor
	if !utf8.Valid(decoded) {
		return nil, fmt.Errorf("%w: cursor document", ErrInvalidFolderQuery)
	}
	if err := decoder.Decode(&cursor); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, fmt.Errorf("%w: cursor document", ErrInvalidFolderQuery)
	}
	if cursor.Version != folderCursorVersion || cursor.Mode != expectedMode ||
		subtle.ConstantTimeCompare([]byte(cursor.Digest), []byte(expectedDigest)) != 1 ||
		cursor.Rank < 0 || cursor.Rank > 1 || cursor.Name == "" || !utf8.ValidString(cursor.Name) ||
		strings.IndexFunc(cursor.Name, unicode.IsControl) >= 0 || len(cursor.Name) > 4096 {
		return nil, fmt.Errorf("%w: cursor scope", ErrInvalidFolderQuery)
	}
	switch expectedMode {
	case "sources":
		if cursor.AssetID != "" || !uuidPattern.MatchString(cursor.LibraryID) || !uuidPattern.MatchString(cursor.SourceID) ||
			(cursor.Rank == 0 && cursor.SourceID == "") {
			return nil, fmt.Errorf("%w: source cursor", ErrInvalidFolderQuery)
		}
	case "entries":
		if cursor.LibraryID != "" || cursor.SourceID != "" ||
			(cursor.Rank == 0 && cursor.AssetID != "") ||
			(cursor.Rank == 1 && !uuidPattern.MatchString(cursor.AssetID)) {
			return nil, fmt.Errorf("%w: entry cursor", ErrInvalidFolderQuery)
		}
	default:
		return nil, fmt.Errorf("%w: cursor mode", ErrInvalidFolderQuery)
	}
	return &cursor, nil
}
