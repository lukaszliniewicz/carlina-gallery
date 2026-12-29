package photolist

import (
	"context"
	"errors"
	"fmt"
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
}

// A SourceFolder is the folder that somebody has chosen as a source.
type SourceFolder struct {
	Subfolder
	Library string `json:"library"`
	// Kind is "nextcloud" or "server".
	Kind string `json:"kind"`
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
}

// Folders returns the folder of each source with photos for this person.
func (repository *Repository) Folders(ctx context.Context, userID string) ([]SourceFolder, error) {
	folders := []SourceFolder{}
	err := repository.read(ctx, func(transaction pgx.Tx) error {
		search, err := newSearch(ctx, transaction, repository.Model, userID, Selection{})
		if err != nil {
			return err
		}
		found, err := search.countFolders(ctx, `
			SELECT top.folder_id AS top, folder.folder_id FROM carlina.source_folders AS top
			JOIN carlina.source_folders AS folder ON folder.source_binding_id = top.source_binding_id
			WHERE top.parent_id IS NULL AND top.source_binding_id = ANY($1::uuid[])`, search.sources())
		for _, folder := range found {
			for _, origin := range search.origins {
				if origin.ID == folder.source {
					folders = append(folders, SourceFolder{folder.Subfolder, origin.LibraryID, origin.Kind})
				}
			}
		}
		return err
	})
	return folders, err
}

// Folder returns what is in a folder. Folders without a photo for this person
// are left out, because their names say something about what is hidden.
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
		rows, _ := transaction.Query(ctx, `
			WITH RECURSIVE above AS (
				SELECT folder_id, parent_id, path, source_binding_id FROM carlina.source_folders
				WHERE folder_id = $1::uuid AND source_binding_id = ANY($2::uuid[])
				UNION
				SELECT folder.folder_id, folder.parent_id, folder.path, folder.source_binding_id
				FROM above JOIN carlina.source_folders AS folder ON folder.folder_id = above.parent_id
			)
			SELECT folder_id::text, path, source.library_id::text, CASE WHEN EXISTS (
				SELECT FROM carlina.library_memberships AS membership JOIN carlina.users AS person USING (user_id)
				WHERE membership.library_id = source.library_id AND membership.user_id = $3::uuid AND membership.state = 'active'
				  AND membership.role IN ('owner', 'manager')
				  AND CASE source.kind WHEN 'nextcloud_dav' THEN source.created_by = person.user_id ELSE person.system_role = 'admin' END
			) THEN source.source_binding_id::text ELSE '' END
			FROM above JOIN carlina.source_bindings AS source USING (source_binding_id)
			ORDER BY length(path)`, id, search.sources(), userID)
		var path string
		if _, err := pgx.ForEachRow(rows, []any{&folder.ID, &path, &folder.Library, &folder.Source}, func() error {
			folder.Path = append(folder.Path, FolderName{folder.ID, folderName(path)})
			return nil
		}); err != nil {
			return fmt.Errorf("read the path of a folder: %w", err)
		}
		if len(folder.Path) == 0 {
			return ErrNotFound
		}
		folder.FolderName = folder.Path[len(folder.Path)-1]
		folder.Path = folder.Path[:len(folder.Path)-1]
		found, err := search.countFolders(ctx, `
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
// be behind, so one photo of each has to pass the rule for photos.
func (search *search) countFolders(ctx context.Context, folders string, argument any) ([]countedFolder, error) {
	rows, _ := search.transaction.Query(ctx, `
		SELECT top.folder_id::text, top.path, top.source_binding_id::text, counted.photos, counted.example::text
		FROM (
			SELECT inside.top, count(*)::integer AS photos, any_value(photo.asset_id) AS example
			FROM (`+folders+`) AS inside JOIN carlina.listed_photos AS photo ON photo.folder_id = inside.folder_id AND photo.trashed_at IS NULL
			GROUP BY inside.top
		) AS counted JOIN carlina.source_folders AS top ON top.folder_id = counted.top
		ORDER BY lower(normalize(top.path, NFC)), top.folder_id`, argument)
	var counted []countedFolder
	var examples []string
	var folder countedFolder
	var path, example string
	if _, err := pgx.ForEachRow(rows, []any{&folder.ID, &path, &folder.source, &folder.Photos, &example}, func() error {
		folder.Name = folderName(path)
		counted, examples = append(counted, folder), append(examples, example)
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
		if allowed[examples[index]] {
			found = append(found, folder)
		}
	}
	return found, nil
}

// folderName leaves out what is above a folder. Where somebody has their photos
// on the server is nobody else's business.
func folderName(path string) string {
	if name := path[strings.LastIndexByte(path, '/')+1:]; name != "" {
		return name
	}
	return "Nextcloud" // everything there, which has no name
}
