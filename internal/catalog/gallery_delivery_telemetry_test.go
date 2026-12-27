package catalog

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
)

func TestNormalizeDeliveryTelemetryClassification(t *testing.T) {
	for input, want := range map[string]string{
		"micro": "micro", " DENSE ": "dense", "catalogue": "catalogue",
		"tile": "tile", "screen": "screen", "lightbox": "lightbox", "zoom": "other",
		"original": "other", "": "other",
	} {
		if got := normalizeDeliveryTelemetryRecipe(input); got != want {
			t.Errorf("recipe normalization %q=%q, want %q", input, got, want)
		}
	}
	for input, want := range map[string]string{
		"jpeg": "jpeg", " JXL ": "jxl", "avif": "avif", "png": "other", "": "other",
	} {
		if got := normalizeDeliveryTelemetryFormat(input); got != want {
			t.Errorf("format normalization %q=%q, want %q", input, got, want)
		}
	}
}

func TestDerivativeDeliveryCacheFillCommitsAfterCompleteAcceptedBody(t *testing.T) {
	const body = "encoded derivative body"
	key := derivativecache.Key{
		BackendKey: "derivatives", ObjectKey: "objects/one", SHA256: sha256.Sum256([]byte(body)), Bytes: int64(len(body)),
	}
	cache, err := derivativecache.New(128, 128)
	if err != nil {
		t.Fatal(err)
	}
	fill, err := cache.BeginFill(key, derivativecache.Ordinary)
	if err != nil {
		t.Fatal(err)
	}
	delivery := Delivery{
		Reader: io.NopCloser(strings.NewReader(body)), Bytes: key.Bytes, Length: key.Bytes,
		cacheFill: &derivativeCacheFill{fill: fill, digest: sha256.New(), expected: key.SHA256, active: true},
	}
	written, err := io.Copy(io.Discard, delivery.DerivativeReader())
	if err != nil || written != key.Bytes {
		t.Fatalf("visible stream = %d bytes, %v", written, err)
	}
	delivery.FinalizeDerivativeCache(true, written)
	lease, err := cache.Lookup(key, 0, key.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	got, err := io.ReadAll(lease)
	if err != nil || string(got) != body {
		t.Fatalf("cached body = %q, %v; want %q", got, err, body)
	}
	stats := cache.Stats()
	if stats.FillStarted != 1 || stats.FillCommitted != 1 || stats.FillAborted != 0 || stats.Hits != 1 {
		t.Fatalf("cache stats = %+v, want one committed fill and hit", stats)
	}
}

func TestDerivativeDeliveryCacheFillAbortsOnShortOrUnacceptedBody(t *testing.T) {
	const body = "short body"
	key := derivativecache.Key{
		BackendKey: "derivatives", ObjectKey: "objects/two", SHA256: sha256.Sum256([]byte(body)), Bytes: int64(len(body)),
	}
	cache, err := derivativecache.New(128, 128)
	if err != nil {
		t.Fatal(err)
	}
	fill, err := cache.BeginFill(key, derivativecache.Ordinary)
	if err != nil {
		t.Fatal(err)
	}
	delivery := Delivery{
		Reader: io.NopCloser(strings.NewReader(body)), Bytes: key.Bytes, Length: key.Bytes,
		cacheFill: &derivativeCacheFill{fill: fill, digest: sha256.New(), expected: key.SHA256, active: true},
	}
	if _, err := io.Copy(io.Discard, delivery.DerivativeReader()); err != nil {
		t.Fatal(err)
	}
	delivery.FinalizeDerivativeCache(true, key.Bytes-1)
	if _, err := cache.Lookup(key, 0, key.Bytes); !errors.Is(err, derivativecache.ErrCacheMiss) {
		t.Fatalf("aborted fill lookup error = %v, want cache miss", err)
	}
	stats := cache.Stats()
	if stats.FillStarted != 1 || stats.FillCommitted != 0 || stats.FillAborted != 1 || stats.ReservedBytes != 0 {
		t.Fatalf("cache stats = %+v, want aborted released fill", stats)
	}
}

func TestDerivativeDeliveryCacheFillAbortsOnHashMismatch(t *testing.T) {
	const body = "hash mismatch"
	key := derivativecache.Key{
		BackendKey: "derivatives", ObjectKey: "objects/three", SHA256: sha256.Sum256([]byte("different")), Bytes: int64(len(body)),
	}
	cache, err := derivativecache.New(128, 128)
	if err != nil {
		t.Fatal(err)
	}
	fill, err := cache.BeginFill(key, derivativecache.Ordinary)
	if err != nil {
		t.Fatal(err)
	}
	delivery := Delivery{
		Reader: io.NopCloser(strings.NewReader(body)), Bytes: key.Bytes, Length: key.Bytes,
		cacheFill: &derivativeCacheFill{fill: fill, digest: sha256.New(), expected: key.SHA256, active: true},
	}
	if _, err := io.Copy(io.Discard, delivery.DerivativeReader()); err != nil {
		t.Fatal(err)
	}
	delivery.FinalizeDerivativeCache(true, key.Bytes)
	if _, err := cache.Lookup(key, 0, key.Bytes); !errors.Is(err, derivativecache.ErrCacheMiss) {
		t.Fatalf("hash-mismatched fill lookup error = %v, want cache miss", err)
	}
	if stats := cache.Stats(); stats.FillCommitted != 0 || stats.FillAborted != 1 || stats.ReservedBytes != 0 {
		t.Fatalf("cache stats = %+v, want hash-mismatched fill aborted", stats)
	}
}

func TestDeliveryTelemetryErrorExtractionAndRedaction(t *testing.T) {
	storeFailure := errors.New("store failure")
	telemetry := DeliveryTelemetry{
		Recipe: "catalogue", Format: "jpeg",
		AuthorizationDuration: 2 * time.Millisecond, SourceOpenDuration: time.Millisecond,
	}
	err := fmt.Errorf("outer: %w", &deliveryTelemetryError{err: storeFailure, telemetry: telemetry})
	if !errors.Is(err, storeFailure) {
		t.Fatal("telemetry wrapper did not preserve errors.Is")
	}
	got, ok := DeliveryTelemetryFromError(err)
	if !ok || got != telemetry {
		t.Fatalf("DeliveryTelemetryFromError() = (%+v, %t), want (%+v, true)", got, ok, telemetry)
	}
	if _, ok := DeliveryTelemetryFromError(ErrNotFound); ok {
		t.Fatal("authorization error unexpectedly carried telemetry")
	}
	encoded, marshalErr := json.Marshal(telemetry)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if string(encoded) != "{}" {
		t.Fatalf("delivery telemetry JSON leaked private data: %s", encoded)
	}
}
