package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	stagingDirectoryName  = ".staging"
	maximumObjectKeyBytes = 1024
	maximumCleanupBatch   = 10_000
)

var (
	backendKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	uuidPattern       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	digestPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	stageTokenPattern = regexp.MustCompile(`^stage-[a-zA-Z0-9]+$`)
)

// LocalStore implements immutable managed blobs on one private filesystem.
// The canonical root is retained internally and is never returned as an
// object locator.
type LocalStore struct {
	backendKey string
	root       string
	staging    string
	readOnly   bool
	// folders are those that are known to be on the disk themselves.
	folders sync.Map
}

// NewLocalStore prepares a private root and returns a local object store.
func NewLocalStore(backendKey, directory string) (*LocalStore, error) {
	backendKey, directory, err := validateLocalStoreArguments(backendKey, directory)
	if err != nil {
		return nil, err
	}
	if err := PrepareLocalDirectory(directory); err != nil {
		return nil, err
	}
	canonical, err := canonicalLocalStoreRoot(directory)
	if err != nil {
		return nil, err
	}
	staging := filepath.Join(canonical, stagingDirectoryName)
	if err := os.MkdirAll(staging, 0o750); err != nil {
		return nil, fmt.Errorf("create local storage staging directory: %w", err)
	}
	if err := rejectNonDirectory(staging); err != nil {
		return nil, err
	}
	return &LocalStore{backendKey: backendKey, root: canonical, staging: staging}, nil
}

// NewReadOnlyLocalStore opens an existing local object store without creating
// directories or testing write access. It is for processes which only need to
// read committed objects, such as the sandboxed embedding worker. The root and
// its staging directory must already exist and be private directories.
func NewReadOnlyLocalStore(backendKey, directory string) (*LocalStore, error) {
	backendKey, directory, err := validateLocalStoreArguments(backendKey, directory)
	if err != nil {
		return nil, err
	}
	canonical, err := canonicalLocalStoreRoot(directory)
	if err != nil {
		return nil, err
	}
	staging := filepath.Join(canonical, stagingDirectoryName)
	if err := rejectNonDirectory(staging); err != nil {
		return nil, err
	}
	return &LocalStore{backendKey: backendKey, root: canonical, staging: staging, readOnly: true}, nil
}

func validateLocalStoreArguments(backendKey, directory string) (string, string, error) {
	backendKey = strings.TrimSpace(backendKey)
	if !backendKeyPattern.MatchString(backendKey) {
		return "", "", fmt.Errorf("storage backend key must match %s", backendKeyPattern.String())
	}
	if strings.TrimSpace(directory) == "" {
		return "", "", fmt.Errorf("local storage directory must not be empty")
	}
	return backendKey, directory, nil
}

// canonicalLocalStoreRoot resolves a configured root to an existing absolute
// directory. It deliberately performs no filesystem mutation so it can be
// used inside a read-only service sandbox.
func canonicalLocalStoreRoot(directory string) (string, error) {
	canonical, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return "", fmt.Errorf("resolve local storage directory: %w", err)
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return "", fmt.Errorf("make local storage directory absolute: %w", err)
	}
	info, err := os.Lstat(canonical)
	if err != nil {
		return "", fmt.Errorf("inspect local storage directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", fmt.Errorf("local storage directory is not a private directory")
	}
	return canonical, nil
}

// BackendKey identifies the configuration binding used by catalog rows.
func (store *LocalStore) BackendKey() string { return store.backendKey }

// OriginalObjectKey returns the immutable per-library key for a source digest.
func OriginalObjectKey(libraryID, digest string) (string, error) {
	return contentAddressedObjectKey(libraryID, "originals", digest)
}

// CacheObjectKey returns the immutable per-library key for a source cache.
// Cache bytes are content-addressed but remain independently evictable from
// managed originals through their distinct namespace and catalog purpose.
func CacheObjectKey(libraryID, digest string) (string, error) {
	return contentAddressedObjectKey(libraryID, "cache", digest)
}

func contentAddressedObjectKey(libraryID, namespace, digest string) (string, error) {
	libraryID = strings.ToLower(strings.TrimSpace(libraryID))
	digest = strings.ToLower(strings.TrimSpace(digest))
	if !uuidPattern.MatchString(libraryID) {
		return "", fmt.Errorf("library ID is not a UUID")
	}
	if !digestPattern.MatchString(digest) {
		return "", fmt.Errorf("object digest must be 64 lowercase hexadecimal characters")
	}
	return path.Join("libraries", libraryID, namespace, "sha256", digest[:2], digest[2:4], digest), nil
}

// Stage streams at most maximumBytes into private durable staging while
// computing its content identity.
func (store *LocalStore) Stage(ctx context.Context, source io.Reader, maximumBytes int64) (result StagedObject, err error) {
	return store.stageObject(ctx, source, maximumBytes, "")
}

func (store *LocalStore) stageObject(ctx context.Context, source io.Reader, maximumBytes int64, token string) (StagedObject, error) {
	if err := store.requireWritable(); err != nil {
		return StagedObject{}, err
	}
	if source == nil {
		return StagedObject{}, fmt.Errorf("stage source must not be nil")
	}
	if maximumBytes < 1 || maximumBytes == math.MaxInt64 {
		return StagedObject{}, fmt.Errorf("stage byte limit must be between 1 and %d", int64(math.MaxInt64-1))
	}
	if err := ctx.Err(); err != nil {
		return StagedObject{}, err
	}

	var file *os.File
	var err error
	if token == "" {
		file, err = os.CreateTemp(store.staging, "stage-")
	} else {
		file, err = os.OpenFile(filepath.Join(store.staging, token), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return StagedObject{}, ErrObjectConflict
		}
	}
	if err != nil {
		return StagedObject{}, fmt.Errorf("create staged object: %w", err)
	}
	stagePath := file.Name()
	committed := false
	defer func() {
		if !committed {
			_ = file.Close()
			_ = os.Remove(stagePath)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return StagedObject{}, fmt.Errorf("protect staged object: %w", err)
	}

	written, digest, err := writeObject(ctx, file, source, maximumBytes)
	if err != nil {
		return StagedObject{}, err
	}
	// The contents have to be on the disk before Commit gives them their name. That of
	// the stage does not matter: after a power cut, nobody asks for it.
	if !temporaryInput(filepath.Base(stagePath)) {
		if err := file.Sync(); err != nil {
			return StagedObject{}, fmt.Errorf("sync staged object: %w", err)
		}
	}
	if err := file.Close(); err != nil {
		return StagedObject{}, fmt.Errorf("close staged object: %w", err)
	}

	committed = true
	return StagedObject{
		storeKey: store.backendKey,
		token:    filepath.Base(stagePath),
		Bytes:    written,
		SHA256:   digest,
	}, nil
}

// writeObject copies at most maximumBytes and returns how many there were, and their
// checksum. More than that is ErrObjectTooLarge.
func writeObject(ctx context.Context, file io.Writer, source io.Reader, maximumBytes int64) (int64, string, error) {
	hash := sha256.New()
	boundedSource := contextReader{ctx: ctx, source: source}
	written, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(boundedSource, maximumBytes))
	if err != nil {
		return 0, "", fmt.Errorf("write object: %w", err)
	}
	if written == maximumBytes {
		// Probe excess bytes in memory rather than writing outside the reserved
		// disk bound. The input reservation accounts for maximumBytes exactly.
		var probe [1]byte
		if _, err := io.ReadFull(boundedSource, probe[:]); err == nil {
			return 0, "", ErrObjectTooLarge
		} else if !errors.Is(err, io.EOF) {
			return 0, "", fmt.Errorf("probe object limit: %w", err)
		}
	}
	return written, hex.EncodeToString(hash.Sum(nil)), nil
}

// Create is that of ObjectStore. The file has its name from the beginning, which is
// harmless because nobody knows it yet.
func (store *LocalStore) Create(ctx context.Context, key string, contents io.Reader, maximumBytes int64) (created ObjectInfo, err error) {
	if err := store.requireWritable(); err != nil {
		return ObjectInfo{}, err
	}
	if contents == nil || maximumBytes < 1 {
		return ObjectInfo{}, fmt.Errorf("a new object needs contents and a limit")
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	key, objectPath, err := store.objectPath(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := store.ensureObjectParent(objectPath); err != nil {
		return ObjectInfo{}, err
	}
	file, err := os.OpenFile(objectPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ObjectInfo{}, ErrObjectConflict
	}
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("create object %q: %w", key, err)
	}
	defer func() {
		if err != nil {
			_ = file.Close()
			_ = os.Remove(objectPath)
		}
	}()
	written, digest, err := writeObject(ctx, file, contents, maximumBytes)
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := file.Close(); err != nil {
		return ObjectInfo{}, fmt.Errorf("close object %q: %w", key, err)
	}
	return ObjectInfo{Key: key, Bytes: written, SHA256: digest, Created: true}, nil
}

// syncsAtOnce is enough for the pictures of one photo. File systems with a journal,
// such as ext4, write it once for all files that are waited for at the same time.
const syncsAtOnce = 16

// Sync is that of ObjectStore.
func (store *LocalStore) Sync(ctx context.Context, keys ...string) error {
	if err := store.requireWritable(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var files, folders errgroup.Group
	files.SetLimit(syncsAtOnce)
	folders.SetLimit(syncsAtOnce)
	names := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		_, objectPath, err := store.objectPath(key)
		if err != nil {
			return errors.Join(err, files.Wait())
		}
		names[filepath.Dir(objectPath)] = struct{}{}
		files.Go(func() error { return syncFile(objectPath) })
	}
	if err := files.Wait(); err != nil {
		return fmt.Errorf("sync new objects: %w", err)
	}
	for folder := range names {
		folders.Go(func() error { return syncDirectory(folder) })
	}
	if err := folders.Wait(); err != nil {
		return fmt.Errorf("sync the folders of new objects: %w", err)
	}
	return nil
}

func syncFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// ReadStagedPrefix returns at most maximumBytes for bounded media validation.
func (store *LocalStore) ReadStagedPrefix(ctx context.Context, staged StagedObject, maximumBytes int) ([]byte, error) {
	if maximumBytes < 1 || maximumBytes > 64<<10 {
		return nil, fmt.Errorf("staged prefix limit must be between 1 and 65536")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stagePath, err := store.stagePath(staged)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(stagePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("staged object is unavailable")
	}
	if err != nil {
		return nil, fmt.Errorf("inspect staged object: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != staged.Bytes {
		return nil, fmt.Errorf("staged object facts are invalid")
	}
	file, err := os.Open(stagePath)
	if err != nil {
		return nil, fmt.Errorf("open staged object: %w", err)
	}
	prefix, readErr := io.ReadAll(io.LimitReader(contextReader{ctx: ctx, source: file}, int64(maximumBytes)))
	closeErr := file.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read staged object prefix: %w", readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close staged object prefix: %w", closeErr)
	}
	return prefix, nil
}

// Commit publishes a stage at key without ever replacing an existing object.
// A byte-identical existing object is an idempotent success.
func (store *LocalStore) Commit(ctx context.Context, staged StagedObject, key string) (ObjectInfo, error) {
	if err := store.requireWritable(); err != nil {
		return ObjectInfo{}, err
	}
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	stagePath, err := store.stagePath(staged)
	if err != nil {
		return ObjectInfo{}, err
	}
	key, objectPath, err := store.objectPath(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := store.ensureObjectParent(objectPath); err != nil {
		return ObjectInfo{}, err
	}
	info, err := os.Lstat(stagePath)
	if errors.Is(err, os.ErrNotExist) {
		return ObjectInfo{}, fmt.Errorf("staged object is unavailable")
	}
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("inspect staged object: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() != staged.Bytes || !digestPattern.MatchString(staged.SHA256) {
		return ObjectInfo{}, fmt.Errorf("staged object facts are invalid")
	}

	err = os.Link(stagePath, objectPath)
	created := err == nil
	if err != nil && !errors.Is(err, os.ErrExist) {
		return ObjectInfo{}, fmt.Errorf("publish immutable object %q: %w", key, err)
	}
	if !created {
		existing, hashErr := hashRegularFile(ctx, objectPath)
		if hashErr != nil {
			return ObjectInfo{}, fmt.Errorf("verify existing object %q: %w", key, hashErr)
		}
		if existing.Bytes != staged.Bytes || existing.SHA256 != staged.SHA256 {
			return ObjectInfo{}, ErrObjectConflict
		}
	}
	// Also if it was there already: whoever made it may not have come to this yet.
	if !temporaryInput(staged.token) {
		if err := syncDirectory(filepath.Dir(objectPath)); err != nil {
			return ObjectInfo{}, fmt.Errorf("sync committed object directory: %w", err)
		}
	}
	if err := os.Remove(stagePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ObjectInfo{}, fmt.Errorf("remove committed stage: %w", err)
	}
	committed, err := store.statPath(key, objectPath)
	if err != nil {
		return ObjectInfo{}, err
	}
	committed.SHA256 = staged.SHA256
	committed.Created = created
	return committed, nil
}

// Abort removes an unpublished stage. It is idempotent.
func (store *LocalStore) Abort(ctx context.Context, staged StagedObject) error {
	if err := store.requireWritable(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stagePath, err := store.stagePath(staged)
	if err != nil {
		return err
	}
	if err := os.Remove(stagePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove staged object: %w", err)
	}
	return nil
}

// Stat reports committed object facts without reading its contents.
func (store *LocalStore) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	key, objectPath, err := store.objectPath(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	return store.statPath(key, objectPath)
}

// Open returns a bounded range. A negative length means through end of object.
func (store *LocalStore) Open(ctx context.Context, key string, offset, length int64) (ReadResult, error) {
	if err := ctx.Err(); err != nil {
		return ReadResult{}, err
	}
	if offset < 0 || length < -1 {
		return ReadResult{}, ErrRangeNotSatisfiable
	}
	key, objectPath, err := store.objectPath(key)
	if err != nil {
		return ReadResult{}, err
	}
	object, err := store.statPath(key, objectPath)
	if err != nil {
		return ReadResult{}, err
	}
	if offset > object.Bytes {
		return ReadResult{}, ErrRangeNotSatisfiable
	}
	available := object.Bytes - offset
	if length < 0 || length > available {
		length = available
	}
	file, err := os.Open(objectPath)
	if errors.Is(err, os.ErrNotExist) {
		return ReadResult{}, ErrObjectNotFound
	}
	if err != nil {
		return ReadResult{}, fmt.Errorf("open object %q: %w", key, err)
	}
	return ReadResult{
		Reader: sectionReadCloser{Reader: io.NewSectionReader(file, offset, length), Closer: file},
		Object: object,
		Offset: offset,
		Length: length,
	}, nil
}

// Delete removes one committed object and never follows a symbolic link.
func (store *LocalStore) Delete(ctx context.Context, key string) error {
	parent, err := store.removeObject(ctx, key)
	if err != nil {
		return err
	}
	return syncDirectory(parent)
}

// removeObject validates and unlinks one committed object without syncing its
// parent. Callers must durably sync the directory that retains the removal.
func (store *LocalStore) removeObject(ctx context.Context, key string) (string, error) {
	if err := store.requireWritable(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, objectPath, err := store.objectPath(key)
	if err != nil {
		return "", err
	}
	if _, err := store.statPath(key, objectPath); err != nil {
		return "", err
	}
	if err := os.Remove(objectPath); errors.Is(err, os.ErrNotExist) {
		return "", ErrObjectNotFound
	} else if err != nil {
		return "", fmt.Errorf("delete object %q: %w", key, err)
	}
	return filepath.Dir(objectPath), nil
}

// CleanupStaging removes at most limit regular stage files strictly older
// than cutoff. Unknown entries and symlinks are left for operator inspection.
func (store *LocalStore) CleanupStaging(ctx context.Context, cutoff time.Time, limit int) (int, error) {
	if err := store.requireWritable(); err != nil {
		return 0, err
	}
	if limit < 1 || limit > maximumCleanupBatch {
		return 0, fmt.Errorf("staging cleanup limit must be between 1 and %d", maximumCleanupBatch)
	}
	entries, err := os.ReadDir(store.staging)
	if err != nil {
		return 0, fmt.Errorf("list staging objects: %w", err)
	}
	removed := 0
	for _, entry := range entries {
		if removed == limit {
			break
		}
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		if !stageTokenPattern.MatchString(entry.Name()) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		// Reservation-owned stages require the durable input/consumer lease
		// check; age alone must never delete a live source download.
		if strings.HasPrefix(entry.Name(), sourceInputStagePrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return removed, fmt.Errorf("inspect staged object: %w", err)
		}
		if !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(store.staging, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove stale staged object: %w", err)
		}
		removed++
	}
	if removed > 0 {
		if err := syncDirectory(store.staging); err != nil {
			return removed, fmt.Errorf("sync staging cleanup: %w", err)
		}
	}
	return removed, nil
}

// Probe performs a bounded write/remove check in the private staging area.
func (store *LocalStore) Probe(ctx context.Context) error {
	if err := store.requireWritable(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return ProbeLocalDirectory(store.staging)
}

func (store *LocalStore) requireWritable() error {
	if store.readOnly {
		return ErrReadOnlyStore
	}
	return nil
}

func (store *LocalStore) stagePath(staged StagedObject) (string, error) {
	if staged.storeKey != store.backendKey || !stageTokenPattern.MatchString(staged.token) {
		return "", fmt.Errorf("staged object does not belong to this store")
	}
	return filepath.Join(store.staging, staged.token), nil
}

func (store *LocalStore) objectPath(key string) (string, string, error) {
	key = strings.TrimSpace(key)
	if err := validateObjectKey(key); err != nil {
		return "", "", err
	}
	return key, filepath.Join(store.root, filepath.FromSlash(key)), nil
}

func validateObjectKey(key string) error {
	if key == "" || len(key) > maximumObjectKeyBytes || strings.ContainsAny(key, "\\\x00") ||
		strings.HasPrefix(key, "/") || path.Clean(key) != key {
		return fmt.Errorf("invalid storage object key")
	}
	for index, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return fmt.Errorf("invalid storage object key")
		}
		if index == 0 && segment == stagingDirectoryName {
			return fmt.Errorf("invalid storage object key")
		}
	}
	return nil
}

func (store *LocalStore) ensureObjectParent(objectPath string) error {
	relative, err := filepath.Rel(store.root, filepath.Dir(objectPath))
	if err != nil || relative == "." || strings.HasPrefix(relative, "..") || filepath.IsAbs(relative) {
		if err == nil && relative == "." {
			return nil
		}
		return fmt.Errorf("object parent escapes local store")
	}
	segments := strings.Split(relative, string(filepath.Separator))
	current := store.root
	for _, segment := range segments {
		parent := current
		current = filepath.Join(current, segment)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(current, 0o750); err != nil && !errors.Is(err, os.ErrExist) {
				return fmt.Errorf("create object directory: %w", err)
			}
			info, err = os.Lstat(current)
		}
		if err != nil {
			return fmt.Errorf("inspect object directory: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("object directory is not a private directory")
		}
		// A power cut must not take away a whole folder. Who finds one that is there
		// already does not know whether another writer has come to this yet. The folders of
		// temporary inputs do not matter, and there is one for each photo.
		if _, onDisk := store.folders.Load(current); !onDisk && segments[0] != sourceInputNamespace {
			if err := syncDirectory(parent); err != nil {
				return fmt.Errorf("sync the parent of an object directory: %w", err)
			}
			store.folders.Store(current, struct{}{})
		}
	}
	return nil
}

func (store *LocalStore) statPath(key, objectPath string) (ObjectInfo, error) {
	if err := store.verifyObjectParent(objectPath); errors.Is(err, os.ErrNotExist) {
		return ObjectInfo{}, ErrObjectNotFound
	} else if err != nil {
		return ObjectInfo{}, err
	}
	info, err := os.Lstat(objectPath)
	if errors.Is(err, os.ErrNotExist) {
		return ObjectInfo{}, ErrObjectNotFound
	}
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("inspect object %q: %w", key, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ObjectInfo{}, fmt.Errorf("object %q is not a regular file", key)
	}
	return ObjectInfo{Key: key, Bytes: info.Size(), Modified: info.ModTime().UTC()}, nil
}

func (store *LocalStore) verifyObjectParent(objectPath string) error {
	relative, err := filepath.Rel(store.root, filepath.Dir(objectPath))
	if err != nil || filepath.IsAbs(relative) || strings.HasPrefix(relative, "..") {
		return fmt.Errorf("object parent escapes local store")
	}
	if relative == "." {
		return nil
	}
	current := store.root
	for _, segment := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, segment)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("object directory is not a private directory")
		}
	}
	return nil
}

func rejectNonDirectory(directory string) error {
	info, err := os.Lstat(directory)
	if err != nil {
		return fmt.Errorf("inspect local storage directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("local storage staging path is not a private directory")
	}
	return nil
}

func hashRegularFile(ctx context.Context, objectPath string) (ObjectInfo, error) {
	info, err := os.Lstat(objectPath)
	if err != nil {
		return ObjectInfo{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ObjectInfo{}, fmt.Errorf("not a regular file")
	}
	file, err := os.Open(objectPath)
	if err != nil {
		return ObjectInfo{}, err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, contextReader{ctx: ctx, source: file})
	closeErr := file.Close()
	if copyErr != nil {
		return ObjectInfo{}, copyErr
	}
	if closeErr != nil {
		return ObjectInfo{}, closeErr
	}
	return ObjectInfo{Bytes: info.Size(), SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

type contextReader struct {
	ctx    context.Context
	source io.Reader
}

func (reader contextReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.source.Read(buffer)
}

type sectionReadCloser struct {
	io.Reader
	io.Closer
}
