package sourcemutation

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

// beginInNextcloud writes down exactly which file the worker has to move, with
// which account, and that the file is on its way. It returns ErrUnsupported if the
// file or the account has changed. Nothing is sent to Nextcloud here.
func beginInNextcloud(ctx context.Context, tx pgx.Tx, actor Actor, photo asset, operation Operation) (string, error) {
	var file struct {
		source, folder, account, credential, id, fileID, path, name, etag, mediaType, permissions string
		size, generation                                                                          int64
		modifiedAt                                                                                *time.Time
	}
	var trashedBy *string
	var authorityRevision, grantRevision, attachmentGeneration, selectionGeneration int64
	var policyID, selectionDigest string
	err := tx.QueryRow(ctx, `
		SELECT source.source_binding_id::text, folder.source_grant_id::text, account.connector_account_id::text, credential.credential_id::text,
			file.source_object_id::text, substring(file.external_id FROM 8), file.path, file.name, file.etag, file.media_type, file.content_length,
			file.modified_at, file.permissions, file.mutation_generation, trashed.mutation_id::text,
			source.authority_revision, folder.grant_revision, asset.source_attachment_generation,
			policy.policy_id::text, source.selection_generation, policy.definition_digest
		FROM carlina.assets AS asset
		JOIN carlina.source_assets AS source_asset ON source_asset.asset_id = asset.asset_id
		JOIN carlina.source_objects AS file ON file.source_object_id = source_asset.source_object_id
		JOIN carlina.source_bindings AS source ON source.source_binding_id = source_asset.source_binding_id
		JOIN carlina.source_grants AS folder ON folder.source_grant_id = source_asset.source_grant_id AND folder.grant_revision = source.authority_revision
		JOIN carlina.source_selection_policies AS policy ON policy.policy_id = source.active_policy_id
		JOIN carlina.source_selection_decisions AS decision ON decision.policy_id = policy.policy_id AND decision.source_object_id = file.source_object_id
		JOIN carlina.connector_accounts AS account ON account.connector_account_id = source_asset.connector_account_id
		JOIN carlina.connector_credentials AS credential
		  ON credential.connector_account_id = account.connector_account_id AND credential.secret_kind = 'app_password'
		LEFT JOIN carlina.nextcloud_mutation_targets AS last_move ON last_move.mutation_id = file.mutation_id
		-- The move that brought the file into the trash of Nextcloud. After a restore
		-- that failed, it is the one that the restore started from.
		LEFT JOIN LATERAL (
			SELECT mutation_id FROM carlina.source_mutation_intents AS move
			JOIN carlina.nextcloud_mutation_remote_states AS remote USING (mutation_id)
			JOIN carlina.nextcloud_mutation_remote_evidence AS evidence USING (mutation_id)
			WHERE move.mutation_id = COALESCE(last_move.restore_from_mutation_id, file.mutation_id)
			  AND move.operation = 'trash' AND remote.state = 'verified' AND evidence.evidence_kind = 'trashbin_verified'
		) AS trashed ON $3 = 'restore'
		WHERE asset.asset_id = $1::uuid AND account.user_id = $2::uuid
		  AND source.state = 'active' AND folder.state = 'active' AND account.state = 'active' AND credential.state = 'active'
		  AND decision.action = 'include' AND file.state = 'active'
		  AND CASE WHEN $3 = 'restore' THEN file.mutation_state = 'trashed' AND file.trash_emptied_at IS NULL AND trashed.mutation_id IS NOT NULL ELSE file.mutation_state = 'active' END
		  AND file.identity_kind = 'fileid' AND file.external_id LIKE 'fileid:_%' AND strpos(upper(file.permissions), 'D') > 0
		  AND file.etag IS NOT NULL AND file.content_length IS NOT NULL AND file.media_type IS NOT NULL
		  AND (file.handled_version <> file.version) IS NOT TRUE AND NOT carlina.is_moving(source.source_binding_id, file.path)
		  AND account.server_url = `+nextcloudsettings.SavedAddressSQL+` AND account.capabilities #>> '{files,undelete}' = 'true'
		FOR UPDATE OF source_asset, file, source, folder, policy, decision, account, credential`,
		photo.assetID, actor.UserID, operation).Scan(
		&file.source, &file.folder, &file.account, &file.credential, &file.id, &file.fileID, &file.path, &file.name, &file.etag, &file.mediaType, &file.size,
		&file.modifiedAt, &file.permissions, &file.generation, &trashedBy,
		&authorityRevision, &grantRevision, &attachmentGeneration, &policyID, &selectionGeneration, &selectionDigest,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnsupported
	}
	if err != nil {
		return "", fmt.Errorf("lock a file in Nextcloud with its account: %w", err)
	}
	pending := TrashPending
	if operation == Restore {
		pending = RestorePending
	}
	mutationID, err := insertIntent(ctx, tx, actor, photo, operation, "nextcloud_dav")
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_mutation_targets (mutation_id, library_id, source_binding_id, source_grant_id, connector_account_id, credential_id,
			source_object_id, restore_from_mutation_id, source_attachment_generation, binding_authority_revision, grant_revision,
			selection_policy_id, selection_generation, selection_digest, file_id, source_path, source_name, source_etag, source_byte_length,
			source_media_type, source_modified_at, source_permissions)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7::uuid, $8::uuid, $9, $10, $11, $12::uuid, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)`,
		mutationID, photo.libraryID, file.source, file.folder, file.account, file.credential, file.id, trashedBy, attachmentGeneration, authorityRevision, grantRevision,
		policyID, selectionGeneration, selectionDigest, file.fileID, file.path, file.name, file.etag, file.size,
		file.mediaType, file.modifiedAt, file.permissions); err != nil {
		return "", fmt.Errorf("write down the file of a move: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO carlina.nextcloud_mutation_remote_states (mutation_id) VALUES ($1::uuid)`, mutationID); err != nil {
		return "", fmt.Errorf("write down that nothing was sent: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO carlina.nextcloud_mutation_credential_holds (mutation_id, credential_id) VALUES ($1::uuid, $2::uuid)`, mutationID, file.credential); err != nil {
		return "", fmt.Errorf("hold the password for a move: %w", err)
	}
	changed, err := tx.Exec(ctx, `
		UPDATE carlina.source_objects SET mutation_generation = mutation_generation + 1, mutation_state = $3, mutation_id = $4::uuid, updated_at = clock_timestamp()
		WHERE source_object_id = $1::uuid AND mutation_generation = $2`, file.id, file.generation, pending, mutationID)
	if err != nil {
		return "", fmt.Errorf("set the state of a file: %w", err)
	}
	if changed.RowsAffected() != 1 {
		return "", ErrGeneration
	}
	return mutationID, nil
}
