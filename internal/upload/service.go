package upload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/catalog"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/imageformat"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
	"golang.org/x/text/unicode/norm"
)

const (
	maximumFilenameRunes = 255
	maximumRequestID     = 128
	maximumIdempotency   = 512
	intentAdvisorySeed   = int64(0x4361726c55706c)
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type managedIngestor interface {
	BackendKey() string
	Ingest(context.Context, catalog.UploadRequest, io.Reader) (catalog.IngestResult, error)
}

// Repository persists browser intake state around the existing catalog
// managed-ingest boundary. The latter retains sole ownership of object-store
// publication and the atomically-created inspection job.
type Repository struct {
	pool           *pgxpool.Pool
	ingestor       managedIngestor
	storeKey       string
	nextcloud      source.NextcloudUploadAuthority
	folders        source.FolderUploads
	spool          *Spool
	chunkThreshold int64
	now            func() time.Time
}

// Options adds the restart-safe Nextcloud path without broadening the managed
// ingestor or exposing provider credentials to this package.
type Options struct {
	Nextcloud source.NextcloudUploadAuthority
	// Folders is nil if photos cannot be uploaded into folders on this server.
	Folders        source.FolderUploads
	Spool          *Spool
	ChunkThreshold int64
}

// NewWithOptions constructs the complete managed/Nextcloud browser intake.
func NewWithOptions(pool *pgxpool.Pool, ingestor managedIngestor, options Options) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("upload repository requires a database pool")
	}
	if ingestor == nil {
		return nil, fmt.Errorf("upload repository requires a managed ingestor")
	}
	storeKey := strings.TrimSpace(ingestor.BackendKey())
	if storeKey == "" {
		return nil, fmt.Errorf("upload repository requires a managed store key")
	}
	if (options.Nextcloud == nil) != (options.Spool == nil) {
		return nil, fmt.Errorf("upload repository requires both Nextcloud authority and spool")
	}
	if options.Nextcloud != nil && (options.ChunkThreshold < 5<<20 || options.ChunkThreshold > 1<<40) {
		return nil, fmt.Errorf("upload repository chunk threshold must be between 5 MiB and 1 TiB")
	}
	return &Repository{
		pool: pool, ingestor: ingestor, storeKey: storeKey, nextcloud: options.Nextcloud, folders: options.Folders,
		spool:          options.Spool,
		chunkThreshold: options.ChunkThreshold, now: time.Now,
	}, nil
}

// ListDestinations returns only destinations the current session can write.
func (repository *Repository) ListDestinations(ctx context.Context, session identity.Session) ([]Destination, error) {
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin upload destination listing: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireCurrentSession(ctx, transaction, session, false); err != nil {
		return nil, err
	}

	destinations := make([]Destination, 0)
	managedRows, err := transaction.Query(ctx, `
		SELECT library.library_id::text, library.name
		FROM carlina.libraries AS library
		JOIN carlina.stores AS store ON store.store_id = library.original_store_id
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = library.library_id
		WHERE membership.user_id = $1::uuid AND membership.state = 'active'
		  AND membership.role IN ('owner', 'manager', 'contributor')
		  AND store.kind = 'local' AND store.state = 'active' AND store.backend_key = $2
		ORDER BY library.name, library.library_id`, session.User.ID, repository.storeKey)
	if err != nil {
		return nil, fmt.Errorf("list managed upload destinations: %w", err)
	}
	for managedRows.Next() {
		var libraryID, libraryName string
		if err := managedRows.Scan(&libraryID, &libraryName); err != nil {
			managedRows.Close()
			return nil, fmt.Errorf("scan managed upload destination: %w", err)
		}
		destinations = append(destinations, Destination{Library: libraryID, libraryName: libraryName})
	}
	if err := managedRows.Err(); err != nil {
		managedRows.Close()
		return nil, fmt.Errorf("iterate managed upload destinations: %w", err)
	}
	managedRows.Close()
	if err := transaction.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit upload destination listing: %w", err)
	}
	addFolders := func(kind string, folders []source.UploadDestination) {
		for _, folder := range folders {
			if folder.FolderID == "" {
				continue // before the first scan, the gallery has no folder to show
			}
			destinations = append(destinations, Destination{
				Library: folder.LibraryID, Folder: folder.FolderID, Name: folder.FolderName, Kind: kind, libraryName: folder.LibraryName,
			})
		}
	}
	if repository.nextcloud != nil {
		folders, err := repository.nextcloud.ListNextcloudUploadDestinations(ctx, session)
		if err != nil {
			return nil, mapSourceError(err)
		}
		addFolders("nextcloud", folders)
	}
	if repository.folders != nil {
		folders, err := repository.folders.FolderUploadDestinations(ctx, session)
		if err != nil {
			return nil, mapSourceError(err)
		}
		addFolders("server", folders)
	}
	sort.SliceStable(destinations, func(left, right int) bool {
		return destinations[left].libraryName < destinations[right].libraryName
	})
	return destinations, nil
}

func (repository *Repository) Locate(ctx context.Context, session identity.Session, libraryID, folderID string) (destinationID, relativeChild string, err error) {
	if folderID == "" {
		return managedDestinationID(libraryID), "", nil
	}
	if repository.nextcloud == nil {
		return "", "", ErrForbidden
	}
	target, err := repository.nextcloud.UploadFolder(ctx, session, libraryID, folderID)
	if err != nil {
		return "", "", mapSourceError(err)
	}
	return target.DestinationID, target.RelativeChild, nil
}

// Create dispatches only by the opaque destination prefix. Each provider path
// retains its own explicit authority and durability protocol.
func (repository *Repository) Create(ctx context.Context, session identity.Session, request CreateRequest,
	content io.Reader,
) (Status, error) {
	destination := strings.ToLower(strings.TrimSpace(request.DestinationID))
	if content == nil {
		return Status{}, ErrInvalidInput
	}
	sent := &sentContent{source: content}
	var status Status
	var err error
	switch {
	case strings.HasPrefix(destination, DestinationKindManagedOriginals+":"):
		status, err = repository.CreateManaged(ctx, session, request, sent)
	case strings.HasPrefix(destination, DestinationKindNextcloudDAV+":"):
		status, err = repository.createNextcloud(ctx, session, request, sent)
	case strings.HasPrefix(destination, DestinationKindLocalFolder+":"):
		status, err = repository.createInFolder(ctx, session, request, sent)
	default:
		return Status{}, ErrInvalidInput
	}
	switch {
	case err == nil || sent.err == nil || errors.Is(err, ErrTooLarge):
		return status, err
	case errors.Is(sent.err, os.ErrDeadlineExceeded):
		return Status{}, context.DeadlineExceeded
	default:
		return Status{}, ErrInterrupted
	}
}

// sentContent remembers whether the browser stopped sending. That is not a
// failure of the gallery.
type sentContent struct {
	source io.Reader
	err    error
}

func (content *sentContent) Read(buffer []byte) (int, error) {
	count, err := content.source.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) {
		content.err = err
	}
	return count, err
}

// CreateManaged prepares an actor-scoped durable intent, streams into the
// existing catalog ingestor, then records its inspection effect. Catalog and
// intent transactions cannot be atomically coupled without moving catalog's
// storage boundary. If a process dies between them, the receiving intent is a
// repair marker: replaying the same actor key reuses catalog's deterministic
// idempotency key and finalizes this row. Different bytes fail closed inside
// catalog's existing idempotency comparison.
func (repository *Repository) CreateManaged(ctx context.Context, session identity.Session, request CreateManagedRequest, source io.Reader) (Status, error) {
	if source == nil {
		return Status{}, fmt.Errorf("%w: content is required", ErrInvalidInput)
	}
	normalized, err := normalizeCreateManagedRequest(request)
	if err != nil {
		return Status{}, err
	}
	destinationLibraryID, err := parseManagedDestinationID(normalized.DestinationID)
	if err != nil {
		return Status{}, err
	}

	prepared, err := database.Retry(ctx, func() (preparedIntent, error) {
		return repository.prepareManagedIntent(ctx, session, destinationLibraryID, normalized)
	})
	if err != nil {
		return Status{}, err
	}
	result, ingestErr := repository.ingestor.Ingest(ctx, catalog.UploadRequest{
		LibraryID:      destinationLibraryID,
		IdempotencyKey: catalogIdempotencyKey(prepared.UploadID),
		Filename:       normalized.Filename,
		MediaType:      normalized.DeclaredMedia,
		MaximumBytes:   normalized.MaximumBytes,
	}, source)
	if ingestErr != nil {
		if errors.Is(ingestErr, catalog.ErrIdempotencyConflict) {
			return Status{}, ErrConflict
		}
		if errors.Is(ingestErr, storage.ErrObjectTooLarge) {
			if markErr := repository.markFailed(ctx, prepared, session, normalized.RequestID, "too_large"); markErr != nil {
				return Status{}, markErr
			}
			return Status{}, ErrTooLarge
		}
		if errors.Is(ingestErr, catalog.ErrInvalidMedia) {
			if markErr := repository.markFailed(ctx, prepared, session, normalized.RequestID, "invalid_content"); markErr != nil {
				return Status{}, markErr
			}
			return Status{}, ErrInvalidContent
		}
		if errors.Is(ingestErr, context.DeadlineExceeded) {
			return Status{}, context.DeadlineExceeded
		}
		return Status{}, failed(ingestErr)
	}

	return database.Retry(ctx, func() (Status, error) {
		return repository.recordManagedInspection(ctx, prepared, session, normalized.RequestID, result)
	})
}

// Get returns an upload only to its actor while that actor retains active
// membership of its library. The same not-found result covers a foreign ID.
func (repository *Repository) Get(ctx context.Context, session identity.Session, uploadID string) (Status, error) {
	uploadID, err := normalizeUUID(uploadID)
	if err != nil {
		return Status{}, ErrNotFound
	}
	transaction, err := repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Status{}, fmt.Errorf("begin upload status query: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireCurrentSession(ctx, transaction, session, false); err != nil {
		return Status{}, err
	}
	var failure string
	status, err := scanStatus(transaction.QueryRow(ctx, `
		SELECT intent.upload_id::text, intent.state, COALESCE(intent.job_id::text, ''),
			COALESCE(intent.asset_id::text, ''), COALESCE(intent.revision_id::text, ''),
			COALESCE(intent.byte_length, 0), COALESCE(intent.detected_media_type, ''),
			intent.filename, intent.created_at, intent.updated_at, COALESCE(intent.failure_code, '')
		FROM carlina.upload_intents AS intent
		JOIN carlina.library_memberships AS membership
		  ON membership.library_id = intent.library_id
		WHERE intent.upload_id = $1::uuid AND intent.actor_user_id = $2::uuid
		  AND membership.user_id = $2::uuid AND membership.state = 'active'`, uploadID, session.User.ID), &failure)
	if errors.Is(err, pgx.ErrNoRows) {
		return Status{}, ErrNotFound
	}
	if err != nil {
		return Status{}, fmt.Errorf("read upload status: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit upload status query: %w", err)
	}
	status.Unreadable = status.State == StateFailed && errors.Is(storedFailure(failure), ErrInvalidContent)
	return status, nil
}

// Cancel never claims to retract a managed asset or its inspection job. The
// current managed path is a one-shot catalog ingest, so callers receive a
// typed unsupported result after ordinary authorization instead of a false
// cancellation acknowledgement.
func (repository *Repository) Cancel(ctx context.Context, session identity.Session, uploadID, requestID string) (Status, error) {
	status, err := repository.Get(ctx, session, uploadID)
	if err != nil {
		return Status{}, err
	}
	return status, ErrUnsupported
}

type preparedIntent struct {
	UploadID string
}

func (repository *Repository) prepareManagedIntent(ctx context.Context, session identity.Session, libraryID string, request CreateManagedRequest) (preparedIntent, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return preparedIntent{}, fmt.Errorf("begin upload intent: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if err := repository.requireCurrentSession(ctx, transaction, session, true); err != nil {
		return preparedIntent{}, err
	}
	membershipRevision, err := requireWriteMembership(ctx, transaction, session.User.ID, libraryID)
	if err != nil {
		return preparedIntent{}, err
	}
	if _, err := transaction.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		session.User.ID+":"+request.IdempotencyKey, intentAdvisorySeed,
	); err != nil {
		return preparedIntent{}, fmt.Errorf("lock upload idempotency intent: %w", err)
	}

	var existing preparedIntent
	var existingLibraryID, existingDestinationID, existingChild, existingFilename, existingMediaType, existingState, existingFailure string
	err = transaction.QueryRow(ctx, `
		SELECT upload_id::text, library_id::text, destination_id, relative_child,
			filename, declared_media_type, state, COALESCE(failure_code, '')
		FROM carlina.upload_intents
		WHERE actor_user_id = $1::uuid AND idempotency_key = $2
		FOR UPDATE`, session.User.ID, request.IdempotencyKey).Scan(
		&existing.UploadID, &existingLibraryID, &existingDestinationID, &existingChild,
		&existingFilename, &existingMediaType, &existingState, &existingFailure,
	)
	if err == nil {
		if existingLibraryID != libraryID || existingDestinationID != request.DestinationID ||
			existingChild != request.RelativeChild || existingFilename != request.Filename ||
			existingMediaType != request.DeclaredMedia {
			return preparedIntent{}, ErrConflict
		}
		if existingState == StateFailed && existingFailure != failureExpired {
			return preparedIntent{}, storedFailure(existingFailure)
		}
		if existingState == StateCancelled || existingState == StateConflict {
			return preparedIntent{}, ErrConflict
		}
		if err := goOn(ctx, transaction, existing.UploadID); err != nil {
			return preparedIntent{}, err
		}
		if err := insertAudit(ctx, transaction, session, libraryID, "upload.intent_replayed", existing.UploadID, request.RequestID,
			map[string]any{"destination_kind": DestinationKindManagedOriginals, "membership_revision": membershipRevision}); err != nil {
			return preparedIntent{}, err
		}
		if err := transaction.Commit(ctx); err != nil {
			return preparedIntent{}, fmt.Errorf("commit upload replay: %w", err)
		}
		return existing, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return preparedIntent{}, fmt.Errorf("load upload idempotency intent: %w", err)
	}

	var uploadID string
	err = transaction.QueryRow(ctx, `
		INSERT INTO carlina.upload_intents (
			actor_user_id, actor_session_id, library_id, membership_revision,
			destination_kind, destination_id, relative_child, filename,
			declared_media_type, idempotency_key, initial_request_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'managed_originals', $5, $6, $7, $8, $9, NULLIF($10, ''))
		RETURNING upload_id::text`,
		session.User.ID, session.ID, libraryID, membershipRevision, request.DestinationID,
		request.RelativeChild, request.Filename, request.DeclaredMedia, request.IdempotencyKey, request.RequestID,
	).Scan(&uploadID)
	if err != nil {
		return preparedIntent{}, fmt.Errorf("create upload intent: %w", err)
	}
	if err := insertAudit(ctx, transaction, session, libraryID, "upload.intent_accepted", uploadID, request.RequestID,
		map[string]any{"destination_kind": DestinationKindManagedOriginals, "membership_revision": membershipRevision}); err != nil {
		return preparedIntent{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return preparedIntent{}, fmt.Errorf("commit upload intent: %w", err)
	}
	return preparedIntent{UploadID: uploadID}, nil
}

func (repository *Repository) recordManagedInspection(ctx context.Context, prepared preparedIntent, session identity.Session, requestID string, result catalog.IngestResult) (Status, error) {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return Status{}, fmt.Errorf("begin upload inspection record: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	if _, err := lockInspection(ctx, transaction, result.JobID, result.RevisionID); err != nil {
		return Status{}, err
	}
	status, err := scanStatus(transaction.QueryRow(ctx, `
		UPDATE carlina.upload_intents AS intent
		SET state = CASE revision.state WHEN 'ready' THEN 'ready' WHEN 'failed' THEN 'failed' ELSE 'inspecting' END,
			byte_length = $2, sha256 = $3,
			detected_media_type = $4, job_id = $5::uuid, asset_id = $6::uuid,
			revision_id = $7::uuid,
			failure_code = CASE WHEN revision.state = 'failed' THEN 'inspection_failed' ELSE NULL END,
			completed_at = CASE WHEN revision.state IN ('ready', 'failed') THEN COALESCE(revision.inspected_at, clock_timestamp()) ELSE NULL END,
			updated_at = clock_timestamp()
		FROM carlina.asset_revisions AS revision
		WHERE intent.upload_id = $1::uuid AND intent.destination_kind = 'managed_originals'
		  AND revision.revision_id = $7::uuid AND revision.library_id = intent.library_id
		  AND (
			intent.state = 'receiving'
			OR (
				intent.state = 'inspecting' AND intent.byte_length = $2 AND intent.sha256 = $3
				AND intent.detected_media_type = $4 AND intent.job_id = $5::uuid
				AND intent.asset_id = $6::uuid AND intent.revision_id = $7::uuid
			)
		  )
		RETURNING intent.upload_id::text, intent.state, COALESCE(intent.job_id::text, ''),
			COALESCE(intent.asset_id::text, ''), COALESCE(intent.revision_id::text, ''),
			COALESCE(intent.byte_length, 0), COALESCE(intent.detected_media_type, ''),
			intent.filename, intent.created_at, intent.updated_at`,
		prepared.UploadID, result.Bytes, result.SHA256, result.MediaType, result.JobID, result.AssetID, result.RevisionID))
	if errors.Is(err, pgx.ErrNoRows) {
		status, err = scanStatus(transaction.QueryRow(ctx, `
			SELECT upload_id::text, state, COALESCE(job_id::text, ''),
				COALESCE(asset_id::text, ''), COALESCE(revision_id::text, ''),
				COALESCE(byte_length, 0), COALESCE(detected_media_type, ''),
				filename, created_at, updated_at
			FROM carlina.upload_intents
			WHERE upload_id = $1::uuid AND destination_kind = 'managed_originals'
			  AND state = 'ready' AND byte_length = $2 AND sha256 = $3
			  AND detected_media_type = $4 AND job_id = $5::uuid
			  AND asset_id = $6::uuid AND revision_id = $7::uuid`,
			prepared.UploadID, result.Bytes, result.SHA256, result.MediaType,
			result.JobID, result.AssetID, result.RevisionID))
		if errors.Is(err, pgx.ErrNoRows) {
			return Status{}, ErrConflict
		}
	}
	if err != nil {
		return Status{}, fmt.Errorf("record upload inspection effect: %w", err)
	}
	if err := insertAudit(ctx, transaction, session, result.LibraryID, "upload.inspection_enqueued", prepared.UploadID, requestID,
		map[string]any{"job_id": result.JobID}); err != nil {
		return Status{}, err
	}
	if err := transaction.Commit(ctx); err != nil {
		return Status{}, fmt.Errorf("commit upload inspection effect: %w", err)
	}
	return status, nil
}

func (repository *Repository) markFailed(ctx context.Context, prepared preparedIntent, session identity.Session,
	requestID, failureCode string,
) error {
	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin failed upload record: %w", err)
	}
	defer transaction.Rollback(ctx) //nolint:errcheck
	var libraryID string
	err = transaction.QueryRow(ctx, `
		UPDATE carlina.upload_intents
		SET state = 'failed', failure_code = $2, completed_at = clock_timestamp(),
			updated_at = clock_timestamp()
		WHERE upload_id = $1::uuid AND state = 'receiving'
		RETURNING library_id::text`, prepared.UploadID, failureCode).Scan(&libraryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("record failed upload: %w", err)
	}
	if err := insertAudit(ctx, transaction, session, libraryID, "upload.intent_failed", prepared.UploadID, requestID,
		map[string]any{"failure_code": failureCode}); err != nil {
		return err
	}
	if err := transaction.Commit(ctx); err != nil {
		return fmt.Errorf("commit failed upload record: %w", err)
	}
	return nil
}

func (repository *Repository) requireCurrentSession(ctx context.Context, transaction pgx.Tx, session identity.Session, lock bool) error {
	sessionID, err := normalizeUUID(session.ID)
	if err != nil {
		return ErrForbidden
	}
	userID, err := normalizeUUID(session.User.ID)
	if err != nil {
		return ErrForbidden
	}
	query := `
		SELECT session.session_id::text
		FROM carlina.sessions AS session
		JOIN carlina.users AS gallery_user ON gallery_user.user_id = session.user_id
		WHERE session.session_id = $1::uuid AND session.user_id = $2::uuid
		  AND session.revoked_at IS NULL AND session.auth_revision = gallery_user.auth_revision
		  AND session.idle_expires_at > $3 AND session.absolute_expires_at > $3
		  AND gallery_user.state = 'active'`
	if lock {
		// Signing out or disabling the user waits until this transaction ends.
		query += ` FOR SHARE OF gallery_user, session`
	}
	var found string
	if err := transaction.QueryRow(ctx, query, sessionID, userID, repository.now().UTC()).Scan(&found); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrForbidden
		}
		return fmt.Errorf("validate upload session: %w", err)
	}
	return nil
}

func requireWriteMembership(ctx context.Context, transaction pgx.Tx, userID, libraryID string) (int64, error) {
	var revision int64
	err := transaction.QueryRow(ctx, `
		SELECT membership.membership_revision
		FROM carlina.library_memberships AS membership
		JOIN carlina.libraries AS library ON library.library_id = membership.library_id
		WHERE membership.library_id = $1::uuid AND membership.user_id = $2::uuid
		  AND membership.state = 'active'
		  AND membership.role IN ('owner', 'manager', 'contributor')
		FOR SHARE OF membership FOR KEY SHARE OF library`, libraryID, userID).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrForbidden
	}
	if err != nil {
		return 0, fmt.Errorf("authorize upload membership: %w", err)
	}
	return revision, nil
}

func scanStatus(row pgx.Row, more ...any) (Status, error) {
	var status Status
	err := row.Scan(append([]any{
		&status.UploadID, &status.State, &status.JobID, &status.AssetID, &status.RevisionID,
		&status.Bytes, &status.MediaType, &status.Filename, &status.CreatedAt, &status.UpdatedAt,
	}, more...)...)
	return status, err
}

func insertAudit(ctx context.Context, transaction pgx.Tx, session identity.Session, libraryID, eventType, uploadID, requestID string, details map[string]any) error {
	document, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("encode upload audit details: %w", err)
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.audit_events (
			actor_user_id, actor_session_id, library_id, event_type, subject_type,
			subject_id, outcome, request_id, details
		)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3::uuid, $4, 'upload_intent', $5,
			'success', NULLIF($6, ''), $7::jsonb)`,
		session.User.ID, session.ID, libraryID, eventType, uploadID, requestID, document); err != nil {
		return fmt.Errorf("record upload audit event: %w", err)
	}
	return nil
}

func normalizeCreateManagedRequest(request CreateManagedRequest) (CreateManagedRequest, error) {
	destinationID := strings.ToLower(strings.TrimSpace(request.DestinationID))
	if _, err := parseManagedDestinationID(destinationID); err != nil {
		return CreateManagedRequest{}, err
	}
	request.DestinationID = destinationID
	filename, err := normalizeFilename(request.Filename)
	if err != nil {
		return CreateManagedRequest{}, err
	}
	request.Filename = filename
	relativeChild, err := normalizeRelativeChild(request.RelativeChild)
	if err != nil {
		return CreateManagedRequest{}, err
	}
	if relativeChild != "/" {
		return CreateManagedRequest{}, fmt.Errorf("%w: managed destination cannot select a child", ErrInvalidInput)
	}
	request.RelativeChild = relativeChild
	descriptor, err := imageformat.Resolve(request.Filename, request.DeclaredMedia)
	if err != nil {
		return CreateManagedRequest{}, fmt.Errorf("%w: unsupported media", ErrInvalidInput)
	}
	request.DeclaredMedia = descriptor.MIME
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	if request.IdempotencyKey == "" || len(request.IdempotencyKey) > maximumIdempotency || !utf8.ValidString(request.IdempotencyKey) ||
		strings.IndexFunc(request.IdempotencyKey, unicode.IsControl) >= 0 {
		return CreateManagedRequest{}, fmt.Errorf("%w: idempotency key", ErrInvalidInput)
	}
	request.RequestID = strings.TrimSpace(request.RequestID)
	if len(request.RequestID) > maximumRequestID || !utf8.ValidString(request.RequestID) ||
		strings.IndexFunc(request.RequestID, unicode.IsControl) >= 0 {
		return CreateManagedRequest{}, fmt.Errorf("%w: request id", ErrInvalidInput)
	}
	return request, nil
}

func normalizeFilename(value string) (string, error) {
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("%w: filename", ErrInvalidInput)
	}
	value = norm.NFC.String(strings.TrimSpace(value))
	if value == "" || len([]rune(value)) > maximumFilenameRunes || strings.ContainsAny(value, "/\\\x00") ||
		strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: filename", ErrInvalidInput)
	}
	return value, nil
}

func normalizeRelativeChild(value string) (string, error) {
	if value == "" {
		return "/", nil
	}
	if !utf8.ValidString(value) {
		return "", fmt.Errorf("%w: relative child", ErrInvalidInput)
	}
	value = norm.NFC.String(strings.TrimSpace(value))
	if !strings.HasPrefix(value, "/") || strings.HasPrefix(value, "//") || strings.ContainsAny(value, "\\\x00") {
		return "", fmt.Errorf("%w: relative child", ErrInvalidInput)
	}
	if value != "/" {
		value = strings.TrimSuffix(value, "/")
	}
	if value == "/" {
		return value, nil
	}
	if len(value) > 4096 {
		return "", fmt.Errorf("%w: relative child", ErrInvalidInput)
	}
	segments := strings.Split(strings.TrimPrefix(value, "/"), "/")
	for index, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.IndexFunc(segment, unicode.IsControl) >= 0 {
			return "", fmt.Errorf("%w: relative child", ErrInvalidInput)
		}
		segments[index] = norm.NFC.String(segment)
	}
	return "/" + strings.Join(segments, "/"), nil
}

func managedDestinationID(libraryID string) string {
	return DestinationKindManagedOriginals + ":" + libraryID
}

func parseManagedDestinationID(value string) (string, error) {
	prefix := DestinationKindManagedOriginals + ":"
	if !strings.HasPrefix(value, prefix) {
		return "", fmt.Errorf("%w: managed destination", ErrInvalidInput)
	}
	return normalizeUUID(strings.TrimPrefix(value, prefix))
}

func normalizeUUID(value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if !uuidPattern.MatchString(value) {
		return "", ErrInvalidInput
	}
	return value, nil
}

func catalogIdempotencyKey(uploadID string) string {
	return "upload:" + uploadID
}
