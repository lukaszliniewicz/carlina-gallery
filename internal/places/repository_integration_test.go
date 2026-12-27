//go:build integration

package places

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestAuthorizedViewportAgainstPostGIS(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("database.Open() error = %v", err)
	}
	defer pool.Close()
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	authorizedLibrary := insertMapLibrary(t, ctx, pool, suffix+".authorized")
	unauthorizedLibrary := insertMapLibrary(t, ctx, pool, suffix+".unauthorized")
	fixtures := []mapFixture{
		{Longitude: 19.9375, Latitude: 50.05833333333333, Policy: PrecisionExact},
		{Longitude: 19.93765, Latitude: 50.0584, Policy: PrecisionExact},
		{Longitude: 20.5, Latitude: 50.5, Policy: PrecisionCoarse},
		{Longitude: 21.0, Latitude: 51.0, Policy: PrecisionHidden},
		{Longitude: 179.9, Latitude: 2.0, Policy: PrecisionExact},
		{Longitude: -179.9, Latitude: -2.0, Policy: PrecisionExact},
	}
	for index, fixture := range fixtures {
		insertMapAsset(t, ctx, pool, authorizedLibrary, suffix, index, fixture)
	}
	insertMapAsset(t, ctx, pool, unauthorizedLibrary, suffix, 99, mapFixture{
		Longitude: 19.95, Latitude: 50.05, Policy: PrecisionExact,
	})

	scope := Scope{
		CacheKey: "integration-scope-" + suffix,
		Libraries: []LibraryAccess{{
			LibraryID: authorizedLibrary,
			Precision: PrecisionExact,
		}},
		CoarseGeohashLength: 5,
	}
	world, err := repository.Viewport(ctx, scope, ViewportQuery{
		Bounds: Bounds{West: -180, South: -MaxMercatorLatitude, East: 180, North: MaxMercatorLatitude},
		Zoom:   0,
	})
	if err != nil {
		t.Fatalf("Viewport(world) error = %v", err)
	}
	var authorizedCount int64
	for _, feature := range world.Features {
		authorizedCount += feature.Properties.Count
	}
	if authorizedCount != 5 {
		t.Fatalf("world authorized count = %d, features=%+v", authorizedCount, world.Features)
	}

	coarse, err := repository.Viewport(ctx, scope, ViewportQuery{
		Bounds: Bounds{West: 20.4, South: 50.4, East: 20.6, North: 50.6}, Zoom: 22,
	})
	if err != nil {
		t.Fatalf("Viewport(coarse) error = %v", err)
	}
	if len(coarse.Features) != 1 || coarse.Features[0].Properties.Kind != "photo" ||
		coarse.Features[0].Properties.Precision != PrecisionCoarse ||
		coarse.Features[0].Geometry.Coordinates == [2]float64{20.5, 50.5} {
		t.Fatalf("coarse viewport = %+v", coarse)
	}

	exact, err := repository.Viewport(ctx, scope, ViewportQuery{
		Bounds: Bounds{West: 19.9, South: 50.0, East: 20.0, North: 50.1}, Zoom: 22,
	})
	if err != nil {
		t.Fatalf("Viewport(exact) error = %v", err)
	}
	if len(exact.Features) != 2 {
		t.Fatalf("exact feature count = %d, features=%+v", len(exact.Features), exact.Features)
	}
	for _, feature := range exact.Features {
		if feature.Properties.Kind != "photo" || feature.Properties.Precision != PrecisionExact ||
			feature.Properties.AssetID == "" || feature.Properties.RevisionID == "" {
			t.Fatalf("exact feature = %+v", feature)
		}
	}
	exactTx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer exactTx.Rollback(ctx) //nolint:errcheck
	exactFilmstrip, err := repository.FilmstripInTransaction(ctx, exactTx, scope, FilmstripInput{
		Kind: "points", Bounds: Bounds{West: 19.9, South: 50.0, East: 20.0, North: 50.1}, Zoom: 22,
		FeatureIDs: []string{exact.Features[1].ID, exact.Features[0].ID},
	})
	if err != nil || len(exactFilmstrip.Members) != 2 {
		t.Fatalf("multi-cell point FilmstripInTransaction() = %+v, %v", exactFilmstrip, err)
	}
	memberIDs := map[string]bool{}
	for _, member := range exactFilmstrip.Members {
		memberIDs[member.FeatureID] = true
	}
	if !memberIDs[exact.Features[0].ID] || !memberIDs[exact.Features[1].ID] {
		t.Fatalf("multi-cell point filmstrip identities = %+v, features=%+v", memberIDs, exact.Features)
	}
	if err := exactTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	// Filtered filmstrip selection must execute the same predicate as the
	// viewport, for both point and cluster frontiers. An empty selector alone
	// does not expose a misplaced AND-prefixed compiled predicate.
	selectors := []struct {
		name     string
		selector catalogpredicate.Selector
		count    int
	}{
		{"scalar", catalogpredicate.Selector{Version: 7, Scalar: &catalogpredicate.Filter{FilenameTerms: []string{"places-0.jpg"}}}, 1},
		{"scalar-cluster", catalogpredicate.Selector{Version: 7, Scalar: &catalogpredicate.Filter{FilenameTerms: []string{"places-"}}}, 2},
		{"expression", catalogpredicate.Selector{Version: 7, Expression: &catalogpredicate.Expression{Version: 1, Root: catalogpredicate.ExpressionRoot{AnyOf: []catalogpredicate.ExpressionClause{{FilenameTerms: []string{"places-0.jpg"}}, {FilenameTerms: []string{"places-1.jpg"}}}}}}, 2},
	}
	for _, selected := range selectors {
		t.Run("filtered-filmstrip-"+selected.name, func(t *testing.T) {
			filteredScope := scope
			filteredScope.Selector = selected.selector
			bounds := Bounds{West: 19.9, South: 50.0, East: 20.0, North: 50.1}
			for _, zoom := range []int{22, 0} {
				viewport, err := repository.Viewport(ctx, filteredScope, ViewportQuery{Bounds: bounds, Zoom: zoom})
				if err != nil || len(viewport.Features) == 0 {
					t.Fatalf("filtered viewport: %v", err)
				}
				input := FilmstripInput{Kind: "points", Bounds: bounds, Zoom: zoom}
				if viewport.Features[0].Properties.Kind == "cluster" {
					input.Kind, input.FeatureID = "cluster", viewport.Features[0].ID
				} else {
					for _, feature := range viewport.Features {
						input.FeatureIDs = append(input.FeatureIDs, feature.ID)
					}
				}
				tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
				if err != nil {
					t.Fatal(err)
				}
				strip, queryErr := repository.FilmstripInTransaction(ctx, tx, filteredScope, input)
				rollbackErr := tx.Rollback(ctx)
				if queryErr != nil || len(strip.Members) != selected.count {
					t.Fatalf("filtered %s zoom=%d members=%d want=%d: %v", input.Kind, zoom, len(strip.Members), selected.count, queryErr)
				}
				if rollbackErr != nil {
					t.Fatal(rollbackErr)
				}
			}
		})
	}

	t.Run("analysis-tag-selector9-empty", func(t *testing.T) {
		// These mapped assets have no analysis projection. Execute the real
		// model-tag relation for current taxonomy nodes in an authorized library.
		var userID, nodeID, branchID string
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(display_name,state) VALUES('Places model-tag fixture','active') RETURNING user_id::text`).Scan(&userID); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role,state) VALUES($1::uuid,$2::uuid,'owner','active')`, authorizedLibrary, userID); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT node.node_id::text,node.parent_node_id::text
			FROM carlina.taxonomy_states AS state
			JOIN carlina.taxonomy_version_nodes AS node ON node.taxonomy_version_id=state.active_taxonomy_version_id AND node.library_id=state.library_id
			JOIN carlina.taxonomy_stable_nodes AS stable ON stable.node_id=node.node_id AND stable.library_id=node.library_id
			WHERE state.library_id=$1::uuid AND stable.node_key='subject.plant'`, authorizedLibrary).Scan(&nodeID, &branchID); err != nil {
			t.Fatal(err)
		}
		filteredScope := scope
		filteredScope.UserID = userID
		filteredScope.Selector = catalogpredicate.Selector{Version: catalogpredicate.AnalysisTagSelectorVersion, Scalar: &catalogpredicate.Filter{AnalysisTagNodeIDs: []string{nodeID}, AnalysisTagBranchNodeIDs: []string{branchID}}}
		viewport, err := repository.Viewport(ctx, filteredScope, ViewportQuery{Bounds: Bounds{West: 19.9, South: 50.0, East: 20.0, North: 50.1}, Zoom: 22})
		if err != nil || len(viewport.Features) != 0 || viewport.Truncated {
			t.Fatalf("model-tag selector9 viewport=%+v err=%v", viewport, err)
		}
	})

	crossing, err := repository.Viewport(ctx, scope, ViewportQuery{
		Bounds: Bounds{West: 170, South: -10, East: -170, North: 10}, Zoom: 22,
	})
	if err != nil {
		t.Fatalf("Viewport(antimeridian) error = %v", err)
	}
	if len(crossing.Features) != 2 {
		t.Fatalf("antimeridian features = %+v", crossing.Features)
	}

	hiddenScope := scope
	hiddenScope.Libraries = []LibraryAccess{{LibraryID: authorizedLibrary, Precision: PrecisionHidden}}
	hidden, err := repository.Viewport(ctx, hiddenScope, ViewportQuery{
		Bounds: Bounds{West: -180, South: -MaxMercatorLatitude, East: 180, North: MaxMercatorLatitude},
		Zoom:   0,
	})
	if err != nil || len(hidden.Features) != 0 {
		t.Fatalf("hidden viewport = %+v, %v", hidden, err)
	}

	limited, err := repository.Viewport(ctx, scope, ViewportQuery{
		Bounds: Bounds{West: -180, South: -MaxMercatorLatitude, East: 180, North: MaxMercatorLatitude},
		Zoom:   22,
		Limit:  1,
	})
	if err != nil || !limited.Truncated || len(limited.Features) != 1 {
		t.Fatalf("limited viewport = %+v, %v", limited, err)
	}

	assertViewportUsesLocationIndex(t, ctx, pool, scope, ViewportQuery{
		Bounds: Bounds{West: 19.9, South: 50.0, East: 20.0, North: 50.1}, Zoom: 18,
	})
}

func TestFilmstripRevalidatesCurrentViewportAndCapsCoincidentCluster(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	libraryID := insertMapLibrary(t, ctx, pool, suffix+".filmstrip")
	for index := 0; index < 66; index++ {
		insertMapAsset(t, ctx, pool, libraryID, suffix, 900+index, mapFixture{Longitude: 19.9375, Latitude: 50.05833333333333, Policy: PrecisionExact})
	}
	scope := Scope{CacheKey: "filmstrip-" + suffix, Libraries: []LibraryAccess{{LibraryID: libraryID, Precision: PrecisionExact}}, CoarseGeohashLength: 5}
	// A valid open-vector profile may stop below zoom 22. Its reachable
	// maximum must still be able to expand an aggregate truthfully.
	query := ViewportQuery{Bounds: Bounds{West: 19.9, South: 50.0, East: 20.0, North: 50.1}, Zoom: 18}
	viewport, err := repository.Viewport(ctx, scope, query)
	if err != nil || len(viewport.Features) != 1 || viewport.Features[0].Properties.Kind != "cluster" || viewport.Features[0].Properties.Count != 66 {
		t.Fatalf("Viewport() = %+v, %v", viewport, err)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	filmstrip, err := repository.FilmstripInTransaction(ctx, tx, scope, FilmstripInput{Kind: "cluster", Bounds: query.Bounds, Zoom: query.Zoom, FeatureID: viewport.Features[0].ID})
	if err != nil || filmstrip.ReleasedCount != 66 || !filmstrip.Truncated || len(filmstrip.Members) != 64 {
		t.Fatalf("FilmstripInTransaction() = %+v, %v", filmstrip, err)
	}
	if _, err := repository.FilmstripInTransaction(ctx, tx, scope, FilmstripInput{Kind: "cluster", Bounds: query.Bounds, Zoom: query.Zoom, FeatureID: "cluster:0123456789abcdef0123456789abcdef"}); !errors.Is(err, ErrFilmstripUnavailable) {
		t.Fatalf("stale cluster error = %v, want ErrFilmstripUnavailable", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestViewportRequiresLiveSourceAuthorityBeforeClustering(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{
		MaxConnections: 6, MinConnections: 0, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Source credential cleanup is registered later and must run while this
	// pool is still open; t.Cleanup's LIFO order provides that lifecycle.
	t.Cleanup(pool.Close)
	repository, err := New(pool)
	if err != nil {
		t.Fatal(err)
	}

	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	libraryID := insertMapLibrary(t, ctx, pool, suffix+".source-authority")
	local := mapFixture{Longitude: 19.9, Latitude: 50.1, Policy: PrecisionExact}
	source := mapFixture{Longitude: 20.1, Latitude: 50.3, Policy: PrecisionExact}
	insertMapAsset(t, ctx, pool, libraryID, suffix, 501, local)
	insertMapAsset(t, ctx, pool, libraryID, suffix, 502, source)
	var managedAssetID, sourceAssetID, sourceBlobID string
	if err := pool.QueryRow(ctx, `
		SELECT asset_id::text FROM carlina.asset_revisions
		WHERE library_id = $1::uuid AND source_filename = 'places-501.jpg'
	`, libraryID).Scan(&managedAssetID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT revision.asset_id::text, revision.blob_id::text
		FROM carlina.asset_revisions AS revision
		WHERE revision.library_id = $1::uuid AND revision.source_filename = 'places-502.jpg'
	`, libraryID).Scan(&sourceAssetID, &sourceBlobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE carlina.blobs SET purpose = 'cache' WHERE blob_id = $1::uuid
	`, sourceBlobID); err != nil {
		t.Fatal(err)
	}
	authority := insertMapSourceAuthority(t, ctx, pool, libraryID, sourceAssetID, suffix)
	scope := Scope{
		CacheKey:            "source-authority-" + suffix,
		Libraries:           []LibraryAccess{{LibraryID: libraryID, Precision: PrecisionExact}},
		CoarseGeohashLength: 5,
	}
	query := ViewportQuery{
		Bounds: Bounds{West: 19.0, South: 49.0, East: 21.0, North: 51.0}, Zoom: 0,
	}
	assertMapSourceVisibility(t, ctx, repository, scope, query, managedAssetID, local, true)
	assertViewportUsesLocationIndex(t, ctx, pool, scope, query)

	for _, test := range []struct {
		name    string
		disable func()
		restore func()
	}{
		{
			name: "source owner is disabled",
			disable: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.users
					SET state = 'disabled', disabled_at = clock_timestamp()
					WHERE user_id = $1::uuid`, authority.SourceOwnerID)
			},
			restore: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.users
					SET state = 'active', disabled_at = NULL
					WHERE user_id = $1::uuid`, authority.SourceOwnerID)
			},
		},
		{
			name: "source owner membership is revoked",
			disable: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships
					SET state = 'revoked', revoked_at = clock_timestamp(),
						membership_revision = membership_revision + 1, updated_at = clock_timestamp()
					WHERE library_id = $1::uuid AND user_id = $2::uuid`, libraryID, authority.SourceOwnerID)
			},
			restore: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.library_memberships
					SET state = 'active', revoked_at = NULL,
						membership_revision = membership_revision + 1, updated_at = clock_timestamp()
					WHERE library_id = $1::uuid AND user_id = $2::uuid`, libraryID, authority.SourceOwnerID)
			},
		},
		{
			name: "source object missing",
			disable: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET state = 'missing', missing_at = clock_timestamp() WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
			restore: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET state = 'active', missing_at = NULL WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
		},
		{
			name: "cached materialization pin mismatches source object",
			disable: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET etag = '"places-v2"' WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
			restore: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.source_objects
					SET etag = '"places-v1"' WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
			},
		},
		{
			name: "source grant revoked",
			disable: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.source_grants
					SET state = 'revoked', revoked_at = clock_timestamp() WHERE source_grant_id = $1::uuid`, authority.SourceGrantID)
			},
			restore: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.source_grants
					SET state = 'active', revoked_at = NULL WHERE source_grant_id = $1::uuid`, authority.SourceGrantID)
			},
		},
		{
			name: "connector account is non-active",
			disable: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.connector_accounts
					SET state = 'reauthorization_required' WHERE connector_account_id = $1::uuid`, authority.ConnectorAccountID)
			},
			restore: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.connector_accounts
					SET state = 'active' WHERE connector_account_id = $1::uuid`, authority.ConnectorAccountID)
			},
		},
		{
			name: "app password credential is non-active",
			disable: func() {
				mustMapAuthorityExec(t, ctx, pool, `UPDATE carlina.connector_credentials
					SET state = 'superseded', revoked_at = clock_timestamp() WHERE credential_id = $1::uuid`, authority.CredentialID)
			},
			restore: func() {
				authority.CredentialID = replaceMapSourceCredential(t, ctx, pool, authority.CredentialID, authority.ConnectorAccountID)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.disable()
			assertMapSourceVisibility(t, ctx, repository, scope, query, managedAssetID, local, false)
			test.restore()
			assertMapSourceVisibility(t, ctx, repository, scope, query, managedAssetID, local, true)
		})
	}
	mustMapAuthorityExec(t, ctx, pool, `
		DELETE FROM carlina.source_objects WHERE source_object_id = $1::uuid`, authority.SourceObjectID)
	var remainingSourceAssets int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.source_assets WHERE asset_id = $1::uuid
	`, sourceAssetID).Scan(&remainingSourceAssets); err != nil {
		t.Fatal(err)
	}
	if remainingSourceAssets != 0 {
		t.Fatalf("source-object cascade left %d source_assets rows", remainingSourceAssets)
	}
	assertMapSourceVisibility(t, ctx, repository, scope, query, managedAssetID, local, false)
}

func assertMapSourceVisibility(t *testing.T, ctx context.Context, repository *Repository,
	scope Scope, query ViewportQuery, managedAssetID string, managed mapFixture, sourceVisible bool,
) {
	t.Helper()
	viewport, err := repository.Viewport(ctx, scope, query)
	if err != nil {
		t.Fatalf("Viewport() error = %v", err)
	}
	if len(viewport.Features) != 1 {
		t.Fatalf("Viewport() features = %+v, want one cluster or photo", viewport.Features)
	}
	feature := viewport.Features[0]
	if sourceVisible {
		if feature.Properties.Kind != "cluster" || feature.Properties.Count != 2 {
			t.Fatalf("visible source map cluster = %+v, want count 2", feature)
		}
		if feature.Geometry.Coordinates == [2]float64{managed.Longitude, managed.Latitude} {
			t.Fatalf("visible source map centroid reused managed-local coordinate: %+v", feature)
		}
		return
	}
	if feature.Properties.Kind != "photo" || feature.Properties.Count != 1 ||
		feature.Properties.AssetID != managedAssetID ||
		feature.Geometry.Coordinates != [2]float64{managed.Longitude, managed.Latitude} {
		t.Fatalf("hidden source map eligibility = %+v, want managed local photo", feature)
	}
}

type mapSourceAuthority struct {
	SourceOwnerID      string
	SourceObjectID     string
	SourceGrantID      string
	ConnectorAccountID string
	CredentialID       string
}

const mapIntegrationCredentialKeyID = "places-test-key"

func insertMapSourceAuthority(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	libraryID, assetID, suffix string,
) mapSourceAuthority {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	ensureMapCredentialAuthority(t, ctx, transaction)
	result := mapSourceAuthority{}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.users (username, display_name)
		VALUES ($1, 'Map source owner') RETURNING user_id::text
	`, "places.source-owner."+suffix).Scan(&result.SourceOwnerID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.library_memberships (library_id, user_id, role, created_by)
		VALUES ($1::uuid, $2::uuid, 'owner', $2::uuid)
	`, libraryID, result.SourceOwnerID); err != nil {
		t.Fatal(err)
	}
	originRevisionID, err := testsupport.EnsureNextcloudOriginPin(ctx, transaction, "https://cloud.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_accounts (
			user_id, provider, server_url, origin_revision_id, external_subject, login_name
		) VALUES ($1::uuid, 'nextcloud', 'https://cloud.example.test', $2::uuid, $3, $3)
		RETURNING connector_account_id::text
	`, result.SourceOwnerID, originRevisionID, "places-authority-"+suffix).Scan(&result.ConnectorAccountID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('n', 12)::bytea, repeat('c', 17)::bytea, 1)
		RETURNING credential_id::text
	`, result.ConnectorAccountID, mapIntegrationCredentialKeyID).Scan(&result.CredentialID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_grants (connector_account_id, library_id, root_path)
		VALUES ($1::uuid, $2::uuid, '/Photos') RETURNING source_grant_id::text
	`, result.ConnectorAccountID, libraryID).Scan(&result.SourceGrantID); err != nil {
		t.Fatal(err)
	}
	var scanID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_scans (
			source_grant_id, grant_revision, source_binding_id, authority_revision,
			pending_paths, started_by, state, completed_at
		) VALUES ($1::uuid, 1, $1::uuid, 1, ARRAY[]::text[], $2::uuid, 'completed', clock_timestamp())
		RETURNING scan_id::text
	`, result.SourceGrantID, result.SourceOwnerID).Scan(&scanID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.source_objects (
			source_grant_id, source_binding_id, connector_account_id, library_id, external_id, identity_kind,
			path, name, is_collection, media_type, etag, content_length, seen_scan_id
		) VALUES (
			$1::uuid, $1::uuid, $2::uuid, $3::uuid, $4, 'fileid',
			'/Photos/' || (SELECT source_filename FROM carlina.asset_revisions WHERE asset_id=$6::uuid AND library_id=$3::uuid),
			(SELECT source_filename FROM carlina.asset_revisions WHERE asset_id=$6::uuid AND library_id=$3::uuid),
			false, 'image/jpeg', '"places-v1"', 128, $5::uuid
		) RETURNING source_object_id::text
	`, result.SourceGrantID, result.ConnectorAccountID, libraryID,
		"places-source-"+suffix, scanID, assetID).Scan(&result.SourceObjectID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_assets (
			source_object_id, source_grant_id, source_binding_id, connector_account_id, library_id, asset_id
		) VALUES ($1::uuid, $2::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid)
	`, result.SourceObjectID, result.SourceGrantID, result.ConnectorAccountID, libraryID, assetID); err != nil {
		t.Fatal(err)
	}
	var cacheBlobID, revisionID, inspectionJobID string
	if err := transaction.QueryRow(ctx, `
		SELECT revision.blob_id::text, revision.revision_id::text, revision.inspection_job_id::text
		FROM carlina.asset_revisions AS revision
		JOIN carlina.assets AS asset
		  ON asset.current_revision_id = revision.revision_id
		WHERE revision.asset_id = $1::uuid AND revision.library_id = $2::uuid
	`, assetID, libraryID).Scan(&cacheBlobID, &revisionID, &inspectionJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.source_materializations (
			source_object_id, asset_id, library_id, requested_by, materialization_job_id,
			source_etag, source_byte_length, source_media_type, state,
			cache_blob_id, revision_id, inspection_job_id, source_binding_id,
			selection_policy_id, selection_generation, selection_digest,
			source_name, source_modified_at, completed_at
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid,
			'"places-v1"', 128, 'image/jpeg', 'cached',
			$6::uuid, $7::uuid, $5::uuid,
			(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid),
			(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT selection_generation FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid)),
			(SELECT definition_digest FROM carlina.source_selection_policies WHERE policy_id=(SELECT active_policy_id FROM carlina.source_bindings WHERE source_binding_id=(SELECT source_binding_id FROM carlina.source_objects WHERE source_object_id=$1::uuid))),
			(SELECT source_filename FROM carlina.asset_revisions WHERE revision_id=$7::uuid),
			(SELECT source_modified_at FROM carlina.asset_revisions WHERE revision_id=$7::uuid),
			clock_timestamp()
		)
	`, result.SourceObjectID, assetID, libraryID, result.SourceOwnerID,
		inspectionJobID, cacheBlobID, revisionID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	cleanupMapSourceCredentials(t, pool, result.ConnectorAccountID)
	return result
}

func ensureMapCredentialAuthority(t *testing.T, ctx context.Context, transaction pgx.Tx) {
	t.Helper()
	var generation int64
	var activeKeyID *string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton
		FOR UPDATE`).Scan(&generation, &activeKeyID); err != nil {
		t.Fatal(err)
	}
	switch {
	case generation == 0 && activeKeyID == nil:
		result, err := transaction.Exec(ctx, `
			UPDATE carlina.installation
			SET credential_active_key_id = $1, credential_key_generation = 1
			WHERE singleton`, mapIntegrationCredentialKeyID)
		if err != nil {
			t.Fatal(err)
		}
		if result.RowsAffected() != 1 {
			t.Fatalf("initialize places test credential authority affected %d rows, want 1", result.RowsAffected())
		}
	case generation == 1 && activeKeyID != nil && *activeKeyID == mapIntegrationCredentialKeyID:
	default:
		t.Fatalf("unexpected places test credential authority state: generation=%d key-present=%t", generation, activeKeyID != nil)
	}
	var initializedGeneration int64
	var initializedKeyID string
	if err := transaction.QueryRow(ctx, `
		SELECT credential_key_generation, credential_active_key_id
		FROM carlina.installation
		WHERE singleton`).Scan(&initializedGeneration, &initializedKeyID); err != nil {
		t.Fatal(err)
	}
	if initializedGeneration != 1 || initializedKeyID != mapIntegrationCredentialKeyID {
		t.Fatalf("places test credential authority was not initialized at generation one with the configured key")
	}
}

func replaceMapSourceCredential(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	credentialID, connectorAccountID string,
) string {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	ensureMapCredentialAuthority(t, ctx, transaction)
	var previousState, previousKeyID string
	var previousEnvelopeVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT state, key_id, envelope_version
		FROM carlina.connector_credentials
		WHERE credential_id = $1::uuid
		FOR UPDATE`, credentialID).Scan(&previousState, &previousKeyID, &previousEnvelopeVersion); err != nil {
		t.Fatal(err)
	}
	if previousState != "superseded" || previousKeyID != mapIntegrationCredentialKeyID || previousEnvelopeVersion != 1 {
		t.Fatalf("superseded places credential did not retain its original authority envelope")
	}
	var replacementID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.connector_credentials (
			connector_account_id, secret_kind, key_id, nonce, ciphertext, envelope_version
		) VALUES ($1::uuid, 'app_password', $2, repeat('n', 12)::bytea, repeat('c', 17)::bytea, 1)
		RETURNING credential_id::text
	`, connectorAccountID, mapIntegrationCredentialKeyID).Scan(&replacementID); err != nil {
		t.Fatal(err)
	}
	var replacementState, replacementKeyID string
	var replacementEnvelopeVersion int64
	if err := transaction.QueryRow(ctx, `
		SELECT state, key_id, envelope_version
		FROM carlina.connector_credentials
		WHERE credential_id = $1::uuid`, replacementID).Scan(&replacementState, &replacementKeyID, &replacementEnvelopeVersion); err != nil {
		t.Fatal(err)
	}
	if replacementState != "active" || replacementKeyID != mapIntegrationCredentialKeyID || replacementEnvelopeVersion != 1 {
		t.Fatalf("replacement places credential did not begin as an active generation-one envelope")
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return replacementID
}

func cleanupMapSourceCredentials(t *testing.T, pool *pgxpool.Pool, connectorAccountID string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanupContext, `
			DELETE FROM carlina.connector_credentials
			WHERE connector_account_id = $1::uuid`, connectorAccountID); err != nil {
			t.Errorf("cleanup places source credentials: %v", err)
		}
	})
}

func mustMapAuthorityExec(t *testing.T, ctx context.Context, pool *pgxpool.Pool,
	statement string, arguments ...any,
) {
	t.Helper()
	if _, err := pool.Exec(ctx, statement, arguments...); err != nil {
		t.Fatal(err)
	}
}

type mapFixture struct {
	Longitude float64
	Latitude  float64
	Policy    Precision
}

type mapTestPool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Begin(context.Context) (pgx.Tx, error)
}

func insertMapLibrary(t *testing.T, ctx context.Context, pool mapTestPool, key string) string {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	var storeID, libraryID string
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.stores (backend_key, kind)
		VALUES ($1, 'local') RETURNING store_id::text
	`, "places."+key).Scan(&storeID); err != nil {
		t.Fatalf("insert map store: %v", err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBindingTx(ctx, transaction,
		"places."+key, "Places integration "+key, storeID, "", ""); insertErr != nil {
		t.Fatalf("insert map library: %v", insertErr)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return libraryID
}

func insertMapAsset(t *testing.T, ctx context.Context, pool mapTestPool, libraryID, suffix string, index int, fixture mapFixture) {
	t.Helper()
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s:%d", suffix, index)))
	sha := hex.EncodeToString(digest[:])
	var storeID, blobID, assetID, jobID, revisionID string
	if err := transaction.QueryRow(ctx, `
		SELECT original_store_id::text FROM carlina.libraries WHERE library_id = $1::uuid
	`, libraryID).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		) VALUES ($1::uuid, $2::uuid, 'original', $3, $4, 128, 'image/jpeg')
		RETURNING blob_id::text
	`, libraryID, storeID, "places/"+sha+".jpg", sha).Scan(&blobID); err != nil {
		t.Fatalf("insert map blob: %v", err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.assets (library_id) VALUES ($1::uuid)
		RETURNING asset_id::text
	`, libraryID).Scan(&assetID); err != nil {
		t.Fatalf("insert map asset: %v", err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.jobs (queue, kind, state, result, finished_at)
		VALUES ('media', 'media.inspect', 'succeeded', '{}'::jsonb, clock_timestamp())
		RETURNING job_id::text
	`).Scan(&jobID); err != nil {
		t.Fatalf("insert map job: %v", err)
	}
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions (
			asset_id, library_id, blob_id, revision_number, source_filename,
			media_type, byte_length, sha256, state, width, height, captured_at,
			source_width, source_height, orientation, inspection_version,
			inspected_at, inspection_job_id
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 1, $4, 'image/jpeg', 128, $5,
			'ready', 24, 16, '2026-08-04T10:34:56Z'::timestamptz,
			24, 16, 1, 'test-v1', clock_timestamp(), $6::uuid
		) RETURNING revision_id::text
	`, assetID, libraryID, blobID, fmt.Sprintf("places-%d.jpg", index), sha, jobID).Scan(&revisionID); err != nil {
		t.Fatalf("insert map revision: %v", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.assets SET current_revision_id = $2::uuid
		WHERE asset_id = $1::uuid
	`, assetID, revisionID); err != nil {
		t.Fatalf("select map current revision: %v", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.asset_locations (
			revision_id, asset_id, library_id, source, source_revision, point, release_policy
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, 'exif', 'test-v1',
			ST_SetSRID(ST_MakePoint($4, $5), 4326), $6
		)
	`, revisionID, assetID, libraryID, fixture.Longitude, fixture.Latitude, fixture.Policy); err != nil {
		t.Fatalf("insert map location: %v", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func assertViewportUsesLocationIndex(t *testing.T, ctx context.Context, pool mapTestPool, scope Scope, query ViewportQuery) {
	t.Helper()
	normalizedScope, err := normalizeScope(scope)
	if err != nil {
		t.Fatal(err)
	}
	normalizedQuery, err := normalizeQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	statement, arguments, err := buildViewportQuery(normalizedScope, normalizedQuery)
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = transaction.Rollback(ctx) }()
	if _, err := transaction.Exec(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := transaction.Query(ctx, "EXPLAIN (COSTS OFF) "+statement, arguments...)
	if err != nil {
		t.Fatalf("explain viewport query: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "asset_locations_point_gist") &&
		!strings.Contains(plan.String(), "asset_locations_library_updated") {
		t.Fatalf("viewport plan does not use a bounded location index:\n%s", plan.String())
	}
}
