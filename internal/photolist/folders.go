package photolist

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ErrNotFound is the answer for what is gone and for what this person may not
// see. Nobody learns which of the two it is.
var ErrNotFound = errors.New("not found")

func isID(text string) bool { return new(pgtype.UUID).Scan(text) == nil }

type FolderName struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Subfolder struct {
	FolderName
	// Photos counts what is in the folder and in all folders below it.
	Photos int `json:"photos"`
	// HasFolders says that this person finds other folders in it.
	HasFolders bool `json:"has_folders,omitempty"`
}

// FolderRights is what somebody may do with files in a folder.
type FolderRights struct {
	// MayChange is about making, renaming, moving and deleting folders there.
	MayChange bool `json:"may_change,omitempty"`
	// MayReceive is about putting photos there.
	MayReceive bool `json:"may_receive,omitempty"`
}

// A SourceFolder is the folder that somebody has chosen as a source.
type SourceFolder struct {
	Subfolder
	Library string `json:"library"`
	// Kind is "nextcloud" or "server".
	Kind string `json:"kind"`
	FolderRights
}

type Folder struct {
	FolderName
	Library string `json:"library"`
	// Path has the folders above this one, beginning with that of the source.
	Path    []FolderName `json:"path"`
	Folders []Subfolder  `json:"folders"`
	// Photos counts those directly in this folder.
	Photos int `json:"photos"`
	// Source is only there for somebody who may leave the folder out.
	Source string `json:"source,omitempty"`
	FolderRights
}

// folderRights are those in the folders of some sources, by their IDs.
func (search *search) folderRights(ctx context.Context) (map[string]FolderRights, error) {
	rows, _ := search.transaction.Query(ctx, `
		-- as in Coordinator.usableFolder
		SELECT source.source_binding_id::text, membership.role IN ('owner', 'manager')
		FROM carlina.source_bindings AS source
		JOIN carlina.library_memberships AS membership ON membership.library_id = source.library_id AND membership.user_id = $2::uuid
		WHERE source.source_binding_id = ANY($1::uuid[]) AND source.may_change AND source.state = 'active'
		  AND (source.kind = 'local_readonly' OR source.created_by = membership.user_id)
		  AND membership.state = 'active' AND membership.role <> 'viewer'`, search.sources(), search.userID)
	rights := map[string]FolderRights{}
	var id string
	var all bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &all}, func() error {
		rights[id] = FolderRights{all, true}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("read what a person may do in folders: %w", err)
	}
	return rights, nil
}

// Folders returns the folder of each source with photos for this person, or into which
// they can put some.
func (repository *Repository) Folders(ctx context.Context, userID string) ([]SourceFolder, error) {
	folders := []SourceFolder{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, Selection{})
		if err != nil {
			return err
		}
		search.serverFolder = repository.ServerFolder
		rights, err := search.folderRights(ctx)
		if err != nil {
			return err
		}
		found, err := search.countFolders(ctx, rights, `
			SELECT top.folder_id AS top, folder.folder_id FROM carlina.source_folders AS top
			JOIN carlina.source_folders AS folder ON folder.source_binding_id = top.source_binding_id
			WHERE top.parent_id IS NULL AND top.source_binding_id = ANY($1::uuid[])`, search.sources())
		for _, folder := range found {
			for _, origin := range search.origins {
				if origin.ID == folder.source {
					folders = append(folders, SourceFolder{folder.Subfolder, origin.LibraryID, origin.Kind, rights[origin.ID]})
				}
			}
		}
		slices.SortStableFunc(folders, func(a, b SourceFolder) int {
			return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
		return err
	})
	return folders, err
}

// Folder returns what is in a folder. Folders without a photo for this person
// are left out, because their names say something about what is hidden. But whoever can
// put photos into folders sees all of them.
func (repository *Repository) Folder(ctx context.Context, userID, id string) (Folder, error) {
	if !isID(id) {
		return Folder{}, ErrNotFound
	}
	folder := Folder{Path: []FolderName{}, Folders: []Subfolder{}}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, Selection{})
		if err != nil {
			return err
		}
		search.serverFolder = repository.ServerFolder
		rows, _ := transaction.Query(ctx, `
			WITH RECURSIVE above AS (
				SELECT folder_id, parent_id, path, source_binding_id FROM carlina.source_folders
				WHERE folder_id = $1::uuid AND source_binding_id = ANY($2::uuid[]) AND NOT in_trash
				UNION
				SELECT folder.folder_id, folder.parent_id, folder.path, folder.source_binding_id
				FROM above JOIN carlina.source_folders AS folder ON folder.folder_id = above.parent_id
			)
			SELECT folder_id::text, path, `+rootIDSQL+`, source_binding.library_id::text, CASE WHEN EXISTS (
				SELECT FROM carlina.library_memberships AS membership JOIN carlina.users AS person USING (user_id)
				WHERE membership.library_id = source_binding.library_id AND membership.user_id = $3::uuid AND membership.state = 'active'
				  AND membership.role IN ('owner', 'manager') AND source_binding.state = 'active'
				  -- as in Repository.authorizeSelection
				  AND CASE source_binding.kind WHEN 'nextcloud_dav' THEN EXISTS (
					SELECT FROM carlina.source_grants AS source_grant
					JOIN carlina.connector_accounts AS account USING (connector_account_id)
					JOIN carlina.connector_credentials AS credential USING (connector_account_id)
					WHERE source_grant.source_grant_id = source_binding.nextcloud_source_grant_id AND source_grant.state = 'active'
					  AND account.user_id = person.user_id AND account.state = 'active'
					  AND credential.secret_kind = 'app_password' AND credential.state = 'active'
				  ) ELSE person.system_role = 'admin' END
			) THEN source_binding.source_binding_id::text ELSE '' END, source_binding.source_binding_id::text
			FROM above JOIN carlina.source_bindings AS source_binding USING (source_binding_id)
			ORDER BY length(path)`, id, search.sources(), userID)
		var path, rootID, source string
		if _, err := pgx.ForEachRow(rows, []any{&folder.ID, &path, &rootID, &folder.Library, &folder.Source, &source}, func() error {
			folder.Path = append(folder.Path, FolderName{folder.ID, search.folderName(path, rootID)})
			return nil
		}); err != nil {
			return fmt.Errorf("read the path of a folder: %w", err)
		}
		if len(folder.Path) == 0 {
			return ErrNotFound
		}
		folder.FolderName = folder.Path[len(folder.Path)-1]
		folder.Path = folder.Path[:len(folder.Path)-1]
		rights, err := search.folderRights(ctx)
		if err != nil {
			return err
		}
		folder.FolderRights = rights[source]
		found, err := search.countFolders(ctx, rights, `
			WITH RECURSIVE below AS (
				SELECT folder_id AS top, folder_id FROM carlina.source_folders WHERE parent_id = $1::uuid
				UNION
				SELECT below.top, folder.folder_id FROM below JOIN carlina.source_folders AS folder ON folder.parent_id = below.folder_id
			)
			SELECT $1::uuid AS top, $1::uuid AS folder_id UNION ALL SELECT top, folder_id FROM below`, folder.ID)
		if err == nil && len(found) == 0 {
			return ErrNotFound
		}
		for _, inside := range found {
			if inside.ID == folder.ID {
				folder.Photos = inside.Photos
			} else {
				folder.Folders = append(folder.Folders, inside.Subfolder)
			}
		}
		return err
	})
	if err != nil {
		return Folder{}, err
	}
	return folder, nil
}

type countedFolder struct {
	Subfolder
	source string
}

// countFolders counts the photos of folders in the order of their names. The
// given query says which folders belong to each of them. The list of photos may
// be behind, so one photo of each has to pass the rule for photos. A folder without
// photos counts for somebody with rights there, and nobody else learns that it is there.
func (search *search) countFolders(ctx context.Context, rights map[string]FolderRights, folders string, argument any) ([]countedFolder, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT top.folder_id::text, top.path, `+rootIDSQL+`, top.source_binding_id::text, counted.photos, COALESCE(counted.example::text, ''),
			counted.below OR top.source_binding_id = ANY($2::uuid[]) AND EXISTS (
				SELECT FROM carlina.source_folders AS inside
				WHERE inside.parent_id = top.folder_id AND inside.absent_since IS NULL AND NOT inside.in_trash)
		FROM (
			SELECT inside.top, count(photo.asset_id)::integer AS photos, any_value(photo.asset_id) AS example,
				COALESCE(bool_or(photo.folder_id <> inside.top), false) AS below
			FROM (`+folders+`) AS inside LEFT JOIN carlina.listed_photos AS photo ON photo.folder_id = inside.folder_id AND photo.trashed_at IS NULL
			GROUP BY inside.top
		) AS counted JOIN carlina.source_folders AS top ON top.folder_id = counted.top
		JOIN carlina.source_bindings AS source_binding ON source_binding.source_binding_id = top.source_binding_id
		WHERE counted.photos > 0 OR top.source_binding_id = ANY($2::uuid[]) AND top.absent_since IS NULL AND NOT top.in_trash
		ORDER BY lower(normalize(top.path, NFC)), top.folder_id`, argument, slices.Collect(maps.Keys(rights)))
	var counted []countedFolder
	var examples, shownBy []string
	var folder countedFolder
	var path, rootID, example string
	if _, err := pgx.ForEachRow(rows, []any{&folder.ID, &path, &rootID, &folder.source, &folder.Photos, &example, &folder.HasFolders}, func() error {
		folder.Name = search.folderName(path, rootID)
		counted = append(counted, folder)
		if example != "" {
			examples = append(examples, example)
		}
		shownBy = append(shownBy, example)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("count the photos of folders: %w", err)
	}
	shown, err := Load(ctx, search.transaction, search.userID, examples)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, photo := range shown {
		allowed[photo.ID] = true
	}
	found := counted[:0]
	for index, folder := range counted {
		if shownBy[index] == "" || allowed[shownBy[index]] {
			found = append(found, folder)
		}
	}
	return found, nil
}

// rootIDSQL is the folder of this server to which a source belongs, or nothing for one in
// a Nextcloud.
const rootIDSQL = `CASE source_binding.kind WHEN 'local_readonly' THEN source_binding.root_reference ELSE '' END`

// folderName leaves out what is above a folder. Where somebody has their photos
// on the server is nobody else's business.
func (search *search) folderName(path, rootID string) string {
	if name := path[strings.LastIndexByte(path, '/')+1:]; name != "" {
		return name
	}
	switch {
	case rootID == "":
		return "Nextcloud" // everything there, which has no name
	case search.serverFolder == nil:
		return rootID
	}
	return search.serverFolder(rootID)
}
