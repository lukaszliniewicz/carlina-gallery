package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativepolicy"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
)

const DerivativePreparationRefinementJobKind = "media.derivative_preparation_refinement"
const derivativePreparationRefinementBatch = 250

// DerivativePreparationReadiness observes the finite captured cohort; it is not
// delivery authority. Status reads only the plan, base metadata and 64 shards.
type DerivativePreparationReadiness struct {
	State        string `json:"state"`
	Phase        string `json:"phase"`
	CohortClosed bool   `json:"cohort_closed"`
	Total        int64  `json:"total"`
	InitialReady int64  `json:"initial_ready"`
	FinalReady   int64  `json:"final_ready"`
	Pending      int64  `json:"pending"`
	Failed       int64  `json:"failed"`
	Stale        int64  `json:"stale"`
}

// DerivativePreparationOptions describes captured preparation intent, never delivery authority.
type DerivativePreparationOptions struct {
	PlanVersion         int    `json:"plan_version"`
	Mode                string `json:"mode"`
	InitialPassComplete bool   `json:"initial_pass_complete"`
}

func normalizeDerivativePreparationMode(mode string) (string, bool) {
	switch mode {
	case "", "policy":
		return "policy", true
	case "single_preview_quick", "single_preview_direct":
		return mode, true
	default:
		return "", false
	}
}

func singlePreviewPreparationStrategy(mode string) derivativepolicy.PreparationStrategy {
	switch mode {
	case "single_preview_quick":
		return derivativepolicy.PreparationQuickPreviews
	case "single_preview_direct":
		return derivativepolicy.PreparationChosenFormat
	default:
		return derivativepolicy.PreparationStrategy("")
	}
}

func readDerivativePreparationMode(ctx context.Context, tx pgx.Tx, run string) (string, int, error) {
	var mode string
	var version int
	err := tx.QueryRow(ctx, `SELECT preparation_mode,plan_version FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid`, run).Scan(&mode, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	if (version == 1 && mode == "policy") || (version == 2 && (mode == "single_preview_quick" || mode == "single_preview_direct")) {
		return mode, version, nil
	}
	return "", 0, ErrConfigurationConflict
}

func readDerivativePreparationOptions(ctx context.Context, tx pgx.Tx, library string) (*DerivativePreparationOptions, error) {
	var options DerivativePreparationOptions
	err := tx.QueryRow(ctx, `SELECT p.plan_version,p.preparation_mode,p.initial_pass_completed_at IS NOT NULL FROM carlina.library_derivative_preparation_states h JOIN carlina.library_derivative_preparation_refinement_plans p ON p.run_id=h.latest_run_id WHERE h.library_id=$1::uuid AND p.plan_version=2`, library).Scan(&options.PlanVersion, &options.Mode, &options.InitialPassComplete)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if options.Mode != "single_preview_quick" && options.Mode != "single_preview_direct" {
		return nil, ErrConfigurationConflict
	}
	return &options, nil
}

const derivativePreparationReadinessSQL = `SELECT p.projection_state,p.phase,r.freeze_closed_at IS NOT NULL,r.frozen_count,
 p.observed_visibility_generation,e.generation,
 COALESCE(sum(s.initial_ready),0),COALESCE(sum(s.final_ready),0),COALESCE(sum(s.pending),0),COALESCE(sum(s.failed),0),COALESCE(sum(s.stale),0)
 FROM carlina.library_derivative_preparation_states h
 JOIN carlina.library_derivative_preparation_runs r ON r.run_id=h.latest_run_id
 JOIN carlina.library_derivative_preparation_refinement_plans p ON p.run_id=r.run_id
 JOIN carlina.library_derivative_preparation_execution_visibility_epochs e ON e.library_id=p.library_id
 LEFT JOIN carlina.library_derivative_preparation_refinement_shards s ON s.run_id=p.run_id
 WHERE h.library_id=$1::uuid GROUP BY p.run_id,r.run_id,e.generation`

type derivativePreparationRefinementPayload struct {
	RunID      string `json:"run_id"`
	LibraryID  string `json:"library_id"`
	Generation int64  `json:"generation"`
}
type derivativePreparationRefinementPlan struct {
	phase, projection            string
	observed, cursor, generation int64
	current                      sql.NullString
	version                      int
	initialPassCompleted         sql.NullTime
}

func readDerivativePreparationReadiness(ctx context.Context, tx pgx.Tx, library string) (*DerivativePreparationReadiness, error) {
	var r DerivativePreparationReadiness
	var observed, current int64
	err := tx.QueryRow(ctx, derivativePreparationReadinessSQL, library).Scan(&r.State, &r.Phase, &r.CohortClosed, &r.Total, &observed, &current, &r.InitialReady, &r.FinalReady, &r.Pending, &r.Failed, &r.Stale)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.State == "refreshing" || observed != current {
		r.State = "refreshing"
		r.InitialReady = 0
		r.FinalReady = 0
		r.Pending = 0
		r.Failed = 0
		r.Stale = 0
	}
	const safeInteger int64 = 9007199254740991
	for _, n := range []int64{r.Total, r.InitialReady, r.FinalReady, r.Pending, r.Failed, r.Stale} {
		if n < 0 || n > safeInteger {
			return nil, ErrConfigurationConflict
		}
	}
	if r.State == "clean" && (r.FinalReady > r.InitialReady || r.InitialReady > r.Total || r.Pending+r.FinalReady+r.Failed+r.Stale != r.Total) {
		return nil, ErrConfigurationConflict
	}
	return &r, nil
}

func createDerivativePreparationRefinement(ctx context.Context, tx pgx.Tx, run, library, mode string) error {
	version := derivativepolicy.PreparationPlanVersion
	if mode != "policy" {
		version = derivativepolicy.SinglePreviewPreparationPlanVersion
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_execution_visibility_epochs(library_id) VALUES($1::uuid) ON CONFLICT DO NOTHING`, library); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_refinement_plans(run_id,library_id,actor_auth_revision,observed_visibility_generation,plan_version,preparation_mode)
 SELECT r.run_id,r.library_id,u.auth_revision,e.generation,$2,$3 FROM carlina.library_derivative_preparation_runs r
 JOIN carlina.users u ON u.user_id=r.created_by_user_id JOIN carlina.library_derivative_preparation_execution_visibility_epochs e ON e.library_id=r.library_id WHERE r.run_id=$1::uuid`, run, version, mode)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_refinement_shards(run_id,shard) SELECT $1::uuid,n FROM generate_series(0,63) n`, run)
	return err
}

// Only a newly captured plan changes the old session-bound worker authority.
// Admission remains live-session authorized in Start/Cancel/Retry.
func derivativePreparationIntentLive(ctx context.Context, tx pgx.Tx, run derivativePreparationRunRow) (bool, error) {
	var revision int64
	err := tx.QueryRow(ctx, `SELECT actor_auth_revision FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid`, run.id).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return derivativePreparationActorLive(ctx, tx, run.actor, run.library)
	}
	if err != nil {
		return false, err
	}
	var id string
	err = tx.QueryRow(ctx, `SELECT u.user_id::text FROM carlina.users u JOIN carlina.library_memberships m ON m.user_id=u.user_id WHERE u.user_id=$1::uuid AND u.state='active' AND u.auth_revision=$2 AND m.library_id=$3::uuid AND m.state='active' AND m.role IN ('owner','manager') FOR SHARE OF u,m`, run.actor.UserID, revision, run.library).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func preparationDecisionVariants(decisions []derivativepolicy.Decision, variants []derivativeVariant, final bool) ([]derivativeVariant, error) {
	result := make([]derivativeVariant, 0, len(decisions))
	for _, decision := range decisions {
		if decision.Action != derivativepolicy.ActionGenerate {
			return nil, ErrConfigurationConflict
		}
		found := false
		for _, v := range variants {
			if v.RecipeKey != decision.RecipeKey || v.FormatKey != string(decision.Format) {
				continue
			}
			if found || v.GeneratorContract != derivativepolicy.RenderContract {
				return nil, ErrConfigurationConflict
			}
			found = true
			priority, err := automaticV2JobPriority(v.RecipeKey)
			if err != nil {
				return nil, err
			}
			if final {
				priority = 100
			}
			v.Priority = priority
			v.ServiceLevel = string(decision.Service)
			v.Ordinal = int16(len(result))
			result = append(result, v)
		}
		if !found {
			return nil, ErrConfigurationConflict
		}
	}
	return result, nil
}

func captureDerivativePreparationRefinement(ctx context.Context, tx pgx.Tx, run string, ordinal int64, variants []derivativeVariant) error {
	digest, err := canonicalDerivativeOperationDigest(variants)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_refinement_items(run_id,ordinal,final_plan_digest,visibility_generation)
 SELECT $1::uuid,$2,$3,observed_visibility_generation FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid`, run, ordinal, digest)
	if err != nil {
		return err
	}
	for i, v := range variants {
		if _, err = tx.Exec(ctx, `INSERT INTO carlina.library_derivative_preparation_refinement_variants(run_id,work_ordinal,variant_ordinal,variant_id,priority,service_level) VALUES($1::uuid,$2,$3,$4::uuid,$5,$6)`, run, ordinal, i, v.ID, v.Priority, v.ServiceLevel); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_shards SET pending=pending+1 WHERE run_id=$1::uuid AND shard=mod($2::bigint,64)`, run, ordinal)
	return err
}

func (repository *Repository) wakeDerivativePreparationRefinement(ctx context.Context, tx pgx.Tx, run, library string, delay time.Duration) error {
	var plan derivativePreparationRefinementPlan
	err := tx.QueryRow(ctx, `SELECT phase,projection_state,observed_visibility_generation,cursor_ordinal,generation,current_job_id::text,plan_version,initial_pass_completed_at FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid FOR UPDATE`, run).Scan(&plan.phase, &plan.projection, &plan.observed, &plan.cursor, &plan.generation, &plan.current, &plan.version, &plan.initialPassCompleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if plan.current.Valid {
		var state string
		if err = tx.QueryRow(ctx, `SELECT state FROM carlina.jobs WHERE job_id=$1::uuid`, plan.current.String).Scan(&state); err != nil {
			return err
		}
		if state == "queued" || state == "waiting" || state == "running" {
			return nil
		}
		if state == "dead" || state == "cancelled" {
			if plan.phase == "capturing" || plan.phase == "preparing" {
				_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET phase=$2,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run, state)
			}
			return err
		}
	}
	if plan.phase == "dead" || plan.phase == "superseded" {
		return nil
	}
	return repository.enqueueDerivativePreparationRefinement(ctx, tx, run, library, plan.generation+1, delay)
}
func (repository *Repository) enqueueDerivativePreparationRefinement(ctx context.Context, tx pgx.Tx, run, library string, generation int64, delay time.Duration) error {
	payload, err := json.Marshal(derivativePreparationRefinementPayload{run, library, generation})
	if err != nil {
		return err
	}
	request := jobs.EnqueueRequest{Queue: "media", Kind: DerivativePreparationRefinementJobKind, Payload: payload, Priority: 100, MaxAttempts: 5, IdempotencyKey: fmt.Sprintf("media.derivative_preparation_refinement:%s:%d", run, generation)}
	if delay > 0 {
		request.AvailableAt = time.Now().UTC().Add(delay)
	}
	queued, err := repository.jobs.EnqueueTx(ctx, tx, request)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET generation=$2,current_job_id=$3::uuid,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run, generation, queued.Job.ID)
	return err
}

// Discover bindings before state, library, asset or plan locks. The private
// ordinal page is revalidated after taking its coordinator lock.
func lockDerivativePreparationPageBindings(ctx context.Context, tx pgx.Tx, p derivativePreparationPayload) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT binding::text FROM (
 SELECT sa.source_binding_id binding FROM carlina.library_derivative_preparation_runs r
 CROSS JOIN LATERAL (SELECT revision_id,asset_id FROM carlina.asset_revisions a WHERE a.library_id=r.library_id AND a.state='ready'
  AND r.cutoff_created_at IS NOT NULL AND (a.created_at,a.revision_id)<=(r.cutoff_created_at,r.cutoff_revision_id)
  AND (r.freeze_cursor_created_at IS NULL OR (a.created_at,a.revision_id)>(r.freeze_cursor_created_at,r.freeze_cursor_revision_id)) ORDER BY a.created_at,a.revision_id LIMIT 250) frontier
 JOIN carlina.source_assets sa ON sa.asset_id=frontier.asset_id WHERE r.run_id=$1::uuid AND r.freeze_closed_at IS NULL
 UNION ALL SELECT w.source_binding_id binding FROM carlina.library_derivative_preparation_work_items w
 JOIN carlina.library_derivative_preparation_runs r ON r.run_id=w.run_id
 WHERE w.run_id=$1::uuid AND w.classification IS NULL AND w.ordinal>COALESCE(r.schedule_cursor_ordinal,-1)
 AND w.ordinal IN (SELECT ordinal FROM carlina.library_derivative_preparation_work_items WHERE run_id=$1::uuid AND classification IS NULL AND ordinal>COALESCE(r.schedule_cursor_ordinal,-1) ORDER BY ordinal LIMIT 50)
 ) bindings WHERE binding IS NOT NULL ORDER BY binding::text`, p.RunID)
	if err != nil {
		return err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	return lockDerivativePreparationBindings(ctx, tx, ids)
}

func decodeDerivativePreparationRefinementPayload(raw json.RawMessage) (derivativePreparationRefinementPayload, error) {
	var p derivativePreparationRefinementPayload
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if dec.Decode(&p) != nil || dec.Decode(&struct{}{}) != io.EOF || !uuidPattern.MatchString(p.RunID) || !uuidPattern.MatchString(p.LibraryID) || p.Generation < 1 {
		return p, ErrDerivativePreparationInvalidInput
	}
	return p, nil
}

type derivativePreparationRefinementItem struct {
	ordinal                                               int64
	asset, revision, blob, sha                            string
	bytes                                                 int64
	sourceWidth, sourceHeight, width, height, orientation int
	focal                                                 int64
	classification                                        sql.NullString
	finalOperation                                        sql.NullString
	initialReady, finalReady                              bool
	outcome                                               string
	observed                                              int64
	finalDigest                                           string
	binding                                               sql.NullString
}

const derivativePreparationRefinementPageSQL = `SELECT w.ordinal,w.asset_id::text,w.revision_id::text,w.source_blob_id::text,w.source_sha256,
 w.source_byte_length,w.source_width,w.source_height,w.width,w.height,w.orientation,w.focal_revision,w.classification,
 i.final_operation_id::text,i.initial_ready,i.final_ready,i.outcome,i.visibility_generation,i.final_plan_digest,w.source_binding_id::text
 FROM carlina.library_derivative_preparation_refinement_items i
 JOIN carlina.library_derivative_preparation_work_items w ON w.run_id=i.run_id AND w.ordinal=i.ordinal
 WHERE i.run_id=$1::uuid AND i.ordinal>$2 AND ($3::boolean OR i.outcome='pending' OR ($4::boolean AND i.outcome='failed')) ORDER BY i.ordinal LIMIT 250`

func loadDerivativePreparationRefinementPage(ctx context.Context, tx pgx.Tx, run string, cursor int64, all, failed bool) ([]derivativePreparationRefinementItem, error) {
	rows, err := tx.Query(ctx, derivativePreparationRefinementPageSQL, run, cursor, all, failed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]derivativePreparationRefinementItem, 0, derivativePreparationRefinementBatch)
	for rows.Next() {
		var i derivativePreparationRefinementItem
		if err = rows.Scan(&i.ordinal, &i.asset, &i.revision, &i.blob, &i.sha, &i.bytes, &i.sourceWidth, &i.sourceHeight, &i.width, &i.height, &i.orientation, &i.focal, &i.classification, &i.finalOperation, &i.initialReady, &i.finalReady, &i.outcome, &i.observed, &i.finalDigest, &i.binding); err != nil {
			return nil, err
		}
		result = append(result, i)
	}
	return result, rows.Err()
}

// ProcessDerivativePreparationRefinement checks at most 250 captured photos,
// admitting at most 50 exact final groups. Publication remains entirely with
// the existing individual/grouped native workers and their current guards.
func (repository *Repository) ProcessDerivativePreparationRefinement(ctx context.Context, job jobs.Job) (jobs.State, error) {
	if job.Kind != DerivativePreparationRefinementJobKind {
		return "", ErrDerivativePreparationInvalidInput
	}
	payload, err := decodeDerivativePreparationRefinementPayload(job.Payload)
	if err != nil {
		return "", err
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer rollback(tx)
	var discovered derivativePreparationRefinementPlan
	var epoch int64
	err = tx.QueryRow(ctx, `SELECT p.phase,p.projection_state,p.observed_visibility_generation,p.cursor_ordinal,p.generation,p.current_job_id::text,p.plan_version,p.initial_pass_completed_at,e.generation
 FROM carlina.library_derivative_preparation_refinement_plans p JOIN carlina.library_derivative_preparation_execution_visibility_epochs e ON e.library_id=p.library_id WHERE p.run_id=$1::uuid AND p.library_id=$2::uuid`, payload.RunID, payload.LibraryID).Scan(&discovered.phase, &discovered.projection, &discovered.observed, &discovered.cursor, &discovered.generation, &discovered.current, &discovered.version, &discovered.initialPassCompleted, &epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"superseded"}`)
	}
	if err != nil {
		return "", err
	}
	all := discovered.projection == "refreshing" || discovered.observed != epoch
	cursor := discovered.cursor
	if discovered.observed != epoch {
		cursor = -1
	}
	items, err := loadDerivativePreparationRefinementPage(ctx, tx, payload.RunID, cursor, all, discovered.phase == "completed_with_issues")
	if err != nil {
		return "", err
	}
	bindings := []string{}
	for _, i := range items {
		if i.binding.Valid {
			bindings = append(bindings, i.binding.String)
		}
	}
	if err = lockDerivativePreparationBindings(ctx, tx, bindings); err != nil {
		return "", err
	}
	state, err := lockDerivativePreparationState(ctx, tx, payload.LibraryID)
	if err != nil {
		return "", err
	}
	run, err := lockDerivativePreparationRun(ctx, tx, derivativePreparationPayload{payload.RunID, payload.LibraryID})
	if err != nil {
		return "", err
	}
	var plan derivativePreparationRefinementPlan
	err = tx.QueryRow(ctx, `SELECT phase,projection_state,observed_visibility_generation,cursor_ordinal,generation,current_job_id::text,plan_version,initial_pass_completed_at FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid FOR UPDATE`, payload.RunID).Scan(&plan.phase, &plan.projection, &plan.observed, &plan.cursor, &plan.generation, &plan.current, &plan.version, &plan.initialPassCompleted)
	if err != nil {
		return "", err
	}
	if state.latest != run.id || plan.generation != payload.Generation || !plan.current.Valid || plan.current.String != job.ID {
		return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"superseded"}`)
	}
	if plan.cursor != discovered.cursor || plan.observed != discovered.observed || plan.phase != discovered.phase || plan.projection != discovered.projection {
		return "", ErrConfigurationConflict
	}
	heartbeat, err := repository.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), json.RawMessage(`{"phase":"derivative_preparation_refinement"}`))
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET coordinator_job_id=$2::uuid,coordinator_lease_token=$3::uuid,coordinator_generation=$4,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id, job.ID, job.LeaseToken, payload.Generation); err != nil {
		return "", err
	}
	live, err := derivativePreparationIntentLive(ctx, tx, run)
	if err != nil {
		return "", err
	}
	if !live || heartbeat.CancelRequestedAt != nil || run.state == "cancelled" || run.state == "cancel_requested" {
		plan.phase = "cancelled"
	}
	executable, err := derivativePreparationScopeExecutable(ctx, tx, run.library, run.scope)
	if err != nil {
		return "", err
	}
	if !executable || run.state == "superseded" {
		return repository.supersedeDerivativePreparationRefinement(ctx, tx, job, run, epoch)
	}
	if run.state == "dead" {
		plan.phase = "dead"
	}
	if plan.phase == "capturing" && run.freezeClosed {
		plan.phase = "preparing"
	}
	// The epoch is optimistic, as in the execution projector: visibility writers
	// never wait for a plan lock. Any concurrent drift hides the aggregate and
	// causes the following bounded pass to restart its observation, not its cohort.
	var currentEpoch int64
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, run.library).Scan(&currentEpoch); err != nil {
		return "", err
	}
	if currentEpoch != epoch {
		return "", ErrConfigurationConflict
	}
	if plan.observed != epoch {
		if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_shards SET initial_ready=0,final_ready=0,pending=0,failed=0,stale=0 WHERE run_id=$1::uuid`, run.id); err != nil {
			return "", err
		}
		plan.observed = epoch
		plan.cursor = -1
		plan.projection = "refreshing"
	}
	admit := plan.phase == "preparing" || plan.phase == "capturing"
	if plan.version == derivativepolicy.SinglePreviewPreparationPlanVersion && !plan.initialPassCompleted.Valid {
		admit = false
	}
	// This is an observed queue admission target shared with recent work;
	// native job/thread/decode limits remain the exact resource bounds.
	var outstanding int
	if admit {
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM carlina.derivative_operations o JOIN carlina.jobs j ON j.job_id=o.job_id
   WHERE o.library_id=$1::uuid AND j.state IN ('queued','waiting','running') AND EXISTS(SELECT 1 FROM carlina.derivatives d WHERE d.operation_id=o.operation_id AND d.service_level='rich_background')`, run.library).Scan(&outstanding); err != nil {
			return "", err
		}
	}
	admitted := 0
	progressed := false
	last := cursor
	for _, item := range items {
		canAdmit := admit && outstanding < 64 && admitted < 50
		initial, final, outcome, operation, wasCreated, e := repository.observeDerivativePreparationRefinementItem(ctx, tx, run, item, canAdmit)
		if e != nil {
			return "", e
		}
		if canAdmit && initial && !final && !item.finalOperation.Valid && item.classification.Valid {
			admitted++
		}
		if wasCreated {
			outstanding++
		}
		if initial != item.initialReady || final != item.finalReady || outcome != item.outcome || operation != "" {
			progressed = true
		}
		// Operation/job locks are acquired above, before touching an item or shard.
		if e = projectDerivativePreparationRefinementItem(ctx, tx, run.id, item, epoch, initial, final, outcome, operation); e != nil {
			return "", e
		}
		last = item.ordinal
	}
	if len(items) < derivativePreparationRefinementBatch {
		plan.cursor = -1
		plan.projection = "clean"
	} else {
		plan.cursor = last
	}
	if err = tx.QueryRow(ctx, `SELECT generation FROM carlina.library_derivative_preparation_execution_visibility_epochs WHERE library_id=$1::uuid`, run.library).Scan(&currentEpoch); err != nil {
		return "", err
	}
	if currentEpoch != epoch {
		return "", ErrConfigurationConflict
	}
	var total, pending, issues, initialReady int64
	if err = tx.QueryRow(ctx, `SELECT r.frozen_count,COALESCE(sum(s.pending),0),COALESCE(sum(s.failed+s.stale),0),COALESCE(sum(s.initial_ready),0) FROM carlina.library_derivative_preparation_runs r LEFT JOIN carlina.library_derivative_preparation_refinement_shards s ON s.run_id=r.run_id WHERE r.run_id=$1::uuid GROUP BY r.run_id`, run.id).Scan(&total, &pending, &issues, &initialReady); err != nil {
		return "", err
	}
	// Initial completion is witnessed once, after the entire captured cohort has
	// current, clean readiness. Final-missing photos remain pending, so pending=0
	// cannot be used as the initial barrier. Admission starts on the next pass.
	if plan.version == derivativepolicy.SinglePreviewPreparationPlanVersion && !plan.initialPassCompleted.Valid &&
		plan.phase == "preparing" && plan.projection == "clean" && run.freezeClosed && run.state == "completed" && initialReady+issues == total {
		plan.initialPassCompleted = sql.NullTime{Time: time.Now().UTC(), Valid: true}
		progressed = true
	}
	if plan.projection == "clean" && run.freezeClosed && run.state == "completed" && pending == 0 && (plan.phase == "preparing" || plan.phase == "completed_with_issues" || plan.phase == "completed") {
		plan.phase = "completed"
		if issues > 0 {
			plan.phase = "completed_with_issues"
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET phase=$2,projection_state=$3,observed_visibility_generation=$4,cursor_ordinal=$5,initial_pass_completed_at=$6,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id, plan.phase, plan.projection, epoch, plan.cursor, plan.initialPassCompleted); err != nil {
		return "", err
	}
	needsNext := plan.projection == "refreshing" || plan.phase == "preparing" || plan.phase == "capturing"
	if needsNext {
		delay := time.Duration(0)
		// Progressing metadata/frontier pages run immediately. Only waiting cycles
		// pay the short delay, so a large frozen cohort does not accrue page sleeps.
		if len(items) < derivativePreparationRefinementBatch && !progressed {
			delay = 2 * time.Second
		}
		if err = repository.enqueueDerivativePreparationRefinement(ctx, tx, run.id, run.library, plan.generation+1, delay); err != nil {
			return "", err
		}
	}
	return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"observed"}`)
}

func (repository *Repository) supersedeDerivativePreparationRefinement(ctx context.Context, tx pgx.Tx, job jobs.Job, run derivativePreparationRunRow, epoch int64) (jobs.State, error) {
	if _, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_shards SET initial_ready=0,final_ready=0,pending=0,failed=0,stale=CASE WHEN shard=0 THEN (SELECT frozen_count FROM carlina.library_derivative_preparation_runs WHERE run_id=$1::uuid) ELSE 0 END WHERE run_id=$1::uuid`, run.id); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET phase='superseded',projection_state='clean',observed_visibility_generation=$2,cursor_ordinal=-1,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run.id, epoch); err != nil {
		return "", err
	}
	return repository.completeDerivativePreparationJob(ctx, tx, job, `{"status":"superseded"}`)
}

func (repository *Repository) observeDerivativePreparationRefinementItem(ctx context.Context, tx pgx.Tx, run derivativePreparationRunRow, item derivativePreparationRefinementItem, admit bool) (bool, bool, string, string, bool, error) {
	var safe bool
	err := tx.QueryRow(ctx, `SELECT COALESCE(asset.state='active' AND asset.current_revision_id=w.revision_id AND revision.state='ready'
 AND current_revision_blob.state='available' AND current_revision_blob.blob_id=w.source_blob_id AND current_revision_blob.store_id=w.source_store_id AND revision.sha256=w.source_sha256
 AND asset.focal_revision=w.focal_revision AND asset.source_attachment_generation=w.source_attachment_generation
 AND sa.source_binding_id IS NOT DISTINCT FROM w.source_binding_id AND sb.authority_revision IS NOT DISTINCT FROM w.source_binding_authority_revision
 AND sb.selection_generation IS NOT DISTINCT FROM w.source_selection_generation AND sp.definition_digest IS NOT DISTINCT FROM w.source_selection_digest
 AND `+access.CurrentAssetSourceVisibilitySQL+`,false)
 FROM carlina.library_derivative_preparation_work_items w
 LEFT JOIN carlina.assets asset ON asset.asset_id=w.asset_id AND asset.library_id=w.library_id
 LEFT JOIN carlina.asset_revisions revision ON revision.revision_id=w.revision_id AND revision.library_id=w.library_id
 LEFT JOIN carlina.blobs current_revision_blob ON current_revision_blob.blob_id=revision.blob_id AND current_revision_blob.library_id=w.library_id
 LEFT JOIN carlina.source_assets sa ON sa.asset_id=w.asset_id AND sa.library_id=w.library_id
 LEFT JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=w.library_id
 LEFT JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id
 WHERE w.run_id=$1::uuid AND w.ordinal=$2`, run.id, item.ordinal).Scan(&safe)
	if err != nil {
		return false, false, "", "", false, err
	}
	if !safe || item.classification.String == "stale" || item.classification.String == "ineligible" {
		return false, false, "stale", "", false, nil
	}
	initial, err := repository.loadDerivativePreparationVariants(ctx, tx, run.id, item.ordinal, run.scope.PolicyID)
	if err != nil {
		return false, false, "", "", false, err
	}
	ready, err := derivativePreparationOutputsReady(ctx, tx, item.revision, item.focal, run.scope, initial)
	if err != nil {
		return false, false, "", "", false, err
	}
	if !ready {
		failed, e := derivativePreparationMissingTerminal(ctx, tx, item, run.scope, initial)
		if e != nil {
			return false, false, "", "", false, e
		}
		if failed {
			return false, false, "failed", "", false, nil
		}
		return false, false, "pending", "", false, nil
	}
	final, err := loadDerivativePreparationFinalVariants(ctx, tx, run.id, item.ordinal, run.scope.PolicyID)
	if err != nil {
		return false, false, "", "", false, err
	}
	digest, err := canonicalDerivativeOperationDigest(final)
	if err != nil || digest != item.finalDigest {
		return false, false, "", "", false, ErrConfigurationConflict
	}
	ready, err = derivativePreparationOutputsReady(ctx, tx, item.revision, item.focal, run.scope, final)
	if err != nil {
		return false, false, "", "", false, err
	}
	if ready {
		return true, true, "ready", "", false, nil
	}
	if item.finalOperation.Valid {
		var state string
		if err = tx.QueryRow(ctx, `SELECT j.state FROM carlina.derivative_operations o JOIN carlina.jobs j ON j.job_id=o.job_id WHERE o.operation_id=$1::uuid FOR SHARE OF o,j`, item.finalOperation.String).Scan(&state); err != nil {
			return false, false, "", "", false, err
		}
		if state == "dead" || state == "cancelled" || state == "succeeded" {
			return true, false, "failed", "", false, nil
		}
		return true, false, "pending", "", false, nil
	}
	if !admit || !item.classification.Valid {
		return true, false, "pending", "", false, nil
	}
	target := InspectionTarget{RevisionID: item.revision, AssetID: item.asset, LibraryID: run.library, BlobID: item.blob, SHA256: item.sha, Bytes: item.bytes, SourceWidth: item.sourceWidth, SourceHeight: item.sourceHeight, Width: item.width, Height: item.height, Orientation: item.orientation}
	scheduled, err := repository.scheduleAutomaticDerivativeOperation(ctx, tx, target, run.scope, final)
	if err != nil {
		return false, false, "", "", false, err
	}
	if scheduled.OperationID == "" {
		failed, e := derivativePreparationMissingTerminal(ctx, tx, item, run.scope, final)
		if e != nil {
			return false, false, "", "", false, e
		}
		if failed {
			return true, false, "failed", "", false, nil
		}
	}
	return true, false, "pending", scheduled.OperationID, scheduled.Created, nil
}

func derivativePreparationMissingTerminal(ctx context.Context, tx pgx.Tx, item derivativePreparationRefinementItem, scope derivativePolicyScope, variants []derivativeVariant) (bool, error) {
	ids := make([]string, 0, len(variants))
	for _, v := range variants {
		ids = append(ids, v.ID)
	}
	var failed bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM unnest($1::uuid[]) v(variant_id)
 WHERE NOT EXISTS(SELECT 1 FROM carlina.derivatives d JOIN carlina.blobs b ON b.blob_id=d.blob_id AND b.library_id=d.library_id
  WHERE d.revision_id=$2::uuid AND d.variant_id=v.variant_id AND d.source_focal_revision=$3 AND d.derivative_policy_binding_id=$4::uuid AND d.derivative_policy_binding_generation=$5 AND b.state='available')
 AND (SELECT COALESCE(direct_job.state,operation_job.state) IN ('succeeded','dead','cancelled') FROM carlina.derivatives d
  LEFT JOIN carlina.jobs direct_job ON direct_job.job_id=d.job_id
  LEFT JOIN carlina.derivative_operations operation ON operation.operation_id=d.operation_id
  LEFT JOIN carlina.jobs operation_job ON operation_job.job_id=operation.job_id
  WHERE d.revision_id=$2::uuid AND d.variant_id=v.variant_id AND d.source_focal_revision=$3 AND d.derivative_policy_binding_id=$4::uuid AND d.derivative_policy_binding_generation=$5 ORDER BY d.generation DESC LIMIT 1))`, ids, item.revision, item.focal, scope.BindingID, scope.Generation).Scan(&failed)
	return failed, err
}
func loadDerivativePreparationFinalVariants(ctx context.Context, tx pgx.Tx, run string, ordinal int64, policy string) ([]derivativeVariant, error) {
	rows, err := tx.Query(ctx, `SELECT v.variant_id::text,p.priority,r.recipe_key,f.format_key,p.service_level,p.variant_ordinal,v.generator_contract
 FROM carlina.library_derivative_preparation_refinement_variants p JOIN carlina.derivative_variants v ON v.variant_id=p.variant_id AND v.policy_id=$3::uuid
 JOIN carlina.derivative_recipes r ON r.recipe_id=v.recipe_id AND r.policy_id=v.policy_id JOIN carlina.derivative_formats f ON f.format_id=v.format_id AND f.policy_id=v.policy_id WHERE p.run_id=$1::uuid AND p.work_ordinal=$2 ORDER BY p.variant_ordinal`, run, ordinal, policy)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []derivativeVariant{}
	for rows.Next() {
		var v derivativeVariant
		if err = rows.Scan(&v.ID, &v.Priority, &v.RecipeKey, &v.FormatKey, &v.ServiceLevel, &v.Ordinal, &v.GeneratorContract); err != nil {
			return nil, err
		}
		result = append(result, v)
	}
	return result, rows.Err()
}
func projectDerivativePreparationRefinementItem(ctx context.Context, tx pgx.Tx, run string, item derivativePreparationRefinementItem, epoch int64, initial, final bool, outcome, operation string) error {
	boolInt := func(v bool) int64 {
		if v {
			return 1
		}
		return 0
	}
	values := func(i, f bool, o string) [5]int64 {
		var v [5]int64
		v[0] = boolInt(i)
		v[1] = boolInt(f)
		switch o {
		case "pending":
			v[2] = 1
		case "failed":
			v[3] = 1
		case "stale":
			v[4] = 1
		}
		return v
	}
	next := values(initial, final, outcome)
	if item.observed == epoch {
		prior := values(item.initialReady, item.finalReady, item.outcome)
		for i := range next {
			next[i] -= prior[i]
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_items SET initial_ready=$3,final_ready=$4,outcome=$5,visibility_generation=$6,final_operation_id=COALESCE(final_operation_id,$7::uuid) WHERE run_id=$1::uuid AND ordinal=$2`, run, item.ordinal, initial, final, outcome, epoch, nullableUUID(operation)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_shards SET initial_ready=initial_ready+$3,final_ready=final_ready+$4,pending=pending+$5,failed=failed+$6,stale=stale+$7 WHERE run_id=$1::uuid AND shard=mod($2::bigint,64)`, run, item.ordinal, next[0], next[1], next[2], next[3], next[4])
	return err
}

func (repository *Repository) FailDerivativePreparationRefinement(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	payload, err := decodeDerivativePreparationRefinementPayload(job.Payload)
	if err != nil {
		return repository.jobs.Fail(ctx, job.CurrentLease(), jobs.Failure{Code: "derivative_preparation_refinement.invalid_payload", Message: "invalid finite preparation payload", Retryable: false})
	}
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return jobs.Job{}, err
	}
	defer rollback(tx)
	if _, err = lockDerivativePreparationState(ctx, tx, payload.LibraryID); err != nil {
		return jobs.Job{}, err
	}
	var current sql.NullString
	var generation int64
	err = tx.QueryRow(ctx, `SELECT current_job_id::text,generation FROM carlina.library_derivative_preparation_refinement_plans WHERE run_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, payload.RunID, payload.LibraryID).Scan(&current, &generation)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, err
	}
	linked := err == nil && current.Valid && current.String == job.ID && generation == payload.Generation
	failed, err := repository.jobs.FailTx(ctx, tx, job.CurrentLease(), failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if linked && (failed.State == jobs.StateDead || failed.State == jobs.StateCancelled) {
		phase := "dead"
		if failed.State == jobs.StateCancelled {
			phase = "cancelled"
		}
		if _, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET phase=$2,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, payload.RunID, phase); err != nil {
			return jobs.Job{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, err
	}
	return failed, nil
}

// ReconcileDerivativePreparationRefinement is optional on the existing minute
// loop. It performs one fair, bounded library pass, coalesces live jobs, and
// never replaces an exhausted coordinator with an endless new admission job.
func (repository *Repository) ReconcileDerivativePreparationRefinement(ctx context.Context, limit int) error {
	if limit < 1 || limit > 256 {
		return ErrDerivativePreparationInvalidInput
	}
	repository.derivativePreparationRefinementReconcileMu.Lock()
	defer repository.derivativePreparationRefinementReconcileMu.Unlock()
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	rows, err := tx.Query(ctx, `SELECT p.run_id::text,p.library_id::text FROM carlina.library_derivative_preparation_refinement_plans p
 JOIN carlina.library_derivative_preparation_states h ON h.latest_run_id=p.run_id
 JOIN carlina.library_derivative_preparation_execution_visibility_epochs e ON e.library_id=p.library_id
 WHERE p.phase IN ('capturing','preparing','completed_with_issues') OR (p.phase IN ('completed','cancelled') AND (p.projection_state='refreshing' OR p.observed_visibility_generation<>e.generation))
 ORDER BY CASE WHEN $1='' OR p.library_id::text>$1 THEN 0 ELSE 1 END,p.library_id LIMIT $2`, repository.derivativePreparationRefinementReconcileCursor, limit)
	if err != nil {
		return err
	}
	type identity struct{ run, library string }
	ids := []identity{}
	for rows.Next() {
		var id identity
		if err = rows.Scan(&id.run, &id.library); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	nextCursor := ""
	if len(ids) > 0 {
		nextCursor = ids[len(ids)-1].library
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].library < ids[j].library })
	for _, id := range ids {
		if _, err = lockDerivativePreparationState(ctx, tx, id.library); err != nil {
			return err
		}
		if err = repository.wakeDerivativePreparationRefinement(ctx, tx, id.run, id.library, 0); err != nil {
			return err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	if len(ids) > 0 {
		repository.derivativePreparationRefinementReconcileCursor = nextCursor
	}
	return nil
}

// Controls affect a plan even after base scheduling completed. They leave the
// sealed base run and its cleared current_run_id untouched in that case.
func (repository *Repository) controlDerivativePreparationRefinement(ctx context.Context, tx pgx.Tx, state derivativePreparationState, action, library string) (string, bool, error) {
	var run, phase, baseState string
	var generation int64
	err := tx.QueryRow(ctx, `SELECT p.run_id::text,p.phase,p.generation,r.state FROM carlina.library_derivative_preparation_refinement_plans p JOIN carlina.library_derivative_preparation_runs r ON r.run_id=p.run_id WHERE p.run_id=$1::uuid AND p.library_id=$2::uuid FOR UPDATE OF p`, nullableUUID(state.latest), library).Scan(&run, &phase, &generation, &baseState)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if action == "start" {
		if phase == "capturing" || phase == "preparing" || phase == "dead" {
			return "", false, ErrDerivativePreparationNoRun
		}
		return "", false, nil
	}
	if action == "cancel" {
		if phase != "capturing" && phase != "preparing" && phase != "dead" {
			return "", false, ErrDerivativePreparationNoRun
		}
		_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET phase='cancelled',updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run)
		return run, baseState == "completed", err
	}
	if action == "retry" && phase == "dead" {
		phase = "preparing"
		if baseState != "completed" {
			phase = "capturing"
		}
		_, err = tx.Exec(ctx, `UPDATE carlina.library_derivative_preparation_refinement_plans SET phase=$2,updated_at=clock_timestamp() WHERE run_id=$1::uuid`, run, phase)
		if err != nil {
			return "", false, err
		}
		if err = repository.enqueueDerivativePreparationRefinement(ctx, tx, run, library, generation+1, 0); err != nil {
			return "", false, err
		}
		return run, baseState == "completed", nil
	}
	return "", false, nil
}
