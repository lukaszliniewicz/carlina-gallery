//go:build integration

package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// The state of a row says whether it has an encrypted value, and a row that
// lost its value does not come back.
func TestEncryptedValuesFollowTheStateOfTheirRow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := Open(ctx, testpg.Empty(t), PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := ApplyMigrations(ctx, pool); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	const server = "https://cloud.example.test"
	var userID, accountID, credentialID, flowID, cleanupID, providerKey string
	insert := func(id *string, query string, arguments ...any) {
		t.Helper()
		if err := tx.QueryRow(ctx, query, arguments...).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	insert(&userID, `INSERT INTO carlina.users (display_name) VALUES ('Encrypted values') RETURNING user_id::text`)
	insert(&accountID, `
		INSERT INTO carlina.connector_accounts (user_id, provider, server_url, external_subject, login_name)
		VALUES ($1::uuid, 'nextcloud', $2, 'values', 'values') RETURNING connector_account_id::text`, userID, server)
	insert(&credentialID, `
		INSERT INTO carlina.connector_credentials (connector_account_id, secret_kind, nonce, ciphertext)
		VALUES ($1::uuid, 'app_password', repeat('n', 12)::bytea, repeat('c', 17)::bytea) RETURNING credential_id::text`, accountID)
	insert(&flowID, `
		INSERT INTO carlina.nextcloud_login_flows
			(browser_secret_hash, expected_server_url, login_url, poll_url, nonce, poll_token_ciphertext, expires_at)
		VALUES (repeat('a', 64), $1, $1 || '/login', $1 || '/poll', repeat('n', 12)::bytea, repeat('c', 17)::bytea,
			clock_timestamp() + interval '10 minutes') RETURNING flow_id::text`, server)
	insert(&cleanupID, `
		INSERT INTO carlina.nextcloud_credential_cleanups
			(server_url, own_network, login_name, secret_hash, reason, nonce, ciphertext)
		VALUES ($1, false, 'values', repeat('b', 64), 'values_test', repeat('n', 12)::bytea, repeat('c', 17)::bytea)
		RETURNING cleanup_id::text`, server)
	insert(&providerKey, `
		INSERT INTO carlina.ai_provider_credentials (provider_key, nonce, ciphertext)
		VALUES ('values-test', repeat('n', 12)::bytea, repeat('c', 17)::bytea) RETURNING provider_key`)

	const (
		credential = `UPDATE carlina.connector_credentials SET `
		flow       = `UPDATE carlina.nextcloud_login_flows SET `
		cleanup    = `UPDATE carlina.nextcloud_credential_cleanups SET `
		providers  = `UPDATE carlina.ai_provider_credentials SET `
		noValue    = `nonce = NULL, ciphertext = NULL`
		value      = `nonce = repeat('m', 12)::bytea, ciphertext = repeat('d', 17)::bytea`
	)
	for _, step := range []struct{ name, id, query, wantCode string }{
		{"active credential without a value", credentialID, credential + noValue + ` WHERE credential_id = $1::uuid`, "23514"},
		{"revoked credential with a value", credentialID, credential + `state = 'revoked', revoked_at = clock_timestamp() WHERE credential_id = $1::uuid`, "23514"},
		{"supersede a credential", credentialID, credential + `state = 'superseded', revoked_at = clock_timestamp() WHERE credential_id = $1::uuid`, ""},
		{"superseded credential back to active", credentialID, credential + `state = 'active', revoked_at = NULL WHERE credential_id = $1::uuid`, "55000"},
		{"revoke a credential", credentialID, credential + `state = 'revoked', revoked_at = clock_timestamp(), ` + noValue + ` WHERE credential_id = $1::uuid`, ""},
		{"revoked credential back to active", credentialID, credential + `state = 'active', revoked_at = NULL, ` + value + ` WHERE credential_id = $1::uuid`, "55000"},

		{"pending flow without a value", flowID, flow + `nonce = NULL, poll_token_ciphertext = NULL WHERE flow_id = $1::uuid`, "23514"},
		{"cancelled flow with a value", flowID, flow + `state = 'cancelled', completed_at = clock_timestamp() WHERE flow_id = $1::uuid`, "23514"},
		{"cancel a flow", flowID, flow + `state = 'cancelled', completed_at = clock_timestamp(), nonce = NULL, poll_token_ciphertext = NULL WHERE flow_id = $1::uuid`, ""},
		{"cancelled flow back to pending", flowID, flow + `state = 'pending', completed_at = NULL, nonce = repeat('m', 12)::bytea, poll_token_ciphertext = repeat('d', 17)::bytea WHERE flow_id = $1::uuid`, "55000"},

		{"pending clean-up without a value", cleanupID, cleanup + noValue + ` WHERE cleanup_id = $1::uuid`, "23514"},
		{"finish a clean-up", cleanupID, cleanup + `state = 'deleted', completed_at = clock_timestamp(), ` + noValue + ` WHERE cleanup_id = $1::uuid`, ""},
		{"finished clean-up back to pending", cleanupID, cleanup + `state = 'pending', completed_at = NULL, ` + value + ` WHERE cleanup_id = $1::uuid`, "55000"},

		{"half a value for an AI provider", providerKey, providers + `ciphertext = NULL WHERE provider_key = $1`, "23514"},
		{"clear the value of an AI provider", providerKey, providers + noValue + ` WHERE provider_key = $1`, ""},
		{"fill a cleared AI provider", providerKey, providers + value + ` WHERE provider_key = $1`, ""},
	} {
		var code string
		var rows int64
		err := pgx.BeginFunc(ctx, tx, func(savepoint pgx.Tx) error {
			result, err := savepoint.Exec(ctx, step.query, step.id)
			rows = result.RowsAffected()
			return err
		})
		var postgresError *pgconn.PgError
		if errors.As(err, &postgresError) {
			code = postgresError.Code
		} else if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if code != step.wantCode || (code == "" && rows != 1) {
			t.Fatalf("%s: SQLSTATE %q, %d rows, %v, want SQLSTATE %q", step.name, code, rows, err, step.wantCode)
		}
	}
}
