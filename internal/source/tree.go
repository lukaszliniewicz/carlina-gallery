package source

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloudsettings"
)

// Why the gallery leaves out something that is in a folder. These codes are
// stored and shown to the owner of the source.
const (
	skippedForbidden   = "not_permitted" // Carlina or the Nextcloud account may not read it
	skippedMissing     = "not_found"     // a folder that Nextcloud listed but does not find
	skippedUnreadable  = "unreadable"    // the disk or Nextcloud reports an error
	skippedAway        = "storage_away"  // external storage that Nextcloud does not show at the moment
	skippedDrive       = "other_drive"   // another drive is mounted there
	skippedLink        = "link"          // a symbolic link
	skippedSpecial     = "special_file"  // a device, a pipe or a socket
	skippedName        = "name"          // the name is too long or no valid text
	skippedEmpty       = "empty"         // a file without content
	skippedUnsupported = "unsupported"   // no picture, or none that the gallery can show
)

// Why a source cannot be read as a whole.
const (
	unavailableSilent    = "not_reachable"    // Nextcloud or the disk does not answer
	unavailableMissing   = "not_found"        // the chosen folder does not exist
	unavailableForbidden = "not_permitted"    // the chosen folder may not be read
	unavailableEmpty     = "folder_empty"     // it is empty and not provably the same
	unavailableOther     = "other_folder"     // it holds none of the known photos and is not provably the same
	unavailablePassword  = "password_refused" // Nextcloud wants another app password
	unavailableOff       = "nextcloud_off"    // the administrator has switched Nextcloud off
	unavailableWithdrawn = "not_offered"      // the operator does not offer the folder any more
)

// found is a file or folder in a source.
type found struct {
	// ExternalID stays the same when it moves, if the source can tell.
	ExternalID  string
	Path        string
	Name        string
	ETag        string
	MediaType   string
	Bytes       int64
	ModifiedAt  *time.Time
	Permissions string
	// External is true in external storage of Nextcloud.
	External bool
}

// listing is what is directly in a folder.
type listing struct {
	folder  found
	folders []found
	files   []found
	// unread has the paths of what is there but cannot be used at the moment.
	// What is known of it stays as it is.
	unread  map[string]bool
	skipped skippedList
}

// skippedEntry counts what was left out for one reason and names some of it.
type skippedEntry struct {
	Reason   string   `json:"reason"`
	Count    int      `json:"count"`
	Examples []string `json:"examples"`
}

const skippedExamples = 3

// skippedList has its reasons in alphabetical order. Entries are added in the
// order of their names, so that nothing changes from one scan to the next.
type skippedList []skippedEntry

func (list *skippedList) add(reason, name string) {
	index, exists := list.find(reason)
	if !exists {
		*list = slices.Insert(*list, index, skippedEntry{Reason: reason, Examples: []string{}})
	}
	entry := &(*list)[index]
	entry.Count++
	if len(entry.Examples) < skippedExamples {
		entry.Examples = append(entry.Examples, strings.ToValidUTF8(name, "\uFFFD"))
	}
}

func (list skippedList) find(reason string) (int, bool) {
	return slices.BinarySearchFunc(list, reason, func(entry skippedEntry, reason string) int { return strings.Compare(entry.Reason, reason) })
}

// tree is a chosen folder with everything below it. Paths are those of the
// source, so that the chosen folder has one too.
type tree interface {
	// Root looks at the chosen folder, wherever that is by now. Its identity is
	// empty if the source cannot prove that it is the same one as another time.
	Root(context.Context) (root found, identity string, err error)
	List(ctx context.Context, path string) (listing, error)
	Close()
}

func newListing() listing {
	return listing{unread: make(map[string]bool), skipped: skippedList{}}
}

// leaveOut notes something that is there but cannot be used.
func (result *listing) leaveOut(reason, name, path string) {
	result.skipped.add(reason, name)
	result.unread[path] = true
}

// hides is true for what is there but cannot be used, and for what is in such a folder.
func (result *listing) hides(path string) bool {
	for path != "" {
		if result.unread[path] {
			return true
		}
		path = path[:max(0, strings.LastIndex(path, "/"))]
	}
	return false
}

func (result *listing) addFile(file found, mediaType string) {
	descriptor, err := imageformat.Resolve(file.Name, mediaType)
	switch {
	case err != nil:
		result.skipped.add(skippedUnsupported, file.Name)
	case file.Bytes == 0:
		// Somebody may still be copying it.
		result.leaveOut(skippedEmpty, file.Name, file.Path)
	default:
		file.MediaType = descriptor.MIME
		result.files = append(result.files, file)
	}
}

// nextcloudTree is a folder of a Nextcloud account.
type nextcloudTree struct {
	client   davClient
	user     string
	login    string
	password []byte
	chosen   string
}

func (tree *nextcloudTree) Close() { clearBytes(tree.password) }

func (tree *nextcloudTree) Root(ctx context.Context) (found, string, error) {
	entry, err := tree.client.StatDAVDirectory(ctx, tree.user, tree.login, tree.password, tree.chosen)
	if err != nil {
		return found{}, "", err
	}
	root := nextcloudEntry(entry)
	if root.External || entry.FileID == "" {
		return root, "", nil
	}
	return root, root.ExternalID, nil
}

func (tree *nextcloudTree) List(ctx context.Context, path string) (listing, error) {
	entries, err := tree.client.ListDAVDirectory(ctx, tree.user, tree.login, tree.password, path)
	if err != nil {
		return listing{}, err
	}
	result := newListing()
	result.folder = nextcloudEntry(entries[0])
	slices.SortFunc(entries[1:], func(first, second nextcloud.DAVEntry) int { return strings.Compare(first.Name, second.Name) })
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries[1:] {
		item := nextcloudEntry(entry)
		switch {
		case entry.BadName:
			result.skipped.add(skippedName, entry.Name)
			continue
		case entry.Unreadable || len(item.ExternalID) > maximumExternalIDBytes || seen[item.ExternalID]:
			result.leaveOut(skippedUnreadable, entry.Name, entry.Path)
		case entry.IsCollection:
			result.folders = append(result.folders, item)
		case entry.ContentLength != nil && *entry.ContentLength > 0 && !validMaterializationETag(entry.ETag):
			result.leaveOut(skippedUnreadable, entry.Name, entry.Path)
		default:
			result.addFile(item, entry.MediaType)
		}
		seen[item.ExternalID] = true
	}
	return result, nil
}

// trash gives the identities of the files and folders that Nextcloud keeps in the trash
// of the account, and of what is in some of these folders. It reports false if that is
// not certain.
func (tree *nextcloudTree) trash(ctx context.Context, folders []string) (identities []string, certain bool, err error) {
	client, ok := tree.client.(davTrashLister)
	if !ok {
		return nil, false, nil
	}
	entries, err := client.ListDAVTrash(ctx, tree.user, tree.login, tree.password)
	if err != nil {
		return nil, false, err
	}
	identities, certain = make([]string, 0, len(entries)), true
	// Without an ID it can be any of them.
	add := func(id string) { identities, certain = append(identities, cloudIdentity+id), certain && id != "" }
	for _, entry := range entries {
		if add(entry.FileID); !slices.Contains(folders, cloudIdentity+entry.FileID) {
			continue
		}
		able, ok := client.(davChangingClient)
		if !ok {
			return nil, false, nil
		}
		if err := tree.walkTrash(ctx, able, entry.Href, func(_ string, inside nextcloud.DAVEntry) error {
			add(inside.FileID)
			certain = certain && !inside.Unreadable && !inside.BadName // It can be a folder.
			return nil
		}); err != nil {
			return nil, false, err
		}
	}
	return identities, certain, nil
}

// walkTrash calls visit for everything in a folder in the trash, with its path below it.
func (tree *nextcloudTree) walkTrash(ctx context.Context, client davChangingClient, href string, visit func(string, nextcloud.DAVEntry) error) error {
	return walkCloud(func(below string) ([]nextcloud.DAVEntry, error) {
		return client.ListDAVTrashDirectory(ctx, tree.user, tree.login, tree.password, href+below)
	}, visit)
}

func walkCloud(list func(below string) ([]nextcloud.DAVEntry, error), visit func(string, nextcloud.DAVEntry) error) error {
	for waiting := []string{""}; len(waiting) > 0; {
		last := len(waiting) - 1
		folder := waiting[last]
		waiting = waiting[:last]
		entries, err := list(folder)
		if err != nil {
			return err
		}
		for _, entry := range entries[1:] {
			below := folder + "/" + entry.Name
			if err := visit(below, entry); err != nil {
				return err
			}
			if entry.IsCollection {
				waiting = append(waiting, below)
			}
		}
	}
	return nil
}

const maximumExternalIDBytes = 1024

// cloudIdentity begins what a scan knows something in Nextcloud by. Its ID follows.
const cloudIdentity = "fileid:"

// nextcloudEntry identifies files by their ID, which stays when they move.
func nextcloudEntry(entry nextcloud.DAVEntry) found {
	item := found{ExternalID: cloudIdentity + entry.FileID, Path: entry.Path, Name: entry.Name, ETag: entry.ETag,
		ModifiedAt: entry.ModifiedAt, Permissions: entry.Permissions, External: entry.MountType == "external"}
	if entry.FileID == "" {
		item.ExternalID = "path:" + entry.Path
	}
	if entry.ContentLength != nil {
		item.Bytes = *entry.ContentLength
	}
	return item
}

// localTree is a folder on this server.
type localTree struct {
	roots  *LocalRoots
	rootID string
	chosen string
	folder *localFolder
}

func (tree *localTree) Close() {
	if tree.folder != nil {
		tree.folder.Close()
	}
}

func (tree *localTree) Root(context.Context) (found, string, error) {
	folder, err := tree.roots.openFolder(tree.rootID, tree.chosen)
	if err != nil {
		return found{}, "", err
	}
	tree.Close()
	tree.folder = folder
	return found{ExternalID: cmp.Or(folder.identity, localPathIdentity(tree.chosen)), Path: tree.chosen}, folder.identity, nil
}

func (tree *localTree) List(ctx context.Context, path string) (listing, error) {
	entries, err := tree.folder.list(ctx, path, false)
	if err != nil {
		return listing{}, err
	}
	slices.SortFunc(entries, func(first, second LocalEntry) int { return strings.Compare(first.Name, second.Name) })
	result := newListing()
	for _, entry := range entries {
		item := found{ExternalID: entry.ExternalID, Path: entry.Path, Name: entry.Name}
		switch {
		case entry.Skipped == skippedLink, entry.Skipped == skippedSpecial:
			// Whatever photo or folder was there is not there any more.
			result.skipped.add(entry.Skipped, entry.Name)
		case entry.Skipped != "":
			result.leaveOut(entry.Skipped, entry.Name, entry.Path)
		case entry.IsCollection:
			result.folders = append(result.folders, item)
		default:
			item.ETag, item.Bytes, item.ModifiedAt = entry.ETag, entry.Size, &entry.ModifiedAt
			result.addFile(item, "")
		}
	}
	return result, nil
}

// openTree connects to a source. The caller closes the tree. The binding is nil
// for a folder on this server.
func (coordinator *Coordinator) openTree(ctx context.Context, source sourceAccess) (tree, nextcloudBinding, error) {
	if source.Kind == "local_readonly" {
		return &localTree{roots: coordinator.localRoots, rootID: source.RootReference, chosen: source.FolderPath}, nil, nil
	}
	credential, binding, err := coordinator.sourceCredential(ctx, source)
	if err != nil {
		clearBytes(credential.AppPassword)
		return nil, nil, err
	}
	return &nextcloudTree{client: binding.DAV(), user: source.CanonicalUserID, login: credential.LoginName,
		password: credential.AppPassword, chosen: source.RootReference}, binding, nil
}

// unavailable is an error that says why a source cannot be read at all.
type unavailable struct {
	reason string
	cause  error
}

func (problem *unavailable) Error() string { return "the source is not available: " + problem.reason }
func (problem *unavailable) Unwrap() error { return problem.cause }

func sourceUnavailable(err error) *unavailable {
	reason := unavailableSilent
	switch {
	case errors.Is(err, nextcloud.ErrUnauthorized):
		reason = unavailablePassword
	case errors.Is(err, nextcloudsettings.ErrSwitchedOff):
		reason = unavailableOff
	case errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, ErrLocalUnsafe):
		reason = unavailableForbidden
	case errors.Is(err, errLocalRootWithdrawn):
		reason = unavailableWithdrawn
	case errors.Is(err, nextcloud.ErrDAVNotFound), errors.Is(err, ErrNotFound):
		reason = unavailableMissing
	}
	return &unavailable{reason: reason, cause: err}
}

type queryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// recognisedIn is in how many folders a scan looks for a known photo.
const recognisedIn = 20

// reach looks for the chosen folder and makes sure that it is still the same
// one. The place of a drive that is not there is an empty folder, or one with
// something else in it, and then nothing may be concluded from what is missing.
func (coordinator *Coordinator) reach(ctx context.Context, database queryer, sourceID string, source sourceAccess, tree tree) (found, error) {
	root, identity, err := tree.Root(ctx)
	if err != nil {
		return found{}, sourceUnavailable(err)
	}
	if identity != "" && identity == source.RootIdentity {
		return root, nil
	}
	top, err := tree.List(ctx, root.Path)
	if err != nil {
		return found{}, sourceUnavailable(err)
	}
	if source.RootIdentity != "" && len(top.files)+len(top.folders)+len(top.skipped) == 0 && !hasTrash(tree) {
		return found{}, &unavailable{reason: unavailableEmpty}
	}
	rows, err := database.Query(ctx, `
		SELECT folder.path, array_agg(file.path), array_agg(file.content_length), array_agg(file.modified_at)
		FROM (
			SELECT folder_id, path FROM carlina.source_folders AS folder
			WHERE source_binding_id = $1::uuid AND EXISTS (
				SELECT FROM carlina.source_objects AS file
				WHERE file.folder_id = folder.folder_id AND file.state = 'active' AND file.mutation_state = 'active')
			ORDER BY random() LIMIT $2
		) AS folder
		JOIN carlina.source_objects AS file ON file.folder_id = folder.folder_id
		WHERE file.state = 'active' AND file.mutation_state = 'active'
		GROUP BY folder.path`, sourceID, recognisedIn)
	if err != nil {
		return found{}, fmt.Errorf("read known photos: %w", err)
	}
	type sample struct {
		Folder string
		Paths  []string
		Bytes  []*int64
		Times  []*time.Time
	}
	samples, err := pgx.CollectRows(rows, pgx.RowToStructByPos[sample])
	if err != nil {
		return found{}, fmt.Errorf("read known photos: %w", err)
	}
	for _, sample := range samples {
		inside, err := tree.List(ctx, sample.Folder)
		if err != nil {
			continue
		}
		there := make(map[string]found, len(inside.files))
		for _, file := range inside.files {
			there[file.Path] = file
		}
		for index, path := range sample.Paths {
			if file, exists := there[path]; exists && sample.Bytes[index] != nil && *sample.Bytes[index] == file.Bytes &&
				sameMoment(sample.Times[index], file.ModifiedAt) {
				return root, nil
			}
		}
	}
	if local, ok := tree.(*localTree); ok && len(samples) == 0 {
		// All photos can be in the trash. Then those there say whether it is the folder.
		none, there, err := knownInTrash(ctx, database, sourceID, local)
		if err != nil {
			return found{}, err
		}
		if none || there {
			return root, nil
		}
		return found{}, &unavailable{reason: unavailableOther}
	}
	if len(samples) > 0 {
		return found{}, &unavailable{reason: unavailableOther}
	}
	return root, nil
}

// knownInTrash looks for the photos that the gallery has moved to the trash of a folder on
// this server. There can be none, or one of them can be there.
func knownInTrash(ctx context.Context, database queryer, sourceID string, tree *localTree) (none, there bool, err error) {
	rows, _ := database.Query(ctx, `
		SELECT trash_path, content_length, modified_at FROM carlina.source_objects
		WHERE source_binding_id = $1::uuid AND mutation_state = 'trashed' AND state = 'active'
		  AND trash_path IS NOT NULL AND trash_emptied_at IS NULL
		ORDER BY random() LIMIT $2`, sourceID, recognisedIn)
	type file struct {
		Path       string
		Bytes      *int64
		ModifiedAt *time.Time
	}
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
	if err != nil {
		return false, false, fmt.Errorf("read photos in the trash: %w", err)
	}
	there = slices.ContainsFunc(files, func(file file) bool {
		found, err := tree.folder.look(file.Path)
		return err == nil && file.Bytes != nil && *file.Bytes == found.Size && sameMoment(file.ModifiedAt, &found.ModifiedAt)
	})
	return len(files) == 0, there, nil
}

// hasTrash is true for a folder on this server from which somebody has moved photos to
// the trash, maybe all of them. A listing does not say that.
func hasTrash(tree tree) bool {
	local, ok := tree.(*localTree)
	if !ok {
		return false
	}
	_, err := local.folder.look(joinLocalPath(local.chosen, trashFolder))
	return errors.Is(err, ErrChanged) // it is there, and no file
}

// sameMoment allows for the clocks of FAT drives. Their times are local ones, so
// that all of them shift with the time zone. Of files that were in Nextcloud before,
// only the second is known.
func sameMoment(first, second *time.Time) bool {
	if first == nil || second == nil {
		return first == second
	}
	return first.Truncate(time.Second).Sub(second.Truncate(time.Second))%(15*time.Minute) == 0
}

// SourceAnswers tells a file that cannot be read from a source that is out of
// reach. In the second case it asks for a scan, which finds out why.
func (coordinator *Coordinator) SourceAnswers(ctx context.Context, sourceID string) bool {
	pool := coordinator.repository.pool
	var source sourceAccess
	if err := pool.QueryRow(ctx, `
		SELECT `+sourceAccessColumns+` FROM carlina.source_bindings AS source`+sourceAccessJoins+`
		WHERE source.source_binding_id = $1::uuid AND `+readableSource, sourceID).Scan(source.columns()...); err != nil {
		return false
	}
	tree, _, err := coordinator.openTree(ctx, source)
	if err == nil {
		defer tree.Close()
		_, err = coordinator.reach(ctx, pool, sourceID, source, tree)
	}
	if err != nil {
		_, _ = pool.Exec(ctx, `
			UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp()
			WHERE source_binding_id = $1::uuid AND unavailable_since IS NULL`, sourceID)
	}
	return err == nil
}

// sourceCredential loads the password for the Nextcloud account of a source and
// connects to its server. The caller clears the password in any case.
func (coordinator *Coordinator) sourceCredential(ctx context.Context, target sourceAccess) (identity.ConnectorCredential, nextcloudBinding, error) {
	credential, err := coordinator.credentials.LoadNextcloudCredentialForWorker(ctx, target.ConnectorID)
	if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
		return credential, nil, ErrNotFound
	}
	if err != nil {
		return credential, nil, fmt.Errorf("load source worker connector credential: %w", err)
	}
	if credential.Account.ID != target.ConnectorID || credential.Account.ExternalSubject != target.CanonicalUserID ||
		credential.Account.State != "active" || !credential.Account.UpdatedAt.Equal(target.ConnectorUpdated) {
		return credential, nil, ErrNotFound
	}
	binding, err := coordinator.nextcloud.Bind(ctx, credential)
	if err != nil {
		return credential, nil, sourceFault(err)
	}
	return credential, binding, nil
}
