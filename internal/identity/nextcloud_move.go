package identity

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// ErrNextcloudAddressInUse means that accounts exist at two Nextcloud addresses,
// so that one of them cannot be taken for the new address of the other.
var ErrNextcloudAddressInUse = errors.New("other accounts already use this Nextcloud address")

// CountNextcloudAccounts counts the accounts that are connected or have to be
// connected again.
func (repository *Repository) CountNextcloudAccounts(ctx context.Context) (int, error) {
	var count int
	if err := repository.pool.QueryRow(ctx, `
		SELECT count(*) FROM carlina.connector_accounts
		WHERE provider = 'nextcloud' AND state <> 'revoked'`).Scan(&count); err != nil {
		return 0, fmt.Errorf("count Nextcloud accounts: %w", err)
	}
	return count, nil
}

// MoveNextcloudAccounts makes serverURL the address of every Nextcloud account,
// because the Nextcloud they belong to has moved there. It is part of the
// transaction that saves the address and holds the lock on the setting.
//
// An app password is never sent to a server that did not issue it. The accounts
// therefore lose theirs and have to be connected again. Passwords that still
// wait to be deleted from the old server are kept for that. ownNetwork says
// whether the old server had a private address.
func (repository *Repository) MoveNextcloudAccounts(ctx context.Context, transaction pgx.Tx, serverURL string, ownNetwork bool) error {
	now := repository.now().UTC()
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.nextcloud_login_flows
		SET state = 'cancelled', completed_at = $2, nonce = NULL, poll_token_ciphertext = NULL
		WHERE state = 'pending' AND expected_server_url <> $1`, serverURL, now); err != nil {
		return fmt.Errorf("cancel Nextcloud login flows of the old address: %w", err)
	}
	rows, err := transaction.Query(ctx, `
		SELECT connector_account_id::text FROM carlina.connector_accounts
		WHERE provider = 'nextcloud' AND server_url <> $1
		ORDER BY connector_account_id`, serverURL)
	if err != nil {
		return fmt.Errorf("list Nextcloud accounts of the old address: %w", err)
	}
	connectorIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("list Nextcloud accounts of the old address: %w", err)
	}
	if len(connectorIDs) == 0 {
		return nil
	}
	var inUse bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM carlina.connector_accounts WHERE provider = 'nextcloud' AND server_url = $1
		) OR EXISTS (
			SELECT 1 FROM carlina.external_identities WHERE provider = 'nextcloud' AND issuer = $1
		)`, serverURL).Scan(&inUse); err != nil {
		return fmt.Errorf("look for accounts at the new Nextcloud address: %w", err)
	}
	if inUse {
		return ErrNextcloudAddressInUse
	}
	// The same order as when one account is disconnected. The folders of all
	// accounts come in one statement, because workers lock the folders of several
	// people in the order of their IDs.
	for _, connectorID := range connectorIDs {
		if err := LockNextcloudConnectorMutation(ctx, transaction, connectorID); err != nil {
			return err
		}
	}
	if err := lockNextcloudConnectorSourceBindings(ctx, transaction, connectorIDs...); err != nil {
		return err
	}
	if err := repository.keepRetiredNextcloudPasswords(ctx, transaction, serverURL, ownNetwork); err != nil {
		return err
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_accounts
		SET server_url = $1, updated_at = $2,
			state = CASE state WHEN 'active' THEN 'reauthorization_required' ELSE state END
		WHERE provider = 'nextcloud'`, serverURL, now); err != nil {
		return fmt.Errorf("move Nextcloud accounts to the new address: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.external_identities SET issuer = $1 WHERE provider = 'nextcloud'`, serverURL); err != nil {
		return fmt.Errorf("move Nextcloud identities to the new address: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.connector_credentials AS credential
		SET state = 'revoked', revoked_at = $1, nonce = NULL, ciphertext = NULL
		FROM carlina.connector_accounts AS account
		WHERE account.connector_account_id = credential.connector_account_id
		  AND account.provider = 'nextcloud' AND credential.state <> 'revoked'`, now); err != nil {
		return fmt.Errorf("remove the app passwords of the old Nextcloud address: %w", err)
	}
	return nil
}

// keepRetiredNextcloudPasswords turns app passwords that an account has
// replaced or given up into cleanups, which remember the old address.
func (repository *Repository) keepRetiredNextcloudPasswords(ctx context.Context, transaction pgx.Tx, serverURL string, ownNetwork bool) error {
	rows, err := transaction.Query(ctx, `
		SELECT account.connector_account_id::text, account.server_url, account.login_name, credential.nonce, credential.ciphertext
		FROM carlina.connector_credentials AS credential
		JOIN carlina.connector_accounts AS account ON account.connector_account_id = credential.connector_account_id
		WHERE account.provider = 'nextcloud' AND account.server_url <> $1 AND credential.state = 'superseded'
		ORDER BY credential.credential_id
		FOR UPDATE OF credential, account`, serverURL)
	if err != nil {
		return fmt.Errorf("load retired Nextcloud passwords: %w", err)
	}
	type sealed struct {
		ConnectorID, ServerURL, LoginName string
		Nonce, Ciphertext                 []byte
	}
	retired, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sealed])
	if err != nil {
		return fmt.Errorf("load retired Nextcloud passwords: %w", err)
	}
	for _, credential := range retired {
		password, err := repository.credentialCipher.Open(nextcloudCredentialPurpose(credential.ConnectorID),
			credential.Nonce, credential.Ciphertext)
		if err != nil {
			continue // Nobody can use it any more.
		}
		err = repository.insertNextcloudCredentialCleanup(ctx, transaction, credential.ServerURL, ownNetwork,
			credential.LoginName, password, "address_changed")
		wipeSecretBytes(password)
		if err != nil {
			return err
		}
	}
	return nil
}
