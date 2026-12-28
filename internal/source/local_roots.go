package source

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

const (
	// maximumLocalPathBytes is what fits into the index of the paths in the
	// database, like the limit for Nextcloud.
	maximumLocalPathBytes = 2048
	maximumManifestBytes  = 1 << 20
)

var (
	ErrLocalUnsupported = errors.New("local read-only sources are unsupported on this platform")
	ErrLocalPath        = errors.New("local source path is invalid")
	ErrLocalUnsafe      = errors.New("local source entry is unsafe")

	errLocalRootWithdrawn = fmt.Errorf("%w: the operator does not offer this folder", ErrNotFound)
)

var localRootIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

// LocalRootManifest is deliberately small. HostPath is accepted only from the
// operator-controlled file and is never returned by public APIs.
type LocalRootManifest struct {
	Roots []LocalRootManifestEntry `json:"roots"`
}

type LocalRootManifestEntry struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	HostPath string `json:"path"`
}

// LocalRoot is what administrators see of a folder on this server that they may
// add. It has no host path.
type LocalRoot struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// LocalRoots are the folders on this server that administrators may add. They
// stay the same while the process runs, but every use opens them again by their
// path, so that a drive can go and come back.
type LocalRoots struct {
	roots map[string]localRoot
}

type localRoot struct {
	LocalRoot
	path string
}

// LocalEntry is a file or folder in a chosen folder. Path is relative to the
// folder that the operator offers, never a path of the server.
type LocalEntry struct {
	Path         string
	Name         string
	IsCollection bool
	// ExternalID stays the same when a file gets another name, if the disk can
	// tell. ETag changes with the content.
	ExternalID string
	ETag       string
	Size       int64
	ModifiedAt time.Time
	// Skipped says why the gallery leaves the entry out. It then has a name, and
	// a path if that can be one.
	Skipped string
	// Foreign is what somebody else has shared, or what is in external storage. In the
	// trash of Nextcloud there is at best a copy of it, with another ID.
	Foreign bool
}

// anyFolder is the mark of a folder on a drive that cannot tell folders apart.
const anyFolder = "folder"

// mark tells an entry from anything else that could be in its place: the ETag of a file,
// and the identity of a folder. In Nextcloud a file has its ID as well.
func (entry LocalEntry) mark() string {
	switch {
	case !entry.IsCollection && strings.HasPrefix(entry.ExternalID, cloudIdentity):
		return entry.ExternalID + " " + entry.ETag
	case !entry.IsCollection:
		return entry.ETag
	case entry.ExternalID == localPathIdentity(entry.Path):
		return anyFolder
	}
	return entry.ExternalID
}

// OpenServerFolders finds the folders on this server which administrators may
// add as sources: those in photoDirectory, or those that a manifest lists.
func OpenServerFolders(photoDirectory, manifestPath string, managedPaths ...string) (*LocalRoots, error) {
	if photoDirectory != "" {
		return LoadPhotoDirectory(photoDirectory, managedPaths...)
	}
	return LoadLocalRoots(manifestPath, managedPaths...)
}

// LoadLocalRoots reads the manifest of an operator and rejects overlap with
// every directory that Carlina manages. The error text deliberately does not
// include host paths.
func LoadLocalRoots(manifestPath string, managedPaths ...string) (*LocalRoots, error) {
	manifestPath = strings.TrimSpace(manifestPath)
	if manifestPath == "" {
		return &LocalRoots{}, nil
	}
	document, err := readLocalRootManifest(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read local source root manifest: %w", err)
	}
	var manifest LocalRootManifest
	decoder := json.NewDecoder(bytes.NewReader(document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decode local source root manifest: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode local source root manifest: trailing JSON value")
	}
	if len(manifest.Roots) > 128 {
		return nil, fmt.Errorf("local source root manifest exceeds 128 roots")
	}
	for index := range manifest.Roots {
		entry := &manifest.Roots[index]
		entry.ID = strings.TrimSpace(entry.ID)
		entry.Label = strings.TrimSpace(entry.Label)
		entry.HostPath = strings.TrimSpace(entry.HostPath)
	}
	return loadLocalRootEntries(manifest.Roots, managedPaths)
}

func loadLocalRootEntries(entries []LocalRootManifestEntry, managedPaths []string) (*LocalRoots, error) {
	roots := &LocalRoots{roots: make(map[string]localRoot, len(entries))}
	for _, entry := range entries {
		if !localRootIDPattern.MatchString(entry.ID) {
			return nil, fmt.Errorf("local source root ID is invalid")
		}
		if entry.Label == "" || len(entry.Label) > 200 || !utf8.ValidString(entry.Label) ||
			!norm.NFC.IsNormalString(entry.Label) || strings.ContainsAny(entry.Label, "\r\n\x00") {
			return nil, fmt.Errorf("local source root label is invalid")
		}
		if _, exists := roots.roots[entry.ID]; exists {
			return nil, fmt.Errorf("local source root IDs must be unique")
		}
		path, err := canonicalLocalDirectory(entry.HostPath)
		if err != nil {
			return nil, fmt.Errorf("open local source root %q: %w", entry.ID, err)
		}
		if err := rejectManagedOverlap(path, managedPaths); err != nil {
			return nil, fmt.Errorf("open local source root %q: %w", entry.ID, err)
		}
		for _, other := range roots.roots {
			if localDirectoriesOverlap(path, other.path) {
				return nil, fmt.Errorf("local source roots overlap: %w", ErrLocalUnsafe)
			}
		}
		roots.roots[entry.ID] = localRoot{LocalRoot: LocalRoot{ID: entry.ID, Label: entry.Label}, path: path}
	}
	return roots, nil
}

// rejectManagedOverlap keeps the files of the gallery itself out of the folders
// that can be scanned.
func rejectManagedOverlap(path string, managedPaths []string) error {
	folder, err := openLocalFolder(path, "/")
	if err != nil {
		return err
	}
	defer folder.Close()
	for _, managedPath := range managedPaths {
		if strings.TrimSpace(managedPath) == "" {
			continue
		}
		managed, err := canonicalComparablePath(managedPath)
		if err != nil {
			return fmt.Errorf("validate managed directory overlap: %w", err)
		}
		// Paths and directory identities cannot see a bind-mounted alias. Linux
		// mountinfo maps each visible path back to its backing subtree, so that a
		// folder cannot secretly name a managed one through another mountpoint.
		overlap := localDirectoriesOverlap(path, managed)
		if !overlap {
			if overlap, err = localMountBackedDirectoriesOverlap(path, managed, folder); err != nil {
				return fmt.Errorf("validate managed directory backing overlap: %w", err)
			}
		}
		if overlap {
			return fmt.Errorf("local source root overlaps a Carlina-managed directory: %w", ErrLocalUnsafe)
		}
	}
	return nil
}

// openFolder opens a folder that somebody chose. The caller closes it.
func (roots *LocalRoots) openFolder(rootID, path string) (*localFolder, error) {
	if roots == nil {
		return nil, errLocalRootWithdrawn
	}
	root, ok := roots.roots[rootID]
	if !ok {
		return nil, errLocalRootWithdrawn
	}
	if _, err := NormalizeLocalSourcePath(path); err != nil {
		return nil, err
	}
	return openLocalFolder(root.path, path)
}

// openFile opens a file in a chosen folder if it still has the ETag that the
// database knows.
func (roots *LocalRoots) openFile(rootID, folderPath, path, etag string) (*localFile, error) {
	folder, err := roots.openFolder(rootID, folderPath)
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	file, err := folder.open(path)
	if err != nil {
		return nil, err
	}
	if file.entry.ETag != etag {
		_ = file.Close()
		return nil, ErrChanged
	}
	return file, nil
}

// ListDirectories lists the folders directly in a folder, for somebody who
// chooses one. Other drives count, because one of them can be chosen.
func (roots *LocalRoots) ListDirectories(ctx context.Context, rootID, path string) ([]LocalDirectory, error) {
	folder, err := roots.openFolder(rootID, path)
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	entries, err := folder.list(ctx, path, true)
	if err != nil {
		return nil, err
	}
	directories := make([]LocalDirectory, 0, len(entries))
	for _, entry := range entries {
		if entry.IsCollection {
			directories = append(directories, LocalDirectory{Name: entry.Name, Path: entry.Path})
		}
	}
	return directories, nil
}

// NormalizeLocalSourcePath checks a path that is relative to a folder which the
// operator offers. It performs no filesystem access. Nobody can choose the trash.
func NormalizeLocalSourcePath(value string) (string, error) {
	if canonical, err := NormalizeSelectionPath(value); err != nil || canonical != value || len(value) > maximumLocalPathBytes ||
		slices.Contains(strings.Split(value, "/"), trashFolder) {
		return "", ErrLocalPath
	}
	return value, nil
}

func localPathRelativeTo(selectedPath, configuredPath string) (string, error) {
	if selectedPath == "/" {
		return configuredPath, nil
	}
	relative := strings.TrimPrefix(configuredPath, selectedPath)
	switch {
	case relative == "":
		return "/", nil
	case relative == configuredPath || relative[0] != '/':
		return "", ErrLocalUnsafe
	}
	return relative, nil
}

func joinLocalPath(parent, child string) string {
	if parent == "/" {
		return "/" + child
	}
	return parent + "/" + child
}

func readLocalRootManifest(manifestPath string) ([]byte, error) {
	info, err := os.Lstat(manifestPath)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maximumManifestBytes {
		return nil, fmt.Errorf("manifest must be a regular file no larger than %d bytes", maximumManifestBytes)
	}
	fd, err := unix.Open(manifestPath, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "local-source-root-manifest")
	if file == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("open manifest descriptor")
	}
	defer file.Close() //nolint:errcheck
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, fmt.Errorf("manifest changed while opening")
	}
	document, err := io.ReadAll(io.LimitReader(file, maximumManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(document) > maximumManifestBytes {
		return nil, fmt.Errorf("manifest exceeds %d bytes", maximumManifestBytes)
	}
	return document, nil
}

func (roots *LocalRoots) Root(rootID string) (LocalRoot, bool) {
	if roots == nil {
		return LocalRoot{}, false
	}
	root, ok := roots.roots[strings.TrimSpace(rootID)]
	return root.LocalRoot, ok
}

// Name is what people call a root, or its ID if it has no name.
func (roots *LocalRoots) Name(rootID string) string {
	if root, ok := roots.Root(rootID); ok && root.Label != "" {
		return root.Label
	}
	return rootID
}

func (roots *LocalRoots) ConfiguredRoots() []LocalRoot {
	result := make([]LocalRoot, 0, len(roots.roots))
	for _, root := range roots.roots {
		result = append(result, root.LocalRoot)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

func canonicalLocalDirectory(value string) (string, error) {
	if value == "" || !filepath.IsAbs(value) || filepath.Clean(value) != value {
		return "", fmt.Errorf("root path must be an absolute clean directory: %w", ErrLocalPath)
	}
	for current := value; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("stat root directory: %w", ErrNotFound)
			}
			return "", fmt.Errorf("stat root directory: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("root path is unsafe: %w", ErrLocalUnsafe)
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	return value, nil
}

func canonicalComparablePath(value string) (string, error) {
	if !filepath.IsAbs(value) {
		absolute, err := filepath.Abs(value)
		if err != nil {
			return "", err
		}
		value = absolute
	}
	value = filepath.Clean(value)
	if canonical, err := filepath.EvalSymlinks(value); err == nil {
		return canonical, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return value, nil
}

func localDirectoriesOverlap(first, second string) bool {
	first, second = filepath.Clean(first), filepath.Clean(second)
	if first == second || pathContains(first, second) || pathContains(second, first) {
		return true
	}
	firstInfo, firstErr := os.Stat(first)
	secondInfo, secondErr := os.Stat(second)
	if firstErr != nil || secondErr != nil {
		return false
	}
	return hasDirectoryAncestorIdentity(first, secondInfo) || hasDirectoryAncestorIdentity(second, firstInfo)
}

func pathContains(parent, candidate string) bool {
	relative, err := filepath.Rel(parent, candidate)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func hasDirectoryAncestorIdentity(path string, candidate os.FileInfo) bool {
	for {
		info, err := os.Stat(path)
		if err == nil && os.SameFile(info, candidate) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}
