package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"golang.org/x/text/unicode/norm"
)

func authorizeHuman(ctx context.Context, tx pgx.Tx, actor HumanActor, target ReviewTarget, write bool) (string, error) {
	if !ValidUUID(actor.UserID) || !ValidUUID(actor.SessionID) || !ValidDigest(actor.CSRFHash) || !ValidUUID(target.AssetID) || !ValidUUID(target.RevisionID) {
		return "", ErrInvalidInput
	}
	var library string
	e := tx.QueryRow(ctx, `SELECT library_id::text FROM carlina.assets WHERE asset_id=$1::uuid`, target.AssetID).Scan(&library)
	if e != nil {
		return "", safeDB(e)
	}
	if _, e = tx.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR SHARE`); e != nil {
		return "", safeDB(e)
	}
	if e = require(ctx, tx, `SELECT TRUE FROM carlina.libraries WHERE library_id=$1::uuid FOR SHARE`, library); e != nil {
		return "", e
	}
	var role string
	e = tx.QueryRow(ctx, `SELECT m.role FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=$4::uuid WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.csrf_hash=$3 AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' FOR SHARE OF s,u,m`, actor.SessionID, actor.UserID, actor.CSRFHash, library).Scan(&role)
	if errors.Is(e, pgx.ErrNoRows) {
		return "", ErrAccessDenied
	}
	if e != nil {
		return "", safeDB(e)
	}
	if write && role != "owner" && role != "manager" && role != "contributor" {
		return "", ErrAccessDenied
	}
	kind, e := access.LockAssetSourceBinding(ctx, tx, target.AssetID, library)
	if e != nil {
		return "", safeDB(e)
	}
	if e = access.LockCurrentAssetSourceAuthority(ctx, tx, target.AssetID, library, kind); e != nil {
		return "", safeDB(e)
	}
	if e = access.RequireCurrentAssetSourceAuthority(ctx, tx, target.AssetID, library); e != nil {
		return "", safeDB(e)
	}
	if e = require(ctx, tx, `SELECT TRUE FROM carlina.assets WHERE asset_id=$1::uuid AND current_revision_id=$2::uuid AND library_id=$3::uuid AND state='active' FOR UPDATE`, target.AssetID, target.RevisionID, library); e != nil {
		return "", e
	}
	return library, nil
}
func readReview(ctx context.Context, tx pgx.Tx, target ReviewTarget) (Review, error) {
	out := Review{Input: ReviewInput{AssetID: target.AssetID, RevisionID: target.RevisionID, BlockedNodeIDs: []string{}, BlockedLandmarkNames: []string{}}}
	var snapshot []byte
	e := tx.QueryRow(ctx, `SELECT s.generation,r.snapshot FROM carlina.analysis_review_states s JOIN carlina.analysis_review_revisions r ON r.review_revision_id=s.head_id WHERE s.asset_id=$1::uuid FOR SHARE OF s`, target.AssetID).Scan(&out.Generation, &snapshot)
	if errors.Is(e, pgx.ErrNoRows) {
		return out, nil
	}
	if e != nil {
		return out, safeDB(e)
	}
	if json.Unmarshal(snapshot, &out.Input) != nil {
		return out, ErrConflict
	}
	// The snapshot names the version that the person looked at.
	out.Input.RevisionID = target.RevisionID
	return out, nil
}
func (r *Repository) ReadReview(ctx context.Context, actor HumanActor, target ReviewTarget) (Review, error) {
	tx, e := begin(ctx, r)
	if e != nil {
		return Review{}, e
	}
	defer end(tx)
	if _, e = authorizeHuman(ctx, tx, actor, target, false); e != nil {
		return Review{}, e
	}
	review, e := readReview(ctx, tx, target)
	if e != nil {
		return Review{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return Review{}, e
	}
	return review, nil
}
func (r *Repository) WriteReview(ctx context.Context, actor HumanActor, input ReviewInput) (Review, error) {
	input, e := ValidateReview(input)
	if e != nil {
		return Review{}, e
	}
	if strings.TrimSpace(actor.RequestID) == "" || len(actor.RequestID) > 128 {
		return Review{}, ErrInvalidInput
	}
	digest, e := CanonicalDigest(input)
	if e != nil {
		return Review{}, e
	}
	tx, e := begin(ctx, r)
	if e != nil {
		return Review{}, e
	}
	defer end(tx)
	target := ReviewTarget{AssetID: input.AssetID, RevisionID: input.RevisionID}
	library, e := authorizeHuman(ctx, tx, actor, target, true)
	if e != nil {
		return Review{}, e
	}
	var generation int64
	var oldDigest string
	var snapshot []byte
	e = tx.QueryRow(ctx, `SELECT generation,request_digest,snapshot FROM carlina.analysis_review_revisions WHERE asset_id=$1::uuid AND user_id=$2::uuid AND request_key=$3`, input.AssetID, actor.UserID, input.RequestKey).Scan(&generation, &oldDigest, &snapshot)
	if e == nil {
		if digest != oldDigest {
			return Review{}, ErrConflict
		}
		var previous ReviewInput
		if json.Unmarshal(snapshot, &previous) != nil {
			return Review{}, ErrConflict
		}
		if e = commit(ctx, tx); e != nil {
			return Review{}, e
		}
		return Review{Generation: generation, Input: previous}, nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return Review{}, safeDB(e)
	}
	var count int
	e = tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM carlina.taxonomy_stable_nodes WHERE library_id=$1::uuid AND node_id=ANY($2::uuid[]))+(SELECT count(*) FROM carlina.file_keywords WHERE library_id=$1::uuid AND keyword_id=ANY($2::uuid[]))`, library, input.BlockedNodeIDs).Scan(&count)
	if e != nil {
		return Review{}, safeDB(e)
	}
	if count != len(input.BlockedNodeIDs) {
		return Review{}, ErrInvalidInput
	}
	if _, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_review_states(asset_id,library_id) VALUES($1::uuid,$2::uuid) ON CONFLICT(asset_id) DO NOTHING`, input.AssetID, library); e != nil {
		return Review{}, safeDB(e)
	}
	e = tx.QueryRow(ctx, `SELECT generation FROM carlina.analysis_review_states WHERE asset_id=$1::uuid FOR UPDATE`, input.AssetID).Scan(&generation)
	if e != nil {
		return Review{}, safeDB(e)
	}
	if generation != input.ExpectedGeneration {
		return Review{}, ErrConflict
	}
	if e = appendReview(ctx, tx, actor, library, input, digest); e != nil {
		return Review{}, e
	}
	if e = commit(ctx, tx); e != nil {
		return Review{}, e
	}
	return Review{Generation: generation + 1, Input: input}, nil
}

// appendReview makes this the present review. The state of the photo is locked and
// has the expected generation.
func appendReview(ctx context.Context, tx pgx.Tx, actor HumanActor, library string, input ReviewInput, digest string) error {
	id, e := uuid(ctx, tx)
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_review_revisions(review_revision_id,asset_id,revision_id,library_id,generation,user_id,session_id,request_key,request_digest,snapshot) VALUES($1::uuid,$2::uuid,$3::uuid,$4::uuid,$5,$6::uuid,$7::uuid,$8,$9,$10::jsonb)`, id, input.AssetID, input.RevisionID, library, input.ExpectedGeneration+1, actor.UserID, actor.SessionID, input.RequestKey, digest, jsonBytes(input)); e != nil {
		return safeDB(e)
	}
	if _, e = tx.Exec(ctx, `UPDATE carlina.analysis_review_states SET generation=generation+1,head_id=$2::uuid,search_text=$3 WHERE asset_id=$1::uuid`, input.AssetID, id, reviewText(input)); e != nil {
		return safeDB(e)
	}
	return refreshGalleryProjection(ctx, tx, library, ReviewTarget{AssetID: input.AssetID, RevisionID: input.RevisionID})
}

// SetCaption changes what a person has written about a photo, or takes it away.
// The caller has locked the photo, and knows that this person may change it.
func SetCaption(ctx context.Context, tx pgx.Tx, actor HumanActor, requestKey, library string, target ReviewTarget, caption *string) error {
	review, e := readReview(ctx, tx, target)
	if e != nil {
		return e
	}
	input := review.Input
	input.ExpectedGeneration, input.RequestKey, input.CaptionOverride = review.Generation, requestKey, caption
	if input, e = ValidateReview(input); e != nil {
		return e
	}
	digest, e := CanonicalDigest(input)
	if e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO carlina.analysis_review_states(asset_id,library_id) VALUES($1::uuid,$2::uuid) ON CONFLICT(asset_id) DO NOTHING`, input.AssetID, library); e != nil {
		return safeDB(e)
	}
	return appendReview(ctx, tx, actor, library, input, digest)
}

// HideTags sets which tags photos do not have, whatever an AI service or the file
// says. hidden has all of them for each photo, and digest stands for the change.
// The caller has locked the photos, knows that this person may change them, and
// refreshes their tags.
func HideTags(ctx context.Context, tx pgx.Tx, actor HumanActor, requestKey, digest string, hidden map[string][]string) error {
	assetIDs, lists := make([]string, 0, len(hidden)), make([]string, 0, len(hidden))
	for assetID, tags := range hidden {
		assetIDs, lists = append(assetIDs, assetID), append(lists, string(jsonBytes(append([]string{}, tags...))))
	}
	if _, e := tx.Exec(ctx, `
		INSERT INTO carlina.analysis_review_states (asset_id, library_id)
		SELECT asset_id, library_id FROM carlina.assets WHERE asset_id = ANY($1::uuid[]) ON CONFLICT (asset_id) DO NOTHING`, assetIDs); e != nil {
		return safeDB(e)
	}
	if _, e := tx.Exec(ctx, `
		INSERT INTO carlina.analysis_review_revisions (review_revision_id, asset_id, revision_id, library_id, generation, user_id, session_id, request_key, request_digest, snapshot)
		SELECT gen_random_uuid(), asset.asset_id, asset.current_revision_id, asset.library_id, state.generation + 1, $3::uuid, $4::uuid, $5, $6,
			COALESCE(last.snapshot, $7::jsonb) || jsonb_build_object('asset_id', asset.asset_id, 'revision_id', asset.current_revision_id,
				'expected_generation', state.generation, 'request_key', $5::text, 'blocked_node_ids', wanted.hidden::jsonb)
		FROM unnest($1::uuid[], $2::text[]) AS wanted (asset_id, hidden)
		JOIN carlina.assets AS asset ON asset.asset_id = wanted.asset_id
		JOIN carlina.analysis_review_states AS state ON state.asset_id = wanted.asset_id
		LEFT JOIN carlina.analysis_review_revisions AS last ON last.review_revision_id = state.head_id`,
		assetIDs, lists, actor.UserID, actor.SessionID, requestKey, digest, jsonBytes(ReviewInput{BlockedLandmarkNames: []string{}})); e != nil {
		return safeDB(e)
	}
	if _, e := tx.Exec(ctx, `
		UPDATE carlina.analysis_review_states AS state SET generation = entry.generation, head_id = entry.review_revision_id
		FROM carlina.analysis_review_revisions AS entry
		WHERE state.asset_id = ANY($1::uuid[]) AND entry.asset_id = state.asset_id AND entry.generation = state.generation + 1`, assetIDs); e != nil {
		return safeDB(e)
	}
	_, e := tx.Exec(ctx, `
		UPDATE carlina.asset_analysis_projections AS seen SET generation = seen.generation + 1, review_generation = state.generation
		FROM carlina.assets AS asset JOIN carlina.analysis_review_states AS state ON state.asset_id = asset.asset_id
		WHERE asset.asset_id = ANY($1::uuid[]) AND seen.asset_id = asset.asset_id AND seen.revision_id = asset.current_revision_id`, assetIDs)
	return safeDB(e)
}

// reviewText is what a person wrote, for the search. It is the same whether or
// not the present version of the file has been analysed.
func reviewText(input ReviewInput) string {
	return norm.NFC.String(BuildSearchText(Manifest{}, ApplyReview(Manifest{}, nil, Review{Input: input}, nil), nil))
}

func readUserTags(ctx context.Context, tx pgx.Tx, library string, target ReviewTarget) ([]UserTag, string, error) {
	// Asset/library locks already serialize absent tag/review heads against their
	// writers, so the generation signature also captures a newly created head.
	signature := "0"
	var generation int64
	var head string
	e := tx.QueryRow(ctx, `SELECT generation,COALESCE(active_user_tag_revision_id::text,'') FROM carlina.user_tag_states WHERE asset_id=$1::uuid FOR SHARE`, target.AssetID).Scan(&generation, &head)
	if errors.Is(e, pgx.ErrNoRows) {
		return []UserTag{}, signature, nil
	}
	if e != nil {
		return nil, "", safeDB(e)
	}
	signature = string(jsonBytes(struct {
		Generation int64
		Head       string
	}{generation, head}))
	if head == "" {
		return []UserTag{}, signature, nil
	}
	rows, e := tx.Query(ctx, `WITH RECURSIVE tree AS (
 SELECT n.node_id,n.label,s.node_key AS facet,ARRAY[]::text[] AS ancestors FROM carlina.taxonomy_states state JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=state.active_taxonomy_version_id AND n.library_id=state.library_id JOIN carlina.taxonomy_stable_nodes s ON s.node_id=n.node_id AND s.library_id=n.library_id WHERE state.library_id=$1::uuid AND n.parent_node_id IS NULL
 UNION ALL SELECT n.node_id,n.label,p.facet,p.ancestors||p.node_id::text FROM carlina.taxonomy_states state JOIN carlina.taxonomy_version_nodes n ON n.taxonomy_version_id=state.active_taxonomy_version_id AND n.library_id=state.library_id JOIN tree p ON p.node_id=n.parent_node_id WHERE state.library_id=$1::uuid
 ) SELECT tree.node_id::text,tree.label,tree.facet,tree.ancestors FROM tree JOIN carlina.user_tag_revision_members m ON m.node_id=tree.node_id WHERE m.user_tag_revision_id=$2::uuid ORDER BY tree.node_id`, library, head)
	if e != nil {
		return nil, "", safeDB(e)
	}
	defer rows.Close()
	tags := []UserTag{}
	for rows.Next() {
		var t UserTag
		if e = rows.Scan(&t.NodeID, &t.Label, &t.Facet, &t.Ancestors); e != nil {
			return nil, "", safeDB(e)
		}
		tags = append(tags, t)
	}
	return tags, signature, safeDB(rows.Err())
}
