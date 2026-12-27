package encryptionkey

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Forgotten counts what Forget cleared.
type Forgotten struct {
	APIKeys          int64 `json:"api_keys"`
	Accounts         int64 `json:"accounts"`
	AppPasswords     int64 `json:"app_passwords"`
	LoginFlows       int64 `json:"login_flows"`
	PasswordCleanups int64 `json:"password_cleanups"`
}

// Forget clears everything that only the lost key could open, and the check
// value, so that the next start can use another key. Nextcloud accounts stay
// and wait for a new connection, as after a password that Nextcloud rejected.
// No process of the gallery may run meanwhile: it would go on with its old key.
// check can refuse for that reason. From then on a gallery that is starting waits
// until everything is forgotten, because it reads the check value first.
func Forget(ctx context.Context, pool *pgxpool.Pool, check func(context.Context, pgx.Tx) error) (Forgotten, error) {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return Forgotten{}, fmt.Errorf("begin forgetting the stored passwords: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := transaction.Exec(ctx, `LOCK TABLE carlina.installation IN ACCESS EXCLUSIVE MODE`); err != nil {
		return Forgotten{}, fmt.Errorf("keep the gallery from starting: %w", err)
	}
	if err := check(ctx, transaction); err != nil {
		return Forgotten{}, err
	}
	var forgotten Forgotten
	for _, step := range []struct {
		count *int64
		query string
	}{
		{nil, `UPDATE carlina.installation SET encryption_key_check = NULL WHERE singleton`},
		{&forgotten.APIKeys, `
			UPDATE carlina.runtime_secret_slots
			SET state = 'unset', active_material_version = NULL, slot_revision = slot_revision + 1,
				updated_at = clock_timestamp()
			WHERE state = 'set'`},
		{nil, `
			UPDATE carlina.runtime_secret_materials SET nonce = NULL, ciphertext = NULL
			WHERE ciphertext IS NOT NULL`},
		{&forgotten.LoginFlows, `
			UPDATE carlina.nextcloud_login_flows
			SET state = 'cancelled', completed_at = clock_timestamp(), nonce = NULL, poll_token_ciphertext = NULL
			WHERE state = 'pending'`},
		{&forgotten.Accounts, `
			UPDATE carlina.connector_accounts
			SET state = 'reauthorization_required', updated_at = clock_timestamp()
			WHERE provider = 'nextcloud' AND state = 'active'`},
		{&forgotten.AppPasswords, `
			UPDATE carlina.connector_credentials
			SET state = 'revoked', revoked_at = clock_timestamp(), nonce = NULL, ciphertext = NULL
			WHERE state <> 'revoked'`},
		{nil, `
			UPDATE carlina.nextcloud_origin_validation_attempts
			SET state = 'abandoned', terminalized_at = clock_timestamp(), nonce = NULL, ciphertext = NULL,
				poll_claim_id = NULL, poll_claimed_at = NULL, poll_claim_expires_at = NULL
			WHERE state = 'pending'`},
		{&forgotten.PasswordCleanups, `
			DELETE FROM carlina.nextcloud_credential_cleanups WHERE state = 'pending'`},
	} {
		result, err := transaction.Exec(ctx, step.query)
		if err != nil {
			return Forgotten{}, fmt.Errorf("forget the stored passwords: %w", err)
		}
		if step.count != nil {
			*step.count = result.RowsAffected()
		}
	}
	details, err := json.Marshal(forgotten)
	if err != nil {
		return Forgotten{}, fmt.Errorf("encode what was forgotten: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (event_type, subject_type, subject_id, outcome, details)
		SELECT 'installation.secrets_forgotten', 'installation', installation_id::text, 'success', $1::jsonb
		FROM carlina.installation WHERE singleton`, details); err != nil {
		return Forgotten{}, fmt.Errorf("record that the stored passwords were forgotten: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Forgotten{}, fmt.Errorf("commit forgetting the stored passwords: %w", err)
	}
	return forgotten, nil
}
