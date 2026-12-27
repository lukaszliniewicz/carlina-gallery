package catalog

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	folderTestLibraryA = "00000000-0000-4000-8000-000000000101"
	folderTestLibraryB = "00000000-0000-4000-8000-000000000102"
	folderTestSourceA  = "00000000-0000-4000-8000-000000000103"
	folderTestSourceB  = "00000000-0000-4000-8000-000000000104"
	folderTestAsset    = "00000000-0000-4000-8000-000000000105"
)

// folderDescendantTail mirrors the literal component-boundary rule in the
// descendants CTE so wildcard-shaped names remain regression-testable without
// a PostgreSQL fixture.
func folderDescendantTail(path, normalizedPath string) (string, bool) {
	if path == "/" {
		if !strings.HasPrefix(normalizedPath, "/") || len(normalizedPath) < 2 {
			return "", false
		}
		return normalizedPath[1:], true
	}
	prefix := path + "/"
	if !strings.HasPrefix(normalizedPath, prefix) || len(normalizedPath) == len(prefix) {
		return "", false
	}
	return normalizedPath[len(prefix):], true
}

func TestNormalizeFolderOptionsCanonicalizesSafeRelativePath(t *testing.T) {
	t.Parallel()

	options, err := normalizeFolderOptions(FolderOptions{
		LibraryIDs: []string{strings.ToUpper(folderTestLibraryB), folderTestLibraryA, folderTestLibraryA},
		SourceID:   strings.ToUpper(folderTestSourceA),
		Path:       "/Photos/Carlin\u0061\u0301/",
	})
	if err != nil {
		t.Fatal(err)
	}
	if options.Limit != 60 || options.SourceID != folderTestSourceA || options.Path != "/Photos/Carliná" ||
		len(options.LibraryIDs) != 2 || options.LibraryIDs[0] != folderTestLibraryA || options.LibraryIDs[1] != folderTestLibraryB {
		t.Fatalf("normalizeFolderOptions() = %+v", options)
	}

	for _, path := range []string{"Photos", "//Photos", "/Photos//Trips", "/Photos/.", "/Photos/..", "/Photos\\Trips", "/Photos/\nTrips", "/" + strings.Repeat("a", 4096)} {
		_, err := normalizeFolderOptions(FolderOptions{SourceID: folderTestSourceA, Path: path})
		if !errors.Is(err, ErrInvalidFolderQuery) {
			t.Errorf("normalizeFolderOptions(path=%q) error = %v, want ErrInvalidFolderQuery", path, err)
		}
	}
	if _, err := normalizeFolderOptions(FolderOptions{Path: "/Photos"}); !errors.Is(err, ErrInvalidFolderQuery) {
		t.Fatalf("path without source error = %v, want ErrInvalidFolderQuery", err)
	}
}

func TestNormalizeFolderOptionsMakesV3AnExplicitSuperset(t *testing.T) {
	t.Parallel()

	options, err := normalizeFolderOptions(FolderOptions{CaptureFactProjectionV3: true})
	if err != nil {
		t.Fatal(err)
	}
	if !options.CaptureFactProjection || !options.CaptureFactProjectionV2 || !options.CaptureFactProjectionV3 {
		t.Fatalf("normalized projection = %+v", options)
	}
}

func TestNormalizeFolderOptionsRejectsExpressionWithAnyScalarFilter(t *testing.T) {
	t.Parallel()
	expression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{FilenameTerms: []string{"alpha"}}, {FilenameTerms: []string{"bravo"}}}}}
	after := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)
	for _, filter := range []CatalogFilter{
		{FilenameTerms: []string{"scalar"}}, {CaptureAfter: &after}, {ExactTagNodeIDs: []string{expressionTagA}}, {TagBranchNodeIDs: []string{expressionTagB}},
		{AlbumID: "00000000-0000-4000-8000-000000000401"}, {Favorite: true}, {RatingMin: 3}, {LibraryFavorite: true}, {LibraryRatingMin: 4},
	} {
		if _, err := normalizeFolderOptions(FolderOptions{Expression: &expression, Filter: filter}); !errors.Is(err, ErrInvalidFolderQuery) {
			t.Errorf("expression/filter=%+v error=%v, want invalid", filter, err)
		}
	}
}

func TestFolderCursorIsStrictAndQueryBound(t *testing.T) {
	t.Parallel()

	digest := folderQueryDigest([]string{folderTestLibraryA}, folderTestSourceA, "/Trips", "entries")
	if folderQueryDigest([]string{folderTestLibraryA}, folderTestSourceA, "/Trips", "entries", "policy-scope-a") ==
		folderQueryDigest([]string{folderTestLibraryA}, folderTestSourceA, "/Trips", "entries", "policy-scope-b") ||
		folderQueryDigest([]string{folderTestLibraryA}, folderTestSourceA, "/Trips", "entries", "policy-scope-a") == digest {
		t.Fatal("folder digest did not bind the capture-date authority scope")
	}
	encoded := encodeFolderCursor(folderCursor{
		Digest: digest, Mode: "entries", Rank: 1, Name: "lake.jpg", AssetID: folderTestAsset,
	})
	decoded, err := decodeFolderCursor(encoded, digest, "entries")
	if err != nil || decoded == nil || decoded.AssetID != folderTestAsset || decoded.Name != "lake.jpg" {
		t.Fatalf("decodeFolderCursor() = %+v, %v", decoded, err)
	}

	for _, test := range []struct {
		name   string
		digest string
		mode   string
	}{
		{name: "source", digest: folderQueryDigest([]string{folderTestLibraryA}, folderTestSourceB, "/Trips", "entries"), mode: "entries"},
		{name: "path", digest: folderQueryDigest([]string{folderTestLibraryA}, folderTestSourceA, "/Elsewhere", "entries"), mode: "entries"},
		{name: "library", digest: folderQueryDigest([]string{folderTestLibraryB}, folderTestSourceA, "/Trips", "entries"), mode: "entries"},
		{name: "mode", digest: folderQueryDigest([]string{folderTestLibraryA}, folderTestSourceA, "/Trips", "sources"), mode: "sources"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := decodeFolderCursor(encoded, test.digest, test.mode); !errors.Is(err, ErrInvalidFolderQuery) {
				t.Fatalf("cross-query cursor error = %v, want ErrInvalidFolderQuery", err)
			}
		})
	}

	oldVersion := base64.RawURLEncoding.EncodeToString([]byte(`{"v":10,"d":"` + digest + `","m":"entries","r":1,"n":"lake.jpg","a":"` + folderTestAsset + `"}`))
	if _, err := decodeFolderCursor(oldVersion, digest, "entries"); !errors.Is(err, ErrInvalidFolderQuery) {
		t.Fatalf("old cursor version error = %v, want ErrInvalidFolderQuery", err)
	}
	unknownField := base64.RawURLEncoding.EncodeToString([]byte(`{"v":2,"d":"` + digest + `","m":"entries","r":1,"n":"lake.jpg","a":"` + folderTestAsset + `","x":true}`))
	if _, err := decodeFolderCursor(unknownField, digest, "entries"); !errors.Is(err, ErrInvalidFolderQuery) {
		t.Fatalf("unknown cursor field error = %v, want ErrInvalidFolderQuery", err)
	}
	for _, name := range []string{"", "lake\n.jpg"} {
		encoded := encodeFolderCursor(folderCursor{
			Digest: digest, Mode: "entries", Rank: 1, Name: name, AssetID: folderTestAsset,
		})
		if _, err := decodeFolderCursor(encoded, digest, "entries"); !errors.Is(err, ErrInvalidFolderQuery) {
			t.Errorf("cursor name %q error = %v, want ErrInvalidFolderQuery", name, err)
		}
	}
}

func TestFolderDigestBindsCatalogFilter(t *testing.T) {
	t.Parallel()
	base := folderQueryDigestWithFilter([]string{folderTestLibraryA}, folderTestSourceA, "/", "entries", CatalogFilter{})
	filtered := folderQueryDigestWithFilter([]string{folderTestLibraryA}, folderTestSourceA, "/", "entries", CatalogFilter{FilenameTerms: []string{"carlina"}})
	if base == filtered {
		t.Fatal("folder cursor digest did not bind catalog filter")
	}
	albumFiltered := folderQueryDigestWithFilter([]string{folderTestLibraryA}, folderTestSourceA, "/", "entries", CatalogFilter{AlbumID: "00000000-0000-4000-8000-000000000401"})
	if base == albumFiltered || filtered == albumFiltered {
		t.Fatal("folder cursor digest did not independently bind album identity")
	}
}

func TestFolderExpressionBindsV7DigestAndFencesAfterSourceAuthorization(t *testing.T) {
	t.Parallel()
	expression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: []string{"carlina"}, TagIDs: []string{"00000000-0000-4000-8000-000000000201"}},
		{CaptureAfter: folderTestExpressionTime()},
	}}}
	normalized, err := normalizeFolderOptions(FolderOptions{SourceID: folderTestSourceA, Expression: &expression})
	if err != nil || normalized.Expression == nil {
		t.Fatalf("normalize folder expression = %+v, %v", normalized, err)
	}
	if folderQueryDigestWithFilterAndExpression([]string{folderTestLibraryA}, folderTestSourceA, "/", "entries", CatalogFilter{}, normalized.Expression) ==
		folderQueryDigestWithFilter([]string{folderTestLibraryA}, folderTestSourceA, "/", "entries", CatalogFilter{}) {
		t.Fatal("expression did not enter folder cursor digest")
	}
	base := folderFoldersVisibleSourceAssetsSQL(9, 13, 14, CatalogFilter{}, 15, 16, false)
	sql := folderVisibleSourceAssetsSQLWithExpression(base, normalized.Expression, 15)
	if !strings.Contains(sql, "expression_visible_source_assets") || !strings.Contains(sql, "FROM expression_visible_source_assets AS candidate") ||
		!strings.Contains(sql, "expression_clause_tag_matches AS MATERIALIZED") || !strings.Contains(sql, "expression_tag_match.revision_id = candidate.revision_id::uuid") {
		t.Fatalf("folder expression SQL lost fenced source relation: %s", sql)
	}
	if strings.Count(sql, "WITH RECURSIVE") != 1 || strings.Contains(sql, "taxonomy.library_id = candidate.library_id") {
		t.Fatalf("Folders expression SQL retained a candidate-correlated recursive shape: %s", sql)
	}
	if folderCursorVersion != 12 {
		t.Fatal("expression successor did not install folders v12")
	}
}

func TestFolderExpressionDigestFailurePropagatesInsteadOfSharingAnInvalidDomain(t *testing.T) {
	t.Parallel()
	invalid := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{FilenameTerms: []string{"same"}}, {FilenameTerms: []string{"same"}}}}}
	if _, err := folderQueryDigestWithFilterAndExpressionChecked([]string{folderTestLibraryA}, folderTestSourceA, "/", "entries", CatalogFilter{}, &invalid); err == nil {
		t.Fatal("invalid expression was assigned a folder cursor digest")
	}
}

func folderTestExpressionTime() *time.Time {
	value := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)
	return &value
}

func TestFolderTagFilterAppliesAfterUnfilteredIdentityProjection(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{TagBranchNodeIDs: []string{"00000000-0000-4000-8000-000000000201"}}
	sql := folderVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15)
	identity := strings.Index(sql, "authorized_source_identities")
	if identity >= 0 {
		t.Fatal("identity CTE belongs to the caller, not shared source relation")
	}
	for _, fragment := range []string{"WITH RECURSIVE", "authorized_visible_source_assets", "visible_source_assets", "current_tag_matches"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("folder tag SQL missing %q", fragment)
		}
	}
	filtered := strings.Index(sql, "\nfiltered_authorized_source_assets AS MATERIALIZED")
	visible := strings.Index(sql, "\nvisible_source_assets AS")
	tagPredicate := strings.LastIndex(sql, "current_tag_matches AS tag_match")
	if filtered < 0 || visible < 0 || tagPredicate < filtered || tagPredicate > visible {
		t.Fatal("tag predicate must be applied after the authorized source frontier and before date hydration")
	}
	if folderCursorVersion != 12 {
		t.Fatalf("folder cursor version = %d", folderCursorVersion)
	}
}

func TestFolderPreferenceFilterAppliesAfterAuthorizedSourceVisibility(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{Favorite: true, RatingMin: 4}
	sql := folderVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15)
	for _, fragment := range []string{"authorized_visible_source_assets", "current_preference_matches", "asset_preference_states", "preference_match.asset_id = authorized.asset_id::uuid"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("folder preference SQL missing %q", fragment)
		}
	}
	filtered := strings.Index(sql, "\nfiltered_authorized_source_assets AS MATERIALIZED")
	visible := strings.Index(sql, "\nvisible_source_assets AS")
	preferenceJoin := strings.LastIndex(sql, "current_preference_matches AS preference_match")
	if filtered < 0 || visible < 0 || preferenceJoin < filtered || preferenceJoin > visible {
		t.Fatal("preference predicate must be applied after the authorized source frontier and before date hydration")
	}
	if strings.Contains(sql, "asset_preference_revisions") {
		t.Fatal("folder preference SQL scanned immutable history")
	}
}

func TestFolderAlbumFilterAppliesAfterAuthorizedSourceVisibility(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{AlbumID: "00000000-0000-4000-8000-000000000401", Favorite: true}
	sql := folderVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15)
	for _, fragment := range []string{"current_album_matches AS", "carlina.album_states AS album", "carlina.album_member_states AS member", "current_preference_matches", "authorized_visible_source_assets", "album_match.asset_id = authorized.asset_id::uuid"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("folder album composition missing %q", fragment)
		}
	}
	authorized := strings.Index(sql, "authorized_visible_source_assets AS")
	filtered := strings.Index(sql, "filtered_authorized_source_assets AS MATERIALIZED")
	albumJoin := strings.LastIndex(sql, "current_album_matches AS album_match")
	visible := strings.Index(sql, "\nvisible_source_assets AS")
	if authorized < 0 || filtered < 0 || visible < 0 || albumJoin < filtered || albumJoin > visible || filtered > visible {
		t.Fatalf("album/filter/date CTE ordering = authorized %d, album %d, filtered %d, visible %d", authorized, albumJoin, filtered, visible)
	}
	for _, forbidden := range []string{"album_revisions", "album_member_order_states", "album_member_order_revisions"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("folder album query reads forbidden projection %q", forbidden)
		}
	}
	if folderCursorVersion != 12 {
		t.Fatal("album filter did not install the folders v12 cursor")
	}
}

func TestFolderLibraryPreferenceFilterAppliesAfterAuthorizedSourceVisibility(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{LibraryFavorite: true, LibraryRatingMin: 4}
	sql := folderVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15)
	for _, fragment := range []string{"authorized_visible_source_assets", "current_library_preference_matches", "library_asset_preference_states", "library_preference_match.asset_id = authorized.asset_id::uuid"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("folder library preference SQL missing %q", fragment)
		}
	}
	filtered := strings.Index(sql, "\nfiltered_authorized_source_assets AS MATERIALIZED")
	visible := strings.Index(sql, "\nvisible_source_assets AS")
	preferenceJoin := strings.LastIndex(sql, "current_library_preference_matches AS library_preference_match")
	if filtered < 0 || visible < 0 || preferenceJoin < filtered || preferenceJoin > visible {
		t.Fatal("library preference predicate must be applied after the authorized source frontier and before date hydration")
	}
	for _, forbidden := range []string{"library_asset_preference_revisions", "carlina.asset_preference_states"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("folder library preference query read forbidden history/private state %q", forbidden)
		}
	}
}

func TestSelectiveFolderCandidatesPrecedeSourceAndCaptureHydration(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{
		LibraryFavorite:  true,
		LibraryRatingMin: 4,
		Favorite:         true,
		FilenameTerms:    []string{"keep"},
	}
	sql := folderFoldersVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15, true)
	candidate := strings.Index(sql, "catalog_filter_candidates AS MATERIALIZED")
	identity := strings.Index(sql, "authorized_source_identities AS MATERIALIZED")
	filtered := strings.Index(sql, "filtered_authorized_source_assets AS MATERIALIZED")
	visible := strings.Index(sql, "\nvisible_source_assets AS")
	selector := strings.Index(sql, "LEFT JOIN carlina.capture_timezone_policy_states")
	if candidate < 0 || identity < candidate || filtered < identity || visible < filtered || selector < visible {
		t.Fatalf("selective folder frontier ordering = candidate %d identity %d filtered %d visible %d selector %d", candidate, identity, filtered, visible, selector)
	}
	candidateSQL := sql[candidate:identity]
	for _, fragment := range []string{
		"current_preference_matches AS preference_match",
		"current_library_preference_matches AS library_preference_match",
		"revision.source_filename",
		"membership.user_id = $1::uuid",
	} {
		if !strings.Contains(candidateSQL, fragment) {
			t.Errorf("candidate frontier missing %q", fragment)
		}
	}
	for _, forbidden := range []string{"source_assets", "source_objects", "source_materializations", "capture_effective", "asset_preference_revisions", "library_asset_preference_revisions"} {
		if strings.Contains(candidateSQL, forbidden) {
			t.Errorf("candidate frontier performed forbidden source/history/date work %q", forbidden)
		}
	}
	identitySQL := sql[identity:filtered]
	for _, fragment := range []string{
		"carlina.source_bindings", "source_asset.source_binding_id = source_binding.source_binding_id",
		"carlina.source_materializations", "source_selection_decision.action = 'include'", "CurrentAssetSourceVisibilitySQL",
	} {
		if fragment == "CurrentAssetSourceVisibilitySQL" {
			if !strings.Contains(identitySQL, "current_revision_blob") {
				t.Error("binding identity proof omitted canonical current visibility aliases")
			}
			continue
		}
		if !strings.Contains(identitySQL, fragment) {
			t.Errorf("binding identity proof missing %q", fragment)
		}
	}
	for _, forbidden := range []string{"root_reference", "source_object.path", "library_asset_preference_revisions", "asset_preference_revisions"} {
		if strings.Contains(identitySQL, forbidden) {
			t.Errorf("binding identity proof leaked/read forbidden field/history %q", forbidden)
		}
	}
	filteredSQL := sql[filtered:visible]
	if !strings.Contains(filteredSQL, "FROM catalog_filter_candidates AS candidate") || !strings.Contains(filteredSQL, "CurrentAssetSourceVisibilitySQL") && !strings.Contains(filteredSQL, "current_revision_blob") {
		t.Fatal("filtered frontier did not start from candidates and revalidate current source authority")
	}
	if strings.Contains(filteredSQL, "capture_effective") {
		t.Fatal("filtered frontier hydrated effective capture facts before source candidates were fenced")
	}
}

func TestFolderCandidateFrontierSkipsCaptureOnlyAndNoFilter(t *testing.T) {
	t.Parallel()
	captureAfter := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	for name, filter := range map[string]CatalogFilter{
		"none":         {},
		"capture only": {CaptureAfter: &captureAfter},
	} {
		t.Run(name, func(t *testing.T) {
			sql := folderFoldersVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15, true)
			if strings.Contains(sql, "catalog_filter_candidates AS MATERIALIZED") {
				t.Fatal("non-selective Folders query unexpectedly changed to candidate-first shape")
			}
			if !strings.Contains(sql, "authorized_visible_source_assets AS") {
				t.Fatal("non-selective Folders query lost legacy current-source frontier")
			}
		})
	}
}

func TestFolderPrivateAndLibraryPreferenceFiltersComposeAfterIdentityFrontier(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{Favorite: true, RatingMin: 5, LibraryFavorite: true, LibraryRatingMin: 4}
	sql := folderVisibleSourceAssetsSQL(3, 7, 8, filter, 14, 15)
	for _, fragment := range []string{
		"current_preference_matches AS", "current_library_preference_matches AS",
		"current_preference_matches AS preference_match", "current_library_preference_matches AS library_preference_match",
		"asset_preference_states", "library_asset_preference_states",
	} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("folder combined preference SQL missing %q", fragment)
		}
	}
	authorized := strings.Index(sql, "authorized_visible_source_assets AS")
	filtered := strings.Index(sql, "filtered_authorized_source_assets AS MATERIALIZED")
	visible := strings.Index(sql, "\nvisible_source_assets AS")
	privateJoin := strings.LastIndex(sql, "current_preference_matches AS preference_match")
	libraryJoin := strings.LastIndex(sql, "current_library_preference_matches AS library_preference_match")
	if authorized < 0 || filtered < 0 || visible < 0 || privateJoin < filtered || libraryJoin < filtered || privateJoin > visible || libraryJoin > visible {
		t.Fatalf("combined preference/frontier ordering = authorized %d filtered %d private %d library %d visible %d", authorized, filtered, privateJoin, libraryJoin, visible)
	}
}

func TestFolderSourceFrontierHydratesCaptureFactsAfterCatalogFilter(t *testing.T) {
	t.Parallel()
	captureAfter := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	captureBefore := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	sql := folderVisibleSourceAssetsSQL(9, 13, 14, CatalogFilter{
		AlbumID:         "00000000-0000-4000-8000-000000000401",
		FilenameTerms:   []string{"source"},
		CaptureAfter:    &captureAfter,
		CaptureBefore:   &captureBefore,
		ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000201"},
	}, 15, 16)
	authorized := strings.Index(sql, "authorized_visible_source_assets AS")
	filtered := strings.Index(sql, "filtered_authorized_source_assets AS MATERIALIZED")
	visible := strings.Index(sql, "\nvisible_source_assets AS")
	selector := strings.Index(sql, "LEFT JOIN carlina.capture_timezone_policy_states")
	if authorized < 0 || filtered < 0 || visible < 0 || selector < 0 || !(authorized < filtered && filtered < visible && visible < selector) {
		t.Fatalf("folder source frontier ordering = authorized %d, filtered %d, visible %d, selector %d", authorized, filtered, visible, selector)
	}
	frontier := sql[authorized:filtered]
	if strings.Contains(frontier, "capture_effective") || strings.Contains(frontier, "capture_timezone_policy_states") {
		t.Fatal("authorized source frontier hydrated effective capture facts before catalog filtering")
	}
	filteredSQL := sql[filtered:visible]
	if !strings.Contains(filteredSQL, "source_filename") || !strings.Contains(filteredSQL, "current_album_matches AS album_match") || !strings.Contains(filteredSQL, "current_tag_matches AS tag_match") {
		t.Fatal("filtered source frontier omitted catalog predicates")
	}
	if strings.Contains(filteredSQL, "capture_effective") {
		t.Fatal("filtered source frontier hydrated effective capture facts")
	}
	visibleSQL := sql[visible:]
	if !strings.Contains(visibleSQL, "capture_effective.captured_at >= $13::timestamptz") || !strings.Contains(visibleSQL, "capture_effective.captured_at < $14::timestamptz") {
		t.Fatal("visible source frontier omitted half-open capture range")
	}
}

func TestFolderDescendantTailUsesLiteralComponentBoundaries(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, parent, candidate, want string
		valid, folder                 bool
	}{
		{name: "root direct photo", parent: "/", candidate: "/lake.jpg", want: "lake.jpg", valid: true},
		{name: "root nested photo", parent: "/", candidate: "/Trips/lake.jpg", want: "Trips/lake.jpg", valid: true, folder: true},
		{name: "nested direct photo", parent: "/Trips", candidate: "/Trips/lake.jpg", want: "lake.jpg", valid: true},
		{name: "nested recursive photo", parent: "/Trips", candidate: "/Trips/2026/lake.jpg", want: "2026/lake.jpg", valid: true, folder: true},
		{name: "component boundary", parent: "/Trips", candidate: "/Trips-old/lake.jpg"},
		{name: "literal percent underscore", parent: "/100%_done", candidate: "/100%_done/lake.jpg", want: "lake.jpg", valid: true},
		{name: "wildcard lookalike is outside", parent: "/100%_done", candidate: "/100X_done/lake.jpg"},
		{name: "root itself is not a photo", parent: "/", candidate: "/"},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, valid := folderDescendantTail(test.parent, test.candidate)
			if valid != test.valid || got != test.want || (valid && strings.Contains(got, "/") != test.folder) {
				t.Fatalf("folderDescendantTail(%q, %q) = %q, %t (folder=%t); want %q, %t (folder=%t)",
					test.parent, test.candidate, got, valid, strings.Contains(got, "/"), test.want, test.valid, test.folder)
			}
		})
	}
}

func TestFolderBreadcrumbsExcludeSourceRoot(t *testing.T) {
	t.Parallel()

	if breadcrumbs := folderBreadcrumbs("/"); len(breadcrumbs) != 0 {
		t.Fatalf("root breadcrumbs = %+v, want []", breadcrumbs)
	}
	breadcrumbs := folderBreadcrumbs("/Trips/2026")
	if len(breadcrumbs) != 2 || breadcrumbs[0] != (FolderBreadcrumb{Name: "Trips", Path: "/Trips"}) ||
		breadcrumbs[1] != (FolderBreadcrumb{Name: "2026", Path: "/Trips/2026"}) {
		t.Fatalf("nested breadcrumbs = %+v", breadcrumbs)
	}
}

func TestFolderPageJSONNeverContainsSourceManagementFields(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 8, 13, 10, 0, 0, 0, time.UTC)
	page := FolderPage{
		Sources: []FolderSource{{
			ID: folderTestSourceA, Kind: "nextcloud_dav", LibraryID: folderTestLibraryA,
			LibraryName: "Family", Label: "Nextcloud source 1", PhotoCount: 2,
		}},
		Path:        "/",
		Breadcrumbs: []FolderBreadcrumb{},
		Entries: []FolderEntry{{
			Kind: "photo", Name: "lake.jpg", Path: "/lake.jpg", Item: &TimelineItem{
				AssetID: folderTestAsset, RevisionID: "00000000-0000-4000-8000-000000000106",
				LibraryID: folderTestLibraryA, LibraryName: "Family", Filename: "lake.jpg",
				Width: 1200, Height: 800, CreatedAt: now, FocalX: 0.5, FocalY: 0.5, Derivatives: []GalleryDerivative{},
				DerivativeNegotiation: &DerivativeNegotiation{
					PolicyVersion: 1, CatalogueFormats: []string{"jxl", "avif", "jpeg"}, BrowsingFormats: []string{"jxl", "avif", "jpeg"},
				},
			},
		}},
	}
	document, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{
		"root_reference", "root_fingerprint", "connector_account", "connector_id", "login_name",
		"credential", "object_key", "source_object_id", "source_grant_id", "materialization_id",
	} {
		if strings.Contains(string(document), forbidden) {
			t.Errorf("folder DTO contains forbidden field %q: %s", forbidden, document)
		}
	}
	if !strings.Contains(string(document), `"source_id"`) || !strings.Contains(string(document), `"derivatives":[]`) ||
		!strings.Contains(string(document), `"derivative_negotiation":{"policy_version":1,"catalogue_formats":["jxl","avif","jpeg"],"browsing_formats":["jxl","avif","jpeg"]}`) {
		t.Fatalf("folder DTO lost allowed safe projections: %s", document)
	}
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
