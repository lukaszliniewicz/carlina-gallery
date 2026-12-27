package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/media"
	"github.com/lukaszliniewicz/carlina-gallery/internal/phototags"
	"golang.org/x/text/unicode/norm"
)

// ComponentProvenance describes the immutable model publication beneath a human
// override. Source on the component itself identifies the effective authority.
type ComponentProvenance struct {
	RunID             string            `json:"run_id"`
	Model             string            `json:"model"`
	Executor          string            `json:"executor"`
	PublishedAt       time.Time         `json:"published_at"`
	TaxonomyVersionID string            `json:"taxonomy_version_id"`
	Picture           media.PreviewSize `json:"picture"`
}

type GalleryAnalysisTag struct {
	NodeID    string   `json:"node_id"`
	Label     string   `json:"label"`
	Facet     string   `json:"facet"`
	Ancestors []string `json:"ancestors"`
	// Source is "user" for a person, "model" for an AI service, or "file" for a
	// keyword that another program wrote into the file.
	Source     string `json:"source"`
	Deprecated bool   `json:"deprecated"`
	// Path has all parts of a keyword, the general ones first.
	Path []string `json:"path,omitempty"`
}

type BlockedAnalysisTag struct {
	NodeID string `json:"node_id"`
	Label  string `json:"label"`
}

type GalleryAssetAnalysis struct {
	AssetID     string                            `json:"asset_id"`
	RevisionID  string                            `json:"revision_id"`
	LibraryID   string                            `json:"library_id"`
	Generation  int64                             `json:"generation"`
	Components  map[Component]ComponentResult     `json:"components"`
	Provenance  map[Component]ComponentProvenance `json:"provenance"`
	Tags        []GalleryAnalysisTag              `json:"tags"`
	Review      Review                            `json:"review"`
	CanReview   bool                              `json:"can_review"`
	BlockedTags []BlockedAnalysisTag              `json:"blocked_tags"`
	// Details are what the file itself says about the photo.
	Details catalog.PhotoDetails `json:"details"`
}

// GalleryAnalysisReader is optional on the existing analysis service. Embedding
// Repository supplies it without widening worker or human review interfaces.
type GalleryAnalysisReader interface {
	AssetAnalysis(context.Context, HumanActor, ReviewTarget) (GalleryAssetAnalysis, error)
}

type galleryComponentHead struct {
	Component  Component
	Generation int64
	Result     ComponentResult
	Origin     ComponentProvenance
	Manifest   Manifest
}

type galleryProjection struct {
	Components  map[Component]ComponentResult
	Generations map[Component]int64
	Provenance  map[Component]ComponentProvenance
	ModelTagIDs []string
	Text        string
}

func buildGalleryProjection(heads []galleryComponentHead, review Review) (galleryProjection, error) {
	p := galleryProjection{Components: map[Component]ComponentResult{}, Generations: map[Component]int64{}, Provenance: map[Component]ComponentProvenance{}, ModelTagIDs: []string{}}
	if len(heads) > 4 {
		return p, ErrConflict
	}
	manifest := Manifest{}
	for _, head := range heads {
		if head.Generation < 1 || !ValidUUID(head.Origin.RunID) || !ValidUUID(head.Origin.TaxonomyVersionID) || head.Origin.Model == "" || len(head.Origin.Model) > 128 || head.Origin.PublishedAt.IsZero() || (head.Origin.Executor != "direct" && head.Origin.Executor != "passive") || !validPicture(head.Origin.Picture) {
			return p, ErrConflict
		}
		if _, duplicate := p.Generations[head.Component]; duplicate {
			return p, ErrConflict
		}
		switch head.Component {
		case Tags, Caption, OCR, Landmarks:
		default:
			return p, ErrConflict
		}
		if head.Result.Source != "model" || (head.Result.Status != "ok" && head.Result.Status != "failed" && head.Result.Status != "not_assessed") {
			return p, ErrConflict
		}
		p.Components[head.Component] = head.Result
		p.Generations[head.Component] = head.Generation
		p.Provenance[head.Component] = head.Origin
		if head.Component == Tags {
			manifest = head.Manifest
			if head.Result.Status == "ok" {
				var tags TagPayload
				if DecodeStrict(head.Result.Data, &tags) != nil || tags.Status != "ok" || len(tags.Assertions) > 64 {
					return p, ErrConflict
				}
				seen := map[string]bool{}
				for _, tag := range tags.Assertions {
					if !ValidUUID(tag.NodeID) || seen[tag.NodeID] {
						return p, ErrConflict
					}
					seen[tag.NodeID] = true
					p.ModelTagIDs = append(p.ModelTagIDs, tag.NodeID)
				}
			}
		}
	}
	sort.Strings(p.ModelTagIDs)
	rawTags, hasTags := p.Components[Tags]
	p.Components = ApplyReview(manifest, p.Components, review, nil)
	// Tag authority is evaluated dynamically under the current taxonomy. Preserve
	// raw assertions here so a rename/move or undo never needs a model reindex.
	if hasTags {
		p.Components[Tags] = rawTags
	}
	textComponents := cloneComponents(p.Components)
	delete(textComponents, Tags)
	p.Text = norm.NFC.String(BuildSearchText(Manifest{}, textComponents, nil))
	return p, nil
}

// loadGalleryProjection puts together what an AI service said about this version
// of the file and what people changed for the photo.
func loadGalleryProjection(ctx context.Context, tx pgx.Tx, library string, target ReviewTarget) (galleryProjection, Review, error) {
	rows, e := tx.Query(ctx, `SELECT h.component,h.generation,c.result,r.manifest,r.run_id::text,r.definition->>'model',CASE WHEN d.run_id IS NULL THEN 'passive' ELSE 'direct' END,s.created_at,r.taxonomy_version_id::text,g.picture
 FROM carlina.analysis_asset_component_heads h
 JOIN carlina.analysis_component_results c ON c.item_id=h.item_id AND c.component=h.component
 JOIN carlina.analysis_runs r ON r.run_id=c.run_id AND r.library_id=h.library_id
 JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id
 JOIN carlina.analysis_submissions s ON s.submission_id=c.submission_id
 LEFT JOIN carlina.analysis_direct_bindings d ON d.run_id=r.run_id
 WHERE h.asset_id=$1::uuid AND h.revision_id=$2::uuid AND h.library_id=$3::uuid ORDER BY h.component`, target.AssetID, target.RevisionID, library)
	if e != nil {
		return galleryProjection{}, Review{}, safeDB(e)
	}
	heads := []galleryComponentHead{}
	for rows.Next() {
		var h galleryComponentHead
		var result, manifest []byte
		if e = rows.Scan(&h.Component, &h.Generation, &result, &manifest, &h.Origin.RunID, &h.Origin.Model, &h.Origin.Executor, &h.Origin.PublishedAt, &h.Origin.TaxonomyVersionID, &h.Origin.Picture); e != nil {
			rows.Close()
			return galleryProjection{}, Review{}, safeDB(e)
		}
		if DecodeStrict(result, &h.Result) != nil || DecodeStrict(manifest, &h.Manifest) != nil {
			rows.Close()
			return galleryProjection{}, Review{}, ErrConflict
		}
		heads = append(heads, h)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return galleryProjection{}, Review{}, safeDB(e)
	}
	review, e := readReview(ctx, tx, target)
	if e != nil {
		return galleryProjection{}, Review{}, e
	}
	projection, e := buildGalleryProjection(heads, review)
	return projection, review, e
}

// refreshGalleryProjection runs only inside the producer's transaction after
// binding/principal/asset/job locks. It never obtains an epoch before an asset.
func refreshGalleryProjection(ctx context.Context, tx pgx.Tx, library string, target ReviewTarget) error {
	projection, review, e := loadGalleryProjection(ctx, tx, library, target)
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `INSERT INTO carlina.asset_analysis_projections(asset_id,revision_id,library_id,generation,component_generations,review_generation,components,model_tag_node_ids,provenance,search_text)
 VALUES($1::uuid,$2::uuid,$3::uuid,1,$4::jsonb,$5,$6::jsonb,$7::uuid[],$8::jsonb,$9)
 ON CONFLICT(asset_id,revision_id) DO UPDATE SET generation=asset_analysis_projections.generation+1,component_generations=EXCLUDED.component_generations,review_generation=EXCLUDED.review_generation,components=EXCLUDED.components,model_tag_node_ids=EXCLUDED.model_tag_node_ids,provenance=EXCLUDED.provenance,search_text=EXCLUDED.search_text`, target.AssetID, target.RevisionID, library, jsonBytes(projection.Generations), review.Generation, jsonBytes(projection.Components), projection.ModelTagIDs, jsonBytes(projection.Provenance), projection.Text)
	if e != nil {
		return safeDB(e)
	}
	// Somebody who tags the photo at this moment began with the tags from before.
	// The change of its row makes them begin again.
	if _, e = tx.Exec(ctx, `UPDATE carlina.assets SET updated_at=clock_timestamp() WHERE asset_id=$1::uuid`, target.AssetID); e != nil {
		return safeDB(e)
	}
	return safeDB(phototags.Refresh(ctx, tx, []string{target.AssetID}))
}

func (r *Repository) AssetAnalysis(ctx context.Context, actor HumanActor, target ReviewTarget) (GalleryAssetAnalysis, error) {
	out := GalleryAssetAnalysis{AssetID: target.AssetID, RevisionID: target.RevisionID, Components: map[Component]ComponentResult{}, Provenance: map[Component]ComponentProvenance{}, Tags: []GalleryAnalysisTag{}, BlockedTags: []BlockedAnalysisTag{}}
	tx, e := begin(ctx, r)
	if e != nil {
		return out, e
	}
	defer end(tx)
	library, e := authorizeHuman(ctx, tx, actor, target, false)
	if e != nil {
		return out, e
	}
	out.LibraryID = library
	if out.Details, e = catalog.ReadPhotoDetails(ctx, tx, actor.UserID, target.RevisionID); e != nil {
		return out, safeDB(e)
	}
	out.Review, e = readReview(ctx, tx, target)
	if e != nil {
		return out, e
	}
	var components, provenance []byte
	var current bool
	e = tx.QueryRow(ctx, `SELECT generation,components,provenance,carlina.analysis_projection_current(p) FROM carlina.asset_analysis_projections p WHERE asset_id=$1::uuid AND revision_id=$2::uuid AND library_id=$3::uuid`, target.AssetID, target.RevisionID, library).Scan(&out.Generation, &components, &provenance, &current)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return out, safeDB(e)
	}
	if !current {
		// The file has changed since the last change by an AI service or a person.
		projection, _, e := loadGalleryProjection(ctx, tx, library, target)
		if e != nil {
			return out, e
		}
		out.Components, out.Provenance = projection.Components, projection.Provenance
	} else if int64(len(components)) > MaxRequestBytes || len(provenance) > 16384 || DecodeStrict(components, &out.Components) != nil || DecodeStrict(provenance, &out.Provenance) != nil || len(out.Components) > 4 || len(out.Provenance) > 4 {
		return out, ErrConflict
	}
	e = tx.QueryRow(ctx, `SELECT role IN ('owner','manager','contributor') FROM carlina.library_memberships WHERE user_id=$1::uuid AND library_id=$2::uuid AND state='active'`, actor.UserID, library).Scan(&out.CanReview)
	if e != nil {
		return out, safeDB(e)
	}
	rows, e := tx.Query(ctx, `SELECT node_id::text,label,facet,ancestors::text[],source,deprecated,path FROM carlina.gallery_effective_analysis_tags($1::uuid,$2::uuid[],$3::uuid) ORDER BY node_id`, actor.UserID, []string{library}, target.AssetID)
	if e != nil {
		return out, safeDB(e)
	}
	for rows.Next() {
		var tag GalleryAnalysisTag
		if e = rows.Scan(&tag.NodeID, &tag.Label, &tag.Facet, &tag.Ancestors, &tag.Source, &tag.Deprecated, &tag.Path); e != nil {
			rows.Close()
			return out, safeDB(e)
		}
		if len(out.Tags) >= 512 {
			rows.Close()
			return out, ErrConflict
		}
		out.Tags = append(out.Tags, tag)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, safeDB(e)
	}
	if e = filterGalleryModelTags(out.Components, out.Tags); e != nil {
		return out, e
	}
	rows, e = tx.Query(ctx, `SELECT n.node_id::text,n.label FROM carlina.taxonomy_states s JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=s.active_taxonomy_version_id AND n.library_id=s.library_id WHERE s.library_id=$1::uuid AND n.node_id=ANY($2::uuid[]) UNION ALL SELECT keyword_id::text,path[cardinality(path)] FROM carlina.file_keywords WHERE library_id=$1::uuid AND keyword_id=ANY($2::uuid[]) ORDER BY node_id`, library, out.Review.Input.BlockedNodeIDs)
	if e != nil {
		return out, safeDB(e)
	}
	for rows.Next() {
		var tag BlockedAnalysisTag
		if e = rows.Scan(&tag.NodeID, &tag.Label); e != nil {
			rows.Close()
			return out, safeDB(e)
		}
		out.BlockedTags = append(out.BlockedTags, tag)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, safeDB(e)
	}
	if e = commit(ctx, tx); e != nil {
		return out, e
	}
	return out, nil
}

func filterGalleryModelTags(components map[Component]ComponentResult, tags []GalleryAnalysisTag) error {
	result, ok := components[Tags]
	if !ok || result.Status != "ok" {
		return nil
	}
	var payload TagPayload
	if DecodeStrict(result.Data, &payload) != nil || payload.Status != "ok" || len(payload.Assertions) > 64 {
		return ErrConflict
	}
	allowed := map[string]bool{}
	for _, tag := range tags {
		if tag.Source == "model" {
			allowed[tag.NodeID] = true
		}
	}
	filtered := []TagAssertion{}
	for _, tag := range payload.Assertions {
		if allowed[tag.NodeID] {
			filtered = append(filtered, tag)
		}
	}
	payload.Assertions = filtered
	payload.Proposals = nil
	var e error
	result.Data, e = json.Marshal(payload)
	if e != nil {
		return ErrConflict
	}
	components[Tags] = result
	return nil
}
