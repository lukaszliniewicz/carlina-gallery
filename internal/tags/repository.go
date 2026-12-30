package tags

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/changelog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
)

// Repository keeps the tags of libraries. All writes are serializable, append-only commands with a mutable
// CAS head row.
type Repository struct{ pool *pgxpool.Pool }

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
	// The lock of the state lets one command after another through. What is read after it
	// has to be the present, also what has been said about photos while it waited. With
	// the snapshot of a serializable transaction it would be what was there before.
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return TaxonomyStatus{}, fmt.Errorf("begin taxonomy command: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Whoever changes the tags of photos holds their membership first and the tags of the
	// library last. In another order the two could wait for each other.
	if _, err := authorizeLibrary(ctx, tx, actor, input.LibraryID, true, true); err != nil {
		return TaxonomyStatus{}, err
	}
	state, err := lockTaxonomyState(ctx, tx, input.LibraryID)
	if err != nil {
		return TaxonomyStatus{}, err
	}
	// Somebody can have signed out while this waited.
	if _, err := authorizeLibrary(ctx, tx, actor, input.LibraryID, true, false); err != nil {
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
	switch input.Operation {
	case TaxonomyMove, TaxonomyMerge, TaxonomyRestore, taxonomyUndo:
		if err := refreshMovedTags(ctx, tx, input.LibraryID); err != nil {
			return TaxonomyStatus{}, err
		}
	}
	if err := insertAudit(ctx, tx, actor, input.LibraryID, taxonomyEvent(input.Operation), "library_taxonomy", input.LibraryID, map[string]any{"generation": state.generation + 1, "operation": input.Operation, "taxonomy_version_id": versionID, "node_id": newNodeID, "node_count": len(nodes), "command_sha256": digest}); err != nil {
		return TaxonomyStatus{}, err
	}
	if input.undo != nil {
		err = changelog.DoneOnce(ctx, tx, input.undo.entry)
	} else {
		err = log(ctx, tx, actor, input, newNodeID, oldNodes, nodes)
	}
	if err != nil {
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

// refreshMovedTags is for photos with tags of an AI service from which a person has
// removed one. Whether another one counts there depends on what is above it.
func refreshMovedTags(ctx context.Context, tx pgx.Tx, libraryID string) error {
	rows, err := tx.Query(ctx, `
		SELECT asset.asset_id::text
		FROM carlina.assets AS asset
		JOIN carlina.photo_corrections AS said ON said.asset_id = asset.asset_id AND said.hidden_tags <> '{}'
		JOIN carlina.photo_descriptions AS seen
		  ON seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id AND seen.detail = 'tags' AND seen.shown
		WHERE asset.library_id = $1::uuid AND cardinality(seen.tag_ids) > 0`, libraryID)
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
	var err error
	if input.Description != "" && input.Operation != TaxonomyCreate && input.Operation != TaxonomyDescribe {
		return ErrInvalidInput
	}
	if input.Description, err = normalizeDescription(input.Description); err != nil {
		return err
	}
	switch input.Operation {
	case TaxonomyCreate:
		if input.NodeID != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
		if input.ParentNodeID, err = normalizeUUID(input.ParentNodeID); err != nil {
			return ErrInvalidInput
		}
		if input.Label, err = normalizeLabel(input.Label); err != nil {
			return ErrInvalidInput
		}
	case TaxonomyRename:
		if input.NodeID, err = normalizeUUID(input.NodeID); err != nil {
			return ErrInvalidInput
		}
		if input.Label, err = normalizeLabel(input.Label); err != nil {
			return ErrInvalidInput
		}
		if input.ParentNodeID != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
	case TaxonomyMove, TaxonomyMerge:
		if input.NodeID, err = normalizeUUID(input.NodeID); err != nil {
			return ErrInvalidInput
		}
		if input.ParentNodeID, err = normalizeUUID(input.ParentNodeID); err != nil {
			return ErrInvalidInput
		}
		if input.Label != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
	case TaxonomyDescribe, TaxonomyDeprecate, TaxonomyReactivate:
		if input.NodeID, err = normalizeUUID(input.NodeID); err != nil || input.ParentNodeID != "" || input.Label != "" || input.RestoreVersionID != "" {
			return ErrInvalidInput
		}
	case TaxonomyRestore:
		if input.RestoreVersionID, err = normalizeUUID(input.RestoreVersionID); err != nil || input.NodeID != "" || input.ParentNodeID != "" || input.Label != "" {
			return ErrInvalidInput
		}
	case taxonomyUndo:
		if input.undo == nil {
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
	if input.Operation == taxonomyUndo {
		return nodes, "", input.undo.undo(nodes)
	}
	if input.Operation == TaxonomyCreate {
		if _, err := visibleParent(nodes, input.ParentNodeID); err != nil {
			return nil, "", err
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
		nodes = append(nodes, TaxonomyNode{ID: nodeID, ParentID: input.ParentNodeID, Label: input.Label, Slug: slug, Cardinality: root.Cardinality, Description: input.Description})
		return nodes, nodeID, nil
	}
	index, exists := byID[input.NodeID]
	if !exists {
		return nil, "", ErrInvalidInput
	}
	if nodes[index].Merged && (input.Operation == TaxonomyRename || input.Operation == TaxonomyDescribe || input.Operation == TaxonomyMove) {
		return nil, "", Problem(fmt.Sprintf("this tag is a part of %q", nodes[byID[nodes[index].ParentID]].Label))
	}
	switch input.Operation {
	case TaxonomyRename:
		// Root labels may change, but their canonical facet key and cardinality stay fixed.
		slug, err := slugFor(nodes, nodes[index].ParentID, input.NodeID, input.Label)
		if err != nil {
			return nil, "", err
		}
		nodes[index].Label, nodes[index].Slug = input.Label, slug
	case TaxonomyDescribe:
		nodes[index].Description = input.Description
	case TaxonomyMove:
		if err := mayGoBelow(nodes, nodes[index], input.ParentNodeID); err != nil {
			return nil, "", err
		}
		if err := nodes[index].goBelow(nodes, input.ParentNodeID); err != nil {
			return nil, "", err
		}
	case TaxonomyMerge:
		if err := merge(nodes, index, input.ParentNodeID); err != nil {
			return nil, "", err
		}
	case TaxonomyDeprecate:
		if nodes[index].ParentID == "" {
			return nil, "", errGroup
		}
		deprecateDescendants(nodes, input.NodeID)
	case TaxonomyReactivate:
		if nodes[index].ParentID == "" {
			return nil, "", errGroup
		}
		if _, err := visibleParent(nodes, nodes[index].ParentID); err != nil {
			return nil, "", err
		}
		if err := nodes[index].goBelow(nodes, nodes[index].ParentID); err != nil {
			return nil, "", err
		}
		nodes[index].Deprecated, nodes[index].Merged = false, false
	}
	return nodes, input.NodeID, nil
}

const errGroup = Problem("this is a group of tags, which stays as it is")

// visibleParent finds what a tag can be below.
func visibleParent(nodes []TaxonomyNode, id string) (TaxonomyNode, error) {
	for _, node := range nodes {
		if node.ID != id {
			continue
		}
		if node.Deprecated {
			return node, Problem(fmt.Sprintf("%q is hidden", node.Label))
		}
		return node, nil
	}
	return TaxonomyNode{}, ErrInvalidInput
}

func mayGoBelow(nodes []TaxonomyNode, node TaxonomyNode, parentID string) error {
	if node.ParentID == "" {
		return errGroup
	}
	if _, err := visibleParent(nodes, parentID); err != nil {
		return err
	}
	if root := rootNode(nodes, parentID); root == nil || root.Cardinality != node.Cardinality {
		return Problem("photos can have only one tag of one of these groups, and any number of the other")
	}
	above := make(map[string]string, len(nodes))
	for _, node := range nodes {
		above[node.ID] = node.ParentID
	}
	for ; parentID != ""; parentID = above[parentID] {
		if parentID == node.ID {
			return Problem("a tag cannot be below itself")
		}
	}
	return nil
}

// goBelow puts a tag below another one, if that has none of the same name yet.
func (node *TaxonomyNode) goBelow(nodes []TaxonomyNode, parentID string) error {
	slug, err := slugFor(nodes, parentID, node.ID, node.Label)
	if err == nil {
		node.ParentID, node.Slug = parentID, slug
	}
	return err
}

// merge makes a tag a part of another one, which also gets what is below it. Photos
// and the results of models keep the tag, and carlina.active_tags gives it the name of
// the other one.
func merge(nodes []TaxonomyNode, index int, into string) error {
	if err := mayGoBelow(nodes, nodes[index], into); err != nil {
		return err
	}
	target, _ := visibleParent(nodes, into)
	if target.ParentID == "" {
		return Problem(fmt.Sprintf("%q is a group, and not a tag", target.Label))
	}
	for child := range nodes {
		// One that is hidden stays where it is if there is another one of its name.
		if nodes[child].ParentID == nodes[index].ID {
			if err := nodes[child].goBelow(nodes, into); err != nil && !nodes[child].Deprecated {
				return Problem(fmt.Sprintf("both have a tag %q below them, so merge those two first", nodes[child].Label))
			}
		}
	}
	nodes[index].ParentID, nodes[index].Deprecated, nodes[index].Merged = into, true, true
	return nil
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
		batch.Queue(`INSERT INTO carlina.taxonomy_version_nodes (taxonomy_version_id,library_id,node_id,parent_node_id,label,slug,cardinality,deprecated,description,merged) VALUES ($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6,$7,$8,$9,$10)`, versionID, input.LibraryID, node.ID, parent, node.Label, node.Slug, node.Cardinality, node.Deprecated, node.Description, node.Merged)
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
	rows, err := tx.Query(ctx, `SELECT node_id::text, COALESCE(parent_node_id::text,''), label, slug, cardinality, deprecated, description, merged FROM carlina.taxonomy_version_nodes WHERE taxonomy_version_id=$1::uuid AND library_id=$2::uuid ORDER BY parent_node_id NULLS FIRST, slug, node_id`, versionID, libraryID)
	if err != nil {
		return nil, fmt.Errorf("read taxonomy nodes: %w", err)
	}
	defer rows.Close()
	nodes := make([]TaxonomyNode, 0)
	for rows.Next() {
		var node TaxonomyNode
		if err := rows.Scan(&node.ID, &node.ParentID, &node.Label, &node.Slug, &node.Cardinality, &node.Deprecated, &node.Description, &node.Merged); err != nil {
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
	if err == nil || errors.Is(err, ErrGeneration) || errors.Is(err, ErrAccessDenied) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrReplayConflict) {
		return err
	}
	if isConcurrency(err) {
		return ErrGeneration
	}
	return err
}

// Create adds a tag to one of the five groups of a library and returns its ID, also
// if somebody else has just added it. Then made is false.
func (repository *Repository) Create(ctx context.Context, actor Actor, libraryID, group, label string) (id string, made bool, err error) {
	var groupID string
	if err := repository.pool.QueryRow(ctx, `
		SELECT node_id::text FROM carlina.taxonomy_stable_nodes WHERE library_id = $1::uuid AND node_key = $2`, libraryID, group).Scan(&groupID); err != nil {
		return "", false, fmt.Errorf("find a group of tags: %w", err)
	}
	named := func(nodes []TaxonomyNode) string {
		for _, node := range nodes {
			if node.ParentID == groupID && !node.Deprecated && strings.EqualFold(node.Label, label) {
				return node.ID
			}
		}
		return ""
	}
	status, err := repository.applyToLatest(ctx, actor, libraryID, func(nodes []TaxonomyNode) (TaxonomyInput, bool) {
		made = named(nodes) == ""
		return TaxonomyInput{Operation: TaxonomyCreate, ParentNodeID: groupID, Label: label}, made
	})
	if err != nil {
		return "", false, err
	}
	return named(status.Nodes), made, nil
}

// applyToLatest changes the tags as they are now, and tries again if somebody else
// changes them in between. next returns false if there is nothing to do.
func (repository *Repository) applyToLatest(ctx context.Context, actor Actor, libraryID string, next func([]TaxonomyNode) (TaxonomyInput, bool)) (TaxonomyStatus, error) {
	for attempt := 0; ; attempt++ {
		status, err := repository.TaxonomyStatus(ctx, actor, libraryID)
		if err != nil {
			return TaxonomyStatus{}, err
		}
		input, wanted := next(status.Nodes)
		if !wanted {
			return status, nil
		}
		input.LibraryID, input.ExpectedGeneration, input.IdempotencyKey = libraryID, status.Generation, "tags."+rand.Text()
		status, err = repository.ApplyTaxonomy(ctx, actor, input)
		if !errors.Is(err, ErrGeneration) || attempt == 5 {
			return status, err
		}
	}
}
