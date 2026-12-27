//go:build integration

package source

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func assertPreparationAuthoritySharedPublicationWitnesses(t *testing.T, ctx context.Context,
	pool *pgxpool.Pool, fixture createGrantBindingLockFixture, objectID string,
) {
	t.Helper()
	var credentialID string
	if err := pool.QueryRow(ctx, `
		SELECT credential_id::text FROM carlina.connector_credentials
		WHERE connector_account_id = $1::uuid AND secret_kind = 'app_password' AND state = 'active'
		ORDER BY credential_id LIMIT 1`, fixture.connectorID).Scan(&credentialID); err != nil {
		t.Fatal(err)
	}
	writers := []struct {
		name  string
		query string
		args  []any
	}{
		{
			name: "membership",
			query: `UPDATE carlina.library_memberships SET state = state
				WHERE library_id = $1::uuid AND user_id = $2::uuid`,
			args: []any{fixture.libraryID, fixture.targetUserID},
		},
		{
			name:  "user",
			query: `UPDATE carlina.users SET state = state WHERE user_id = $1::uuid`,
			args:  []any{fixture.targetUserID},
		},
		{
			name:  "grant",
			query: `UPDATE carlina.source_grants SET state = state WHERE source_grant_id = $1::uuid`,
			args:  []any{fixture.bindingID},
		},
		{
			name:  "connector",
			query: `UPDATE carlina.connector_accounts SET state = state WHERE connector_account_id = $1::uuid`,
			args:  []any{fixture.connectorID},
		},
		{
			name:  "credential",
			query: `UPDATE carlina.connector_credentials SET state = state WHERE credential_id = $1::uuid`,
			args:  []any{credentialID},
		},
	}
	cases := []struct {
		name        string
		writerCount int
		action      func(context.Context, pgx.Tx) error
	}{
		{
			name: "snapshot", writerCount: 2,
			action: func(actionContext context.Context, transaction pgx.Tx) error {
				snapshot, err := fixture.sources.lockPreparationSnapshot(actionContext, transaction, fixture.bindingID, fixture.targetUserID)
				if err == nil && (snapshot.BindingID != fixture.bindingID || snapshot.Kind != "nextcloud_dav") {
					return fmt.Errorf("unexpected preparation snapshot binding=%q kind=%q", snapshot.BindingID, snapshot.Kind)
				}
				return err
			},
		},
		{
			name: "revalidation", writerCount: 5,
			action: func(actionContext context.Context, transaction pgx.Tx) error {
				locked := lockedPreparation{BindingID: fixture.bindingID, RequestedBy: fixture.targetUserID}
				// Production lockPreparationBatch already holds this binding lock
				// before revalidating the read-only authorization witnesses.
				if err := transaction.QueryRow(actionContext, `
					SELECT kind, authority_revision FROM carlina.source_bindings
					WHERE source_binding_id = $1::uuid FOR UPDATE`, fixture.bindingID).Scan(
					&locked.Kind, &locked.AuthorityRevision); err != nil {
					return err
				}
				return fixture.sources.revalidatePreparationAuthority(actionContext, transaction, locked)
			},
		},
		{
			name: "authorize access", writerCount: 5,
			action: func(actionContext context.Context, transaction pgx.Tx) error {
				libraryID, err := fixture.sources.authorizePreparationAccess(actionContext, transaction, fixture.bindingID, fixture.targetUserID, true)
				if err == nil && libraryID != fixture.libraryID {
					return fmt.Errorf("unexpected authorized library %q", libraryID)
				}
				return err
			},
		},
		{
			name: "direct materialization", writerCount: 5,
			action: func(actionContext context.Context, transaction pgx.Tx) error {
				result, err := fixture.sources.requestMaterializationTx(actionContext, transaction, fixture.session,
					fixture.bindingID, objectID, "source-shared-authority-lock-test")
				if err == nil && (!result.Created || result.Materialization.State != "requested" || result.Materialization.JobID == "") {
					return fmt.Errorf("materialization created=%t state=%q, want new requested work", result.Created, result.Materialization.State)
				}
				return err
			},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			actionContext, actionCancel := context.WithTimeout(ctx, 15*time.Second)
			defer actionCancel()
			publisher, err := pool.Begin(actionContext)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = publisher.Rollback(actionContext) }()
			// Deliberately omit binding, policy, library, object, and preparation
			// locks: only the publication-like shared authority rows are held.
			var present bool
			if err := publisher.QueryRow(actionContext, `
				SELECT TRUE
				FROM carlina.library_memberships AS membership
				JOIN carlina.users AS user_record ON user_record.user_id = membership.user_id
				JOIN carlina.source_grants AS source_grant ON source_grant.library_id = membership.library_id
				JOIN carlina.connector_accounts AS connector
				  ON connector.connector_account_id = source_grant.connector_account_id
				JOIN carlina.connector_credentials AS credential ON credential.connector_account_id = connector.connector_account_id
				WHERE membership.library_id = $1::uuid AND membership.user_id = $2::uuid
				  AND source_grant.source_grant_id = $3::uuid AND credential.credential_id = $4::uuid
				FOR SHARE OF membership, user_record, source_grant, connector, credential`,
				fixture.libraryID, fixture.targetUserID, fixture.bindingID, credentialID).Scan(&present); err != nil || !present {
				t.Fatalf("establish publication authority barrier: present=%t error=%v", present, err)
			}
			source, err := pool.Begin(actionContext)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = source.Rollback(actionContext) }()
			if _, err := source.Exec(actionContext, `SET LOCAL lock_timeout = '1s'`); err != nil {
				t.Fatal(err)
			}
			if err := test.action(actionContext, source); err != nil {
				t.Fatalf("source helper must finish while publication still holds shared witnesses: %v", err)
			}
			// Releasing the barrier before the writers means only the actual
			// source helper can now fence these UPDATEs; KEY SHARE is insufficient.
			if err := publisher.Rollback(actionContext); err != nil {
				t.Fatalf("release publication authority barrier: %v", err)
			}
			for _, writer := range writers[:test.writerCount] {
				t.Run(writer.name+" remains fenced", func(t *testing.T) {
					probe, err := pool.Begin(actionContext)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = probe.Rollback(actionContext) }()
					if _, err := probe.Exec(actionContext, `SET LOCAL lock_timeout = '350ms'`); err != nil {
						t.Fatal(err)
					}
					_, err = probe.Exec(actionContext, writer.query, writer.args...)
					var pgErr *pgconn.PgError
					if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
						t.Fatalf("authorization UPDATE while source transaction is open: error=%v, want SQLSTATE 55P03", err)
					}
				})
			}
			// Nothing from the direct request, including its durable job, may
			// survive this test transaction.
			if err := source.Rollback(actionContext); err != nil {
				t.Fatalf("roll back source helper transaction: %v", err)
			}
			for _, writer := range writers[:test.writerCount] {
				t.Run(writer.name+" released", func(t *testing.T) {
					probe, err := pool.Begin(actionContext)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = probe.Rollback(actionContext) }()
					if _, err := probe.Exec(actionContext, `SET LOCAL lock_timeout = '350ms'`); err != nil {
						t.Fatal(err)
					}
					result, err := probe.Exec(actionContext, writer.query, writer.args...)
					if err != nil || result.RowsAffected() != 1 {
						t.Fatalf("authorization UPDATE after source rollback: rows=%d error=%v, want one unlocked row", result.RowsAffected(), err)
					}
				})
			}
		})
	}
}
