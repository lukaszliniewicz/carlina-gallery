// Package access contains SQL fragments that are shared by read-side access
// paths without importing a domain repository.
package access

// A photo from a folder on the server or from Nextcloud is joined to everything
// that decides whether it may be seen. Whether the folder can be read at the
// moment is not part of it: the photo stays visible during an outage, for the
// same people, until somebody disconnects its source. Neither is whether the
// file was edited: the old picture stays until the new one is ready.
//
// carlina.asset_source_permitted says the same inside the database.
const (
	permittedSourceFrom = `carlina.source_assets AS source_asset
		JOIN carlina.source_objects AS source_object
		  ON source_object.source_object_id = source_asset.source_object_id
		JOIN carlina.source_bindings AS source_binding
		  ON source_binding.source_binding_id = source_asset.source_binding_id
		JOIN carlina.source_selection_decisions AS source_selection_decision
		  ON source_selection_decision.source_object_id = source_asset.source_object_id
		 AND source_selection_decision.policy_id = source_binding.active_policy_id
		JOIN ` + SourceOwnerSQL

	ofAsset = `source_asset.asset_id = asset.asset_id
		AND source_asset.library_id = asset.library_id
		AND `
	permittedSourceWhere = ofAsset + PermittedFileSQL + ` AND ` + PermittedSourceSQL
	listedSourceWhere    = ofAsset + ListedFileSQL + ` AND ` + PermittedSourceSQL
)

// The rule has two halves. PermittedFileSQL is about one file. PermittedSourceSQL
// is about the whole source, and is asked for every list.
const (
	PermittedFileSQL = chosenFileSQL + ` AND source_object.mutation_state = 'active'`

	// ListedFileSQL decides whether the photo of a file is in
	// carlina.listed_photos, which also has the photos in the trash.
	ListedFileSQL = chosenFileSQL + ` AND (source_object.mutation_state = 'active') = (asset.state = 'active')`

	chosenFileSQL = `source_object.state = 'active' AND source_selection_decision.action = 'include'`

	PermittedSourceSQL = `source_binding.state <> 'revoked'
		AND source_owner.state = 'active'
		AND source_owner_membership.state = 'active'
		AND (source_binding.kind = 'nextcloud_dav'
			OR source_owner_membership.role IN ('owner', 'manager', 'contributor'))`

	// SourceOwnerSQL joins the person whose source it is to source_binding.
	SourceOwnerSQL = `carlina.users AS source_owner
		  ON source_owner.user_id = source_binding.created_by
		JOIN carlina.library_memberships AS source_owner_membership
		  ON source_owner_membership.library_id = source_binding.library_id
		 AND source_owner_membership.user_id = source_binding.created_by`
)

// CurrentAssetSourceVisibilitySQL authorizes the outer asset row against the
// current source of truth. The containing query must expose the outer aliases
// "asset" (carlina.assets) and "current_revision_blob" (the blob referenced by
// asset.current_revision_id). It is deliberately an EXISTS/NOT EXISTS
// predicate, so that it never multiplies rows.
//
// An asset without a source_assets row is one that the gallery keeps itself,
// except that a cached copy never counts as such if its source row is gone.
const CurrentAssetSourceVisibilitySQL = `
	(
		EXISTS (SELECT 1 FROM ` + permittedSourceFrom + ` WHERE ` + permittedSourceWhere + `)
		OR ` + keptByGallerySQL + `
	)
`

const keptByGallerySQL = `(
			NOT EXISTS (
				SELECT 1
				FROM carlina.source_assets AS managed_local_source_asset
				WHERE managed_local_source_asset.asset_id = asset.asset_id
				  AND managed_local_source_asset.library_id = asset.library_id
			)
			AND current_revision_blob.purpose = 'original'
		)`

// PlaceWithheldSQL says that the person of a "membership" must not have the
// original of a "revision": the file has the exact place in it, and this person
// sees places only roughly or not at all. It does not matter whether somebody has
// put the photo elsewhere on the map, because the file still says the same.
const PlaceWithheldSQL = `(membership.location_precision <> 'exact' AND EXISTS (
	SELECT FROM carlina.asset_revision_location_facts AS place_in_file WHERE place_in_file.revision_id = revision.revision_id))`

const (
	// ListedStateSQL is about the photos that lists have: also those in the trash,
	// and on the way there and back.
	ListedStateSQL = `asset.state IN ('active', 'trash_pending', 'trashed', 'restore_pending', 'purge_pending')`

	// ListedAssetSourceVisibilitySQL is CurrentAssetSourceVisibilitySQL for lists.
	// Who may see a photo also sees it in the trash.
	ListedAssetSourceVisibilitySQL = `(` + ListedStateSQL + ` AND (
		EXISTS (SELECT 1 FROM ` + permittedSourceFrom + ` WHERE ` + listedSourceWhere + `)
		OR ` + keptByGallerySQL + `
	))`
)
