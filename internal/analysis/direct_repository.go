package analysis

import (
	"context"
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/providers"
)

type directStamp struct{ RunID string }

// lockDirectRuntime establishes the installation/runtime fence before the
// ordinary library and source locks. The binding is always loaded from the DB.
func lockDirectRuntime(ctx context.Context, tx pgx.Tx, actor Actor) error {
	if actor.direct == nil || !ValidUUID(actor.direct.RunID) || !ValidDigest(actor.TokenHash) {
		return ErrAccessDenied
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
		return safeDB(err)
	}
	var ok bool
	err := tx.QueryRow(ctx, `SELECT TRUE FROM carlina.analysis_direct_bindings b
 JOIN carlina.analysis_runs r ON r.run_id=b.run_id AND r.library_id=b.library_id
 JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id AND g.token_hash=$2
 JOIN carlina.installation i ON i.singleton AND i.runtime_configuration_activation_generation=b.activation_generation AND i.runtime_configuration_revision_id=b.revision_id AND i.runtime_configuration_digest=b.runtime_digest AND i.runtime_configuration_definition_set_digest=b.definition_set_digest
 JOIN carlina.runtime_configuration_activations a ON a.activation_generation=b.activation_generation AND a.revision_id=b.revision_id AND a.revision_digest=b.runtime_digest AND a.definition_set_digest=b.definition_set_digest AND a.validation_status='ok'
 JOIN carlina.runtime_configuration_validations v ON v.validation_id=a.validation_id AND v.revision_id=a.revision_id AND v.revision_digest=a.revision_digest AND v.secret_material_set_digest=a.secret_material_set_digest AND v.definition_set_digest=a.definition_set_digest AND v.adapter_build=b.adapter_build AND v.status='ok'
 JOIN carlina.embedding_provider_profiles p ON p.provider_key=b.provider_key AND p.kind='vertex' AND p.config_digest=b.provider_digest AND p.state<>'disabled'
 WHERE b.run_id=$1::uuid FOR SHARE OF p`, actor.direct.RunID, actor.TokenHash).Scan(&ok)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return safeDB(err)
	}
	return nil
}

func lockDirectHuman(ctx context.Context, tx pgx.Tx, actor HumanActor, library string, manager bool) error {
	if !ValidUUID(actor.UserID) || !ValidUUID(actor.SessionID) || !ValidDigest(actor.CSRFHash) || !ValidUUID(library) {
		return ErrInvalidInput
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.installation WHERE singleton FOR SHARE`); err != nil {
		return safeDB(err)
	}
	if err := require(ctx, tx, `SELECT TRUE FROM carlina.libraries WHERE library_id=$1::uuid FOR SHARE`, library); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.library_derivative_policy_states s JOIN carlina.library_derivative_policy_bindings b ON b.binding_id=s.current_binding_id AND b.library_id=s.library_id WHERE s.library_id=$1::uuid FOR SHARE OF s,b`, library); err != nil {
		return safeDB(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM carlina.taxonomy_states WHERE library_id=$1::uuid FOR SHARE`, library); err != nil {
		return safeDB(err)
	}
	return require(ctx, tx, `SELECT TRUE FROM carlina.sessions s JOIN carlina.users u ON u.user_id=s.user_id JOIN carlina.library_memberships m ON m.user_id=u.user_id AND m.library_id=$4::uuid WHERE s.session_id=$1::uuid AND s.user_id=$2::uuid AND s.csrf_hash=$3 AND s.revoked_at IS NULL AND s.auth_revision=u.auth_revision AND s.idle_expires_at>clock_timestamp() AND s.absolute_expires_at>clock_timestamp() AND u.state='active' AND m.state='active' AND (NOT $5 OR m.role IN ('owner','manager')) FOR SHARE OF s,u,m`, actor.SessionID, actor.UserID, actor.CSRFHash, library, manager)
}

func directActor(ctx context.Context, tx pgx.Tx, runID string) (Actor, error) {
	var actor Actor
	if !ValidUUID(runID) {
		return actor, ErrInvalidInput
	}
	err := tx.QueryRow(ctx, `SELECT g.token_hash FROM carlina.analysis_direct_bindings b JOIN carlina.analysis_runs r ON r.run_id=b.run_id JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id WHERE b.run_id=$1::uuid`, runID).Scan(&actor.TokenHash)
	if err != nil {
		return Actor{}, safeDB(err)
	}
	actor.direct = &directStamp{RunID: runID}
	return actor, nil
}

func (r *Repository) directCancel(ctx context.Context, runID string) error {
	if !ValidUUID(runID) {
		return ErrInvalidInput
	}
	tx, err := begin(ctx, r)
	if err != nil {
		return err
	}
	defer end(tx)
	// Deletion only: cancellation does not expose or publish any source content.
	if err = require(ctx, tx, `SELECT TRUE FROM carlina.analysis_direct_bindings WHERE run_id=$1::uuid`, runID); err != nil {
		return err
	}
	if err = r.cancelWithJobs(ctx, tx, runID); err != nil {
		return err
	}
	return commit(ctx, tx)
}

func directLoad(ctx context.Context, tx pgx.Tx, id string) (DirectRun, error) {
	var out DirectRun
	var g grant
	err := tx.QueryRow(ctx, `SELECT b.library_id::text,r.access_id::text,g.destination,g.recipe,b.provider_key,b.model_id,b.media_resolution,b.max_output_tokens FROM carlina.analysis_direct_bindings b JOIN carlina.analysis_runs r ON r.run_id=b.run_id JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id WHERE b.run_id=$1::uuid`, id).Scan(&g.LibraryID, &g.AccessID, &g.Destination, &g.Recipe, &out.ProviderKey, &out.ModelID, &out.MediaResolution, &out.MaxOutputTokens)
	if err != nil {
		return out, safeDB(err)
	}
	run, err := loadRun(ctx, tx, g, id)
	if err != nil {
		return out, err
	}
	if err = loadCounts(ctx, tx, &run); err != nil {
		return out, err
	}
	out.Run = run.Run
	err = tx.QueryRow(ctx, `SELECT count(*),count(*) FILTER(WHERE usage_known),COALESCE(sum(prompt_tokens) FILTER(WHERE usage_known),0),COALESCE(sum(output_tokens) FILTER(WHERE usage_known),0),COALESCE(sum(total_tokens) FILTER(WHERE usage_known),0),COALESCE(sum(cached_tokens) FILTER(WHERE usage_known),0),COALESCE(sum(thought_tokens) FILTER(WHERE usage_known),0),COALESCE(sum(image_tokens) FILTER(WHERE usage_known),0),COALESCE(sum(elapsed_ms),0),COALESCE(array_agg(DISTINCT model_version ORDER BY model_version) FILTER(WHERE model_version<>''),ARRAY[]::text[]) FROM carlina.analysis_direct_observations WHERE run_id=$1::uuid`, id).Scan(&out.Usage.ObservedCalls, &out.Usage.KnownResponses, &out.Usage.PromptTokens, &out.Usage.OutputTokens, &out.Usage.TotalTokens, &out.Usage.CachedTokens, &out.Usage.ThoughtTokens, &out.Usage.ImageTokens, &out.Usage.ElapsedMS, &out.Usage.ModelVersions)
	if err != nil {
		return out, safeDB(err)
	}
	err = tx.QueryRow(ctx, `SELECT outcome FROM carlina.analysis_direct_observations WHERE run_id=$1::uuid AND outcome<>'ok' ORDER BY created_at DESC,item_id DESC LIMIT 1`, id).Scan(&out.LastErrorCode)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, safeDB(err)
	}
	return out, nil
}

func directPage(ctx context.Context, tx pgx.Tx, actor HumanActor, id, raw, query, kind string) ([]effectiveItem, pageCursor, Actor, error) {
	var cursor pageCursor
	var cursorActor Actor
	if !ValidUUID(id) {
		return nil, cursor, cursorActor, ErrInvalidInput
	}
	var g grant
	err := tx.QueryRow(ctx, `SELECT b.library_id::text,r.access_id::text,g.destination,g.recipe FROM carlina.analysis_direct_bindings b JOIN carlina.analysis_runs r ON r.run_id=b.run_id JOIN carlina.analysis_access_grants g ON g.access_id=r.access_id WHERE b.run_id=$1::uuid`, id).Scan(&g.LibraryID, &g.AccessID, &g.Destination, &g.Recipe)
	if err != nil {
		return nil, cursor, cursorActor, safeDB(err)
	}
	if err = lockDirectHuman(ctx, tx, actor, g.LibraryID, false); err != nil {
		return nil, cursor, cursorActor, err
	}
	run, err := loadRun(ctx, tx, g, id)
	if err != nil {
		return nil, cursor, cursorActor, err
	}
	cursorActor.TokenHash, _ = CanonicalDigest(struct{ User, Session, CSRF string }{actor.UserID, actor.SessionID, actor.CSRFHash})
	qDigest, err := CanonicalDigest(query)
	if err != nil {
		return nil, cursor, cursorActor, err
	}
	cursor = pageCursor{Access: actor.SessionID, Run: id, Query: qDigest, Publication: run.Publication, Kind: kind}
	if raw != "" {
		cursor, err = decodeCursor(cursorActor, raw)
		if err != nil {
			return nil, cursor, cursorActor, err
		}
		if cursor.Access != actor.SessionID || cursor.Run != id || cursor.Query != qDigest || cursor.Kind != kind || cursor.Publication > run.Publication {
			return nil, cursor, cursorActor, ErrConflict
		}
	}
	frozen, err := readFrozenItems(ctx, tx, id)
	if err != nil {
		return nil, cursor, cursorActor, err
	}
	visible := make([]frozenItem, 0, len(frozen))
	for _, item := range frozen {
		sourceKind, e := access.LockDerivativeSourceBinding(ctx, tx, item.AssetID, g.LibraryID)
		if e != nil {
			if errors.Is(e, access.ErrSourceAuthorityLost) {
				continue
			}
			return nil, cursor, cursorActor, safeDB(e)
		}
		if e = access.LockCurrentAssetSourceAuthority(ctx, tx, item.AssetID, g.LibraryID, sourceKind); e != nil {
			if errors.Is(e, access.ErrSourceAuthorityLost) {
				continue
			}
			return nil, cursor, cursorActor, safeDB(e)
		}
		if e = access.RequireCurrentAssetSourceAuthority(ctx, tx, item.AssetID, g.LibraryID); e != nil {
			if errors.Is(e, access.ErrSourceAuthorityLost) {
				continue
			}
			return nil, cursor, cursorActor, safeDB(e)
		}
		e = require(ctx, tx, `SELECT TRUE FROM carlina.assets WHERE asset_id=$1::uuid AND library_id=$2::uuid AND current_revision_id=$3::uuid AND state='active' FOR UPDATE`, item.AssetID, g.LibraryID, item.RevisionID)
		if e != nil {
			if errors.Is(e, ErrAccessDenied) {
				continue
			}
			return nil, cursor, cursorActor, e
		}
		visible = append(visible, item)
	}
	items, signature, err := effectiveAuthorizedItems(ctx, tx, g, run, cursor.Publication, visible)
	if err != nil {
		return nil, cursor, cursorActor, err
	}
	if raw != "" && cursor.Human != signature {
		return nil, cursor, cursorActor, ErrConflict
	}
	cursor.Human = signature
	return items, cursor, cursorActor, nil
}

var directSafeMetadata = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func (r *Repository) directObservation(ctx context.Context, runID string, batch Batch, item Item, elapsed int64, response providers.VisionResponse, outcome string) error {
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > 600000 {
		elapsed = 600000
	}
	// Only identifiers from the persisted batch receipt can create an observation.
	version, id := response.ModelVersion, response.ResponseID
	if !directSafeMetadata.MatchString(version) {
		version = ""
	}
	if !directSafeMetadata.MatchString(id) {
		id = ""
	}
	u := response.Usage
	if !response.UsageKnown {
		u = providers.VisionUsage{}
	}
	command, err := r.pool.Exec(ctx, `INSERT INTO carlina.analysis_direct_observations(run_id,batch_id,item_id,job_id,attempt,elapsed_ms,usage_known,prompt_tokens,output_tokens,total_tokens,cached_tokens,thought_tokens,image_tokens,model_version,response_id,outcome) SELECT bi.run_id,bi.batch_id,bi.item_id,bi.job_id,bi.attempt,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15 FROM carlina.analysis_batch_items bi WHERE bi.run_id=$1::uuid AND bi.batch_id=$2::uuid AND bi.item_id=$3::uuid AND bi.lease_token=$4::uuid ON CONFLICT(item_id,attempt) DO NOTHING`, runID, batch.ID, item.ID, item.LeaseToken, elapsed, response.UsageKnown, u.PromptTokens, u.OutputTokens, u.TotalTokens, u.CachedTokens, u.ThoughtTokens, u.ImageTokens, version, id, outcome)
	if err != nil {
		return safeDB(err)
	}
	if command.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}
