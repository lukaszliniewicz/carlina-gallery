package sourcemutation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
	"github.com/lukaszliniewicz/carlina-gallery/internal/photos"
)

// NextcloudMutationRequest is source-private worker input. Its fields are
// deliberately not JSON-tagged and no HTTP package imports this type.
type NextcloudMutationRequest struct {
	MutationID, SourceBindingID, SourceGrantID, ConnectorID, CredentialID, TrashHref string
	SourceObjectID, FileID, Path, Name, ETag, MediaType, Permissions, ActorUserID    string
	ModifiedAt                                                                       *time.Time
	Bytes                                                                            int64
	Operation                                                                        Operation
	Reconcile                                                                        bool
	// Disconnected is true when nobody can ask Nextcloud about the request any
	// more, because the account has been disconnected or its user disabled.
	Disconnected bool
	// Settled is true once the request is too old to still take effect.
	Settled bool
}

// NextcloudMutationEvidence is only persisted in private migration-45 tables.
// A successful trash yields the exact Trashbin href; restore yields the exact
// requalified source href. Neither may be logged or returned to a caller.
// NotApplied means that the file is still unchanged where it was.
type NextcloudMutationEvidence struct {
	RemoteFileID, PrivateHref, ObservedPath, ObservedName, ObservedETag, ObservedMediaType string
	ObservedBytes                                                                          int64
	NotApplied                                                                             bool
	ObservedModifiedAt                                                                     *time.Time
	ObservedPermissions                                                                    string
}

// NextcloudMutationPublication belongs to what Nextcloud answered. Publish has
// to be the first statement of the transaction that stores it, and fails when
// another server has been saved in the meantime. Package source implements it.
type NextcloudMutationPublication interface {
	Publish(context.Context, pgx.Tx) error
}

// NextcloudMutationExecution is what a request did, which is only stored
// together with its publication.
type NextcloudMutationExecution struct {
	Evidence    NextcloudMutationEvidence
	Publication NextcloudMutationPublication
	// InPlace belongs to ErrNoRemoteTrace for a trash: the file is where it was,
	// but somebody has changed it since.
	InPlace bool
}

var (
	ErrRemoteTruthUncertain = errors.New("nextcloud mutation remote truth is uncertain")

	// ErrRefused means that Nextcloud answered the request with a refusal, so
	// nothing has happened and nothing will.
	ErrRefused = errors.New("nextcloud refused the mutation")

	// ErrNoTrash means that Nextcloud has no trash at the moment, so that the file
	// would have been deleted for good. Nothing was sent.
	ErrNoTrash = errors.New("nextcloud has no trash at the moment")

	// ErrBusy is a refusal that may be over in a moment: the file is locked, or
	// there were too many requests.
	ErrBusy = errors.New("nextcloud refused the mutation for now")

	// ErrNoRemoteTrace means that Nextcloud answers and shows the file neither
	// where the request would have put it nor unchanged where it was. Asking
	// again would not tell more.
	ErrNoRemoteTrace = errors.New("nextcloud shows no trace of the mutation")
)

// NextcloudMutationAdapter is implemented by source.Coordinator. It owns
// credential loading and the DAV concurrency slots; the mutation package only
// owns durable command/lifecycle authority.
type NextcloudMutationAdapter interface {
	// PreflightAndExecuteNextcloudMutation retains one credential and remote
	// slot across the no-effect preflight, durable marker callback and DAV write.
	// The callback is invoked exactly once immediately before DELETE/MOVE.
	PreflightAndExecuteNextcloudMutation(context.Context, NextcloudMutationRequest, func(context.Context) error) (NextcloudMutationExecution, error)
	// LookForNextcloudMutation only looks for the effect of an earlier request.
	LookForNextcloudMutation(context.Context, NextcloudMutationRequest) (NextcloudMutationExecution, error)
	PlanRestoredMaterialization(context.Context, pgx.Tx, NextcloudMutationRequest, NextcloudMutationEvidence) error
}

// Processor separates worker-only remote execution from Repository's browser
// service. The managed-original path remains entirely local to Repository.
type Processor struct {
	repository *Repository
	adapter    NextcloudMutationAdapter
	// Folders is nil if the gallery changes no folders on this server.
	Folders Folders
	// ErrorOutput is told why a photo did not go into the trash or come back,
	// unless it is nil. It gets no names, paths or addresses.
	ErrorOutput io.Writer
}

func NewProcessor(repository *Repository, adapter NextcloudMutationAdapter) (*Processor, error) {
	if repository == nil || adapter == nil {
		return nil, fmt.Errorf("source mutation processor requires repository and nextcloud adapter")
	}
	return &Processor{repository: repository, adapter: adapter}, nil
}

func (p *Processor) ProcessSourceMutation(ctx context.Context, job jobs.Job) error {
	cause, err := p.process(ctx, job)
	if !errors.Is(err, cause) {
		cause = errors.Join(cause, err)
	}
	if cause != nil && p.ErrorOutput != nil {
		fmt.Fprintf(p.ErrorOutput, "moving a photo into the trash or back did not work, job %s: %s\n", job.ID, observability.Cause(cause)) //nolint:errcheck
	}
	return err
}

// process also returns what Nextcloud, or the way to it, had to say. That can be
// the reason for a new attempt, and is then not an error of the job.
func (p *Processor) process(ctx context.Context, job jobs.Job) (cause, err error) {
	id, ok := mutationIDFromJob(job)
	if !ok {
		return nil, ErrInvalidPayload
	}
	payload, err := decodePayload(job.Payload)
	if err != nil || payload.MutationID != id {
		return nil, ErrInvalidPayload
	}
	kind, err := p.targetKind(ctx, id)
	if err != nil {
		return nil, err
	}
	if kind == "managed_original" {
		return nil, p.repository.ProcessSourceMutation(ctx, job)
	}
	if kind == localFolder {
		return p.moveFile(ctx, job, id)
	}
	if kind != "nextcloud_dav" {
		return nil, ErrInvalidPayload
	}
	req, reconcile, err := p.beginNextcloudRequest(ctx, job, id, payload.ExecutionGeneration)
	if err != nil {
		return nil, err
	}
	if reconcile && req.Disconnected {
		err = p.giveUpNextcloudMutation(ctx, job, id, NextcloudMutationExecution{})
		if errors.Is(err, ErrRemoteTruthUncertain) {
			return err, p.deferNextcloudReconciliation(ctx, job, id)
		}
		return nil, err
	}
	var execution NextcloudMutationExecution
	started := reconcile
	if reconcile {
		execution, err = p.adapter.LookForNextcloudMutation(ctx, req)
	} else {
		// Keep credential and DAV slot alive across preflight and marker: an
		// ordinary re-open failure cannot manufacture a possibly-sent state.
		execution, err = p.adapter.PreflightAndExecuteNextcloudMutation(ctx, req, func(markerCtx context.Context) error {
			if markerErr := p.markNextcloudRequestStarted(markerCtx, job, id, payload.ExecutionGeneration); markerErr != nil {
				return markerErr
			}
			started = true
			return nil
		})
	}
	cause = err
	switch {
	case errors.Is(err, ErrRefused):
		err = p.takeBackNextcloudRequest(ctx, job, id, execution.Publication,
			jobs.Failure{Code: "source.refused", Message: "nextcloud refused the request"})
	case errors.Is(err, ErrNoTrash):
		err = p.takeBackNextcloudRequest(ctx, job, id, execution.Publication,
			jobs.Failure{Code: "source.no_trash", Message: "nextcloud has no trash at the moment"})
	case errors.Is(err, ErrBusy):
		err = p.takeBackNextcloudRequest(ctx, job, id, execution.Publication,
			jobs.Failure{Code: "source.busy", Message: "nextcloud refused the request for now", Retryable: true})
	case !req.Settled && (execution.Evidence.NotApplied || errors.Is(err, ErrNoRemoteTrace)):
		// The request may still take effect.
		err = ErrRemoteTruthUncertain
	case errors.Is(err, ErrNoRemoteTrace):
		err = p.giveUpNextcloudMutation(ctx, job, id, execution)
	case err == nil:
		err = p.completeNextcloudMutation(ctx, job, id, req, execution)
	}
	// Nextcloud can also be switched off or move before its answer is stored.
	// Then a later look has to find out what happened.
	if started && errors.Is(err, ErrRemoteTruthUncertain) {
		return cmp.Or(cause, err), p.deferNextcloudReconciliation(ctx, job, id)
	}
	return cause, err
}

func (p *Processor) targetKind(ctx context.Context, id string) (string, error) {
	var kind string
	err := p.repository.pool.QueryRow(ctx, `SELECT target_kind FROM carlina.source_mutation_intents WHERE mutation_id=$1::uuid`, id).Scan(&kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return kind, err
}

func (p *Processor) beginNextcloudRequest(ctx context.Context, job jobs.Job, id string, generation int64) (NextcloudMutationRequest, bool, error) {
	var reconcile bool
	request, err := database.Retry(ctx, func() (request NextcloudMutationRequest, err error) {
		request, reconcile, err = p.beginNextcloudRequestOnce(ctx, job, id, generation)
		return request, err
	})
	return request, reconcile, err
}

func (p *Processor) beginNextcloudRequestOnce(ctx context.Context, job jobs.Job, id string, generation int64) (NextcloudMutationRequest, bool, error) {
	tx, err := p.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return NextcloudMutationRequest{}, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var req NextcloudMutationRequest
	var state string
	var expected int64
	err = tx.QueryRow(ctx, `
		SELECT i.operation,i.execution_generation,i.created_by_user_id::text,t.source_binding_id::text,t.source_grant_id::text,t.connector_account_id::text,t.credential_id::text,t.source_object_id::text,t.file_id,t.source_path,t.source_name,t.source_etag,t.source_media_type,t.source_byte_length,t.source_modified_at,t.source_permissions,s.state,COALESCE(prior_evidence.private_href,''),
		       account.state='revoked',
		       COALESCE(s.request_started_at<=clock_timestamp()-interval '10 minutes',FALSE)
		FROM carlina.source_mutation_intents i JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=i.mutation_id JOIN carlina.nextcloud_mutation_remote_states s ON s.mutation_id=i.mutation_id
		LEFT JOIN carlina.nextcloud_mutation_remote_evidence prior_evidence ON prior_evidence.mutation_id=t.restore_from_mutation_id AND prior_evidence.evidence_kind='trashbin_verified'
		JOIN carlina.connector_accounts account ON account.connector_account_id=t.connector_account_id
		JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id
		WHERE i.mutation_id=$1::uuid AND i.target_kind='nextcloud_dav' AND a.lifecycle_mutation_id=i.mutation_id AND a.lifecycle_generation=i.execution_generation AND a.state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END
		FOR UPDATE OF i,t,s,a`, id).Scan(&req.Operation, &expected, &req.ActorUserID, &req.SourceBindingID, &req.SourceGrantID, &req.ConnectorID, &req.CredentialID, &req.SourceObjectID, &req.FileID, &req.Path, &req.Name, &req.ETag, &req.MediaType, &req.Bytes, &req.ModifiedAt, &req.Permissions, &state, &req.TrashHref, &req.Disconnected, &req.Settled)
	if errors.Is(err, pgx.ErrNoRows) {
		return NextcloudMutationRequest{}, false, ErrGeneration
	}
	if err != nil {
		return NextcloudMutationRequest{}, false, err
	}
	if expected != generation {
		return NextcloudMutationRequest{}, false, ErrInvalidPayload
	}
	req.MutationID = id
	if state == "not_sent" {
		if err = tx.Commit(ctx); err != nil {
			return NextcloudMutationRequest{}, false, err
		}
		return req, false, nil
	}
	if state == "request_started" || state == "reconcile_required" {
		req.Reconcile = true
		if err = tx.Commit(ctx); err != nil {
			return NextcloudMutationRequest{}, false, err
		}
		return req, true, nil
	}
	if state == "verified" {
		return NextcloudMutationRequest{}, false, ErrGeneration
	}
	return NextcloudMutationRequest{}, false, ErrGeneration
}

// markNextcloudRequestStarted is intentionally separate from the no-effect
// remote preflight. It is the final durable fence before an adapter can issue
// DELETE or MOVE. HeartbeatTx both proves the worker still owns a live lease
// and detects a cancellation request without exposing jobs internals here.
func (p *Processor) markNextcloudRequestStarted(ctx context.Context, job jobs.Job, id string, generation int64) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, p.markNextcloudRequestStartedOnce(ctx, job, id, generation)
	})
	return err
}

func (p *Processor) markNextcloudRequestStartedOnce(ctx context.Context, job jobs.Job, id string, generation int64) error {
	tx, err := p.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Take the binding first, matching the source/revocation canonical order.
	// The immutable target gives us this narrow lock address without exposing it
	// outside the worker boundary; the comprehensive query below revalidates it.
	var bindingID string
	if err = tx.QueryRow(ctx, `SELECT source_binding_id::text FROM carlina.nextcloud_mutation_targets WHERE mutation_id=$1::uuid`, id).Scan(&bindingID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, bindingID); err != nil {
		return err
	}
	// Lock every mutable witness in the documented order before the final
	// predicate. The predicate below is intentionally retained as one exact
	// comparison, but cannot now acquire these locks in a planner-dependent
	// order because each row family is already locked here.
	if err = lockNextcloudMarkerWitnesses(ctx, tx, id); err != nil {
		return err
	}
	// This is deliberately a real lock fence, not an EXISTS snapshot. Every
	// mutable authority row is held through the marker commit so concurrent
	// revocation wins before DELETE or MOVE capability is spent.
	var expected int64
	var state string
	err = tx.QueryRow(ctx, `
		SELECT i.execution_generation,rs.state
		FROM carlina.source_mutation_intents i
		JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=i.mutation_id
		JOIN carlina.nextcloud_mutation_remote_states rs ON rs.mutation_id=i.mutation_id
		JOIN carlina.assets a ON a.asset_id=i.asset_id AND a.library_id=i.library_id
		JOIN carlina.source_assets sa ON sa.asset_id=i.asset_id AND sa.library_id=i.library_id AND sa.source_object_id=t.source_object_id AND sa.source_binding_id=t.source_binding_id AND sa.source_grant_id=t.source_grant_id AND sa.connector_account_id=t.connector_account_id
		JOIN carlina.source_objects so ON so.source_object_id=sa.source_object_id AND so.source_binding_id=sa.source_binding_id AND so.library_id=sa.library_id
		JOIN carlina.source_bindings sb ON sb.source_binding_id=sa.source_binding_id AND sb.library_id=sa.library_id AND sb.kind='nextcloud_dav'
		JOIN carlina.source_grants sg ON sg.source_grant_id=sa.source_grant_id AND sg.connector_account_id=sa.connector_account_id AND sg.library_id=sa.library_id
		JOIN carlina.source_selection_policies sp ON sp.policy_id=sb.active_policy_id AND sp.source_binding_id=sb.source_binding_id
		JOIN carlina.source_selection_decisions sd ON sd.source_object_id=so.source_object_id AND sd.policy_id=sp.policy_id AND sd.source_binding_id=sb.source_binding_id
		JOIN carlina.connector_accounts ca ON ca.connector_account_id=sa.connector_account_id
		JOIN carlina.connector_credentials credential ON credential.credential_id=t.credential_id AND credential.connector_account_id=ca.connector_account_id AND credential.secret_kind='app_password'
		JOIN carlina.users owner_user ON owner_user.user_id=ca.user_id
		JOIN carlina.library_memberships owner_membership ON owner_membership.library_id=sa.library_id AND owner_membership.user_id=ca.user_id
		JOIN carlina.sessions actor_session ON actor_session.session_id=i.created_by_session_id AND actor_session.user_id=i.created_by_user_id
		JOIN carlina.users actor_user ON actor_user.user_id=actor_session.user_id
		JOIN carlina.library_memberships actor_membership ON actor_membership.library_id=sa.library_id AND actor_membership.user_id=actor_user.user_id
		WHERE i.mutation_id=$1::uuid AND i.target_kind='nextcloud_dav'
		  AND a.lifecycle_mutation_id=i.mutation_id AND a.lifecycle_generation=i.execution_generation AND a.current_revision_id=i.observed_revision_id AND a.source_attachment_generation=t.source_attachment_generation
		  AND a.state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END
		  AND so.identity_kind='fileid' AND so.external_id='fileid:'||t.file_id AND so.path=t.source_path AND so.name=t.source_name AND so.etag=t.source_etag AND so.content_length=t.source_byte_length AND so.media_type=t.source_media_type AND so.modified_at IS NOT DISTINCT FROM t.source_modified_at AND so.permissions=t.source_permissions AND so.mutation_id=i.mutation_id AND so.mutation_generation=i.execution_generation AND so.mutation_state=CASE i.operation WHEN 'trash' THEN 'trash_pending' ELSE 'restore_pending' END
		  AND sb.state='active' AND sb.authority_revision=t.binding_authority_revision AND sg.state='active' AND sg.grant_revision=t.grant_revision
		  AND sb.active_policy_id=t.selection_policy_id AND sb.selection_generation=t.selection_generation AND sp.definition_digest=t.selection_digest AND sd.action='include'
		  AND ca.state='active' AND coalesce(ca.capabilities #>> '{files,undelete}','false')='true' AND credential.state IN ('active','superseded')
		  AND EXISTS(SELECT 1 FROM carlina.nextcloud_mutation_credential_holds h WHERE h.mutation_id=i.mutation_id AND h.credential_id=credential.credential_id AND h.released_at IS NULL)
		  AND owner_user.state='active' AND owner_membership.state='active' AND owner_membership.role IN ('owner','manager','contributor')
		  AND actor_session.revoked_at IS NULL AND actor_session.auth_revision=actor_user.auth_revision AND actor_session.idle_expires_at>clock_timestamp() AND actor_session.absolute_expires_at>clock_timestamp() AND actor_user.state='active' AND actor_membership.state='active' AND actor_membership.role IN ('owner','manager','contributor')
		`, id).Scan(&expected, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrGeneration
	}
	if err != nil {
		return err
	}
	if expected != generation || state != "not_sent" {
		return ErrGeneration
	}
	// Domain/source authority is locked first. Only then take the durable job
	// lease, matching failure/reaper's asset-before-job order.
	if _, err = p.repository.jobs.HeartbeatTx(ctx, tx, job.CurrentLease(), nil); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='request_started',request_started_at=clock_timestamp(),request_started_job_id=$2::uuid,request_started_attempt=$3,request_started_lease_token=$4::uuid,generation=generation+1,updated_at=clock_timestamp() WHERE mutation_id=$1::uuid AND state='not_sent'`, id, job.ID, job.AttemptCount, job.LeaseToken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return tx.Commit(ctx)
}

func (p *Processor) deferNextcloudReconciliation(ctx context.Context, job jobs.Job, id string) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, p.deferNextcloudReconciliationOnce(ctx, job, id)
	})
	return err
}

func (p *Processor) deferNextcloudReconciliationOnce(ctx context.Context, job jobs.Job, id string) error {
	tx, err := p.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// Keep the same domain -> lease -> remote-state order as expiry recovery.
	// In particular, do not take remote state before DeferTx's job lease lock:
	// a lost-response worker and an expired reaper then cannot form a
	// remote-state -> job versus job -> remote-state cycle.
	if err = lockNextcloudTerminalBinding(ctx, tx, id); err != nil {
		return err
	}
	if err = lockNextcloudTerminalSourceObject(ctx, tx, id); err != nil {
		return err
	}
	i, a, err := lockExecution(ctx, tx, id)
	if err != nil {
		return err
	}
	if i.generation != a.generation || a.mutationID != id || !pendingFor(i.operation, a.state) {
		return ErrGeneration
	}
	if _, err = p.repository.jobs.DeferTx(ctx, tx, job.CurrentLease(), jobs.Failure{Code: "source.remote_reconcile_required", Message: "source mutation remote truth requires reconciliation", Retryable: true}); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='reconcile_required',reconcile_required_at=clock_timestamp(),updated_at=clock_timestamp(),generation=generation+1 WHERE mutation_id=$1::uuid AND state IN ('request_started','reconcile_required')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return tx.Commit(ctx)
}

func lockNextcloudMarkerWitnesses(ctx context.Context, tx pgx.Tx, mutationID string) error {
	var assetID, libraryID, objectID, grantID, connectorID, credentialID, policyID, actorID, sessionID string
	if err := tx.QueryRow(ctx, `SELECT i.asset_id::text,i.library_id::text,t.source_object_id::text,t.source_grant_id::text,t.connector_account_id::text,t.credential_id::text,t.selection_policy_id::text,i.created_by_user_id::text,i.created_by_session_id::text FROM carlina.source_mutation_intents i JOIN carlina.nextcloud_mutation_targets t ON t.mutation_id=i.mutation_id WHERE i.mutation_id=$1::uuid AND i.target_kind='nextcloud_dav'`, mutationID).Scan(&assetID, &libraryID, &objectID, &grantID, &connectorID, &credentialID, &policyID, &actorID, &sessionID); err != nil {
		return ErrGeneration
	}
	locks := []struct {
		q string
		a []any
	}{
		{`SELECT 1 FROM carlina.source_objects WHERE source_object_id=$1::uuid FOR UPDATE`, []any{objectID}},
		{`SELECT 1 FROM carlina.source_assets WHERE source_object_id=$1::uuid AND asset_id=$2::uuid FOR UPDATE`, []any{objectID, assetID}},
		{`SELECT 1 FROM carlina.assets WHERE asset_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, []any{assetID, libraryID}},
		{`SELECT 1 FROM carlina.asset_revisions r JOIN carlina.assets a ON a.current_revision_id=r.revision_id WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid FOR UPDATE OF r`, []any{assetID, libraryID}},
		{`SELECT 1 FROM carlina.blobs b JOIN carlina.asset_revisions r ON r.blob_id=b.blob_id JOIN carlina.assets a ON a.current_revision_id=r.revision_id WHERE a.asset_id=$1::uuid AND a.library_id=$2::uuid FOR UPDATE OF b`, []any{assetID, libraryID}},
		{`SELECT 1 FROM carlina.source_materializations sm JOIN carlina.assets a ON a.asset_id=sm.asset_id AND a.library_id=sm.library_id WHERE sm.source_object_id=$1::uuid AND sm.asset_id=$2::uuid AND sm.revision_id=a.current_revision_id FOR UPDATE OF sm`, []any{objectID, assetID}},
		{`SELECT 1 FROM carlina.source_mutation_intents WHERE mutation_id=$1::uuid FOR UPDATE`, []any{mutationID}},
		{`SELECT 1 FROM carlina.nextcloud_mutation_targets WHERE mutation_id=$1::uuid FOR UPDATE`, []any{mutationID}},
		{`SELECT 1 FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id=$1::uuid FOR UPDATE`, []any{mutationID}},
		{`SELECT 1 FROM carlina.users WHERE user_id=$1::uuid FOR SHARE`, []any{actorID}},
		{`SELECT 1 FROM carlina.sessions WHERE session_id=$1::uuid AND user_id=$2::uuid FOR SHARE`, []any{sessionID, actorID}},
		{`SELECT 1 FROM carlina.library_memberships WHERE library_id=$1::uuid AND user_id=$2::uuid FOR SHARE`, []any{libraryID, actorID}},
		{`SELECT 1 FROM carlina.users u JOIN carlina.connector_accounts c ON c.user_id=u.user_id WHERE c.connector_account_id=$1::uuid FOR SHARE OF u`, []any{connectorID}},
		{`SELECT 1 FROM carlina.library_memberships m JOIN carlina.connector_accounts c ON c.user_id=m.user_id WHERE c.connector_account_id=$1::uuid AND m.library_id=$2::uuid FOR SHARE OF m`, []any{connectorID, libraryID}},
		{`SELECT 1 FROM carlina.source_grants WHERE source_grant_id=$1::uuid AND connector_account_id=$2::uuid FOR UPDATE`, []any{grantID, connectorID}},
		{`SELECT 1 FROM carlina.connector_accounts WHERE connector_account_id=$1::uuid FOR UPDATE`, []any{connectorID}},
		{`SELECT 1 FROM carlina.connector_credentials c JOIN carlina.nextcloud_mutation_credential_holds h ON h.credential_id=c.credential_id WHERE c.connector_account_id=$1::uuid AND c.credential_id=$2::uuid AND c.secret_kind='app_password' AND c.state IN ('active','superseded') AND h.mutation_id=$3::uuid AND h.released_at IS NULL FOR UPDATE OF c,h`, []any{connectorID, credentialID, mutationID}},
		{`SELECT 1 FROM carlina.source_selection_policies WHERE policy_id=$1::uuid FOR UPDATE`, []any{policyID}},
		{`SELECT 1 FROM carlina.source_selection_decisions WHERE source_object_id=$1::uuid AND policy_id=$2::uuid FOR UPDATE`, []any{objectID, policyID}},
	}
	for _, lock := range locks {
		var one int
		if err := tx.QueryRow(ctx, lock.q, lock.a...).Scan(&one); err != nil {
			return ErrGeneration
		}
	}
	return nil
}

func (p *Processor) completeNextcloudMutation(ctx context.Context, job jobs.Job, id string, req NextcloudMutationRequest, execution NextcloudMutationExecution) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, p.completeNextcloudMutationOnce(ctx, job, id, req, execution)
	})
	return err
}

func (p *Processor) completeNextcloudMutationOnce(ctx context.Context, job jobs.Job, id string, req NextcloudMutationRequest, execution NextcloudMutationExecution) error {
	e := execution.Evidence
	if !validEvidence(e) {
		return ErrRemoteTruthUncertain
	}
	tx, err := p.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	// A change of the server locks the setting before bindings, connectors and
	// credentials, so this has to be the first statement.
	if execution.Publication == nil {
		return ErrRemoteTruthUncertain
	}
	if err = execution.Publication.Publish(ctx, tx); err != nil {
		return fmt.Errorf("%w: %w", ErrRemoteTruthUncertain, err)
	}
	// Completion can subsequently lock the source object, grant/policy, and
	// source-owned requalification planner. Take the immutable binding address
	// first so it cannot invert the canonical source/revocation order against a
	// concurrently scheduled reconciliation.
	if err = lockNextcloudTerminalBinding(ctx, tx, id); err != nil {
		return err
	}
	if err = lockNextcloudTerminalSourceObject(ctx, tx, id); err != nil {
		return err
	}
	i, a, err := lockExecution(ctx, tx, id)
	if err != nil {
		return err
	}
	if i.generation != a.generation || a.mutationID != id || !pendingFor(i.operation, a.state) {
		return ErrGeneration
	}
	var state string
	if err = tx.QueryRow(ctx, `SELECT state FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id=$1::uuid FOR UPDATE`, id).Scan(&state); err != nil {
		return err
	}
	if state != "request_started" && state != "reconcile_required" {
		return ErrGeneration
	}
	kind := "trashbin_verified"
	if e.NotApplied {
		kind = "source_present_verified"
	}
	if i.operation == Restore {
		kind = "restore_verified"
		if e.NotApplied {
			kind = "trash_present_verified"
		}
	}
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_remote_evidence(mutation_id,evidence_kind,remote_file_id,private_href,observed_path,observed_name,observed_etag,observed_byte_length,observed_media_type,observed_modified_at,observed_permissions) VALUES($1::uuid,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, id, kind, e.RemoteFileID, e.PrivateHref, e.ObservedPath, e.ObservedName, e.ObservedETag, e.ObservedBytes, e.ObservedMediaType, e.ObservedModifiedAt, e.ObservedPermissions); err != nil {
		return err
	}
	remoteOutcome := "verified"
	if e.NotApplied {
		remoteOutcome = "not_applied"
	}
	tag, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state=$2,verified_at=CASE WHEN $2='verified' THEN clock_timestamp() ELSE NULL END,not_applied_at=CASE WHEN $2='not_applied' THEN clock_timestamp() ELSE NULL END,reconcile_required_at=NULL,updated_at=clock_timestamp(),generation=generation+1 WHERE mutation_id=$1::uuid AND state IN ('request_started','reconcile_required')`, id, remoteOutcome)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	if e.NotApplied {
		if err = p.finishNextcloudRollback(ctx, tx, i, a, "source.execution_failed"); err != nil {
			return err
		}
	} else if err = p.finishNextcloudLifecycle(ctx, tx, i, a, e); err != nil {
		return err
	}
	if i.operation == Restore && !e.NotApplied {
		if err = p.adapter.PlanRestoredMaterialization(ctx, tx, req, e); err != nil {
			return err
		}
	}
	if err = releaseNextcloudCredentialHold(ctx, tx, id); err != nil {
		return err
	}
	if _, err = p.repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// giveUpNextcloudMutation takes a photo back to where it was before a trash or
// restore whose outcome nobody can find out. After a trash it is only shown if
// its file was seen. Otherwise a scan is due at once, which shows it if it
// finds the file.
func (p *Processor) giveUpNextcloudMutation(ctx context.Context, job jobs.Job, id string, execution NextcloudMutationExecution) error {
	_, err := database.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, p.giveUpNextcloudMutationOnce(ctx, job, id, execution)
	})
	return err
}

func (p *Processor) giveUpNextcloudMutationOnce(ctx context.Context, job jobs.Job, id string, execution NextcloudMutationExecution) error {
	tx, err := p.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if execution.Publication != nil {
		if err = execution.Publication.Publish(ctx, tx); err != nil {
			return fmt.Errorf("%w: %w", ErrRemoteTruthUncertain, err)
		}
	}
	if err = lockNextcloudTerminalBinding(ctx, tx, id); err != nil {
		return err
	}
	if execution.Publication == nil {
		if err = lockDisconnectedAccount(ctx, tx, id); err != nil {
			return err
		}
	}
	if err = lockNextcloudTerminalSourceObject(ctx, tx, id); err != nil {
		return err
	}
	i, a, err := lockExecution(ctx, tx, id)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='given_up',reconcile_required_at=NULL,updated_at=clock_timestamp(),generation=generation+1 WHERE mutation_id=$1::uuid AND state IN ('request_started','reconcile_required')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	if err = p.finishNextcloudRollback(ctx, tx, i, a, "source.outcome_unknown"); err != nil {
		return err
	}
	if i.operation == Trash && !execution.InPlace {
		if err = hideUntilNextScan(ctx, tx, id, a.assetID); err != nil {
			return err
		}
	}
	if err = releaseNextcloudCredentialHold(ctx, tx, id); err != nil {
		return err
	}
	if _, err = p.repository.jobs.CompleteTx(ctx, tx, job.CurrentLease(), jobs.Completion{}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// LookAgainSQL is what somebody writes as the listed_etag of a folder that has to be
// listed again. No folder has such an ETag. A listing that began before that sees that
// it is another value than at its beginning, so it does not count.
const LookAgainSQL = `('again ' || gen_random_uuid())`

func hideUntilNextScan(ctx context.Context, tx pgx.Tx, mutationID, assetID string) error {
	for _, statement := range []string{
		`UPDATE carlina.source_objects AS object SET state='missing',missing_at=clock_timestamp(),updated_at=clock_timestamp() FROM carlina.nextcloud_mutation_targets AS target WHERE target.mutation_id=$1::uuid AND object.source_object_id=target.source_object_id`,
		`UPDATE carlina.source_folders AS folder SET listed_etag=` + LookAgainSQL + ` FROM carlina.nextcloud_mutation_targets AS target JOIN carlina.source_objects AS object ON object.source_object_id=target.source_object_id WHERE target.mutation_id=$1::uuid AND folder.folder_id=object.folder_id`,
		`UPDATE carlina.source_bindings AS binding SET next_scan_at=clock_timestamp() FROM carlina.nextcloud_mutation_targets AS target WHERE target.mutation_id=$1::uuid AND binding.source_binding_id=target.source_binding_id`,
	} {
		if _, err := tx.Exec(ctx, statement, mutationID); err != nil {
			return err
		}
	}
	return photos.Refresh(ctx, tx, []string{assetID})
}

// lockNextcloudTerminalBinding resolves no mutable capability. It is solely
// the first lock in every Nextcloud terminal path, preventing an asset-first
// completion from deadlocking a binding-first source scan/revocation. Missing
// private target facts are an ordinary stale mutation, not a query detail that
// may escape the worker boundary.
// lockDisconnectedAccount makes sure that there is still nobody who could ask
// Nextcloud. If the account is connected again, a later look finds the answer.
func lockDisconnectedAccount(ctx context.Context, tx pgx.Tx, mutationID string) error {
	var disconnected bool
	err := tx.QueryRow(ctx, `
		SELECT account.state = 'revoked' FROM carlina.connector_accounts AS account
		JOIN carlina.nextcloud_mutation_targets AS target USING (connector_account_id)
		WHERE target.mutation_id = $1::uuid FOR SHARE OF account`, mutationID).Scan(&disconnected)
	if err != nil {
		return fmt.Errorf("read the account of a mutation: %w", err)
	}
	if !disconnected {
		return ErrRemoteTruthUncertain
	}
	return nil
}

func lockNextcloudTerminalBinding(ctx context.Context, tx pgx.Tx, mutationID string) error {
	var bindingID string
	if err := tx.QueryRow(ctx, `SELECT source_binding_id::text FROM carlina.nextcloud_mutation_targets WHERE mutation_id=$1::uuid`, mutationID).Scan(&bindingID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM carlina.source_bindings WHERE source_binding_id=$1::uuid FOR UPDATE`, bindingID).Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrGeneration
		}
		return err
	}
	return nil
}

func lockNextcloudTerminalSourceObject(ctx context.Context, tx pgx.Tx, mutationID string) error {
	var objectID, bindingID string
	if err := tx.QueryRow(ctx, `SELECT source_object_id::text,source_binding_id::text FROM carlina.nextcloud_mutation_targets WHERE mutation_id=$1::uuid`, mutationID).Scan(&objectID, &bindingID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM carlina.source_objects WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid FOR UPDATE`, objectID, bindingID).Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrGeneration
		}
		return err
	}
	return nil
}

func (p *Processor) finishNextcloudLifecycle(ctx context.Context, tx pgx.Tx, i executionIntent, a asset, e NextcloudMutationEvidence) error {
	to := Trashed
	objectState := "trashed"
	if i.operation == Restore {
		to = Active
		objectState = "active"
	}
	var objectID, bindingID, rootPath string
	var objectGeneration int64
	if err := tx.QueryRow(ctx, `SELECT o.source_object_id::text,o.source_binding_id::text,o.mutation_generation,g.root_path FROM carlina.nextcloud_mutation_targets t JOIN carlina.source_objects o ON o.source_object_id=t.source_object_id AND o.source_binding_id=t.source_binding_id AND o.library_id=t.library_id JOIN carlina.source_grants g ON g.source_grant_id=t.source_grant_id AND g.connector_account_id=t.connector_account_id AND g.library_id=t.library_id WHERE t.mutation_id=$1::uuid FOR UPDATE OF o,g`, i.mutationID).Scan(&objectID, &bindingID, &objectGeneration, &rootPath); err != nil {
		return err
	}
	// Restore may use Nextcloud's documented root/rename fallback, so only a
	// fresh requalification (the evidence) is allowed to rewrite these mutable
	// inventory facts. Trash keeps the pin intact.
	setRestored := ""
	args := []any{objectID, bindingID, objectGeneration + 1, objectState, i.mutationID, objectGeneration}
	if i.operation == Restore {
		setRestored = ",state='missing',missing_at=clock_timestamp()"
	}
	if i.operation == Restore && withinPinnedSourceRoot(rootPath, e.ObservedPath) {
		// A DAV restore can reappear under a renamed parent or at account root.
		// Its old selection decision was evaluated against the pre-trash path and
		// must never make that fresh location visible. Keep the remote-truth
		// lifecycle active but quarantined; source-owned targeted qualification
		// below may reactivate it only under the current root and policy.
		setRestored = ",external_id='fileid:'||$7,path=$8,name=$9,etag=$10,content_length=$11,media_type=$12,modified_at=$13,permissions=$14,state='missing',missing_at=clock_timestamp()" +
			// Its folder can have another name by now. Then a scan finds the one where it is.
			",folder_id=(SELECT folder_id FROM carlina.source_folders AS folder WHERE folder.folder_id=source_objects.folder_id AND folder.path=$15)"
		args = append(args, e.RemoteFileID, e.ObservedPath, e.ObservedName, e.ObservedETag, e.ObservedBytes, e.ObservedMediaType, e.ObservedModifiedAt, e.ObservedPermissions, path.Dir(e.ObservedPath))
	}
	if tag, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET mutation_generation=$3,mutation_state=$4,mutation_id=$5::uuid,updated_at=clock_timestamp()`+setRestored+` WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid AND mutation_generation=$6`, args...); err != nil {
		return err
	} else if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return setStates(ctx, tx, []string{i.mutationID}, "completed", to, "")
}

func withinPinnedSourceRoot(rootPath, candidate string) bool {
	return rootPath == "/" || candidate == rootPath || strings.HasPrefix(candidate, rootPath+"/")
}

func validEvidence(e NextcloudMutationEvidence) bool {
	return e.RemoteFileID != "" && e.PrivateHref != "" && e.ObservedPath != "" && e.ObservedName != "" && e.ObservedETag != "" && e.ObservedMediaType != "" && e.ObservedPermissions != "" && e.ObservedBytes >= 0
}

func (p *Processor) FailSourceMutation(ctx context.Context, job jobs.Job, failure jobs.Failure) (jobs.Job, error) {
	id, ok := mutationIDFromJob(job)
	if !ok {
		return p.repository.FailSourceMutation(ctx, job, failure)
	}
	kind, err := p.targetKind(ctx, id)
	if err != nil {
		return jobs.Job{}, err
	}
	if kind == localFolder {
		return p.failFileMove(ctx, job, id, failure)
	}
	if kind != "nextcloud_dav" {
		return p.repository.FailSourceMutation(ctx, job, failure)
	}
	return p.failNextcloudMutation(ctx, job, id, failure)
}

// errRequestMayBeApplied leaves the failure transaction for reconciliation.
var errRequestMayBeApplied = errors.New("nextcloud mutation request may be applied")

// failNextcloudMutation distinguishes a proved no-effect preflight failure
// from a possibly-applied request. Only not_sent can consume the ordinary job
// failure budget and, when terminal, roll the paired source object and asset
// back in the same transaction. Once request_started exists, truth recovery is
// the sole safe path, unless Nextcloud itself refused the request.
func (p *Processor) failNextcloudMutation(ctx context.Context, job jobs.Job, id string, failure jobs.Failure) (jobs.Job, error) {
	failed, err := database.Retry(ctx, func() (jobs.Job, error) {
		return p.failNextcloudMutationOnce(ctx, job, id, failure, nil)
	})
	if errors.Is(err, errRequestMayBeApplied) {
		return jobs.Job{}, p.deferNextcloudReconciliation(ctx, job, id)
	}
	return failed, err
}

// takeBackNextcloudRequest records that Nextcloud refused a request. It had no
// effect, so this attempt failed like one that never sent anything, and another
// one may send the request again.
func (p *Processor) takeBackNextcloudRequest(ctx context.Context, job jobs.Job, id string, refusal NextcloudMutationPublication, failure jobs.Failure) error {
	_, err := database.Retry(ctx, func() (jobs.Job, error) {
		return p.failNextcloudMutationOnce(ctx, job, id, failure, refusal)
	})
	return err
}

// failNextcloudMutationOnce takes the publication of a refusal, or nil when no
// request was sent.
func (p *Processor) failNextcloudMutationOnce(ctx context.Context, job jobs.Job, id string, failure jobs.Failure, refusal NextcloudMutationPublication) (jobs.Job, error) {
	tx, err := p.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return jobs.Job{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if refusal != nil {
		if err = refusal.Publish(ctx, tx); err != nil {
			return jobs.Job{}, fmt.Errorf("%w: %w", ErrRemoteTruthUncertain, err)
		}
	}
	if err = lockNextcloudTerminalBinding(ctx, tx, id); err != nil {
		return jobs.Job{}, err
	}
	if err = lockNextcloudTerminalSourceObject(ctx, tx, id); err != nil {
		return jobs.Job{}, err
	}
	i, a, err := lockExecution(ctx, tx, id)
	if err != nil {
		return jobs.Job{}, err
	}
	var remoteState string
	if err = tx.QueryRow(ctx, `SELECT state FROM carlina.nextcloud_mutation_remote_states WHERE mutation_id=$1::uuid FOR UPDATE`, id).Scan(&remoteState); err != nil {
		return jobs.Job{}, err
	}
	if refusal != nil && remoteState == "request_started" {
		if _, err = tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_remote_states SET state='not_sent',request_started_at=NULL,request_started_job_id=NULL,request_started_attempt=NULL,request_started_lease_token=NULL,updated_at=clock_timestamp(),generation=generation+1 WHERE mutation_id=$1::uuid`, id); err != nil {
			return jobs.Job{}, err
		}
		remoteState = "not_sent"
	}
	if remoteState != "not_sent" {
		// Avoid holding canonical domain locks while the reconciliation helper
		// takes the live job lease. The transaction has made no change.
		if rollbackErr := tx.Rollback(ctx); rollbackErr != nil {
			return jobs.Job{}, rollbackErr
		}
		return jobs.Job{}, errRequestMayBeApplied
	}
	if a.generation != i.generation || a.mutationID != i.mutationID || !pendingFor(i.operation, a.state) {
		failure = jobs.Failure{Code: "source.mutation_invalid", Message: "source mutation target is stale", Retryable: false}
	}
	failed, err := p.repository.jobs.FailTx(ctx, tx, job.CurrentLease(), failure)
	if err != nil {
		return jobs.Job{}, err
	}
	if failed.State == jobs.StateDead || failed.State == jobs.StateCancelled {
		code := "source.execution_failed"
		if failed.State == jobs.StateCancelled {
			code = "source.cancelled"
		} else if refusal != nil {
			code = failure.Code
		}
		if err = p.finishNextcloudRollback(ctx, tx, i, a, code); err != nil {
			return jobs.Job{}, err
		}
		if err = releaseNextcloudCredentialHold(ctx, tx, id); err != nil {
			return jobs.Job{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return jobs.Job{}, err
	}
	return failed, nil
}
func (p *Processor) ReapExpiredSourceMutations(ctx context.Context, limit int) (ReapSummary, error) {
	candidates, err := p.repository.jobs.ListExpiredDomainRecoveryJobs(ctx, "source", "source.mutation", limit)
	if err != nil {
		return ReapSummary{}, err
	}
	var summary ReapSummary
	for _, candidate := range candidates {
		id, ok := mutationIDFromJob(candidate)
		if !ok {
			continue
		}
		kind, err := p.targetKind(ctx, id)
		var recovered jobs.Job
		done := true
		switch {
		case err == nil && kind == "nextcloud_dav":
			recovered, err = p.requeueExpiredNextcloudMutation(ctx, candidate, id)
		case err == nil && kind == localFolder:
			recovered, done, err = p.recoverFileMove(ctx, candidate, id)
		default:
			recovered, done, err = p.repository.reapExpiredSourceMutation(ctx, candidate)
		}
		if errors.Is(err, jobs.ErrLeaseLost) || errors.Is(err, jobs.ErrNotFound) {
			continue
		}
		if err != nil {
			return summary, err
		}
		if !done {
			continue
		}
		switch recovered.State {
		case jobs.StateQueued:
			summary.Retried++
		case jobs.StateDead:
			summary.Dead++
		case jobs.StateCancelled:
			summary.Cancelled++
		}
	}
	return summary, nil
}

// A possibly-sent DAV request is never dead-lettered or cancelled by lease
// recovery. It is returned to the reconciliation path without spending the
// failure budget; the cancellation marker is deliberately consumed here so a
// future worker can establish remote truth instead of generic job code
// terminally cancelling the pending asset.
func (p *Processor) requeueExpiredNextcloudMutation(ctx context.Context, candidate jobs.Job, mutationID string) (jobs.Job, error) {
	// The recovery protocol takes every domain and lease witness explicitly.
	// Read committed is intentional: if a live heartbeat commits after the
	// unlocked expiry snapshot, the final exact lease read must observe that
	// renewal and return ErrLeaseLost instead of turning the harmless race into
	// a serializable worker failure.
	tx, err := p.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return jobs.Job{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var remoteState string
	if err = lockNextcloudTerminalBinding(ctx, tx, mutationID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return jobs.Job{}, jobs.ErrNotFound
		}
		return jobs.Job{}, err
	}
	if err = lockNextcloudTerminalSourceObject(ctx, tx, mutationID); err != nil {
		if errors.Is(err, ErrNotFound) {
			return jobs.Job{}, jobs.ErrNotFound
		}
		return jobs.Job{}, err
	}
	i, a, err := lockExecution(ctx, tx, mutationID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return jobs.Job{}, jobs.ErrNotFound
		}
		return jobs.Job{}, err
	}
	// ListExpiredDomainRecoveryJobs deliberately returns an unlocked snapshot.
	// A live worker can heartbeat the same token while this transaction waits on
	// canonical domain locks, so re-lock and prove this exact attempt remains
	// expired before either rollback or reconciliation recovery changes it.
	if err = revalidateExpiredLease(ctx, tx, candidate); err != nil {
		return jobs.Job{}, err
	}
	err = tx.QueryRow(ctx, `SELECT rs.state FROM carlina.nextcloud_mutation_remote_states rs WHERE rs.mutation_id=$1::uuid FOR UPDATE`, mutationID).Scan(&remoteState)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.Job{}, jobs.ErrNotFound
	}
	if err != nil {
		return jobs.Job{}, err
	}
	if remoteState == "not_sent" {
		recovered, recoverErr := p.repository.jobs.RecoverExpiredDomainJobTx(ctx, tx, candidate.ID, "source", "source.mutation", candidate.IdempotencyKey, jobs.Failure{Code: "source.mutation_lease_expired", Message: "source mutation worker lease expired", Retryable: true})
		if recoverErr != nil {
			return jobs.Job{}, recoverErr
		}
		if recovered.State == jobs.StateDead || recovered.State == jobs.StateCancelled {
			code := "source.execution_failed"
			if recovered.State == jobs.StateCancelled {
				code = "source.cancelled"
			}
			if err = p.finishNextcloudRollback(ctx, tx, i, a, code); err != nil {
				return jobs.Job{}, err
			}
			if err = releaseNextcloudCredentialHold(ctx, tx, mutationID); err != nil {
				return jobs.Job{}, err
			}
		}
		if err = tx.Commit(ctx); err != nil {
			return jobs.Job{}, err
		}
		return recovered, nil
	}
	recovered, err := requeueExpired(ctx, tx, candidate,
		jobs.Failure{Code: "source.remote_reconcile_required", Message: "remote truth requires reconciliation"})
	if err != nil {
		return jobs.Job{}, err
	}
	return recovered, tx.Commit(ctx)
}

// requeueExpired gives a job to the next worker without counting a failed attempt.
func requeueExpired(ctx context.Context, tx pgx.Tx, candidate jobs.Job, reason jobs.Failure) (jobs.Job, error) {
	command, err := tx.Exec(ctx, `
		UPDATE carlina.job_attempts
		SET status = 'lease_expired', finished_at = clock_timestamp(), last_heartbeat_at = clock_timestamp(), error_code = $4, error_message = $5
		WHERE job_id = $1::uuid AND attempt_number = $2 AND lease_token = $3::uuid AND status = 'running'`,
		candidate.ID, candidate.AttemptCount, candidate.LeaseToken, reason.Code, reason.Message)
	if err != nil {
		return jobs.Job{}, err
	}
	if command.RowsAffected() != 1 {
		return jobs.Job{}, jobs.ErrLeaseLost
	}
	command, err = tx.Exec(ctx, `
		UPDATE carlina.jobs
		SET state = 'queued', available_at = clock_timestamp() + interval '1 second', lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL,
			cancel_requested_at = NULL, last_error_code = $4, last_error_message = $5, updated_at = clock_timestamp()
		WHERE job_id = $1::uuid AND state = 'running' AND lease_owner = $2 AND lease_token = $3::uuid`,
		candidate.ID, candidate.LeaseOwner, candidate.LeaseToken, reason.Code, reason.Message)
	if err != nil {
		return jobs.Job{}, err
	}
	if command.RowsAffected() != 1 {
		return jobs.Job{}, jobs.ErrLeaseLost
	}
	return jobs.Job{State: jobs.StateQueued}, nil
}

func revalidateExpiredLease(ctx context.Context, tx pgx.Tx, candidate jobs.Job) error {
	var one int
	err := tx.QueryRow(ctx, `
		SELECT 1
		FROM carlina.jobs
		WHERE job_id=$1::uuid AND queue='source' AND kind='source.mutation'
		  AND idempotency_key=$2 AND state='running' AND attempt_count=$3
		  AND lease_owner=$4 AND lease_token=$5::uuid
		  AND lease_expires_at<=clock_timestamp()
		FOR UPDATE`, candidate.ID, candidate.IdempotencyKey, candidate.AttemptCount,
		candidate.LeaseOwner, candidate.LeaseToken).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.ErrLeaseLost
	}
	return err
}

// releaseNextcloudCredentialHold is called only in the same terminal
// lifecycle/job transaction that makes a mutation settled.  A held credential
// may therefore survive routine rotation for reconciliation, but retirement
// can resume as soon as remote truth and local lifecycle agree.
func releaseNextcloudCredentialHold(ctx context.Context, tx pgx.Tx, mutationID string) error {
	tag, err := tx.Exec(ctx, `UPDATE carlina.nextcloud_mutation_credential_holds SET released_at=clock_timestamp() WHERE mutation_id=$1::uuid AND released_at IS NULL`, mutationID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return nil
}

func (p *Processor) finishNextcloudRollback(ctx context.Context, tx pgx.Tx, i executionIntent, a asset, failure string) error {
	if a.generation != i.generation || a.mutationID != i.mutationID || !pendingFor(i.operation, a.state) {
		return ErrGeneration
	}
	var objectID, bindingID string
	var objectGeneration int64
	if err := tx.QueryRow(ctx, `SELECT o.source_object_id::text,o.source_binding_id::text,o.mutation_generation FROM carlina.nextcloud_mutation_targets t JOIN carlina.source_objects o ON o.source_object_id=t.source_object_id AND o.source_binding_id=t.source_binding_id AND o.library_id=t.library_id WHERE t.mutation_id=$1::uuid FOR UPDATE OF o`, i.mutationID).Scan(&objectID, &bindingID, &objectGeneration); err != nil {
		return err
	}
	objectState := "active"
	assetState := Active
	if i.operation == Restore {
		objectState = "trashed"
		assetState = Trashed
		// Perhaps the file is back all the same. A scan that has found it since then has
		// left its folder open for the next one.
		if _, err := tx.Exec(ctx, `UPDATE carlina.source_bindings SET next_scan_at=clock_timestamp() WHERE source_binding_id=$1::uuid`, bindingID); err != nil {
			return err
		}
	}
	// A scan can have found another file in the place of a photo that was to be
	// trashed. Then its own file is gone from there.
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT $2='active' AND EXISTS(SELECT 1 FROM carlina.source_objects o JOIN carlina.source_objects other ON other.source_binding_id=o.source_binding_id AND other.path=o.path AND other.state='active' AND other.mutation_state='active' WHERE o.source_object_id=$1::uuid)`, objectID, objectState).Scan(&taken); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE carlina.source_objects SET mutation_generation=$3,mutation_state=$4,mutation_id=$5::uuid,state=CASE WHEN $7 THEN 'missing' ELSE state END,missing_at=CASE WHEN $7 THEN clock_timestamp() ELSE missing_at END,updated_at=clock_timestamp() WHERE source_object_id=$1::uuid AND source_binding_id=$2::uuid AND mutation_generation=$6`, objectID, bindingID, objectGeneration+1, objectState, i.mutationID, objectGeneration, taken)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrGeneration
	}
	return setStates(ctx, tx, []string{i.mutationID}, "rolled_back", assetState, failure)
}

var _ interface {
	ProcessSourceMutation(context.Context, jobs.Job) error
	FailSourceMutation(context.Context, jobs.Job, jobs.Failure) (jobs.Job, error)
	ReapExpiredSourceMutations(context.Context, int) (ReapSummary, error)
} = (*Processor)(nil)
