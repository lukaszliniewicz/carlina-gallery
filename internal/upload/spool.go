package upload

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/observability"
)

const (
	spoolTokenBytes    = 32
	spoolTokenLength   = 43
	spoolFileMode      = 0o600
	spoolDirectoryMode = 0o700
)

var (
	spoolTokenPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	spoolFilePattern   = regexp.MustCompile(`^(\.tmp-)?[A-Za-z0-9_-]{43}(-[A-Za-z0-9_-]{22})?$`)
	spoolDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

	// ErrSpoolUnavailable is deliberately path-free. Callers can retain the
	// durable intent and retry or repair without disclosing local staging facts.
	ErrSpoolUnavailable = errors.New("upload spool is unavailable")
	// ErrSpoolMissing is a redacted durable-state mismatch: an intent refers to
	// a spool object that no longer exists.
	ErrSpoolMissing = errors.New("upload spool object is unavailable")
	// ErrSpoolCorrupt means an otherwise addressed spool object fails its
	// expected immutable facts or private filesystem invariants.
	ErrSpoolCorrupt = errors.New("upload spool object is not trustworthy")

	errSpoolFactsMismatch = errors.New("upload spool facts mismatch")
)

// spoolFailure says what went wrong, without the path.
func spoolFailure(err error) error {
	return fmt.Errorf("%w: %s", ErrSpoolUnavailable, observability.Cause(err))
}

// Spool keeps browser-upload bytes available across a process restart while a
// provider publication or source materialization is retried. Its root and all
// object names are private implementation details; callers retain only opaque
// tokens and immutable content facts in the database.
type Spool struct {
	root string
	// unused is held while a file is deleted because nobody uses it, and while somebody
	// begins to use it again.
	unused sync.RWMutex
}

// SpoolObject is the durable, private object identity used to reopen an upload
// stream. It intentionally exposes no filesystem location.
type SpoolObject struct {
	Token  string
	Bytes  int64
	SHA256 string
}

// NewSpool creates or verifies one exact private root. The configured root
// must already be an absolute, clean, non-symlink path below an existing,
// canonical parent; accepting a relative path or silently following a
// symlink would make persisted opaque tokens ambiguous.
func NewSpool(root string) (*Spool, error) {
	if root == "" || !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return nil, ErrInvalidInput
	}
	parent := filepath.Dir(root)
	parentInfo, err := os.Lstat(parent)
	if err != nil || !validSpoolParent(parentInfo) {
		return nil, ErrSpoolUnavailable
	}
	canonicalParent, err := filepath.EvalSymlinks(parent)
	if err != nil || canonicalParent != parent {
		return nil, ErrSpoolUnavailable
	}

	created := false
	rootInfo, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(root, spoolDirectoryMode); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, ErrSpoolUnavailable
		}
		created = true
		rootInfo, err = os.Lstat(root)
	}
	if err != nil || !validSpoolDirectory(rootInfo) {
		return nil, ErrSpoolUnavailable
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil || canonicalRoot != root {
		return nil, ErrSpoolUnavailable
	}
	if created {
		if err := syncSpoolDirectory(parent); err != nil {
			return nil, spoolFailure(err)
		}
	}
	if err := syncSpoolDirectory(root); err != nil {
		return nil, spoolFailure(err)
	}
	return &Spool{root: root}, nil
}

// NewSpoolToken returns a closed 256-bit URL-safe token suitable for both the
// private spool filename and a durable upload_intents.spool_token value.
func NewSpoolToken() (string, error) {
	value := make([]byte, spoolTokenBytes)
	if _, err := io.ReadFull(rand.Reader, value); err != nil {
		return "", ErrSpoolUnavailable
	}
	return base64.RawURLEncoding.EncodeToString(value), nil
}

// Receive writes source exactly once into the private spool. A successful
// replay with the same token and bytes is idempotent; a different stream can
// never replace the existing object and returns ErrConflict.
func (spool *Spool) Receive(ctx context.Context, token string, source io.Reader, maximumBytes int64) (result SpoolObject, err error) {
	if !validSpoolToken(token) || source == nil || maximumBytes < 1 || maximumBytes == math.MaxInt64 {
		return SpoolObject{}, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return SpoolObject{}, err
	}
	if err := spool.requireRoot(); err != nil {
		return SpoolObject{}, err
	}

	temporary, temporaryPath, err := spool.createTemporary(token)
	if err != nil {
		return SpoolObject{}, err
	}
	closed := false
	cleanup := true
	defer func() {
		if !closed {
			if closeErr := temporary.Close(); closeErr != nil && err == nil {
				err = ErrSpoolUnavailable
			}
		}
		if cleanup {
			if cleanupErr := spool.removeTemporary(temporaryPath); cleanupErr != nil && err == nil {
				err = cleanupErr
			}
		}
	}()

	hash := sha256.New()
	var bytesWritten int64
	buffer := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return SpoolObject{}, err
		}
		read, readErr := source.Read(buffer)
		if read < 0 || read > len(buffer) {
			return SpoolObject{}, ErrSpoolUnavailable
		}
		if read > 0 {
			if int64(read) > maximumBytes-bytesWritten {
				return SpoolObject{}, ErrTooLarge
			}
			if _, writeErr := writeSpoolBytes(ctx, temporary, buffer[:read]); writeErr != nil {
				return SpoolObject{}, writeErr
			}
			if _, writeErr := hash.Write(buffer[:read]); writeErr != nil {
				return SpoolObject{}, ErrSpoolUnavailable
			}
			bytesWritten += int64(read)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return SpoolObject{}, spoolFailure(readErr)
		}
		if read == 0 {
			return SpoolObject{}, ErrSpoolUnavailable
		}
	}
	if bytesWritten < 1 {
		return SpoolObject{}, ErrInvalidContent
	}
	if err := temporary.Chmod(spoolFileMode); err != nil {
		return SpoolObject{}, spoolFailure(err)
	}
	if err := temporary.Sync(); err != nil {
		return SpoolObject{}, spoolFailure(err)
	}
	if err := temporary.Close(); err != nil {
		return SpoolObject{}, spoolFailure(err)
	}
	closed = true

	result = SpoolObject{Token: token, Bytes: bytesWritten, SHA256: hex.EncodeToString(hash.Sum(nil))}
	finalPath, err := spool.objectPath(token)
	if err != nil {
		return SpoolObject{}, err
	}
	spool.unused.RLock()
	defer spool.unused.RUnlock()
	linkErr := os.Link(temporaryPath, finalPath)
	if linkErr == nil {
		if err := os.Remove(temporaryPath); err != nil {
			return SpoolObject{}, spoolFailure(err)
		}
		cleanup = false
		if err := syncSpoolDirectory(spool.root); err != nil {
			return SpoolObject{}, spoolFailure(err)
		}
		return result, nil
	}
	if !errors.Is(linkErr, os.ErrExist) {
		return SpoolObject{}, spoolFailure(linkErr)
	}

	matching, verifyErr := spool.matches(ctx, result)
	if verifyErr != nil {
		return SpoolObject{}, verifyErr
	}
	if !matching {
		return SpoolObject{}, ErrConflict
	}
	// RemoveUnused goes by this time.
	if err := os.Chtimes(finalPath, time.Time{}, time.Now()); err != nil {
		return SpoolObject{}, spoolFailure(err)
	}
	return result, nil
}

// Open verifies immutable facts before returning a seekable spool file at
// offset zero. It does not disclose the private path in either value or error.
func (spool *Spool) Open(ctx context.Context, object SpoolObject) (*os.File, error) {
	if !validSpoolObject(object) {
		return nil, ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := spool.requireRoot(); err != nil {
		return nil, err
	}
	file, err := spool.openExpected(ctx, object)
	if errors.Is(err, errSpoolFactsMismatch) {
		return nil, ErrSpoolCorrupt
	}
	return file, err
}

// Remove deletes only the exact, token-addressed private regular file and
// fsyncs the spool directory. It refuses symlinks, directories, and any file
// whose permissions are no longer private.
func (spool *Spool) Remove(ctx context.Context, token string) error {
	if !validSpoolToken(token) {
		return ErrInvalidInput
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := spool.requireRoot(); err != nil {
		return err
	}
	objectPath, err := spool.objectPath(token)
	if err != nil {
		return err
	}
	info, err := os.Lstat(objectPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !validSpoolFile(info) {
		return ErrSpoolUnavailable
	}
	if err := os.Remove(objectPath); err != nil {
		return spoolFailure(err)
	}
	if err := syncSpoolDirectory(spool.root); err != nil {
		return spoolFailure(err)
	}
	return nil
}

// RemoveUnused deletes the files that nobody has written or sent again since the
// cutoff. Whatever else is in the folder stays.
func (spool *Spool) RemoveUnused(ctx context.Context, cutoff time.Time) error {
	if err := spool.requireRoot(); err != nil {
		return err
	}
	entries, err := os.ReadDir(spool.root)
	if err != nil {
		return spoolFailure(err)
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !spoolFilePattern.MatchString(entry.Name()) {
			continue
		}
		if err := spool.removeUnused(filepath.Join(spool.root, entry.Name()), cutoff); err != nil && !errors.Is(err, os.ErrNotExist) {
			return spoolFailure(err)
		}
	}
	if err := syncSpoolDirectory(spool.root); err != nil {
		return spoolFailure(err)
	}
	return nil
}

func (spool *Spool) removeUnused(path string, cutoff time.Time) error {
	spool.unused.Lock()
	defer spool.unused.Unlock()
	info, err := os.Lstat(path)
	if err != nil || !validSpoolFile(info) || !info.ModTime().Before(cutoff) {
		return err
	}
	return os.Remove(path)
}

func (spool *Spool) createTemporary(token string) (*os.File, string, error) {
	suffix := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, suffix); err != nil {
		return nil, "", ErrSpoolUnavailable
	}
	name := ".tmp-" + token + "-" + base64.RawURLEncoding.EncodeToString(suffix)
	path := filepath.Join(spool.root, name)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, spoolFileMode)
	if err != nil {
		return nil, "", spoolFailure(err)
	}
	info, err := file.Stat()
	if err != nil || !validSpoolFile(info) {
		_ = file.Close()
		_ = os.Remove(path)
		return nil, "", ErrSpoolUnavailable
	}
	return file, path, nil
}

func (spool *Spool) removeTemporary(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return spoolFailure(err)
	}
	if err := syncSpoolDirectory(spool.root); err != nil {
		return spoolFailure(err)
	}
	return nil
}

func (spool *Spool) matches(ctx context.Context, expected SpoolObject) (bool, error) {
	file, err := spool.openExpected(ctx, expected)
	if errors.Is(err, errSpoolFactsMismatch) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := file.Close(); err != nil {
		return false, spoolFailure(err)
	}
	return true, nil
}

func (spool *Spool) openExpected(ctx context.Context, expected SpoolObject) (*os.File, error) {
	objectPath, err := spool.objectPath(expected.Token)
	if err != nil {
		return nil, err
	}
	linkedInfo, err := os.Lstat(objectPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrSpoolMissing
	}
	if err != nil || !validSpoolFile(linkedInfo) {
		return nil, ErrSpoolUnavailable
	}
	if linkedInfo.Size() != expected.Bytes {
		return nil, errSpoolFactsMismatch
	}
	file, err := os.Open(objectPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrSpoolMissing
	}
	if err != nil {
		return nil, spoolFailure(err)
	}
	info, err := file.Stat()
	if err != nil || !validSpoolFile(info) || !os.SameFile(linkedInfo, info) {
		_ = file.Close()
		return nil, ErrSpoolUnavailable
	}
	if info.Size() != expected.Bytes {
		_ = file.Close()
		return nil, errSpoolFactsMismatch
	}

	hash := sha256.New()
	read, readErr := io.Copy(hash, contextSpoolReader{ctx: ctx, source: io.LimitReader(file, expected.Bytes+1)})
	if readErr != nil {
		_ = file.Close()
		if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
			return nil, readErr
		}
		return nil, ErrSpoolUnavailable
	}
	if read != expected.Bytes || hex.EncodeToString(hash.Sum(nil)) != expected.SHA256 {
		_ = file.Close()
		return nil, errSpoolFactsMismatch
	}
	if info, err = file.Stat(); err != nil || !validSpoolFile(info) || !os.SameFile(linkedInfo, info) || info.Size() != expected.Bytes {
		_ = file.Close()
		return nil, ErrSpoolUnavailable
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		return nil, ErrSpoolUnavailable
	}
	return file, nil
}

func (spool *Spool) requireRoot() error {
	if spool == nil || spool.root == "" {
		return ErrSpoolUnavailable
	}
	info, err := os.Lstat(spool.root)
	if err != nil || !validSpoolDirectory(info) {
		return ErrSpoolUnavailable
	}
	canonicalRoot, err := filepath.EvalSymlinks(spool.root)
	if err != nil || canonicalRoot != spool.root {
		return ErrSpoolUnavailable
	}
	return nil
}

func (spool *Spool) objectPath(token string) (string, error) {
	if !validSpoolToken(token) {
		return "", ErrInvalidInput
	}
	return filepath.Join(spool.root, token), nil
}

func validSpoolToken(token string) bool {
	return len(token) == spoolTokenLength && spoolTokenPattern.MatchString(token)
}

func validSpoolObject(object SpoolObject) bool {
	return validSpoolToken(object.Token) && object.Bytes > 0 && object.Bytes < math.MaxInt64 && spoolDigestPattern.MatchString(object.SHA256)
}

func validSpoolDirectory(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	mode := info.Mode()
	return mode.IsDir() && mode.Perm() == spoolDirectoryMode && mode&(os.ModeSymlink|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

func validSpoolParent(info os.FileInfo) bool {
	return info != nil && info.Mode().IsDir() && info.Mode()&os.ModeSymlink == 0
}

func validSpoolFile(info os.FileInfo) bool {
	if info == nil {
		return false
	}
	mode := info.Mode()
	return mode.IsRegular() && mode.Perm() == spoolFileMode && mode&(os.ModeSymlink|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0
}

func writeSpoolBytes(ctx context.Context, file *os.File, contents []byte) (int, error) {
	written := 0
	for written < len(contents) {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		count, err := file.Write(contents[written:])
		if count < 0 || count > len(contents)-written {
			return written, ErrSpoolUnavailable
		}
		written += count
		if err != nil {
			return written, spoolFailure(err)
		}
		if count == 0 {
			return written, ErrSpoolUnavailable
		}
	}
	return written, nil
}

type contextSpoolReader struct {
	ctx    context.Context
	source io.Reader
}

func (reader contextSpoolReader) Read(buffer []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.source.Read(buffer)
}
