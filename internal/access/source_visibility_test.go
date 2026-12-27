package access

import (
	"strings"
	"testing"
)

func TestCurrentAssetSourceVisibilitySQLContract(t *testing.T) {
	t.Parallel()
	predicate := CurrentAssetSourceVisibilitySQL
	for _, required := range []string{
		"source_asset.asset_id = asset.asset_id",
		"source_materialization.state = 'cached'",
		"source_materialization.revision_id = asset.current_revision_id",
		"source_materialization.source_etag = source_object.etag",
		"source_materialization.source_byte_length = source_object.content_length",
		"source_materialization.source_media_type = source_object.media_type",
		"source_revision.source_filename = source_object.name",
		"source_revision.source_modified_at IS NOT DISTINCT FROM source_object.modified_at",
		"source_object.state = 'active'",
		"source_object.mutation_state = 'active'",
		"NOT source_object.is_collection",
		"source_grant.state = 'active'",
		"source_binding.kind = 'nextcloud_dav'",
		"source_binding.kind = 'local_readonly'",
		"source_asset.source_binding_id",
		"source_creator_membership.state = 'active'",
		"source_binding.state = 'active'",
		"source_selection_policy.policy_id = source_binding.active_policy_id",
		"source_selection_decision.action = 'include'",
		"connector_account.state = 'active'",
		"source_owner.state = 'active'",
		"source_owner_membership.state = 'active'",
		"source_credential.secret_kind = 'app_password'",
		"source_credential.state = 'active'",
		"current_revision_blob.purpose = 'original'",
	} {
		if !strings.Contains(predicate, required) {
			t.Errorf("predicate is missing %q", required)
		}
	}
	if strings.Count(predicate, "EXISTS") < 2 || !strings.Contains(predicate, "NOT EXISTS") {
		t.Fatalf("predicate must distinguish source-backed and managed-local assets: %s", predicate)
	}
	if strings.Count(predicate, "source_materializations AS source_materialization") != 2 {
		t.Fatalf("predicate must require a current materialization for both providers: %s", predicate)
	}
}
