package source

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/importsettings"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
)

const (
	defaultRemoteConcurrency        = 8
	directoryBrowseRemoteBudget     = 25 * time.Second
	defaultOriginalTimeout          = 10 * time.Minute
	browseDirectoryCapacityHint     = 1000
	maximumBrowseDirectoryEntries   = 20000
	maximumBrowseDirectoryPage      = 250
	browseDirectorySnapshotTTL      = 5 * time.Minute
	maximumBrowseDirectorySnapshots = 8
	maximumBrowseSnapshotBytes      = int64(4 << 20)
	maximumBrowseSnapshotTotalBytes = int64(16 << 20)

	// These charges conservatively cover retained Go object, slice, map, and
	// string-header shape in addition to the safe string payload. They are
	// intentionally explicit so cache admission does not pretend that raw
	// string lengths are the cache's complete memory footprint.
	browseSnapshotBaseCharge        = int64(4096)
	browseSnapshotIndexCharge       = int64(256)
	browseDirectoryEntryCharge      = int64(64)
	browseDirectoryPageCharge       = int64(512)
	browseDirectoryCursorCharge     = int64(1024)
	browseDirectoryCursorTokenBytes = int64(43)
)

type browseDirectoryCache struct {
	mu          sync.Mutex
	snapshots   map[*browseDirectorySnapshot]struct{}
	cursors     map[string]browseDirectoryCursor
	totalBytes  int64
	accessOrder uint64
}

type browseDirectorySnapshot struct {
	sessionID      string
	userID         string
	connectorID    string
	parentPath     string
	credential     browseDirectoryCredentialBinding
	expiresAt      time.Time
	directories    []NextcloudDirectory
	chargedBytes   int64
	lastAccess     uint64
	cursorByOffset map[int]string
}

type browseDirectoryCursor struct {
	snapshot *browseDirectorySnapshot
	offset   int
}

type browseDirectoryCredentialBinding struct {
	accountID       string
	provider        string
	serverURL       string
	externalSubject string
	accountLogin    string
	loginName       string
	accountState    string
	verifiedAt      time.Time
	updatedAt       time.Time
}

func newBrowseDirectoryCache() *browseDirectoryCache {
	return &browseDirectoryCache{
		snapshots: make(map[*browseDirectorySnapshot]struct{}),
		cursors:   make(map[string]browseDirectoryCursor),
	}
}

type credentialLoader interface {
	LoadNextcloudCredential(context.Context, identity.Session, string) (identity.ConnectorCredential, error)
	LoadNextcloudCredentialForWorker(context.Context, string) (identity.ConnectorCredential, error)
}

type davLister interface {
	ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error)
	StatDAVDirectory(context.Context, string, string, []byte, string) (nextcloud.DAVEntry, error)
}

type davStatter interface {
	StatDAVObject(context.Context, string, string, []byte, nextcloud.DAVObjectStatRequest) (nextcloud.DAVObjectStat, error)
}

type davReader interface {
	OpenDAVFile(context.Context, string, string, []byte, nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error)
}

type davClient interface {
	davLister
	davReader
}

// nextcloudBinding is a connection for the password of one account. It ends
// with the setting it was made from: DAV requests fail and Publish refuses
// their results once another server has been saved.
type nextcloudBinding interface {
	DAV() davClient
	Publish(context.Context, pgx.Tx) error
}

type nextcloudBinder interface {
	Bind(context.Context, identity.ConnectorCredential) (nextcloudBinding, error)
}

type savedServerBinder struct{ servers *nextcloud.Servers }

func (binder savedServerBinder) Bind(ctx context.Context, credential identity.ConnectorCredential) (nextcloudBinding, error) {
	connection, err := binder.servers.ConnectAccount(ctx, credential.Account.ServerURL)
	if err != nil {
		return nil, err
	}
	return savedServerBinding{connection}, nil
}

type savedServerBinding struct{ *nextcloud.Connection }

func (binding savedServerBinding) DAV() davClient { return binding.Client }

// publish has to be the first statement of a transaction that stores what
// Nextcloud answered.
func publish(ctx context.Context, transaction pgx.Tx, binding nextcloudBinding) error {
	if binding == nil {
		return ErrConflict
	}
	if err := binding.Publish(ctx, transaction); err != nil {
		return fmt.Errorf("%w: %w", ErrConflict, err)
	}
	return nil
}

// davMutationClient is intentionally source-private. The browser never sees a
// DAV delete, trash href, file ID or credential; only the source-mutation
// processor may ask Coordinator to spend this capability.
type davMutationClient interface {
	davLister
	davStatter
	KeepsDeletedFiles(ctx context.Context, loginName string, password []byte) (bool, error)
	DeleteDAVObject(context.Context, string, string, []byte, nextcloud.DAVDeleteRequest) error
	davTrashLister
	RestoreDAVTrashObject(context.Context, string, string, []byte, nextcloud.DAVTrashEntry) error
}

type davTrashLister interface {
	ListDAVTrash(context.Context, string, string, []byte) ([]nextcloud.DAVTrashEntry, error)
}

// davUploadPublisher stays private to source. The upload package can request
// publication through Coordinator, but only this package receives the owner
// credential long enough to invoke the closed Nextcloud transport.
type davUploadPublisher interface {
	UploadDAVFile(context.Context, string, string, []byte, nextcloud.DAVUploadRequest) (nextcloud.DAVUploadResult, error)
	RecoverDAVUpload(context.Context, string, string, []byte, nextcloud.DAVUploadRecoveryRequest) (nextcloud.DAVUploadResult, error)
	RecoverLegacyDAVUpload(context.Context, string, string, []byte, nextcloud.DAVLegacyUploadRecoveryRequest) (nextcloud.DAVUploadResult, error)
	UploadDAVFileChunkedV2(context.Context, string, string, []byte, nextcloud.DAVChunkedUploadRequest) (nextcloud.DAVChunkedUploadResult, error)
}

// ImportLimits gives the saved limits for importing.
type ImportLimits interface {
	Limits(context.Context) (importsettings.Limits, error)
}

// CoordinatorOptions independently bounds metadata crawl concurrency and one
// authenticated original stream.
type CoordinatorOptions struct {
	RemoteConcurrency int
	// ImportLimits is read when a scan or a transfer starts. Without it the
	// default limits apply.
	ImportLimits    ImportLimits
	OriginalTimeout time.Duration
	LocalRoots      *LocalRoots
	// SourceInputAdmission reserves aggregate temporary-source capacity before
	// an original-source descriptor or remote body is opened. It is optional for
	// coordinators that do not run source acquisition workers.
	SourceInputAdmission SourceInputAdmission
}

// Coordinator does everything with sources that needs both the database and the
// folders themselves.
type Coordinator struct {
	repository                *Repository
	credentials               credentialLoader
	nextcloud                 nextcloudBinder
	sourceInputAdmission      SourceInputAdmission
	localRoots                *LocalRoots
	slots                     chan struct{}
	importLimits              ImportLimits
	originalTimeout           time.Duration
	browseDirectoryCache      *browseDirectoryCache
	localBrowseDirectoryCache *localBrowseDirectoryCache
}

func NewCoordinatorWithOptions(repository *Repository, credentials credentialLoader, servers *nextcloud.Servers,
	options CoordinatorOptions) (*Coordinator, error) {
	return newCoordinatorWithBinder(repository, credentials, savedServerBinder{servers}, options)
}

func newCoordinatorWithBinder(repository *Repository, credentials credentialLoader, binder nextcloudBinder,
	options CoordinatorOptions) (*Coordinator, error) {
	if repository == nil {
		return nil, fmt.Errorf("source coordinator requires a repository")
	}
	if options.RemoteConcurrency == 0 {
		options.RemoteConcurrency = defaultRemoteConcurrency
	}
	if options.RemoteConcurrency < 1 || options.RemoteConcurrency > 64 {
		return nil, fmt.Errorf("source remote concurrency must be between 1 and 64")
	}
	if options.OriginalTimeout == 0 {
		options.OriginalTimeout = defaultOriginalTimeout
	}
	if options.OriginalTimeout < 30*time.Second || options.OriginalTimeout > 24*time.Hour {
		return nil, fmt.Errorf("source original timeout must be between 30s and 24h")
	}
	return &Coordinator{
		repository: repository, credentials: credentials, nextcloud: binder, localRoots: options.LocalRoots,
		sourceInputAdmission: options.SourceInputAdmission,
		slots:                make(chan struct{}, options.RemoteConcurrency), importLimits: options.ImportLimits,
		originalTimeout:      options.OriginalTimeout,
		browseDirectoryCache: newBrowseDirectoryCache(), localBrowseDirectoryCache: newLocalBrowseDirectoryCache(),
	}, nil
}

func (coordinator *Coordinator) limits(ctx context.Context) (importsettings.Limits, error) {
	if coordinator.importLimits == nil {
		return importsettings.Default(), nil
	}
	return coordinator.importLimits.Limits(ctx)
}

// largestFile is the size a file may have to be read from a source now.
func (coordinator *Coordinator) largestFile(ctx context.Context) (int64, error) {
	limits, err := coordinator.limits(ctx)
	return limits.LargestFileBytes, err
}

// ListBindings presents every current provider binding. DAV fields remain for
// compatibility; local labels are resolved only from the process-start
// manifest and never contain a host path.
func (coordinator *Coordinator) ListBindings(ctx context.Context, session identity.Session) ([]Binding, error) {
	bindings, err := coordinator.repository.listBindings(ctx, session)
	if err != nil {
		return nil, err
	}
	for index := range bindings {
		if bindings[index].Kind == "local_readonly" && coordinator.localRoots != nil {
			if root, ok := coordinator.localRoots.Root(bindings[index].RootReference); ok {
				bindings[index].RootLabel = root.Label
			}
		}
		if disk := bindings[index].DiskCopy; disk != nil {
			label := ""
			if coordinator.localRoots != nil {
				if root, ok := coordinator.localRoots.Root(disk.RootLabel); ok {
					label = root.Label
				}
			}
			disk.RootLabel = label
		}
	}
	return bindings, nil
}

func (coordinator *Coordinator) CreateLocalBinding(ctx context.Context, session identity.Session,
	input CreateLocalBindingInput, requestID string,
) (CreateBindingResult, error) {
	// Establish user and library authority before consulting the operator
	// manifest or a descriptor. This prevents source creation from becoming a
	// local-root/path existence oracle; createLocalBinding repeats this under
	// its write transaction immediately before the durable mutation.
	if err := coordinator.repository.preauthorizeLocalBindingCreate(ctx, session, input.LibraryID); err != nil {
		return CreateBindingResult{}, err
	}
	if coordinator.localRoots == nil {
		return CreateBindingResult{}, ErrNotFound
	}
	root, ok := coordinator.localRoots.Root(input.RootID)
	if !ok {
		return CreateBindingResult{}, ErrNotFound
	}
	canonicalPath, err := NormalizeLocalSourcePath(input.RootPath)
	if err != nil {
		return CreateBindingResult{}, fmt.Errorf("%w: local source root path is invalid", ErrInvalidInput)
	}
	folder, err := coordinator.localRoots.openFolder(input.RootID, canonicalPath)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrLocalUnsafe) {
			return CreateBindingResult{}, ErrNotFound
		}
		return CreateBindingResult{}, fmt.Errorf("open the chosen folder: %w", err)
	}
	folder.Close()
	input.RootPath, input.folderIdentity = canonicalPath, folder.identity
	return coordinator.repository.createLocalBinding(ctx, session, input, root, requestID)
}

func (coordinator *Coordinator) RevokeBinding(ctx context.Context, session identity.Session, bindingID,
	requestID string,
) error {
	return coordinator.repository.revokeBinding(ctx, session, bindingID, requestID)
}

func (coordinator *Coordinator) ListConfiguredLocalRoots(ctx context.Context, session identity.Session) ([]LocalRoot, error) {
	if coordinator.localRoots == nil {
		return []LocalRoot{}, nil
	}
	if err := coordinator.repository.validateSystemAdministrator(ctx, session); err != nil {
		return nil, err
	}
	return coordinator.localRoots.ConfiguredRoots(), nil
}

// BrowseNextcloudDirectory returns a bounded, presentation-safe folder picker
// projection for one of the current session owner's active Nextcloud
// connectors. It is intentionally independent of source grants: choosing a
// folder must not create, mutate, or reconcile a source binding. The initial
// path request performs the only DAV listing for a pagination snapshot.
func (coordinator *Coordinator) BrowseNextcloudDirectory(ctx context.Context, session identity.Session, connectorID,
	requestedPath string,
) (BrowseNextcloudDirectoryResult, error) {
	canonicalPath, err := nextcloud.NormalizeDAVPath(requestedPath)
	if err != nil {
		return BrowseNextcloudDirectoryResult{}, fmt.Errorf("%w: Nextcloud directory path is invalid", ErrInvalidInput)
	}

	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, connectorID)
	// A loader may return a partially opened value alongside an error. Clear it
	// before classifying the error so an implementation detail can never retain
	// an app password on an early return.
	defer clearBytes(credential.AppPassword)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return BrowseNextcloudDirectoryResult{}, ErrNotFound
		}
		return BrowseNextcloudDirectoryResult{}, fmt.Errorf("load directory-browse connector credential: %w", err)
	}
	if !validBrowseCredential(credential, connectorID) {
		return BrowseNextcloudDirectoryResult{}, ErrNotFound
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return BrowseNextcloudDirectoryResult{}, err
	}

	remoteContext, cancelRemote := context.WithTimeout(ctx, directoryBrowseRemoteBudget)
	defer cancelRemote()
	if err := coordinator.acquireRemote(remoteContext); err != nil {
		return BrowseNextcloudDirectoryResult{}, err
	}
	entries, listErr := func() ([]nextcloud.DAVEntry, error) {
		defer coordinator.releaseRemote()
		return binding.DAV().ListDAVDirectory(remoteContext, credential.Account.ExternalSubject,
			credential.LoginName, credential.AppPassword, canonicalPath)
	}()
	if listErr != nil {
		listErr = coordinator.rejected(ctx, credential, binding, listErr)
		if errors.Is(listErr, context.DeadlineExceeded) || errors.Is(listErr, context.Canceled) {
			return BrowseNextcloudDirectoryResult{}, listErr
		}
		if errors.Is(listErr, nextcloud.ErrDAVNotFound) {
			return BrowseNextcloudDirectoryResult{}, ErrNotFound
		}
		return BrowseNextcloudDirectoryResult{}, fmt.Errorf("%w: browse Nextcloud directory: %w", ErrRemote, listErr)
	}

	directories := make([]NextcloudDirectory, 0, min(len(entries), browseDirectoryCapacityHint))
	seen := make(map[string]struct{}, min(len(entries), browseDirectoryCapacityHint))
	for _, entry := range entries {
		entryPath, pathErr := nextcloud.NormalizeDAVPath(entry.Path)
		if pathErr != nil || !immediateDAVChild(canonicalPath, entryPath) || !entry.IsCollection {
			continue
		}
		if _, duplicate := seen[entryPath]; duplicate {
			continue
		}
		seen[entryPath] = struct{}{}
		directories = append(directories, NextcloudDirectory{Name: path.Base(entryPath), Path: entryPath})
	}
	sort.Slice(directories, func(left, right int) bool {
		return directories[left].Path < directories[right].Path
	})
	return coordinator.storeBrowseDirectorySnapshot(session, connectorID, canonicalPath,
		browseCredentialBindingFor(credential), directories)
}

// ContinueNextcloudDirectory reads a stable, opaque pagination snapshot. It
// deliberately reauthorizes the connector but never lists DAV again.
func (coordinator *Coordinator) ContinueNextcloudDirectory(ctx context.Context, session identity.Session, connectorID,
	cursor string,
) (BrowseNextcloudDirectoryResult, error) {
	if cursor == "" {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
	}

	cache := coordinator.browseDirectoryCache
	if cache == nil {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	now := coordinator.browseNow()
	cache.mu.Lock()
	cache.evictExpiredLocked(now)
	entry, ok := cache.cursors[cursor]
	if !ok || entry.snapshot == nil || entry.snapshot.expiresAt.Before(now) ||
		entry.snapshot.sessionID != session.ID || entry.snapshot.userID != session.User.ID ||
		entry.snapshot.connectorID != connectorID {
		cache.mu.Unlock()
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	snapshot := entry.snapshot
	cache.accessOrder++
	snapshot.lastAccess = cache.accessOrder
	cache.mu.Unlock()

	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, connectorID)
	defer clearBytes(credential.AppPassword)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return BrowseNextcloudDirectoryResult{}, err
		}
		return BrowseNextcloudDirectoryResult{}, fmt.Errorf("load directory-browse cursor credential: %w", err)
	}
	if !validBrowseCredential(credential, connectorID) ||
		!browseCredentialBindingMatches(snapshot.credential, credential) {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	return coordinator.browseDirectoryPage(snapshot, cursor, entry.offset)
}

func validBrowseCredential(credential identity.ConnectorCredential, connectorID string) bool {
	return credential.Account.ID == connectorID && credential.Account.Provider == "nextcloud" &&
		credential.Account.State == "active" && strings.TrimSpace(credential.Account.ExternalSubject) != "" &&
		strings.TrimSpace(credential.LoginName) != ""
}

// bindNextcloud connects to the server of an account. Callers have checked
// before that they may use its password.
func (coordinator *Coordinator) bindNextcloud(ctx context.Context, credential identity.ConnectorCredential) (nextcloudBinding, error) {
	binding, err := coordinator.nextcloud.Bind(ctx, credential)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRemote, err)
	}
	return binding, nil
}

func browseCredentialBindingFor(credential identity.ConnectorCredential) browseDirectoryCredentialBinding {
	return browseDirectoryCredentialBinding{
		accountID: credential.Account.ID, provider: credential.Account.Provider,
		serverURL: credential.Account.ServerURL, externalSubject: credential.Account.ExternalSubject,
		accountLogin: credential.Account.LoginName, loginName: credential.LoginName,
		accountState: credential.Account.State, verifiedAt: credential.Account.VerifiedAt,
		updatedAt: credential.Account.UpdatedAt,
	}
}

func browseCredentialBindingMatches(binding browseDirectoryCredentialBinding,
	credential identity.ConnectorCredential) bool {
	return binding == browseCredentialBindingFor(credential)
}

func browseDirectorySnapshotCharge(session identity.Session, connectorID, parentPath string,
	credential browseDirectoryCredentialBinding, directories []NextcloudDirectory, pageCount int,
) int64 {
	stringBytes := int64(len(session.ID) + len(session.User.ID) + len(connectorID) + len(parentPath) +
		len(credential.accountID) + len(credential.provider) + len(credential.serverURL) +
		len(credential.externalSubject) + len(credential.accountLogin) + len(credential.loginName) +
		len(credential.accountState))
	for _, directory := range directories {
		stringBytes += int64(len(directory.Name) + len(directory.Path))
	}
	return stringBytes + browseSnapshotBaseCharge + browseSnapshotIndexCharge +
		int64(len(directories))*browseDirectoryEntryCharge +
		int64(pageCount)*(browseDirectoryPageCharge+browseDirectoryCursorCharge+browseDirectoryCursorTokenBytes)
}

func (coordinator *Coordinator) storeBrowseDirectorySnapshot(session identity.Session, connectorID,
	parentPath string, credential browseDirectoryCredentialBinding, directories []NextcloudDirectory,
) (BrowseNextcloudDirectoryResult, error) {
	if len(directories) > maximumBrowseDirectoryEntries {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseTooLarge
	}
	if len(directories) <= maximumBrowseDirectoryPage {
		return BrowseNextcloudDirectoryResult{Path: parentPath, Directories: directories}, nil
	}
	retainedDirectories := make([]NextcloudDirectory, len(directories))
	copy(retainedDirectories, directories)
	directories = retainedDirectories
	pageCount := (len(directories) + maximumBrowseDirectoryPage - 1) / maximumBrowseDirectoryPage
	chargedBytes := browseDirectorySnapshotCharge(session, connectorID, parentPath, credential, directories, pageCount)
	if chargedBytes > maximumBrowseSnapshotBytes {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseTooLarge
	}

	cache := coordinator.browseDirectoryCache
	if cache == nil {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseTooLarge
	}
	now := coordinator.browseNow()
	snapshot := &browseDirectorySnapshot{
		sessionID: session.ID, userID: session.User.ID, connectorID: connectorID,
		parentPath: parentPath, credential: credential, expiresAt: now.Add(browseDirectorySnapshotTTL),
		directories: directories, chargedBytes: chargedBytes, cursorByOffset: make(map[int]string),
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.evictExpiredLocked(now)
	for len(cache.snapshots) >= maximumBrowseDirectorySnapshots ||
		cache.totalBytes+chargedBytes > maximumBrowseSnapshotTotalBytes {
		if !cache.evictOldestLocked() {
			return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseTooLarge
		}
	}
	cache.accessOrder++
	snapshot.lastAccess = cache.accessOrder
	cache.snapshots[snapshot] = struct{}{}
	cache.totalBytes += chargedBytes
	for offset := 0; offset < len(directories); offset += maximumBrowseDirectoryPage {
		token, err := newBrowseDirectoryCursor()
		if err != nil {
			cache.removeSnapshotLocked(snapshot)
			return BrowseNextcloudDirectoryResult{}, fmt.Errorf("create directory browse cursor: %w", err)
		}
		snapshot.cursorByOffset[offset] = token
		cache.cursors[token] = browseDirectoryCursor{snapshot: snapshot, offset: offset}
	}
	return browseDirectoryPageLocked(snapshot, snapshot.cursorByOffset[0], 0), nil
}

func (coordinator *Coordinator) browseNow() time.Time {
	if coordinator.repository != nil && coordinator.repository.now != nil {
		return coordinator.repository.now().UTC()
	}
	return time.Now().UTC()
}

func (coordinator *Coordinator) browseDirectoryPage(snapshot *browseDirectorySnapshot, cursor string,
	offset int) (BrowseNextcloudDirectoryResult, error) {
	cache := coordinator.browseDirectoryCache
	if cache == nil {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	now := coordinator.browseNow()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	cache.evictExpiredLocked(now)
	entry, ok := cache.cursors[cursor]
	if !ok || entry.snapshot != snapshot || entry.offset != offset || snapshot.expiresAt.Before(now) {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
	}
	cache.accessOrder++
	snapshot.lastAccess = cache.accessOrder
	return browseDirectoryPageLocked(snapshot, cursor, offset), nil
}

func browseDirectoryPageLocked(snapshot *browseDirectorySnapshot, cursor string,
	offset int) BrowseNextcloudDirectoryResult {
	end := offset + maximumBrowseDirectoryPage
	if end > len(snapshot.directories) {
		end = len(snapshot.directories)
	}
	result := BrowseNextcloudDirectoryResult{
		Path:        snapshot.parentPath,
		Directories: snapshot.directories[offset:end],
	}
	if nextOffset := end; nextOffset < len(snapshot.directories) {
		result.NextCursor = snapshot.cursorByOffset[nextOffset]
	}
	if previousOffset := offset - maximumBrowseDirectoryPage; previousOffset >= 0 {
		result.PreviousCursor = snapshot.cursorByOffset[previousOffset]
	}
	return result
}

func newBrowseDirectoryCursor() (string, error) {
	var token [32]byte
	if _, err := cryptorand.Read(token[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(token[:]), nil
}

func (cache *browseDirectoryCache) evictExpiredLocked(now time.Time) {
	for snapshot := range cache.snapshots {
		if !snapshot.expiresAt.After(now) {
			cache.removeSnapshotLocked(snapshot)
		}
	}
}

func (cache *browseDirectoryCache) evictOldestLocked() bool {
	var oldest *browseDirectorySnapshot
	for snapshot := range cache.snapshots {
		if oldest == nil || snapshot.lastAccess < oldest.lastAccess {
			oldest = snapshot
		}
	}
	if oldest == nil {
		return false
	}
	cache.removeSnapshotLocked(oldest)
	return true
}

func (cache *browseDirectoryCache) removeSnapshotLocked(snapshot *browseDirectorySnapshot) {
	if _, present := cache.snapshots[snapshot]; !present {
		return
	}
	delete(cache.snapshots, snapshot)
	cache.totalBytes -= snapshot.chargedBytes
	if cache.totalBytes < 0 {
		cache.totalBytes = 0
	}
	for _, token := range snapshot.cursorByOffset {
		delete(cache.cursors, token)
	}
}

// ListNextcloudUploadDestinations returns only Nextcloud bindings whose active
// connector credential belongs to this session's user. A library collaborator
// cannot spend another user's app password merely because they can contribute
// to that library.
func (coordinator *Coordinator) ListNextcloudUploadDestinations(ctx context.Context,
	session identity.Session,
) ([]UploadDestination, error) {
	return coordinator.repository.listNextcloudUploadDestinations(ctx, session)
}

// UploadFolder turns a folder of the gallery into the destination of an
// upload. A folder that is not for this person is as good as none. Whether they may
// upload there at this moment is up to the upload.
func (coordinator *Coordinator) UploadFolder(ctx context.Context, session identity.Session, libraryID, folderID string) (UploadTargetInput, error) {
	return coordinator.repository.uploadFolder(ctx, session, libraryID, folderID)
}

// ResolveNextcloudUploadTarget validates one opaque destination and an
// untrusted root-relative browser choice. It deliberately performs no DAV
// mutation: the authenticated transport must still prove that ParentPath
// already exists before it publishes FinalPath.
func (coordinator *Coordinator) ResolveNextcloudUploadTarget(ctx context.Context, session identity.Session,
	input UploadTargetInput,
) (UploadTarget, error) {
	return coordinator.repository.resolveNextcloudUploadTarget(ctx, session, input)
}

// PublishNextcloudUpload re-resolves the opaque target immediately before
// publication, loads the connector owner's app password inside source, and
// clears it before returning. The caller supplies only staged bytes and an
// opaque transport-owned staging/upload identifier; it cannot select a
// connector, root, username, password, or server.
func (coordinator *Coordinator) PublishNextcloudUpload(ctx context.Context, session identity.Session,
	target UploadTarget, request NextcloudUploadPublishRequest,
) (VerifiedNextcloudUploadObject, error) {
	current, authority, err := coordinator.repository.resolveNextcloudUploadPublication(ctx, session,
		UploadTargetInput{
			DestinationID: target.DestinationID, RelativeChild: target.RelativeChild, Filename: target.Filename,
		})
	if err != nil {
		return VerifiedNextcloudUploadObject{}, err
	}
	if !sameNextcloudUploadTarget(target, current) {
		return VerifiedNextcloudUploadObject{}, ErrConflict
	}
	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, authority.connectorID)
	defer clearBytes(credential.AppPassword)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return VerifiedNextcloudUploadObject{}, ErrNotFound
		}
		return VerifiedNextcloudUploadObject{}, fmt.Errorf("load Nextcloud upload credential: %w", err)
	}
	if !credentialMatchesNextcloudUploadAuthority(credential, authority) {
		return VerifiedNextcloudUploadObject{}, ErrConflict
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return VerifiedNextcloudUploadObject{}, err
	}
	publisher, ok := binding.DAV().(davUploadPublisher)
	if !ok {
		return VerifiedNextcloudUploadObject{}, ErrNotFound
	}
	publication := NextcloudPublication{binding: binding}
	published, err := publishNextcloudUpload(ctx, publisher, credential, current, request)
	if err != nil {
		// An ambiguous upload error can still require the upload package to
		// record its closed durable outcome. Preserve the publication
		// without inventing verified DAV facts.
		return VerifiedNextcloudUploadObject{Publication: publication}, coordinator.rejected(ctx, credential, binding, err)
	}
	// The upload adapters can prove the final object's DAV facts, but not every
	// Nextcloud server exposes an object checksum. Re-read the exact ETag-pinned
	// final before handing any facts to targeted reconciliation.
	verified, verifyErr := verifyPublishedNextcloudUpload(ctx, binding.DAV(), credential, current, published, request.SHA256)
	verified.Publication = publication
	return verified, coordinator.rejected(ctx, credential, binding, verifyErr)
}

func credentialMatchesNextcloudUploadAuthority(credential identity.ConnectorCredential,
	authority nextcloudUploadAuthority,
) bool {
	return credential.Account.ID == authority.connectorID && credential.Account.Provider == "nextcloud" &&
		credential.Account.State == "active" && credential.Account.ExternalSubject == authority.canonicalUserID &&
		credential.LoginName == authority.loginName && strings.TrimSpace(credential.LoginName) != ""
}

// ReconcileUploadedNextcloudObject records only a verified final upload. It
// never runs a directory scan or changes sibling objects; the normal source
// materialization worker remains responsible for reading and caching bytes.
func (coordinator *Coordinator) ReconcileUploadedNextcloudObject(ctx context.Context, session identity.Session,
	target UploadTarget, object VerifiedNextcloudUploadObject, requestID string,
) (UploadReconcileResult, error) {
	publication := object.Publication
	if !publication.Valid() {
		var err error
		object, publication, err = coordinator.confirmEarlierNextcloudUpload(ctx, session, target, object)
		if err != nil {
			return UploadReconcileResult{Publication: publication}, err
		}
	}
	return database.Retry(ctx, func() (UploadReconcileResult, error) {
		return coordinator.repository.reconcileUploadedNextcloudObject(ctx, session, target, object, requestID, publication)
	})
}

// confirmEarlierNextcloudUpload supports only a retry hand-off whose
// process-local publication has been lost. It reauthorizes the exact opaque
// destination and asks the server of the account whether the uploaded file is
// still there. That can be long ago, and at another address, and somebody can have
// edited the file since, so the object it returns is what the server says now.
// With ErrChanged it returns the publication as well, because the server has said so.
func (coordinator *Coordinator) confirmEarlierNextcloudUpload(ctx context.Context, session identity.Session,
	target UploadTarget, object VerifiedNextcloudUploadObject,
) (VerifiedNextcloudUploadObject, NextcloudPublication, error) {
	current, authority, err := coordinator.repository.resolveNextcloudUploadPublication(ctx, session,
		UploadTargetInput{DestinationID: target.DestinationID, RelativeChild: target.RelativeChild, Filename: target.Filename})
	if err != nil {
		return object, NextcloudPublication{}, classifyNextcloudUploadReconcileTargetError(err)
	}
	if !sameNextcloudUploadTarget(target, current) {
		return object, NextcloudPublication{}, ErrConflict
	}
	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, authority.connectorID)
	defer clearBytes(credential.AppPassword)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return object, NextcloudPublication{}, ErrNotFound
		}
		return object, NextcloudPublication{}, fmt.Errorf("load retry Nextcloud upload credential: %w", err)
	}
	if !credentialMatchesNextcloudUploadAuthority(credential, authority) {
		return object, NextcloudPublication{}, ErrConflict
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return object, NextcloudPublication{}, err
	}
	client, ok := binding.DAV().(davStatter)
	if !ok {
		return object, NextcloudPublication{}, ErrNotFound
	}
	stat, err := client.StatDAVObject(ctx, credential.Account.ExternalSubject, credential.LoginName, credential.AppPassword,
		nextcloud.DAVObjectStatRequest{Path: target.FinalPath})
	if errors.Is(err, nextcloud.ErrDAVNotFound) {
		return object, NextcloudPublication{binding: binding}, ErrChanged
	}
	if err != nil {
		_ = coordinator.rejected(ctx, credential, binding, err)
		return object, NextcloudPublication{}, fmt.Errorf("%w: look for an earlier Nextcloud upload: %w", ErrRemote, err)
	}
	same := stat.FileID == object.FileID
	if object.FileID == "" { // some uploads only learn the ETag
		same = stat.ETag == object.ETag && stat.Bytes == object.Bytes
	}
	if !same || stat.Bytes < 1 {
		return object, NextcloudPublication{binding: binding}, ErrChanged
	}
	object.ETag, object.Bytes, object.ModifiedAt = stat.ETag, stat.Bytes, stat.ModifiedAt
	return object, NextcloudPublication{binding: binding}, nil
}

func immediateDAVChild(parent, candidate string) bool {
	if parent == "/" {
		child := strings.TrimPrefix(candidate, "/")
		return child != "" && !strings.Contains(child, "/")
	}
	prefix := parent + "/"
	if !strings.HasPrefix(candidate, prefix) {
		return false
	}
	child := strings.TrimPrefix(candidate, prefix)
	return child != "" && !strings.Contains(child, "/")
}

func (coordinator *Coordinator) CreateGrant(ctx context.Context, session identity.Session, input CreateGrantInput,
	requestID string) (CreateGrantResult, error) {
	return coordinator.repository.createGrant(ctx, session, input, requestID)
}

func (coordinator *Coordinator) RevokeGrant(ctx context.Context, session identity.Session, grantID,
	requestID string) error {
	return coordinator.repository.revokeGrant(ctx, session, grantID, requestID)
}

func (coordinator *Coordinator) GetSelection(ctx context.Context, session identity.Session,
	grantID string) (SelectionState, error) {
	return coordinator.repository.getSelection(ctx, session, grantID)
}

func (coordinator *Coordinator) CreateSelectionPolicy(ctx context.Context, session identity.Session,
	grantID string, input CreateSelectionPolicyInput, requestID string,
) (CreateSelectionPolicyResult, error) {
	return coordinator.repository.createSelectionPolicy(ctx, session, grantID, input, requestID)
}

func (coordinator *Coordinator) PreviewSelection(ctx context.Context, session identity.Session,
	grantID string, input PreviewSelectionInput,
) (PreviewSelectionResult, error) {
	return coordinator.repository.previewSelection(ctx, session, grantID, input)
}

// ActivateSelectionPolicy puts rules into effect. If somebody has seen the ones before,
// expected is their generation, and others that came in between lead to ErrConflict.
func (coordinator *Coordinator) ActivateSelectionPolicy(ctx context.Context, session identity.Session,
	grantID, policyID, requestID string, expected *int64,
) (SelectionActivationResult, error) {
	return coordinator.repository.activateSelectionPolicy(ctx, session, grantID, policyID, requestID, expected)
}

// OpenOriginal opens a file for somebody who sees its photo. Files in Nextcloud
// are read with the account of whoever connected them, as the workers do.
func (coordinator *Coordinator) OpenOriginal(ctx context.Context, session identity.Session, sourceID,
	objectID string, input OriginalRequest) (Original, error) {
	if input.Method != http.MethodGet && input.Method != http.MethodHead {
		return Original{}, ErrInvalidInput
	}
	target, err := coordinator.repository.resolveOriginal(ctx, session, sourceID, objectID)
	if err != nil {
		return Original{}, err
	}
	if target.Bytes < 1 || strings.TrimSpace(target.ETag) == "" || !imageformat.IsCanonicalMediaType(target.MediaType) {
		return Original{}, ErrConflict
	}
	if largest, err := coordinator.largestFile(ctx); err != nil {
		return Original{}, err
	} else if target.Bytes > largest {
		return Original{}, ErrTooLarge
	}
	normalizedRange, err := normalizeByteRange(input.Range, target.Bytes)
	if err != nil {
		return Original{}, err
	}
	if target.Kind == "local_readonly" {
		return coordinator.openLocalOriginal(target, input.Method, normalizedRange)
	}
	credential, binding, err := coordinator.sourceCredential(ctx, target.sourceAccess)
	defer clearBytes(credential.AppPassword)
	if errors.Is(err, ErrNotFound) {
		return Original{}, ErrNotFound
	}
	if err != nil {
		return Original{}, fmt.Errorf("%w: %w", ErrRemote, err)
	}
	if file := coordinator.openDiskCopy(ctx, target.sourceAccess, target.Path, target.Bytes, target.ModifiedAt); file != nil {
		return localOriginalAnswer(target, file, input.Method, normalizedRange)
	}

	remoteContext, cancelRemote := context.WithTimeout(ctx, coordinator.originalTimeout)
	if err := coordinator.acquireRemote(remoteContext); err != nil {
		cancelRemote()
		return Original{}, err
	}
	reader := davBindingReader{client: binding.DAV(), user: target.CanonicalUserID,
		login: credential.LoginName, password: credential.AppPassword}
	response, err := reader.Open(remoteContext, pinnedReadRequest{Method: input.Method, Path: target.Path,
		ExpectedETag: target.ETag, ExpectedBytes: target.Bytes, Range: normalizedRange})
	if err != nil {
		coordinator.releaseRemote()
		cancelRemote()
		switch {
		case errors.Is(err, nextcloud.ErrUnauthorized):
			return Original{}, coordinator.passwordRejected(ctx, target.sourceAccess, binding)
		case errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, nextcloud.ErrDAVNotFound):
			return Original{}, ErrNotFound
		case errors.Is(err, nextcloud.ErrDAVPrecondition):
			return Original{}, ErrChanged
		case errors.Is(err, nextcloud.ErrDAVRange):
			return Original{}, RangeError{Size: target.Bytes}
		case errors.Is(err, context.DeadlineExceeded):
			return Original{}, context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			return Original{}, context.Canceled
		default:
			return Original{}, fmt.Errorf("%w: %w", ErrRemote, err)
		}
	}
	release := newOriginalRelease(cancelRemote, coordinator.releaseRemote)
	stopRelease := context.AfterFunc(remoteContext, release)
	body := &originalReadCloser{ReadCloser: response.Body, release: release, stopRelease: stopRelease}
	modifiedAt := response.ModifiedAt
	if modifiedAt == nil {
		modifiedAt = target.ModifiedAt
	}
	return Original{
		ObjectID: target.ObjectID, Name: target.Name, MediaType: target.MediaType,
		StatusCode: response.StatusCode, ContentLength: response.ContentLength,
		TotalLength: response.TotalLength, ContentRange: response.ContentRange,
		ETag: response.ETag, ModifiedAt: modifiedAt, Body: body,
	}, nil
}

func (coordinator *Coordinator) acquireRemote(ctx context.Context) error {
	select {
	case coordinator.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (coordinator *Coordinator) releaseRemote() {
	<-coordinator.slots
}

func normalizeByteRange(value string, size int64) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if size < 1 || len(value) > 128 || !strings.HasPrefix(value, "bytes=") || strings.Contains(value, ",") {
		return "", RangeError{Size: size}
	}
	bounds := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(bounds) != 2 || (bounds[0] == "" && bounds[1] == "") {
		return "", RangeError{Size: size}
	}
	var start, end int64
	if bounds[0] == "" {
		suffix, err := parseRangeDecimal(bounds[1])
		if err != nil || suffix < 1 {
			return "", RangeError{Size: size}
		}
		if suffix > size {
			suffix = size
		}
		start, end = size-suffix, size-1
	} else {
		parsedStart, err := parseRangeDecimal(bounds[0])
		if err != nil || parsedStart < 0 || parsedStart >= size {
			return "", RangeError{Size: size}
		}
		start = parsedStart
		if bounds[1] == "" {
			end = size - 1
		} else {
			parsedEnd, err := parseRangeDecimal(bounds[1])
			if err != nil || parsedEnd < start {
				return "", RangeError{Size: size}
			}
			if parsedEnd >= size {
				parsedEnd = size - 1
			}
			end = parsedEnd
		}
	}
	return fmt.Sprintf("bytes=%d-%d", start, end), nil
}

func parseRangeDecimal(value string) (int64, error) {
	if value == "" {
		return 0, ErrInvalidRange
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return 0, ErrInvalidRange
		}
	}
	return strconv.ParseInt(value, 10, 64)
}

func newOriginalRelease(cancel context.CancelFunc, release func()) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			release()
		})
	}
}

type originalReadCloser struct {
	io.ReadCloser
	release     func()
	stopRelease func() bool
}

func (original *originalReadCloser) Close() error {
	if original.stopRelease != nil {
		original.stopRelease()
	}
	err := original.ReadCloser.Close()
	original.release()
	return err
}

func clearBytes(value []byte) {
	for index := range value {
		value[index] = 0
	}
}

func (coordinator *Coordinator) ProcessSelectionActivationBatch(ctx context.Context, lease jobs.Lease, payload SelectionActivationJob) (SelectionActivationBatch, error) {
	return coordinator.repository.ProcessSelectionActivationBatch(ctx, lease, payload)
}
func (coordinator *Coordinator) FailSelectionActivation(ctx context.Context, lease jobs.Lease, failure jobs.Failure) (jobs.Job, error) {
	return coordinator.repository.FailSelectionActivation(ctx, lease, failure)
}
func (coordinator *Coordinator) RecoverSelectionActivations(ctx context.Context, limit int) (int, error) {
	return coordinator.repository.RecoverSelectionActivations(ctx, limit)
}
func (coordinator *Coordinator) CancelSelectionActivation(ctx context.Context, session identity.Session, bindingID, workID, requestID string) (SelectionState, error) {
	return coordinator.repository.cancelSelectionActivation(ctx, session, bindingID, workID, requestID)
}
