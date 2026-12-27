//go:build linux

package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLocalRootsRejectUnsafePathsAndEntries(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "image.jpg"), []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("image.jpg", filepath.Join(root, "inside-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "outside-link")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()

	for _, path := range []string{"", "relative", "//etc", "/../etc", "/a/../b", "/a\\b", "/a\x00b", "/e\u0301"} {
		if _, err := roots.List("photos", path); !errors.Is(err, ErrLocalPath) {
			t.Errorf("List(%q) error = %v, want ErrLocalPath", path, err)
		}
	}
	for _, path := range []string{"/inside-link", "/outside-link", "/pipe", "/missing"} {
		if _, _, err := roots.Open("photos", path, LocalFilePin{}); err == nil ||
			(!errors.Is(err, ErrLocalUnsafe) && !errors.Is(err, ErrNotFound)) {
			t.Errorf("Open(%q) error = %v, want unsafe/not-found", path, err)
		}
	}
	if _, err := roots.List("photos", "/"); !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("List(root with unsafe entries) error = %v, want ErrLocalUnsafe", err)
	}
}

func TestLocalRootsListsEmptyDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	entries, err := roots.List("photos", "/")
	if err != nil || len(entries) != 1 || !entries[0].IsCollection {
		t.Fatalf("List(root) = %+v, %v", entries, err)
	}
	empty, err := roots.List("photos", "/empty")
	if err != nil || len(empty) != 0 {
		t.Fatalf("List(empty child) = %+v, %v", empty, err)
	}
}

func TestLocalRootsDirectoryPickerListsOnlyVerifiedImmediateDirectories(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "safe"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ignore.jpg"), []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("safe", filepath.Join(root, "symlink")); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	entries, err := roots.ListDirectories("photos", "/")
	if err != nil || len(entries) != 1 || entries[0].Name != "safe" || entries[0].Path != "/safe" || !entries[0].IsCollection ||
		entries[0].ExternalID != "" || entries[0].ETag != "" || entries[0].Size != 0 || entries[0].ModifiedUnix != 0 {
		t.Fatalf("ListDirectories() = %+v, %v", entries, err)
	}
}

func TestLocalRootsDirectoryPickerRejectsUnsafeSelectedDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Symlink(root, filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	if _, err := roots.ListDirectories("photos", "/outside"); !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("ListDirectories(symlink) error=%v, want ErrLocalUnsafe", err)
	}
}

func TestLocalRootsTypedPathValidationDoesNotEnumerateOversizedFolder(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	selected := filepath.Join(root, "selected")
	if err := os.Mkdir(selected, 0o700); err != nil {
		t.Fatal(err)
	}
	for index := 0; index <= maximumLocalEntries; index++ {
		if err := os.Mkdir(filepath.Join(selected, fmt.Sprintf("child-%05d", index)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	before, err := roots.ValidateDirectory("photos", "/selected")
	if err != nil || !isSHA256Hex(before) {
		t.Fatalf("ValidateDirectory(oversized selected path) = %q, %v", before, err)
	}
	if err := os.Mkdir(filepath.Join(selected, "normal-child-addition"), 0o700); err != nil {
		t.Fatal(err)
	}
	after, err := roots.ValidateDirectory("photos", "/selected")
	if err != nil || after != before {
		t.Fatalf("ValidateDirectory(normal child addition) = %q, %v; want stable %q", after, err, before)
	}
	if _, err := roots.ValidateDirectory("photos", "/selected"); err != nil {
		t.Fatalf("ValidateDirectory(oversized selected path) = %v", err)
	}
	if _, err := roots.ListDirectories("photos", "/selected"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("ListDirectories(oversized selected path) error=%v, want ErrTooLarge", err)
	}
}

func TestLocalRootsTypedPathValidationRejectsOrdinaryDirectoryReplacement(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	selected := filepath.Join(root, "selected")
	if err := os.Mkdir(selected, 0o700); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	before, err := roots.ValidateDirectory("photos", "/selected")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(selected, filepath.Join(root, "selected-replaced")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(selected, 0o700); err != nil {
		t.Fatal(err)
	}
	after, err := roots.ValidateDirectory("photos", "/selected")
	if err != nil || before == after {
		t.Fatalf("ValidateDirectory(replaced selected path) = %q, %v; want changed fingerprint from %q", after, err, before)
	}
}

func TestLocalRootsSelectedDescriptorCannotRetargetAfterPathSwap(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	selected := filepath.Join(root, "selected")
	if err := os.Mkdir(selected, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(selected, "original.jpg"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close() //nolint:errcheck
	fingerprint, err := roots.ValidateDirectory("photos", "/selected")
	if errors.Is(err, ErrLocalUnsafe) {
		t.Skip("filesystem does not provide selected-directory birth time")
	}
	if err != nil {
		t.Fatal(err)
	}
	roots.afterSelectedDirectoryOpen = func() {
		if err := os.Rename(selected, filepath.Join(root, "selected-previous")); err != nil {
			t.Fatalf("rename selected after descriptor open: %v", err)
		}
		if err := os.Mkdir(selected, 0o700); err != nil {
			t.Fatalf("recreate selected after descriptor open: %v", err)
		}
		if err := os.WriteFile(filepath.Join(selected, "replacement.jpg"), []byte("replacement"), 0o600); err != nil {
			t.Fatalf("write replacement after descriptor open: %v", err)
		}
	}
	entries, err := roots.ListSelectedContext(context.Background(), "photos", "/selected", fingerprint, "/selected")
	if err != nil || len(entries) != 1 || entries[0].Path != "/selected/original.jpg" || entries[0].Name != "original.jpg" {
		t.Fatalf("ListSelectedContext(after selected path swap) = %+v, %v", entries, err)
	}
	for _, entry := range entries {
		if entry.Name == "replacement.jpg" || strings.Contains(entry.Path, "selected-previous") {
			t.Fatalf("selected descriptor listing escaped or retargeted: %+v", entry)
		}
	}
}

func TestLinuxSelectedDirectoryIdentityRequiresBirthTime(t *testing.T) {
	t.Parallel()
	identity := localIdentity{deviceMajor: 8, deviceMinor: 1, inode: 42}
	if _, err := identity.directoryIdentity(); !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("directoryIdentity(without birth time) error=%v, want ErrLocalUnsafe", err)
	}
}

func TestQualifiedLocalDirectoryFingerprintRejectsLegacySentinel(t *testing.T) {
	t.Parallel()
	if qualifiedLocalDirectoryFingerprint(legacyLocalDirectoryFingerprint) {
		t.Fatal("legacy selected-directory sentinel qualified for runtime re-enable")
	}
	if !qualifiedLocalDirectoryFingerprint(strings.Repeat("a", 64)) {
		t.Fatal("valid selected-directory fingerprint did not qualify")
	}
}

func TestLocalRootsTypedPathValidationRejectsSymlink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Symlink(root, filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	if _, err := roots.ValidateDirectory("photos", "/outside"); !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("ValidateDirectory(symlink) error=%v, want ErrLocalUnsafe", err)
	}
}

func TestNormalizeLocalSourcePathRequiresCanonicalNFCRelativePath(t *testing.T) {
	t.Parallel()
	if got, err := NormalizeLocalSourcePath("/2026/Trips"); err != nil || got != "/2026/Trips" {
		t.Fatalf("NormalizeLocalSourcePath() = %q, %v", got, err)
	}
	for _, value := range []string{"", "relative", "/../private", "/a//b", "/e\u0301", "/a\\b"} {
		if _, err := NormalizeLocalSourcePath(value); !errors.Is(err, ErrLocalPath) {
			t.Errorf("NormalizeLocalSourcePath(%q) error=%v, want ErrLocalPath", value, err)
		}
	}
}

func TestLocalRootsRejectDirectoryReplacedBySymlink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	directory := filepath.Join(root, "pending")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	if err := os.Remove(directory); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, directory); err != nil {
		t.Fatal(err)
	}
	if _, err := roots.List("photos", "/pending"); !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("List(directory replaced by symlink) error = %v, want ErrLocalUnsafe", err)
	}
}

func TestLocalRootsDiscoveryHonorsCancellationBeforeFilesystemRead(t *testing.T) {
	t.Parallel()
	roots := localRootsForTest(t, t.TempDir())
	defer roots.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := roots.ListContext(ctx, "photos", "/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ListContext(cancelled) error = %v, want context.Canceled", err)
	}
}

func TestLocalRootsRejectDuplicateExternalIdentity(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	first := filepath.Join(root, "first.jpg")
	if err := os.WriteFile(first, []byte("hardlink"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(first, filepath.Join(root, "alias.jpg")); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()
	if _, err := roots.List("photos", "/"); !errors.Is(err, ErrLocalUnsafe) {
		t.Fatalf("List(hardlinked root) error = %v, want ErrLocalUnsafe", err)
	}
}

func TestLocalRootsRejectOversizeDiscoveryWithoutUnboundedRead(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "oversize.jpg"), []byte("six-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifestPath, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	if _, err := roots.List("photos", "/"); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("List(oversize) error = %v, want ErrTooLarge", err)
	}
}

func TestLocalRootsRejectAggregateDiscoveryHashBudget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, name := range []string{"first.jpg", "second.jpg"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("five!"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifestPath, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 8, MaximumDiscoveryBytes: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	if _, err := roots.List("photos", "/"); !errors.Is(err, ErrLocalDiscoveryBudget) {
		t.Fatalf("List(aggregate discovery budget) error = %v, want ErrLocalDiscoveryBudget", err)
	}
}

func TestLocalRootsAllowsZeroByteEntryAfterAggregateDiscoveryBudget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "full.jpg"), []byte("five!"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "zero.jpg"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(LocalRootManifest{Roots: []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}}})
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifestPath, manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := LoadLocalRootsWithOptions(manifestPath, LocalRootOptions{MaximumFileBytes: 5, MaximumDiscoveryBytes: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer roots.Close()
	entries, err := roots.List("photos", "/")
	if err != nil || len(entries) != 2 {
		t.Fatalf("List(zero byte at exhausted aggregate budget) = %+v, %v", entries, err)
	}
}

func TestLocalRootManifestRejectsNonRegularFile(t *testing.T) {
	t.Parallel()
	manifest := filepath.Join(t.TempDir(), "roots.json")
	if err := unix.Mkfifo(manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadLocalRoots(manifest); err == nil {
		t.Fatal("LoadLocalRoots(FIFO manifest) error = nil")
	}
}

func TestLocalRootPublicJSONOmitsFingerprint(t *testing.T) {
	t.Parallel()
	document, err := json.Marshal(LocalRoot{ID: "photos", Label: "Photos", Fingerprint: strings.Repeat("a", 64)})
	if err != nil || string(document) != `{"id":"photos","label":"Photos"}` {
		t.Fatalf("marshal public root = %s, %v", document, err)
	}
}

func TestLocalRootsPinsStableRenameAndRejectsMutation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	firstPath := filepath.Join(root, "first.jpg")
	if err := os.WriteFile(firstPath, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots := localRootsForTest(t, root)
	defer roots.Close()

	entries, err := roots.List("photos", "/")
	if err != nil || len(entries) != 1 {
		t.Fatalf("List() = %+v, %v", entries, err)
	}
	first := entries[0]
	rawEntries, err := roots.roots["photos"].handle.list("/", maximumLocalEntries)
	if err != nil || len(rawEntries) != 1 {
		t.Fatalf("raw local descriptor listing = %+v, %v", rawEntries, err)
	}
	raw := rawEntries[0]
	contentDigest := sha256.Sum256([]byte("before"))
	configured, ok := roots.Root("photos")
	if !ok || strings.Contains(first.ETag, configured.Fingerprint) || !validLocalOpaqueETag(first.ETag) ||
		!strings.HasPrefix(first.ExternalID, "local-v1-") || strings.Contains(first.ExternalID, raw.ExternalID) ||
		strings.Contains(first.ETag, raw.ExternalID) || strings.Contains(first.ETag, raw.ETag) ||
		strings.Contains(first.ETag, hex.EncodeToString(contentDigest[:])) {
		t.Fatalf("local public pins leaked raw identity or content digest: entry=%+v raw=%+v", first, raw)
	}
	if err := os.Rename(firstPath, filepath.Join(root, "renamed.jpg")); err != nil {
		t.Fatal(err)
	}
	entries, err = roots.List("photos", "/")
	if err != nil || len(entries) != 1 {
		t.Fatalf("List(after rename) = %+v, %v", entries, err)
	}
	if entries[0].ExternalID != first.ExternalID {
		t.Fatalf("rename changed external identity: before=%q after=%q", first.ExternalID, entries[0].ExternalID)
	}

	reader, observed, err := roots.Open("photos", "/renamed.jpg", LocalFilePin{ExternalID: entries[0].ExternalID, ETag: entries[0].ETag, Size: entries[0].Size})
	if err != nil {
		t.Fatalf("Open(pinned) error = %v", err)
	}
	if observed.ETag != entries[0].ETag {
		t.Fatalf("Open observed %+v, want %+v", observed, entries[0])
	}
	// Keep the same byte length to prove the ETag's nanosecond version fields,
	// not just the size check, fence an in-place replacement.
	if err := os.WriteFile(filepath.Join(root, "renamed.jpg"), []byte("after!"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if !errors.Is(readErr, ErrChanged) && !errors.Is(closeErr, ErrChanged) {
		t.Fatalf("mutation errors: read=%v close=%v, want ErrChanged", readErr, closeErr)
	}
	if _, _, err := roots.Open("photos", "/renamed.jpg", LocalFilePin{ExternalID: first.ExternalID, ETag: first.ETag, Size: first.Size}); !errors.Is(err, ErrChanged) {
		t.Fatalf("Open(stale pin) error = %v, want ErrChanged", err)
	}
}

func TestLocalRootsDigestRejectsSameLengthSameMetadataMutation(t *testing.T) {
	t.Parallel()
	handle := &mutableLocalRootHandle{entry: LocalEntry{Path: "/photo.jpg", Name: "photo.jpg",
		ExternalID: "local:test", ETag: `"unchanged-statx-version"`, Size: int64(len("before"))}, content: "before"}
	roots := &LocalRoots{roots: map[string]*localRoot{"photos": {
		LocalRoot: LocalRoot{ID: "photos", Label: "Photos", Fingerprint: strings.Repeat("f", 64)},
		handle:    handle,
	}}, maximumFileBytes: 1024, maximumDiscoveryBytes: 1024}
	entries, err := roots.List("photos", "/")
	if err != nil || len(entries) != 1 {
		t.Fatalf("List(before mutation) = %+v, %v", entries, err)
	}
	// This fake descriptor deliberately reports the same identity, size, and
	// timestamps/ETag on both opens. It models filesystems or adversarial
	// writers that preserve stat metadata: only the content pin may detect it.
	handle.content = "after!"
	reader, _, err := roots.Open("photos", "/photo.jpg", LocalFilePin{ExternalID: entries[0].ExternalID,
		ETag: entries[0].ETag, Size: entries[0].Size})
	if !errors.Is(err, ErrChanged) || reader != nil {
		t.Fatalf("Open(same metadata mutation) = %v, reader=%v; want ErrChanged before exposure", err, reader)
	}
}

func TestLocalRootsRejectOverlappingManagedDirectoryAndChangesFingerprint(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := localRootsWithManifest(t, []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}}, root); err == nil {
		t.Fatal("LoadLocalRoots(overlap) error = nil")
	}
	first := localRootsForTest(t, root)
	firstRoot, ok := first.Root("photos")
	if !ok {
		t.Fatal("configured root missing")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := localRootsForTest(t, root)
	defer second.Close()
	secondRoot, ok := second.Root("photos")
	if !ok || firstRoot.Fingerprint != secondRoot.Fingerprint {
		t.Fatalf("root fingerprint must survive restart: first=%+v second=%+v", firstRoot, secondRoot)
	}
}

func TestLocalRootsAcceptsDisjointManagedDirectoryAfterBackingValidation(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "root")
	managed := filepath.Join(parent, "managed")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	roots, err := localRootsWithManifest(t, []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}}, managed)
	if err != nil {
		t.Fatalf("LoadLocalRoots(disjoint managed directory) = %v", err)
	}
	defer roots.Close() //nolint:errcheck
}

func localRootsForTest(t *testing.T, root string) *LocalRoots {
	t.Helper()
	roots, err := localRootsWithManifest(t, []LocalRootManifestEntry{{ID: "photos", Label: "Photos", HostPath: root}})
	if err != nil {
		t.Fatalf("LoadLocalRoots() error = %v", err)
	}
	return roots
}

func localRootsWithManifest(t *testing.T, entries []LocalRootManifestEntry, managed ...string) (*LocalRoots, error) {
	t.Helper()
	document, err := json.Marshal(LocalRootManifest{Roots: entries})
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(t.TempDir(), "roots.json")
	if err := os.WriteFile(manifest, document, 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadLocalRoots(manifest, managed...)
}

type mutableLocalRootHandle struct {
	entry   LocalEntry
	content string
}

func (handle *mutableLocalRootHandle) close() error { return nil }

func (handle *mutableLocalRootHandle) list(string, int) ([]LocalEntry, error) {
	return []LocalEntry{handle.entry}, nil
}

func (handle *mutableLocalRootHandle) listDirectories(string, int) ([]LocalEntry, error) {
	if handle.entry.IsCollection {
		return []LocalEntry{handle.entry}, nil
	}
	return nil, nil
}

func (handle *mutableLocalRootHandle) validateDirectory(path string) (localDirectoryIdentity, error) {
	if path == "/" || (handle.entry.IsCollection && path == handle.entry.Path) {
		return "mutable-directory", nil
	}
	return "", ErrNotFound
}

func (handle *mutableLocalRootHandle) openDirectory(path string) (localRootHandle, localDirectoryIdentity, error) {
	identity, err := handle.validateDirectory(path)
	if err != nil {
		return nil, "", err
	}
	return handle, identity, nil
}

func (handle *mutableLocalRootHandle) open(path string, expected LocalFilePin) (io.ReadCloser, LocalEntry, error) {
	if path != handle.entry.Path || (expected.ExternalID != "" && expected.ExternalID != handle.entry.ExternalID) ||
		(expected.Size != 0 && expected.Size != handle.entry.Size) {
		return nil, LocalEntry{}, ErrChanged
	}
	return io.NopCloser(strings.NewReader(handle.content)), handle.entry, nil
}
