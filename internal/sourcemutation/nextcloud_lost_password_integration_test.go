//go:build integration

package sourcemutation

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/lukaszliniewicz/carlina-gallery/internal/encryptionkey"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
)

// A trash or restore whose answer got lost needs the password of the account to
// learn what happened. These are the two ways to lose that password.
func TestALostPasswordDoesNotHoldAPhotoForEver(t *testing.T) {
	const newAddress = "https://new.example.test"
	ways := map[string]func(*testing.T, context.Context, *pgxpool.Pool, *identity.Repository) string{
		"forget-secrets": func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, _ *identity.Repository) string {
			if _, err := encryptionkey.Forget(ctx, pool, func(context.Context, pgx.Tx) error { return nil }); err != nil {
				t.Fatal(err)
			}
			return "https://nextcloud.example.test"
		},
		"another address": func(t *testing.T, ctx context.Context, pool *pgxpool.Pool, accounts *identity.Repository) string {
			if err := pgx.BeginFunc(ctx, pool, func(transaction pgx.Tx) error {
				if err := testsupport.SaveNextcloudServer(ctx, transaction, newAddress); err != nil {
					return err
				}
				return accounts.MoveNextcloudAccounts(ctx, transaction, newAddress, false)
			}); err != nil {
				t.Fatal(err)
			}
			return newAddress
		},
	}
	for way, losePassword := range ways {
		for _, operation := range []Operation{Trash, Restore} {
			for _, end := range []struct {
				name             string
				reconnect, trace bool
				wantRemote       string
			}{
				{"connected again, Nextcloud did it", true, true, "verified"},
				{"connected again, Nextcloud did not do it", true, false, "not_applied"},
				{"disconnected", false, false, "given_up"},
			} {
				t.Run(fmt.Sprintf("%s, %s, %s", way, operation, end.name), func(t *testing.T) {
					ctx, pool, repository, jobRepository := openMutationAcceptance(t)
					photo := insertNextcloudMutationFixture(t, ctx, pool, "lost-password")
					accounts := openAccounts(t, pool)
					operations := photoOperations{t: t, ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, photo: photo}
					before, after := Active, Trashed
					if operation == Restore {
						operations.run(operations.request(Trash), holdTerminalAdapter{})
						before, after = Trashed, Active
					}
					mutation := operations.request(operation)
					operations.run(mutation, &acceptanceNextcloudAdapter{executeErr: ErrRemoteTruthUncertain})
					assertNextcloudRemoteState(t, ctx, pool, mutation, "reconcile_required")

					address := losePassword(t, ctx, pool, accounts)
					nextcloud := accountAdapter{accounts: accounts, trace: end.trace}
					operations.run(mutation, nextcloud)
					assertNextcloudRemoteState(t, ctx, pool, mutation, "reconcile_required")

					session := identity.Session{ID: photo.Actor.SessionID, User: identity.User{ID: photo.UserID}}
					if end.reconnect {
						reconnect(t, ctx, pool, accounts, session, photo, address)
						letTheRequestAge(t, ctx, pool, mutation)
					} else if err := accounts.RevokeNextcloudConnector(ctx, session, photo.ConnectorID, "lost-password"); err != nil {
						t.Fatalf("disconnect: %v", err)
					}
					operations.run(mutation, nextcloud)
					assertNextcloudRemoteState(t, ctx, pool, mutation, end.wantRemote)

					want := before
					if end.trace {
						want = after
					}
					if state := directLifecycleState(t, ctx, pool, photo.AssetID); state.state != string(want) {
						t.Fatalf("the photo is %s, want %s", state.state, want)
					}
					var held, unfinished int
					if err := pool.QueryRow(ctx, `
						SELECT (SELECT count(*) FROM carlina.nextcloud_mutation_credential_holds WHERE released_at IS NULL),
							(SELECT count(*) FROM carlina.jobs WHERE kind = 'source.mutation' AND state <> 'succeeded')`).Scan(&held, &unfinished); err != nil {
						t.Fatal(err)
					}
					if held != 0 || unfinished != 0 {
						t.Fatalf("%d passwords are still held and %d jobs still wait", held, unfinished)
					}

					if !end.reconnect {
						reconnect(t, ctx, pool, accounts, session, photo, address)
						return
					}
					// The photo can be used as before, and so can the account.
					if now := directLifecycleState(t, ctx, pool, photo.AssetID); now.state != string(want) {
						t.Fatalf("the photo is %s, want %s", now.state, want)
					}
					if want == Trashed {
						operations.run(operations.request(Restore), holdTerminalAdapter{})
					}
					if err := accounts.RevokeNextcloudConnector(ctx, session, photo.ConnectorID, "lost-password"); err != nil {
						t.Fatalf("disconnect afterwards: %v", err)
					}
				})
			}
		}
	}
}

// A request that has not been sent yet is taken back, although the account has
// a password again.
func TestALostPasswordCancelsARequestThatWasNotSent(t *testing.T) {
	ctx, pool, repository, jobRepository := openMutationAcceptance(t)
	photo := insertNextcloudMutationFixture(t, ctx, pool, "not-sent")
	accounts := openAccounts(t, pool)
	operations := photoOperations{t: t, ctx: ctx, pool: pool, repository: repository, jobs: jobRepository, photo: photo}
	mutation := operations.request(Trash)
	if _, err := encryptionkey.Forget(ctx, pool, func(context.Context, pgx.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	session := identity.Session{ID: photo.Actor.SessionID, User: identity.User{ID: photo.UserID}}
	reconnect(t, ctx, pool, accounts, session, photo, "https://nextcloud.example.test")
	processor, err := NewProcessor(repository, accountAdapter{accounts: accounts, trace: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		job := claimNextcloudMutationJob(t, ctx, pool, jobRepository, mutation, "not-sent")
		if err := processor.ProcessSourceMutation(ctx, job); err == nil {
			t.Fatal("the request was sent with another password")
		}
		if _, err := processor.FailSourceMutation(ctx, job, jobs.Failure{Code: "source.mutation_failed", Message: "refused", Retryable: true}); err != nil {
			t.Fatal(err)
		}
	}
	assertNextcloudRemoteState(t, ctx, pool, mutation, "not_sent")
	if state := directLifecycleState(t, ctx, pool, photo.AssetID); state.state != string(Active) {
		t.Fatalf("the photo is %s, want active", state.state)
	}
}

// accountAdapter asks Nextcloud with the password that the account has, as
// package source does. Nextcloud either did what it was asked, or shows no trace.
type accountAdapter struct {
	holdTerminalAdapter
	accounts *identity.Repository
	trace    bool
}

func (adapter accountAdapter) PreflightAndExecuteNextcloudMutation(ctx context.Context, request NextcloudMutationRequest,
	markStarted func(context.Context) error,
) (NextcloudMutationExecution, error) {
	credential, err := adapter.accounts.LoadNextcloudCredentialForPinnedMutation(ctx, request.ConnectorID, request.CredentialID)
	if err != nil || credential.Replaced {
		return NextcloudMutationExecution{}, ErrRemoteTruthUncertain
	}
	return adapter.holdTerminalAdapter.PreflightAndExecuteNextcloudMutation(ctx, request, markStarted)
}

func (adapter accountAdapter) LookForNextcloudMutation(ctx context.Context, request NextcloudMutationRequest) (NextcloudMutationExecution, error) {
	credential, err := adapter.accounts.LoadNextcloudCredentialForPinnedMutation(ctx, request.ConnectorID, request.CredentialID)
	if err != nil {
		return NextcloudMutationExecution{}, ErrRemoteTruthUncertain
	}
	if !credential.Replaced || string(credential.AppPassword) != newAppPassword {
		return NextcloudMutationExecution{}, errors.New("not the new password of the account")
	}
	execution, err := adapter.holdTerminalAdapter.LookForNextcloudMutation(ctx, request)
	execution.Evidence.NotApplied = !adapter.trace
	return execution, err
}

const newAppPassword = "app-password-after-connecting-again"

func openAccounts(t *testing.T, pool *pgxpool.Pool) *identity.Repository {
	t.Helper()
	cipher, err := identity.NewCredentialCipher([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	hasher, err := identity.NewArgon2idHasher(identity.Argon2Parameters{
		Memory: 19 * 1024, Iterations: 2, Parallelism: 1, SaltLength: 16, KeyLength: 32,
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := identity.NewWithOptions(pool, hasher, identity.SessionPolicy{
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour,
		PasswordConcurrency: 1, LoginFailureLimit: 3, LoginLockDuration: time.Minute,
	}, identity.RepositoryOptions{CredentialCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}
	return accounts
}

type savedServer string

func (server savedServer) URL() string { return string(server) }

func (savedServer) Publish(context.Context, pgx.Tx) error { return nil }

func reconnect(t *testing.T, ctx context.Context, pool *pgxpool.Pool, accounts *identity.Repository, session identity.Session,
	photo nextcloudMutationFixture, address string,
) {
	t.Helper()
	server := savedServer(address)
	flow, secret, err := accounts.CreateNextcloudFlow(ctx, &session, server, address+"/login/v2/flow", address+"/login/v2/poll",
		[]byte("lost-password-poll-token-0123456789"), "lost-password")
	if err != nil {
		t.Fatal(err)
	}
	poll, err := accounts.AcquireNextcloudFlow(ctx, &session, flow.ID, secret)
	if err != nil {
		t.Fatal(err)
	}
	var subject string
	if err := pool.QueryRow(ctx, `SELECT external_subject FROM carlina.connector_accounts WHERE connector_account_id = $1::uuid`,
		photo.ConnectorID).Scan(&subject); err != nil {
		t.Fatal(err)
	}
	account, _, err := accounts.CompleteNextcloudFlow(ctx, server, poll, identity.NextcloudAccountInput{
		ServerURL: address, UserID: subject, LoginName: "person", Capabilities: map[string]any{"files": map[string]any{"undelete": true}},
	}, []byte(newAppPassword), "test", "lost-password")
	if err != nil || account.ID != photo.ConnectorID {
		t.Fatalf("connect again = %+v, %v, want account %s", account, err, photo.ConnectorID)
	}
}

// lookedUp is an operation whose answer got lost, so its password is needed.
func lookedUp(t *testing.T, label string) (operations photoOperations, accounts *identity.Repository, mutation string) {
	t.Helper()
	operations = openPhotoOperations(t, label)
	mutation = operations.request(Trash)
	operations.run(mutation, &acceptanceNextcloudAdapter{executeErr: ErrRemoteTruthUncertain})
	return operations, openAccounts(t, operations.pool), mutation
}

func (o photoOperations) credentialState() (state string) {
	o.t.Helper()
	if err := o.pool.QueryRow(o.ctx, `SELECT state FROM carlina.connector_credentials WHERE credential_id = $1::uuid`,
		o.photo.CredentialID).Scan(&state); err != nil {
		o.t.Fatal(err)
	}
	return state
}

// Somebody deletes the app password in Nextcloud and connects the account
// again. The old password is kept for the operation, but opens nothing.
func TestARejectedPasswordGivesWayToTheNewOne(t *testing.T) {
	operations, accounts, mutation := lookedUp(t, "rejected")
	ctx := operations.ctx
	forget := func(server NextcloudMutationPublication) error {
		return accounts.RecordRejectedNextcloudPassword(ctx, server, operations.photo.CredentialID)
	}
	if err := forget(testNextcloudMutationPublication{}); err != nil || operations.credentialState() != "active" {
		t.Fatalf("the password that the account still uses is %s, %v", operations.credentialState(), err)
	}
	session := identity.Session{ID: operations.photo.Actor.SessionID, User: identity.User{ID: operations.photo.UserID}}
	// The fixture has no password that could be opened, so connect twice.
	if _, err := operations.pool.Exec(ctx, `
		UPDATE carlina.connector_credentials SET state = 'superseded', revoked_at = clock_timestamp() WHERE credential_id = $1::uuid`,
		operations.photo.CredentialID); err != nil {
		t.Fatal(err)
	}
	reconnect(t, ctx, operations.pool, accounts, session, operations.photo, "https://nextcloud.example.test")

	if err := forget(failingTestNextcloudMutationPublication{err: errors.New("another address")}); err == nil || operations.credentialState() != "superseded" {
		t.Fatalf("after the answer of another server the password is %s, %v", operations.credentialState(), err)
	}
	if err := forget(testNextcloudMutationPublication{}); err != nil || operations.credentialState() != "revoked" {
		t.Fatalf("the rejected password is %s, %v", operations.credentialState(), err)
	}
	operations.run(mutation, accountAdapter{accounts: accounts, trace: true})
	operations.assertOutcome(mutation, outcome{state: Trashed, remote: "verified"})
}

// An operation that has been sent is looked up although the person can no longer
// sign in. One that waits is not sent any more.
func TestAnOperationOfASwitchedOffAccount(t *testing.T) {
	operations, accounts, mutation := lookedUp(t, "off")
	if _, err := operations.pool.Exec(operations.ctx, `
		UPDATE carlina.users SET state = 'disabled', disabled_at = clock_timestamp(), auth_revision = auth_revision + 1`); err != nil {
		t.Fatal(err)
	}
	session := identity.Session{ID: operations.photo.Actor.SessionID, User: identity.User{ID: operations.photo.UserID}}
	if err := accounts.RevokeNextcloudConnector(operations.ctx, session, operations.photo.ConnectorID, "off"); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("somebody who is switched off can disconnect the account: %v", err)
	}
	operations.run(mutation, holdTerminalAdapter{})
	operations.assertOutcome(mutation, outcome{state: Trashed, remote: "verified"})

	operations = openPhotoOperations(t, "off-waiting")
	mutation = operations.request(Trash)
	if _, err := operations.pool.Exec(operations.ctx, `
		UPDATE carlina.users SET state = 'disabled', disabled_at = clock_timestamp(), auth_revision = auth_revision + 1`); err != nil {
		t.Fatal(err)
	}
	nextcloud := &answeringNextcloud{answers: []error{nil}, publication: testNextcloudMutationPublication{}}
	processor, err := NewProcessor(operations.repository, nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, operations.ctx, operations.pool, operations.jobs, mutation, "off-waiting")
	if err := processor.ProcessSourceMutation(operations.ctx, job); !errors.Is(err, ErrGeneration) || nextcloud.sent != 0 {
		t.Fatalf("a move of somebody who is switched off = %v after %d requests", err, nextcloud.sent)
	}
	if _, err := processor.FailSourceMutation(operations.ctx, job, jobs.Failure{Code: "source.mutation_failed", Message: "failed"}); err != nil {
		t.Fatal(err)
	}
	operations.assertOutcome(mutation, outcome{state: Active, visible: true, reason: "source.execution_failed", remote: "not_sent"})
}

// Nobody can ask Nextcloud about an operation without the account. That must
// not keep a person from leaving, nor the password from being deleted.
func TestAnOperationEndsWithItsAccount(t *testing.T) {
	for name, leave := range map[string]func(photoOperations, *identity.Repository) error{
		"disconnected after Nextcloud rejected the password": func(o photoOperations, accounts *identity.Repository) error {
			if _, err := o.pool.Exec(o.ctx, `UPDATE carlina.connector_accounts SET state = 'reauthorization_required'`); err != nil {
				return err
			}
			session := identity.Session{ID: o.photo.Actor.SessionID, User: identity.User{ID: o.photo.UserID}}
			return accounts.RevokeNextcloudConnector(o.ctx, session, o.photo.ConnectorID, "leave")
		},
	} {
		t.Run(name, func(t *testing.T) {
			operations, accounts, mutation := lookedUp(t, "leave")
			if err := leave(operations, accounts); err != nil {
				t.Fatal(err)
			}
			operations.run(mutation, accountAdapter{accounts: accounts})
			operations.assertOutcome(mutation, outcome{state: Active, visible: false, reason: "source.outcome_unknown", remote: "given_up"})
			var waiting bool
			if err := operations.pool.QueryRow(operations.ctx, `
				SELECT state = 'superseded' AND NOT EXISTS (
					SELECT FROM carlina.nextcloud_mutation_credential_holds AS hold
					WHERE hold.credential_id = credential.credential_id AND hold.released_at IS NULL)
				FROM carlina.connector_credentials AS credential WHERE credential_id = $1::uuid`,
				operations.photo.CredentialID).Scan(&waiting); err != nil || !waiting {
				t.Fatalf("the password waits to be deleted from Nextcloud: %v, %v", waiting, err)
			}
		})
	}
}

// The account can be connected again between the look at it and the end of the
// operation. Nextcloud then still says what happened.
func TestAnOperationOutlivesAnAccountThatComesBack(t *testing.T) {
	operations, accounts, mutation := lookedUp(t, "comes-back")
	ctx, photo := operations.ctx, operations.photo
	session := identity.Session{ID: photo.Actor.SessionID, User: identity.User{ID: photo.UserID}}
	if _, err := operations.pool.Exec(ctx, `UPDATE carlina.connector_accounts SET state = 'reauthorization_required'`); err != nil {
		t.Fatal(err)
	}
	if err := accounts.RevokeNextcloudConnector(ctx, session, photo.ConnectorID, "comes-back"); err != nil {
		t.Fatal(err)
	}
	nextcloud := accountAdapter{accounts: accounts, trace: true}
	processor, err := NewProcessor(operations.repository, nextcloud)
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, ctx, operations.pool, operations.jobs, mutation, "comes-back")
	payload, err := decodePayload(job.Payload)
	if err != nil {
		t.Fatal(err)
	}
	request, _, err := processor.beginNextcloudRequest(ctx, job, mutation, payload.ExecutionGeneration)
	if err != nil || !request.Disconnected {
		t.Fatalf("the account is disconnected: %v, %v", request.Disconnected, err)
	}
	reconnect(t, ctx, operations.pool, accounts, session, photo, "https://nextcloud.example.test")
	if err := accounts.RecordRejectedNextcloudPassword(ctx, testNextcloudMutationPublication{}, photo.CredentialID); err != nil {
		t.Fatal(err)
	}
	if err := processor.giveUpNextcloudMutation(ctx, job, mutation, NextcloudMutationExecution{}); !errors.Is(err, ErrRemoteTruthUncertain) {
		t.Fatalf("giving up = %v, want %v", err, ErrRemoteTruthUncertain)
	}
	if err := processor.ProcessSourceMutation(ctx, job); err != nil {
		t.Fatal(err)
	}
	operations.assertOutcome(mutation, outcome{state: Trashed, remote: "verified"})
}

// A change of the address locks the folders and then the accounts, also those that are
// disconnected.
func TestGivingUpLocksTheFolderBeforeTheAccount(t *testing.T) {
	operations, accounts, mutation := lookedUp(t, "give-up-locks")
	ctx, photo := operations.ctx, operations.photo
	session := identity.Session{ID: photo.Actor.SessionID, User: identity.User{ID: photo.UserID}}
	if _, err := operations.pool.Exec(ctx, `UPDATE carlina.connector_accounts SET state = 'reauthorization_required'`); err != nil {
		t.Fatal(err)
	}
	if err := accounts.RevokeNextcloudConnector(ctx, session, photo.ConnectorID, "give-up-locks"); err != nil {
		t.Fatal(err)
	}
	processor, err := NewProcessor(operations.repository, accountAdapter{accounts: accounts, trace: true})
	if err != nil {
		t.Fatal(err)
	}
	job := claimNextcloudMutationJob(t, ctx, operations.pool, operations.jobs, mutation, "give-up-locks")
	move, err := operations.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer move.Rollback(ctx) //nolint:errcheck
	if _, err := move.Exec(ctx, `SELECT FROM carlina.source_bindings FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	gaveUp := make(chan error, 1)
	go func() { gaveUp <- processor.giveUpNextcloudMutation(ctx, job, mutation, NextcloudMutationExecution{}) }()
	for waiting := false; !waiting; time.Sleep(10 * time.Millisecond) {
		if err := operations.pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := move.Exec(ctx, `SELECT FROM carlina.connector_accounts FOR UPDATE NOWAIT`); err != nil {
		t.Errorf("the change of the address: %v", err)
	}
	if err := move.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-gaveUp; err != nil {
		t.Errorf("giving up: %v", err)
	}
}
