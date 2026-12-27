package catalog

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

const timelineTestAsset = "00000000-0000-4000-8000-000000000301"

func TestNormalizeTimelineOptionsCanonicalizesTypedScope(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 8, 2, 9, 0, 0, 0, time.FixedZone("east", 2*60*60))
	before := time.Date(2026, 8, 3, 9, 0, 0, 0, time.UTC)
	options, err := NormalizeTimelineOptions(TimelineOptions{
		LibraryIDs: []string{folderTestLibraryB, folderTestLibraryA, folderTestLibraryA}, Limit: 20,
		DateBasis: " IMPORT ", Direction: " OLDEST ", After: &after, Before: &before,
		SourceKind: " NEXTCLOUD_DAV ", SourceID: folderTestSourceA, Folder: "/Trips/2026/", Location: " PRESENT ",
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(options.LibraryIDs, ","), folderTestLibraryA+","+folderTestLibraryB; got != want ||
		options.DateBasis != timelineDateBasisImport || options.Direction != timelineDirectionOldest ||
		options.SourceKind != timelineSourceNextcloudDAV || options.Folder != "/Trips/2026" ||
		options.Location != timelineLocationPresent || options.After == nil || options.Before == nil ||
		options.After.Location() != time.UTC || options.Before.Location() != time.UTC {
		t.Fatalf("NormalizeTimelineOptions() = %+v", options)
	}
	if got, want := options.After.Format(time.RFC3339), "2026-08-02T07:00:00Z"; got != want {
		t.Fatalf("normalized after = %s, want %s", got, want)
	}
	defaults, err := NormalizeTimelineOptions(TimelineOptions{})
	if err != nil || defaults.DateBasis != timelineDateBasisCapture || defaults.Direction != timelineDirectionNewest || defaults.Folder != "/" || defaults.Limit != 60 {
		t.Fatalf("default timeline options = %+v, %v", defaults, err)
	}
	canonicalDefaults, err := NormalizeTimelineOptions(defaults)
	if err != nil || canonicalDefaults.Folder != "/" || canonicalDefaults.SourceID != "" {
		t.Fatalf("renormalized default timeline options = %+v, %v", canonicalDefaults, err)
	}
}

func TestNormalizeTimelineOptionsMakesV3AnExplicitSuperset(t *testing.T) {
	t.Parallel()

	options, err := NormalizeTimelineOptions(TimelineOptions{CaptureFactProjectionV3: true})
	if err != nil {
		t.Fatal(err)
	}
	if !options.CaptureFactProjection || !options.CaptureFactProjectionV2 || !options.CaptureFactProjectionV3 {
		t.Fatalf("normalized projection = %+v", options)
	}
}

func TestCaptureFactProjectionVocabulariesStayFrozen(t *testing.T) {
	t.Parallel()

	if captureFactProjectionAllowed("user_correction", false, false) ||
		captureFactProjectionAllowed("user_correction", true, false) ||
		!captureFactProjectionAllowed("user_correction", true, true) {
		t.Fatal("user correction escaped the exact v3 projection")
	}
	if !captureFactProjectionAllowed("filename_timezone_resolved", true, false) ||
		captureFactProjectionAllowed("filename_timezone_resolved", false, false) {
		t.Fatal("v1/v2 capture-fact vocabularies changed")
	}
}

func TestNormalizeTimelineOptionsRejectsInvalidCombinations(t *testing.T) {
	t.Parallel()

	start := time.Date(2026, 8, 2, 10, 0, 0, 0, time.UTC)
	end := start
	for _, test := range []TimelineOptions{
		{DateBasis: "metadata"},
		{Direction: "sideways"},
		{After: &end, Before: &start},
		{SourceKind: timelineSourceManaged, SourceID: folderTestSourceA},
		{Folder: "/Trips"},
		{SourceKind: timelineSourceManaged, Folder: "/"},
		{SourceID: "not-a-uuid"},
		{Location: "hidden"},
	} {
		if _, err := NormalizeTimelineOptions(test); !errors.Is(err, ErrInvalidTimelineQuery) {
			t.Errorf("NormalizeTimelineOptions(%+v) error = %v, want ErrInvalidTimelineQuery", test, err)
		}
	}
}

func TestNormalizeTimelineOptionsRejectsExpressionWithAnyScalarFilter(t *testing.T) {
	t.Parallel()
	expression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{FilenameTerms: []string{"alpha"}}, {FilenameTerms: []string{"bravo"}}}}}
	after := time.Date(2026, 8, 23, 0, 0, 0, 0, time.UTC)
	for _, filter := range []CatalogFilter{
		{FilenameTerms: []string{"scalar"}}, {CaptureAfter: &after}, {ExactTagNodeIDs: []string{expressionTagA}}, {TagBranchNodeIDs: []string{expressionTagB}},
		{AlbumID: "00000000-0000-4000-8000-000000000401"}, {Favorite: true}, {RatingMin: 3}, {LibraryFavorite: true}, {LibraryRatingMin: 4},
	} {
		if _, err := NormalizeTimelineOptions(TimelineOptions{Expression: &expression, Filter: filter}); !errors.Is(err, ErrInvalidTimelineQuery) {
			t.Errorf("expression/filter=%+v error=%v, want invalid", filter, err)
		}
	}
}

func TestTimelineDigestBindsEveryNormalizedFilter(t *testing.T) {
	t.Parallel()

	after := time.Date(2026, 8, 2, 10, 0, 0, 0, time.UTC)
	base, err := NormalizeTimelineOptions(TimelineOptions{
		LibraryIDs: []string{folderTestLibraryB, folderTestLibraryA}, DateBasis: timelineDateBasisCapture,
		Direction: timelineDirectionNewest, After: &after, SourceKind: timelineSourceNextcloudDAV,
		SourceID: folderTestSourceA, Folder: "/Trips", Location: timelineLocationPresent,
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := timelineQueryDigest(base)
	if timelineQueryDigest(base, "policy-scope-a") == timelineQueryDigest(base, "policy-scope-b") ||
		timelineQueryDigest(base, "policy-scope-a") == digest {
		t.Fatal("timeline digest did not bind the capture-date authority scope")
	}
	canonical, err := NormalizeTimelineOptions(TimelineOptions{
		LibraryIDs: []string{folderTestLibraryA, folderTestLibraryB}, DateBasis: timelineDateBasisCapture,
		Direction: timelineDirectionNewest, After: &after, SourceKind: timelineSourceNextcloudDAV,
		SourceID: folderTestSourceA, Folder: "/Trips/", Location: timelineLocationPresent,
	})
	if err != nil || timelineQueryDigest(canonical) != digest {
		t.Fatalf("canonical digest = %q, err=%v; want %q", timelineQueryDigest(canonical), err, digest)
	}
	for _, mutate := range []func(*TimelineOptions){
		func(options *TimelineOptions) { options.DateBasis = timelineDateBasisImport },
		func(options *TimelineOptions) { options.Direction = timelineDirectionOldest },
		func(options *TimelineOptions) { options.Folder = "/Trips/2027" },
		func(options *TimelineOptions) { options.Location = timelineLocationAbsent },
		func(options *TimelineOptions) { options.LibraryIDs = []string{folderTestLibraryA} },
		func(options *TimelineOptions) { options.Sort = timelineSortFilenameAscending },
		func(options *TimelineOptions) { options.Filter.FilenameTerms = []string{"carlina"} },
		func(options *TimelineOptions) {
			options.Filter.ExactTagNodeIDs = []string{"00000000-0000-4000-8000-000000000201"}
		},
		func(options *TimelineOptions) {
			options.Filter.TagBranchNodeIDs = []string{"00000000-0000-4000-8000-000000000202"}
		},
		func(options *TimelineOptions) { options.Filter.Favorite = true },
		func(options *TimelineOptions) { options.Filter.RatingMin = 4 },
		func(options *TimelineOptions) { options.Filter.LibraryFavorite = true },
		func(options *TimelineOptions) { options.Filter.LibraryRatingMin = 4 },
		func(options *TimelineOptions) {
			options.Filter.AlbumID = "00000000-0000-4000-8000-000000000401"
		},
	} {
		changed := base
		mutate(&changed)
		if timelineQueryDigest(changed) == digest {
			t.Errorf("query digest did not change for %+v", changed)
		}
	}
}

func TestTimelineExpressionBindsV7DigestTagScopeAndCursorDomain(t *testing.T) {
	t.Parallel()
	expression := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{
		{FilenameTerms: []string{"carlina"}, TagIDs: []string{"00000000-0000-4000-8000-000000000201"}},
		{FilenameTerms: []string{"family photos"}},
	}}}
	options, err := NormalizeTimelineOptions(TimelineOptions{Expression: &expression, Limit: 1})
	if err != nil || options.Expression == nil {
		t.Fatalf("normalize expression timeline = %+v, %v", options, err)
	}
	if timelineQueryDigest(options) == timelineQueryDigest(TimelineOptions{}) {
		t.Fatal("expression did not enter the timeline cursor digest")
	}
	sql := timelineQuerySQLWithFilterAndExpressionAndLocationResult(options.Sort, false, options.Filter, options.Expression, TimelineLocationResultScope{})
	for _, fragment := range []string{"WITH RECURSIVE expression_tag_predicates", "AND ((", "expression_clause_tag_matches", "expression_tag_predicate_matches AS MATERIALIZED"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("expression Timeline SQL missing %q", fragment)
		}
	}
	if strings.Count(sql, "WITH RECURSIVE") != 1 || strings.Contains(sql, "taxonomy.library_id = asset.library_id") {
		t.Fatalf("Timeline expression SQL retained a candidate-correlated recursive shape: %s", sql)
	}
	if timelineCursorVersion != 13 || !catalogExpressionHasTags(options.Expression) {
		t.Fatal("expression successor did not install v13/tag scope")
	}
}

func TestTimelineExpressionDigestFailurePropagatesInsteadOfSharingAnInvalidDomain(t *testing.T) {
	t.Parallel()
	invalid := CatalogExpression{Version: CatalogExpressionVersion, Root: CatalogExpressionRoot{AnyOf: []CatalogExpressionClause{{FilenameTerms: []string{"same"}}, {FilenameTerms: []string{"same"}}}}}
	if _, err := timelineQueryDigestChecked(TimelineOptions{Expression: &invalid}); err == nil {
		t.Fatal("invalid expression was assigned a cursor digest")
	}
}

func TestTimelineInternalScopeBindsOpaqueCursorDomain(t *testing.T) {
	t.Parallel()

	options, err := NormalizeTimelineOptions(TimelineOptions{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	dateScope := "capture-date-scope"
	ordinary := timelineQueryDigestWithInternalScope(options, dateScope, TimelineInternalScope{})
	if ordinary != timelineQueryDigest(options, dateScope) {
		t.Fatal("zero internal scope changed the ordinary Timeline digest")
	}
	smartScope, err := NewTimelineInternalScope(
		"smart-album", timelineTestAsset, "7", "expression-v1", "canonical-expression-digest",
	)
	if err != nil {
		t.Fatal(err)
	}
	smart := timelineQueryDigestWithInternalScope(options, dateScope, smartScope)
	if smart == ordinary {
		t.Fatal("internal scope did not create a distinct Timeline cursor domain")
	}
	cursor := encodeTimelineCursor(timelineCursor{
		Digest: smart, Sort: options.Sort, CaptureRank: 0,
		Timestamp: "2026-08-02T10:00:00Z", AssetID: timelineTestAsset,
	})
	if decoded, decodeErr := decodeTimelineCursor(cursor, smart, options.DateBasis, options.Direction, options.Sort); decodeErr != nil || decoded == nil {
		t.Fatalf("smart cursor decode = %+v, %v", decoded, decodeErr)
	}
	if _, decodeErr := decodeTimelineCursor(cursor, ordinary, options.DateBasis, options.Direction, options.Sort); !errors.Is(decodeErr, ErrInvalidTimelineQuery) {
		t.Fatalf("ordinary cursor decode error = %v, want ErrInvalidTimelineQuery", decodeErr)
	}
	unrelatedScope, err := NewTimelineInternalScope(
		"smart-album", timelineTestAsset, "8", "expression-v1", "canonical-expression-digest",
	)
	if err != nil {
		t.Fatal(err)
	}
	unrelated := timelineQueryDigestWithInternalScope(options, dateScope, unrelatedScope)
	if _, decodeErr := decodeTimelineCursor(cursor, unrelated, options.DateBasis, options.Direction, options.Sort); !errors.Is(decodeErr, ErrInvalidTimelineQuery) {
		t.Fatalf("unrelated scope cursor decode error = %v, want ErrInvalidTimelineQuery", decodeErr)
	}
	encoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatal(err)
	}
	for _, privateValue := range []string{"smart-album", "expression-v1", "canonical-expression-digest"} {
		if strings.Contains(string(encoded), privateValue) {
			t.Fatalf("cursor exposed internal scope value %q: %s", privateValue, encoded)
		}
	}
}

func TestTimelineLocationResultScopeIsTrustedAndUsesReleasedDisplayPoint(t *testing.T) {
	t.Parallel()
	resultID := "0dff8b99-590b-420d-97e1-17b44721567f"
	scope, err := NewTimelineLocationResultScope(resultID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTimelineLocationResultScope("not-a-uuid"); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("malformed location scope = %v", err)
	}
	filter := CatalogFilter{AlbumID: "1dff8b99-590b-420d-97e1-17b44721567f"}
	sql := timelineQuerySQLWithFilterAndLocationResult(timelineSortCaptureNewest, false, filter, scope)
	for _, want := range []string{"places_result_matches", "places_result_scopes", "places_result_scope_members", "membership.location_precision IN ('exact', 'coarse')", "ST_GeoHash(location.point, result.coarse_geohash_length)", "location.point && ST_MakeEnvelope", "result.result_id = $23::uuid", "result.user_id = $1::uuid", "JOIN places_result_matches AS place_match"} {
		if !strings.Contains(sql, want) {
			t.Errorf("result Timeline SQL does not contain %q", want)
		}
	}
	if strings.Contains(timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, filter), "places_result_matches") {
		t.Fatal("ordinary Timeline acquired Places predicate")
	}
}

func TestNewTimelineInternalScopeRejectsMalformedOrOversizedValues(t *testing.T) {
	t.Parallel()

	malformed := []struct {
		name   string
		domain string
		parts  []string
	}{
		{name: "empty domain"},
		{name: "space domain", domain: " smart-album", parts: []string{"id"}},
		{name: "uppercase domain", domain: "Smart-album", parts: []string{"id"}},
		{name: "invalid domain punctuation", domain: "smart/album", parts: []string{"id"}},
		{name: "no parts", domain: "smart-album"},
		{name: "empty part", domain: "smart-album", parts: []string{""}},
		{name: "trimmed part", domain: "smart-album", parts: []string{"id "}},
		{name: "control part", domain: "smart-album", parts: []string{"id\x00generation"}},
		{name: "invalid utf8", domain: "smart-album", parts: []string{string([]byte{0xff})}},
	}
	for _, test := range malformed {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewTimelineInternalScope(test.domain, test.parts...); !errors.Is(err, ErrInvalidTimelineQuery) {
				t.Fatalf("NewTimelineInternalScope() error = %v, want ErrInvalidTimelineQuery", err)
			}
		})
	}
	t.Run("oversized part", func(t *testing.T) {
		if _, err := NewTimelineInternalScope("smart-album", strings.Repeat("x", maximumTimelineInternalScopePartLen+1)); !errors.Is(err, ErrInvalidTimelineQuery) {
			t.Fatalf("oversized part error = %v, want ErrInvalidTimelineQuery", err)
		}
	})
	t.Run("too many parts", func(t *testing.T) {
		parts := make([]string, maximumTimelineInternalScopeParts+1)
		for index := range parts {
			parts[index] = "part"
		}
		if _, err := NewTimelineInternalScope("smart-album", parts...); !errors.Is(err, ErrInvalidTimelineQuery) {
			t.Fatalf("too many parts error = %v, want ErrInvalidTimelineQuery", err)
		}
	})
	t.Run("oversized total", func(t *testing.T) {
		if _, err := NewTimelineInternalScope("smart-album", strings.Repeat("x", maximumTimelineInternalScopePartLen), strings.Repeat("y", maximumTimelineInternalScopePartLen), strings.Repeat("z", maximumTimelineInternalScopePartLen), strings.Repeat("w", maximumTimelineInternalScopePartLen)); !errors.Is(err, ErrInvalidTimelineQuery) {
			t.Fatalf("oversized total error = %v, want ErrInvalidTimelineQuery", err)
		}
	})
}

func TestTimelinePreferenceFilterUsesCurrentStateAndSuccessorCursor(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{Favorite: true, RatingMin: 4}
	sql := timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, filter)
	for _, fragment := range []string{"current_preference_matches AS", "carlina.asset_preference_states", "state.scope_user_id = $1::uuid", "state.favorite", "state.rating >= 4"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("timeline preference SQL missing %q", fragment)
		}
	}
	if strings.Contains(sql, "asset_preference_revisions") || timelineCursorVersion != 13 {
		t.Fatal("timeline preference query scanned history or did not install v13 cursor")
	}
	if timelineQueryDigest(TimelineOptions{Filter: filter}) == timelineQueryDigest(TimelineOptions{}) {
		t.Fatal("timeline preference predicate did not change query digest")
	}
}

func TestTimelineTagFilterUsesCurrentProjectionAndCursorSuccessor(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000201"}}
	sql := timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, filter)
	for _, fragment := range []string{"WITH RECURSIVE", "current_tag_matches AS MATERIALIZED", "active_user_tag_revision_id", "tag_match.asset_id = asset.asset_id"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("timeline tag SQL missing %q", fragment)
		}
	}
	if strings.Contains(sql, "user_tag_revisions AS") {
		t.Fatal("timeline tag SQL scanned immutable tag history")
	}
	if timelineCursorVersion != 13 {
		t.Fatal("timeline tag cursor successor was not installed")
	}
}

func TestTimelineAlbumFilterComposesCurrentMembershipAndCursorSuccessor(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{AlbumID: "00000000-0000-4000-8000-000000000401", ExactTagNodeIDs: []string{"00000000-0000-4000-8000-000000000201"}}
	sql := timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, filter)
	for _, fragment := range []string{
		"current_album_matches AS",
		"carlina.album_states AS album",
		"carlina.album_member_states AS member",
		"album_match.asset_id = asset.asset_id",
		"current_tag_matches AS MATERIALIZED",
		"authorized_visible_source_assets",
	} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("timeline album composition missing %q", fragment)
		}
	}
	for _, forbidden := range []string{"album_revisions", "album_member_order_states", "album_member_order_revisions"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("timeline album query reads forbidden projection %q", forbidden)
		}
	}
	if timelineCursorVersion != 13 || timelineQueryDigest(TimelineOptions{Filter: filter}) == timelineQueryDigest(TimelineOptions{}) {
		t.Fatal("album predicate did not install the v13 cursor scope")
	}
}

func TestTimelineLibraryPreferenceFilterUsesSeparateCurrentStateAndSuccessorCursor(t *testing.T) {
	t.Parallel()
	filter := CatalogFilter{LibraryFavorite: true, LibraryRatingMin: 4}
	sql := timelineQuerySQLWithFilter(timelineSortCaptureNewest, false, filter)
	for _, fragment := range []string{"current_library_preference_matches AS", "carlina.library_asset_preference_states", "state.favorite", "state.rating >= 4", "library_preference_match.asset_id = asset.asset_id"} {
		if !strings.Contains(sql, fragment) {
			t.Errorf("timeline library preference SQL missing %q", fragment)
		}
	}
	for _, forbidden := range []string{"library_asset_preference_revisions", "carlina.asset_preference_states"} {
		if strings.Contains(sql, forbidden) {
			t.Errorf("timeline library preference query read forbidden history/private state %q", forbidden)
		}
	}
	if timelineCursorVersion != 13 || timelineQueryDigest(TimelineOptions{Filter: filter}) == timelineQueryDigest(TimelineOptions{}) {
		t.Fatal("library preference predicate did not install the v13 cursor scope")
	}
}

func TestTimelineSortV1MapsLegacyAndUsesStrictCursorUnion(t *testing.T) {
	t.Parallel()
	legacy, err := NormalizeTimelineOptions(TimelineOptions{DateBasis: "import", Direction: "oldest"})
	if err != nil || legacy.Sort != timelineSortImportOldest {
		t.Fatalf("legacy sort = %+v, %v", legacy, err)
	}
	filename, err := NormalizeTimelineOptions(TimelineOptions{Sort: timelineSortFilenameAscending})
	if err != nil || filename.DateBasis != timelineDateBasisCapture || filename.Direction != timelineDirectionNewest {
		t.Fatalf("filename sort = %+v, %v", filename, err)
	}
	renormalizedFilename, err := NormalizeTimelineOptions(filename)
	if err != nil || renormalizedFilename.Sort != timelineSortFilenameAscending ||
		renormalizedFilename.DateBasis != timelineDateBasisCapture || renormalizedFilename.Direction != timelineDirectionNewest {
		t.Fatalf("renormalized filename sort = %+v, %v", renormalizedFilename, err)
	}
	if _, err := NormalizeTimelineOptions(TimelineOptions{Sort: timelineSortFilenameAscending, Direction: timelineDirectionOldest}); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatal("filename sort accepted incompatible legacy ordering")
	}
	digest := timelineQueryDigest(filename)
	encoded := encodeTimelineCursor(timelineCursor{Digest: digest, Sort: filename.Sort, FilenameKey: "carlina.jpg", AssetID: timelineTestAsset})
	if decoded, err := decodeTimelineCursor(encoded, digest, filename.DateBasis, filename.Direction, filename.Sort); err != nil || decoded == nil || decoded.FilenameKey != "carlina.jpg" {
		t.Fatalf("filename cursor = %+v, %v", decoded, err)
	}
	bad := encodeTimelineCursor(timelineCursor{Digest: digest, Sort: filename.Sort, CaptureRank: 1, Timestamp: "2026-08-02T10:00:00Z", AssetID: timelineTestAsset})
	if _, err := decodeTimelineCursor(bad, digest, filename.DateBasis, filename.Direction, filename.Sort); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatal("filename cursor accepted timestamp union member")
	}
}

func TestTimelineCursorIsVersionedStrictAndScopeBound(t *testing.T) {
	t.Parallel()

	options, err := NormalizeTimelineOptions(TimelineOptions{SourceID: folderTestSourceA, Folder: "/Trips"})
	if err != nil {
		t.Fatal(err)
	}
	digest := timelineQueryDigest(options)
	cursor := encodeTimelineCursor(timelineCursor{
		Digest: digest, DateBasis: options.DateBasis, Direction: options.Direction,
		CaptureRank: 1, Timestamp: "2026-08-02T10:00:00.123456Z", AssetID: timelineTestAsset,
	})
	decoded, err := decodeTimelineCursor(cursor, digest, options.DateBasis, options.Direction)
	if err != nil || decoded == nil || decoded.AssetID != timelineTestAsset || decoded.CaptureRank != 1 {
		t.Fatalf("decodeTimelineCursor() = %+v, %v", decoded, err)
	}
	for _, test := range []struct {
		name, value, wantedDigest, wantedBasis, wantedDirection string
	}{
		{name: "wrong digest", value: cursor, wantedDigest: timelineQueryDigest(TimelineOptions{DateBasis: timelineDateBasisCapture, Direction: timelineDirectionNewest, Folder: "/"}), wantedBasis: options.DateBasis, wantedDirection: options.Direction},
		{name: "wrong date basis", value: cursor, wantedDigest: digest, wantedBasis: timelineDateBasisImport, wantedDirection: options.Direction},
		{name: "wrong direction", value: cursor, wantedDigest: digest, wantedBasis: options.DateBasis, wantedDirection: timelineDirectionOldest},
		{name: "bad base64", value: "%%%", wantedDigest: digest, wantedBasis: options.DateBasis, wantedDirection: options.Direction},
		{name: "old version", value: base64.RawURLEncoding.EncodeToString([]byte(`{"v":11,"d":"` + digest + `","b":"capture","o":"newest","k":1,"t":"2026-08-02T10:00:00Z","a":"` + timelineTestAsset + `"}`)), wantedDigest: digest, wantedBasis: options.DateBasis, wantedDirection: options.Direction},
		{name: "unknown field", value: base64.RawURLEncoding.EncodeToString([]byte(`{"v":3,"d":"` + digest + `","b":"capture","o":"newest","k":1,"t":"2026-08-02T10:00:00Z","a":"` + timelineTestAsset + `","x":true}`)), wantedDigest: digest, wantedBasis: options.DateBasis, wantedDirection: options.Direction},
		{name: "trailing json", value: base64.RawURLEncoding.EncodeToString([]byte(`{"v":3,"d":"` + digest + `","b":"capture","o":"newest","k":1,"t":"2026-08-02T10:00:00Z","a":"` + timelineTestAsset + `"}{}`)), wantedDigest: digest, wantedBasis: options.DateBasis, wantedDirection: options.Direction},
		{name: "noncanonical timestamp", value: encodeTimelineCursor(timelineCursor{Digest: digest, DateBasis: options.DateBasis, Direction: options.Direction, CaptureRank: 1, Timestamp: "2026-08-02T12:00:00+02:00", AssetID: timelineTestAsset}), wantedDigest: digest, wantedBasis: options.DateBasis, wantedDirection: options.Direction},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if _, err := decodeTimelineCursor(test.value, test.wantedDigest, test.wantedBasis, test.wantedDirection); !errors.Is(err, ErrInvalidTimelineQuery) {
				t.Fatalf("decodeTimelineCursor() error = %v, want ErrInvalidTimelineQuery", err)
			}
		})
	}
	oversized := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("x", maximumTimelineCursorPayloadLen+1)))
	if _, err := decodeTimelineCursor(oversized, digest, options.DateBasis, options.Direction); !errors.Is(err, ErrInvalidTimelineQuery) {
		t.Fatalf("oversized cursor error = %v, want ErrInvalidTimelineQuery", err)
	}
}

func TestTimelineSQLKeepsDateSourceAndLocationPoliciesInTheQuery(t *testing.T) {
	t.Parallel()

	newest := timelineQuerySQL(timelineDirectionNewest)
	oldest := timelineQuerySQL(timelineDirectionOldest)
	for _, fragment := range []string{
		"capture_effective.captured_at >= $4::timestamptz", "asset.created_at >= $4::timestamptz",
		"capture_effective.captured_at < $5::timestamptz", "asset.created_at < $5::timestamptz",
		"FROM carlina.asset_revision_date_facts AS fact",
		"FROM carlina.capture_date_correction_states AS capture_correction_state",
		"JOIN carlina.capture_date_correction_revisions AS capture_correction",
		"'user_correction'::text AS capture_provenance",
		"'exif_offset'::text AS capture_provenance", "'exif_local_unresolved'",
		"'exif_timezone_resolved'::text", "'filename_timezone_resolved'::text", "'filename_local_unresolved'::text", "'source_modified'::text",
		"SELECT revision.captured_at, revision.captured_local",
		"left(visible_source_asset.normalized_path, length($8::text) + 1) = $8::text || '/'",
		"membership.location_precision IN ('exact', 'coarse')", "releasable_location.release_policy IN ('exact', 'coarse')",
		"NOT EXISTS (\n\t\t\t\tSELECT 1 FROM carlina.source_assets AS managed_source_asset",
	} {
		if !strings.Contains(newest, fragment) {
			t.Errorf("timeline SQL is missing %q", fragment)
		}
	}
	if strings.Contains(newest, "normalized_path LIKE $8") || !strings.Contains(newest, "ORDER BY capture_rank ASC, sort_at DESC, asset_id::uuid DESC") ||
		!strings.Contains(oldest, "ORDER BY capture_rank ASC, sort_at ASC, asset_id::uuid ASC") ||
		!strings.Contains(newest, "asset_id::uuid < NULLIF") || !strings.Contains(oldest, "asset_id::uuid > NULLIF") {
		t.Fatalf("timeline ordering or literal source filtering is unsafe")
	}
	correction := strings.Index(effectiveCaptureDateSelectorSQL, "'user_correction'::text")
	exif := strings.Index(effectiveCaptureDateSelectorSQL, "'exif_offset'::text")
	if correction < 0 || exif < 0 || correction >= exif ||
		strings.Contains(effectiveCaptureDateSelectorSQL, "capture_correction.observed_revision_id = revision.revision_id") {
		t.Fatal("asset-scoped correction is not the first independent effective-date authority")
	}
}

func timelineQueryDigest(options TimelineOptions, scopes ...string) string {
	digest, err := timelineQueryDigestChecked(options, scopes...)
	if err != nil {
		return ""
	}
	return digest
}

func timelineQueryDigestWithInternalScope(options TimelineOptions, dateScope string, internalScope TimelineInternalScope) string {
	digest, err := timelineQueryDigestWithInternalScopeChecked(options, dateScope, internalScope)
	if err != nil {
		return ""
	}
	return digest
}

func timelineQuerySQL(sort string, forceFullScans ...bool) string {
	return timelineQuerySQLWithFilter(sort, len(forceFullScans) > 0 && forceFullScans[0], CatalogFilter{})
}

func timelineQuerySQLWithFilter(sort string, forceFullScan bool, filter CatalogFilter) string {
	return timelineQuerySQLWithFilterAndLocationResult(sort, forceFullScan, filter, TimelineLocationResultScope{})
}

func timelineQuerySQLWithFilterAndLocationResult(sort string, forceFullScan bool, filter CatalogFilter, locationResult TimelineLocationResultScope) string {
	return timelineQuerySQLWithFilterAndExpressionAndLocationResult(sort, forceFullScan, filter, nil, locationResult)
}
