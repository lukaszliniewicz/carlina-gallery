package analysis

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

type runRecord struct {
	Run
	Manifest    Manifest
	Definition  CreateRunInput
	AccessID    string
	Publication int64
	Cancelled   bool
}

func loadRun(ctx context.Context, tx pgx.Tx, g grant, id string) (runRecord, error) {
	var r runRecord
	var definition, manifest []byte
	if !ValidUUID(id) {
		return r, ErrInvalidInput
	}
	e := tx.QueryRow(ctx, `SELECT r.run_id::text,r.library_id::text,r.access_id::text,r.definition,r.manifest,r.manifest_hash,r.taxonomy_version_id::text,r.batch_size,r.max_in_flight,r.lease_seconds,r.created_at,s.generation,s.publication_generation,s.cancelled_at IS NOT NULL FROM carlina.analysis_runs r JOIN carlina.analysis_run_states s ON s.run_id=r.run_id WHERE r.run_id=$1::uuid AND r.access_id=$2::uuid AND r.library_id=$3::uuid FOR UPDATE OF s`, id, g.AccessID, g.LibraryID).Scan(&r.ID, &r.LibraryID, &r.AccessID, &definition, &manifest, &r.ManifestHash, &r.TaxonomyVersionID, &r.BatchSize, &r.MaxInFlight, &r.LeaseSeconds, &r.CreatedAt, &r.Generation, &r.Publication, &r.Cancelled)
	if e != nil {
		return r, safeDB(e)
	}
	if json.Unmarshal(definition, &r.Definition) != nil || json.Unmarshal(manifest, &r.Manifest) != nil {
		return r, ErrConflict
	}
	r.Model = r.Definition.Model
	r.Components = r.Definition.Components
	r.Destination = g.Destination
	r.Picture = g.Picture
	return r, nil
}
func requireRunFacts(ctx context.Context, tx pgx.Tx, r runRecord) error {
	if e := require(ctx, tx, `SELECT TRUE FROM carlina.taxonomy_states WHERE library_id=$1::uuid AND active_taxonomy_version_id=$2::uuid FOR SHARE`, r.LibraryID, r.TaxonomyVersionID); e != nil {
		return ErrConflict
	}
	return nil
}
func queue(id string) string { return "analysis-" + strings.ReplaceAll(id, "-", "") }
func (r *Repository) jobRepository(seconds int) (*jobs.Repository, error) {
	return jobs.New(r.pool, jobs.Options{LeaseDuration: durationSeconds(seconds)})
}
func loadCounts(ctx context.Context, tx pgx.Tx, r *runRecord) error {
	e := tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE j.state IN ('queued','waiting')),count(*) FILTER(WHERE j.state='running'),count(*) FILTER(WHERE j.state='succeeded' AND NOT EXISTS(SELECT 1 FROM carlina.analysis_component_results c WHERE c.item_id=i.item_id AND c.result->>'status'<>'ok')),count(*) FILTER(WHERE j.state='dead' OR (j.state='succeeded' AND EXISTS(SELECT 1 FROM carlina.analysis_component_results c WHERE c.item_id=i.item_id AND c.result->>'status'<>'ok') AND NOT EXISTS(SELECT 1 FROM carlina.analysis_component_results c WHERE c.item_id=i.item_id AND c.result->>'status'='ok'))),count(*) FILTER(WHERE j.state='cancelled'),count(*) FILTER(WHERE j.state='succeeded' AND EXISTS(SELECT 1 FROM carlina.analysis_component_results c WHERE c.item_id=i.item_id AND c.result->>'status'<>'ok') AND EXISTS(SELECT 1 FROM carlina.analysis_component_results c WHERE c.item_id=i.item_id AND c.result->>'status'='ok')) FROM carlina.analysis_run_items i JOIN carlina.jobs j ON j.job_id=i.job_id WHERE i.run_id=$1::uuid`, r.ID).Scan(&r.Counts.Total, &r.Counts.Queued, &r.Counts.Running, &r.Counts.Succeeded, &r.Counts.Failed, &r.Counts.Cancelled, &r.Counts.Partial)
	if e != nil {
		return safeDB(e)
	}
	r.State = "active"
	if r.Cancelled {
		r.State = "cancelled"
	} else if r.Counts.Queued+r.Counts.Running == 0 {
		r.State = "completed"
		if r.Counts.Failed+r.Counts.Partial+r.Counts.Cancelled > 0 {
			r.State = "completed_with_failures"
		}
	}
	return nil
}
func loadNodes(ctx context.Context, tx pgx.Tx, library, version string) ([]Node, error) {
	rows, e := tx.Query(ctx, `WITH RECURSIVE tree AS (
 SELECT n.node_id,n.parent_node_id,n.label,n.deprecated,s.node_key,s.node_key AS facet,ARRAY[]::text[] AS ancestors,''::text AS parent_key FROM carlina.taxonomy_version_nodes n JOIN carlina.taxonomy_stable_nodes s ON s.library_id=n.library_id AND s.node_id=n.node_id WHERE n.taxonomy_version_id=$1::uuid AND n.library_id=$2::uuid AND n.parent_node_id IS NULL
 UNION ALL SELECT n.node_id,n.parent_node_id,n.label,n.deprecated OR p.deprecated,s.node_key,p.facet,p.ancestors||p.node_id::text,p.node_key FROM carlina.taxonomy_version_nodes n JOIN tree p ON p.node_id=n.parent_node_id JOIN carlina.taxonomy_stable_nodes s ON s.library_id=n.library_id AND s.node_id=n.node_id WHERE n.taxonomy_version_id=$1::uuid AND n.library_id=$2::uuid
 ) SELECT node_id::text,node_key,label,facet,ancestors,parent_key FROM tree WHERE NOT deprecated AND parent_node_id IS NOT NULL ORDER BY node_key`, version, library)
	if e != nil {
		return nil, safeDB(e)
	}
	defer rows.Close()
	nodes := []Node{}
	for rows.Next() {
		var n Node
		var parent string
		if e = rows.Scan(&n.ID, &n.Key, &n.Label, &n.Facet, &n.Ancestors, &parent); e != nil {
			return nil, safeDB(e)
		}
		if definition, ok := EligibleDefinition(n.Key, parent, n.Label, n.Facet); ok {
			n.Definition = definition
			nodes = append(nodes, n)
		}
	}
	return nodes, safeDB(rows.Err())
}

// frozenItem is a photo of a run. The picture belongs to a claim, so the fields
// of Item about it are empty here.
type frozenItem struct {
	Item
	Ordinal    int
	JobID      string
	Attachment int64
}

const frozenColumns = `i.item_id::text,i.asset_id::text,i.revision_id::text,i.ordinal,i.job_id::text,i.source_attachment_generation`

func (i *frozenItem) columns() []any {
	return []any{&i.ID, &i.AssetID, &i.RevisionID, &i.Ordinal, &i.JobID, &i.Attachment}
}

// currentItem returns the current revision of a photo that lockAsset has locked.
func currentItem(ctx context.Context, tx pgx.Tx, library, assetID string) (frozenItem, error) {
	var i frozenItem
	e := tx.QueryRow(ctx, `SELECT a.asset_id::text,a.current_revision_id::text,a.source_attachment_generation
 FROM carlina.assets a JOIN carlina.asset_revisions v ON v.revision_id=a.current_revision_id AND v.asset_id=a.asset_id AND v.library_id=a.library_id
 WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid AND a.state='active' AND v.state='ready' FOR SHARE OF v`, assetID, library).Scan(&i.AssetID, &i.RevisionID, &i.Attachment)
	if errors.Is(e, pgx.ErrNoRows) {
		return i, ErrConflict
	}
	return i, safeDB(e)
}

// checkItem makes sure that a photo still has the revision and the source that it
// had when the run began.
func checkItem(ctx context.Context, tx pgx.Tx, g grant, run runRecord, i frozenItem) error {
	if e := requireRunFacts(ctx, tx, run); e != nil {
		return e
	}
	current, e := currentItem(ctx, tx, g.LibraryID, i.AssetID)
	if e != nil {
		return e
	}
	if current.RevisionID != i.RevisionID || current.Attachment != i.Attachment {
		return ErrConflict
	}
	return nil
}
func (r *Repository) CreateRun(ctx context.Context, actor Actor, input CreateRunInput) (Run, error) {
	input, e := NormalizeRun(input)
	if e != nil {
		return Run{}, e
	}
	digest, e := CanonicalDigest(input)
	if e != nil {
		return Run{}, e
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return Run{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return Run{}, e
	}
	run, e := r.createRunTx(ctx, tx, g, input, digest, 3)
	if e != nil {
		return Run{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return Run{}, e
	}
	return run, nil
}
func (r *Repository) createRunTx(ctx context.Context, tx pgx.Tx, g grant, input CreateRunInput, digest string, maxAttempts int16) (Run, error) {
	if maxAttempts != 1 && maxAttempts != 3 {
		return Run{}, ErrInvalidInput
	}
	var e error
	var priorID, priorDigest string
	e = tx.QueryRow(ctx, `SELECT run_id::text,request_digest FROM carlina.analysis_runs WHERE access_id=$1::uuid AND request_key=$2`, g.AccessID, input.RequestKey).Scan(&priorID, &priorDigest)
	if e == nil {
		if priorDigest != digest {
			return Run{}, ErrConflict
		}
		run, e := loadRun(ctx, tx, g, priorID)
		if e != nil {
			return Run{}, e
		}
		if e = requireRunFacts(ctx, tx, run); e != nil {
			return Run{}, e
		}
		if e = lockAllItems(ctx, tx, g, run); e != nil {
			return Run{}, e
		}
		if e = loadCounts(ctx, tx, &run); e != nil {
			return Run{}, e
		}
		return run.Run, nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return Run{}, safeDB(e)
	}
	run := runRecord{Definition: input, AccessID: g.AccessID}
	run.LibraryID = g.LibraryID
	run.Components = input.Components
	run.BatchSize = input.BatchSize
	run.MaxInFlight = input.MaxInFlight
	run.LeaseSeconds = input.LeaseSeconds
	run.Picture = g.Picture
	e = tx.QueryRow(ctx, `SELECT active_taxonomy_version_id::text FROM carlina.taxonomy_states WHERE library_id=$1::uuid FOR SHARE`, g.LibraryID).Scan(&run.TaxonomyVersionID)
	if e != nil {
		return Run{}, safeDB(e)
	}
	nodes, e := loadNodes(ctx, tx, g.LibraryID, run.TaxonomyVersionID)
	if e != nil {
		return Run{}, e
	}
	run.Manifest, e = BuildManifest(run.TaxonomyVersionID, g.Picture, input.Instructions, input.Components, nodes)
	if e != nil {
		return Run{}, e
	}
	run.ManifestHash = run.Manifest.Hash
	run.ID, e = uuid(ctx, tx)
	if e != nil {
		return Run{}, e
	}
	jr, e := r.jobRepository(input.LeaseSeconds)
	if e != nil {
		return Run{}, ErrInvalidInput
	}
	// Lock assets in stable order, but preserve the caller's exact ordinal order.
	ordered := append([]string(nil), input.AssetIDs...)
	sort.Strings(ordered)
	for _, id := range ordered {
		if e = lockAsset(ctx, tx, g, id); e != nil {
			return Run{}, e
		}
	}
	for ordinal, id := range input.AssetIDs {
		i, e := currentItem(ctx, tx, g.LibraryID, id)
		if e != nil {
			return Run{}, e
		}
		i.ID, e = uuid(ctx, tx)
		if e != nil {
			return Run{}, e
		}
		enqueued, e := jr.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Queue: queue(run.ID), Kind: "analysis-asset-v1", Payload: jsonBytes(map[string]string{"item_id": i.ID}), IdempotencyKey: "analysis-asset-" + i.ID, MaxAttempts: maxAttempts})
		if e != nil {
			return Run{}, safeDB(e)
		}
		_, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_run_items(item_id,run_id,library_id,ordinal,asset_id,revision_id,source_attachment_generation,job_id) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5::uuid,$6::uuid,$7,$8::uuid)`, i.ID, run.ID, g.LibraryID, ordinal+1, i.AssetID, i.RevisionID, i.Attachment, enqueued.Job.ID)
		if e != nil {
			return Run{}, safeDB(e)
		}
	}
	if e = sortOutPicturesTx(ctx, tx, run); e != nil {
		return Run{}, e
	}
	_, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_runs(run_id,access_id,library_id,request_key,request_digest,definition,manifest,manifest_hash,taxonomy_version_id,item_count,batch_size,max_in_flight,lease_seconds) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6::jsonb,$7::jsonb,$8,$9::uuid,$10,$11,$12,$13)`, run.ID, g.AccessID, g.LibraryID, input.RequestKey, digest, jsonBytes(input), jsonBytes(run.Manifest), run.ManifestHash, run.TaxonomyVersionID, len(input.AssetIDs), input.BatchSize, input.MaxInFlight, input.LeaseSeconds)
	if e != nil {
		return Run{}, safeDB(e)
	}
	if _, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_run_states(run_id) VALUES($1::uuid)`, run.ID); e != nil {
		return Run{}, safeDB(e)
	}
	run, e = loadRun(ctx, tx, g, run.ID)
	if e != nil {
		return Run{}, e
	}
	if e = loadCounts(ctx, tx, &run); e != nil {
		return Run{}, e
	}
	return run.Run, nil
}
func lockAllAssets(ctx context.Context, tx pgx.Tx, g grant, run runRecord) error {
	items, e := readFrozenItems(ctx, tx, run.ID)
	if e != nil {
		return e
	}
	for _, i := range items {
		if e = lockAsset(ctx, tx, g, i.AssetID); e != nil {
			return e
		}
	}
	return nil
}
func lockAllItems(ctx context.Context, tx pgx.Tx, g grant, run runRecord) error {
	items, e := readFrozenItems(ctx, tx, run.ID)
	if e != nil {
		return e
	}
	for _, i := range items {
		if e = lockAsset(ctx, tx, g, i.AssetID); e != nil {
			return e
		}
		if e = checkItem(ctx, tx, g, run, i); e != nil {
			return e
		}
	}
	return nil
}
func readFrozenItems(ctx context.Context, tx pgx.Tx, runID string) ([]frozenItem, error) {
	rows, e := tx.Query(ctx, `SELECT `+frozenColumns+` FROM carlina.analysis_run_items i WHERE i.run_id=$1::uuid ORDER BY i.asset_id`, runID)
	if e != nil {
		return nil, safeDB(e)
	}
	out := []frozenItem{}
	var i frozenItem
	_, e = pgx.ForEachRow(rows, i.columns(), func() error {
		out = append(out, i)
		return nil
	})
	return out, safeDB(e)
}
func (r *Repository) GetRun(ctx context.Context, actor Actor, id string) (Run, error) {
	tx, e := begin(ctx, r)
	if e != nil {
		return Run{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return Run{}, e
	}
	run, e := loadRun(ctx, tx, g, id)
	if e != nil {
		return Run{}, e
	}
	if e = requireRunFacts(ctx, tx, run); e != nil {
		return Run{}, e
	}
	if e = lockAllItems(ctx, tx, g, run); e != nil {
		return Run{}, e
	}
	if e = loadCounts(ctx, tx, &run); e != nil {
		return Run{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return Run{}, e
	}
	return run.Run, nil
}
func (r *Repository) GetManifest(ctx context.Context, actor Actor, id string) (Manifest, error) {
	tx, e := begin(ctx, r)
	if e != nil {
		return Manifest{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return Manifest{}, e
	}
	run, e := loadRun(ctx, tx, g, id)
	if e != nil {
		return Manifest{}, e
	}
	if e = requireRunFacts(ctx, tx, run); e != nil {
		return Manifest{}, e
	}
	if e = lockAllItems(ctx, tx, g, run); e != nil {
		return Manifest{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return Manifest{}, e
	}
	return run.Manifest, nil
}
func (r *Repository) ListAssets(ctx context.Context, actor Actor, input AssetListInput) (AssetPage, error) {
	if input.Limit == 0 {
		input.Limit = 20
	}
	if input.Limit < 1 || input.Limit > 100 {
		return AssetPage{}, ErrInvalidInput
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return AssetPage{}, e
	}
	defer end(tx)
	g, e := authorize(ctx, tx, actor)
	if e != nil {
		return AssetPage{}, e
	}
	after := ""
	if input.Cursor != "" {
		var c struct{ Access, Last string }
		b, e := base64.RawURLEncoding.DecodeString(input.Cursor)
		if e != nil || json.Unmarshal(b, &c) != nil || c.Access != g.AccessID || !ValidUUID(c.Last) {
			return AssetPage{}, ErrInvalidInput
		}
		after = c.Last
	}
	ids := make([]string, 0, len(g.Sources))
	for _, s := range g.Sources {
		ids = append(ids, s.ID)
	}
	candidateLimit := input.Limit
	rows, e := tx.Query(ctx, `SELECT asset.asset_id::text,asset.current_revision_id::text FROM carlina.assets asset JOIN carlina.asset_revisions v ON v.revision_id=asset.current_revision_id AND v.asset_id=asset.asset_id AND v.library_id=asset.library_id JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=v.blob_id AND current_revision_blob.library_id=v.library_id WHERE asset.library_id=$1::uuid AND asset.state='active' AND v.state='ready' AND ($2='' OR asset.asset_id>NULLIF($2,'')::uuid) AND `+access.CurrentAssetSourceVisibilitySQL+` AND (($3 AND asset.source_attachment_generation=0 AND NOT EXISTS(SELECT 1 FROM carlina.source_assets s WHERE s.asset_id=asset.asset_id)) OR EXISTS(SELECT 1 FROM carlina.source_assets s WHERE s.asset_id=asset.asset_id AND s.source_binding_id=ANY($4::uuid[]))) ORDER BY asset.asset_id LIMIT $5`, g.LibraryID, after, g.AllowManaged, ids, candidateLimit+1)
	if e != nil {
		return AssetPage{}, safeDB(e)
	}
	candidates := []Asset{}
	for rows.Next() {
		var a Asset
		if e = rows.Scan(&a.AssetID, &a.RevisionID); e != nil {
			rows.Close()
			return AssetPage{}, safeDB(e)
		}
		candidates = append(candidates, a)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return AssetPage{}, safeDB(e)
	}
	hasMore := len(candidates) > candidateLimit
	if hasMore {
		candidates = candidates[:candidateLimit]
	}
	page := AssetPage{Assets: []Asset{}}
	lastExamined := ""
	for _, a := range candidates {
		lastExamined = a.AssetID
		eligible, lockErr := lockAssetForListing(ctx, tx, g, a.AssetID)
		if lockErr != nil {
			return AssetPage{}, lockErr
		}
		if !eligible {
			continue
		}
		current, e := currentItem(ctx, tx, g.LibraryID, a.AssetID)
		if e != nil {
			return AssetPage{}, e
		}
		a.RevisionID = current.RevisionID
		_, e = readyPicture(ctx, tx, a.RevisionID, g.Picture)
		if e != nil && !errors.Is(e, ErrInputNotReady) {
			return AssetPage{}, e
		}
		a.InputReady = e == nil
		page.Assets = append(page.Assets, a)
	}
	if hasMore && lastExamined != "" {
		page.NextCursor = base64.RawURLEncoding.EncodeToString(jsonBytes(struct{ Access, Last string }{g.AccessID, lastExamined}))
	}
	if e = commit(ctx, tx); e != nil {
		return AssetPage{}, e
	}
	return page, nil
}
