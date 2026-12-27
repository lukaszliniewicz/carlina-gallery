package derivativewarming

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/derivativecache"
	"github.com/lukaszliniewicz/carlina-gallery/internal/storage"
)

type testStore struct {
	key       string
	body      []byte
	err       error
	openCalls *int
	openBytes *int64
}

func (store testStore) BackendKey() string { return "derivative-test" }
func (store testStore) Stage(context.Context, io.Reader, int64) (storage.StagedObject, error) {
	return storage.StagedObject{}, errors.New("unused")
}
func (store testStore) ReadStagedPrefix(context.Context, storage.StagedObject, int) ([]byte, error) {
	return nil, errors.New("unused")
}
func (store testStore) Commit(context.Context, storage.StagedObject, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("unused")
}
func (store testStore) Abort(context.Context, storage.StagedObject) error {
	return errors.New("unused")
}
func (store testStore) Stat(context.Context, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("unused")
}
func (store testStore) Open(_ context.Context, key string, offset, length int64) (storage.ReadResult, error) {
	if store.openCalls != nil {
		*store.openCalls++
	}
	if store.openBytes != nil {
		*store.openBytes += length
	}
	if store.err != nil {
		return storage.ReadResult{}, store.err
	}
	if key != store.key || offset != 0 || length != int64(len(store.body)) {
		return storage.ReadResult{}, errors.New("unexpected read")
	}
	return storage.ReadResult{Reader: io.NopCloser(bytes.NewReader(store.body)), Object: storage.ObjectInfo{Key: key, Bytes: int64(len(store.body))}, Offset: offset, Length: length}, nil
}

func TestFailedAttemptsStayByteBoundedAndKeepFrontier(t *testing.T) {
	t.Parallel()
	cache, err := derivativecache.New(100, 100)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	var attempted int64
	service := &Service{
		cache:    cache,
		store:    testStore{err: errors.New("temporary"), openCalls: &calls, openBytes: &attempted},
		frontier: frontier{completedAt: time.Unix(10, 0), derivativeID: "prior"},
	}
	candidates := make([]candidate, 0, 3)
	for _, value := range []byte{'a', 'b', 'c'} {
		body := bytes.Repeat([]byte{value}, 30)
		candidate := warmTestCandidate(body, derivativecache.CurationSmall)
		candidate.completedAt, candidate.derivativeID = time.Unix(11, 0), string(value)
		candidates = append(candidates, candidate)
	}
	budget := service.admissionBudget(true) // small target is exactly 75 bytes.
	if retryable, _ := service.admitCandidates(context.Background(), candidates, &budget); !retryable {
		t.Fatal("failed opens were treated as terminal")
	}
	if calls != 2 || attempted != 60 {
		t.Fatalf("failed warming attempts = %d calls / %d bytes, want 2 / 60 below 75-byte class budget", calls, attempted)
	}
	service.mu.Lock()
	got := service.frontier
	service.mu.Unlock()
	if got.derivativeID != "prior" || !got.completedAt.Equal(time.Unix(10, 0)) {
		t.Fatalf("frontier advanced after retryable bounded failures: %+v", got)
	}
}
func (store testStore) Delete(context.Context, string) error { return errors.New("unused") }
func (store testStore) CleanupStaging(context.Context, time.Time, int) (int, error) {
	return 0, errors.New("unused")
}
func (store testStore) Probe(context.Context) error { return errors.New("unused") }

func warmTestCandidate(body []byte, class derivativecache.AdmissionClass) candidate {
	return candidate{key: derivativecache.Key{BackendKey: "derivative-test", ObjectKey: "opaque", SHA256: sha256.Sum256(body), Bytes: int64(len(body))}, class: class}
}

func TestFillCommitsOnlyExactVerifiedCompleteBody(t *testing.T) {
	t.Parallel()
	body := []byte("newest photo derivative")
	cache, err := derivativecache.New(1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{cache: cache, store: testStore{key: "opaque", body: body}}
	candidate := warmTestCandidate(body, derivativecache.CurationSmall)
	service.fill(context.Background(), candidate)
	if class, found := cache.Inspect(candidate.key); !found || class != derivativecache.CurationSmall {
		t.Fatalf("cache Inspect() = %v, %v; want curation-small resident", class, found)
	}
}

func TestFillAbortsOnVerificationFailure(t *testing.T) {
	t.Parallel()
	body := []byte("newest photo derivative")
	cache, err := derivativecache.New(1024, 1024)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{cache: cache, store: testStore{key: "opaque", body: []byte("different")}}
	candidate := warmTestCandidate(body, derivativecache.CurationLightbox)
	service.fill(context.Background(), candidate)
	if _, found := cache.Inspect(candidate.key); found {
		t.Fatal("unverified body became resident")
	}
	if stats := cache.Stats(); stats.InFlightFills != 0 || stats.FillAborted != 1 {
		t.Fatalf("cache stats = %+v, want one aborted fill", stats)
	}
}

func TestWakeCoalescesEmptySignals(t *testing.T) {
	t.Parallel()
	service := &Service{awake: make(chan struct{}, 1)}
	service.wake()
	service.wake()
	if got := len(service.awake); got != 1 {
		t.Fatalf("coalesced wake count = %d, want 1", got)
	}
}

func TestRunUsesFullPeriodicReconciliationAndFrontierWake(t *testing.T) {
	t.Parallel()
	cache, err := derivativecache.New(64, 64)
	if err != nil {
		t.Fatal(err)
	}
	calls := make(chan bool, 8)
	service := &Service{
		cache:       cache,
		opts:        Options{ReconcileInterval: 10 * time.Millisecond},
		awake:       make(chan struct{}, 1),
		reconcileFn: func(_ context.Context, newOnly bool) { calls <- newOnly },
		listenFn:    func(ctx context.Context) { <-ctx.Done() },
	}
	// The test seam records the low-latency/new-only flag directly. A false
	// value is the authoritative full-window mode; the listener wake below is
	// deliberately the true frontier mode.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		service.Run(ctx)
		close(done)
	}()
	waitCall := func(want bool) {
		t.Helper()
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		for {
			select {
			case got := <-calls:
				if got == want {
					return
				}
			case <-deadline.C:
				t.Fatalf("reconciliation mode %t was not observed", want)
			}
		}
	}
	waitCall(false) // startup full pass
	service.wake()
	waitCall(true)  // notification frontier pass
	waitCall(false) // ticker remains authoritative/full, not frontier-only
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("warming run did not stop after cancellation")
	}
}

func TestNewOnlyAdmissionReplacesOlderFullProtectedClass(t *testing.T) {
	t.Parallel()
	oldBody := bytes.Repeat([]byte("o"), 75)
	newBody := bytes.Repeat([]byte("n"), 75)
	cache, err := derivativecache.New(100, 100)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{cache: cache, store: testStore{key: "opaque", body: oldBody}}
	old := warmTestCandidate(oldBody, derivativecache.CurationSmall)
	if !service.fill(context.Background(), old) {
		t.Fatal("initial protected fill failed")
	}
	if got := cache.Stats().CurationSmallBytes; got != 75 {
		t.Fatalf("initial small occupancy = %d, want full target 75", got)
	}
	newer := warmTestCandidate(newBody, derivativecache.CurationSmall)
	newer.createdAt, newer.completedAt, newer.derivativeID = time.Now(), time.Now(), "newer"
	service.store = testStore{key: "opaque", body: newBody}
	budget := service.admissionBudget(true)
	_, _ = service.admitCandidates(context.Background(), []candidate{newer}, &budget)
	if _, found := cache.Inspect(old.key); found {
		t.Fatal("older full protected entry remained resident after newer admission")
	}
	if class, found := cache.Inspect(newer.key); !found || class != derivativecache.CurationSmall {
		t.Fatalf("newer protected entry = %v, %v; want resident small entry", class, found)
	}
}

func TestAuthoritativeAdmissionUsesFullTargetWithResidentsAndLateCandidate(t *testing.T) {
	t.Parallel()
	cache, err := derivativecache.NewWithOptions(derivativecache.Options{
		Capacity: 100, MaxEntry: 100, CurationSmallTarget: 75, CurationLightboxTarget: 25,
	})
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{cache: cache}
	residentBody := bytes.Repeat([]byte("r"), 25)
	resident := warmTestCandidate(residentBody, derivativecache.CurationSmall)
	service.store = testStore{key: "opaque", body: residentBody}
	if !service.fill(context.Background(), resident) {
		t.Fatal("resident fill failed")
	}

	// A full periodic pass must charge an already-resident newest candidate
	// before considering an older 75-byte candidate. Otherwise it would admit
	// 100 protected bytes even though the desired small-class target is 75.
	olderBody := bytes.Repeat([]byte("o"), 75)
	older := warmTestCandidate(olderBody, derivativecache.CurationSmall)
	service.store = testStore{key: "opaque", body: olderBody}
	budget := service.admissionBudget(false)
	if budget.small != 75 || budget.lightbox != 25 {
		t.Fatalf("authoritative budget = %+v, want full protected targets", budget)
	}
	if retryable, _ := service.admitCandidates(context.Background(), []candidate{resident, older}, &budget); retryable {
		t.Fatal("resident/older authoritative admission was retryable")
	}
	if _, found := cache.Inspect(older.key); found {
		t.Fatal("older candidate displaced the resident newest candidate")
	}
	if _, found := cache.Inspect(resident.key); !found {
		t.Fatal("resident newest candidate was not retained")
	}

	// A late-committed candidate that is newer in the authoritative selector
	// order must still be able to replace stale residency on that same full
	// pass, even though the cache was already occupied.
	lateCache, err := derivativecache.NewWithOptions(derivativecache.Options{
		Capacity: 75, MaxEntry: 75, CurationSmallTarget: 50, CurationLightboxTarget: 25,
	})
	if err != nil {
		t.Fatal(err)
	}
	lateService := &Service{cache: lateCache}
	staleBody := bytes.Repeat([]byte("s"), 50)
	stale := warmTestCandidate(staleBody, derivativecache.CurationSmall)
	lateService.store = testStore{key: "opaque", body: staleBody}
	if !lateService.fill(context.Background(), stale) {
		t.Fatal("stale resident fill failed")
	}
	lateBody := bytes.Repeat([]byte("l"), 50)
	late := warmTestCandidate(lateBody, derivativecache.CurationSmall)
	lateService.store = testStore{key: "opaque", body: lateBody}
	budget = lateService.admissionBudget(false)
	if retryable, _ := lateService.admitCandidates(context.Background(), []candidate{late}, &budget); retryable {
		t.Fatal("late authoritative admission was retryable")
	}
	if _, found := lateCache.Inspect(stale.key); found {
		t.Fatal("stale resident survived late authoritative replacement")
	}
	if _, found := lateCache.Inspect(late.key); !found {
		t.Fatal("late authoritative candidate was not admitted")
	}
}

func TestSameClassReconciliationDoesNotTouchProtectedLRU(t *testing.T) {
	t.Parallel()
	firstBody := bytes.Repeat([]byte("a"), 40)
	secondBody := bytes.Repeat([]byte("b"), 35)
	newBody := bytes.Repeat([]byte("n"), 40)
	cache, err := derivativecache.New(100, 100)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{cache: cache, store: testStore{key: "opaque", body: firstBody}}
	first := warmTestCandidate(firstBody, derivativecache.CurationSmall)
	if !service.fill(context.Background(), first) {
		t.Fatal("first protected fill failed")
	}
	second := warmTestCandidate(secondBody, derivativecache.CurationSmall)
	service.store = testStore{key: "opaque", body: secondBody}
	if !service.fill(context.Background(), second) {
		t.Fatal("second protected fill failed")
	}
	// `first` is now LRU. A same-class reconciliation must only inspect it;
	// SetClass would touch it and make `second` the later eviction victim.
	budget := service.admissionBudget(true)
	if retryable, _ := service.admitCandidates(context.Background(), []candidate{first}, &budget); retryable {
		t.Fatal("same-class resident reconciliation became retryable")
	}
	newer := warmTestCandidate(newBody, derivativecache.CurationSmall)
	service.store = testStore{key: "opaque", body: newBody}
	if !service.fill(context.Background(), newer) {
		t.Fatal("new protected fill failed")
	}
	if _, found := cache.Inspect(first.key); found {
		t.Fatal("same-class reconciliation touched first entry; it should remain LRU and be evicted")
	}
	if _, found := cache.Inspect(second.key); !found {
		t.Fatal("newer second resident was evicted after inert same-class reconciliation")
	}
}

func TestNewestFirstAdmissionsFinishWithNewestProtectedLRUOrder(t *testing.T) {
	t.Parallel()
	cache, err := derivativecache.New(100, 100)
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{cache: cache}
	fill := func(body []byte, class derivativecache.AdmissionClass) candidate {
		candidate := warmTestCandidate(body, class)
		service.store = testStore{key: "opaque", body: body}
		if !service.fill(context.Background(), candidate) {
			t.Fatal("seed fill failed")
		}
		return candidate
	}
	for _, value := range []byte{'a', 'b', 'c'} {
		fill(bytes.Repeat([]byte{value}, 25), derivativecache.CurationSmall)
	}
	fill(bytes.Repeat([]byte("l"), 25), derivativecache.CurationLightbox)

	newest := warmTestCandidate(bytes.Repeat([]byte("n"), 25), derivativecache.CurationSmall)
	middle := warmTestCandidate(bytes.Repeat([]byte("m"), 25), derivativecache.CurationSmall)
	oldest := warmTestCandidate(bytes.Repeat([]byte("o"), 25), derivativecache.CurationSmall)
	// Selector order is newest to oldest. Changing the private test-store body
	// models three completed candidate reads.
	budget := service.admissionBudget(true)
	var touched []residentTouch
	for _, pair := range []struct {
		candidate candidate
		body      []byte
	}{{newest, bytes.Repeat([]byte("n"), 25)}, {middle, bytes.Repeat([]byte("m"), 25)}, {oldest, bytes.Repeat([]byte("o"), 25)}} {
		service.store = testStore{key: "opaque", body: pair.body}
		retryable, batchTouched := service.admitCandidates(context.Background(), []candidate{pair.candidate}, &budget)
		if retryable {
			t.Fatal("new protected admission was retryable")
		}
		touched = append(touched, batchTouched...)
	}
	service.retouchNewestFirst(touched)

	pressure := warmTestCandidate(bytes.Repeat([]byte("p"), 25), derivativecache.CurationSmall)
	service.store = testStore{key: "opaque", body: bytes.Repeat([]byte("p"), 25)}
	if !service.fill(context.Background(), pressure) {
		t.Fatal("pressure fill failed")
	}
	if _, found := cache.Inspect(oldest.key); found {
		t.Fatal("oldest new protected entry survived pressure; final LRU order was inverted")
	}
	if _, found := cache.Inspect(newest.key); !found {
		t.Fatal("newest protected entry was evicted under pressure")
	}
	if _, found := cache.Inspect(middle.key); !found {
		t.Fatal("middle protected entry was evicted before oldest")
	}
}

func TestFrontierRetriesTransientFillBeforePeriodicRecovery(t *testing.T) {
	t.Parallel()
	cache, err := derivativecache.New(100, 100)
	if err != nil {
		t.Fatal(err)
	}
	oldBody := bytes.Repeat([]byte("o"), 20)
	newBody := bytes.Repeat([]byte("n"), 20)
	old := warmTestCandidate(oldBody, derivativecache.CurationSmall)
	old.completedAt, old.derivativeID = time.Unix(100, 0), "old"
	service := &Service{cache: cache, store: testStore{key: "opaque", body: oldBody}}
	budget := service.admissionBudget(false)
	if retryable, _ := service.admitCandidates(context.Background(), []candidate{old}, &budget); retryable {
		t.Fatal("initial fill was unexpectedly retryable")
	}
	service.publishFrontier(laterFrontier(frontier{}, old))
	service.mu.Lock()
	initial := service.frontier
	service.mu.Unlock()
	if initial.derivativeID != "old" {
		t.Fatalf("initial frontier = %+v", initial)
	}
	// This simulates a dropped LISTEN wakeup and transient store failure. The
	// periodic new-only scan must leave its old frontier unchanged, so it can
	// requery the candidate on the next bounded tick.
	newer := warmTestCandidate(newBody, derivativecache.CurationSmall)
	newer.completedAt, newer.derivativeID = time.Unix(101, 0), "new"
	service.store = testStore{key: "opaque", err: errors.New("temporary")}
	budget = service.admissionBudget(true)
	if retryable, _ := service.admitCandidates(context.Background(), []candidate{newer}, &budget); !retryable {
		t.Fatal("transient store failure was treated as terminal")
	}
	service.mu.Lock()
	unchanged := service.frontier
	service.mu.Unlock()
	if unchanged != initial {
		t.Fatalf("frontier advanced after transient failure: %+v, want %+v", unchanged, initial)
	}

	service.store = testStore{key: "opaque", body: newBody}
	budget = service.admissionBudget(true)
	if retryable, _ := service.admitCandidates(context.Background(), []candidate{newer}, &budget); retryable {
		t.Fatal("recovered fill remained retryable")
	}
	service.publishFrontier(laterFrontier(initial, newer))
	service.mu.Lock()
	advanced := service.frontier
	service.mu.Unlock()
	if advanced.derivativeID != "new" || !advanced.completedAt.After(initial.completedAt) {
		t.Fatalf("periodic frontier = %+v, want later completed candidate", advanced)
	}
	if _, found := cache.Inspect(newer.key); !found {
		t.Fatal("later candidate was not admitted during periodic new-only recovery")
	}
}

func TestRunWaitsForListenerShutdownOnCancellation(t *testing.T) {
	t.Parallel()
	cache, err := derivativecache.New(64, 64)
	if err != nil {
		t.Fatal(err)
	}
	listenerStarted := make(chan struct{})
	listenerStopped := make(chan struct{})
	service := &Service{
		cache:       cache,
		opts:        Options{ReconcileInterval: 30 * time.Second},
		awake:       make(chan struct{}, 1),
		reconcileFn: func(context.Context, bool) {},
		listenFn: func(ctx context.Context) {
			close(listenerStarted)
			<-ctx.Done()
			close(listenerStopped)
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { service.Run(ctx); close(done) }()
	select {
	case <-listenerStarted:
	case <-time.After(time.Second):
		t.Fatal("listener did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run returned before listener joined")
	}
	select {
	case <-listenerStopped:
	default:
		t.Fatal("listener was not stopped before Run returned")
	}
}

// TestThousandNewestCandidatesStayWithinProtectedBudgets exercises the same
// bounded admission loop used by reconcile. The first pass is a 1000-item
// newest-to-oldest publication cohort; a second, newer 1000-item cohort then
// applies pressure. Store I/O must stop at the 75/25 protected byte targets,
// and the newest entries from the second pass must be the ones left resident.
func TestThousandNewestCandidatesStayWithinProtectedBudgets(t *testing.T) {
	t.Parallel()
	const (
		capacity   int64 = 4096
		entryBytes int64 = 128
		cohortSize       = 1000
	)
	cache, err := derivativecache.New(capacity, entryBytes)
	if err != nil {
		t.Fatal(err)
	}
	store := &cohortStore{bodies: make(map[string][]byte, cohortSize*2)}
	service := &Service{cache: cache, store: store}

	makeCohort := func(round int) []candidate {
		candidates := make([]candidate, cohortSize)
		for index := range candidates {
			class := derivativecache.CurationSmall
			if index >= 750 {
				class = derivativecache.CurationLightbox
			}
			body := bytes.Repeat([]byte{byte((index+round*17)%251 + 1)}, int(entryBytes))
			objectKey := fmt.Sprintf("cohort/%d/%04d", round, index)
			store.bodies[objectKey] = body
			candidates[index] = candidate{
				key: derivativecache.Key{
					BackendKey: "derivative-cohort", ObjectKey: objectKey,
					SHA256: sha256.Sum256(body), Bytes: entryBytes,
				},
				class:        class,
				createdAt:    time.Unix(int64(2*cohortSize-index), int64(round)),
				completedAt:  time.Unix(int64(2*cohortSize-index), int64(round)),
				derivativeID: fmt.Sprintf("%d-%04d", round, index),
			}
		}
		return candidates
	}

	admit := func(candidates []candidate) {
		budget := service.admissionBudget(true)
		retryable, touched := service.admitCandidates(context.Background(), candidates, &budget)
		if retryable {
			t.Fatal("bounded cohort admission was unexpectedly retryable")
		}
		// reconcile performs this once after all keyset batches so selector order
		// does not invert the intended newest-first LRU order.
		service.retouchNewestFirst(touched)
	}

	first := makeCohort(0)
	admit(first)
	firstStats := cache.Stats()
	if firstStats.CurationSmallBytes != firstStats.CurationSmallTarget ||
		firstStats.CurationLightboxBytes != firstStats.CurationLightboxTarget ||
		firstStats.ResidentBytes != capacity || firstStats.ResidentBytes > firstStats.Capacity {
		t.Fatalf("first cohort cache stats = %+v, want exact protected targets within hard capacity", firstStats)
	}
	if store.opens != int(firstStats.CurationSmallTarget/entryBytes+firstStats.CurationLightboxTarget/entryBytes) ||
		store.readBytes != capacity {
		t.Fatalf("first cohort store pressure = %d opens / %d bytes, want %d / %d", store.opens, store.readBytes,
			firstStats.CurationSmallTarget/entryBytes+firstStats.CurationLightboxTarget/entryBytes, capacity)
	}
	for _, index := range []int{0, 23, 750, 757} {
		if _, found := cache.Inspect(first[index].key); !found {
			t.Fatalf("first cohort newest admitted candidate %d was not resident", index)
		}
	}

	second := makeCohort(1)
	admit(second)
	secondStats := cache.Stats()
	if secondStats.CurationSmallBytes != secondStats.CurationSmallTarget ||
		secondStats.CurationLightboxBytes != secondStats.CurationLightboxTarget ||
		secondStats.ResidentBytes != capacity || secondStats.ResidentBytes > secondStats.Capacity {
		t.Fatalf("second cohort cache stats = %+v, want exact protected targets within hard capacity", secondStats)
	}
	wantOpens := int(2 * (secondStats.CurationSmallTarget/entryBytes + secondStats.CurationLightboxTarget/entryBytes))
	if store.opens != wantOpens || store.readBytes != 2*capacity || secondStats.FillCommitted != uint64(wantOpens) {
		t.Fatalf("two-cohort store/cache pressure = %d opens / %d bytes / %d commits, want %d / %d / %d",
			store.opens, store.readBytes, secondStats.FillCommitted, wantOpens, 2*capacity, wantOpens)
	}
	for _, index := range []int{0, 23, 750, 757} {
		if _, found := cache.Inspect(second[index].key); !found {
			t.Fatalf("second cohort newest admitted candidate %d was not resident after pressure", index)
		}
		if _, found := cache.Inspect(first[index].key); found {
			t.Fatalf("older cohort candidate %d survived newer pressure", index)
		}
	}
}

type cohortStore struct {
	bodies    map[string][]byte
	opens     int
	readBytes int64
}

func (store *cohortStore) BackendKey() string { return "derivative-cohort" }
func (store *cohortStore) Stage(context.Context, io.Reader, int64) (storage.StagedObject, error) {
	return storage.StagedObject{}, errors.New("unused")
}
func (store *cohortStore) ReadStagedPrefix(context.Context, storage.StagedObject, int) ([]byte, error) {
	return nil, errors.New("unused")
}
func (store *cohortStore) Commit(context.Context, storage.StagedObject, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("unused")
}
func (store *cohortStore) Abort(context.Context, storage.StagedObject) error {
	return errors.New("unused")
}
func (store *cohortStore) Stat(context.Context, string) (storage.ObjectInfo, error) {
	return storage.ObjectInfo{}, errors.New("unused")
}
func (store *cohortStore) Open(_ context.Context, key string, offset, length int64) (storage.ReadResult, error) {
	store.opens++
	body, ok := store.bodies[key]
	if !ok || offset != 0 || length != int64(len(body)) {
		return storage.ReadResult{}, errors.New("unexpected cohort read")
	}
	store.readBytes += length
	return storage.ReadResult{
		Reader: io.NopCloser(bytes.NewReader(body)),
		Object: storage.ObjectInfo{Key: key, Bytes: int64(len(body))},
		Offset: offset, Length: length,
	}, nil
}
func (store *cohortStore) Delete(context.Context, string) error { return errors.New("unused") }
func (store *cohortStore) CleanupStaging(context.Context, time.Time, int) (int, error) {
	return 0, errors.New("unused")
}
func (store *cohortStore) Probe(context.Context) error { return errors.New("unused") }
