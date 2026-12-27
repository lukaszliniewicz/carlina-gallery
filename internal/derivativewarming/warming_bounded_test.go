package derivativewarming

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

func makeBoundedWarmCandidates(count int, bytesPerCandidate int64, class derivativecache.AdmissionClass) ([]candidate, map[string][]byte) {
	candidates := make([]candidate, count)
	bodies := make(map[string][]byte, count)
	for index := range candidates {
		body := bytesRepeat(byte(index+1), int(bytesPerCandidate))
		entry := warmTestCandidate(body, class)
		entry.key.BackendKey = "derivative-cohort"
		entry.key.ObjectKey = fmt.Sprintf("bounded/%d", index+1)
		entry.createdAt = time.Unix(int64(count-index), 0)
		entry.completedAt = time.Unix(int64(100+index), 0)
		entry.derivativeID = fmt.Sprintf("d%02d", index+1)
		candidates[index] = entry
		bodies[entry.key.ObjectKey] = body
	}
	return candidates, bodies
}

func bytesRepeat(value byte, count int) []byte {
	body := make([]byte, count)
	for index := range body {
		body[index] = value
	}
	return body
}

func newBoundedScanService(t *testing.T, smallTarget, lightboxTarget int64, batchSize int, bodies map[string][]byte) (*Service, *cohortStore) {
	t.Helper()
	cache, err := derivativecache.NewWithOptions(derivativecache.Options{
		Capacity: smallTarget + lightboxTarget, MaxEntry: smallTarget + lightboxTarget,
		CurationSmallTarget: smallTarget, CurationLightboxTarget: lightboxTarget,
	})
	if err != nil {
		t.Fatal(err)
	}
	store := &cohortStore{bodies: bodies}
	return &Service{
		cache: cache, store: store,
		opts: Options{RecentWindow: time.Hour, BatchSize: batchSize},
		log:  slog.New(slog.NewTextHandler(io.Discard, nil)), awake: make(chan struct{}, 1),
	}, store
}

func cursorID(cursor *candidate) string {
	if cursor == nil {
		return ""
	}
	return cursor.derivativeID
}

func nextBoundedCandidate(candidates []candidate, cursor *candidate) ([]candidate, error) {
	if cursor == nil {
		if len(candidates) == 0 {
			return nil, nil
		}
		return candidates[:1], nil
	}
	for index := range candidates {
		if candidates[index].derivativeID == cursor.derivativeID {
			if index+1 == len(candidates) {
				return nil, nil
			}
			return candidates[index+1 : index+2], nil
		}
	}
	return nil, fmt.Errorf("unexpected cursor %q", cursor.derivativeID)
}

func readFrontier(service *Service) frontier {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.frontier
}

func TestBoundedScanContinuesAfterFourPagesWithoutRestartOrRecharging(t *testing.T) {
	candidates, bodies := makeBoundedWarmCandidates(6, 10, derivativecache.CurationSmall)
	service, store := newBoundedScanService(t, 30, 70, 1, bodies)
	old := frontier{completedAt: time.Unix(1, 0), derivativeID: "old"}
	service.frontier = old
	var cursors []string
	var cutoffs []time.Time
	service.selectCandidatesFn = func(_ context.Context, mark frontier, cursor *candidate, cutoff time.Time) ([]candidate, error) {
		if mark != old {
			t.Fatalf("scan mark = %+v, want retained frontier %+v", mark, old)
		}
		cursors = append(cursors, cursorID(cursor))
		cutoffs = append(cutoffs, cutoff)
		return nextBoundedCandidate(candidates, cursor)
	}

	service.reconcile(context.Background(), true)
	if len(cursors) != 4 || cursorID(service.scan.cursor) != "d04" {
		t.Fatalf("first bounded pass: selects=%v cursor=%q, want four pages through d04", cursors, cursorID(service.scan.cursor))
	}
	if remaining := service.scan.budget.small; remaining != 0 {
		t.Fatalf("first pass small budget remaining = %d, want 0", remaining)
	}
	if store.opens != 3 {
		t.Fatalf("first pass store opens = %d, want 3 candidates within 30-byte budget", store.opens)
	}
	if got := readFrontier(service); got != old {
		t.Fatalf("frontier advanced during partial scan: %+v, want %+v", got, old)
	}

	service.reconcile(context.Background(), true)
	if service.scan != nil {
		t.Fatalf("completed scan still pending at cursor %q", cursorID(service.scan.cursor))
	}
	if want := []string{"", "d01", "d02", "d03", "d04", "d05", "d06"}; fmt.Sprint(cursors) != fmt.Sprint(want) {
		t.Fatalf("selection cursors = %v, want %v", cursors, want)
	}
	if store.opens != 3 {
		t.Fatalf("continued scan recharged its budget: store opens = %d, want 3", store.opens)
	}
	for _, cutoff := range cutoffs {
		if !cutoff.Equal(cutoffs[0]) {
			t.Fatalf("recent cutoff changed across continuation: %v then %v", cutoffs[0], cutoff)
		}
	}
	if got := readFrontier(service); got.derivativeID != "d06" {
		t.Fatalf("completed frontier = %+v, want d06 high-water", got)
	}
}

func TestBoundedScanPreservesCursorAndBudgetAcrossSelectionError(t *testing.T) {
	candidates, bodies := makeBoundedWarmCandidates(3, 10, derivativecache.CurationSmall)
	service, store := newBoundedScanService(t, 30, 70, 1, bodies)
	old := frontier{completedAt: time.Unix(1, 0), derivativeID: "old"}
	service.frontier = old
	failed := false
	var cursors []string
	service.selectCandidatesFn = func(_ context.Context, _ frontier, cursor *candidate, _ time.Time) ([]candidate, error) {
		cursors = append(cursors, cursorID(cursor))
		if cursorID(cursor) == "d01" && !failed {
			failed = true
			return nil, errors.New("temporary selector error")
		}
		return nextBoundedCandidate(candidates, cursor)
	}

	service.reconcile(context.Background(), true)
	if service.scan == nil || cursorID(service.scan.cursor) != "d01" {
		t.Fatalf("selection error lost progress; scan=%+v", service.scan)
	}
	if service.scan.budget.small != 20 || store.opens != 1 {
		t.Fatalf("after selection error budget=%d opens=%d, want 20 remaining / 1 open", service.scan.budget.small, store.opens)
	}
	if got := readFrontier(service); got != old {
		t.Fatalf("frontier advanced before scan completed: %+v", got)
	}

	service.reconcile(context.Background(), true)
	if service.scan != nil || store.opens != 3 {
		t.Fatalf("recovered scan pending=%v opens=%d, want complete / 3", service.scan != nil, store.opens)
	}
	if want := []string{"", "d01", "d01", "d02", "d03"}; fmt.Sprint(cursors) != fmt.Sprint(want) {
		t.Fatalf("selection cursors = %v, want %v", cursors, want)
	}
	if got := readFrontier(service); got.derivativeID != "d03" {
		t.Fatalf("recovered frontier = %+v, want d03", got)
	}
}

func TestOversizeCandidateDoesNotConsumeBytesNeededBySmallerCandidate(t *testing.T) {
	candidates, bodies := makeBoundedWarmCandidates(2, 1, derivativecache.CurationSmall)
	candidates[0].key.Bytes = 80
	bodies[candidates[0].key.ObjectKey] = bytesRepeat(1, 80)
	candidates[0].key.SHA256 = sha256.Sum256(bodies[candidates[0].key.ObjectKey])
	candidates[1].key.Bytes = 60
	bodies[candidates[1].key.ObjectKey] = bytesRepeat(2, 60)
	candidates[1].key.SHA256 = sha256.Sum256(bodies[candidates[1].key.ObjectKey])
	service, store := newBoundedScanService(t, 75, 25, 2, bodies)
	service.selectCandidatesFn = func(_ context.Context, _ frontier, cursor *candidate, _ time.Time) ([]candidate, error) {
		if cursor == nil {
			return candidates, nil
		}
		return nil, nil
	}

	service.reconcile(context.Background(), false)
	if store.opens != 1 {
		t.Fatalf("store opens = %d, want only the smaller candidate", store.opens)
	}
	if _, found := service.cache.Inspect(candidates[0].key); found {
		t.Fatal("oversize candidate unexpectedly became resident")
	}
	if _, found := service.cache.Inspect(candidates[1].key); !found {
		t.Fatal("smaller candidate was blocked by the skipped oversize candidate")
	}
}

func TestNewestResidentRemainsMostRecentAcrossChunkBoundary(t *testing.T) {
	candidates, bodies := makeBoundedWarmCandidates(6, 10, derivativecache.CurationSmall)
	pressureBody := bytesRepeat(250, 50)
	bodies["bounded/pressure"] = pressureBody
	service, _ := newBoundedScanService(t, 75, 25, 1, bodies)
	service.selectCandidatesFn = func(_ context.Context, _ frontier, cursor *candidate, _ time.Time) ([]candidate, error) {
		return nextBoundedCandidate(candidates, cursor)
	}
	service.reconcile(context.Background(), false)
	if service.scan == nil || cursorID(service.scan.cursor) != "d04" {
		t.Fatalf("first chunk ended with scan=%+v, want cursor d04", service.scan)
	}
	service.reconcile(context.Background(), false)
	if service.scan != nil {
		t.Fatal("second chunk did not complete")
	}
	pressure := warmTestCandidate(pressureBody, derivativecache.CurationSmall)
	pressure.key.BackendKey = "derivative-cohort"
	pressure.key.ObjectKey = "bounded/pressure"
	if !service.fill(context.Background(), pressure) {
		t.Fatal("pressure fill failed")
	}
	if _, found := service.cache.Inspect(candidates[5].key); found {
		t.Fatal("oldest admitted candidate survived pressure; chunk boundary inverted LRU order")
	}
	if _, found := service.cache.Inspect(candidates[0].key); !found {
		t.Fatal("newest admitted candidate was evicted under pressure")
	}
}

func TestParentCancellationDropsScanWithoutPublishingOrLooping(t *testing.T) {
	candidates, bodies := makeBoundedWarmCandidates(1, 10, derivativecache.CurationSmall)
	service, store := newBoundedScanService(t, 30, 70, 1, bodies)
	old := frontier{completedAt: time.Unix(1, 0), derivativeID: "old"}
	service.frontier = old
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	selects := 0
	service.selectCandidatesFn = func(context.Context, frontier, *candidate, time.Time) ([]candidate, error) {
		selects++
		cancel()
		return candidates, nil
	}

	service.reconcile(ctx, true)
	if selects != 1 || service.scan != nil || store.opens != 0 {
		t.Fatalf("cancelled reconcile selects=%d scanPending=%t opens=%d, want 1 / false / 0", selects, service.scan != nil, store.opens)
	}
	if got := readFrontier(service); got != old {
		t.Fatalf("parent cancellation published frontier %+v, want %+v", got, old)
	}
}

type oneShotBlockingStore struct {
	*cohortStore
	blockKey string
	block    bool
}

func (store *oneShotBlockingStore) Open(ctx context.Context, key string, offset, length int64) (storage.ReadResult, error) {
	if store.block && key == store.blockKey {
		store.opens++
		<-ctx.Done()
		store.block = false
		return storage.ReadResult{}, ctx.Err()
	}
	return store.cohortStore.Open(ctx, key, offset, length)
}

func TestTimedOutAdmissionReselectsSuffixAndFreshScanRetriesWithoutFrontierAdvance(t *testing.T) {
	candidates, bodies := makeBoundedWarmCandidates(2, 10, derivativecache.CurationSmall)
	service, cohort := newBoundedScanService(t, 30, 70, 2, bodies)
	service.store = &oneShotBlockingStore{cohortStore: cohort, blockKey: candidates[0].key.ObjectKey, block: true}
	old := frontier{completedAt: time.Unix(1, 0), derivativeID: "old"}
	service.frontier = old
	var cursors []string
	service.selectCandidatesFn = func(_ context.Context, mark frontier, cursor *candidate, _ time.Time) ([]candidate, error) {
		if mark != old {
			t.Fatalf("scan mark = %+v, want old frontier %+v", mark, old)
		}
		cursors = append(cursors, cursorID(cursor))
		if cursor == nil {
			return candidates, nil
		}
		if cursor.derivativeID == candidates[0].derivativeID {
			return candidates[1:], nil
		}
		return nil, nil
	}

	service.reconcile(context.Background(), true)
	if service.scan == nil || cursorID(service.scan.cursor) != "d01" || !service.scan.retryable {
		t.Fatalf("timed admission state = %+v, want retryable cursor d01", service.scan)
	}
	if service.scan.budget.small != 20 || readFrontier(service) != old {
		t.Fatalf("timed admission budget/frontier = %d/%+v, want 20/%+v", service.scan.budget.small, readFrontier(service), old)
	}

	service.reconcile(context.Background(), true)
	if service.scan != nil || readFrontier(service) != old {
		t.Fatalf("completed retryable scan pending=%t frontier=%+v; want clear and unchanged", service.scan != nil, readFrontier(service))
	}
	if cursors[1] != "d01" {
		t.Fatalf("continuation cursor = %q, want d01 to reselect the unprocessed suffix", cursors[1])
	}

	service.reconcile(context.Background(), true)
	if service.scan != nil || readFrontier(service).derivativeID != "d02" {
		t.Fatalf("fresh retry scan pending=%t frontier=%+v, want complete at d02", service.scan != nil, readFrontier(service))
	}
	if cursors[2] != "" {
		t.Fatalf("fresh retry did not restart from the old frontier: cursor=%q", cursors[2])
	}
	if cohort.opens != 3 {
		t.Fatalf("store opens=%d, want failed d01 once, d02 once, then retried d01 once", cohort.opens)
	}
}

func TestTickerQueuesFullRepairBehindPendingNewOnlyScan(t *testing.T) {
	candidates, bodies := makeBoundedWarmCandidates(6, 1, derivativecache.CurationSmall)
	service, _ := newBoundedScanService(t, 75, 25, 1, bodies)
	old := frontier{completedAt: time.Unix(1, 0), derivativeID: "old"}
	service.frontier = old
	service.opts.ReconcileInterval = 2 * time.Second
	startupSelected := make(chan struct{})
	pendingStarted := make(chan struct{})
	newOnlyDone := make(chan struct{})
	fullRepairSelected := make(chan struct{})
	coalescedWakeSelected := make(chan struct{})
	var fullRepairOnce, coalescedWakeOnce sync.Once
	callbackErrors := make(chan error, 2)
	var fullCount int
	var pendingNotified bool
	service.listenFn = func(ctx context.Context) { <-ctx.Done() }
	service.selectCandidatesFn = func(_ context.Context, mark frontier, cursor *candidate, _ time.Time) ([]candidate, error) {
		if mark.completedAt.IsZero() {
			fullCount++
			if fullCount == 1 {
				close(startupSelected)
				return nil, nil
			}
			select {
			case <-newOnlyDone:
			default:
				callbackErrors <- errors.New("queued full repair started before the pending new-only scan completed")
			}
			fullRepairOnce.Do(func() { close(fullRepairSelected) })
			return nil, nil
		}
		if mark != old {
			if mark.completedAt.Equal(candidates[len(candidates)-1].completedAt) {
				coalescedWakeOnce.Do(func() { close(coalescedWakeSelected) })
				return nil, nil
			}
			callbackErrors <- fmt.Errorf("new-only mark = %+v, want %+v or completed d06", mark, old)
			return nil, nil
		}
		id := cursorID(cursor)
		if id == "d03" && !pendingNotified {
			pendingNotified = true
			close(pendingStarted)
		}
		page, err := nextBoundedCandidate(candidates, cursor)
		if err == nil && len(page) == 0 && id == "d06" {
			close(newOnlyDone)
		}
		return page, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		service.Run(ctx)
		close(done)
	}()
	select {
	case <-startupSelected:
	case <-time.After(time.Second):
		t.Fatal("startup full scan did not run")
	}
	service.wake()
	select {
	case <-pendingStarted:
	case <-time.After(time.Second):
		t.Fatal("new-only scan did not reach its fourth page")
	}
	service.wake()
	if len(service.awake) != 1 {
		t.Fatalf("coalesced wake buffer length=%d while scan pending, want retained signal", len(service.awake))
	}
	select {
	case <-fullRepairSelected:
	case <-time.After(9 * time.Second):
		cancel()
		<-done
		t.Fatal("periodic full repair did not start after pending new-only scan")
	}
	select {
	case <-coalescedWakeSelected:
	case <-time.After(time.Second):
		cancel()
		<-done
		t.Fatal("coalesced notification was not retained until the pending scan finished")
	}
	select {
	case err := <-callbackErrors:
		cancel()
		<-done
		t.Fatal(err)
	default:
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop after cancellation")
	}
}
