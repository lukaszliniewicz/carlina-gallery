package nextcloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudorigin"
)

func TestOriginValidationStartReplaysWithoutReissuingRemoteFlow(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("start-request")
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	store := newValidationStore()
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	first, err := coordinator.Start(context.Background(), actor, validationExpected(candidate), candidate.OriginRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if first.State != OriginValidationStartIssued || first.LoginURL == "" || first.BrowserSecret == "" || first.Replayed {
		t.Fatalf("first start = %+v, want issued response with one-time values", first)
	}

	replayed, err := coordinator.Start(context.Background(), actor, validationExpected(candidate), candidate.OriginRevisionID)
	if err != nil {
		t.Fatal(err)
	}
	if replayed.State != OriginValidationStartInProgress || !replayed.Replayed || replayed.LoginURL != "" || replayed.BrowserSecret != "" {
		t.Fatalf("replayed start = %+v, want closed in-progress response", replayed)
	}
	if got := gate.remote.startCalls(); got != 1 {
		t.Fatalf("remote StartFlow calls = %d, want 1", got)
	}

	badExpected := validationExpected(candidate)
	badExpected.Generation++
	if _, err := coordinator.Start(context.Background(), actor, badExpected, candidate.OriginRevisionID); !errors.Is(err, ErrOriginValidationConflict) {
		t.Fatalf("mismatched replay error = %v, want conflict", err)
	}
	if got := gate.remote.startCalls(); got != 1 {
		t.Fatalf("remote StartFlow calls after mismatched replay = %d, want 1", got)
	}
}

func TestOriginValidationPollPendingReleasesClaimWithoutPublication(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("pending-request")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	gate := newValidationCandidateGate(t, candidate, validationRemotePending)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollPending {
		t.Fatalf("pending poll = %+v, %v", result, err)
	}
	if got := store.count("release"); got != 1 {
		t.Fatalf("released claims = %d, want 1", got)
	}
	if got := store.count("finish"); got != 0 {
		t.Fatalf("finish calls = %d, want 0", got)
	}
	if got := store.count("publish"); got != 0 {
		t.Fatalf("publication calls = %d, want 0", got)
	}
}

func TestOriginValidationPollAndCancelRejectMismatchedRevisionBeforeRemoteWork(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("scope-mismatch")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	gateway := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, store, gateway)
	wrongRevisionID := "00000000-0000-4000-8000-000000000012"

	if _, err := coordinator.Poll(context.Background(), actor, wrongRevisionID, store.attempt.ID, validationBrowserSecret); !errors.Is(err, ErrOriginValidationConflict) {
		t.Fatalf("mismatched poll error = %v, want conflict", err)
	}
	if err := coordinator.Cancel(context.Background(), actor, wrongRevisionID, store.attempt.ID, validationBrowserSecret); !errors.Is(err, ErrOriginValidationConflict) {
		t.Fatalf("mismatched cancel error = %v, want conflict", err)
	}
	if store.count("acquire") != 0 || store.count("cancel") != 0 || gateway.bindCalls != 0 || gateway.remote.pollCalls() != 0 || gateway.remote.deleteCalls() != 0 {
		t.Fatalf("mismatched revision performed work: acquire=%d cancel=%d binds=%d polls=%d deletes=%d", store.count("acquire"), store.count("cancel"), gateway.bindCalls, gateway.remote.pollCalls(), gateway.remote.deleteCalls())
	}
}

func TestOriginValidationPollClaimPreventsConcurrentRemoteOperation(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("claim-interleave")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	remote := &validationRemote{
		mode:        validationRemotePollBlocked,
		counts:      make(map[string]int),
		pollEntered: make(chan struct{}),
		pollRelease: make(chan struct{}),
	}
	client, err := newLegacyClient(candidate.CanonicalOrigin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient.Transport = validationRoundTripper{remote: remote}
	gate := &validationCandidateGateFake{candidate: candidate, remote: remote, binding: &CandidateBinding{client: client, Fence: candidate}}
	coordinator, err := NewOriginValidationCoordinator(store, &validationPublisherFake{store: store}, gate, &validationCleanupGateFake{remote: remote}, slog.New(slog.NewTextHandler(io.Discard, nil)), 2)
	if err != nil {
		t.Fatal(err)
	}

	firstDone := make(chan struct{})
	go func() {
		_, _ = coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
		close(firstDone)
	}()
	select {
	case <-remote.pollEntered:
	case <-time.After(time.Second):
		t.Fatal("first poll did not reach the remote operation")
	}

	secondResult := make(chan error, 1)
	go func() {
		_, pollErr := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
		secondResult <- pollErr
	}()
	select {
	case pollErr := <-secondResult:
		if !errors.Is(pollErr, ErrOriginValidationConflict) {
			t.Fatalf("overlapping poll error = %v, want conflict", pollErr)
		}
	case <-time.After(time.Second):
		t.Fatal("overlapping poll waited for the first remote operation")
	}
	if got := remote.pollCalls(); got != 1 {
		t.Fatalf("remote poll calls while first claim is held = %d, want 1", got)
	}
	close(remote.pollRelease)
	select {
	case <-firstDone:
	case <-time.After(time.Second):
		t.Fatal("first poll did not release its claim")
	}
}

func TestOriginValidationPollSuccessCleansBeforeDeleteAndPublishesExactAttempt(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("success-request")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	remote := validationRemoteReady
	gate := newValidationCandidateGate(t, candidate, remote)
	gate.remote.eventHook = func(name string) {
		if name == "delete" {
			store.record("remote_delete")
		} else if name == "user" {
			store.record("verify")
		}
	}
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	pollActor := actor
	pollActor.RequestID = "poll-request-must-be-replaced"
	result, err := coordinator.Poll(context.Background(), pollActor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollCompleted || !result.Succeeded {
		t.Fatalf("successful poll = %+v, %v", result, err)
	}
	wantOrder := []string{"acquire", "persist", "resolve", "verify", "remote_delete", "delete", "finish", "publish", "record"}
	if got := store.events(); !equalStrings(got, wantOrder) {
		t.Fatalf("operation order = %v, want %v", got, wantOrder)
	}
	if got := store.publishedActor.RequestID; got != actor.RequestID {
		t.Fatalf("published request ID = %q, want stored %q", got, actor.RequestID)
	}
	if store.publishedExpected != validationExpected(candidate) {
		t.Fatalf("published expected authority = %+v, want %+v", store.publishedExpected, validationExpected(candidate))
	}
	if store.publishedInput.OriginRevisionID != candidate.OriginRevisionID ||
		store.publishedInput.ExpectedLifecycleGeneration != candidate.LifecycleGeneration ||
		store.publishedInput.ExpectedLifecycleState != nextcloudorigin.LifecycleStaged ||
		store.publishedInput.Outcome != nextcloudorigin.ValidationSucceeded ||
		len(store.publishedInput.ProofDigest) != 64 {
		t.Fatalf("published validation input = %+v, want exact successful candidate proof", store.publishedInput)
	}
	if store.attempt.State != identity.OriginValidationPublishedSucceeded || store.cleanupDeleted != 1 || gate.remote.cleanupDeleteCalls() != 1 || gate.remote.deleteCalls() != 0 {
		t.Fatalf("final attempt=%q cleanup_deleted=%d cleanup_gate_deletes=%d candidate_deletes=%d", store.attempt.State, store.cleanupDeleted, gate.remote.cleanupDeleteCalls(), gate.remote.deleteCalls())
	}
}

func TestOriginValidationTerminalPollAndVerifyFailuresPublishFailed(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		remote validationRemoteMode
	}{
		{name: "poll", remote: validationRemotePollFailure},
		{name: "verify", remote: validationRemoteVerifyFailure},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := validationCandidateForTest()
			actor := validationActorForTest("failure-" + testCase.name)
			store := newValidationStore()
			store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
			store.poll = identity.AcquiredOriginValidationPoll{
				AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
				PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
			}
			gate := newValidationCandidateGate(t, candidate, testCase.remote)
			coordinator := newValidationCoordinatorForTest(t, store, gate)
			result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
			if err != nil || result.State != OriginValidationPollCompleted || result.Succeeded {
				t.Fatalf("failed poll = %+v, %v", result, err)
			}
			if got := store.count("publish"); got != 1 || store.publishedInput.Outcome != nextcloudorigin.ValidationOutcomeFailed {
				t.Fatalf("failed publication calls=%d input=%+v", got, store.publishedInput)
			}
			if store.attempt.State != identity.OriginValidationPublishedFailed {
				t.Fatalf("attempt state = %q, want published_failed", store.attempt.State)
			}
			if testCase.name == "poll" && gate.remote.deleteCalls() != 0 {
				t.Fatalf("poll failure deleted credentials %d times, want 0", gate.remote.deleteCalls())
			}
		})
	}
}

func TestOriginValidationTransientVerifyFailuresCleanAndAbandonWithoutPublication(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		remote validationRemoteMode
	}{
		{name: "timeout", remote: validationRemoteVerifyTimeout},
		{name: "server failure", remote: validationRemoteVerifyServerFailure},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := validationCandidateForTest()
			actor := validationActorForTest("transient-verify-" + testCase.name)
			store := newValidationStore()
			store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
			store.attempt.RequestID = actor.RequestID
			store.poll = identity.AcquiredOriginValidationPoll{
				AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
				PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
			}
			gate := newValidationCandidateGate(t, candidate, testCase.remote)
			coordinator := newValidationCoordinatorForTest(t, store, gate)

			result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
			if err != nil || result.State != OriginValidationPollUnavailable {
				t.Fatalf("transient verify poll = %+v, %v", result, err)
			}
			if store.attempt.State != identity.OriginValidationAbandoned {
				t.Fatalf("attempt state = %q, want abandoned", store.attempt.State)
			}
			if store.count("publish") != 0 {
				t.Fatalf("transient verify failure published %d validation facts", store.count("publish"))
			}
			if store.count("persist") != 1 || store.cleanupDeleted != 1 || gate.remote.cleanupDeleteCalls() != 1 || gate.remote.deleteCalls() != 0 {
				t.Fatalf("cleanup persist=%d local_delete=%d cleanup_gate_delete=%d candidate_delete=%d, want 1/1/1/0", store.count("persist"), store.cleanupDeleted, gate.remote.cleanupDeleteCalls(), gate.remote.deleteCalls())
			}
		})
	}
}

func TestOriginValidationDeleteFailureLeavesCleanupAndPublishesNothing(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("delete-failure")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	gate := newValidationCandidateGate(t, candidate, validationRemoteDeleteFailure)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollUnavailable {
		t.Fatalf("delete failure poll = %+v, %v", result, err)
	}
	if store.attempt.State != identity.OriginValidationAbandoned || store.count("publish") != 0 {
		t.Fatalf("attempt state=%q publications=%d, want abandoned/0", store.attempt.State, store.count("publish"))
	}
	if store.count("persist") != 1 || store.cleanupDeleted != 0 || gate.remote.cleanupDeleteCalls() != 1 || gate.remote.deleteCalls() != 0 {
		t.Fatalf("cleanup persist=%d local_delete=%d cleanup_gate_delete=%d candidate_delete=%d, want 1/0/1/0", store.count("persist"), store.cleanupDeleted, gate.remote.cleanupDeleteCalls(), gate.remote.deleteCalls())
	}
}

func TestOriginValidationUnauthorizedDeleteDoesNotPublishPendingCleanup(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("delete-unauthorized")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	gate := newValidationCandidateGate(t, candidate, validationRemoteDeleteUnauthorized)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollUnavailable || store.attempt.State != identity.OriginValidationAbandoned {
		t.Fatalf("unauthorized delete result/state = %+v/%q, %v", result, store.attempt.State, err)
	}
	if store.cleanupDeleted != 0 || store.cleanupFailureRecorded != 1 || store.count("finish") != 0 || store.count("publish") != 0 || gate.remote.cleanupDeleteCalls() != 1 {
		t.Fatalf("pending unauthorized cleanup: completed=%d failures=%d finish=%d publish=%d delete=%d", store.cleanupDeleted, store.cleanupFailureRecorded, store.count("finish"), store.count("publish"), gate.remote.cleanupDeleteCalls())
	}
}

func TestOriginValidationReconcilesAlreadyDeletedCredentialAfterDeleteError(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("delete-already-committed")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	gate := newValidationCandidateGate(t, candidate, validationRemoteDeleteUnauthorized)
	gate.remote.eventHook = func(name string) {
		switch name {
		case "user":
			store.record("verify")
		case "delete":
			store.record("remote_delete")
			store.markValidationCleanupDeleted(validationCleanupAuthority(candidate, store.attempt.ID))
		}
	}
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollCompleted || !result.Succeeded {
		t.Fatalf("already-deleted reconciliation result=%+v, %v", result, err)
	}
	if !store.deletedState || store.cleanupDeleted != 0 || store.cleanupFailureRecorded != 0 ||
		gate.remote.cleanupDeleteCalls() != 1 || gate.remote.deleteCalls() != 0 {
		t.Fatalf("reconciliation state=%t completion=%d failures=%d cleanup-deletes=%d candidate-deletes=%d",
			store.deletedState, store.cleanupDeleted, store.cleanupFailureRecorded, gate.remote.cleanupDeleteCalls(), gate.remote.deleteCalls())
	}
	if store.count("finish") != 1 || store.count("publish") != 1 || store.count("record") != 1 {
		t.Fatalf("reconciled terminal actions: finish=%d publish=%d record=%d", store.count("finish"), store.count("publish"), store.count("record"))
	}
	events := store.events()
	if indexOf(events, "verify") < 0 || indexOf(events, "remote_delete") < indexOf(events, "verify") ||
		indexOf(events, "reconcile_deleted") < indexOf(events, "remote_delete") ||
		indexOf(events, "finish") < indexOf(events, "reconcile_deleted") || indexOf(events, "publish") < indexOf(events, "finish") {
		t.Fatalf("reconciliation bypassed verify/delete/readback/finish/publication ordering: %v", events)
	}
}

func TestOriginValidationReconcilesLostCleanupCompletionCommit(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("completion-reconcile")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	store.completeErr = errors.New("synthetic lost commit response")
	store.completeCommittedOnError = true
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollCompleted || !result.Succeeded || store.cleanupDeleted != 1 || store.count("publish") != 1 {
		t.Fatalf("completion reconciliation result=%+v completed=%d published=%d err=%v", result, store.cleanupDeleted, store.count("publish"), err)
	}
}

func TestOriginValidationResolveFailureLeavesPersistedObligationWithoutCandidateDelete(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("resolve-failure")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	store.resolveErr = errors.New("synthetic claim-resolution failure")
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollUnavailable || store.attempt.State != identity.OriginValidationAbandoned {
		t.Fatalf("resolution failure result/state = %+v/%q, %v", result, store.attempt.State, err)
	}
	if gate.remote.pollCalls() != 1 || gate.remote.cleanupDeleteCalls() != 0 || gate.remote.deleteCalls() != 0 || store.count("finish") != 0 || store.count("publish") != 0 {
		t.Fatalf("resolution failure work: poll=%d cleanup-delete=%d candidate-delete=%d finish=%d publish=%d", gate.remote.pollCalls(), gate.remote.cleanupDeleteCalls(), gate.remote.deleteCalls(), store.count("finish"), store.count("publish"))
	}
}

func TestOriginValidationCleanupCanFinishAfterCandidateAuthorityIsLostWithoutPublication(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("candidate-paused-after-delete")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	store.finishErr = identity.ErrConflict // Simulates pause/cancellation at the publication authority fence.
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollUnavailable || store.cleanupDeleted != 1 || gate.remote.cleanupDeleteCalls() != 1 {
		t.Fatalf("lost candidate authority result=%+v cleanup=%d remote-delete=%d err=%v", result, store.cleanupDeleted, gate.remote.cleanupDeleteCalls(), err)
	}
	if store.count("publish") != 0 || store.attempt.State == identity.OriginValidationPublishedSucceeded || store.attempt.State == identity.OriginValidationPublishedFailed {
		t.Fatalf("lost candidate authority published=%d state=%q", store.count("publish"), store.attempt.State)
	}
}

func TestOriginValidationDeletesJournaledCredentialAfterVerifyAuthorityIsLost(t *testing.T) {
	for _, testCase := range []struct {
		name string
		lose func(*testing.T, context.CancelFunc, *validationCandidateGateFake)
	}{
		{
			name: "poll context cancelled",
			lose: func(_ *testing.T, cancel context.CancelFunc, _ *validationCandidateGateFake) { cancel() },
		},
		{
			name: "candidate binding closed",
			lose: func(t *testing.T, _ context.CancelFunc, gate *validationCandidateGateFake) {
				t.Helper()
				if err := gate.binding.Close(); err != nil {
					t.Fatalf("close candidate binding: %v", err)
				}
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := validationCandidateForTest()
			actor := validationActorForTest("authority-lost-before-verify-" + testCase.name)
			store := newValidationStore()
			store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
			store.attempt.RequestID = actor.RequestID
			store.poll = identity.AcquiredOriginValidationPoll{
				AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
				PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
			}
			gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			store.persistHook = func() { testCase.lose(t, cancel, gate) }
			coordinator := newValidationCoordinatorForTest(t, store, gate)

			result, err := coordinator.Poll(ctx, actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
			if err != nil || result.State != OriginValidationPollUnavailable || store.attempt.State != identity.OriginValidationAbandoned {
				t.Fatalf("lost verification authority result/state=%+v/%q, %v", result, store.attempt.State, err)
			}
			if store.count("persist") != 1 || store.cleanupDeleted != 1 || !store.deletedState ||
				gate.remote.cleanupDeleteCalls() != 1 || gate.remote.deleteCalls() != 0 ||
				store.count("finish") != 0 || store.count("publish") != 0 || store.cleanupFailureRecorded != 0 {
				t.Fatalf("lost-authority cleanup: persist=%d complete=%d deleted=%t cleanup-delete=%d candidate-delete=%d finish=%d publish=%d failures=%d",
					store.count("persist"), store.cleanupDeleted, store.deletedState, gate.remote.cleanupDeleteCalls(), gate.remote.deleteCalls(),
					store.count("finish"), store.count("publish"), store.cleanupFailureRecorded)
			}
			if gate.remote.count("cleanup_delete_context_expired") != 0 {
				t.Fatalf("cleanup DELETE received a cancelled context %d times", gate.remote.count("cleanup_delete_context_expired"))
			}
			if testCase.name == "poll context cancelled" && gate.remote.count("user") != 0 {
				t.Fatalf("cancelled VerifyAccount reached the fake remote %d times", gate.remote.count("user"))
			}
			if testCase.name == "candidate binding closed" && !gate.binding.isClosed() {
				t.Fatal("candidate binding was not closed before VerifyAccount")
			}
		})
	}
}

func TestOriginValidationDeleteUsesSharedRemoteSemaphore(t *testing.T) {
	candidate := validationCandidateForTest()
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, newValidationStore(), gate)
	coordinator.slots <- struct{}{}
	deletionContext, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	deletionErr := coordinator.deleteAppPassword(deletionContext, gate.binding, Credentials{
		LoginName: "nc-user", AppPassword: []byte(strings.Repeat("s", 16)),
	})
	cancel()
	<-coordinator.slots
	if deletionErr == nil {
		t.Fatal("delete unexpectedly acquired an occupied remote semaphore")
	}
	if got := gate.remote.deleteCalls(); got != 0 {
		t.Fatalf("remote deletes after semaphore acquisition failure = %d, want 0", got)
	}
}

func TestOriginValidationCleanupJournalFailureDeletesAndAbandonsWithoutPublication(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("cleanup-failure")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	store.attempt.RequestID = actor.RequestID
	store.poll = identity.AcquiredOriginValidationPoll{
		AttemptID: store.attempt.ID, ClaimID: validationClaimID, PollURL: candidate.CanonicalOrigin + "/login/v2/poll",
		PollToken: []byte(strings.Repeat("p", 32)), ExpiresAt: time.Now().Add(time.Minute),
	}
	store.persistErr = errors.New("journal unavailable")
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollUnavailable {
		t.Fatalf("cleanup failure poll = %+v, %v", result, err)
	}
	if got := store.count("persist"); got != originValidationCleanupAttempts {
		t.Fatalf("cleanup journal attempts = %d, want %d", got, originValidationCleanupAttempts)
	}
	if gate.remote.deleteCalls() != 1 || store.count("abandon") != 1 || store.count("publish") != 0 {
		t.Fatalf("delete=%d abandon=%d publish=%d", gate.remote.deleteCalls(), store.count("abandon"), store.count("publish"))
	}
	if store.attempt.State != identity.OriginValidationAbandoned {
		t.Fatalf("attempt state = %q, want abandoned", store.attempt.State)
	}
}

func TestOriginValidationCancelUsesSecretAndNeverContactsRemote(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("cancel-request")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationPending)
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	if err := coordinator.Cancel(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret); err != nil {
		t.Fatal(err)
	}
	if store.count("cancel") != 1 || store.attempt.State != identity.OriginValidationCancelled {
		t.Fatalf("cancel calls=%d state=%q", store.count("cancel"), store.attempt.State)
	}
	if gate.bindCalls != 0 || gate.remote.startCalls() != 0 || gate.remote.pollCalls() != 0 || gate.remote.deleteCalls() != 0 {
		t.Fatalf("cancel contacted remote: binds=%d starts=%d polls=%d deletes=%d", gate.bindCalls, gate.remote.startCalls(), gate.remote.pollCalls(), gate.remote.deleteCalls())
	}
}

func TestOriginValidationReadyRecoveryPublishesWithoutRemoteIO(t *testing.T) {
	candidate := validationCandidateForTest()
	actor := validationActorForTest("ready-recovery")
	store := newValidationStore()
	store.attempt = validationAttempt(candidate, identity.OriginValidationReadySucceeded)
	store.attempt.ProofDigest = strings.Repeat("e", 64)
	gate := newValidationCandidateGate(t, candidate, validationRemoteReady)
	coordinator := newValidationCoordinatorForTest(t, store, gate)

	result, err := coordinator.Poll(context.Background(), actor, candidate.OriginRevisionID, store.attempt.ID, validationBrowserSecret)
	if err != nil || result.State != OriginValidationPollCompleted || !result.Succeeded {
		t.Fatalf("ready recovery = %+v, %v", result, err)
	}
	if gate.bindCalls != 0 || gate.remote.startCalls() != 0 || gate.remote.pollCalls() != 0 || gate.remote.deleteCalls() != 0 {
		t.Fatalf("ready recovery contacted remote: binds=%d starts=%d polls=%d deletes=%d", gate.bindCalls, gate.remote.startCalls(), gate.remote.pollCalls(), gate.remote.deleteCalls())
	}
	if store.count("publish") != 1 || store.count("record") != 1 || store.attempt.State != identity.OriginValidationPublishedSucceeded {
		t.Fatalf("recovery publication=%d record=%d state=%q", store.count("publish"), store.count("record"), store.attempt.State)
	}
}

type validationRemoteMode int

const (
	validationRemoteReady validationRemoteMode = iota
	validationRemotePending
	validationRemotePollFailure
	validationRemoteVerifyFailure
	validationRemoteVerifyTimeout
	validationRemoteVerifyServerFailure
	validationRemotePollBlocked
	validationRemoteDeleteFailure
	validationRemoteDeleteUnauthorized
)

type validationRemote struct {
	mu              sync.Mutex
	mode            validationRemoteMode
	counts          map[string]int
	eventHook       func(string)
	candidateClosed bool
	pollEntered     chan struct{}
	pollRelease     chan struct{}
	pollOnce        sync.Once
}

func (remote *validationRemote) cleanupDelete(ctx context.Context) error {
	if ctx == nil || ctx.Err() != nil {
		remote.mu.Lock()
		remote.counts["cleanup_delete_context_expired"]++
		remote.mu.Unlock()
		if ctx != nil {
			return ctx.Err()
		}
		return errors.New("cleanup context is required")
	}
	remote.mu.Lock()
	remote.counts["cleanup_delete"]++
	mode := remote.mode
	hook := remote.eventHook
	remote.mu.Unlock()
	if hook != nil {
		hook("delete")
	}
	if mode == validationRemoteDeleteFailure {
		return errors.New("synthetic delete failure")
	}
	if mode == validationRemoteDeleteUnauthorized {
		return ErrUnauthorized
	}
	return nil
}

func newValidationCandidateGate(t *testing.T, candidate nextcloudorigin.CandidateFence, mode validationRemoteMode) *validationCandidateGateFake {
	t.Helper()
	remote := &validationRemote{mode: mode, counts: make(map[string]int)}
	client, err := newLegacyClient(candidate.CanonicalOrigin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client.httpClient.Transport = validationRoundTripper{remote: remote}
	return &validationCandidateGateFake{candidate: candidate, remote: remote, binding: &CandidateBinding{client: client, Fence: candidate}}
}

func (remote *validationRemote) count(name string) int {
	remote.mu.Lock()
	defer remote.mu.Unlock()
	return remote.counts[name]
}

func (remote *validationRemote) startCalls() int         { return remote.count("start") }
func (remote *validationRemote) pollCalls() int          { return remote.count("poll") }
func (remote *validationRemote) deleteCalls() int        { return remote.count("delete") }
func (remote *validationRemote) cleanupDeleteCalls() int { return remote.count("cleanup_delete") }

type validationRoundTripper struct{ remote *validationRemote }

func (transport validationRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	remote := transport.remote
	remote.mu.Lock()
	if remote.candidateClosed {
		remote.counts["candidate_closed_reject"]++
		remote.mu.Unlock()
		return nil, errors.New("candidate binding is closed")
	}
	name := "unexpected"
	switch {
	case request.Method == http.MethodPost && request.URL.Path == "/index.php/login/v2":
		name = "start"
	case request.Method == http.MethodPost && request.URL.Path == "/login/v2/poll":
		name = "poll"
	case request.Method == http.MethodGet && request.URL.Path == "/ocs/v2.php/cloud/user":
		name = "user"
	case request.Method == "PROPFIND" && strings.HasPrefix(request.URL.Path, "/remote.php/dav/files/"):
		name = "dav"
	case request.Method == http.MethodGet && request.URL.Path == "/ocs/v2.php/cloud/capabilities":
		name = "capabilities"
	case request.Method == http.MethodDelete && request.URL.Path == "/ocs/v2.php/core/apppassword":
		name = "delete"
	}
	remote.counts[name]++
	mode := remote.mode
	hook := remote.eventHook
	remote.mu.Unlock()
	if hook != nil {
		hook(name)
	}

	switch name {
	case "start":
		return validationResponse(http.StatusOK, `{"poll":{"token":"pppppppppppppppppppppppppppppppp","endpoint":"https://cloud.example.test/login/v2/poll"},"login":"https://cloud.example.test/login/v2/flow"}`), nil
	case "poll":
		if mode == validationRemotePollBlocked {
			remote.pollOnce.Do(func() { close(remote.pollEntered) })
			<-remote.pollRelease
			return validationResponse(http.StatusNotFound, ""), nil
		}
		if mode == validationRemotePending {
			return validationResponse(http.StatusNotFound, ""), nil
		}
		if mode == validationRemotePollFailure {
			return validationResponse(http.StatusOK, "{"), nil
		}
		return validationResponse(http.StatusOK, `{"server":"https://cloud.example.test","loginName":"nc-user","appPassword":"ssssssssssssssss"}`), nil
	case "user":
		if mode == validationRemoteVerifyFailure {
			return validationResponse(http.StatusUnauthorized, ""), nil
		}
		if mode == validationRemoteVerifyTimeout {
			return nil, context.DeadlineExceeded
		}
		if mode == validationRemoteVerifyServerFailure {
			return validationResponse(http.StatusServiceUnavailable, ""), nil
		}
		return validationResponse(http.StatusOK, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{"id":"nc-user","display-name":"NC User","email":"nc@example.test"}}}`), nil
	case "dav":
		if mode == validationRemoteVerifyFailure {
			return validationResponse(http.StatusUnauthorized, ""), nil
		}
		return validationResponse(http.StatusMultiStatus, ""), nil
	case "capabilities":
		if mode == validationRemoteVerifyFailure {
			return validationResponse(http.StatusUnauthorized, ""), nil
		}
		return validationResponse(http.StatusOK, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{"version":{"major":30},"capabilities":{"files":{"undelete":true,"delete_from_trash":false}}}}}`), nil
	case "delete":
		if mode == validationRemoteDeleteFailure {
			return validationResponse(http.StatusServiceUnavailable, ""), nil
		}
		return validationResponse(http.StatusOK, `{"ocs":{"meta":{"status":"ok","statuscode":200},"data":{}}}`), nil
	default:
		return nil, errors.New("unexpected validation fake request")
	}
}

func (transport validationRoundTripper) CloseIdleConnections() {
	transport.remote.mu.Lock()
	transport.remote.candidateClosed = true
	transport.remote.mu.Unlock()
}

func validationResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

type validationCandidateGateFake struct {
	candidate nextcloudorigin.CandidateFence
	binding   *CandidateBinding
	remote    *validationRemote
	bindCalls int
}

type validationCleanupGateFake struct{ remote *validationRemote }

type validationCleanupBindingFake struct{ remote *validationRemote }

func (gate *validationCleanupGateFake) Bind(_ context.Context, claim identity.ValidationCleanupClaim) (ValidationCleanupBinding, error) {
	if gate == nil || gate.remote == nil || len(claim.AppPassword) < 16 {
		return nil, ErrOriginUnavailable
	}
	return &validationCleanupBindingFake{remote: gate.remote}, nil
}

func (binding *validationCleanupBindingFake) Delete(ctx context.Context) error {
	return binding.remote.cleanupDelete(ctx)
}

func (*validationCleanupBindingFake) Close() error { return nil }

func (gate *validationCandidateGateFake) Resolve(context.Context, string) (nextcloudorigin.CandidateFence, error) {
	return gate.candidate, nil
}

func (gate *validationCandidateGateFake) Bind(context.Context, nextcloudorigin.CandidateFence) (*CandidateBinding, error) {
	gate.bindCalls++
	return gate.binding, nil
}

type validationPublisherFake struct {
	store *validationStoreFake
}

func (publisher *validationPublisherFake) PublishValidation(_ context.Context, actor nextcloudorigin.Actor, expected nextcloudorigin.ExpectedAuthority, input nextcloudorigin.ValidationInput) (nextcloudorigin.AdministratorStatus, error) {
	publisher.store.mu.Lock()
	defer publisher.store.mu.Unlock()
	publisher.store.eventsLog = append(publisher.store.eventsLog, "publish")
	publisher.store.publishedActor = actor
	publisher.store.publishedExpected = expected
	publisher.store.publishedInput = input
	return nextcloudorigin.AdministratorStatus{}, nil
}

type validationStoreFake struct {
	mu                       sync.Mutex
	attempt                  identity.OriginValidationAttempt
	claimHeld                bool
	found                    bool
	poll                     identity.AcquiredOriginValidationPoll
	persistErr               error
	persistHook              func()
	cleanupDeleted           int
	deletedState             bool
	deletedStateAuthority    identity.ValidationCleanupAuthority
	resolveErr               error
	completeErr              error
	completeCommittedOnError bool
	finishErr                error
	cleanupFailureRecorded   int
	eventsLog                []string
	publishedActor           nextcloudorigin.Actor
	publishedExpected        nextcloudorigin.ExpectedAuthority
	publishedInput           nextcloudorigin.ValidationInput
}

func newValidationStore() *validationStoreFake { return &validationStoreFake{} }

func (store *validationStoreFake) FindNextcloudOriginValidationAttemptByRequest(context.Context, nextcloudorigin.Actor) (identity.OriginValidationAttempt, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if !store.found {
		return identity.OriginValidationAttempt{}, false, nil
	}
	attempt := store.attempt
	attempt.Replayed = true
	return attempt, true, nil
}

func (store *validationStoreFake) ReadNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, string) (identity.OriginValidationAttempt, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.attempt, nil
}

func (store *validationStoreFake) ReserveNextcloudOriginValidationAttempt(_ context.Context, actor nextcloudorigin.Actor, candidate nextcloudorigin.CandidateFence) (identity.OriginValidationAttemptReservation, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "reserve")
	if store.attempt.ID == "" {
		store.attempt = validationAttempt(candidate, identity.OriginValidationStarting)
		store.attempt.RequestID = actor.RequestID
	}
	store.found = true
	return identity.OriginValidationAttemptReservation{Attempt: store.attempt, BrowserSecret: validationBrowserSecret}, nil
}

func (store *validationStoreFake) AttachNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, identity.OriginValidationPollEnvelope) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "attach")
	store.attempt.State = identity.OriginValidationPending
	return nil
}

func (store *validationStoreFake) AcquireNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, string) (identity.AcquiredOriginValidationPoll, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "acquire")
	if store.claimHeld {
		return identity.AcquiredOriginValidationPoll{}, identity.ErrConflict
	}
	store.claimHeld = true
	return store.poll, nil
}

func (store *validationStoreFake) ReleaseNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "release")
	store.claimHeld = false
	return nil
}

func (store *validationStoreFake) PersistNextcloudOriginValidationCleanup(context.Context, nextcloudorigin.Actor, string, string, identity.OriginValidationCleanupInput) (string, error) {
	store.mu.Lock()
	store.eventsLog = append(store.eventsLog, "persist")
	if store.persistErr != nil {
		err := store.persistErr
		store.mu.Unlock()
		return "", err
	}
	hook := store.persistHook
	store.mu.Unlock()
	if hook != nil {
		hook()
	}
	return validationCleanupID, nil
}

func (store *validationStoreFake) ResolveNextcloudOriginValidationCleanup(_ context.Context, attemptID, cleanupID, claimID string) (identity.ValidationCleanupClaim, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "resolve")
	if store.resolveErr != nil || attemptID != store.attempt.ID || cleanupID != validationCleanupID || claimID != validationClaimID {
		return identity.ValidationCleanupClaim{}, identity.ErrConflict
	}
	password := []byte(strings.Repeat("s", 16))
	digest := sha256.Sum256(password)
	return identity.ValidationCleanupClaim{Authority: identity.ValidationCleanupAuthority{
		CleanupID: cleanupID, AttemptID: attemptID, LoginName: "nc-user", SecretHash: hex.EncodeToString(digest[:]), Candidate: store.attempt.Candidate,
	}, ClaimID: claimID, ExpiresAt: time.Now().Add(5 * time.Minute), AppPassword: password}, nil
}

func (store *validationStoreFake) CompleteNextcloudOriginValidationCleanup(_ context.Context, authority identity.ValidationCleanupAuthority, _ string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "delete")
	if store.completeErr != nil {
		if store.completeCommittedOnError {
			store.cleanupDeleted++
			store.deletedState = true
			store.deletedStateAuthority = authority
		}
		return store.completeErr
	}
	store.cleanupDeleted++
	store.deletedState = true
	store.deletedStateAuthority = authority
	return nil
}

func (store *validationStoreFake) RecordNextcloudOriginValidationCleanupFailure(context.Context, identity.ValidationCleanupAuthority, string, string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "cleanup_failure")
	store.cleanupFailureRecorded++
	return nil
}

func (store *validationStoreFake) NextcloudOriginValidationCleanupDeleted(_ context.Context, authority identity.ValidationCleanupAuthority) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "reconcile_deleted")
	return store.deletedState && store.deletedStateAuthority == authority, nil
}

func (store *validationStoreFake) markValidationCleanupDeleted(authority identity.ValidationCleanupAuthority) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.deletedState = true
	store.deletedStateAuthority = authority
}

func validationCleanupAuthority(candidate nextcloudorigin.CandidateFence, attemptID string) identity.ValidationCleanupAuthority {
	password := []byte(strings.Repeat("s", 16))
	digest := sha256.Sum256(password)
	return identity.ValidationCleanupAuthority{
		CleanupID: validationCleanupID, AttemptID: attemptID, LoginName: "nc-user",
		SecretHash: hex.EncodeToString(digest[:]), Candidate: candidate,
	}
}

func (binding *CandidateBinding) isClosed() bool {
	binding.mu.Lock()
	defer binding.mu.Unlock()
	return binding.closed
}

func indexOf(values []string, value string) int {
	for index, candidate := range values {
		if candidate == value {
			return index
		}
	}
	return -1
}

func (store *validationStoreFake) FinishNextcloudOriginValidationAttempt(_ context.Context, _ nextcloudorigin.Actor, _ nextcloudorigin.CandidateFence, _ string, _ string, succeeded bool, proof string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "finish")
	if store.finishErr != nil {
		return store.finishErr
	}
	if succeeded {
		store.attempt.State = identity.OriginValidationReadySucceeded
		store.attempt.ProofDigest = proof
	} else {
		store.attempt.State = identity.OriginValidationReadyFailed
		store.attempt.ProofDigest = ""
	}
	return nil
}

func (store *validationStoreFake) RecordNextcloudOriginValidationPublication(context.Context, nextcloudorigin.Actor, string, bool) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "record")
	if store.attempt.State == identity.OriginValidationReadySucceeded {
		store.attempt.State = identity.OriginValidationPublishedSucceeded
	} else {
		store.attempt.State = identity.OriginValidationPublishedFailed
	}
	return nil
}

func (store *validationStoreFake) CancelNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string, string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "cancel")
	store.attempt.State = identity.OriginValidationCancelled
	return nil
}

func (store *validationStoreFake) AbandonNextcloudOriginValidationAttempt(context.Context, nextcloudorigin.Actor, nextcloudorigin.CandidateFence, string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, "abandon")
	store.attempt.State = identity.OriginValidationAbandoned
	return nil
}

func (store *validationStoreFake) ExpireNextcloudOriginValidationAttempts(context.Context, int) (int, error) {
	return 0, nil
}

func (store *validationStoreFake) events() []string {
	store.mu.Lock()
	defer store.mu.Unlock()
	return append([]string(nil), store.eventsLog...)
}

func (store *validationStoreFake) record(event string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.eventsLog = append(store.eventsLog, event)
}

func (store *validationStoreFake) count(event string) int {
	count := 0
	for _, got := range store.events() {
		if got == event {
			count++
		}
	}
	return count
}

func newValidationCoordinatorForTest(t *testing.T, store *validationStoreFake, gate *validationCandidateGateFake) *OriginValidationCoordinator {
	t.Helper()
	coordinator, err := NewOriginValidationCoordinator(store, &validationPublisherFake{store: store}, gate, &validationCleanupGateFake{remote: gate.remote}, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

func validationCandidateForTest() nextcloudorigin.CandidateFence {
	return nextcloudorigin.CandidateFence{Fence: nextcloudorigin.Fence{
		OriginID: "00000000-0000-4000-8000-0000000000a1", OriginRevisionID: validationRevisionID,
		LifecycleRevisionID: "00000000-0000-4000-8000-0000000000b1", LifecycleGeneration: 3,
		AuthorityGeneration: 7, AuthorityGenerationID: "00000000-0000-4000-8000-0000000000c1",
		AuthorityDigest: strings.Repeat("a", 64), DefinitionDigest: strings.Repeat("d", 64),
		CanonicalOrigin: "https://cloud.example.test", NetworkPolicy: nextcloudorigin.NetworkPublic,
		State: nextcloudorigin.LifecycleStaged, ValidationState: nextcloudorigin.ValidationUnvalidated,
	}}
}

func validationExpected(candidate nextcloudorigin.CandidateFence) nextcloudorigin.ExpectedAuthority {
	return nextcloudorigin.ExpectedAuthority{Generation: candidate.AuthorityGeneration, GenerationID: candidate.AuthorityGenerationID, Digest: candidate.AuthorityDigest}
}

func validationAttempt(candidate nextcloudorigin.CandidateFence, state identity.OriginValidationAttemptState) identity.OriginValidationAttempt {
	return identity.OriginValidationAttempt{ID: validationAttemptID, Candidate: candidate, State: state, ExpiresAt: time.Now().Add(time.Minute), RequestID: "stored-request"}
}

func validationActorForTest(requestID string) nextcloudorigin.Actor {
	return nextcloudorigin.Actor{UserID: "00000000-0000-4000-8000-0000000000d1", SessionID: "00000000-0000-4000-8000-0000000000e1", RequestID: requestID}
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

const (
	validationRevisionID    = "00000000-0000-4000-8000-000000000011"
	validationAttemptID     = "00000000-0000-4000-8000-000000000021"
	validationClaimID       = "00000000-0000-4000-8000-000000000031"
	validationCleanupID     = "00000000-0000-4000-8000-000000000041"
	validationBrowserSecret = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
)

var _ candidateValidationGate = (*validationCandidateGateFake)(nil)
var _ OriginValidationStore = (*validationStoreFake)(nil)
var _ OriginValidationPublisher = (*validationPublisherFake)(nil)
