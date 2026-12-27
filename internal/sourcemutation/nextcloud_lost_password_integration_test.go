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
					generation, before, after := int64(0), Active, Trashed
					if operation == Restore {
						operations.run(operations.request(Trash, 0), holdTerminalAdapter{})
						generation, before, after = 2, Trashed, Active
					}
					mutation := operations.request(operation, generation)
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
					if status, err := repository.Status(ctx, photo.Actor, photo.AssetID); err != nil || status.LifecycleState != want {
						t.Fatalf("Status() = %+v, %v, want %s", status, err, want)
					}
					if want == Trashed {
						current := directLifecycleState(t, ctx, pool, photo.AssetID)
						operations.run(operations.request(Restore, current.generation), holdTerminalAdapter{})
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
	mutation := operations.request(Trash, 0)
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

func (adapter accountAdapter) ExecuteNextcloudMutation(ctx context.Context, request NextcloudMutationRequest) (NextcloudMutationExecution, error) {
	credential, err := adapter.accounts.LoadNextcloudCredentialForPinnedMutation(ctx, request.ConnectorID, request.CredentialID)
	if err != nil {
		return NextcloudMutationExecution{}, ErrRemoteTruthUncertain
	}
	if !credential.Replaced || string(credential.AppPassword) != newAppPassword {
		return NextcloudMutationExecution{}, errors.New("not the new password of the account")
	}
	execution, err := adapter.holdTerminalAdapter.ExecuteNextcloudMutation(ctx, request)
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
		IdleTimeout: 10 * time.Minute, AbsoluteTimeout: time.Hour, MapFilterTTL: 2 * time.Minute,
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
