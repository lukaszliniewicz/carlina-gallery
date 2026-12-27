// Package testsupport contains setup-only helpers used by PostgreSQL
// integration tests. It is not imported by the application.
package testsupport

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// InsertLibraryWithMigrationBinding inserts a library fixture and its exact
// generation-one derivative-policy binding and state in one transaction.
//
// Schema 52 intentionally rejects application-created migration-origin rows.
// Existing integration fixtures represent pre-domain, historical data, so
// this helper uses an explicit, transaction-scoped trigger-bypass setup path
// for that narrow purpose. All foreign-key values and the
// pointer/binding/state identity are still populated exactly; production
// triggers are not changed or weakened, and all unrelated fixture triggers
// remain active.
// An empty policyID selects the seeded v1 storage_saver policy.
func InsertLibraryWithMigrationBinding(ctx context.Context, pool *pgxpool.Pool,
	libraryKey, name, originalStoreID, derivativeStoreID, policyID string,
) (string, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin library fixture: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	libraryID, err := InsertLibraryWithMigrationBindingTx(ctx, tx, libraryKey, name, originalStoreID, derivativeStoreID, policyID)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit library fixture: %w", err)
	}
	return libraryID, nil
}

// InsertLibraryWithMigrationBindingTx is the transaction-preserving variant
// for fixtures that already have their stores or other setup rows uncommitted.
func InsertLibraryWithMigrationBindingTx(ctx context.Context, tx pgx.Tx,
	libraryKey, name, originalStoreID, derivativeStoreID, policyID string,
) (string, error) {
	if err := setLibraryBindingFixtureTriggers(ctx, tx, false); err != nil {
		return "", err
	}
	policyID, digest, err := fixturePolicy(ctx, tx, policyID)
	if err != nil {
		return "", err
	}
	var libraryID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.libraries
			(library_key, name, original_store_id, derivative_store_id, derivative_policy_id)
		VALUES ($1, $2, $3::uuid, $4::uuid, $5::uuid)
		RETURNING library_id::text`, libraryKey, name, originalStoreID, nullableUUID(derivativeStoreID), policyID).Scan(&libraryID); err != nil {
		return "", fmt.Errorf("insert library fixture: %w", err)
	}
	var bindingID string
	if err := tx.QueryRow(ctx, `
		INSERT INTO carlina.library_derivative_policy_bindings
			(library_id, generation, policy_id, policy_definition_digest, origin, activation_validation_state)
		VALUES ($1::uuid, 1, $2::uuid, $3, 'migration', 'unvalidated')
		RETURNING binding_id::text`, libraryID, policyID, digest).Scan(&bindingID); err != nil {
		return "", fmt.Errorf("insert library fixture binding: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.library_derivative_policy_states
			(library_id, current_binding_id, generation, policy_id, policy_definition_digest)
		VALUES ($1::uuid, $2::uuid, 1, $3::uuid, $4)`, libraryID, bindingID, policyID, digest); err != nil {
		return "", fmt.Errorf("insert library fixture state: %w", err)
	}
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS ALL IMMEDIATE`); err != nil {
		return "", fmt.Errorf("flush library fixture constraints: %w", err)
	}
	if err := setLibraryBindingFixtureTriggers(ctx, tx, true); err != nil {
		return "", err
	}
	return libraryID, nil
}

// SetLibraryPolicyWithMigrationBinding changes a historical fixture's exact
// pointer, binding, and state together. It is only for tests that deliberately
// seed a library before creating a later policy root; no application path may
// use it because schema 52 keeps generation-one history immutable.
func SetLibraryPolicyWithMigrationBinding(ctx context.Context, pool *pgxpool.Pool, libraryID, policyID string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin library policy fixture update: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if err := SetLibraryPolicyWithMigrationBindingTx(ctx, tx, libraryID, policyID); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit library policy fixture update: %w", err)
	}
	return nil
}

// SetLibraryPolicyWithMigrationBindingTx is the transaction-preserving
// variant of SetLibraryPolicyWithMigrationBinding.
func SetLibraryPolicyWithMigrationBindingTx(ctx context.Context, tx pgx.Tx, libraryID, policyID string) error {
	if err := setLibraryBindingFixtureTriggers(ctx, tx, false); err != nil {
		return err
	}
	policyID, digest, err := fixturePolicy(ctx, tx, policyID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.libraries
		SET derivative_policy_id = $2::uuid
		WHERE library_id = $1::uuid`, libraryID, policyID); err != nil {
		return fmt.Errorf("update library fixture policy pointer: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.library_derivative_policy_bindings
		SET policy_id = $2::uuid, policy_definition_digest = $3
		WHERE library_id = $1::uuid AND generation = 1`, libraryID, policyID, digest); err != nil {
		return fmt.Errorf("update library fixture binding: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE carlina.library_derivative_policy_states
		SET policy_id = $2::uuid, policy_definition_digest = $3, updated_at = clock_timestamp()
		WHERE library_id = $1::uuid AND generation = 1`, libraryID, policyID, digest); err != nil {
		return fmt.Errorf("update library fixture state: %w", err)
	}
	if err := setLibraryBindingFixtureTriggers(ctx, tx, true); err != nil {
		return err
	}
	return nil
}

func setLibraryBindingFixtureTriggers(ctx context.Context, tx pgx.Tx, enable bool) error {
	verb := "DISABLE"
	if enable {
		verb = "ENABLE"
	}
	statements := []string{
		"ALTER TABLE carlina.libraries " + verb + " TRIGGER libraries_derivative_policy_mirror_valid",
		"ALTER TABLE carlina.library_derivative_policy_bindings " + verb + " TRIGGER library_derivative_policy_bindings_immutable",
		"ALTER TABLE carlina.library_derivative_policy_bindings " + verb + " TRIGGER library_derivative_policy_bindings_initial_valid",
		"ALTER TABLE carlina.library_derivative_policy_bindings " + verb + " TRIGGER library_derivative_policy_bindings_head_valid",
		"ALTER TABLE carlina.library_derivative_policy_states " + verb + " TRIGGER library_derivative_policy_states_rewrite_guard",
		"ALTER TABLE carlina.library_derivative_policy_states " + verb + " TRIGGER library_derivative_policy_states_head_valid",
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return nil
}

func fixturePolicy(ctx context.Context, tx pgx.Tx, policyID string) (string, string, error) {
	var digest string
	query := `SELECT policy_id::text, definition_digest FROM carlina.derivative_policies WHERE policy_id = $1::uuid`
	args := []any{policyID}
	if policyID == "" {
		query = `SELECT policy_id::text, definition_digest FROM carlina.derivative_policies WHERE policy_key = 'storage_saver' AND version = 1`
		args = nil
	}
	if err := tx.QueryRow(ctx, query, args...).Scan(&policyID, &digest); err != nil {
		return "", "", fmt.Errorf("resolve library fixture policy: %w", err)
	}
	return policyID, digest, nil
}

func nullableUUID(value string) any {
	if value == "" {
		return nil
	}
	return value
}
