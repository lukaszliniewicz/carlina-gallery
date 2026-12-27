package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func TestDerivativeReclaimRequestScopeAndCanonicalCursor(t *testing.T) {
	t.Parallel()
	const library = "ca710000-0000-4000-8000-000000000001"
	const blob = "ca710000-0000-4000-8000-000000000002"
	cursor := derivativeReclaimCursor{Version: 1, Library: library, Backend: "derivatives.test", At: time.Unix(12, 34).UTC(), Blob: blob}
	token := encodeDerivativeReclaimCursor(cursor)
	request, decoded, e := normalizeDerivativeReclaimRequest(DerivativeReclaimRequest{LibraryID: library, Cursor: token}, cursor.Backend)
	if e != nil || request.Limit != 16 || decoded != cursor {
		t.Fatalf("canonical cursor/default limit error=%v", e)
	}
	for _, mutate := range []func(*derivativeReclaimCursor){func(c *derivativeReclaimCursor) { c.Version = 2 }, func(c *derivativeReclaimCursor) { c.Library = blob }, func(c *derivativeReclaimCursor) { c.Backend = "other" }, func(c *derivativeReclaimCursor) { c.Blob = "invalid" }, func(c *derivativeReclaimCursor) { c.At = time.Time{} }} {
		changed := cursor
		mutate(&changed)
		if _, _, e = normalizeDerivativeReclaimRequest(DerivativeReclaimRequest{LibraryID: library, Cursor: encodeDerivativeReclaimCursor(changed)}, cursor.Backend); !errors.Is(e, ErrDerivativeReclaimInvalidInput) {
			t.Fatalf("widened cursor error=%v", e)
		}
	}
	for _, limit := range []int{-1, 51} {
		if _, _, e = normalizeDerivativeReclaimRequest(DerivativeReclaimRequest{LibraryID: library, Limit: limit}, cursor.Backend); !errors.Is(e, ErrDerivativeReclaimInvalidInput) {
			t.Fatalf("limit %d error=%v", limit, e)
		}
	}
}

func TestDerivativeReclaimStreamingVerificationAndRedaction(t *testing.T) {
	t.Parallel()
	body := "synthetic-exact-object"
	digest := sha256.Sum256([]byte(body))
	sha := hex.EncodeToString(digest[:])
	for _, scenario := range []string{"exact", "missing", "wrong_length", "wrong_hash", "lying_stat", "read_failure"} {
		t.Run(scenario, func(t *testing.T) {
			store := &derivativeReclaimReaderStore{body: body, size: int64(len(body))}
			switch scenario {
			case "missing":
				store.missing = true
			case "wrong_length":
				store.size++
			case "wrong_hash":
				store.body = strings.Repeat("x", len(body))
			case "lying_stat":
				store.body += "x"
			case "read_failure":
				store.failure = true
			}
			r := DerivativeReclaimer{store: store}
			missing, exact, e := r.verify(context.Background(), "private-key", sha, int64(len(body)))
			if scenario == "read_failure" {
				if e == nil || derivativeReclaimSafeError(context.Background(), e) != ErrDerivativeReclaimUnavailable {
					t.Fatal("private diagnostic escaped closed error contract")
				}
				return
			}
			if e != nil || missing != (scenario == "missing") || exact != (scenario == "exact") {
				t.Fatalf("missing=%t exact=%t err=%v", missing, exact, e)
			}
			if store.read > int64(len(body))+1 {
				t.Fatal("verification exceeded declared bound")
			}
		})
	}
	if _, _, e := (&DerivativeReclaimer{store: &derivativeReclaimReaderStore{}}).verify(context.Background(), "private-key", sha, derivativeReclaimMaximumBytes+1); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if derivativeReclaimSafeError(ctx, errors.New("private credential /path")) != context.Canceled {
		t.Fatal("context cancellation did not propagate")
	}
}

func TestDerivativeReclaimPublicJSONHasNoPrivateSnapshot(t *testing.T) {
	t.Parallel()
	for _, value := range []any{DerivativeReclaimPreview{State: "preview", Mode: "obsolete", Digest: strings.Repeat("a", 64)}, DerivativeReclaimResult{State: "completed", Mode: "resume"}} {
		raw, e := json.Marshal(value)
		if e != nil {
			t.Fatal(e)
		}
		for _, private := range []string{"object_key", "sha256", "asset_id", "blob_id", "library_id", "store_id", "snapshot", "path"} {
			if strings.Contains(string(raw), private) {
				t.Fatalf("public JSON includes %s", private)
			}
		}
	}
}

type derivativeReclaimReaderStore struct {
	storage.ObjectStore
	body             string
	size, read       int64
	missing, failure bool
}

func (s *derivativeReclaimReaderStore) Stat(_ context.Context, key string) (storage.ObjectInfo, error) {
	if s.missing {
		return storage.ObjectInfo{}, storage.ErrObjectNotFound
	}
	return storage.ObjectInfo{Key: key, Bytes: s.size}, nil
}
func (s *derivativeReclaimReaderStore) Open(_ context.Context, key string, offset, length int64) (storage.ReadResult, error) {
	reader := io.Reader(strings.NewReader(s.body))
	if s.failure {
		reader = derivativeReclaimErrorReader{}
	}
	return storage.ReadResult{Reader: io.NopCloser(&derivativeReclaimCountingReader{reader: reader, count: &s.read}), Object: storage.ObjectInfo{Key: key, Bytes: s.size}, Offset: offset, Length: length}, nil
}

type derivativeReclaimCountingReader struct {
	reader io.Reader
	count  *int64
}

func (r *derivativeReclaimCountingReader) Read(p []byte) (int, error) {
	n, e := r.reader.Read(p)
	*r.count += int64(n)
	return n, e
}

type derivativeReclaimErrorReader struct{}

func (derivativeReclaimErrorReader) Read([]byte) (int, error) {
	return 0, errors.New("private fixture credential /path")
}

func TestDerivativeReclaimCanonicalOrdinaryKeys(t *testing.T) {
	t.Parallel()
	const library = "ca710000-0000-4000-8000-000000000001"
	oldSHA, newSHA := strings.Repeat("a", 64), strings.Repeat("b", 64)
	oldKey, e := storage.DerivativeObjectKey(library, "jpeg", "jpg", oldSHA)
	if e != nil {
		t.Fatal(e)
	}
	newKey, e := storage.DerivativeObjectKey(library, "jpeg", "jpg", newSHA)
	if e != nil {
		t.Fatal(e)
	}
	candidate := derivativeReclaimCandidate{Key: oldKey, SHA256: oldSHA, FormatKey: "jpeg", Extension: "jpg", ReplacementKey: newKey, ReplacementSHA256: newSHA, ReplacementFormatKey: "jpeg", ReplacementExtension: "jpg"}
	if !canonicalDerivativeReclaimCandidate(library, candidate) {
		t.Fatal("canonical ordinary tuple refused")
	}
	original, _ := storage.OriginalObjectKey(library, oldSHA)
	cache, _ := storage.CacheObjectKey(library, newSHA)
	for _, mutate := range []func(*derivativeReclaimCandidate){
		func(c *derivativeReclaimCandidate) { c.Key = original }, func(c *derivativeReclaimCandidate) { c.ReplacementKey = cache },
		func(c *derivativeReclaimCandidate) { c.Key = "libraries/" + library + "/deep-zoom/old" }, func(c *derivativeReclaimCandidate) { c.Extension = "png" },
		func(c *derivativeReclaimCandidate) { c.ReplacementFormatKey = "avif" }, func(c *derivativeReclaimCandidate) { c.ReplacementExtension = "avif" },
	} {
		changed := candidate
		mutate(&changed)
		if canonicalDerivativeReclaimCandidate(library, changed) {
			t.Fatal("noncanonical ordinary tuple admitted")
		}
	}
}
