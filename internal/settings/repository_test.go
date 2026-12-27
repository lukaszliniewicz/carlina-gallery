package settings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
)

func TestLockRuntimeSecretMaterialWriteAuthorityFailsClosed(t *testing.T) {
	keyring := settingsTestCredentialKeyring(t, "settings-test-active")
	tests := []struct {
		name        string
		generation  int64
		activeKeyID string
		queryErr    error
		wantErr     bool
	}{
		{name: "current authority", generation: 1, activeKeyID: "settings-test-active"},
		{name: "uninitialized authority", generation: 0, activeKeyID: "uninitialized-key", wantErr: true},
		{name: "configured database mismatch", generation: 4, activeKeyID: "different-runtime-key", wantErr: true},
		{name: "unavailable authority", queryErr: errors.New("database connection unavailable"), wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transaction := &credentialAuthorityTransaction{
				activationGeneration: 9,
				credentialGeneration: test.generation,
				activeKeyID:          test.activeKeyID,
				queryErr:             test.queryErr,
			}
			repository := &Repository{keyring: keyring}
			generation, err := repository.lockRuntimeSecretMaterialWriteAuthority(context.Background(), transaction)
			if test.wantErr {
				if !errors.Is(err, ErrConflict) || err.Error() != ErrConflict.Error() {
					t.Fatalf("lockRuntimeSecretMaterialWriteAuthority() error = %v, want stable ErrConflict", err)
				}
				for _, forbidden := range []string{"uninitialized-key", "different-runtime-key", "database connection unavailable"} {
					if strings.Contains(err.Error(), forbidden) {
						t.Fatalf("authority error disclosed %q: %v", forbidden, err)
					}
				}
			} else if err != nil || generation != transaction.activationGeneration {
				t.Fatalf("lockRuntimeSecretMaterialWriteAuthority() = %d, %v", generation, err)
			}
			if !strings.Contains(transaction.query, "FOR SHARE") ||
				!strings.Contains(transaction.query, "credential_key_generation") ||
				!strings.Contains(transaction.query, "credential_active_key_id") {
				t.Fatalf("authority lock query = %q, want installation FOR SHARE credential authority query", transaction.query)
			}
		})
	}
}

func settingsTestCredentialKeyring(t *testing.T, keyID string) *identity.CredentialKeyring {
	t.Helper()
	cipher, err := identity.NewCredentialCipher(keyID, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	return keyring
}

type credentialAuthorityTransaction struct {
	activationGeneration int64
	credentialGeneration int64
	activeKeyID          string
	queryErr             error
	query                string
}

var _ database.Transaction = (*credentialAuthorityTransaction)(nil)

func (transaction *credentialAuthorityTransaction) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, fmt.Errorf("unexpected Exec query")
}

func (transaction *credentialAuthorityTransaction) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return nil, fmt.Errorf("unexpected Query call")
}

func (transaction *credentialAuthorityTransaction) QueryRow(_ context.Context, query string, _ ...any) pgx.Row {
	transaction.query = query
	return credentialAuthorityRow{scan: func(destinations ...any) error {
		if transaction.queryErr != nil {
			return transaction.queryErr
		}
		if len(destinations) != 3 {
			return fmt.Errorf("authority scan destinations = %d, want 3", len(destinations))
		}
		activationGeneration, activationOK := destinations[0].(*int64)
		credentialGeneration, credentialOK := destinations[1].(*int64)
		activeKeyID, keyIDOK := destinations[2].(*string)
		if !activationOK || !credentialOK || !keyIDOK {
			return fmt.Errorf("authority scan destination types are invalid")
		}
		*activationGeneration = transaction.activationGeneration
		*credentialGeneration = transaction.credentialGeneration
		*activeKeyID = transaction.activeKeyID
		return nil
	}}
}

type credentialAuthorityRow struct {
	scan func(...any) error
}

func (row credentialAuthorityRow) Scan(destinations ...any) error {
	return row.scan(destinations...)
}
