// Package encryptionkey makes sure that the gallery runs with the key that its
// stored passwords and API keys are encrypted with, and clears them when that
// key is lost. The first start with a key seals a fixed text and stores it.
// Every later start has to be able to open it.
package encryptionkey

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialpurpose"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

const (
	checkText = "carlina-gallery"
	nonceSize = 12
	advice    = "run 'galleryd forget-secrets' to link accounts and enter API keys again"
)

var (
	ErrWrongKey   = errors.New("the encryption key file does not belong to this gallery: put back the key from your backup, or " + advice)
	ErrMissingKey = errors.New("the encryption key file is missing: put it back from your backup, or " + advice)
	ErrNoCheck    = errors.New("the gallery holds passwords or API keys, but does not know which encryption key they belong to: " + advice)
)

// Load reads the key file and returns its cipher if the key belongs to this
// gallery. A gallery without a key takes this one.
func Load(ctx context.Context, pool *pgxpool.Pool, path string) (*identity.CredentialCipher, error) {
	check, err := readCheck(ctx, pool, "")
	if err != nil {
		return nil, err
	}
	cipher, err := identity.LoadCredentialCipher(path)
	if check != nil && errors.Is(err, fs.ErrNotExist) {
		return nil, ErrMissingKey
	}
	if err != nil {
		return nil, fmt.Errorf("load the encryption key: %w", err)
	}
	if check == nil {
		if check, err = writeCheck(ctx, pool, cipher); err != nil {
			return nil, err
		}
	}
	if len(check) <= nonceSize {
		return nil, ErrWrongKey
	}
	text, err := cipher.Open(credentialpurpose.KeyCheck, check[:nonceSize], check[nonceSize:])
	if err != nil || string(text) != checkText {
		return nil, ErrWrongKey
	}
	return cipher, nil
}

// Known reports whether the gallery already has a key. If it does, a missing
// key file must not be replaced by a new one.
func Known(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	check, err := readCheck(ctx, pool, "")
	return check != nil, err
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readCheck(ctx context.Context, database querier, lock string) ([]byte, error) {
	var check []byte
	err := database.QueryRow(ctx, `SELECT encryption_key_check FROM carlina.installation WHERE singleton`+lock).Scan(&check)
	if err != nil {
		return nil, fmt.Errorf("read the check value of the encryption key: %w", err)
	}
	return check, nil
}

// writeCheck stores the check value and returns it. The server and the workers
// start together, so another process may have been first.
func writeCheck(ctx context.Context, pool *pgxpool.Pool, cipher *identity.CredentialCipher) ([]byte, error) {
	transaction, err := pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin storing the check value of the encryption key: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	check, err := readCheck(ctx, transaction, " FOR UPDATE")
	if err != nil || check != nil {
		return check, err
	}
	var encrypted bool
	if err := transaction.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM carlina.runtime_secret_materials WHERE ciphertext IS NOT NULL)
			OR EXISTS (SELECT 1 FROM carlina.connector_credentials WHERE ciphertext IS NOT NULL)
			OR EXISTS (SELECT 1 FROM carlina.nextcloud_login_flows WHERE poll_token_ciphertext IS NOT NULL)
			OR EXISTS (SELECT 1 FROM carlina.nextcloud_credential_cleanups WHERE ciphertext IS NOT NULL)
			OR EXISTS (SELECT 1 FROM carlina.nextcloud_origin_validation_attempts WHERE ciphertext IS NOT NULL)`).
		Scan(&encrypted); err != nil {
		return nil, fmt.Errorf("look for encrypted values: %w", err)
	}
	if encrypted {
		return nil, ErrNoCheck
	}
	nonce, ciphertext, err := cipher.Seal(credentialpurpose.KeyCheck, []byte(checkText))
	if err != nil {
		return nil, err
	}
	check = append(nonce, ciphertext...)
	if _, err := transaction.Exec(ctx, `
		UPDATE carlina.installation SET encryption_key_check = $1 WHERE singleton`, check); err != nil {
		return nil, fmt.Errorf("store the check value of the encryption key: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit the check value of the encryption key: %w", err)
	}
	return check, nil
}
