package tags

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

// Repository keeps taxonomy and tag state deliberately separate from media
// metadata. All writes are serializable, append-only commands with a mutable
// CAS head row.
type Repository struct{ pool *pgxpool.Pool }

const (
	// Catalog tag projection advances intentionally serialize writers from the
	// same library. A caller deadline is authoritative; requests without one
	// receive this bounded local budget so retrying a PostgreSQL serialization
	// abort cannot spin forever under sustained write contention.
	tagSerializationRetryBudget = 30 * time.Second
	tagSerializationRetryBase   = 5 * time.Millisecond
	tagSerializationRetryMax    = 100 * time.Millisecond
)

func NewRepository(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("tags repository requires a database")
	}
	return &Repository{pool: pool}, nil
}

func (repository *Repository) TaxonomyStatus(ctx context.Context, actor Actor, libraryID string) (TaxonomyStatus, error) {
	var err error
	if libraryID, err = normalizeUUID(libraryID); err != nil {
		return TaxonomyStatus{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, false); err != nil {
		return TaxonomyStatus{}, ErrInvalidInput
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return TaxonomyStatus{}, fmt.Errorf("begin taxonomy status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := authorizeLibrary(ctx, tx, actor, libraryID, false, false); err != nil {
		return TaxonomyStatus{}, err
	}
	status, err := readTaxonomyStatus(ctx, tx, libraryID)
	if err != nil {
		return TaxonomyStatus{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return TaxonomyStatus{}, fmt.Errorf("commit taxonomy status: %w", err)
	}
	return status, nil
}

func (repository *Repository) ApplyTaxonomy(ctx context.Context, actor Actor, input TaxonomyInput) (status TaxonomyStatus, resultErr error) {
	var digest string
	var recoverable bool
	defer func() {
		if resultErr == nil || !recoverable || !isConcurrency(resultErr) {
			resultErr = classify(resultErr)
			return
		}
		replayed, found, err := repository.recoverTaxonomyReplay(ctx, actor, input, digest)
		if err != nil {
			resultErr = err
			return
		}
		if found {
			status, resultErr = replayed, nil
			return
		}
		resultErr = classify(resultErr)
	}()
	var err error
	if input.LibraryID, err = normalizeUUID(input.LibraryID); err != nil || input.ExpectedGeneration < 1 {
		return TaxonomyStatus{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, true); err != nil {
		return TaxonomyStatus{}, ErrInvalidInput
	}
	if input.IdempotencyKey, err = normalizeIdempotency(input.IdempotencyKey); err != nil {
		return TaxonomyStatus{}, ErrInvalidInput
	}
	if err := normalizeTaxonomyInput(&input); err != nil {
		return TaxonomyStatus{}, err
	}
	digest, recoverable = taxonomyDigest(input), true
	return database.Retry(ctx, func() (TaxonomyStatus, error) {
		return repository.applyTaxonomyOnce(ctx, actor, input, digest)
	})
}

func (repository *Repository) applyTaxonomyOnce(ctx context.Context, actor Actor, input TaxonomyInput, digest string) (TaxonomyStatus, error) {
	var status TaxonomyStatus
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return TaxonomyStatus{}, fmt.Errorf("begin taxonomy command: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := authorizeLibrary(ctx, tx, actor, input.LibraryID, true, false); err != nil {
		return TaxonomyStatus{}, err
	}
	state, err := lockTaxonomyState(ctx, tx, input.LibraryID)
	if err != nil {
		return TaxonomyStatus{}, err
	}
	if _, err := authorizeLibrary(ctx, tx, actor, input.LibraryID, true, true); err != nil {
		return TaxonomyStatus{}, err
	}
	if replay, err := readTaxonomyReplay(ctx, tx, input.LibraryID, actor.UserID, input.IdempotencyKey); err != nil {
		return TaxonomyStatus{}, err
	} else if replay.found {
		if replay.digest != digest {
			return TaxonomyStatus{}, ErrReplayConflict
		}
		status, err = readTaxonomyStatus(ctx, tx, input.LibraryID)
		if err != nil {
			return TaxonomyStatus{}, err
		}
		status.Replayed = true
		if err := tx.Commit(ctx); err != nil {
			return TaxonomyStatus{}, err
		}
		return status, nil
	}
	if state.generation != input.ExpectedGeneration {
		return TaxonomyStatus{}, ErrGeneration
	}
	oldNodes, err := readTaxonomyNodes(ctx, tx, state.versionID, input.LibraryID)
	if err != nil {
		return TaxonomyStatus{}, err
	}
	nodes, newNodeID, err := applyTaxonomyOperation(ctx, tx, input, oldNodes, input.LibraryID)
	if err != nil {
		return TaxonomyStatus{}, err
	}
	if err := validateStableCardinalityTransition(oldNodes, nodes); err != nil {
		return TaxonomyStatus{}, err
	}
	if err := validateTree(nodes); err != nil {
		return TaxonomyStatus{}, err
	}
	versionID, err := insertTaxonomyVersion(ctx, tx, input, state, actor, digest, nodes)
	if err != nil {
		return TaxonomyStatus{}, err
	}
	result, err := tx.Exec(ctx, `UPDATE carlina.taxonomy_states SET generation=$2, active_taxonomy_version_id=$3::uuid, updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$4`, input.LibraryID, state.generation+1, versionID, state.generation)
	if err != nil {
		return TaxonomyStatus{}, fmt.Errorf("advance taxonomy state: %w", err)
	}
	if result.RowsAffected() != 1 {
		return TaxonomyStatus{}, ErrGeneration
	}
	if input.Operation == TaxonomyMove || input.Operation == TaxonomyRestore {
		if err := refreshMovedTags(ctx, tx, input.LibraryID); err != nil {
			return TaxonomyStatus{}, err
		}
	}
	if err := insertAudit(ctx, tx, actor, input.LibraryID, taxonomyEvent(input.Operation), "library_taxonomy", input.LibraryID, map[string]any{"generation": state.generation + 1, "operation": input.Operation, "taxonomy_version_id": versionID, "node_id": newNodeID, "node_count": len(nodes), "command_sha256": digest}); err != nil {
		return TaxonomyStatus{}, err
	}
	status, err = readTaxonomyStatus(ctx, tx, input.LibraryID)
	if err != nil {
		return TaxonomyStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return TaxonomyStatus{}, err
	}
	return status, nil
}

// refreshMovedTags is for photos with tags of an AI service. Whether such a tag
// counts depends on what is above it.
func refreshMovedTags(ctx context.Context, tx pgx.Tx, libraryID string) error {
	rows, err := tx.Query(ctx, `
		SELECT asset.asset_id::text
		FROM carlina.assets AS asset
		JOIN carlina.asset_analysis_projections AS seen
		  ON seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id
		WHERE asset.library_id = $1::uuid AND cardinality(seen.model_tag_node_ids) > 0`, libraryID)
	if err != nil {
		return fmt.Errorf("find photos of moved tags: %w", err)
	}
	assetIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("find photos of moved tags: %w", err)
	}
	return phototags.Refresh(ctx, tx, assetIDs)
}

func normalizeTaxonomyInput(input *TaxonomyInput) error {
	switch input.Operation {
	case TaxonomyCreate:
		if input.NodeID != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
		var err error
		if input.ParentNodeID, err = normalizeUUID(input.ParentNodeID); err != nil {
			return ErrInvalidInput
		}
		if input.Label, err = normalizeLabel(input.Label); err != nil {
			return ErrInvalidInput
		}
	case TaxonomyRename:
		var err error
		if input.NodeID, err = normalizeUUID(input.NodeID); err != nil {
			return ErrInvalidInput
		}
		if input.Label, err = normalizeLabel(input.Label); err != nil {
			return ErrInvalidInput
		}
		if input.ParentNodeID != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
	case TaxonomyMove:
		var err error
		if input.NodeID, err = normalizeUUID(input.NodeID); err != nil {
			return ErrInvalidInput
		}
		if input.ParentNodeID, err = normalizeUUID(input.ParentNodeID); err != nil {
			return ErrInvalidInput
		}
		if input.Label != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
	case TaxonomyDeprecate, TaxonomyReactivate:
		var err error
		if input.NodeID, err = normalizeUUID(input.NodeID); err != nil || input.ParentNodeID != "" || input.Label != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
	case TaxonomyRestore:
		var err error
		if input.RestoreVersionID, err = normalizeUUID(input.RestoreVersionID); err != nil || input.NodeID != "" || input.ParentNodeID != "" || input.Label != "" {
			return ErrInvalidInput
		}
	default:
		return ErrInvalidInput
	}
	return nil
}

type taxonomyState struct {
	generation int64
	versionID  string
}

func lockTaxonomyState(ctx context.Context, tx pgx.Tx, libraryID string) (taxonomyState, error) {
	var state taxonomyState
	err := tx.QueryRow(ctx, `SELECT generation, active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&state.generation, &state.versionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return taxonomyState{}, ErrNotFound
	}
	if err != nil {
		return taxonomyState{}, fmt.Errorf("lock taxonomy state: %w", err)
	}
	return state, nil
}

func applyTaxonomyOperation(ctx context.Context, tx pgx.Tx, input TaxonomyInput, old []TaxonomyNode, libraryID string) ([]TaxonomyNode, string, error) {
	nodes := append([]TaxonomyNode(nil), old...)
	byID := make(map[string]int, len(nodes))
	for index := range nodes {
		byID[nodes[index].ID] = index
	}
	if input.Operation == TaxonomyRestore {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.taxonomy_versions WHERE taxonomy_version_id=$1::uuid AND library_id=$2::uuid)`, input.RestoreVersionID, libraryID).Scan(&exists); err != nil {
			return nil, "", fmt.Errorf("read taxonomy restore target: %w", err)
		}
		if !exists {
			return nil, "", ErrInvalidInput
		}
		restored, err := readTaxonomyNodes(ctx, tx, input.RestoreVersionID, libraryID)
		if err != nil {
			return nil, "", err
		}
		known := make(map[string]TaxonomyNode, len(restored))
		for _, node := range restored {
			known[node.ID] = node
		}
		for _, node := range old {
			if _, exists := known[node.ID]; !exists {
				node.Deprecated = true
				restored = append(restored, node)
			}
		}
		return restored, "", nil
	}
	if input.Operation == TaxonomyCreate {
		parentIndex, exists := byID[input.ParentNodeID]
		if !exists || nodes[parentIndex].Deprecated {
			return nil, "", ErrInvalidInput
		}
		slug, err := slugFor(nodes, input.ParentNodeID, "", input.Label)
		if err != nil {
			return nil, "", err
		}
		var nodeID string
		if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&nodeID); err != nil {
			return nil, "", fmt.Errorf("generate taxonomy node id: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO carlina.taxonomy_stable_nodes (library_id,node_id,node_key) VALUES ($1::uuid,$2::uuid,$3)`, libraryID, nodeID, "node."+strings.ReplaceAll(nodeID, "-", "")); err != nil {
			return nil, "", fmt.Errorf("append stable taxonomy node: %w", err)
		}
		root := rootNode(nodes, input.ParentNodeID)
		if root == nil {
			return nil, "", ErrInvalidInput
		}
		nodes = append(nodes, TaxonomyNode{ID: nodeID, ParentID: input.ParentNodeID, Label: input.Label, Slug: slug, Cardinality: root.Cardinality})
		return nodes, nodeID, nil
	}
	index, exists := byID[input.NodeID]
	if !exists {
		return nil, "", ErrInvalidInput
	}
	switch input.Operation {
	case TaxonomyRename:
		// Root labels may change, but their canonical facet key and cardinality stay fixed.
		slug, err := slugFor(nodes, nodes[index].ParentID, input.NodeID, input.Label)
		if err != nil {
			return nil, "", err
		}
		nodes[index].Label, nodes[index].Slug = input.Label, slug
	case TaxonomyMove:
		if nodes[index].ParentID == "" || input.ParentNodeID == input.NodeID {
			return nil, "", ErrInvalidInput
		}
		parentIndex, exists := byID[input.ParentNodeID]
		if !exists || nodes[parentIndex].Deprecated {
			return nil, "", ErrInvalidInput
		}
		for parent := input.ParentNodeID; parent != ""; parent = nodes[byID[parent]].ParentID {
			if parent == input.NodeID {
				return nil, "", ErrInvalidInput
			}
		}
		for otherIndex, node := range nodes {
			if otherIndex != index && node.ParentID == input.ParentNodeID && !node.Deprecated && strings.EqualFold(node.Slug, nodes[index].Slug) {
				return nil, "", ErrInvalidInput
			}
		}
		root := rootNode(nodes, input.ParentNodeID)
		if root == nil || root.Cardinality != nodes[index].Cardinality {
			return nil, "", ErrInvalidInput
		}
		nodes[index].ParentID = input.ParentNodeID
	case TaxonomyDeprecate:
		if nodes[index].ParentID == "" {
			return nil, "", ErrInvalidInput
		}
		deprecateDescendants(nodes, input.NodeID)
	case TaxonomyReactivate:
		for parent := nodes[index].ParentID; parent != ""; parent = nodes[byID[parent]].ParentID {
			if nodes[byID[parent]].Deprecated {
				return nil, "", ErrInvalidInput
			}
		}
		nodes[index].Deprecated = false
	}
	return nodes, input.NodeID, nil
}

func rootNode(nodes []TaxonomyNode, id string) *TaxonomyNode {
	byID := make(map[string]*TaxonomyNode, len(nodes))
	for index := range nodes {
		byID[nodes[index].ID] = &nodes[index]
	}
	for byID[id] != nil && byID[id].ParentID != "" {
		id = byID[id].ParentID
	}
	return byID[id]
}

func deprecateDescendants(nodes []TaxonomyNode, id string) { // slice shares backing array intentionally
	for index := range nodes {
		if nodes[index].ID == id {
			nodes[index].Deprecated = true
		}
	}
	for changed := true; changed; {
		changed = false
		for index := range nodes {
			parentDeprecated := false
			for _, parent := range nodes {
				if parent.ID == nodes[index].ParentID {
					parentDeprecated = parent.Deprecated
					break
				}
			}
			if parentDeprecated && !nodes[index].Deprecated {
				nodes[index].Deprecated = true
				changed = true
			}
		}
	}
}

func insertTaxonomyVersion(ctx context.Context, tx pgx.Tx, input TaxonomyInput, state taxonomyState, actor Actor, digest string, nodes []TaxonomyNode) (string, error) {
	var versionID string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&versionID); err != nil {
		return "", fmt.Errorf("generate taxonomy version id: %w", err)
	}
	var restores any
	if input.Operation == TaxonomyRestore {
		restores = input.RestoreVersionID
	}
	batch := &pgx.Batch{}
	for _, node := range nodes {
		var parent any
		if node.ParentID != "" {
			parent = node.ParentID
		}
		batch.Queue(`INSERT INTO carlina.taxonomy_version_nodes (taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated) VALUES ($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7,$8)`, versionID, input.LibraryID, node.ID, parent, node.Label, node.Slug, node.Cardinality, node.Deprecated)
	}
	results := tx.SendBatch(ctx, batch)
	for range nodes {
		if _, err := results.Exec(); err != nil {
			_ = results.Close()
			return "", fmt.Errorf("append taxonomy snapshot: %w", err)
		}
	}
	if err := results.Close(); err != nil {
		return "", fmt.Errorf("finish taxonomy snapshot: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.taxonomy_versions (taxonomy_version_id,library_id,generation,operation,predecessor_version_id,restores_version_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES ($1::uuid,$2::uuid,$3,$4,$5::uuid,$6::uuid,$7::uuid,$8::uuid,$9,$10,$11)`, versionID, input.LibraryID, state.generation+1, input.Operation, state.versionID, restores, actor.UserID, actor.SessionID, actor.RequestID, input.IdempotencyKey, digest); err != nil {
		return "", fmt.Errorf("append taxonomy version: %w", err)
	}
	return versionID, nil
}

func readTaxonomyNodes(ctx context.Context, tx pgx.Tx, versionID, libraryID string) ([]TaxonomyNode, error) {
	rows, err := tx.Query(ctx, `SELECT node_id::text, COALESCE(parent_node_id::text,''), label, slug, cardinality, deprecated FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND library_id=$2::uuid ORDER BY parent_node_id NULLS FIRST, slug, node_id`, versionID, libraryID)
	if err != nil {
		return nil, fmt.Errorf("read taxonomy nodes: %w", err)
	}
	defer rows.Close()
	nodes := make([]TaxonomyNode, 0)
	for rows.Next() {
		var node TaxonomyNode
		if err := rows.Scan(&node.ID, &node.ParentID, &node.Label, &node.Slug, &node.Cardinality, &node.Deprecated); err != nil {
			return nil, fmt.Errorf("scan taxonomy node: %w", err)
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate taxonomy nodes: %w", err)
	}
	return nodes, nil
}

func readTaxonomyStatus(ctx context.Context, tx pgx.Tx, libraryID string) (TaxonomyStatus, error) {
	var status TaxonomyStatus
	if err := tx.QueryRow(ctx, `SELECT library_id::text,generation,active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id=$1::uuid`, libraryID).Scan(&status.LibraryID, &status.Generation, &status.VersionID); err != nil {
		return TaxonomyStatus{}, fmt.Errorf("read taxonomy state: %w", err)
	}
	var err error
	if status.Nodes, err = readTaxonomyNodes(ctx, tx, status.VersionID, libraryID); err != nil {
		return TaxonomyStatus{}, err
	}
	rows, err := tx.Query(ctx, `SELECT v.taxonomy_version_id::text,v.generation,v.operation,v.created_at,COALESCE(u.display_name,'System') FROM carlina.taxonomy_versions v LEFT JOIN carlina.users u ON u.user_id=v.created_by_user_id WHERE v.library_id=$1::uuid ORDER BY v.generation DESC LIMIT $2`, libraryID, maximumHistory)
	if err != nil {
		return TaxonomyStatus{}, fmt.Errorf("read taxonomy history: %w", err)
	}
	defer rows.Close()
	status.History = make([]TaxonomyHistory, 0, maximumHistory)
	for rows.Next() {
		var h TaxonomyHistory
		var operation string
		if err := rows.Scan(&h.VersionID, &h.Generation, &operation, &h.CreatedAt, &h.CreatedBy); err != nil {
			return TaxonomyStatus{}, fmt.Errorf("scan taxonomy history: %w", err)
		}
		h.Operation = TaxonomyOperation(operation)
		status.History = append(status.History, h)
	}
	if err := rows.Err(); err != nil {
		return TaxonomyStatus{}, fmt.Errorf("iterate taxonomy history: %w", err)
	}
	return status, nil
}

type replay struct {
	found  bool
	digest string
}

func readTaxonomyReplay(ctx context.Context, tx pgx.Tx, libraryID, userID, key string) (replay, error) {
	var value string
	err := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.taxonomy_versions WHERE library_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, libraryID, userID, key).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return replay{}, nil
	}
	if err != nil {
		return replay{}, fmt.Errorf("read taxonomy replay: %w", err)
	}
	return replay{true, value}, nil
}

func (repository *Repository) recoverTaxonomyReplay(ctx context.Context, actor Actor, input TaxonomyInput, digest string) (TaxonomyStatus, bool, error) {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return TaxonomyStatus{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err = authorizeLibrary(ctx, tx, actor, input.LibraryID, true, false); err != nil {
		return TaxonomyStatus{}, false, err
	}
	replay, err := readTaxonomyReplay(ctx, tx, input.LibraryID, actor.UserID, input.IdempotencyKey)
	if err != nil {
		return TaxonomyStatus{}, false, err
	}
	if !replay.found {
		return TaxonomyStatus{}, false, tx.Commit(ctx)
	}
	if replay.digest != digest {
		return TaxonomyStatus{}, false, ErrReplayConflict
	}
	status, err := readTaxonomyStatus(ctx, tx, input.LibraryID)
	if err != nil {
		return TaxonomyStatus{}, false, err
	}
	status.Replayed = true
	return status, true, tx.Commit(ctx)
}

func taxonomyEvent(operation TaxonomyOperation) string { return "taxonomy." + string(operation) }

// UserTagStatus returns only the current ready revision. Earlier revision
// assertions remain immutable history but are intentionally not inherited.
func (repository *Repository) UserTagStatus(ctx context.Context, actor Actor, assetID string) (UserTagStatus, error) {
	var err error
	if assetID, err = normalizeUUID(assetID); err != nil {
		return UserTagStatus{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, false); err != nil {
		return UserTagStatus{}, ErrInvalidInput
	}
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return UserTagStatus{}, fmt.Errorf("begin user tag status: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	asset, err := authorizeAsset(ctx, tx, actor, assetID, false, false)
	if err != nil {
		return UserTagStatus{}, err
	}
	status, err := readTagStatus(ctx, tx, asset)
	if err != nil {
		return UserTagStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return UserTagStatus{}, fmt.Errorf("commit user tag status: %w", err)
	}
	return status, nil
}

func (repository *Repository) ApplyUserTags(ctx context.Context, actor Actor, input UserTagInput) (UserTagStatus, error) {
	var err error
	if input.AssetID, err = normalizeUUID(input.AssetID); err != nil {
		return UserTagStatus{}, ErrInvalidInput
	}
	if input.RevisionID, err = normalizeUUID(input.RevisionID); err != nil {
		return UserTagStatus{}, ErrInvalidInput
	}
	if actor, err = normalizeActor(actor, true); err != nil {
		return UserTagStatus{}, ErrInvalidInput
	}
	if input.IdempotencyKey, err = normalizeIdempotency(input.IdempotencyKey); err != nil {
		return UserTagStatus{}, ErrInvalidInput
	}
	if input.ExpectedGeneration < 0 || input.ExpectedTaxonomyGeneration < 1 {
		return UserTagStatus{}, ErrInvalidInput
	}
	if input.NodeIDs, err = canonicalNodeIDs(input.NodeIDs); err != nil {
		return UserTagStatus{}, ErrInvalidInput
	}
	if input.Operation != TagSet && input.Operation != TagRestore {
		return UserTagStatus{}, ErrInvalidInput
	}
	if input.Operation == TagRestore {
		if input.RestoreRevisionID, err = normalizeUUID(input.RestoreRevisionID); err != nil || len(input.NodeIDs) != 0 {
			return UserTagStatus{}, ErrInvalidInput
		}
	} else if input.RestoreRevisionID != "" {
		return UserTagStatus{}, ErrInvalidInput
	}
	digest := tagDigest(input)
	// A library-wide projection row creates a deliberate serializable conflict
	// between otherwise independent assets. Retrying only PostgreSQL's
	// serialization abort lets both valid writes acquire ordered epochs; all
	// generation, authorization and replay fences are evaluated anew.
	retryCtx, cancel := tagSerializationRetryContext(ctx)
	defer cancel()
	var lastSerializationErr error
	for attempt := 0; ; attempt++ {
		status, err := repository.applyUserTagsOnce(retryCtx, actor, input, digest)
		if err == nil {
			return status, nil
		}
		if !database.IsTransactionConflict(err) {
			if ctx.Err() != nil {
				return UserTagStatus{}, ctx.Err()
			}
			if retryCtx.Err() != nil && lastSerializationErr != nil {
				return repository.resolveTagResult(ctx, actor, input, digest, lastSerializationErr)
			}
			return repository.resolveTagResult(ctx, actor, input, digest, err)
		}
		lastSerializationErr = err
		if ctx.Err() != nil {
			return UserTagStatus{}, ctx.Err()
		}
		if err := waitTagSerializationRetry(retryCtx, attempt, digest); err != nil {
			// Preserve the actual serialization failure for idempotent replay
			// recovery when the local retry budget is exhausted. A caller's own
			// cancellation/deadline remains the result it asked for.
			if ctx.Err() != nil {
				return UserTagStatus{}, ctx.Err()
			}
			return repository.resolveTagResult(ctx, actor, input, digest, lastSerializationErr)
		}
	}
}

func (repository *Repository) resolveTagResult(ctx context.Context, actor Actor, input UserTagInput, digest string, resultErr error) (UserTagStatus, error) {
	if !isConcurrency(resultErr) {
		return UserTagStatus{}, classify(resultErr)
	}
	replayed, found, err := repository.recoverTagReplay(ctx, actor, input, digest)
	if err != nil {
		return UserTagStatus{}, err
	}
	if found {
		return replayed, nil
	}
	return UserTagStatus{}, classify(resultErr)
}

func (repository *Repository) applyUserTagsOnce(ctx context.Context, actor Actor, input UserTagInput, digest string) (UserTagStatus, error) {
	var status UserTagStatus
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return UserTagStatus{}, fmt.Errorf("begin user tag command: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// This first lookup is deliberately non-locking: an authenticated caller
	// cannot use a guessed foreign UUID to contend on its binding or managed
	// asset. The canonical binding-before-asset locks follow only after it has
	// passed the ordinary opaque authorization predicate, then are fully
	// revalidated under lock below.
	preflightAsset, err := authorizeAsset(ctx, tx, actor, input.AssetID, false, true)
	if err != nil {
		return UserTagStatus{}, err
	}
	if preflightAsset.revisionID != input.RevisionID {
		return UserTagStatus{}, ErrRevision
	}
	bindingKind, err := access.LockAssetSourceBinding(ctx, tx, input.AssetID, preflightAsset.libraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, ErrNotFound
	}
	if err != nil {
		return UserTagStatus{}, err
	}
	asset, err := authorizeAsset(ctx, tx, actor, input.AssetID, true, true)
	if err != nil {
		return UserTagStatus{}, err
	}
	if asset.libraryID != preflightAsset.libraryID {
		return UserTagStatus{}, ErrNotFound
	}
	if asset.revisionID != input.RevisionID {
		return UserTagStatus{}, ErrRevision
	}
	if err := access.LockCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID, bindingKind); errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, ErrNotFound
	} else if err != nil {
		return UserTagStatus{}, err
	}
	if err := access.RequireCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID); errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, ErrNotFound
	} else if err != nil {
		return UserTagStatus{}, err
	}
	state, err := lockTagState(ctx, tx, asset)
	if err != nil {
		return UserTagStatus{}, err
	}
	taxonomy, err := lockTaxonomyShared(ctx, tx, asset.libraryID)
	if err != nil {
		return UserTagStatus{}, err
	}
	asset, err = authorizeAsset(ctx, tx, actor, input.AssetID, true, true)
	if err != nil {
		return UserTagStatus{}, err
	}
	if asset.revisionID != input.RevisionID {
		return UserTagStatus{}, ErrRevision
	}
	if err := access.RequireCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID); errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, ErrNotFound
	} else if err != nil {
		return UserTagStatus{}, err
	}
	replay, err := readTagReplay(ctx, tx, input.AssetID, actor.UserID, input.IdempotencyKey)
	if err != nil {
		return UserTagStatus{}, err
	}
	if replay.found {
		if replay.digest != digest {
			return UserTagStatus{}, ErrReplayConflict
		}
		status, err = readTagStatus(ctx, tx, asset)
		if err != nil {
			return UserTagStatus{}, err
		}
		status.Replayed = true
		return status, tx.Commit(ctx)
	}
	if taxonomy.generation != input.ExpectedTaxonomyGeneration {
		return UserTagStatus{}, ErrGeneration
	}
	if state.generation != input.ExpectedGeneration {
		return UserTagStatus{}, ErrGeneration
	}
	memberIDs := input.NodeIDs
	tagVersion := taxonomy.versionID
	tagGeneration := taxonomy.generation
	if input.Operation == TagRestore {
		memberIDs, tagVersion, tagGeneration, err = readTagRestore(ctx, tx, input.RestoreRevisionID, asset)
		if err != nil {
			return UserTagStatus{}, err
		}
	}
	if err = validateTagSelection(ctx, tx, tagVersion, memberIDs, input.Operation, state.headID); err != nil {
		return UserTagStatus{}, fmt.Errorf("validate user tag selection: %w", err)
	}
	// This row serializes catalog-filter-v2 membership changes across assets in
	// one library. It is deliberately acquired only after replay/generation
	// checks, so an exact replay cannot wait on or advance this epoch.
	projectionGeneration, err := lockCatalogTagProjectionEpoch(ctx, tx, asset.libraryID)
	if err != nil {
		return UserTagStatus{}, err
	}
	// Waiting for the shared library epoch is another authority boundary. The
	// asset row remains locked, but repeat the complete current-session,
	// membership, visibility and current-revision check before publishing.
	asset, err = authorizeAsset(ctx, tx, actor, input.AssetID, true, true)
	if err != nil {
		return UserTagStatus{}, err
	}
	if asset.revisionID != input.RevisionID {
		return UserTagStatus{}, ErrRevision
	}
	if err := access.RequireCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID); errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, ErrNotFound
	} else if err != nil {
		return UserTagStatus{}, err
	}
	revisionID, err := insertTagRevision(ctx, tx, input, actor, asset, state, tagVersion, tagGeneration, memberIDs, digest)
	if err != nil {
		return UserTagStatus{}, err
	}
	result, err := tx.Exec(ctx, `UPDATE carlina.user_tag_states SET generation=$2,head_user_tag_revision_id=$3::uuid,active_user_tag_revision_id=$3::uuid,updated_at=clock_timestamp() WHERE asset_id=$1::uuid AND generation=$4`, asset.assetID, state.generation+1, revisionID, state.generation)
	if err != nil {
		return UserTagStatus{}, fmt.Errorf("advance user tag state: %w", err)
	}
	if result.RowsAffected() != 1 {
		return UserTagStatus{}, ErrGeneration
	}
	if err := phototags.Refresh(ctx, tx, []string{asset.assetID}); err != nil {
		return UserTagStatus{}, err
	}
	result, err = tx.Exec(ctx, `UPDATE carlina.catalog_tag_projection_library_states SET generation=$2,updated_at=clock_timestamp() WHERE library_id=$1::uuid AND generation=$3`, asset.libraryID, projectionGeneration+1, projectionGeneration)
	if err != nil {
		return UserTagStatus{}, fmt.Errorf("advance catalog tag projection epoch: %w", err)
	}
	if result.RowsAffected() != 1 {
		return UserTagStatus{}, ErrGeneration
	}
	if err = insertAudit(ctx, tx, actor, asset.libraryID, "user_tag."+string(input.Operation), "asset_user_tags", asset.assetID, map[string]any{"generation": state.generation + 1, "operation": input.Operation, "user_tag_revision_id": revisionID, "taxonomy_version_id": tagVersion, "node_count": len(memberIDs), "catalog_tag_projection_generation": projectionGeneration + 1, "command_sha256": digest}); err != nil {
		return UserTagStatus{}, err
	}
	status, err = readTagStatus(ctx, tx, asset)
	if err != nil {
		return UserTagStatus{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return UserTagStatus{}, fmt.Errorf("commit user tag command: %w", err)
	}
	return status, nil
}

type assetRow struct{ assetID, revisionID, libraryID string }

func authorizeAsset(ctx context.Context, tx pgx.Tx, actor Actor, assetID string, lock, write bool) (assetRow, error) {
	lockClause := ""
	if lock {
		lockClause = " FOR UPDATE OF asset, current_revision, current_revision_blob FOR SHARE OF session, gallery_user, membership"
	}
	var asset assetRow
	var role string
	err := tx.QueryRow(ctx, `SELECT asset.asset_id::text,asset.current_revision_id::text,asset.library_id::text,membership.role FROM carlina.assets asset JOIN carlina.asset_revisions current_revision ON current_revision.asset_id=asset.asset_id AND current_revision.revision_id=asset.current_revision_id AND current_revision.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=current_revision.blob_id AND current_revision_blob.library_id=current_revision.library_id JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users gallery_user ON gallery_user.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=asset.library_id AND membership.user_id=session.user_id WHERE asset.asset_id=$1::uuid AND asset.state='active' AND current_revision.state='ready' AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=gallery_user.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND gallery_user.state='active' AND membership.state='active' AND `+access.CurrentAssetSourceVisibilitySQL+lockClause, assetID, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&asset.assetID, &asset.revisionID, &asset.libraryID, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return assetRow{}, ErrNotFound
	}
	if err != nil {
		return assetRow{}, fmt.Errorf("authorize user tag asset: %w", err)
	}
	if write && role != "owner" && role != "manager" && role != "contributor" {
		return assetRow{}, ErrAccessDenied
	}
	return asset, nil
}

func authorizeLibrary(ctx context.Context, tx pgx.Tx, actor Actor, libraryID string, write, lock bool) (string, error) {
	clause := ""
	if lock {
		clause = " FOR UPDATE OF membership"
	}
	var role string
	err := tx.QueryRow(ctx, `SELECT membership.role FROM carlina.libraries library JOIN carlina.sessions session ON session.session_id=$2::uuid AND session.user_id=$3::uuid JOIN carlina.users gallery_user ON gallery_user.user_id=session.user_id JOIN carlina.library_memberships membership ON membership.library_id=library.library_id AND membership.user_id=session.user_id WHERE library.library_id=$1::uuid AND session.csrf_hash=$4 AND session.revoked_at IS NULL AND session.auth_revision=gallery_user.auth_revision AND session.idle_expires_at>clock_timestamp() AND session.absolute_expires_at>clock_timestamp() AND gallery_user.state='active' AND membership.state='active'`+clause, libraryID, actor.SessionID, actor.UserID, actor.CSRFHash).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("authorize taxonomy library: %w", err)
	}
	if write && role != "owner" && role != "manager" {
		return "", ErrAccessDenied
	}
	return role, nil
}

type tagState struct {
	generation int64
	headID     string
}

func lockTagState(ctx context.Context, tx pgx.Tx, asset assetRow) (tagState, error) {
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.user_tag_states(asset_id,library_id,generation) VALUES($1::uuid,$2::uuid,0) ON CONFLICT(asset_id) DO NOTHING`, asset.assetID, asset.libraryID); err != nil {
		return tagState{}, fmt.Errorf("ensure user tag state: %w", err)
	}
	state, found, err := lockExistingTagState(ctx, tx, asset)
	if err != nil {
		return tagState{}, err
	}
	if !found {
		return tagState{}, fmt.Errorf("lock user tag state: inserted state is absent")
	}
	return state, nil
}

// lockExistingTagState is the non-mutating counterpart for replay recovery:
// a recovery lookup must never create an empty mutable head row merely because
// a prior serializable command failed before publishing a revision.
func lockExistingTagState(ctx context.Context, tx pgx.Tx, asset assetRow) (tagState, bool, error) {
	var state tagState
	var head sql.NullString
	err := tx.QueryRow(ctx, `SELECT generation,head_user_tag_revision_id::text FROM carlina.user_tag_states WHERE asset_id=$1::uuid FOR UPDATE`, asset.assetID).Scan(&state.generation, &head)
	if errors.Is(err, pgx.ErrNoRows) {
		return tagState{}, false, nil
	}
	if err != nil {
		return tagState{}, false, fmt.Errorf("lock user tag state: %w", err)
	}
	if head.Valid {
		state.headID = head.String
	}
	return state, true, nil
}
func lockTaxonomyShared(ctx context.Context, tx pgx.Tx, libraryID string) (taxonomyState, error) {
	var s taxonomyState
	err := tx.QueryRow(ctx, `SELECT generation,active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id=$1::uuid FOR KEY SHARE`, libraryID).Scan(&s.generation, &s.versionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return taxonomyState{}, ErrNotFound
	}
	if err != nil {
		return taxonomyState{}, fmt.Errorf("lock taxonomy for user tags: %w", err)
	}
	return s, nil
}

func lockCatalogTagProjectionEpoch(ctx context.Context, tx pgx.Tx, libraryID string) (int64, error) {
	var generation int64
	err := tx.QueryRow(ctx, `SELECT generation FROM carlina.catalog_tag_projection_library_states WHERE library_id=$1::uuid FOR UPDATE`, libraryID).Scan(&generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("lock catalog tag projection epoch: %w", err)
	}
	return generation, nil
}
func readTagReplay(ctx context.Context, tx pgx.Tx, assetID, userID, key string) (replay, error) {
	var d string
	err := tx.QueryRow(ctx, `SELECT command_sha256 FROM carlina.user_tag_revisions WHERE asset_id=$1::uuid AND created_by_user_id=$2::uuid AND idempotency_key=$3`, assetID, userID, key).Scan(&d)
	if errors.Is(err, pgx.ErrNoRows) {
		return replay{}, nil
	}
	if err != nil {
		return replay{}, fmt.Errorf("read user tag replay: %w", err)
	}
	return replay{true, d}, nil
}
func readTagRestore(ctx context.Context, tx pgx.Tx, restoreID string, asset assetRow) ([]string, string, int64, error) {
	var version string
	var generation int64
	var operation string
	err := tx.QueryRow(ctx, `SELECT taxonomy_version_id::text,taxonomy_generation,operation FROM carlina.user_tag_revisions WHERE user_tag_revision_id=$1::uuid AND asset_id=$2::uuid AND library_id=$3::uuid`, restoreID, asset.assetID, asset.libraryID).Scan(&version, &generation, &operation)
	if errors.Is(err, pgx.ErrNoRows) || operation != "set" && operation != "restore" {
		return nil, "", 0, ErrInvalidInput
	}
	if err != nil {
		return nil, "", 0, fmt.Errorf("read user tag restore: %w", err)
	}
	rows, err := tx.Query(ctx, `SELECT node_id::text FROM carlina.user_tag_revision_members WHERE user_tag_revision_id=$1::uuid ORDER BY node_id`, restoreID)
	if err != nil {
		return nil, "", 0, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, "", 0, err
		}
		ids = append(ids, id)
	}
	return ids, version, generation, rows.Err()
}
func validateTagSelection(ctx context.Context, tx pgx.Tx, version string, ids []string, operation TagOperation, priorHeadID string) error {
	for _, id := range ids {
		var deprecated bool
		var child bool
		err := tx.QueryRow(ctx, `SELECT n.deprecated,EXISTS(SELECT 1 FROM carlina.taxonomy_version_nodes c WHERE c.taxonomy_version_id=n.taxonomy_version_id AND c.parent_node_id=n.node_id) FROM carlina.taxonomy_version_nodes n WHERE n.taxonomy_version_id=$1::uuid AND n.node_id=$2::uuid`, version, id).Scan(&deprecated, &child)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInvalidInput
		}
		if err != nil {
			return fmt.Errorf("validate user tag selection: %w", err)
		}
		if operation == TagSet && (child || deprecated) {
			var preserved bool
			if priorHeadID != "" {
				err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM carlina.user_tag_revision_members WHERE user_tag_revision_id=$1::uuid AND node_id=$2::uuid)`, priorHeadID, id).Scan(&preserved)
				if err != nil {
					return fmt.Errorf("read preserved legacy user tag: %w", err)
				}
			}
			if !preserved {
				return ErrInvalidInput
			}
		} else if operation != TagRestore && (child || deprecated) {
			return ErrInvalidInput
		}
	}
	// A root cardinality check uses a portable per-node query. The member cap is already canonicalized.
	seen := map[string]bool{}
	for _, id := range ids {
		var root string
		var cardinality string
		err := tx.QueryRow(ctx, `WITH RECURSIVE path AS (SELECT node_id,parent_node_id,cardinality FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND node_id=$2::uuid UNION ALL SELECT n.node_id,n.parent_node_id,n.cardinality FROM path p JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=$1::uuid AND n.node_id=p.parent_node_id) SELECT node_id::text,cardinality FROM path WHERE parent_node_id IS NULL`, version, id).Scan(&root, &cardinality)
		if err != nil {
			return fmt.Errorf("read user tag facet: %w", err)
		}
		if cardinality == "single" {
			if seen[root] {
				return ErrInvalidInput
			}
			seen[root] = true
		}
	}
	return nil
}
func insertTagRevision(ctx context.Context, tx pgx.Tx, input UserTagInput, actor Actor, asset assetRow, state tagState, version string, taxonomyGeneration int64, ids []string, digest string) (string, error) {
	var id string
	if err := tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return "", fmt.Errorf("generate user tag revision id: %w", err)
	}
	var restores any
	if input.Operation == TagRestore {
		restores = input.RestoreRevisionID
	}
	if len(ids) > 0 {
		batch := &pgx.Batch{}
		for _, nodeID := range ids {
			batch.Queue(`INSERT INTO carlina.user_tag_revision_members(user_tag_revision_id,asset_id,library_id,node_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid)`, id, asset.assetID, asset.libraryID, nodeID)
		}
		results := tx.SendBatch(ctx, batch)
		for range ids {
			if _, err := results.Exec(); err != nil {
				_ = results.Close()
				return "", fmt.Errorf("append user tag member: %w", err)
			}
		}
		if err := results.Close(); err != nil {
			return "", fmt.Errorf("finish user tag members: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.user_tag_revisions(user_tag_revision_id,asset_id,observed_revision_id,library_id,generation,operation,taxonomy_version_id,taxonomy_generation,supersedes_revision_id,restores_revision_id,created_by_user_id,created_by_session_id,request_id,idempotency_key,command_sha256) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7::uuid,$8,$9::uuid,$10::uuid,$11::uuid,$12::uuid,$13,$14,$15)`, id, asset.assetID, asset.revisionID, asset.libraryID, state.generation+1, input.Operation, version, taxonomyGeneration, nullableUUID(state.headID), restores, actor.UserID, actor.SessionID, actor.RequestID, input.IdempotencyKey, digest); err != nil {
		return "", fmt.Errorf("append user tag revision: %w", err)
	}
	return id, nil
}
func nullableUUID(value string) any {
	if value == "" {
		return nil
	}
	return value
}
func readTagStatus(ctx context.Context, tx pgx.Tx, asset assetRow) (UserTagStatus, error) {
	status := UserTagStatus{AssetID: asset.assetID, RevisionID: asset.revisionID, LibraryID: asset.libraryID, Tags: []Tag{}, History: []UserTagHistory{}}
	var active sql.NullString
	if err := tx.QueryRow(ctx, `SELECT generation,head_user_tag_revision_id::text FROM carlina.user_tag_states WHERE asset_id=$1::uuid`, asset.assetID).Scan(&status.Generation, &active); errors.Is(err, pgx.ErrNoRows) {
		status.Generation = 0
	} else if err != nil {
		return UserTagStatus{}, fmt.Errorf("read user tag state: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT generation,active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id=$1::uuid`, asset.libraryID).Scan(&status.TaxonomyGeneration, &status.TaxonomyVersionID); err != nil {
		return UserTagStatus{}, fmt.Errorf("read current taxonomy for tags: %w", err)
	}
	if active.Valid {
		tags, err := readTagProjection(ctx, tx, active.String, status.TaxonomyVersionID)
		if err != nil {
			return UserTagStatus{}, err
		}
		status.Tags = tags
	}
	rows, err := tx.Query(ctx, `SELECT r.user_tag_revision_id::text,r.generation,r.operation,r.created_at,u.display_name,COALESCE(array_agg(m.node_id::text ORDER BY m.node_id) FILTER (WHERE m.node_id IS NOT NULL),'{}') FROM carlina.user_tag_revisions r JOIN carlina.users u ON u.user_id=r.created_by_user_id LEFT JOIN carlina.user_tag_revision_members m ON m.user_tag_revision_id=r.user_tag_revision_id WHERE r.asset_id=$1::uuid GROUP BY r.user_tag_revision_id,u.display_name ORDER BY r.generation DESC LIMIT $2`, asset.assetID, maximumHistory)
	if err != nil {
		return UserTagStatus{}, fmt.Errorf("read user tag history: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var h UserTagHistory
		var op string
		if err := rows.Scan(&h.RevisionID, &h.Generation, &op, &h.CreatedAt, &h.CreatedBy, &h.NodeIDs); err != nil {
			return UserTagStatus{}, fmt.Errorf("scan user tag history: %w", err)
		}
		h.Operation = TagOperation(op)
		status.History = append(status.History, h)
	}
	return status, rows.Err()
}
func readTagProjection(ctx context.Context, tx pgx.Tx, tagRevision, currentVersion string) ([]Tag, error) {
	rows, err := tx.Query(ctx, `SELECT m.node_id::text,n.label,n.slug,n.deprecated FROM carlina.user_tag_revision_members m JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=$2::uuid AND n.node_id=m.node_id WHERE m.user_tag_revision_id=$1::uuid ORDER BY n.slug,n.node_id`, tagRevision, currentVersion)
	if err != nil {
		return nil, fmt.Errorf("read user tag projection: %w", err)
	}
	defer rows.Close()
	tags := []Tag{}
	for rows.Next() {
		var tag Tag
		if err := rows.Scan(&tag.NodeID, &tag.Label, &tag.Slug, &tag.Deprecated); err != nil {
			return nil, err
		}
		tags = append(tags, tag)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// pgx keeps a connection busy while Rows is open. Resolve paths only after
	// the complete member result has been consumed.
	rows.Close()
	for index := range tags {
		ancestors, err := readAncestors(ctx, tx, currentVersion, tags[index].NodeID)
		if err != nil {
			return nil, err
		}
		tags[index].Ancestors = ancestors
		parts := make([]string, 0, len(ancestors)+1)
		for _, a := range ancestors {
			parts = append(parts, a.Label)
		}
		parts = append(parts, tags[index].Label)
		tags[index].Path = strings.Join(parts, " / ")
	}
	return tags, nil
}
func readAncestors(ctx context.Context, tx pgx.Tx, version, nodeID string) ([]TaxonomyNode, error) {
	rows, err := tx.Query(ctx, `WITH RECURSIVE path AS (SELECT node_id,parent_node_id,label,slug,cardinality,deprecated,0 AS depth FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND node_id=$2::uuid UNION ALL SELECT n.node_id,n.parent_node_id,n.label,n.slug,n.cardinality,n.deprecated,p.depth+1 FROM path p JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=$1::uuid AND n.node_id=p.parent_node_id) SELECT node_id::text,COALESCE(parent_node_id::text,''),label,slug,cardinality,deprecated FROM path WHERE depth>0 ORDER BY depth DESC`, version, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []TaxonomyNode{}
	for rows.Next() {
		var n TaxonomyNode
		if err := rows.Scan(&n.ID, &n.ParentID, &n.Label, &n.Slug, &n.Cardinality, &n.Deprecated); err != nil {
			return nil, err
		}
		items = append(items, n)
	}
	return items, rows.Err()
}
func (repository *Repository) recoverTagReplay(ctx context.Context, actor Actor, input UserTagInput, digest string) (UserTagStatus, bool, error) {
	retryCtx, cancel := tagSerializationRetryContext(ctx)
	defer cancel()
	var lastSerializationErr error
	for attempt := 0; ; attempt++ {
		status, found, err := repository.recoverTagReplayOnce(retryCtx, actor, input, digest)
		if !database.IsTransactionConflict(err) {
			if ctx.Err() != nil {
				return UserTagStatus{}, false, ctx.Err()
			}
			if retryCtx.Err() != nil && lastSerializationErr != nil {
				return UserTagStatus{}, false, lastSerializationErr
			}
			return status, found, err
		}
		lastSerializationErr = err
		if ctx.Err() != nil {
			return UserTagStatus{}, false, ctx.Err()
		}
		if err := waitTagSerializationRetry(retryCtx, attempt, digest); err != nil {
			if ctx.Err() != nil {
				return UserTagStatus{}, false, ctx.Err()
			}
			return UserTagStatus{}, false, lastSerializationErr
		}
	}
}

func tagSerializationRetryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, tagSerializationRetryBudget)
}

func waitTagSerializationRetry(ctx context.Context, attempt int, commandDigest string) error {
	delay := tagSerializationRetryBase
	for shift := 0; shift < attempt && delay < tagSerializationRetryMax; shift++ {
		delay *= 2
	}
	if delay > tagSerializationRetryMax {
		delay = tagSerializationRetryMax
	}
	// Derive deterministic jitter from the command digest, so independently
	// contending callers do not take the epoch lock in lockstep without adding
	// shared mutable randomness to the repository.
	var jitter uint8
	for index := range commandDigest {
		jitter = jitter*33 + commandDigest[index]
	}
	delay += time.Duration((int(jitter)+attempt*17)%11) * time.Millisecond
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (repository *Repository) recoverTagReplayOnce(ctx context.Context, actor Actor, input UserTagInput, digest string) (UserTagStatus, bool, error) {
	tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return UserTagStatus{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Replay recovery must not turn a write-path serialization abort into a
	// stale successful response. It uses the same binding-before-asset fence as
	// a new command, including the nonlocking opaque preflight for foreign IDs.
	preflightAsset, err := authorizeAsset(ctx, tx, actor, input.AssetID, false, true)
	if err != nil {
		return UserTagStatus{}, false, err
	}
	if preflightAsset.revisionID != input.RevisionID {
		return UserTagStatus{}, false, ErrRevision
	}
	bindingKind, err := access.LockAssetSourceBinding(ctx, tx, input.AssetID, preflightAsset.libraryID)
	if errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, false, ErrNotFound
	}
	if err != nil {
		return UserTagStatus{}, false, err
	}
	asset, err := authorizeAsset(ctx, tx, actor, input.AssetID, true, true)
	if err != nil {
		return UserTagStatus{}, false, err
	}
	if asset.libraryID != preflightAsset.libraryID {
		return UserTagStatus{}, false, ErrNotFound
	}
	if asset.revisionID != input.RevisionID {
		return UserTagStatus{}, false, ErrRevision
	}
	if err := access.LockCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID, bindingKind); errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, false, ErrNotFound
	} else if err != nil {
		return UserTagStatus{}, false, err
	}
	if err := access.RequireCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID); errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, false, ErrNotFound
	} else if err != nil {
		return UserTagStatus{}, false, err
	}
	if _, found, err := lockExistingTagState(ctx, tx, asset); err != nil {
		return UserTagStatus{}, false, err
	} else if !found {
		return UserTagStatus{}, false, tx.Commit(ctx)
	}
	if _, err := lockTaxonomyShared(ctx, tx, asset.libraryID); err != nil {
		return UserTagStatus{}, false, err
	}
	asset, err = authorizeAsset(ctx, tx, actor, input.AssetID, true, true)
	if err != nil {
		return UserTagStatus{}, false, err
	}
	if asset.revisionID != input.RevisionID {
		return UserTagStatus{}, false, ErrRevision
	}
	if err := access.RequireCurrentAssetSourceAuthority(ctx, tx, asset.assetID, asset.libraryID); errors.Is(err, access.ErrSourceAuthorityLost) {
		return UserTagStatus{}, false, ErrNotFound
	} else if err != nil {
		return UserTagStatus{}, false, err
	}
	replay, err := readTagReplay(ctx, tx, input.AssetID, actor.UserID, input.IdempotencyKey)
	if err != nil {
		return UserTagStatus{}, false, err
	}
	if !replay.found {
		return UserTagStatus{}, false, tx.Commit(ctx)
	}
	if replay.digest != digest {
		return UserTagStatus{}, false, ErrReplayConflict
	}
	status, err := readTagStatus(ctx, tx, asset)
	if err != nil {
		return UserTagStatus{}, false, err
	}
	status.Replayed = true
	return status, true, tx.Commit(ctx)
}

func insertAudit(ctx context.Context, tx pgx.Tx, actor Actor, libraryID, eventType, subjectType, subjectID string, details map[string]any) error {
	document, err := json.Marshal(details)
	if err != nil || len(document) > 4096 {
		return ErrInvalidInput
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(actor_user_id,actor_session_id,library_id,event_type,subject_type,subject_id,outcome,request_id,details) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,'success',$7,$8::jsonb)`, actor.UserID, actor.SessionID, libraryID, eventType, subjectType, subjectID, actor.RequestID, document); err != nil {
		return fmt.Errorf("append tags audit: %w", err)
	}
	return nil
}
func isConcurrency(err error) bool {
	if errors.Is(err, ErrGeneration) {
		return true
	}
	var pgErr *pgconn.PgError
	return database.IsTransactionConflict(err) || (errors.As(err, &pgErr) && pgErr.Code == "23505")
}

func classify(err error) error {
	if err == nil || errors.Is(err, ErrGeneration) || errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrRevision) || errors.Is(err, ErrReplayConflict) {
		return err
	}
	if isConcurrency(err) {
		return ErrGeneration
	}
	return err
}

// Create adds a tag to one of the five groups of a library and returns its ID, also
// if somebody else has just added it.
func (repository *Repository) Create(ctx context.Context, actor Actor, libraryID, group, label string) (string, error) {
	var groupID string
	if err := repository.pool.QueryRow(ctx, `
		SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id = $1::uuid AND node_key = $2`, libraryID, group).Scan(&groupID); err != nil {
		return "", fmt.Errorf("find a group of tags: %w", err)
	}
	named := func(nodes []TaxonomyNode) string {
		for _, node := range nodes {
			if node.ParentID == groupID && !node.Deprecated && strings.EqualFold(node.Label, label) {
				return node.ID
			}
		}
		return ""
	}
	for attempt := 0; ; attempt++ {
		status, err := repository.TaxonomyStatus(ctx, actor, libraryID)
		if err != nil {
			return "", err
		}
		if id := named(status.Nodes); id != "" {
			return id, nil
		}
		status, err = repository.ApplyTaxonomy(ctx, actor, TaxonomyInput{
			LibraryID: libraryID, ExpectedGeneration: status.Generation, Operation: TaxonomyCreate, ParentNodeID: groupID, Label: label,
			IdempotencyKey: "tags.create." + rand.Text(),
		})
		if err == nil {
			return named(status.Nodes), nil
		}
		// Somebody else has changed the tags in between.
		if !errors.Is(err, ErrGeneration) || attempt == 5 {
			return "", err
		}
	}
}
