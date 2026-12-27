package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"golang.org/x/sys/unix"
	"golang.org/x/text/unicode/norm"
)

const (
	maximumLocalPathBytes           = 4096
	maximumLocalPathDepth           = 64
	maximumLocalEntries             = 10000
	maximumManifestBytes            = 1 << 20
	legacyLocalDirectoryFingerprint = "0000000000000000000000000000000000000000000000000000000000000000"
)

var (
	ErrLocalUnsupported       = errors.New("local read-only sources are unsupported on this platform")
	ErrLocalPath              = errors.New("local source path is invalid")
	ErrLocalUnsafe            = errors.New("local source entry is unsafe")
	ErrLocalDiscoveryBudget   = errors.New("local source discovery hash budget exceeded")
	errLocalSelectedDirectory = errors.New("local selected source directory is unavailable")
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

// localRootOpener keeps the common authority-to-descriptor path testable
// without exposing descriptors or host paths outside this package.
type localRootOpener func(string) (localRootHandle, string, error)

// LocalRootOptions bounds the confined descriptor work performed during
// discovery. A local file is hashed before it becomes inventory, so this
// limit must be finite even when local roots are loaded outside galleryd.
type LocalRootOptions struct {
	MaximumFileBytes      int64
	MaximumDiscoveryBytes int64
}

// LocalRoot is the safe public projection of one root. It intentionally has no
// host path; binding APIs may expose only ID and Label to administrators.
type LocalRoot struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Fingerprint is runtime-only provenance used to create and validate a
	// binding. It must never cross the administrator root-list API.
	Fingerprint string `json:"-"`
}

// LocalRoots owns descriptors opened at process start. A caller must Close it
// during shutdown. Root definitions are immutable for the process lifetime.
type LocalRoots struct {
	roots                 map[string]*localRoot
	maximumFileBytes      int64
	maximumDiscoveryBytes int64
	// afterSelectedDirectoryOpen is a package-private deterministic test seam.
	// It runs only after the selected descriptor has been verified and retained,
	// before any child path is enumerated through that descriptor.
	afterSelectedDirectoryOpen func()
}

type localRoot struct {
	LocalRoot
	canonicalPath string
	handle        localRootHandle
}

// LocalEntry is provider-neutral discovery metadata for a local object. Path
// is canonical NFC and root-relative; it is safe for selection evaluation but
// never identifies a host path.
type LocalEntry struct {
	Path         string
	Name         string
	IsCollection bool
	ExternalID   string
	ETag         string
	Size         int64
	ModifiedUnix int64
}

// LocalFilePin is persisted as external identity plus a digest-backed version
// pin. The opaque ETag binds root provenance, stable file identity, size,
// timestamps, and SHA-256 content so a later mutation cannot publish stale
// bytes even when metadata is deliberately preserved.
type LocalFilePin struct {
	ExternalID string
	ETag       string
	Size       int64
}

// LocalReader is the provider-neutral bounded local adapter. It has no method
// that creates, changes, locks, or otherwise mutates a source filesystem.
type LocalReader interface {
	List(rootID, canonicalPath string) ([]LocalEntry, error)
	Open(rootID, canonicalPath string, expected LocalFilePin) (io.ReadCloser, LocalEntry, error)
}

// LoadLocalRoots parses an operator manifest once, canonicalizes and opens
// roots, and rejects overlap with every Carlina-managed directory supplied by
// the caller. The error text deliberately does not include host paths.
func LoadLocalRoots(manifestPath string, managedPaths ...string) (*LocalRoots, error) {
	return LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: defaultOriginalMaxBytes}, managedPaths...)
}

// LoadLocalRootsWithOptions is LoadLocalRoots with an explicit finite bound
// for discovery hashing. galleryd and the source worker pass the common
// SourceOriginalMaxBytes value so discovery and delivery reject the same
// oversize files.
func LoadLocalRootsWithOptions(manifestPath string, options LocalRootOptions, managedPaths ...string) (*LocalRoots, error) {
	var err error
	options, err = normalizeLocalRootOptions(options)
	if err != nil {
		return nil, err
	}
	manifestPath = strings.TrimSpace(manifestPath)
	if manifestPath == "" {
		return emptyLocalRoots(options), nil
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
	return loadLocalRootEntries(manifest.Roots, options, managedPaths, openLocalRoot)
}

// LoadLocalRootsFromSetupDocument opens the canonical, sealed setup authority
// as local_readonly roots. It never parses legacy JSON or attempts fallback:
// a stale or malformed setup document is an authority failure, not a request
// to interpret a different file format.
func LoadLocalRootsFromSetupDocument(document setup.LocalRootManifestDocument, managedPaths ...string) (*LocalRoots, error) {
	return LoadLocalRootsFromSetupDocumentWithOptions(document, LocalRootOptions{MaximumFileBytes: defaultOriginalMaxBytes}, managedPaths...)
}

// LoadLocalRootsFromSetupDocumentWithOptions is the explicit-bounds form of
// LoadLocalRootsFromSetupDocument. The returned LocalRoots retains only
// confined root descriptors; HostPath stays internal to this loading step.
func LoadLocalRootsFromSetupDocumentWithOptions(document setup.LocalRootManifestDocument, options LocalRootOptions, managedPaths ...string) (*LocalRoots, error) {
	encoded, err := setup.MarshalLocalRootManifestDocument(document)
	if err != nil {
		return nil, fmt.Errorf("validate setup local source authority: %w", err)
	}
	// Reparse the canonical bytes so the root slice used below is owned by this
	// call. A caller cannot validate one sealed slice then mutate that shared
	// backing array before descriptors are opened.
	document, err = setup.ParseLocalRootManifestDocument(encoded)
	if err != nil {
		return nil, fmt.Errorf("reparse setup local source authority: %w", err)
	}
	options, err = normalizeLocalRootOptions(options)
	if err != nil {
		return nil, err
	}
	entries := make([]LocalRootManifestEntry, len(document.Roots))
	for index, root := range document.Roots {
		entries[index] = LocalRootManifestEntry{ID: root.ID, Label: root.Label, HostPath: root.HostPath}
	}
	return loadLocalRootEntries(entries, options, managedPaths, openLocalRoot)
}

// ValidateLocalRootsFromSetupDocument performs the same confined descriptor
// proof as the runtime loader and closes the descriptors before returning. It
// is intentionally a validation helper, not a host-path listing or browser.
func ValidateLocalRootsFromSetupDocument(document setup.LocalRootManifestDocument, managedPaths ...string) error {
	roots, err := LoadLocalRootsFromSetupDocument(document, managedPaths...)
	if err != nil {
		return err
	}
	return roots.Close()
}

func normalizeLocalRootOptions(options LocalRootOptions) (LocalRootOptions, error) {
	if options.MaximumFileBytes == 0 {
		options.MaximumFileBytes = defaultOriginalMaxBytes
	}
	if options.MaximumFileBytes < 1 || options.MaximumFileBytes > 1<<40 {
		return LocalRootOptions{}, fmt.Errorf("local source maximum file bytes must be between 1 and %d", int64(1<<40))
	}
	if options.MaximumDiscoveryBytes == 0 {
		// A scan step is one bounded directory. Its aggregate content hashing
		// budget defaults to one permitted source file, so it remains finite
		// without adding a second operator setting.
		options.MaximumDiscoveryBytes = options.MaximumFileBytes
	}
	if options.MaximumDiscoveryBytes < 1 || options.MaximumDiscoveryBytes > 1<<40 {
		return LocalRootOptions{}, fmt.Errorf("local source discovery byte budget must be between 1 and %d", int64(1<<40))
	}
	return options, nil
}

func emptyLocalRoots(options LocalRootOptions) *LocalRoots {
	return &LocalRoots{roots: map[string]*localRoot{}, maximumFileBytes: options.MaximumFileBytes,
		maximumDiscoveryBytes: options.MaximumDiscoveryBytes}
}

func loadLocalRootEntries(entries []LocalRootManifestEntry, options LocalRootOptions, managedPaths []string, opener localRootOpener) (*LocalRoots, error) {
	if opener == nil {
		return nil, fmt.Errorf("open local source root: unavailable")
	}

	roots := &LocalRoots{roots: make(map[string]*localRoot, len(entries)), maximumFileBytes: options.MaximumFileBytes,
		maximumDiscoveryBytes: options.MaximumDiscoveryBytes}
	closeOnFailure := func(err error) (*LocalRoots, error) {
		_ = roots.Close()
		return nil, err
	}
	for _, entry := range entries {
		entry.ID = strings.TrimSpace(entry.ID)
		entry.Label = strings.TrimSpace(entry.Label)
		entry.HostPath = strings.TrimSpace(entry.HostPath)
		if !localRootIDPattern.MatchString(entry.ID) || !utf8.ValidString(entry.ID) || !norm.NFC.IsNormalString(entry.ID) {
			return closeOnFailure(fmt.Errorf("local source root ID is invalid"))
		}
		if entry.Label == "" || len(entry.Label) > 200 || !utf8.ValidString(entry.Label) ||
			!norm.NFC.IsNormalString(entry.Label) || strings.ContainsAny(entry.Label, "\r\n\x00") {
			return closeOnFailure(fmt.Errorf("local source root label is invalid"))
		}
		if _, exists := roots.roots[entry.ID]; exists {
			return closeOnFailure(fmt.Errorf("local source root IDs must be unique"))
		}
		canonical, err := canonicalLocalDirectory(entry.HostPath)
		if err != nil {
			return closeOnFailure(fmt.Errorf("open local source root %q: %w", entry.ID, err))
		}
		handle, identity, err := opener(canonical)
		if err != nil {
			return closeOnFailure(fmt.Errorf("open local source root %q: %w", entry.ID, err))
		}
		digest := sha256.Sum256([]byte("carlina.local-root.v1\x00" + entry.ID + "\x00" + identity))
		roots.roots[entry.ID] = &localRoot{
			LocalRoot:     LocalRoot{ID: entry.ID, Label: entry.Label, Fingerprint: hex.EncodeToString(digest[:])},
			canonicalPath: canonical,
			handle:        handle,
		}
	}

	all := make([]*localRoot, 0, len(roots.roots))
	for _, root := range roots.roots {
		all = append(all, root)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	for index, root := range all {
		for _, peer := range all[index+1:] {
			if localDirectoriesOverlap(root.canonicalPath, peer.canonicalPath) {
				return closeOnFailure(fmt.Errorf("local source roots overlap: %w", ErrLocalUnsafe))
			}
		}
		for _, managedPath := range managedPaths {
			managedPath = strings.TrimSpace(managedPath)
			if managedPath == "" {
				continue
			}
			canonicalManaged, err := canonicalComparablePath(managedPath)
			if err != nil {
				return closeOnFailure(fmt.Errorf("validate managed directory overlap: %w", err))
			}
			if localDirectoriesOverlap(root.canonicalPath, canonicalManaged) {
				return closeOnFailure(fmt.Errorf("local source root overlaps a Carlina-managed directory: %w", ErrLocalUnsafe))
			}
			// Canonical namespace paths and directory identity ancestry cannot see
			// a bind-mounted alias. Linux mountinfo maps each visible path back to
			// its backing subtree so a source root cannot secretly name a managed
			// derivative/original directory through a different mountpoint.
			backingOverlap, err := localMountBackedDirectoriesOverlap(root.canonicalPath, canonicalManaged, root.handle)
			if err != nil {
				return closeOnFailure(fmt.Errorf("validate managed directory backing overlap: %w", err))
			}
			if backingOverlap {
				return closeOnFailure(fmt.Errorf("local source root overlaps a Carlina-managed directory: %w", ErrLocalUnsafe))
			}
		}
	}
	return roots, nil
}

func (roots *LocalRoots) Close() error {
	if roots == nil {
		return nil
	}
	var result error
	for _, root := range roots.roots {
		if root.handle != nil {
			result = errors.Join(result, root.handle.close())
			root.handle = nil
		}
	}
	return result
}

// List exposes a bounded directory enumeration through the retained root
// descriptor. It validates path syntax before any filesystem operation.
func (roots *LocalRoots) List(rootID, canonicalPath string) ([]LocalEntry, error) {
	return roots.ListContext(context.Background(), rootID, canonicalPath)
}

// ListDirectories lists only immediate verified child directories. Unlike
// ListContext it never hashes or opens files, so browsing a configured root
// cannot turn a folder picker into an ingestion read. The retained root
// descriptor remains the authority boundary.
func (roots *LocalRoots) ListDirectories(rootID, canonicalPath string) ([]LocalEntry, error) {
	if roots == nil {
		return nil, ErrLocalUnsupported
	}
	root, err := roots.lookup(rootID)
	if err != nil {
		return nil, err
	}
	if err := validateLocalPath(canonicalPath); err != nil {
		return nil, err
	}
	return root.handle.listDirectories(canonicalPath, maximumLocalEntries)
}

// ValidateDirectory proves that a selected root-relative directory can be
// opened beneath the retained root descriptor without reading its children.
// Typed-path source creation uses this rather than ListDirectories so a valid
// high-cardinality folder remains selectable even though the picker itself is
// deliberately bounded.
func (roots *LocalRoots) ValidateDirectory(rootID, canonicalPath string) (string, error) {
	if roots == nil {
		return "", ErrLocalUnsupported
	}
	root, err := roots.lookup(rootID)
	if err != nil {
		return "", err
	}
	if err := validateLocalPath(canonicalPath); err != nil {
		return "", err
	}
	selected, identity, err := root.handle.openDirectory(canonicalPath)
	if err != nil || identity == "" {
		if err == nil {
			err = ErrLocalUnsafe
		}
		return "", err
	}
	defer selected.close() //nolint:errcheck
	return root.selectedDirectoryFingerprint(identity), nil
}

// NormalizeLocalSourcePath exposes the same canonical NFC root-relative path
// validation used by the confined local descriptor adapter. It accepts no host
// path and performs no filesystem access.
func NormalizeLocalSourcePath(value string) (string, error) {
	if err := validateLocalPath(value); err != nil {
		return "", err
	}
	return value, nil
}

// ListContext is the cancellable form of List used by reconciliation. The
// retained descriptor remains confined beneath the configured root while the
// bounded discovery hash periodically observes cancellation.
func (roots *LocalRoots) ListContext(ctx context.Context, rootID, canonicalPath string) ([]LocalEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := roots.lookup(rootID)
	if err != nil {
		return nil, err
	}
	if err := validateLocalPath(canonicalPath); err != nil {
		return nil, err
	}
	entries, err := root.handle.list(canonicalPath, maximumLocalEntries)
	if err != nil {
		return nil, err
	}
	seenExternalIDs := make(map[string]string, len(entries))
	remainingDiscoveryBytes := roots.maximumDiscoveryBytes
	for index := range entries {
		entry, consumed, err := root.hashAndPinEntry(ctx, entries[index], roots.maximumFileBytes, remainingDiscoveryBytes)
		if err != nil {
			return nil, err
		}
		remainingDiscoveryBytes -= consumed
		if prior, duplicate := seenExternalIDs[entry.ExternalID]; duplicate && prior != entry.Path {
			// Hardlinks and aliases would otherwise race the (binding,
			// external_id) inventory upsert. Do not pick an arbitrary path.
			return nil, ErrLocalUnsafe
		}
		seenExternalIDs[entry.ExternalID] = entry.Path
		entries[index] = entry
	}
	return entries, nil
}

// ListSelectedContext verifies and retains the selected descendant descriptor
// for one complete immediate-directory discovery step. It never validates a
// selected path and then reopens its spelling: all enumeration and file
// hashing happens below the retained descriptor. Returned paths are remapped
// back to the configured-root-relative inventory namespace.
func (roots *LocalRoots) ListSelectedContext(ctx context.Context, rootID, selectedPath,
	expectedDirectoryFingerprint, configuredDirectory string,
) ([]LocalEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := roots.lookup(rootID)
	if err != nil {
		return nil, err
	}
	if err := validateLocalPath(selectedPath); err != nil {
		return nil, err
	}
	if err := validateLocalPath(configuredDirectory); err != nil {
		return nil, err
	}
	if !qualifiedLocalDirectoryFingerprint(expectedDirectoryFingerprint) {
		return nil, errLocalSelectedDirectory
	}
	relativeDirectory, err := localPathRelativeTo(selectedPath, configuredDirectory)
	if err != nil {
		return nil, err
	}
	selected, identity, err := root.handle.openDirectory(selectedPath)
	if err != nil {
		return nil, err
	}
	defer selected.close() //nolint:errcheck
	if root.selectedDirectoryFingerprint(identity) != expectedDirectoryFingerprint {
		return nil, errLocalSelectedDirectory
	}
	if roots.afterSelectedDirectoryOpen != nil {
		roots.afterSelectedDirectoryOpen()
	}
	entries, err := selected.list(relativeDirectory, maximumLocalEntries)
	if err != nil {
		return nil, err
	}
	seenExternalIDs := make(map[string]string, len(entries))
	remainingDiscoveryBytes := roots.maximumDiscoveryBytes
	for index := range entries {
		entry, consumed, hashErr := root.hashAndPinEntryWithHandle(ctx, selected, entries[index], roots.maximumFileBytes, remainingDiscoveryBytes)
		if hashErr != nil {
			return nil, hashErr
		}
		remainingDiscoveryBytes -= consumed
		entry.Path = joinLocalPath(selectedPath, strings.TrimPrefix(entry.Path, "/"))
		if err := validateLocalPath(entry.Path); err != nil {
			return nil, ErrLocalUnsafe
		}
		if prior, duplicate := seenExternalIDs[entry.ExternalID]; duplicate && prior != entry.Path {
			return nil, ErrLocalUnsafe
		}
		seenExternalIDs[entry.ExternalID] = entry.Path
		entries[index] = entry
	}
	return entries, nil
}

func (root *localRoot) selectedDirectoryFingerprint(identity localDirectoryIdentity) string {
	digest := sha256.Sum256([]byte("carlina.local-selected-directory.v1\x00" + root.Fingerprint + "\x00" + string(identity)))
	return hex.EncodeToString(digest[:])
}

func qualifiedLocalDirectoryFingerprint(value string) bool {
	return value != legacyLocalDirectoryFingerprint && isSHA256Hex(value)
}

func localPathRelativeTo(selectedPath, configuredPath string) (string, error) {
	if err := validateLocalPath(selectedPath); err != nil {
		return "", err
	}
	if err := validateLocalPath(configuredPath); err != nil {
		return "", err
	}
	if selectedPath == "/" {
		return configuredPath, nil
	}
	if configuredPath == selectedPath {
		return "/", nil
	}
	prefix := selectedPath + "/"
	if !strings.HasPrefix(configuredPath, prefix) {
		return "", ErrLocalUnsafe
	}
	result := "/" + strings.TrimPrefix(configuredPath, prefix)
	if err := validateLocalPath(result); err != nil {
		return "", err
	}
	return result, nil
}

func joinLocalPath(parent, child string) string {
	if parent == "/" {
		return "/" + child
	}
	return parent + "/" + child
}

// Open returns only a regular descriptor whose current pin equals expected.
// Passing the zero pin is allowed for discovery-to-open callers; it still
// returns the observed pin for persistence.
func (roots *LocalRoots) Open(rootID, canonicalPath string, expected LocalFilePin) (io.ReadCloser, LocalEntry, error) {
	return roots.OpenContext(context.Background(), rootID, canonicalPath, expected)
}

// OpenContext verifies an opaque content-bound pin before returning the
// descriptor, then rewinds it for the caller. The returned reader retains the
// internal digest and independently hashes the caller's pass so a mutation
// after this verification is still rejected.
func (roots *LocalRoots) OpenContext(ctx context.Context, rootID, canonicalPath string,
	expected LocalFilePin,
) (io.ReadCloser, LocalEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, LocalEntry{}, err
	}
	root, err := roots.lookup(rootID)
	if err != nil {
		return nil, LocalEntry{}, err
	}
	if err := validateLocalPath(canonicalPath); err != nil || canonicalPath == "/" {
		if err == nil {
			err = ErrLocalPath
		}
		return nil, LocalEntry{}, err
	}
	if expected.ETag != "" && !validLocalOpaqueETag(expected.ETag) {
		return nil, LocalEntry{}, ErrChanged
	}
	// Never pass persisted opaque identity into the descriptor adapter: it
	// deliberately owns raw statx identity only inside this package. Open the
	// confined descriptor, hash it, and construct the public pin locally.
	body, entry, err := root.handle.open(canonicalPath, LocalFilePin{})
	if err != nil {
		return nil, LocalEntry{}, err
	}
	contentDigest, bytesRead, hashErr := hashBoundedLocalReader(ctx, body, roots.maximumFileBytes, ErrTooLarge)
	if hashErr != nil || bytesRead != entry.Size {
		_ = body.Close()
		if hashErr != nil {
			return nil, LocalEntry{}, hashErr
		}
		return nil, LocalEntry{}, ErrChanged
	}
	entry = root.pinEntry(entry, contentDigest)
	if expected.ExternalID != "" && (expected.ExternalID != entry.ExternalID ||
		expected.ETag != entry.ETag || expected.Size != entry.Size) {
		_ = body.Close()
		return nil, LocalEntry{}, ErrChanged
	}
	seeker, ok := body.(io.Seeker)
	if !ok {
		_ = body.Close()
		return nil, LocalEntry{}, ErrLocalUnsafe
	}
	if _, err := seeker.Seek(0, io.SeekStart); err != nil {
		_ = body.Close()
		return nil, LocalEntry{}, ErrChanged
	}
	return &digestPinnedLocalReadCloser{ReadCloser: body, expectedDigest: contentDigest, expectedBytes: entry.Size}, entry, nil
}

func (root *localRoot) hashAndPinEntry(ctx context.Context, entry LocalEntry, maximumBytes, remainingBytes int64) (LocalEntry, int64, error) {
	return root.hashAndPinEntryWithHandle(ctx, root.handle, entry, maximumBytes, remainingBytes)
}

func (root *localRoot) hashAndPinEntryWithHandle(ctx context.Context, handle localRootHandle, entry LocalEntry,
	maximumBytes, remainingBytes int64,
) (LocalEntry, int64, error) {
	if handle == nil {
		return LocalEntry{}, 0, ErrLocalUnsafe
	}
	if entry.IsCollection {
		return root.pinEntry(entry, ""), 0, nil
	}
	if entry.Size < 0 || entry.Size > maximumBytes {
		return LocalEntry{}, 0, ErrTooLarge
	}
	if entry.Size > remainingBytes {
		return LocalEntry{}, 0, ErrLocalDiscoveryBudget
	}
	body, observed, err := handle.open(entry.Path, LocalFilePin{ExternalID: entry.ExternalID, Size: entry.Size})
	if err != nil {
		return LocalEntry{}, 0, err
	}
	digest, bytesRead, readErr := hashBoundedLocalReader(ctx, body, remainingBytes, ErrLocalDiscoveryBudget)
	closeErr := body.Close()
	if readErr != nil {
		return LocalEntry{}, 0, readErr
	}
	if closeErr != nil {
		return LocalEntry{}, 0, closeErr
	}
	if bytesRead != observed.Size || observed.ExternalID != entry.ExternalID || observed.Size != entry.Size {
		return LocalEntry{}, 0, ErrChanged
	}
	return root.pinEntry(observed, digest), bytesRead, nil
}

func (root *localRoot) pinEntry(entry LocalEntry, contentDigest string) LocalEntry {
	rawExternalID, rawVersion := entry.ExternalID, entry.ETag
	entry.ExternalID = root.opaqueExternalID(rawExternalID)
	// Both identities are root-scoped opaque values. Raw statx values and the
	// SHA-256 content digest remain confined to this package and never enter a
	// persisted object, response, or job payload.
	if !entry.IsCollection && isSHA256Hex(contentDigest) {
		provenance := sha256.Sum256([]byte("carlina.local-etag.v3\x00" + root.Fingerprint + "\x00" + rawExternalID + "\x00" +
			rawVersion + "\x00" + contentDigest))
		entry.ETag = `"local-v1-` + hex.EncodeToString(provenance[:]) + `"`
		return entry
	}
	digest := sha256.Sum256([]byte("carlina.local-directory-etag.v2\x00" + root.Fingerprint + "\x00" + rawExternalID + "\x00" + rawVersion))
	entry.ETag = `"local-dir-` + hex.EncodeToString(digest[:]) + `"`
	return entry
}

func (root *localRoot) opaqueExternalID(rawExternalID string) string {
	digest := sha256.Sum256([]byte("carlina.local-external-id.v1\x00" + root.Fingerprint + "\x00" + rawExternalID))
	return "local-v1-" + hex.EncodeToString(digest[:])
}

func hashBoundedLocalReader(ctx context.Context, reader io.Reader, maximumBytes int64, exceeded error) (string, int64, error) {
	if reader == nil || maximumBytes < 0 {
		return "", 0, ErrLocalUnsafe
	}
	hasher := sha256.New()
	buffer := make([]byte, 128<<10)
	var bytesRead int64
	for {
		if err := ctx.Err(); err != nil {
			return "", bytesRead, err
		}
		remaining := maximumBytes + 1 - bytesRead
		if remaining <= 0 {
			return "", bytesRead, exceeded
		}
		readLength := int64(len(buffer))
		if remaining < readLength {
			readLength = remaining
		}
		count, err := reader.Read(buffer[:readLength])
		if count > 0 {
			_, _ = hasher.Write(buffer[:count])
			bytesRead += int64(count)
		}
		if bytesRead > maximumBytes {
			return "", bytesRead, exceeded
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", bytesRead, err
		}
	}
	return hex.EncodeToString(hasher.Sum(nil)), bytesRead, nil
}

func validLocalOpaqueETag(value string) bool {
	const prefix = `"local-v1-`
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, `"`) {
		return false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(value, prefix), `"`)
	return isSHA256Hex(body)
}

func isSHA256Hex(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// digestPinnedLocalReadCloser validates the exact descriptor bytes used by a
// materializer. Its underlying descriptor also revalidates statx identity at
// EOF/Close; both checks are necessary because metadata timestamps can be
// deliberately preserved by a same-length in-place mutation.
type digestPinnedLocalReadCloser struct {
	io.ReadCloser
	expectedDigest string
	expectedBytes  int64
	hasher         hash.Hash
	bytesRead      int64
	seenEOF        bool
	closed         bool
}

func (reader *digestPinnedLocalReadCloser) Read(buffer []byte) (int, error) {
	if reader == nil || reader.closed || reader.ReadCloser == nil {
		return 0, os.ErrClosed
	}
	count, err := reader.ReadCloser.Read(buffer)
	if count > 0 {
		if reader.hasher == nil {
			reader.hasher = sha256.New()
		}
		_, _ = reader.hasher.Write(buffer[:count])
		reader.bytesRead += int64(count)
	}
	if errors.Is(err, io.EOF) {
		reader.seenEOF = true
		if validation := reader.validateDigest(); validation != nil {
			return count, validation
		}
	}
	return count, err
}

func (reader *digestPinnedLocalReadCloser) Close() error {
	if reader == nil || reader.closed {
		return nil
	}
	reader.closed = true
	validation := reader.validateDigest()
	return errors.Join(validation, reader.ReadCloser.Close())
}

func (reader *digestPinnedLocalReadCloser) validateDigest() error {
	if reader == nil || !reader.seenEOF || reader.bytesRead != reader.expectedBytes || reader.hasher == nil ||
		!isSHA256Hex(reader.expectedDigest) {
		return ErrChanged
	}
	actual := reader.hasher.Sum(nil)
	expected, err := hex.DecodeString(reader.expectedDigest)
	if err != nil || subtle.ConstantTimeCompare(actual, expected) != 1 {
		return ErrChanged
	}
	return nil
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
	root, ok := roots.roots[strings.TrimSpace(rootID)]
	if !ok || root == nil || root.handle == nil {
		return LocalRoot{}, false
	}
	return root.LocalRoot, true
}

func (roots *LocalRoots) ConfiguredRoots() []LocalRoot {
	result := make([]LocalRoot, 0, len(roots.roots))
	for _, root := range roots.roots {
		if root != nil && root.handle != nil {
			result = append(result, root.LocalRoot)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

// runtimeFingerprints is intentionally package-private: it is passed only to
// the persistence fence at process startup, never to a response DTO.
func (roots *LocalRoots) runtimeFingerprints() map[string]string {
	result := make(map[string]string)
	if roots == nil {
		return result
	}
	for id, root := range roots.roots {
		if root != nil && root.handle != nil && root.Fingerprint != "" {
			result[id] = root.Fingerprint
		}
	}
	return result
}

func (roots *LocalRoots) lookup(rootID string) (*localRoot, error) {
	if roots == nil {
		return nil, ErrLocalUnsupported
	}
	root, ok := roots.roots[strings.TrimSpace(rootID)]
	if !ok || root == nil || root.handle == nil {
		return nil, ErrNotFound
	}
	return root, nil
}

func validateLocalPath(value string) error {
	if value == "" || len(value) > maximumLocalPathBytes || !utf8.ValidString(value) ||
		!norm.NFC.IsNormalString(value) || value[0] != '/' || strings.HasPrefix(value, "//") ||
		strings.Contains(value, "\\") || containsControl(value) {
		return ErrLocalPath
	}
	if value == "/" {
		return nil
	}
	parts := strings.Split(strings.TrimPrefix(value, "/"), "/")
	if len(parts) > maximumLocalPathDepth {
		return ErrLocalPath
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsRune(part, 0) ||
			containsControl(part) || !norm.NFC.IsNormalString(part) {
			return ErrLocalPath
		}
	}
	return nil
}

func containsControl(value string) bool {
	return strings.IndexFunc(value, unicode.IsControl) >= 0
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
