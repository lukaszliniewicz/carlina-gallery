package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/capturetime"
	"github.com/lukaszliniewicz/carlina-gallery/internal/jobs"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

const (
	ingestAdvisorySeed      int64 = 0x4361726c496e67
	mediaInspectionPriority int16 = 1000
)

// Repository commits catalog effects and media jobs in one PostgreSQL
// transaction.
type Repository struct {
	pool                                  *pgxpool.Pool
	jobs                                  *jobs.Repository
	captureTimezonePublisher              capturetime.ActiveFactPublisher
	mediaRuntimeFence                     MediaRuntimeFence
	derivativePreparationMeasurementsGate *derivativePreparationMeasurementsGate
	// Background reconciliation is intentionally process-local.  The durable
	// coordinator remains the authority; this cursor merely prevents a small
	// periodic pass from forever revisiting the first UUIDs.
	backgroundPregenerationReconcileMu             sync.Mutex
	backgroundPregenerationReconcileCursor         string
	derivativePreparationRefinementReconcileMu     sync.Mutex
	derivativePreparationRefinementReconcileCursor string
}

// SetCaptureTimezonePublisher installs the worker-only active-policy result
// publisher before media work begins. A nil publisher preserves deployments
// that have no capture-timezone policy service configured.
func (repository *Repository) SetCaptureTimezonePublisher(publisher capturetime.ActiveFactPublisher) {
	repository.captureTimezonePublisher = publisher
}

// SetMediaRuntimeFence installs the worker-owned installation-runtime witness
// used only by native-media publication transactions. It must be configured
// before a worker starts. A nil fence leaves non-media catalog users unchanged.
func (repository *Repository) SetMediaRuntimeFence(fence MediaRuntimeFence) {
	repository.mediaRuntimeFence = fence
}

// New returns a catalog repository using the durable job implementation.
func New(pool *pgxpool.Pool) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("catalog repository requires a database pool")
	}
	jobRepository, err := jobs.New(pool, jobs.Options{})
	if err != nil {
		return nil, fmt.Errorf("create catalog job repository: %w", err)
	}
	return NewWithJobs(pool, jobRepository)
}

// NewWithJobs composes catalog publication with the exact durable job
// repository used by a worker. In particular, heartbeat, completion, and
// failure must preserve the same lease/retry policy that claimed the job.
func NewWithJobs(pool *pgxpool.Pool, jobRepository *jobs.Repository) (*Repository, error) {
	if pool == nil {
		return nil, fmt.Errorf("catalog repository requires a database pool")
	}
	if jobRepository == nil {
		return nil, fmt.Errorf("catalog repository requires a job repository")
	}
	return &Repository{
		pool:                                  pool,
		jobs:                                  jobRepository,
		derivativePreparationMeasurementsGate: newDerivativePreparationMeasurementsGate(6, 1, time.Now),
	}, nil
}

// GetLibraryByKey resolves one stable catalog library key without exposing
// backend filesystem paths or credentials.
func (repository *Repository) GetLibraryByKey(ctx context.Context, libraryKey string) (Library, error) {
	libraryKey = strings.TrimSpace(libraryKey)
	if !identifierPattern.MatchString(libraryKey) {
		return Library{}, fmt.Errorf("library key must match %s", identifierPattern.String())
	}
	var library Library
	var derivativeKey sql.NullString
	err := repository.pool.QueryRow(ctx, `
		SELECT l.library_id::text, l.library_key, l.name,
			o.backend_key, d.backend_key, l.created_at, l.updated_at
		FROM carlina.libraries AS l
		JOIN carlina.stores AS o ON o.store_id = l.original_store_id
		LEFT JOIN carlina.stores AS d ON d.store_id = l.derivative_store_id
		WHERE l.library_key = $1
	`, libraryKey).Scan(
		&library.ID, &library.Key, &library.Name, &library.OriginalStoreKey,
		&derivativeKey, &library.CreatedAt, &library.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Library{}, ErrNotFound
	}
	if err != nil {
		return Library{}, fmt.Errorf("read catalog library: %w", err)
	}
	if derivativeKey.Valid {
		library.DerivativeStoreKey = derivativeKey.String
	}
	return library, nil
}

// AttachManagedOriginal atomically creates blob/asset/revision rows and its
// metadata job. The object must already be durably committed in the store.
func (repository *Repository) AttachManagedOriginal(ctx context.Context, original ManagedOriginal) (IngestResult, error) {
	original, err := normalizeManagedOriginal(original)
	if err != nil {
		return IngestResult{}, err
	}
	expectedKey, err := storage.OriginalObjectKey(original.LibraryID, original.SHA256)
	if err != nil || original.ObjectKey != expectedKey {
		return IngestResult{}, fmt.Errorf("managed original object key is not canonical")
	}

	transaction, err := repository.pool.Begin(ctx)
	if err != nil {
		return IngestResult{}, fmt.Errorf("begin managed ingest transaction: %w", err)
	}
	defer rollback(transaction)
	if _, err := transaction.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`,
		original.LibraryID+":"+original.IdempotencyKey, ingestAdvisorySeed,
	); err != nil {
		return IngestResult{}, fmt.Errorf("lock managed ingest idempotency key: %w", err)
	}
	if existing, found, err := readManagedIngest(ctx, transaction, original.LibraryID, original.IdempotencyKey); err != nil {
		return IngestResult{}, err
	} else if found {
		if !sameManagedOriginal(existing, original) {
			return IngestResult{}, ErrIdempotencyConflict
		}
		if err := transaction.Commit(ctx); err != nil {
			return IngestResult{}, fmt.Errorf("commit managed ingest replay: %w", err)
		}
		existing.Created = false
		return existing, nil
	}

	var storeID, configuredBackend, storeKind, storeState string
	err = transaction.QueryRow(ctx, `
		SELECT s.store_id::text, s.backend_key, s.kind, s.state
		FROM carlina.libraries AS l
		JOIN carlina.stores AS s ON s.store_id = l.original_store_id
		WHERE l.library_id = $1::uuid
		FOR KEY SHARE OF l, s
	`, original.LibraryID).Scan(&storeID, &configuredBackend, &storeKind, &storeState)
	if errors.Is(err, pgx.ErrNoRows) {
		return IngestResult{}, ErrNotFound
	}
	if err != nil {
		return IngestResult{}, fmt.Errorf("read managed library store: %w", err)
	}
	if configuredBackend != original.BackendKey || storeKind != "local" || storeState != "active" {
		return IngestResult{}, ErrStoreMismatch
	}

	blobID, err := ensureOriginalBlob(ctx, transaction, original, storeID)
	if err != nil {
		return IngestResult{}, err
	}
	var result IngestResult
	result.LibraryID = original.LibraryID
	result.BlobID = blobID
	result.ObjectKey = original.ObjectKey
	result.SHA256 = original.SHA256
	result.Bytes = original.Bytes
	result.MediaType = original.MediaType
	result.Filename = original.Filename
	result.Created = true
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.assets (library_id)
		VALUES ($1::uuid)
		RETURNING asset_id::text, created_at
	`, original.LibraryID).Scan(&result.AssetID, &result.CreatedAt); err != nil {
		return IngestResult{}, fmt.Errorf("create managed asset: %w", err)
	}
	if err := transaction.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&result.RevisionID); err != nil {
		return IngestResult{}, fmt.Errorf("allocate managed asset revision identity: %w", err)
	}
	payload, err := json.Marshal(map[string]string{"revision_id": result.RevisionID})
	if err != nil {
		return IngestResult{}, fmt.Errorf("encode media inspection job: %w", err)
	}
	job, err := repository.jobs.EnqueueTx(ctx, transaction, jobs.EnqueueRequest{
		Queue:          "media",
		Kind:           "media.inspect",
		Payload:        payload,
		Priority:       mediaInspectionPriority,
		IdempotencyKey: ingestJobKey(original.LibraryID, original.IdempotencyKey),
		MaxAttempts:    5,
	})
	if err != nil {
		return IngestResult{}, fmt.Errorf("enqueue managed media inspection: %w", err)
	}
	result.JobID = job.Job.ID
	if err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.asset_revisions (
			revision_id, asset_id, library_id, blob_id, revision_number,
			source_filename, media_type, byte_length, sha256, inspection_job_id
		)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, $5, $6, $7, $8, $9::uuid)
		RETURNING revision_id::text
	`, result.RevisionID, result.AssetID, original.LibraryID, blobID, original.Filename,
		original.MediaType, original.Bytes, original.SHA256, result.JobID).Scan(&result.RevisionID); err != nil {
		return IngestResult{}, fmt.Errorf("create managed asset revision: %w", err)
	}
	command, err := transaction.Exec(ctx, `
		UPDATE carlina.assets
		SET current_revision_id = $2::uuid, updated_at = clock_timestamp()
		WHERE asset_id = $1::uuid AND current_revision_id IS NULL
	`, result.AssetID, result.RevisionID)
	if err != nil {
		return IngestResult{}, fmt.Errorf("select current managed revision: %w", err)
	}
	if command.RowsAffected() != 1 {
		return IngestResult{}, fmt.Errorf("select current managed revision: expected one asset, updated %d", command.RowsAffected())
	}
	if _, err := transaction.Exec(ctx, `
		INSERT INTO carlina.managed_ingests (
			idempotency_key, library_id, blob_id, asset_id, revision_id, job_id,
			source_filename, media_type, byte_length, sha256, created_at
		)
		VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7, $8, $9, $10, $11)
	`, original.IdempotencyKey, original.LibraryID, result.BlobID, result.AssetID,
		result.RevisionID, result.JobID, original.Filename, original.MediaType,
		original.Bytes, original.SHA256, result.CreatedAt); err != nil {
		return IngestResult{}, fmt.Errorf("record managed ingest idempotency effect: %w", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		return IngestResult{}, fmt.Errorf("commit managed ingest: %w", err)
	}
	return result, nil
}

func ensureOriginalBlob(ctx context.Context, transaction pgx.Tx, original ManagedOriginal, storeID string) (string, error) {
	var blobID string
	err := transaction.QueryRow(ctx, `
		INSERT INTO carlina.blobs (
			library_id, store_id, purpose, object_key, sha256, byte_length, media_type
		)
		VALUES ($1::uuid, $2::uuid, 'original', $3, $4, $5, $6)
		ON CONFLICT (library_id, store_id, purpose, sha256) DO NOTHING
		RETURNING blob_id::text
	`, original.LibraryID, storeID, original.ObjectKey, original.SHA256,
		original.Bytes, original.MediaType).Scan(&blobID)
	if err == nil {
		return blobID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("create original blob record: %w", err)
	}
	var objectKey, digest, mediaType, state string
	var bytes int64
	if err := transaction.QueryRow(ctx, `
		SELECT blob_id::text, object_key, sha256, byte_length, media_type, state
		FROM carlina.blobs
		WHERE library_id = $1::uuid AND store_id = $2::uuid
		  AND purpose = 'original' AND sha256 = $3
		FOR KEY SHARE
	`, original.LibraryID, storeID, original.SHA256).Scan(
		&blobID, &objectKey, &digest, &bytes, &mediaType, &state,
	); err != nil {
		return "", fmt.Errorf("read existing original blob record: %w", err)
	}
	if objectKey != original.ObjectKey || digest != original.SHA256 || bytes != original.Bytes ||
		mediaType != original.MediaType || state != "available" {
		return "", ErrConfigurationConflict
	}
	return blobID, nil
}

func readManagedIngest(ctx context.Context, transaction pgx.Tx, libraryID, idempotencyKey string) (IngestResult, bool, error) {
	var result IngestResult
	err := transaction.QueryRow(ctx, `
		SELECT i.library_id::text, i.asset_id::text, i.revision_id::text,
			i.blob_id::text, i.job_id::text, b.object_key, i.sha256,
			i.byte_length, i.media_type, i.source_filename, i.created_at
		FROM carlina.managed_ingests AS i
		JOIN carlina.blobs AS b ON b.blob_id = i.blob_id AND b.state = 'available'
		WHERE i.library_id = $1::uuid AND i.idempotency_key = $2
	`, libraryID, idempotencyKey).Scan(
		&result.LibraryID, &result.AssetID, &result.RevisionID, &result.BlobID,
		&result.JobID, &result.ObjectKey, &result.SHA256, &result.Bytes,
		&result.MediaType, &result.Filename, &result.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return IngestResult{}, false, nil
	}
	if err != nil {
		return IngestResult{}, false, fmt.Errorf("read managed ingest idempotency effect: %w", err)
	}
	return result, true, nil
}

func sameManagedOriginal(result IngestResult, original ManagedOriginal) bool {
	return result.LibraryID == original.LibraryID && result.ObjectKey == original.ObjectKey &&
		result.SHA256 == original.SHA256 && result.Bytes == original.Bytes &&
		result.MediaType == original.MediaType && result.Filename == original.Filename
}

func ingestJobKey(libraryID, idempotencyKey string) string {
	hash := sha256.Sum256([]byte("managed-ingest\x00" + libraryID + "\x00" + idempotencyKey))
	return "catalog.ingest:" + hex.EncodeToString(hash[:])
}

func rollback(transaction pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = transaction.Rollback(ctx)
}
