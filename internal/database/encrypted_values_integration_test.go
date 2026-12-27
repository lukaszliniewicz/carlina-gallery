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
	"github.com/lukaszliniewicz/carlina-gallery/internal/testsupport"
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
	if _, err := ApplyMigrationsWithPhases(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	const origin = "https://cloud.example.test"
	var userID, accountID, credentialID, flowID, cleanupID, slotID string
	insert := func(id *string, query string, arguments ...any) {
		t.Helper()
		if err := tx.QueryRow(ctx, query, arguments...).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	insert(&userID, `INSERT INTO carlina.users (display_name) VALUES ('Encrypted values') RETURNING user_id::text`)
	originID, err := testsupport.EnsureNextcloudOriginPin(ctx, tx, origin)
	if err != nil {
		t.Fatal(err)
	}
	insert(&accountID, `
		INSERT INTO carlina.connector_accounts (user_id, provider, server_url, origin_revision_id, external_subject, login_name)
		VALUES ($1::uuid, 'nextcloud', $2, $3::uuid, 'values', 'values') RETURNING connector_account_id::text`, userID, origin, originID)
	insert(&credentialID, `
		INSERT INTO carlina.connector_credentials (connector_account_id, secret_kind, nonce, ciphertext)
		VALUES ($1::uuid, 'app_password', repeat('n', 12)::bytea, repeat('c', 17)::bytea) RETURNING credential_id::text`, accountID)
	insert(&flowID, `
		INSERT INTO carlina.nextcloud_login_flows
			(origin_revision_id, browser_secret_hash, expected_server_url, login_url, poll_url, nonce, poll_token_ciphertext, expires_at)
		VALUES ($1::uuid, repeat('a', 64), $2, $2 || '/login', $2 || '/poll', repeat('n', 12)::bytea, repeat('c', 17)::bytea,
			clock_timestamp() + interval '10 minutes') RETURNING flow_id::text`, originID, origin)
	insert(&cleanupID, `
		INSERT INTO carlina.nextcloud_credential_cleanups
			(origin_revision_id, server_url, login_name, secret_hash, reason, nonce, ciphertext)
		VALUES ($1::uuid, $2, 'values', repeat('b', 64), 'values_test', repeat('n', 12)::bytea, repeat('c', 17)::bytea)
		RETURNING cleanup_id::text`, originID, origin)
	insert(&slotID, `
		INSERT INTO carlina.runtime_secret_slots (slot_key, purpose, kind, created_by)
		VALUES ('values-test', 'embedding.api_key', 'api_key', $1::uuid) RETURNING secret_slot_id::text`, userID)
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.runtime_secret_materials (secret_slot_id, material_version, purpose, nonce, ciphertext, created_by)
		VALUES ($1::uuid, 1, 'embedding.api_key', repeat('n', 12)::bytea, repeat('c', 17)::bytea, $2::uuid)`, slotID, userID); err != nil {
		t.Fatal(err)
	}

	const (
		credential = `UPDATE carlina.connector_credentials SET `
		flow       = `UPDATE carlina.nextcloud_login_flows SET `
		cleanup    = `UPDATE carlina.nextcloud_credential_cleanups SET `
		material   = `UPDATE carlina.runtime_secret_materials SET `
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

		{"another value for a material", slotID, material + value + ` WHERE secret_slot_id = $1::uuid`, "55000"},
		{"another purpose for a material", slotID, material + `purpose = 'analysis.api_key' WHERE secret_slot_id = $1::uuid`, "55000"},
		{"half a value for a material", slotID, material + `ciphertext = NULL WHERE secret_slot_id = $1::uuid`, "23514"},
		{"delete a material", slotID, `DELETE FROM carlina.runtime_secret_materials WHERE secret_slot_id = $1::uuid`, "55000"},
		{"clear a material", slotID, material + noValue + ` WHERE secret_slot_id = $1::uuid`, ""},
		{"fill a cleared material", slotID, material + value + ` WHERE secret_slot_id = $1::uuid`, "55000"},
		{"new material without a value", slotID, `INSERT INTO carlina.runtime_secret_materials (secret_slot_id, material_version, purpose, created_by)
			SELECT secret_slot_id, 2, purpose, created_by FROM carlina.runtime_secret_slots WHERE secret_slot_id = $1::uuid`, "55000"},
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
