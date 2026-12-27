//go:build integration

package identity

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalogpredicate"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/places"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

func TestResolveResultMapAccessBindsLiveTokenToExactActor(t *testing.T) {
	databaseURL := testdb.URL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := database.Open(ctx, databaseURL, database.PoolSettings{MaxConnections: 6, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	var storeID, libraryID, ownerID, foreignID, ownerSessionID, secondOwnerSessionID, foreignSessionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.stores(backend_key,kind) VALUES($1,'local') RETURNING store_id::text`, "result-map-"+suffix).Scan(&storeID); err != nil {
		t.Fatal(err)
	}
	var insertErr error
	if libraryID, insertErr = testsupport.InsertLibraryWithMigrationBinding(ctx, pool, "result-map-"+suffix, "Result map integration", storeID, "", ""); insertErr != nil {
		t.Fatal(insertErr)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES('Result map owner') RETURNING user_id::text`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(display_name) VALUES('Result map foreign') RETURNING user_id::text`).Scan(&foreignID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_memberships(library_id,user_id,role) VALUES($1::uuid,$2::uuid,'owner')`, libraryID, ownerID); err != nil {
		t.Fatal(err)
	}
	for index, target := range []*string{&ownerSessionID, &secondOwnerSessionID} {
		if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,$2,$3,1,clock_timestamp()+interval '30 minutes',clock_timestamp()+interval '1 hour') RETURNING session_id::text`, ownerID, hashSecret("result-owner-session-"+suffix+strconv.Itoa(index)), strings.Repeat("b", 64)).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.sessions(user_id,token_hash,csrf_hash,auth_revision,idle_expires_at,absolute_expires_at) VALUES($1::uuid,$2,$3,1,clock_timestamp()+interval '30 minutes',clock_timestamp()+interval '1 hour') RETURNING session_id::text`, foreignID, hashSecret("result-foreign-session-"+suffix), strings.Repeat("d", 64)).Scan(&foreignSessionID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM carlina.users WHERE user_id IN ($1::uuid,$2::uuid)`, ownerID, foreignID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM carlina.libraries WHERE library_id=$1::uuid`, libraryID)
		_, _ = pool.Exec(cleanupCtx, `DELETE FROM carlina.stores WHERE store_id=$1::uuid`, storeID)
	})

	repository := &Repository{pool: pool, now: time.Now}
	validToken := insertResultMapToken(t, ctx, pool, ownerID, ownerSessionID, libraryID, time.Now().Add(time.Minute))
	scope, err := repository.ResolveResultMapAccess(ctx, validToken, ownerID, ownerSessionID)
	if err != nil || len(scope.Libraries) != 1 || scope.Libraries[0].LibraryID != libraryID {
		t.Fatalf("exact actor resolution = %+v, %v", scope, err)
	}
	if _, err := repository.ResolveMapAccess(ctx, validToken); err != nil {
		t.Fatalf("ordinary map resolution changed: %v", err)
	}
	var analysisNodeID, analysisBranchID string
	if err := pool.QueryRow(ctx, `
		SELECT node.node_id::text,node.parent_node_id::text
		FROM carlina.taxonomy_states AS state
		JOIN carlina.taxonomy_version_nodes AS node ON node.taxonomy_version_id=state.active_taxonomy_version_id AND node.library_id=state.library_id
		JOIN carlina.taxonomy_stable_nodes AS stable ON stable.node_id=node.node_id AND stable.library_id=node.library_id
		WHERE state.library_id=$1::uuid AND stable.node_key='subject.plant'`, libraryID).Scan(&analysisNodeID, &analysisBranchID); err != nil {
		t.Fatal(err)
	}
	analysisDocument, analysisDocumentDigest, _, analysisSelector, err := canonicalMapFilterDocument([]string{libraryID}, catalogpredicate.Selector{
		Version: catalogpredicate.AnalysisTagSelectorVersion, Scalar: &catalogpredicate.Filter{AnalysisTagNodeIDs: []string{analysisNodeID}, AnalysisTagBranchNodeIDs: []string{analysisBranchID}},
	})
	if err != nil {
		t.Fatal(err)
	}
	analysisToken := insertResultMapTokenWithDocument(t, ctx, pool, ownerID, ownerSessionID, libraryID, time.Now().Add(time.Minute), analysisDocument, analysisDocumentDigest)
	analysisScope, err := repository.ResolveResultMapAccess(ctx, analysisToken, ownerID, ownerSessionID)
	if err != nil || analysisScope.UserID != ownerID || len(analysisScope.Libraries) != 1 || analysisScope.Libraries[0].LibraryID != libraryID || analysisScope.Selector.Version != catalogpredicate.AnalysisTagSelectorVersion || analysisScope.SelectorDigest != analysisSelector.Digest() || analysisScope.Selector.Digest() != analysisSelector.Digest() {
		t.Fatalf("selector9 exact actor resolution=%+v err=%v", analysisScope, err)
	}
	for name, actor := range map[string][2]string{"foreign user": {foreignID, ownerSessionID}, "foreign session": {ownerID, foreignSessionID}, "second owner session": {ownerID, secondOwnerSessionID}} {
		if _, err := repository.ResolveResultMapAccess(ctx, analysisToken, actor[0], actor[1]); !errors.Is(err, places.ErrUnauthenticated) {
			t.Fatalf("selector9 %s denial=%v", name, err)
		}
	}
	// This is a current-authority witness fixture, not model publication
	// evidence. The ordinary epoch guard requires its first generation to be 1.
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.library_analysis_projection_epochs(library_id,generation) VALUES($1::uuid,1)`, libraryID); err != nil {
		t.Fatal(err)
	}
	afterAnalysisEpoch, err := repository.ResolveResultMapAccess(ctx, analysisToken, ownerID, ownerSessionID)
	if err != nil || afterAnalysisEpoch.CacheKey == analysisScope.CacheKey || afterAnalysisEpoch.SelectorDigest != analysisScope.SelectorDigest || afterAnalysisEpoch.Selector.Version != catalogpredicate.AnalysisTagSelectorVersion || afterAnalysisEpoch.Selector.Digest() != analysisSelector.Digest() || afterAnalysisEpoch.UserID != ownerID || len(afterAnalysisEpoch.Libraries) != 1 || afterAnalysisEpoch.Libraries[0].LibraryID != libraryID {
		t.Fatalf("selector9 analysis epoch did not rotate exact scope=%+v err=%v", afterAnalysisEpoch, err)
	}
	legacyToken := insertLegacyResultMapToken(t, ctx, pool, ownerID, ownerSessionID, libraryID, time.Now().Add(time.Minute))
	if _, err := repository.ResolveResultMapAccess(ctx, legacyToken, ownerID, ownerSessionID); !errors.Is(err, places.ErrUnauthenticated) {
		t.Fatalf("legacy map token = %v, want unauthenticated", err)
	}
	for name, token := range map[string]string{
		"mismatched digest":        insertResultMapTokenWithDigest(t, ctx, pool, ownerID, ownerSessionID, libraryID, time.Now().Add(time.Minute), strings.Repeat("e", 64)),
		"extra outer field":        insertResultMapTokenWithDocument(t, ctx, pool, ownerID, ownerSessionID, libraryID, time.Now().Add(time.Minute), mapFilterDocumentWithExtraField(t, libraryID), ""),
		"malformed outer document": insertResultMapTokenWithDocument(t, ctx, pool, ownerID, ownerSessionID, libraryID, time.Now().Add(time.Minute), malformedMapFilterDocument(t), strings.Repeat("a", 64)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := repository.ResolveResultMapAccess(ctx, token, ownerID, ownerSessionID); !errors.Is(err, places.ErrUnauthenticated) {
				t.Fatalf("ResolveResultMapAccess() = %v, want unauthenticated", err)
			}
		})
	}
	for name, actor := range map[string]string{
		"foreign user":    foreignID + ":" + ownerSessionID,
		"foreign session": ownerID + ":" + foreignSessionID,
	} {
		t.Run(name, func(t *testing.T) {
			parts := strings.Split(actor, ":")
			if _, err := repository.ResolveResultMapAccess(ctx, validToken, parts[0], parts[1]); !errors.Is(err, places.ErrUnauthenticated) {
				t.Fatalf("ResolveResultMapAccess() = %v, want unauthenticated", err)
			}
		})
	}
	revokedToken := insertResultMapToken(t, ctx, pool, ownerID, ownerSessionID, libraryID, time.Now().Add(time.Minute))
	if _, err := pool.Exec(ctx, `UPDATE carlina.map_filter_tokens SET revoked_at=clock_timestamp() WHERE token_hash=$1`, hashSecret(revokedToken)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveResultMapAccess(ctx, revokedToken, ownerID, ownerSessionID); !errors.Is(err, places.ErrUnauthenticated) {
		t.Fatalf("revoked token = %v, want unauthenticated", err)
	}
	expiredToken := insertResultMapToken(t, ctx, pool, ownerID, secondOwnerSessionID, libraryID, time.Now().Add(time.Minute))
	if _, err := pool.Exec(ctx, `UPDATE carlina.map_filter_tokens SET created_at=clock_timestamp()-interval '2 minutes',expires_at=clock_timestamp()-interval '1 minute' WHERE token_hash=$1`, hashSecret(expiredToken)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.ResolveResultMapAccess(ctx, expiredToken, ownerID, secondOwnerSessionID); !errors.Is(err, places.ErrUnauthenticated) {
		t.Fatalf("expired token = %v, want unauthenticated", err)
	}
}

func insertResultMapToken(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, sessionID, libraryID string, expiresAt time.Time) string {
	t.Helper()
	document, digest := canonicalEmptyMapFilterDocument(t, libraryID)
	return insertResultMapTokenWithDocument(t, ctx, pool, userID, sessionID, libraryID, expiresAt, document, digest)
}

func insertResultMapTokenWithDigest(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, sessionID, libraryID string, expiresAt time.Time, digest string) string {
	t.Helper()
	document, _ := canonicalEmptyMapFilterDocument(t, libraryID)
	return insertResultMapTokenWithDocument(t, ctx, pool, userID, sessionID, libraryID, expiresAt, document, digest)
}

func canonicalEmptyMapFilterDocument(t *testing.T, libraryID string) ([]byte, string) {
	t.Helper()
	document, digest, _, _, err := canonicalMapFilterDocument([]string{libraryID}, catalogpredicate.Selector{
		Version: catalogpredicate.SelectorVersion,
		Scalar:  &catalogpredicate.Filter{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return document, digest
}

func mapFilterDocumentWithExtraField(t *testing.T, libraryID string) []byte {
	t.Helper()
	selectorDocument, err := (catalogpredicate.Selector{Version: catalogpredicate.SelectorVersion, Scalar: &catalogpredicate.Filter{}}).CanonicalJSON()
	if err != nil {
		t.Fatal(err)
	}
	document, err := json.Marshal(map[string]any{
		"version":     mapFilterDocumentVersion,
		"library_ids": []string{libraryID},
		"selector":    json.RawMessage(selectorDocument),
		"unexpected":  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func malformedMapFilterDocument(t *testing.T) []byte {
	t.Helper()
	document, err := json.Marshal(map[string]any{
		"version":     mapFilterDocumentVersion,
		"library_ids": []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func insertResultMapTokenWithDocument(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, sessionID, libraryID string, expiresAt time.Time, document []byte, digest string) string {
	t.Helper()
	if digest == "" {
		_, digest = canonicalEmptyMapFilterDocument(t, libraryID)
	}
	token, tokenHash, err := newOpaqueSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.map_filter_tokens(token_hash,user_id,session_id,filter_document,filter_digest,created_at,expires_at) VALUES($1,$2::uuid,$3::uuid,$4::jsonb,$5,LEAST(clock_timestamp(),$6::timestamptz-interval '1 minute'),$6)`, tokenHash, userID, sessionID, document, digest, expiresAt); err != nil {
		t.Fatal(err)
	}
	return token
}

func insertLegacyResultMapToken(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, sessionID, libraryID string, expiresAt time.Time) string {
	t.Helper()
	token, tokenHash, err := newOpaqueSecret()
	if err != nil {
		t.Fatal(err)
	}
	document, err := json.Marshal(mapFilterDocument{LibraryIDs: []string{libraryID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.map_filter_tokens(token_hash,user_id,session_id,filter_document,filter_digest,created_at,expires_at) VALUES($1,$2::uuid,$3::uuid,$4::jsonb,$5,LEAST(clock_timestamp(),$6::timestamptz-interval '1 minute'),$6)`, tokenHash, userID, sessionID, document, strings.Repeat("f", 64), expiresAt); err != nil {
		t.Fatal(err)
	}
	return token
}
