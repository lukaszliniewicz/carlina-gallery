package source

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/sourceversion"
)

const (
	maximumDirectoriesPerBatch = 8
	defaultRemoteConcurrency   = 8
	// Local delivery stages one verified descriptor before sending headers. Keep
	// the default deliberately small: the aggregate byte reservation, rather
	// than this count, admits several small originals without admitting several
	// maximum-sized private copies at once.
	defaultLocalOriginalSpoolConcurrency = 2
	batchRemoteBudget                    = 25 * time.Second
	directoryBrowseRemoteBudget          = batchRemoteBudget
	ordinaryFailurePersistenceTimeout    = 5 * time.Second
	// Bulk invalidation atomically updates the complete grant/connector cohort.
	// The 10k hosted diagnostic took 7.1s; a five-second cleanup context rolled
	// back its authority changes. Keep finite headroom without extending remote
	// requests, single-object invalidation, or the caller's work budget.
	bulkFailurePersistenceTimeout = 15 * time.Second
	defaultOriginalMaxBytes       = int64(2 << 30)
	defaultOriginalTimeout        = 10 * time.Minute
	// Raw DAV rows share the discovery ceiling. The picker retains only child
	// collections, under its independent folder count and snapshot byte bounds.
	browseDirectoryCapacityHint     = 1000
	maximumBrowseDAVEntries         = nextcloud.MaxDAVDirectoryEntries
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
	accountID        string
	provider         string
	serverURL        string
	externalSubject  string
	accountLogin     string
	loginName        string
	accountState     string
	originRevisionID string
	verifiedAt       time.Time
	updatedAt        time.Time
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
}

type davReader interface {
	OpenDAVFile(context.Context, string, string, []byte, nextcloud.DAVFileRequest) (nextcloud.DAVFileResponse, error)
}

type davClient interface {
	davLister
	davReader
}

// nextcloudBinding is a short-lived, credential-free authority witness for
// one connector credential.  Source code deliberately receives this rather
// than a process-global DAV client: every remote operation must name the
// immutable origin revision stored with that credential, and every durable
// consequence of remote truth must revalidate the same witness in its writer
// transaction.
type nextcloudBinding interface {
	DAV() davClient
	Publish(context.Context, pgx.Tx) error
}

type nextcloudBinder interface {
	Bind(context.Context, identity.ConnectorCredential) (nextcloudBinding, error)
}

type originGateBinder struct{ gate *nextcloud.OriginGate }

func (binder originGateBinder) Bind(ctx context.Context, credential identity.ConnectorCredential) (nextcloudBinding, error) {
	if binder.gate == nil || credential.Account.OriginRevisionID == "" ||
		credential.Account.Provider != "nextcloud" || credential.Account.ServerURL == "" {
		return nil, nextcloud.ErrOriginUnavailable
	}
	binding, err := binder.gate.BindPinned(ctx, credential.Account.OriginRevisionID)
	if err != nil || binding == nil || binding.Client == nil ||
		binding.Fence.CanonicalOrigin != credential.Account.ServerURL {
		return nil, nextcloud.ErrOriginUnavailable
	}
	return originDAVBinding{binding: binding}, nil
}

type originDAVBinding struct{ binding *nextcloud.OriginBinding }

func (binding originDAVBinding) DAV() davClient { return binding.binding.Client }
func (binding originDAVBinding) Publish(ctx context.Context, tx pgx.Tx) error {
	if binding.binding == nil {
		return nextcloud.ErrOriginUnavailable
	}
	return binding.binding.Publish(ctx, tx)
}

// davMutationClient is intentionally source-private. The browser never sees a
// DAV delete, trash href, file ID or credential; only the source-mutation
// processor may ask Coordinator to spend this capability.
type davMutationClient interface {
	ListDAVDirectory(context.Context, string, string, []byte, string) ([]nextcloud.DAVEntry, error)
	StatDAVObject(context.Context, string, string, []byte, nextcloud.DAVObjectStatRequest) (nextcloud.DAVObjectStat, error)
	DeleteDAVObject(context.Context, string, string, []byte, nextcloud.DAVDeleteRequest) error
	ListDAVTrash(context.Context, string, string, []byte) ([]nextcloud.DAVTrashEntry, error)
	RestoreDAVTrashObject(context.Context, string, string, []byte, nextcloud.DAVTrashEntry) error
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

// CoordinatorOptions independently bounds metadata crawl concurrency and one
// authenticated original stream.
type CoordinatorOptions struct {
	RemoteConcurrency int
	OriginalMaxBytes  int64
	OriginalTimeout   time.Duration
	LocalRoots        *LocalRoots
	// SourceInputAdmission reserves aggregate temporary-source capacity before
	// an original-source descriptor or remote body is opened. It is optional for
	// coordinators that do not run source acquisition workers.
	SourceInputAdmission SourceInputAdmission
	// LocalOriginalSpoolDirectory is a Carlina-managed directory used to
	// verify a local descriptor before the HTTP layer sends response headers.
	LocalOriginalSpoolDirectory string
	// LocalOriginalSpoolConcurrency and LocalOriginalSpoolBytes cap concurrent
	// local staging and all reserved full-spool bytes. Zero values select safe
	// defaults: two concurrent copies and one OriginalMaxBytes aggregate cap.
	LocalOriginalSpoolConcurrency int
	LocalOriginalSpoolBytes       int64
}

// Coordinator combines authorization-pinned persistence with the pinned DAV
// client. A scan batch is deliberately bounded; its durable worklist is safe
// to resume after a timeout or process interruption.
type Coordinator struct {
	repository                  *Repository
	credentials                 credentialLoader
	nextcloud                   nextcloudBinder
	sourceInputAdmission        SourceInputAdmission
	localRoots                  *LocalRoots
	localOriginalSpoolDirectory string
	localOriginalSpools         *localOriginalSpoolGovernor
	slots                       chan struct{}
	originalMaxBytes            int64
	originalTimeout             time.Duration
	browseDirectoryCache        *browseDirectoryCache
	localBrowseDirectoryCache   *localBrowseDirectoryCache
}

func NewCoordinator(repository *Repository, credentials credentialLoader, gate *nextcloud.OriginGate, remoteConcurrency int) (*Coordinator, error) {
	return NewCoordinatorWithOptions(repository, credentials, gate, CoordinatorOptions{RemoteConcurrency: remoteConcurrency})
}

func NewCoordinatorWithOptions(repository *Repository, credentials credentialLoader, gate *nextcloud.OriginGate,
	options CoordinatorOptions) (*Coordinator, error) {
	var binder nextcloudBinder
	if gate != nil {
		binder = originGateBinder{gate: gate}
	}
	return newCoordinatorWithBinder(repository, credentials, binder, options)
}

func newCoordinatorWithBinder(repository *Repository, credentials credentialLoader, binder nextcloudBinder,
	options CoordinatorOptions) (*Coordinator, error) {
	if repository == nil {
		return nil, fmt.Errorf("source coordinator requires a repository")
	}
	if (credentials == nil) != (binder == nil) {
		return nil, fmt.Errorf("source coordinator requires both Nextcloud credential and origin dependencies")
	}
	if options.RemoteConcurrency == 0 {
		options.RemoteConcurrency = defaultRemoteConcurrency
	}
	if options.RemoteConcurrency < 1 || options.RemoteConcurrency > 64 {
		return nil, fmt.Errorf("source remote concurrency must be between 1 and 64")
	}
	if options.OriginalMaxBytes == 0 {
		options.OriginalMaxBytes = defaultOriginalMaxBytes
	}
	if options.OriginalMaxBytes < 1 || options.OriginalMaxBytes > 1<<40 {
		return nil, fmt.Errorf("source original byte limit must be between 1 and %d", int64(1<<40))
	}
	if options.OriginalTimeout == 0 {
		options.OriginalTimeout = defaultOriginalTimeout
	}
	if options.OriginalTimeout < 30*time.Second || options.OriginalTimeout > 24*time.Hour {
		return nil, fmt.Errorf("source original timeout must be between 30s and 24h")
	}
	if options.LocalOriginalSpoolConcurrency == 0 {
		options.LocalOriginalSpoolConcurrency = defaultLocalOriginalSpoolConcurrency
	}
	if options.LocalOriginalSpoolConcurrency < 1 || options.LocalOriginalSpoolConcurrency > 64 {
		return nil, fmt.Errorf("local source spool concurrency must be between 1 and 64")
	}
	if options.LocalOriginalSpoolBytes == 0 {
		options.LocalOriginalSpoolBytes = options.OriginalMaxBytes
	}
	if options.LocalOriginalSpoolBytes < 1 || options.LocalOriginalSpoolBytes > 1<<40 {
		return nil, fmt.Errorf("local source spool byte cap must be between 1 and %d", int64(1<<40))
	}
	if options.LocalRoots != nil && len(options.LocalRoots.roots) > 0 {
		spool := strings.TrimSpace(options.LocalOriginalSpoolDirectory)
		if spool == "" {
			return nil, fmt.Errorf("local source delivery requires a managed spool directory")
		}
		info, err := os.Stat(spool)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("local source delivery spool directory is unavailable")
		}
		options.LocalOriginalSpoolDirectory = spool
	}
	return &Coordinator{
		repository: repository, credentials: credentials, nextcloud: binder, localRoots: options.LocalRoots,
		sourceInputAdmission:        options.SourceInputAdmission,
		localOriginalSpoolDirectory: options.LocalOriginalSpoolDirectory,
		localOriginalSpools:         newLocalOriginalSpoolGovernor(options.LocalOriginalSpoolConcurrency, options.LocalOriginalSpoolBytes),
		slots:                       make(chan struct{}, options.RemoteConcurrency), originalMaxBytes: options.OriginalMaxBytes,
		originalTimeout:      options.OriginalTimeout,
		browseDirectoryCache: newBrowseDirectoryCache(), localBrowseDirectoryCache: newLocalBrowseDirectoryCache(),
	}, nil
}

func (coordinator *Coordinator) ListGrants(ctx context.Context, session identity.Session) ([]Grant, error) {
	return coordinator.repository.listGrants(ctx, session)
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
	// Open and prove the selected descendant through the retained descriptor
	// before database locks are acquired. This deliberately does not enumerate
	// children: typed-path creation remains usable when the bounded picker
	// correctly rejects an oversized directory. A later filesystem change
	// cannot retarget this immutable binding; reconciliation will hide it.
	directoryFingerprint, err := coordinator.localRoots.ValidateDirectory(input.RootID, canonicalPath)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrLocalUnsafe) {
			return CreateBindingResult{}, ErrNotFound
		}
		return CreateBindingResult{}, fmt.Errorf("verify selected local source directory: %w", err)
	}
	input.RootPath = canonicalPath
	input.RootDirectoryFingerprint = directoryFingerprint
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
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return BrowseNextcloudDirectoryResult{}, ErrNotFound
	}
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
		return BrowseNextcloudDirectoryResult{}, ErrRemote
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
		if errors.Is(listErr, context.DeadlineExceeded) || errors.Is(listErr, context.Canceled) {
			return BrowseNextcloudDirectoryResult{}, listErr
		}
		return BrowseNextcloudDirectoryResult{}, fmt.Errorf("%w: browse Nextcloud directory", ErrRemote)
	}

	if len(entries) > maximumBrowseDAVEntries {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseTooLarge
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
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return BrowseNextcloudDirectoryResult{}, ErrDirectoryBrowseCursor
	}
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

// bindNextcloud is the sole source-side entry to a remote connector.  Callers
// first establish their normal session/worker and credential authority, then
// obtain this exact immutable origin pin.  It intentionally reveals no origin
// details on failure.
func (coordinator *Coordinator) bindNextcloud(ctx context.Context, credential identity.ConnectorCredential) (nextcloudBinding, error) {
	if coordinator == nil || coordinator.nextcloud == nil {
		return nil, nextcloud.ErrOriginUnavailable
	}
	binding, err := coordinator.nextcloud.Bind(ctx, credential)
	if err != nil || binding == nil || binding.DAV() == nil {
		return nil, nextcloud.ErrOriginUnavailable
	}
	return binding, nil
}

func browseCredentialBindingFor(credential identity.ConnectorCredential) browseDirectoryCredentialBinding {
	return browseDirectoryCredentialBinding{
		accountID: credential.Account.ID, provider: credential.Account.Provider,
		serverURL: credential.Account.ServerURL, externalSubject: credential.Account.ExternalSubject,
		accountLogin: credential.Account.LoginName, loginName: credential.LoginName,
		accountState: credential.Account.State, verifiedAt: credential.Account.VerifiedAt,
		updatedAt: credential.Account.UpdatedAt, originRevisionID: credential.Account.OriginRevisionID,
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
		len(credential.accountState) + len(credential.originRevisionID))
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
) ([]NextcloudUploadDestination, error) {
	return coordinator.repository.listNextcloudUploadDestinations(ctx, session)
}

// ResolveNextcloudUploadTarget validates one opaque destination and an
// untrusted root-relative browser choice. It deliberately performs no DAV
// mutation: the authenticated transport must still prove that ParentPath
// already exists before it publishes FinalPath.
func (coordinator *Coordinator) ResolveNextcloudUploadTarget(ctx context.Context, session identity.Session,
	input NextcloudUploadTargetInput,
) (NextcloudUploadTarget, error) {
	return coordinator.repository.resolveNextcloudUploadTarget(ctx, session, input)
}

// PublishNextcloudUpload re-resolves the opaque target immediately before
// publication, loads the connector owner's app password inside source, and
// clears it before returning. The caller supplies only staged bytes and an
// opaque transport-owned staging/upload identifier; it cannot select a
// connector, root, username, password, or DAV origin.
func (coordinator *Coordinator) PublishNextcloudUpload(ctx context.Context, session identity.Session,
	target NextcloudUploadTarget, request NextcloudUploadPublishRequest,
) (VerifiedNextcloudUploadObject, error) {
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return VerifiedNextcloudUploadObject{}, ErrNotFound
	}
	current, authority, err := coordinator.repository.resolveNextcloudUploadPublication(ctx, session,
		NextcloudUploadTargetInput{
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
		return VerifiedNextcloudUploadObject{}, ErrRemote
	}
	publisher, ok := binding.DAV().(davUploadPublisher)
	if !ok {
		return VerifiedNextcloudUploadObject{}, ErrNotFound
	}
	publication := OriginPublication{binding: binding}
	published, err := publishNextcloudUpload(ctx, publisher, credential, current, request)
	if err != nil {
		// An ambiguous upload error can still require the upload package to
		// record its closed durable outcome. Preserve the exact origin witness
		// without inventing verified DAV facts.
		return VerifiedNextcloudUploadObject{Publication: publication}, err
	}
	// The upload adapters can prove the final object's DAV facts, but not every
	// Nextcloud server exposes an object checksum. Re-read the exact ETag-pinned
	// final before handing any facts to targeted reconciliation.
	verified, verifyErr := verifyPublishedNextcloudUpload(ctx, binding.DAV(), credential, current, published, request.SHA256)
	verified.Publication = publication
	return verified, verifyErr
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
	target NextcloudUploadTarget, object VerifiedNextcloudUploadObject, requestID string,
) (NextcloudUploadReconcileResult, error) {
	publication := object.Publication
	if !publication.Valid() {
		var err error
		publication, err = coordinator.freshNextcloudUploadPublication(ctx, session, target)
		if err != nil {
			return NextcloudUploadReconcileResult{}, err
		}
	}
	return database.Retry(ctx, func() (NextcloudUploadReconcileResult, error) {
		return coordinator.repository.reconcileUploadedNextcloudObject(ctx, session, target, object, requestID, publication)
	})
}

// freshNextcloudUploadPublication supports only a retry hand-off whose
// process-local upload witness has been lost. It reauthorizes the exact opaque
// destination and binds the credential's immutable origin revision; it never
// discovers an origin by URL or current/default authority.
func (coordinator *Coordinator) freshNextcloudUploadPublication(ctx context.Context, session identity.Session,
	target NextcloudUploadTarget,
) (OriginPublication, error) {
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return OriginPublication{}, ErrNotFound
	}
	current, authority, err := coordinator.repository.resolveNextcloudUploadPublication(ctx, session,
		NextcloudUploadTargetInput{DestinationID: target.DestinationID, RelativeChild: target.RelativeChild, Filename: target.Filename})
	if err != nil {
		return OriginPublication{}, classifyNextcloudUploadReconcileTargetError(err)
	}
	if !sameNextcloudUploadTarget(target, current) {
		return OriginPublication{}, ErrConflict
	}
	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, authority.connectorID)
	defer clearBytes(credential.AppPassword)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return OriginPublication{}, ErrNotFound
		}
		return OriginPublication{}, fmt.Errorf("load retry Nextcloud upload credential: %w", err)
	}
	if !credentialMatchesNextcloudUploadAuthority(credential, authority) {
		return OriginPublication{}, ErrConflict
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return OriginPublication{}, ErrRemote
	}
	return OriginPublication{binding: binding}, nil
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

// ScheduleReconciliations durably enqueues a bounded set of due grants. The
// database fences multiple scheduler processes with row locks and per-grant
// generations.
func (coordinator *Coordinator) ScheduleReconciliations(ctx context.Context, interval time.Duration,
	limit int) (ReconcileScheduleResult, error) {
	return coordinator.repository.scheduleReconciliations(ctx, interval, limit)
}

func (coordinator *Coordinator) CreateGrant(ctx context.Context, session identity.Session, input CreateGrantInput,
	requestID string) (CreateGrantResult, error) {
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return CreateGrantResult{}, ErrNotFound
	}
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

func (coordinator *Coordinator) ActivateSelectionPolicy(ctx context.Context, session identity.Session,
	grantID, policyID, requestID string,
) (SelectionActivationResult, error) {
	return coordinator.repository.activateSelectionPolicy(ctx, session, grantID, policyID, requestID)
}

func (coordinator *Coordinator) ListObjects(ctx context.Context, session identity.Session, grantID string,
	limit int) ([]Object, error) {
	if limit == 0 {
		limit = 100
	}
	kind, _, _, err := coordinator.repository.bindingProvider(ctx, grantID)
	if err != nil {
		return nil, err
	}
	if kind == "local_readonly" {
		return coordinator.repository.listLocalObjects(ctx, session, grantID, limit)
	}
	if kind != "nextcloud_dav" {
		return nil, ErrNotFound
	}
	return coordinator.repository.listObjects(ctx, session, grantID, limit)
}

func (coordinator *Coordinator) RequestMaterialization(ctx context.Context, session identity.Session, grantID,
	objectID, requestID string) (MaterializationResult, error) {
	kind, _, _, err := coordinator.repository.bindingProvider(ctx, grantID)
	if err != nil {
		return MaterializationResult{}, err
	}
	if kind == "nextcloud_dav" && (coordinator.credentials == nil || coordinator.nextcloud == nil) {
		return MaterializationResult{}, ErrNotFound
	}
	if kind == "local_readonly" && coordinator.localRoots == nil {
		return MaterializationResult{}, ErrNotFound
	}
	if kind != "nextcloud_dav" && kind != "local_readonly" {
		return MaterializationResult{}, ErrNotFound
	}
	return coordinator.repository.requestMaterialization(ctx, session, grantID, objectID, requestID)
}

func (coordinator *Coordinator) StartPreparation(ctx context.Context, session identity.Session, bindingID string,
	input StartPreparationInput, requestID string,
) (PreparationResult, error) {
	kind, _, _, err := coordinator.repository.bindingProvider(ctx, bindingID)
	if err != nil {
		return PreparationResult{}, err
	}
	if (kind == "nextcloud_dav" && (coordinator.credentials == nil || coordinator.nextcloud == nil)) ||
		(kind == "local_readonly" && coordinator.localRoots == nil) {
		return PreparationResult{}, ErrNotFound
	}
	if kind != "nextcloud_dav" && kind != "local_readonly" {
		return PreparationResult{}, ErrNotFound
	}
	return coordinator.repository.startPreparation(ctx, session, bindingID, input, requestID)
}

func (coordinator *Coordinator) GetPreparation(ctx context.Context, session identity.Session, bindingID,
	preparationID string,
) (Preparation, error) {
	return coordinator.repository.getPreparation(ctx, session, bindingID, preparationID)
}

func (coordinator *Coordinator) GetPreparationStages(ctx context.Context, session identity.Session, bindingID,
	preparationID string,
) (PreparationStages, error) {
	return coordinator.repository.getPreparationStages(ctx, session, bindingID, preparationID)
}

func (coordinator *Coordinator) GetIntakeActivity(ctx context.Context, session identity.Session) (IntakeActivity, error) {
	return coordinator.repository.getIntakeActivity(ctx, session)
}

func (coordinator *Coordinator) GetLatestPreparation(ctx context.Context, session identity.Session,
	bindingID string,
) (Preparation, error) {
	return coordinator.repository.getLatestPreparation(ctx, session, bindingID)
}

func (coordinator *Coordinator) CancelPreparation(ctx context.Context, session identity.Session, bindingID,
	preparationID, requestID string,
) (Preparation, error) {
	return coordinator.repository.cancelPreparation(ctx, session, bindingID, preparationID, requestID)
}

func (coordinator *Coordinator) RetryPreparation(ctx context.Context, session identity.Session, bindingID,
	preparationID, requestID string,
) (Preparation, error) {
	return coordinator.repository.retryPreparation(ctx, session, bindingID, preparationID, requestID)
}

// ProcessPreparationBatch is worker-only. The repository owns the job lease,
// snapshot rechecks, materialization requests, continuation enqueue, and
// completion atomically so an old retry cannot advance a newer frontier.
func (coordinator *Coordinator) ProcessPreparationBatch(ctx context.Context, lease jobs.Lease,
	payload PreparationJob,
) (PreparationBatch, error) {
	return coordinator.repository.processPreparationBatch(ctx, lease, payload, defaultPreparationBatchSize)
}

func (coordinator *Coordinator) FailPreparation(ctx context.Context, lease jobs.Lease,
	failure jobs.Failure,
) (jobs.Job, error) {
	return coordinator.repository.failPreparation(ctx, lease, failure)
}

// RecoverPreparationStageProjections recovers bounded stage projection work
// under the same repository authority and lease fences as preparation.
func (coordinator *Coordinator) RecoverPreparationStageProjections(ctx context.Context, limit int) (int, error) {
	return coordinator.repository.RecoverPreparationStageProjections(ctx, limit)
}

func (coordinator *Coordinator) ProcessPreparationStageProjectionBatch(ctx context.Context, lease jobs.Lease,
	payload PreparationStageProjectionJob,
) (string, error) {
	return coordinator.repository.ProcessPreparationStageProjectionBatch(ctx, lease, payload)
}

func (coordinator *Coordinator) FailPreparationStageProjection(ctx context.Context, lease jobs.Lease,
	failure jobs.Failure,
) (jobs.Job, error) {
	return coordinator.repository.FailPreparationStageProjection(ctx, lease, failure)
}

func (coordinator *Coordinator) ListMaterializations(ctx context.Context, session identity.Session, grantID,
	objectID string, limit int) ([]Materialization, error) {
	if limit == 0 {
		limit = 20
	}
	kind, _, _, err := coordinator.repository.bindingProvider(ctx, grantID)
	if err != nil {
		return nil, err
	}
	if kind == "local_readonly" {
		return coordinator.repository.listLocalMaterializations(ctx, session, grantID, objectID, limit)
	}
	if kind != "nextcloud_dav" {
		return nil, ErrNotFound
	}
	return coordinator.repository.listMaterializations(ctx, session, grantID, objectID, limit)
}

func (coordinator *Coordinator) OpenOriginal(ctx context.Context, session identity.Session, grantID,
	objectID string, input OriginalRequest) (Original, error) {
	if input.Method != http.MethodGet && input.Method != http.MethodHead {
		return Original{}, ErrInvalidInput
	}
	kind, _, _, err := coordinator.repository.bindingProvider(ctx, grantID)
	if err != nil {
		return Original{}, err
	}
	if kind == "local_readonly" {
		return coordinator.openLocalOriginal(ctx, session, grantID, objectID, input)
	}
	if kind != "nextcloud_dav" {
		return Original{}, ErrNotFound
	}
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return Original{}, ErrNotFound
	}
	target, err := coordinator.repository.resolveOriginal(ctx, session, grantID, objectID)
	if err != nil {
		return Original{}, err
	}
	if target.Bytes < 1 || strings.TrimSpace(target.ETag) == "" || !imageformat.IsCanonicalMediaType(target.MediaType) {
		return Original{}, ErrConflict
	}
	if target.Bytes > coordinator.originalMaxBytes {
		return Original{}, ErrTooLarge
	}
	normalizedRange, err := normalizeByteRange(input.Range, target.Bytes)
	if err != nil {
		return Original{}, err
	}
	input.IfRange = strings.TrimSpace(input.IfRange)
	if len(input.IfRange) > 1024 || strings.ContainsAny(input.IfRange, "\r\n") {
		return Original{}, ErrInvalidInput
	}
	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, target.ConnectorID)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return Original{}, ErrNotFound
		}
		return Original{}, fmt.Errorf("load original connector credential: %w", err)
	}
	defer clearBytes(credential.AppPassword)
	if credential.Account.ID != target.ConnectorID || credential.Account.ExternalSubject != target.CanonicalUserID ||
		credential.Account.State != "active" {
		return Original{}, ErrNotFound
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return Original{}, ErrRemote
	}
	target.ConnectorUpdatedAt = credential.Account.UpdatedAt.UTC()

	remoteContext, cancelRemote := context.WithTimeout(ctx, coordinator.originalTimeout)
	if err := coordinator.acquireRemote(remoteContext); err != nil {
		cancelRemote()
		return Original{}, err
	}
	reader := davBindingReader{client: binding.DAV(), user: target.CanonicalUserID,
		login: credential.Account.LoginName, password: credential.AppPassword}
	response, err := reader.Open(remoteContext, pinnedReadRequest{Method: input.Method, Path: target.Path,
		ExpectedETag: target.ETag, ExpectedBytes: target.Bytes, Range: normalizedRange, IfRange: input.IfRange})
	if err != nil {
		coordinator.releaseRemote()
		cancelRemote()
		switch {
		case errors.Is(err, nextcloud.ErrUnauthorized):
			if persistErr := coordinator.persistOriginalInvalidation(target, true, binding); persistErr != nil {
				return Original{}, persistErr
			}
			return Original{}, ErrNotFound
		case errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, nextcloud.ErrDAVNotFound):
			if persistErr := coordinator.persistOriginalGrantInvalidation(target, binding); persistErr != nil {
				return Original{}, persistErr
			}
			return Original{}, ErrNotFound
		case errors.Is(err, nextcloud.ErrDAVPrecondition):
			if persistErr := coordinator.persistOriginalInvalidation(target, false, binding); persistErr != nil {
				return Original{}, persistErr
			}
			return Original{}, ErrChanged
		case errors.Is(err, nextcloud.ErrDAVRange):
			return Original{}, RangeError{Size: target.Bytes}
		case errors.Is(err, context.DeadlineExceeded):
			return Original{}, context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			return Original{}, context.Canceled
		default:
			return Original{}, fmt.Errorf("%w: Nextcloud original request failed", ErrRemote)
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

// OpenMaterialization revalidates a fenced source.materialize job and opens
// its exact source version. It is intentionally unavailable through the HTTP
// Service interface and never accepts a browser-selected path or connector.
func (coordinator *Coordinator) OpenMaterialization(ctx context.Context, lease jobs.Lease,
	materializationID string) (MaterializationOriginal, error) {
	kind, err := coordinator.repository.materializationProvider(ctx, materializationID)
	if err != nil {
		return MaterializationOriginal{}, err
	}
	if kind == "local_readonly" {
		return coordinator.openLocalMaterialization(ctx, lease, materializationID)
	}
	if kind != "nextcloud_dav" {
		return MaterializationOriginal{}, ErrNotFound
	}
	target, err := coordinator.repository.loadMaterializationTarget(ctx, lease, materializationID)
	if err != nil {
		return MaterializationOriginal{}, err
	}
	if coordinator.sourceInputAdmission != nil {
		if err := coordinator.sourceInputAdmission.Admit(ctx, lease, target.BackendKey, target.Bytes); err != nil {
			return MaterializationOriginal{}, err
		}
	}
	return coordinator.openDAVMaterializationTarget(ctx, target)
}

// openDAVMaterializationTarget owns the connector credential, origin gate,
// bounded DAV request, response checks, invalidation behavior, and body-close
// lifecycle for an already-authorized private materialization target.
func (coordinator *Coordinator) openDAVMaterializationTarget(ctx context.Context,
	target materializationTarget,
) (MaterializationOriginal, error) {
	if coordinator.credentials == nil || coordinator.nextcloud == nil {
		return MaterializationOriginal{}, ErrNotFound
	}
	if target.Bytes > coordinator.originalMaxBytes {
		return MaterializationOriginal{}, ErrTooLarge
	}
	if target.Bytes < 1 || !validMaterializationETag(target.ETag) || !materializableMediaType(target.MediaType) {
		return MaterializationOriginal{}, ErrConflict
	}
	credential, err := coordinator.credentials.LoadNextcloudCredentialForWorker(ctx, target.ConnectorID)
	if err != nil {
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return MaterializationOriginal{}, ErrNotFound
		}
		return MaterializationOriginal{}, fmt.Errorf("load source worker connector credential: %w", err)
	}
	defer clearBytes(credential.AppPassword)
	if credential.Account.ID != target.ConnectorID || credential.Account.ExternalSubject != target.CanonicalUserID ||
		credential.Account.State != "active" {
		return MaterializationOriginal{}, ErrNotFound
	}
	if !credential.Account.UpdatedAt.Equal(target.ConnectorUpdated) {
		return MaterializationOriginal{}, fmt.Errorf("%w: connector changed while acquiring materialization", ErrRemote)
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return MaterializationOriginal{}, ErrRemote
	}

	remoteContext, cancelRemote := context.WithTimeout(ctx, coordinator.originalTimeout)
	if err := coordinator.acquireRemote(remoteContext); err != nil {
		cancelRemote()
		return MaterializationOriginal{}, err
	}
	reader := davBindingReader{client: binding.DAV(), user: target.CanonicalUserID,
		login: credential.Account.LoginName, password: credential.AppPassword}
	response, err := reader.Open(remoteContext, pinnedReadRequest{Method: http.MethodGet, Path: target.Path,
		ExpectedETag: target.ETag, ExpectedBytes: target.Bytes})
	if err != nil {
		coordinator.releaseRemote()
		cancelRemote()
		invalidationTarget := originalTarget{
			ObjectID: target.SourceObjectID, GrantID: target.GrantID, GrantRevision: target.GrantRevision, ConnectorID: target.ConnectorID,
			ConnectorUpdatedAt: credential.Account.UpdatedAt, Path: target.Path, ETag: target.ETag, Bytes: target.Bytes,
		}
		switch {
		case errors.Is(err, nextcloud.ErrUnauthorized):
			if persistErr := coordinator.persistOriginalInvalidation(invalidationTarget, true, binding); persistErr != nil {
				return MaterializationOriginal{}, persistErr
			}
			return MaterializationOriginal{}, ErrNotFound
		case errors.Is(err, nextcloud.ErrDAVForbidden), errors.Is(err, nextcloud.ErrDAVNotFound):
			if persistErr := coordinator.persistOriginalGrantInvalidation(invalidationTarget, binding); persistErr != nil {
				return MaterializationOriginal{}, persistErr
			}
			return MaterializationOriginal{}, ErrNotFound
		case errors.Is(err, nextcloud.ErrDAVPrecondition):
			if persistErr := coordinator.persistOriginalInvalidation(invalidationTarget, false, binding); persistErr != nil {
				return MaterializationOriginal{}, persistErr
			}
			return MaterializationOriginal{}, ErrChanged
		case errors.Is(err, context.DeadlineExceeded):
			return MaterializationOriginal{}, context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			return MaterializationOriginal{}, context.Canceled
		default:
			return MaterializationOriginal{}, fmt.Errorf("%w: Nextcloud materialization request failed", ErrRemote)
		}
	}
	if response.StatusCode != http.StatusOK || response.ContentLength != target.Bytes ||
		response.TotalLength != target.Bytes || response.ContentRange != "" || response.Body == nil {
		if response.Body != nil {
			_ = response.Body.Close()
		}
		coordinator.releaseRemote()
		cancelRemote()
		return MaterializationOriginal{}, fmt.Errorf("%w: Nextcloud materialization response is invalid", ErrRemote)
	}
	sourceModifiedAt, err := revalidateDAVMaterializationModifiedAt(target.ModifiedAt, response.ModifiedAt)
	if err != nil {
		_ = response.Body.Close()
		coordinator.releaseRemote()
		cancelRemote()
		return MaterializationOriginal{}, err
	}
	release := newOriginalRelease(cancelRemote, coordinator.releaseRemote)
	stopRelease := context.AfterFunc(remoteContext, release)
	body := &originalReadCloser{ReadCloser: response.Body, release: release, stopRelease: stopRelease}
	return MaterializationOriginal{
		MaterializationID: target.MaterializationID, SourceObjectID: target.SourceObjectID,
		AssetID: target.AssetID, LibraryID: target.LibraryID, BackendKey: target.BackendKey,
		Name: target.Name, MediaType: target.MediaType, ETag: target.ETag, Bytes: target.Bytes,
		SourceModifiedAt: sourceModifiedAt, Publication: OriginPublication{binding: binding}, Body: body,
	}, nil
}

// revalidateDAVMaterializationModifiedAt admits a DAV response only when its
// nullable Last-Modified witness is exactly the source-object witness frozen
// by the materialization target. A response header never replaces that target
// value: it validates the target before the stream reaches the cache worker.
func revalidateDAVMaterializationModifiedAt(target, response *time.Time) (*time.Time, error) {
	if !sourceversion.EqualModifiedAt(target, response) {
		return nil, ErrChanged
	}
	return sourceversion.NormalizeModifiedAt(target), nil
}

func (coordinator *Coordinator) FailMaterialization(ctx context.Context, lease jobs.Lease,
	failure jobs.Failure) (jobs.Job, error) {
	return coordinator.repository.failMaterialization(ctx, lease, failure)
}

func (coordinator *Coordinator) ReconcileBatch(ctx context.Context, session identity.Session, grantID,
	requestID string) (Scan, error) {
	kind, _, _, err := coordinator.repository.bindingProvider(ctx, grantID)
	if err != nil {
		return Scan{}, err
	}
	if kind == "local_readonly" {
		return coordinator.reconcileLocalBatch(ctx, session, grantID, requestID, jobs.Lease{}, ScheduledReconcile{})
	}
	if kind != "nextcloud_dav" || coordinator.credentials == nil || coordinator.nextcloud == nil {
		return Scan{}, ErrNotFound
	}
	step, err := coordinator.repository.acquireStep(ctx, session, grantID, requestID)
	if err != nil {
		return Scan{}, err
	}
	credential, err := coordinator.credentials.LoadNextcloudCredential(ctx, session, step.ConnectorID)
	if err != nil {
		if persistErr := coordinator.persistFailure(step, stepFailure{Code: "connector_credential_unavailable"}, nil); persistErr != nil {
			return Scan{}, persistErr
		}
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return Scan{}, ErrForbidden
		}
		return Scan{}, fmt.Errorf("load source connector credential: %w", err)
	}
	defer clearBytes(credential.AppPassword)
	if credential.Account.ID != step.ConnectorID || credential.Account.ExternalSubject != step.CanonicalUserID ||
		credential.Account.State != "active" {
		if persistErr := coordinator.persistFailure(step, stepFailure{Code: "connector_identity_mismatch", Terminal: true, InvalidateGrant: true}, nil); persistErr != nil {
			return Scan{}, persistErr
		}
		return Scan{}, ErrConflict
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return Scan{}, ErrRemote
	}
	if !step.ConnectorUpdatedAt.Equal(credential.Account.UpdatedAt) {
		if persistErr := coordinator.persistFailure(step, stepFailure{Code: "connector_credential_changed", Terminal: true}, binding); persistErr != nil {
			return Scan{}, persistErr
		}
		return Scan{}, ErrConflict
	}
	return coordinator.reconcileBatch(ctx, step, credential, binding)
}

// ReconcileScheduledBatch resumes the scan owned by one fenced
// source.reconcile job. It needs no browser session, but rechecks the source
// owner's current user, connector, credential, grant, membership, job lease,
// revision, and schedule generation before any DAV request.
func (coordinator *Coordinator) ReconcileScheduledBatch(ctx context.Context, lease jobs.Lease,
	target ScheduledReconcile) (Scan, error) {
	if strings.TrimSpace(target.SourceBindingID) != "" {
		kind, _, _, err := coordinator.repository.bindingProvider(ctx, target.SourceBindingID)
		if err != nil {
			return Scan{}, err
		}
		if kind == "local_readonly" {
			return coordinator.reconcileLocalBatch(ctx, identity.Session{}, target.SourceBindingID,
				"source-reconcile:"+lease.JobID, lease, target)
		}
		if kind != "nextcloud_dav" || coordinator.credentials == nil || coordinator.nextcloud == nil {
			return Scan{}, ErrNotFound
		}
		target, err = coordinator.repository.resolveDAVScheduledTarget(ctx, target)
		if err != nil {
			return Scan{}, err
		}
	}
	step, err := coordinator.repository.acquireScheduledStep(ctx, lease, target)
	if err != nil {
		return Scan{}, err
	}
	if step.CompletedScan != nil {
		return *step.CompletedScan, nil
	}
	credential, err := coordinator.credentials.LoadNextcloudCredentialForWorker(ctx, step.ConnectorID)
	if err != nil {
		if persistErr := coordinator.persistFailure(step, stepFailure{Code: "connector_credential_unavailable"}, nil); persistErr != nil {
			return Scan{}, persistErr
		}
		if errors.Is(err, identity.ErrForbidden) || errors.Is(err, identity.ErrUnauthenticated) {
			return Scan{}, ErrNotFound
		}
		return Scan{}, fmt.Errorf("load scheduled source connector credential: %w", err)
	}
	defer clearBytes(credential.AppPassword)
	if credential.Account.ID != step.ConnectorID || credential.Account.ExternalSubject != step.CanonicalUserID ||
		credential.Account.State != "active" {
		if persistErr := coordinator.persistFailure(step, stepFailure{
			Code: "connector_identity_mismatch", Terminal: true, InvalidateGrant: true,
		}, nil); persistErr != nil {
			return Scan{}, persistErr
		}
		return Scan{}, ErrConflict
	}
	binding, err := coordinator.bindNextcloud(ctx, credential)
	if err != nil {
		return Scan{}, ErrRemote
	}
	if !step.ConnectorUpdatedAt.Equal(credential.Account.UpdatedAt) {
		if persistErr := coordinator.persistFailure(step, stepFailure{Code: "connector_credential_changed", Terminal: true}, binding); persistErr != nil {
			return Scan{}, persistErr
		}
		return Scan{}, ErrConflict
	}
	return coordinator.reconcileBatch(ctx, step, credential, binding)
}

func (coordinator *Coordinator) reconcileLocalBatch(ctx context.Context, session identity.Session, bindingID,
	requestID string, lease jobs.Lease, target ScheduledReconcile,
) (Scan, error) {
	if coordinator.localRoots == nil {
		return Scan{}, ErrNotFound
	}
	scheduled := strings.TrimSpace(target.SourceBindingID) != ""
	var result Scan
	for index := 0; index < maximumDirectoriesPerBatch; index++ {
		if err := ctx.Err(); err != nil {
			return Scan{}, err
		}
		var step localScanStep
		var err error
		if scheduled {
			step, err = coordinator.repository.acquireScheduledLocalStep(ctx, lease, target)
		} else {
			step, err = coordinator.repository.acquireLocalStep(ctx, session, bindingID, requestID)
		}
		if err != nil {
			return Scan{}, err
		}
		if step.CompletedScan != nil {
			return *step.CompletedScan, nil
		}
		root, ok := coordinator.localRoots.Root(step.RootID)
		if !ok || root.Fingerprint != step.RootFingerprint {
			if persistErr := coordinator.repository.failLocalScan(ctx, step, "local_root_unavailable"); persistErr != nil {
				return Scan{}, persistErr
			}
			return Scan{}, ErrNotFound
		}
		reader := localBindingReader{roots: coordinator.localRoots, rootID: step.RootID,
			selectedPath: step.LocalRootPath, selectedDirectoryFingerprint: step.RootDirectoryFingerprint}
		entries, _, err := reader.List(ctx, step.Directory)
		if err != nil {
			code, terminal := "local_listing_unavailable", false
			switch {
			case errors.Is(err, errLocalSelectedDirectory):
				code, terminal = "local_selected_directory_unavailable", true
			case errors.Is(err, ErrNotFound):
				code, terminal = "local_listing_not_found", true
			case errors.Is(err, ErrLocalDiscoveryBudget):
				code, terminal = "local_listing_hash_budget_exceeded", true
			case errors.Is(err, ErrLocalPath), errors.Is(err, ErrLocalUnsafe), errors.Is(err, ErrTooLarge):
				code, terminal = "local_listing_invalid", true
			}
			if terminal {
				if persistErr := coordinator.repository.failLocalScan(ctx, step, code); persistErr != nil {
					return Scan{}, persistErr
				}
				// A missing or identity-mismatched selected directory is one
				// redacted unavailable-source outcome to a manual caller. The
				// durable fence above has already hidden and cancelled it.
				if errors.Is(err, ErrNotFound) || errors.Is(err, errLocalSelectedDirectory) {
					return Scan{}, ErrNotFound
				}
				return Scan{}, ErrConflict
			}
			return Scan{}, err
		}
		result, err = coordinator.repository.applyLocalStep(ctx, step, entries, coordinator.originalMaxBytes)
		if err != nil {
			if errors.Is(err, ErrLocalPath) || errors.Is(err, ErrLocalUnsafe) || errors.Is(err, ErrTooLarge) ||
				errors.Is(err, ErrChanged) {
				if persistErr := coordinator.repository.failLocalScan(ctx, step, "local_listing_invalid"); persistErr != nil {
					return Scan{}, persistErr
				}
				return Scan{}, ErrConflict
			}
			return Scan{}, err
		}
		if result.State == "completed" {
			return result, nil
		}
	}
	return result, nil
}

func (coordinator *Coordinator) reconcileBatch(ctx context.Context, step scanStep,
	credential identity.ConnectorCredential, binding nextcloudBinding) (Scan, error) {
	remoteContext, cancelRemote := context.WithTimeout(ctx, batchRemoteBudget)
	defer cancelRemote()
	var result Scan
	var err error
	for directoryIndex := 0; directoryIndex < maximumDirectoriesPerBatch; directoryIndex++ {
		if err := coordinator.acquireRemote(remoteContext); err != nil {
			if persistErr := coordinator.persistFailure(step, stepFailure{Code: "dav_request_interrupted"}, binding); persistErr != nil {
				return Scan{}, persistErr
			}
			if result.ID != "" {
				return result, nil
			}
			return Scan{}, err
		}
		var discovered []discoveredObject
		var ignored int
		var listErr error
		func() {
			defer coordinator.releaseRemote()
			reader := davBindingReader{client: binding.DAV(), user: step.CanonicalUserID,
				login: credential.LoginName, password: credential.AppPassword}
			discovered, ignored, listErr = reader.List(remoteContext, step.Directory)
		}()
		if listErr != nil {
			if errors.Is(listErr, ErrRemote) {
				if persistErr := coordinator.persistFailure(step, stepFailure{Code: "dav_listing_invalid", Terminal: true}, binding); persistErr != nil {
					return Scan{}, persistErr
				}
				return Scan{}, listErr
			}
			failure := classifyDAVFailure(listErr)
			if persistErr := coordinator.persistFailure(step, failure, binding); persistErr != nil {
				return Scan{}, persistErr
			}
			if errors.Is(listErr, context.Canceled) || errors.Is(listErr, context.DeadlineExceeded) {
				if result.ID != "" {
					return result, nil
				}
				return Scan{}, listErr
			}
			return Scan{}, fmt.Errorf("%w: list Nextcloud directory: %w", ErrRemote, listErr)
		}
		result, err = coordinator.repository.applyStep(ctx, step, discovered, ignored, binding)
		if err != nil {
			return Scan{}, err
		}
		if result.State == "completed" {
			return result, nil
		}
		if directoryIndex == maximumDirectoriesPerBatch-1 {
			break
		}
		if deadline, ok := remoteContext.Deadline(); ok && time.Until(deadline) < time.Second {
			return result, nil
		}
		step, err = coordinator.reacquireStep(ctx, step)
		if err != nil {
			return Scan{}, err
		}
		if step.CompletedScan != nil {
			return *step.CompletedScan, nil
		}
		if !step.ConnectorUpdatedAt.Equal(credential.Account.UpdatedAt) {
			if persistErr := coordinator.persistFailure(step, stepFailure{Code: "connector_credential_changed", Terminal: true}, binding); persistErr != nil {
				return Scan{}, persistErr
			}
			return Scan{}, ErrConflict
		}
		if step.ConnectorID != credential.Account.ID || step.CanonicalUserID != credential.Account.ExternalSubject {
			if persistErr := coordinator.persistFailure(step, stepFailure{Code: "connector_identity_changed", Terminal: true, InvalidateGrant: true}, binding); persistErr != nil {
				return Scan{}, persistErr
			}
			return Scan{}, ErrConflict
		}
	}
	return result, nil
}

func (coordinator *Coordinator) reacquireStep(ctx context.Context, prior scanStep) (scanStep, error) {
	if prior.Scheduled {
		return coordinator.repository.acquireScheduledStep(ctx, jobs.Lease{
			JobID: prior.ScheduledJobID, WorkerID: prior.ScheduledWorker, Token: prior.ScheduledLease,
		}, ScheduledReconcile{
			GrantID: prior.GrantID, GrantRevision: prior.GrantRevision, Generation: prior.Generation,
			IntervalSeconds: int64(prior.Interval / time.Second),
		})
	}
	return coordinator.repository.acquireStep(ctx, identity.Session{
		ID: prior.ActorSessionID, User: identity.User{ID: prior.ActorUserID},
	}, prior.GrantID, prior.RequestID)
}

func (coordinator *Coordinator) persistFailure(step scanStep, failure stepFailure, binding nextcloudBinding) error {
	timeout := ordinaryFailurePersistenceTimeout
	if failure.InvalidateGrant || failure.ReauthorizeConnector {
		timeout = bulkFailurePersistenceTimeout
	}
	cleanupContext, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := coordinator.repository.recordStepFailure(cleanupContext, step, failure, binding); err != nil {
		return fmt.Errorf("record source scan failure: %w", err)
	}
	return nil
}

func (coordinator *Coordinator) persistOriginalInvalidation(target originalTarget, connectorUnauthorized bool, binding nextcloudBinding) error {
	timeout := ordinaryFailurePersistenceTimeout
	if connectorUnauthorized {
		timeout = bulkFailurePersistenceTimeout
	}
	cleanupContext, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := coordinator.repository.invalidateOriginal(cleanupContext, target, connectorUnauthorized, binding); err != nil {
		return fmt.Errorf("invalidate source original: %w", err)
	}
	return nil
}

func (coordinator *Coordinator) persistOriginalGrantInvalidation(target originalTarget, binding nextcloudBinding) error {
	cleanupContext, cancel := context.WithTimeout(context.Background(), bulkFailurePersistenceTimeout)
	defer cancel()
	if err := coordinator.repository.invalidateOriginalGrant(cleanupContext, target, binding); err != nil {
		return fmt.Errorf("deny original source grant: %w", err)
	}
	return nil
}

func classifyDAVFailure(err error) stepFailure {
	switch {
	case errors.Is(err, nextcloud.ErrUnauthorized):
		return stepFailure{Code: "connector_unauthorized", Terminal: true, InvalidateGrant: true, ReauthorizeConnector: true}
	case errors.Is(err, nextcloud.ErrDAVForbidden):
		return stepFailure{Code: "source_access_forbidden", Terminal: true, InvalidateGrant: true}
	case errors.Is(err, nextcloud.ErrDAVNotFound):
		return stepFailure{Code: "source_root_not_found", Terminal: true, InvalidateGrant: true}
	case errors.Is(err, nextcloud.ErrInvalidResponse), errors.Is(err, nextcloud.ErrUnexpectedServer):
		return stepFailure{Code: "dav_response_invalid", Terminal: true}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return stepFailure{Code: "dav_request_interrupted"}
	default:
		return stepFailure{Code: "dav_remote_unavailable"}
	}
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

func convertDAVEntries(entries []nextcloud.DAVEntry) ([]discoveredObject, int, error) {
	if len(entries) == 0 || len(entries) > nextcloud.MaxDAVDirectoryEntries {
		return nil, 0, fmt.Errorf("%w: DAV listing is empty or too large", ErrRemote)
	}
	discovered := make([]discoveredObject, 0, len(entries))
	ignored := 0
	for _, entry := range entries {
		mediaType := ""
		if !entry.IsCollection {
			descriptor, err := imageformat.Resolve(entry.Name, entry.MediaType)
			if err != nil {
				ignored++
				continue
			}
			mediaType = descriptor.MIME
		}
		externalID := strings.TrimSpace(entry.FileID)
		identityKind := "fileid"
		if externalID == "" {
			externalID = entry.Path
			identityKind = "path"
		}
		externalID = identityKind + ":" + externalID
		if len(externalID) > 1024 {
			return nil, 0, fmt.Errorf("%w: DAV external identity is too long", ErrRemote)
		}
		discovered = append(discovered, discoveredObject{
			ExternalID: externalID, IdentityKind: identityKind, Path: entry.Path, Name: entry.Name,
			IsCollection: entry.IsCollection, MediaType: mediaType, ETag: entry.ETag,
			ContentLength: entry.ContentLength, ModifiedAt: entry.ModifiedAt, Permissions: entry.Permissions,
			OwnerID: entry.OwnerID, MountType: entry.MountType, Encrypted: entry.Encrypted,
		})
	}
	if len(discovered) == 0 {
		return nil, ignored, fmt.Errorf("%w: DAV listing omitted the requested directory", ErrRemote)
	}
	return discovered, ignored, nil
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
