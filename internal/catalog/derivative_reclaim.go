package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/lukaszliniewicz/carlina-gallery/internal/access"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

var (
	ErrDerivativeReclaimInvalidInput   = errors.New("derivative reclamation input is invalid")
	ErrDerivativeReclaimPreviewChanged = errors.New("derivative reclamation preview changed")
	ErrDerivativeReclaimUnavailable    = errors.New("derivative reclamation is unavailable")
)

const derivativeReclaimMaximumBytes int64 = 64 << 20
const derivativeReclaimScanLimit = 512

type DerivativeReclaimRequest struct {
	LibraryID     string
	Limit         int
	Cursor        string
	ConfirmDigest string
}

type DerivativeReclaimPreview struct {
	State        string `json:"state"`
	Mode         string `json:"mode"`
	Scanned      int    `json:"scanned"`
	Candidates   int    `json:"candidates"`
	LogicalBytes int64  `json:"logical_bytes"`
	NextCursor   string `json:"next_cursor,omitempty"`
	Exhausted    bool   `json:"exhausted"`
	Digest       string `json:"digest"`
}

type DerivativeReclaimResult struct {
	State                 string `json:"state"`
	Mode                  string `json:"mode"`
	Considered            int    `json:"considered"`
	Reclaimed             int    `json:"reclaimed"`
	AlreadyMissing        int    `json:"already_missing"`
	Retained              int    `json:"retained"`
	ReclaimedLogicalBytes int64  `json:"reclaimed_logical_bytes"`
}

// DerivativeReclaimer performs one operator-confirmed, synchronous bounded pass.
// Its optional physical guard is deliberately outside both database transactions:
// a lost connection must never allow a previous unlink to overlap publication.
// Database/storage diagnostics are private; callers receive only closed errors.
type DerivativeReclaimer struct {
	repository *Repository
	store      storage.ObjectStore
	guard      storage.ReclamationGuard
}

func NewDerivativeReclaimer(repository *Repository, store storage.ObjectStore) (*DerivativeReclaimer, error) {
	if repository == nil || repository.pool == nil || store == nil || !identifierPattern.MatchString(store.BackendKey()) {
		return nil, ErrDerivativeReclaimInvalidInput
	}
	guard, ok := store.(storage.ReclamationGuard)
	if !ok {
		return nil, ErrDerivativeReclaimUnavailable
	}
	return &DerivativeReclaimer{repository: repository, store: store, guard: guard}, nil
}

type derivativeReclaimCursor struct {
	Version int
	Library string
	Backend string
	At      time.Time
	Blob    string
}

type derivativeReclaimCandidate struct {
	FormatKey, Extension, ReplacementFormatKey, ReplacementExtension                                    string
	BlobID, StoreID, Key, SHA256, MediaType                                                             string
	Bytes                                                                                               int64
	AssetID, DerivativeID, SourceBindingID                                                              string
	SourceAttachmentGeneration                                                                          int64
	CurrentRevisionID                                                                                   string
	CurrentFocalRevision                                                                                int64
	CurrentBindingID                                                                                    string
	CurrentBindingGeneration                                                                            int64
	Source, Replacement                                                                                 json.RawMessage
	ReplacementDerivativeID, ReplacementBlobID, ReplacementKey, ReplacementSHA256, ReplacementMediaType string
	ReplacementBytes                                                                                    int64
}

type derivativeReclaimItem struct {
	Candidate derivativeReclaimCandidate
	ClaimID   string
}

type derivativeReclaimBatch struct {
	Preview DerivativeReclaimPreview
	Items   []derivativeReclaimItem
}

func normalizeDerivativeReclaimRequest(request DerivativeReclaimRequest, backend string) (DerivativeReclaimRequest, derivativeReclaimCursor, error) {
	if request.Limit == 0 {
		request.Limit = 16
	}
	if !uuidPattern.MatchString(request.LibraryID) || request.Limit < 1 || request.Limit > 50 || len(request.Cursor) > 2048 {
		return request, derivativeReclaimCursor{}, ErrDerivativeReclaimInvalidInput
	}
	request.LibraryID = strings.ToLower(request.LibraryID)
	cursor := derivativeReclaimCursor{Version: 1, Library: request.LibraryID, Backend: backend}
	if request.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(request.Cursor)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Version != 1 || cursor.Library != request.LibraryID || cursor.Backend != backend || cursor.At.IsZero() || !uuidPattern.MatchString(cursor.Blob) {
			return request, cursor, ErrDerivativeReclaimInvalidInput
		}
		// A single canonical encoding rules out duplicate fields, unknown fields and
		// equivalent spellings in the digest/cursor authority boundary.
		if encodeDerivativeReclaimCursor(cursor) != request.Cursor {
			return request, cursor, ErrDerivativeReclaimInvalidInput
		}
	}
	return request, cursor, nil
}

func encodeDerivativeReclaimCursor(cursor derivativeReclaimCursor) string {
	raw, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func derivativeReclaimSafeError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for _, public := range []error{context.Canceled, context.DeadlineExceeded, ErrDerivativeReclaimInvalidInput, ErrDerivativeReclaimPreviewChanged} {
		if errors.Is(err, public) {
			return public
		}
	}
	return ErrDerivativeReclaimUnavailable
}

func (reclaimer *DerivativeReclaimer) Preview(ctx context.Context, request DerivativeReclaimRequest) (DerivativeReclaimPreview, error) {
	request, cursor, err := normalizeDerivativeReclaimRequest(request, reclaimer.store.BackendKey())
	if err != nil {
		return DerivativeReclaimPreview{}, err
	}
	batch, err := reclaimer.preview(ctx, request, cursor)
	return batch.Preview, derivativeReclaimSafeError(ctx, err)
}

func (reclaimer *DerivativeReclaimer) preview(ctx context.Context, request DerivativeReclaimRequest, cursor derivativeReclaimCursor) (derivativeReclaimBatch, error) {
	batch := derivativeReclaimBatch{Preview: DerivativeReclaimPreview{State: "preview", Mode: "obsolete", Exhausted: true}, Items: []derivativeReclaimItem{}}
	tx, err := reclaimer.repository.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return batch, err
	}
	defer rollback(tx)
	var storeID string
	if err = tx.QueryRow(ctx, `SELECT store.store_id::text FROM carlina.libraries library JOIN carlina.stores store ON store.store_id=library.derivative_store_id WHERE library.library_id=$1::uuid AND store.backend_key=$2 AND store.state='active'`, request.LibraryID, reclaimer.store.BackendKey()).Scan(&storeID); err != nil {
		return batch, err
	}
	rows, err := tx.Query(ctx, `SELECT reclamation_id::text,snapshot FROM carlina.derivative_blob_reclamations WHERE library_id=$1::uuid AND store_id=$2::uuid AND state='claimed' ORDER BY created_at,reclamation_id LIMIT $3`, request.LibraryID, storeID, request.Limit+1)
	if err != nil {
		return batch, err
	}
	for rows.Next() {
		var item derivativeReclaimItem
		var raw []byte
		if err = rows.Scan(&item.ClaimID, &raw); err != nil {
			rows.Close()
			return batch, err
		}
		if err = json.Unmarshal(raw, &item.Candidate); err != nil {
			rows.Close()
			return batch, err
		}
		batch.Items = append(batch.Items, item)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return batch, err
	}
	if len(batch.Items) > 0 {
		batch.Preview.Mode = "resume"
		if len(batch.Items) > request.Limit {
			batch.Preview.Exhausted = false
			batch.Items = batch.Items[:request.Limit]
		}
		batch.Preview.Scanned = len(batch.Items)
	} else {
		var busy bool
		if err = tx.QueryRow(ctx, derivativeReclaimBusySQL, request.LibraryID).Scan(&busy); err != nil {
			return batch, err
		}
		if busy {
			batch.Preview.State = "busy"
		}
		type entry struct {
			id string
			at time.Time
		}
		inventory := []entry{}
		var after any
		if !cursor.At.IsZero() {
			after = cursor.At
		}
		rows, err = tx.Query(ctx, `SELECT blob.blob_id::text,blob.created_at FROM carlina.blobs blob WHERE blob.library_id=$1::uuid AND blob.store_id=$2::uuid AND blob.purpose='derivative' AND blob.state='available' AND ($3::timestamptz IS NULL OR (blob.created_at,blob.blob_id)>($3::timestamptz,NULLIF($4,'')::uuid)) ORDER BY blob.created_at,blob.blob_id LIMIT 512`, request.LibraryID, storeID, after, cursor.Blob)
		if err != nil {
			return batch, err
		}
		ids := []string{}
		for rows.Next() {
			var e entry
			if err = rows.Scan(&e.id, &e.at); err != nil {
				rows.Close()
				return batch, err
			}
			inventory = append(inventory, e)
			ids = append(ids, e.id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return batch, err
		}
		candidates, err := loadDerivativeReclaimCandidates(ctx, tx, request.LibraryID, reclaimer.store.BackendKey(), ids, "available")
		if err != nil {
			return batch, err
		}
		byID := make(map[string]derivativeReclaimCandidate, len(candidates))
		for _, candidate := range candidates {
			byID[candidate.BlobID] = candidate
		}
		for index, e := range inventory {
			batch.Preview.Scanned++
			cursor.At, cursor.Blob = e.at, e.id
			if candidate, ok := byID[e.id]; ok {
				batch.Items = append(batch.Items, derivativeReclaimItem{Candidate: candidate})
			}
			if len(batch.Items) == request.Limit {
				batch.Preview.Exhausted = index == len(inventory)-1 && len(inventory) < derivativeReclaimScanLimit
				break
			}
		}
		if batch.Preview.Scanned == derivativeReclaimScanLimit {
			batch.Preview.Exhausted = false
		}
		if !batch.Preview.Exhausted {
			batch.Preview.NextCursor = encodeDerivativeReclaimCursor(cursor)
		}
	}
	batch.Preview.Candidates = len(batch.Items)
	for _, item := range batch.Items {
		batch.Preview.LogicalBytes += item.Candidate.Bytes
	}
	raw, err := json.Marshal(struct {
		Library, Backend, Cursor string
		Limit                    int
		Preview                  DerivativeReclaimPreview
		Items                    []derivativeReclaimItem
	}{request.LibraryID, reclaimer.store.BackendKey(), request.Cursor, request.Limit, batch.Preview, batch.Items})
	if err != nil {
		return batch, err
	}
	digest := sha256.Sum256(raw)
	batch.Preview.Digest = hex.EncodeToString(digest[:])
	return batch, tx.Commit(ctx)
}

func loadDerivativeReclaimCandidates(ctx context.Context, tx pgx.Tx, library, backend string, ids []string, state string) ([]derivativeReclaimCandidate, error) {
	rows, err := tx.Query(ctx, derivativeReclaimCandidatesSQL, library, backend, ids, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := []derivativeReclaimCandidate{}
	for rows.Next() {
		var raw []byte
		var candidate derivativeReclaimCandidate
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &candidate); err != nil {
			return nil, err
		}
		if canonicalDerivativeReclaimCandidate(library, candidate) {
			candidates = append(candidates, candidate)
		}
	}
	return candidates, rows.Err()
}

// Canonical ordinary keys are required independently of mutable DB purpose.
// In particular, a malformed derivative row must never authorize unlinking an
// original, source cache or Deep Zoom namespace. Resume reuses this predicate.
func canonicalDerivativeReclaimCandidate(library string, candidate derivativeReclaimCandidate) bool {
	oldKey, err := storage.DerivativeObjectKey(library, candidate.FormatKey, candidate.Extension, candidate.SHA256)
	if err != nil || candidate.Key != oldKey {
		return false
	}
	replacementKey, err := storage.DerivativeObjectKey(library, candidate.ReplacementFormatKey, candidate.ReplacementExtension, candidate.ReplacementSHA256)
	return err == nil && candidate.ReplacementKey == replacementKey && candidate.FormatKey == candidate.ReplacementFormatKey
}

func sameDerivativeReclaimCandidate(left, right derivativeReclaimCandidate) bool {
	a, _ := json.Marshal(left)
	b, _ := json.Marshal(right)
	return string(a) == string(b)
}

func (reclaimer *DerivativeReclaimer) Execute(ctx context.Context, request DerivativeReclaimRequest) (DerivativeReclaimResult, error) {
	request, cursor, err := normalizeDerivativeReclaimRequest(request, reclaimer.store.BackendKey())
	if err != nil || !digestPattern.MatchString(request.ConfirmDigest) {
		return DerivativeReclaimResult{}, ErrDerivativeReclaimInvalidInput
	}
	result := DerivativeReclaimResult{State: "partial"}
	err = reclaimer.guard.WithReclamationGuard(ctx, func() error {
		batch, err := reclaimer.preview(ctx, request, cursor)
		if err != nil {
			return err
		}
		result.Mode = batch.Preview.Mode
		if request.ConfirmDigest != batch.Preview.Digest {
			return ErrDerivativeReclaimPreviewChanged
		}
		if batch.Preview.State == "busy" {
			result.State = "busy"
			return nil
		}
		for _, item := range batch.Items {
			result.Considered++
			if item.ClaimID == "" {
				claimed, busy, err := reclaimer.claim(ctx, request.LibraryID, &item)
				if err != nil {
					return err
				}
				if busy {
					result.State = "busy"
					if result.Reclaimed+result.Retained > 0 {
						result.State = "partial"
					}
					return nil
				}
				if !claimed {
					result.Retained++
					continue
				}
			}
			outcome, err := reclaimer.effect(ctx, request.LibraryID, item)
			if err != nil {
				return err
			}
			switch outcome {
			case "deleted", "already_missing":
				result.Reclaimed++
				result.ReclaimedLogicalBytes += item.Candidate.Bytes
				if outcome == "already_missing" {
					result.AlreadyMissing++
				}
			default:
				result.Retained++
			}
		}
		result.State = "completed"
		return nil
	})
	return result, derivativeReclaimSafeError(ctx, err)
}

// lockReclamationScope discovers bindings before library exclusion and checks
// the discovery again afterwards. A changed attachment never causes acquisition
// of a newly discovered binding after the library. One effect has one asset;
// the explicit ORDER BY retains the canonical ordering if the witness expands.
func (reclaimer *DerivativeReclaimer) lockReclamationScope(ctx context.Context, tx pgx.Tx, library string, candidate derivativeReclaimCandidate) (bool, bool, error) {
	var discovered string
	err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT source_binding_id::text FROM carlina.source_assets WHERE asset_id=$1::uuid AND library_id=$2::uuid),'')`, candidate.AssetID, library).Scan(&discovered)
	if err != nil {
		return false, false, err
	}
	if discovered != "" {
		rows, err := tx.Query(ctx, `SELECT source_binding_id FROM carlina.source_bindings WHERE library_id=$1::uuid AND source_binding_id=$2::uuid ORDER BY source_binding_id FOR UPDATE`, library, discovered)
		if err != nil {
			return false, false, err
		}
		for rows.Next() {
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return false, false, err
		}
	}
	var storeID string
	err = tx.QueryRow(ctx, `SELECT library.derivative_store_id::text FROM carlina.libraries library WHERE library.library_id=$1::uuid FOR UPDATE`, library).Scan(&storeID)
	if err != nil {
		return false, false, err
	}
	var current string
	err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT source_binding_id::text FROM carlina.source_assets WHERE asset_id=$1::uuid AND library_id=$2::uuid),'')`, candidate.AssetID, library).Scan(&current)
	if err != nil {
		return false, false, err
	}
	if current != discovered {
		return false, false, ErrDerivativeReclaimPreviewChanged
	}
	// An admitted image publisher may already hold an artifact row while
	// waiting for the library. Detect its durable job before waiting on any
	// asset/blob/source-authority row; the caller must release this transaction
	// on busy rather than invert that publication lock path.
	var busy bool
	if err = tx.QueryRow(ctx, derivativeReclaimBusySQL, library).Scan(&busy); err != nil || busy {
		return false, busy, err
	}

	// Store/asset/physical tuple locks follow the library. No scheduling advisory
	// lock is taken: image admissions own that lock before the library.
	if _, err = tx.Exec(ctx, `SELECT 1 FROM carlina.stores WHERE store_id=$1::uuid FOR SHARE`, candidate.StoreID); err != nil {
		return false, false, err
	}
	if _, err = tx.Exec(ctx, `SELECT 1 FROM carlina.assets WHERE asset_id=$1::uuid AND library_id=$2::uuid FOR SHARE`, candidate.AssetID, library); err != nil {
		return false, false, err
	}
	if _, err = tx.Exec(ctx, `SELECT 1 FROM carlina.blobs WHERE blob_id=ANY($1::uuid[]) ORDER BY blob_id FOR UPDATE`, []string{candidate.BlobID, candidate.ReplacementBlobID}); err != nil {
		return false, false, err
	}
	return current == candidate.SourceBindingID && storeID == candidate.StoreID, false, nil
}

func (reclaimer *DerivativeReclaimer) validate(ctx context.Context, tx pgx.Tx, library string, candidate derivativeReclaimCandidate, state string) (bool, bool, error) {
	current, busy, err := reclaimer.lockReclamationScope(ctx, tx, library, candidate)
	if err != nil || !current {
		return false, busy, err
	}
	if !canonicalDerivativeReclaimCandidate(library, candidate) {
		return false, false, nil
	}
	var bindingKind string
	if candidate.SourceBindingID != "" {
		if err = tx.QueryRow(ctx, `SELECT kind FROM carlina.source_bindings WHERE source_binding_id=$1::uuid`, candidate.SourceBindingID).Scan(&bindingKind); err != nil {
			return false, false, err
		}
	}
	if err = access.LockCurrentAssetSourceAuthority(ctx, tx, candidate.AssetID, library, bindingKind); err != nil {
		if errors.Is(err, access.ErrSourceAuthorityLost) {
			return false, false, nil
		}
		return false, false, err
	}
	candidates, err := loadDerivativeReclaimCandidates(ctx, tx, library, reclaimer.store.BackendKey(), []string{candidate.BlobID}, state)
	return len(candidates) == 1 && sameDerivativeReclaimCandidate(candidates[0], candidate), false, err
}

func (reclaimer *DerivativeReclaimer) claim(ctx context.Context, library string, item *derivativeReclaimItem) (bool, bool, error) {
	tx, err := reclaimer.repository.pool.Begin(ctx)
	if err != nil {
		return false, false, err
	}
	defer rollback(tx)
	eligible, busy, err := reclaimer.validate(ctx, tx, library, item.Candidate, "available")
	if err != nil || !eligible {
		return false, busy, err
	}
	raw, err := json.Marshal(item.Candidate)
	if err != nil {
		return false, false, err
	}
	c := item.Candidate
	err = tx.QueryRow(ctx, `INSERT INTO carlina.derivative_blob_reclamations(blob_id,library_id,store_id,object_key,sha256,byte_length,media_type,source_derivative_id,replacement_derivative_id,replacement_blob_id,snapshot) VALUES($1::uuid,$2::uuid,$3::uuid,$4,$5,$6,$7,$8::uuid,$9::uuid,$10::uuid,$11::jsonb) RETURNING reclamation_id::text`, c.BlobID, library, c.StoreID, c.Key, c.SHA256, c.Bytes, c.MediaType, c.DerivativeID, c.ReplacementDerivativeID, c.ReplacementBlobID, raw).Scan(&item.ClaimID)
	if err != nil {
		return false, false, err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.blobs SET state='deleting' WHERE blob_id=$1::uuid AND state='available'`, c.BlobID); err != nil {
		return false, false, err
	}
	if err = writeDerivativeReclaimAudit(ctx, tx, library, item.ClaimID, "claimed"); err != nil {
		return false, false, err
	}
	return true, false, tx.Commit(ctx)
}

// verify reads at most expected+1 bytes through a bounded store reader. Hashes
// supplied by Stat are descriptive only and never replace streaming validation.
func (reclaimer *DerivativeReclaimer) verify(ctx context.Context, key, digest string, size int64) (missing, exact bool, err error) {
	if size < 1 || size > derivativeReclaimMaximumBytes || !digestPattern.MatchString(digest) {
		return false, false, nil
	}
	info, err := reclaimer.store.Stat(ctx, key)
	if errors.Is(err, storage.ErrObjectNotFound) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if info.Key != key || info.Bytes != size {
		return false, false, nil
	}
	opened, err := reclaimer.store.Open(ctx, key, 0, size)
	if errors.Is(err, storage.ErrObjectNotFound) {
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	hash := sha256.New()
	n, readErr := io.Copy(hash, io.LimitReader(opened.Reader, size+1))
	closeErr := opened.Reader.Close()
	if readErr != nil {
		return false, false, readErr
	}
	if closeErr != nil {
		return false, false, closeErr
	}
	return false, n == size && opened.Offset == 0 && opened.Length == size && opened.Object.Bytes == size && hex.EncodeToString(hash.Sum(nil)) == digest, nil
}

func (reclaimer *DerivativeReclaimer) effect(ctx context.Context, library string, item derivativeReclaimItem) (string, error) {
	tx, err := reclaimer.repository.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer rollback(tx)
	eligible, busy, err := reclaimer.validate(ctx, tx, library, item.Candidate, "deleting")
	if err != nil {
		return "", err
	}
	if busy {
		// A publisher can hold an artifact row while waiting for the library.
		// Release every authority lock before the no-delete bookkeeping pass
		// obtains that row. The outer physical EX guard remains held.
		if err = tx.Rollback(ctx); err != nil {
			return "", err
		}
		return reclaimer.retainBusyClaim(ctx, library, item)
	}

	var state string
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT state,snapshot FROM carlina.derivative_blob_reclamations WHERE reclamation_id=$1::uuid AND library_id=$2::uuid FOR UPDATE`, item.ClaimID, library).Scan(&state, &raw)
	if err != nil {
		return "", err
	}
	var persisted derivativeReclaimCandidate
	if json.Unmarshal(raw, &persisted) != nil || !sameDerivativeReclaimCandidate(persisted, item.Candidate) || state != "claimed" {
		return "", ErrDerivativeReclaimPreviewChanged
	}
	c := item.Candidate
	outcome := "protected"
	oldMissing, oldExact, err := reclaimer.verify(ctx, c.Key, c.SHA256, c.Bytes)
	if err != nil {
		return "", err
	}
	if eligible {
		_, replacementExact, err := reclaimer.verify(ctx, c.ReplacementKey, c.ReplacementSHA256, c.ReplacementBytes)
		if err != nil {
			return "", err
		}
		switch {
		case !replacementExact:
			outcome = "replacement_unavailable"
		case !oldMissing && !oldExact:
			outcome = "object_conflict"
		default:
			// A committed unavailable state already exists. Keep the library lock and
			// physical EX guard until both the effect and acknowledgement finish.
			if err = reclaimer.store.Delete(ctx, c.Key); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
				return "", err
			}
			outcome = "deleted"
			if oldMissing || errors.Is(err, storage.ErrObjectNotFound) {
				outcome = "already_missing"
			}
		}
	}
	blobState := "orphaned"
	claimState := "retained"
	if outcome == "deleted" || outcome == "already_missing" {
		claimState = "reclaimed"
	} else if oldExact {
		blobState = "available"
	}
	// Never advertise absent or conflicting bytes. The exact tuple predicate
	// prevents recovery from reinterpreting unrelated catalog facts in place.
	tag, err := tx.Exec(ctx, `UPDATE carlina.blobs SET state=$2 WHERE blob_id=$1::uuid AND state='deleting' AND store_id=$3::uuid AND object_key=$4 AND sha256=$5 AND byte_length=$6 AND media_type=$7`, c.BlobID, blobState, c.StoreID, c.Key, c.SHA256, c.Bytes, c.MediaType)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", ErrDerivativeReclaimPreviewChanged
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.derivative_blob_reclamations SET state=$2,outcome=$3,completed_at=clock_timestamp() WHERE reclamation_id=$1::uuid AND state='claimed'`, item.ClaimID, claimState, outcome); err != nil {
		return "", err
	}
	if err = writeDerivativeReclaimAudit(ctx, tx, library, item.ClaimID, outcome); err != nil {
		return "", err
	}
	return outcome, tx.Commit(ctx)
}

// retainBusyClaim is deliberately not a reclamation attempt. It acquires no
// library, source or scheduling lock and never deletes bytes or admits work.
// The caller has rolled back its authority transaction but still holds store
// EX, allowing an older publisher to finish before this exact blob lock waits.
func (reclaimer *DerivativeReclaimer) retainBusyClaim(ctx context.Context, library string, item derivativeReclaimItem) (string, error) {
	tx, err := reclaimer.repository.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer rollback(tx)
	c := item.Candidate
	var found bool
	err = tx.QueryRow(ctx, `SELECT TRUE FROM carlina.blobs WHERE blob_id=$1::uuid AND library_id=$2::uuid AND store_id=$3::uuid AND object_key=$4 AND sha256=$5 AND byte_length=$6 AND media_type=$7 AND purpose='derivative' AND state='deleting' FOR UPDATE`, c.BlobID, library, c.StoreID, c.Key, c.SHA256, c.Bytes, c.MediaType).Scan(&found)
	if err != nil {
		return "", err
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT snapshot FROM carlina.derivative_blob_reclamations WHERE reclamation_id=$1::uuid AND state='claimed' AND blob_id=$2::uuid AND library_id=$3::uuid AND store_id=$4::uuid AND object_key=$5 AND sha256=$6 AND byte_length=$7 AND media_type=$8 AND source_derivative_id=$9::uuid AND replacement_derivative_id=$10::uuid AND replacement_blob_id=$11::uuid FOR UPDATE`, item.ClaimID, c.BlobID, library, c.StoreID, c.Key, c.SHA256, c.Bytes, c.MediaType, c.DerivativeID, c.ReplacementDerivativeID, c.ReplacementBlobID).Scan(&raw)
	if err != nil {
		return "", err
	}
	var persisted derivativeReclaimCandidate
	if json.Unmarshal(raw, &persisted) != nil || !sameDerivativeReclaimCandidate(persisted, c) {
		return "", ErrDerivativeReclaimPreviewChanged
	}
	_, exact, err := reclaimer.verify(ctx, c.Key, c.SHA256, c.Bytes)
	if err != nil {
		return "", err
	}
	state := "orphaned"
	if exact {
		state = "available"
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.blobs SET state=$2 WHERE blob_id=$1::uuid`, c.BlobID, state); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE carlina.derivative_blob_reclamations SET state='retained',outcome='busy',completed_at=clock_timestamp() WHERE reclamation_id=$1::uuid`, item.ClaimID); err != nil {
		return "", err
	}
	// The immutable claim is the audit subject and already records its library.
	// Omitting audit.library_id avoids an implicit library FK lock in this
	// deliberately authority-free bookkeeping transaction.
	if _, err = tx.Exec(ctx, `INSERT INTO carlina.audit_events(event_type,subject_type,subject_id,details) VALUES('derivative.reclamation','derivative_reclamation',$1,jsonb_build_object('outcome','busy'))`, item.ClaimID); err != nil {
		return "", err
	}
	return "busy", tx.Commit(ctx)
}

func writeDerivativeReclaimAudit(ctx context.Context, tx pgx.Tx, library, claim, outcome string) error {
	_, err := tx.Exec(ctx, `INSERT INTO carlina.audit_events(library_id,event_type,subject_type,subject_id,details) VALUES($1::uuid,'derivative.reclamation','derivative_reclamation',$2,jsonb_build_object('outcome',$3::text))`, library, claim, outcome)
	return err
}
