//go:build integration

package sourcemutation

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

// answeringNextcloud sends a request once per attempt and gets the next answer.
// Afterwards it looks at what Nextcloud shows.
type answeringNextcloud struct {
	holdTerminalAdapter
	answers     []error
	publication NextcloudMutationPublication
	look        NextcloudMutationExecution
	lookErr     error
	noTrash     bool
	sent        int
}

func (adapter *answeringNextcloud) PreflightAndExecuteNextcloudMutation(ctx context.Context, request NextcloudMutationRequest,
	markStarted func(context.Context) error,
) (NextcloudMutationExecution, error) {
	if adapter.noTrash {
		return NextcloudMutationExecution{Publication: adapter.publication}, ErrNoTrash
	}
	if err := markStarted(ctx); err != nil {
		return NextcloudMutationExecution{}, err
	}
	answer := adapter.answers[min(adapter.sent, len(adapter.answers)-1)]
	adapter.sent++
	if answer != nil {
		return NextcloudMutationExecution{Publication: adapter.publication}, answer
	}
	return adapter.holdTerminalAdapter.LookForNextcloudMutation(ctx, request)
}

func (adapter *answeringNextcloud) LookForNextcloudMutation(_ context.Context, request NextcloudMutationRequest) (NextcloudMutationExecution, error) {
	look := adapter.look
	look.Publication = adapter.publication
	if look.Evidence.NotApplied {
		look.Evidence = holdTerminalEvidence(request)
		look.Evidence.NotApplied = true
	}
	return look, adapter.lookErr
}

// start requests an operation on a photo, which is moved to the trash before
// when it is to be restored.
func (o photoOperations) start(operation Operation) (mutationID string) {
	o.t.Helper()
	if operation == Trash {
		return o.request(Trash)
	}
	o.run(o.request(Trash), holdTerminalAdapter{})
	return o.request(Restore)
}

// outcome is where a photo is after an operation, and what the page can say.
type outcome struct {
	state   LifecycleState
	visible bool
	reason  string
	remote  string
}

func (o photoOperations) assertOutcome(mutationID string, want outcome) {
	o.t.Helper()
	var got outcome
	var unfinished int
	if err := o.pool.QueryRow(o.ctx, `
		SELECT asset.state, asset.state = 'active' AND `+access.CurrentAssetSourceVisibilitySQL+`,
			COALESCE(event.failure_code, ''), remote.state,
			(SELECT count(*) FROM carlina.nextcloud_mutation_credential_holds WHERE released_at IS NULL)
				+ (SELECT count(*) FROM carlina.jobs WHERE kind = 'source.mutation' AND state NOT IN ('succeeded', 'dead'))
		FROM carlina.assets AS asset
		JOIN carlina.asset_revisions AS current_revision ON current_revision.revision_id = asset.current_revision_id
		JOIN carlina.blobs AS current_revision_blob ON current_revision_blob.blob_id = current_revision.blob_id
		JOIN carlina.asset_lifecycle_events AS event
		  ON event.asset_id = asset.asset_id AND event.generation = asset.lifecycle_generation
		JOIN carlina.nextcloud_mutation_remote_states AS remote ON remote.mutation_id = $2::uuid
		WHERE asset.asset_id = $1::uuid`, o.photo.AssetID, mutationID).Scan(
		&got.state, &got.visible, &got.reason, &got.remote, &unfinished); err != nil {
		o.t.Fatal(err)
	}
	if got != want || unfinished != 0 {
		o.t.Fatalf("the photo is %+v with %d things unfinished, want %+v", got, unfinished, want)
	}
}

func (o photoOperations) assertDisconnects() {
	o.t.Helper()
	session := identity.Session{ID: o.photo.Actor.SessionID, User: identity.User{ID: o.photo.UserID}}
	if err := openAccounts(o.t, o.pool).RevokeNextcloudConnector(o.ctx, session, o.photo.ConnectorID, "outcome"); err != nil {
		o.t.Fatalf("disconnect: %v", err)
	}
}

// letTheRequestAge makes a request eleven minutes older than it is.
func letTheRequestAge(t *testing.T, ctx context.Context, pool *pgxpool.Pool, mutationID string) {
	t.Helper()
	if err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(ctx, `SET LOCAL session_replication_role = 'replica'`); err != nil {
			return err
		}
		_, err := transaction.Exec(ctx, `
			UPDATE carlina.nextcloud_mutation_remote_states
			SET request_started_at = request_started_at - interval '11 minutes' WHERE mutation_id = $1::uuid`, mutationID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func openPhotoOperations(t *testing.T, label string) photoOperations {
	t.Helper()
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	return photoOperations{t: t, ctx: ctx, pool: pool, repository: repository, jobs: jobRepository,
		photo: insertNextcloudMutationFixture(t, ctx, pool, label)}
}

// While Nextcloud has no trash, a photo stays where it is and the person learns
// why. It can go as soon as there is a trash again.
func TestAPhotoWaitsForATrash(t *testing.T) {
	operations := openPhotoOperations(t, "no-trash")
	nextcloud := &answeringNextcloud{answers: []error{nil}, publication: testNextcloudMutationPublication{}, noTrash: true}
	mutation := operations.request(Trash)
	operations.run(mutation, nextcloud)
	operations.assertOutcome(mutation, outcome{state: Active, visible: true, reason: "source.no_trash", remote: "not_sent"})
	if nextcloud.sent != 0 {
		t.Fatalf("%d requests were sent", nextcloud.sent)
	}
	nextcloud.noTrash = false
	mutation = operations.request(Trash)
	operations.run(mutation, nextcloud)
	operations.assertOutcome(mutation, outcome{state: Trashed, remote: "verified"})
	operations.assertDisconnects()
}

func TestARefusedRequestLeavesThePhotoWhereItWas(t *testing.T) {
	for _, operation := range []Operation{Trash, Restore} {
		before := outcome{state: Active, visible: true, remote: "not_sent"}
		if operation == Restore {
			before = outcome{state: Trashed, remote: "not_sent"}
		}
		t.Run(string(operation)+" refused", func(t *testing.T) {
			operations := openPhotoOperations(t, "refused")
			mutation := operations.start(operation)
			nextcloud := &answeringNextcloud{answers: []error{ErrRefused}, publication: testNextcloudMutationPublication{}}
			operations.run(mutation, nextcloud)
			want := before
			want.reason = "source.refused"
			operations.assertOutcome(mutation, want)
			if nextcloud.sent != 1 {
				t.Fatalf("the request was sent %d times", nextcloud.sent)
			}
			operations.assertDisconnects()
		})
		t.Run(string(operation)+" of a locked file", func(t *testing.T) {
			operations := openPhotoOperations(t, "locked")
			mutation := operations.start(operation)
			nextcloud := &answeringNextcloud{answers: []error{ErrBusy}, publication: testNextcloudMutationPublication{}}
			for range 5 {
				operations.run(mutation, nextcloud)
			}
			want := before
			want.reason = "source.busy"
			operations.assertOutcome(mutation, want)
			if nextcloud.sent != 5 {
				t.Fatalf("the request was sent %d times, want 5", nextcloud.sent)
			}
			operations.assertDisconnects()
		})
	}
}

// The request is only looked up again later, so nobody else would say why.
func TestTheLogSaysWhyAnOutcomeIsUncertain(t *testing.T) {
	operations := openPhotoOperations(t, "why")
	mutation := operations.start(Trash)
	silence := &url.Error{Op: "Delete", URL: "https://cloud.example.com/remote.php/dav/files/anna/Family/a.jpg", Err: errors.New("no answer")}
	processor, err := NewProcessor(operations.repository, &answeringNextcloud{publication: testNextcloudMutationPublication{},
		answers: []error{fmt.Errorf("%w: %w", ErrRemoteTruthUncertain, silence)}})
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	processor.ErrorOutput = &log
	job := claimNextcloudMutationJob(t, operations.ctx, operations.pool, operations.jobs, mutation, "why")
	if err := processor.ProcessSourceMutation(operations.ctx, job); err != nil {
		t.Fatal(err)
	}
	assertNextcloudRemoteState(t, operations.ctx, operations.pool, mutation, "reconcile_required")
	if line := log.String(); !strings.Contains(line, job.ID) || !strings.Contains(line, "no answer") || strings.Contains(line, "anna") {
		t.Fatalf("the log says %q", line)
	}
}

func TestALockedFileIsTriedAgain(t *testing.T) {
	operations := openPhotoOperations(t, "unlocked")
	mutation := operations.start(Trash)
	nextcloud := &answeringNextcloud{answers: []error{ErrBusy, nil}, publication: testNextcloudMutationPublication{}}
	operations.run(mutation, nextcloud)
	assertNextcloudRemoteState(t, operations.ctx, operations.pool, mutation, "not_sent")
	operations.run(mutation, nextcloud)
	operations.assertOutcome(mutation, outcome{state: Trashed, remote: "verified"})
}

// The address of Nextcloud can change before a refusal is stored. What an old
// server said then does not count, and the request is looked up at the new one.
func TestARefusalOfAnotherServerIsNotStored(t *testing.T) {
	operations := openPhotoOperations(t, "refused-elsewhere")
	mutation := operations.start(Trash)
	operations.run(mutation, &answeringNextcloud{answers: []error{ErrRefused},
		publication: failingTestNextcloudMutationPublication{err: errors.New("another address")}})
	assertNextcloudRemoteState(t, operations.ctx, operations.pool, mutation, "reconcile_required")
}

// Only the attempt that sent a request can have heard that it was refused.
func TestARequestIsNotTakenBackByAnotherAttempt(t *testing.T) {
	operations := openPhotoOperations(t, "taken-back")
	mutation := operations.start(Trash)
	processor, err := NewProcessor(operations.repository, &answeringNextcloud{answers: []error{errors.New("the worker dies")}})
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, operations.ctx, operations.pool, operations.jobs, mutation, "dies")
	if err := processor.ProcessSourceMutation(operations.ctx, job); err == nil {
		t.Fatal("the worker did not die")
	}
	takeBack := func() error {
		_, err := operations.pool.Exec(operations.ctx, `
			UPDATE carlina.nextcloud_mutation_remote_states
			SET state = 'not_sent', request_started_at = NULL, request_started_job_id = NULL, request_started_attempt = NULL,
				request_started_lease_token = NULL, generation = generation + 1
			WHERE mutation_id = $1::uuid`, mutation)
		return err
	}
	if _, err := operations.pool.Exec(operations.ctx, `
		UPDATE carlina.jobs SET lease_token = gen_random_uuid() WHERE job_id = $1::uuid`, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := takeBack(); err == nil {
		t.Fatal("another attempt took the request back")
	}
}

// Nextcloud may have got a request whose answer was lost. A look that finds no
// effect decides nothing while the request can still take effect.
func TestALookDecidesOnceTheRequestIsOld(t *testing.T) {
	notApplied := NextcloudMutationExecution{Evidence: NextcloudMutationEvidence{NotApplied: true}}
	for _, test := range []struct {
		name      string
		operation Operation
		look      NextcloudMutationExecution
		lookErr   error
		want      outcome
	}{
		{"trash, the file is unchanged", Trash, notApplied, nil,
			outcome{state: Active, visible: true, reason: "source.execution_failed", remote: "not_applied"}},
		{"trash, the file is there but was edited", Trash, NextcloudMutationExecution{InPlace: true}, ErrNoRemoteTrace,
			outcome{state: Active, visible: true, reason: "source.outcome_unknown", remote: "given_up"}},
		{"trash, the file is nowhere", Trash, NextcloudMutationExecution{}, ErrNoRemoteTrace,
			outcome{state: Active, visible: false, reason: "source.outcome_unknown", remote: "given_up"}},
		{"restore, the file is still in the trash", Restore, notApplied, nil,
			outcome{state: Trashed, reason: "source.execution_failed", remote: "not_applied"}},
		{"restore, the file is nowhere", Restore, NextcloudMutationExecution{}, ErrNoRemoteTrace,
			outcome{state: Trashed, reason: "source.outcome_unknown", remote: "given_up"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			operations := openPhotoOperations(t, "look")
			mutation := operations.start(test.operation)
			nextcloud := &answeringNextcloud{answers: []error{ErrRemoteTruthUncertain}, publication: testNextcloudMutationPublication{},
				look: test.look, lookErr: test.lookErr}
			operations.run(mutation, nextcloud)
			operations.run(mutation, nextcloud)
			assertNextcloudRemoteState(t, operations.ctx, operations.pool, mutation, "reconcile_required")

			letTheRequestAge(t, operations.ctx, operations.pool, mutation)
			operations.run(mutation, nextcloud)
			operations.assertOutcome(mutation, test.want)
			if nextcloud.sent != 1 {
				t.Fatalf("the request was sent %d times", nextcloud.sent)
			}
			operations.assertDisconnects()
		})
	}
}

// Somebody can save another photo under the same name while the operation is not
// finished. Both cannot be shown in one place, and Nextcloud has the new one.
func TestAPhotoDoesNotReturnToATakenPlace(t *testing.T) {
	for name, nextcloud := range map[string]*answeringNextcloud{
		"refused":  {answers: []error{ErrBusy, ErrRefused}},
		"given up": {answers: []error{ErrRemoteTruthUncertain}, lookErr: ErrNoRemoteTrace},
	} {
		t.Run(name, func(t *testing.T) {
			operations := openPhotoOperations(t, "taken")
			nextcloud.publication = testNextcloudMutationPublication{}
			mutation := operations.start(Trash)
			operations.run(mutation, nextcloud)
			if _, err := operations.pool.Exec(operations.ctx, `
				INSERT INTO carlina.source_objects (source_grant_id, connector_account_id, library_id, source_binding_id,
					external_id, identity_kind, path, name, media_type, etag, content_length, permissions)
				SELECT source_grant_id, connector_account_id, library_id, source_binding_id,
					'fileid:remote-file-18', identity_kind, path, name, media_type, '"new"', content_length, permissions
				FROM carlina.source_objects WHERE source_object_id = $1::uuid`, operations.photo.ObjectID); err != nil {
				t.Fatal(err)
			}
			if nextcloud.lookErr != nil {
				letTheRequestAge(t, operations.ctx, operations.pool, mutation)
			}
			operations.run(mutation, nextcloud)
			var states string
			if err := operations.pool.QueryRow(operations.ctx, `
				SELECT string_agg(external_id || ' ' || state || ' ' || mutation_state, ', ' ORDER BY external_id)
				FROM carlina.source_objects`).Scan(&states); err != nil {
				t.Fatal(err)
			}
			if want := "fileid:remote-file-17 missing active, fileid:remote-file-18 active active"; states != want {
				t.Fatalf("the files are %s, want %s", states, want)
			}
		})
	}
}

// A complete scan leaves a photo alone while its operation is not finished. If
// it did not find the file, giving up must not show the photo again. The next
// scan comes at once and has the last word.
func TestGivingUpDoesNotShowAPhotoWithoutItsFile(t *testing.T) {
	operations := openPhotoOperations(t, "scanned")
	mutation := operations.start(Trash)
	nextcloud := &answeringNextcloud{answers: []error{ErrRemoteTruthUncertain}, publication: testNextcloudMutationPublication{},
		lookErr: ErrNoRemoteTrace}
	operations.run(mutation, nextcloud)
	if _, err := operations.pool.Exec(operations.ctx, `
		UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() + interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	// The last statement of a complete scan.
	if _, err := operations.pool.Exec(operations.ctx, `
		UPDATE carlina.source_objects SET state = 'missing', missing_at = clock_timestamp()
		WHERE source_grant_id = $1::uuid AND state = 'active'`, operations.photo.GrantID); err != nil {
		t.Fatal(err)
	}
	letTheRequestAge(t, operations.ctx, operations.pool, mutation)
	operations.run(mutation, nextcloud)
	operations.assertOutcome(mutation, outcome{state: Active, visible: false, reason: "source.outcome_unknown", remote: "given_up"})
	var due bool
	if err := operations.pool.QueryRow(operations.ctx, `
		SELECT next_scan_at <= clock_timestamp() FROM carlina.source_bindings WHERE source_binding_id = $1::uuid`, operations.photo.BindingID).Scan(&due); err != nil || !due {
		t.Fatalf("the folder is due for a scan: %v, %v", due, err)
	}
}
