//go:build integration

package database

import (
	"context"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/testpg"
)

// TestSchema67PinsLegacyNextcloudDurableAuthoritiesAgainstPostgreSQL covers
// the real 66 -> 67 transition.  It seeds only exact schema-16/66 authority,
// then proves legacy remote rows receive that immutable revision rather than a
// newly inferred replacement.
func TestSchema67PinsLegacyNextcloudDurableAuthoritiesAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	resetSchema66Fixture(t, ctx, pool)

	const origin = "https://pins.example.test"
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES($1,1)`, origin); err != nil {
		t.Fatal(err)
	}
	var legacyRevision string
	var legacyGeneration int64
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES($1) RETURNING revision_id::text,generation`, origin).Scan(&legacyRevision, &legacyGeneration); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin=$3 WHERE singleton`, legacyRevision, legacyGeneration, origin); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
		t.Fatalf("apply schema 66: %v", err)
	}
	var privateOriginID, privateDigest, privateRevisionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest) VALUES($1,'private_lan',carlina.nextcloud_origin_definition_digest_v1($1,'private_lan')) RETURNING origin_id::text,definition_digest`, origin).Scan(&privateOriginID, &privateDigest); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_revisions(origin_id,definition_digest,predecessor_origin_revision_id,provenance) VALUES($1::uuid,$2,$3::uuid,'administrator') RETURNING origin_revision_id::text`, privateOriginID, privateDigest, legacyRevision).Scan(&privateRevisionID); err != nil {
		t.Fatal(err)
	}
	var userID, identityID, accountID string
	const flowID = "00000000-0000-4000-8000-000000000671"
	const cleanupID = "00000000-0000-4000-8000-000000000672"
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.users(username,display_name) VALUES('schema67-pins','Schema 67 pins') RETURNING user_id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.external_identities(user_id,provider,issuer,subject) VALUES($1::uuid,'nextcloud',$2,'schema67-subject') RETURNING identity_id::text`, userID, origin).Scan(&identityID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.connector_accounts(user_id,external_identity_id,provider,server_url,external_subject,login_name) VALUES($1::uuid,$2::uuid,'nextcloud',$3,'schema67-subject','schema67-login') RETURNING connector_account_id::text`, userID, identityID, origin).Scan(&accountID); err != nil {
		t.Fatal(err)
	}
	unsafeAuthorityMutation(t, ctx, pool, `INSERT INTO carlina.nextcloud_login_flows(flow_id,browser_secret_hash,expected_server_url,login_url,poll_url,key_id,nonce,poll_token_ciphertext,expires_at) VALUES($1::uuid,repeat('a',64),$2,$2||'/login',$2||'/poll','schema67.key',repeat('a',12)::bytea,repeat('b',17)::bytea,clock_timestamp()+interval '1 hour')`, flowID, origin)
	unsafeAuthorityMutation(t, ctx, pool, `INSERT INTO carlina.nextcloud_credential_cleanups(cleanup_id,server_url,login_name,secret_hash,reason,key_id,nonce,ciphertext) VALUES($1::uuid,$2,'schema67-cleanup',repeat('c',64),'schema67.cleanup','schema67.key',repeat('c',12)::bytea,repeat('d',17)::bytea)`, cleanupID, origin)
	if err := applyMigrationsThrough(ctx, pool, 67); err != nil {
		t.Fatalf("apply schema 67: %v", err)
	}
	var sameCanonicalWitnesses int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM carlina.nextcloud_origin_pin_witnesses WHERE canonical_origin=$1`, origin).Scan(&sameCanonicalWitnesses); err != nil || sameCanonicalWitnesses != 2 {
		t.Fatalf("same-canonical witnesses = %d, %v; want 2", sameCanonicalWitnesses, err)
	}
	for name, query := range map[string]string{
		"identity": `SELECT origin_revision_id::text FROM carlina.external_identities WHERE identity_id='` + identityID + `'`,
		"account":  `SELECT origin_revision_id::text FROM carlina.connector_accounts WHERE connector_account_id='` + accountID + `'`,
		"flow":     `SELECT origin_revision_id::text FROM carlina.nextcloud_login_flows WHERE flow_id='` + flowID + `'`,
		"cleanup":  `SELECT origin_revision_id::text FROM carlina.nextcloud_credential_cleanups WHERE cleanup_id='` + cleanupID + `'`,
	} {
		var pinned string
		if err := pool.QueryRow(ctx, query).Scan(&pinned); err != nil || pinned != legacyRevision {
			t.Fatalf("%s pin = %q, %v; want %q", name, pinned, err, legacyRevision)
		}
	}
	var successorIdentityID, successorAccountID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.external_identities(user_id,provider,issuer,origin_revision_id,subject) VALUES($1::uuid,'nextcloud',$2,$3::uuid,'schema67-subject') RETURNING identity_id::text`, userID, origin, privateRevisionID).Scan(&successorIdentityID); err != nil {
		t.Fatalf("same-canonical successor identity: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.connector_accounts(user_id,external_identity_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,$2::uuid,'nextcloud',$3,$4::uuid,'schema67-subject','schema67-successor') RETURNING connector_account_id::text`, userID, successorIdentityID, origin, privateRevisionID).Scan(&successorAccountID); err != nil {
		t.Fatalf("same-canonical successor account: %v", err)
	}
	if successorAccountID == "" {
		t.Fatal("same-canonical successor account did not return an ID")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.external_identities(user_id,provider,issuer,origin_revision_id,subject) VALUES($1::uuid,'nextcloud',$2,$3::uuid,'schema67-subject')`, userID, origin, privateRevisionID); err == nil {
		t.Fatal("duplicate same-pin Nextcloud identity unexpectedly succeeded")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.connector_accounts(user_id,external_identity_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,$2::uuid,'nextcloud',$3,$4::uuid,'schema67-cross-pin','schema67-cross-pin')`, userID, successorIdentityID, origin, legacyRevision); err == nil {
		t.Fatal("cross-pin connector to external identity unexpectedly succeeded")
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.connector_accounts SET origin_revision_id=gen_random_uuid() WHERE connector_account_id=$1::uuid`, accountID); err == nil {
		t.Fatal("connector account pin rewrite unexpectedly succeeded")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,external_subject,login_name) VALUES($1::uuid,'nextcloud',$2,'schema67-unpinned','schema67-unpinned')`, userID, origin); err == nil {
		t.Fatal("un-pinned Nextcloud account unexpectedly succeeded")
	}
	var futureOriginID, futureDigest, futureRevisionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest) VALUES('https://future-pins.example.test','public',carlina.nextcloud_origin_definition_digest_v1('https://future-pins.example.test','public')) RETURNING origin_id::text,definition_digest`).Scan(&futureOriginID, &futureDigest); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_revisions(origin_id,definition_digest,provenance) VALUES($1::uuid,$2,'administrator') RETURNING origin_revision_id::text`, futureOriginID, futureDigest).Scan(&futureRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_pin_witnesses(origin_revision_id,origin_id,definition_digest,canonical_origin) VALUES($1::uuid,$2::uuid,$3,'https://future-pins.example.test')`, futureRevisionID, futureOriginID, futureDigest); err != nil {
		t.Fatalf("future exact witness insert: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.connector_accounts(user_id,provider,server_url,origin_revision_id,external_subject,login_name) VALUES($1::uuid,'nextcloud',$2,$3::uuid,'schema67-mismatch','schema67-mismatch')`, userID, origin, futureRevisionID); err == nil {
		t.Fatal("mismatched Nextcloud account pin and URL unexpectedly succeeded")
	}
	var badOriginID, badDigest, badRevisionID string
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_definitions(canonical_origin,network_policy,definition_digest) VALUES('https://bad-pins.example.test','public',carlina.nextcloud_origin_definition_digest_v1('https://bad-pins.example.test','public')) RETURNING origin_id::text,definition_digest`).Scan(&badOriginID, &badDigest); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_origin_revisions(origin_id,definition_digest,provenance) VALUES($1::uuid,$2,'administrator') RETURNING origin_revision_id::text`, badOriginID, badDigest).Scan(&badRevisionID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_origin_pin_witnesses(origin_revision_id,origin_id,definition_digest,canonical_origin) VALUES($1::uuid,$2::uuid,$3,'https://wrong-pins.example.test')`, badRevisionID, badOriginID, badDigest); err == nil {
		t.Fatal("mismatched witness insert unexpectedly succeeded")
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.nextcloud_origin_pin_witnesses SET canonical_origin='https://rewritten.example.test' WHERE origin_revision_id=$1::uuid`, legacyRevision); err == nil {
		t.Fatal("witness rewrite unexpectedly succeeded")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM carlina.nextcloud_origin_pin_witnesses WHERE origin_revision_id=$1::uuid`, legacyRevision); err == nil {
		t.Fatal("witness deletion unexpectedly succeeded")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.external_identities(user_id,provider,issuer,subject) VALUES($1::uuid,'oidc','https://issuer.example.test','schema67-oidc')`, userID); err != nil {
		t.Fatalf("non-Nextcloud identity rejected: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.external_identities(user_id,provider,issuer,subject) VALUES($1::uuid,'oidc','https://issuer.example.test','schema67-oidc')`, userID); err == nil {
		t.Fatal("duplicate non-Nextcloud identity unexpectedly succeeded")
	}
}

func TestSchema67RejectsDurableAuthorityOutsideSelectedLegacyRevisionAgainstPostgreSQL(t *testing.T) {
	databaseURL := testpg.Empty(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, err := Open(ctx, databaseURL, PoolSettings{MaxConnections: 2, ConnectTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	resetSchema66Fixture(t, ctx, pool)
	const selected = "https://selected-pins.example.test"
	if _, err := pool.Exec(ctx, `INSERT INTO carlina.nextcloud_allowed_origins(origin,ordinal) VALUES($1,1)`, selected); err != nil {
		t.Fatal(err)
	}
	var revision string
	var generation int64
	if err := pool.QueryRow(ctx, `INSERT INTO carlina.nextcloud_runtime_revisions(origin) VALUES($1) RETURNING revision_id::text,generation`, selected).Scan(&revision, &generation); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE carlina.installation SET nextcloud_authority_initialized=true,nextcloud_runtime_revision_id=$1::uuid,nextcloud_runtime_generation=$2,nextcloud_runtime_origin=$3 WHERE singleton`, revision, generation, selected); err != nil {
		t.Fatal(err)
	}
	if err := applyMigrationsThrough(ctx, pool, 66); err != nil {
		t.Fatal(err)
	}
	unsafeAuthorityMutation(t, ctx, pool, `INSERT INTO carlina.nextcloud_login_flows(flow_id,browser_secret_hash,expected_server_url,login_url,poll_url,key_id,nonce,poll_token_ciphertext,expires_at) VALUES('00000000-0000-4000-8000-000000000673',repeat('a',64),'https://foreign-pins.example.test','https://foreign-pins.example.test/login','https://foreign-pins.example.test/poll','schema67.key',repeat('a',12)::bytea,repeat('b',17)::bytea,clock_timestamp()+interval '1 hour')`)
	if err := applyMigrationsThrough(ctx, pool, 67); err == nil {
		t.Fatal("schema 67 accepted durable Nextcloud row outside selected legacy authority")
	}
}
