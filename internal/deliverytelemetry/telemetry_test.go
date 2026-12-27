package deliverytelemetry

import (
	"encoding/json"
	"math"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"
)

func TestObservationNormalizationAndFixedCardinality(t *testing.T) {
	clock := time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)
	registry := New(func() time.Time { return clock })
	registry.Observe(Observation{
		Recipe: "  future-recipe ", Format: " FutureCodec ", Range: " FULL ", Source: " PERSISTENT_STORE ", Outcome: " SUCCESS ",
		Authorization: time.Millisecond, SourceOpen: time.Millisecond, SourceOpenObserved: true,
		SourceRead: time.Millisecond, SourceReadObserved: true, Stream: time.Millisecond, Total: time.Millisecond,
		BytesWritten: 9,
	})

	snapshot := registry.Snapshot()
	if len(snapshot.Cohorts) != len(recipes)*len(formats)*len(ranges)*2 {
		t.Fatalf("cohort cardinality=%d, want=%d", len(snapshot.Cohorts), len(recipes)*len(formats)*len(ranges))
	}
	cohort := findCohort(t, snapshot, RecipeOther, FormatOther, RangeFull)
	if cohort.SuccessCount != 1 || cohort.BytesWritten != 9 || cohort.OpenFailureCount != 0 || cohort.StreamFailureCount != 0 {
		t.Fatalf("normalized cohort=%+v", cohort)
	}
	if got := len(cohort.Total.Buckets); got != len(durationBucketBounds)+1 {
		t.Fatalf("bucket cardinality=%d, want=%d", got, len(durationBucketBounds)+1)
	}
	finalBucket := cohort.Total.Buckets[len(cohort.Total.Buckets)-1]
	if !finalBucket.Unbounded || finalBucket.UpperBound != 0 {
		t.Fatalf("final bucket=%+v, want explicit unbounded bucket", finalBucket)
	}
}

func TestSuccessHistogramsAreCumulativeAndFailuresDoNotPolluteThem(t *testing.T) {
	registry := New(func() time.Time { return time.Unix(100, 0) })
	registry.Observe(Observation{
		Recipe: RecipeScreen, Format: FormatJPEG, Range: RangeRange, Source: SourcePersistentStore, Outcome: OutcomeSuccess,
		Authorization: 750 * time.Microsecond, SourceOpen: 31 * time.Second, SourceOpenObserved: true,
		SourceRead: 2 * time.Millisecond, SourceReadObserved: true,
		Stream: 500 * time.Millisecond, Total: 2 * time.Second, BytesWritten: 123,
	})
	registry.Observe(Observation{
		Recipe: RecipeScreen, Format: FormatJPEG, Range: RangeRange, Source: SourcePersistentStore, Outcome: OutcomeOpenFailure,
		Authorization: 5 * time.Second, SourceOpen: 5 * time.Second, SourceOpenObserved: true,
		SourceRead: 5 * time.Second, SourceReadObserved: true, Stream: 5 * time.Second, Total: 5 * time.Second,
		BytesWritten: 999,
	})
	registry.Observe(Observation{
		Recipe: RecipeScreen, Format: FormatJPEG, Range: RangeRange, Source: SourcePersistentStore, Outcome: OutcomeStreamFailure,
		Authorization: 5 * time.Second, SourceOpen: 5 * time.Second, SourceOpenObserved: true,
		SourceRead: 5 * time.Second, SourceReadObserved: true, Stream: 5 * time.Second, Total: 5 * time.Second,
		BytesWritten: 999,
	})

	cohort := findCohort(t, registry.Snapshot(), RecipeScreen, FormatJPEG, RangeRange)
	if cohort.SuccessCount != 1 || cohort.OpenFailureCount != 1 || cohort.StreamFailureCount != 1 || cohort.BytesWritten != 123 {
		t.Fatalf("outcome counters=%+v", cohort)
	}
	if cohort.Authorization.Count != 1 || cohort.Authorization.SumNanoseconds != uint64(750*time.Microsecond) {
		t.Fatalf("authorization histogram=%+v", cohort.Authorization)
	}
	for _, histogram := range []Histogram{cohort.Authorization, cohort.SourceOpen, cohort.SourceRead, cohort.Stream, cohort.Total} {
		if histogram.Count != 1 {
			t.Fatalf("histogram count=%d, want=1", histogram.Count)
		}
		for index := 1; index < len(histogram.Buckets); index++ {
			if histogram.Buckets[index].Count < histogram.Buckets[index-1].Count {
				t.Fatalf("non-cumulative buckets=%v", histogram.Buckets)
			}
		}
	}
	if got := cohort.Authorization.Buckets[0].Count; got != 0 {
		t.Fatalf("100us bucket=%d, want=0", got)
	}
	if got := cohort.Authorization.Buckets[2].Count; got != 1 {
		t.Fatalf("1ms bucket=%d, want=1", got)
	}
	finalBucket := cohort.SourceOpen.Buckets[len(cohort.SourceOpen.Buckets)-1]
	if got := finalBucket.Count; got != 1 || !finalBucket.Unbounded || finalBucket.UpperBound != 0 {
		t.Fatalf("30s+ bucket=%+v, want one unbounded observation", finalBucket)
	}
}

func TestRAMCacheSuccessUsesSeparateSourceAndOptionalTimings(t *testing.T) {
	registry := New(nil)
	registry.Observe(Observation{
		Recipe: RecipeScreen, Format: FormatAVIF, Range: RangeFull, Source: SourceRAMCache, Outcome: OutcomeSuccess,
		Authorization: time.Millisecond, CacheLookup: 2 * time.Millisecond, CacheLookupObserved: true,
		SourceRead: 3 * time.Millisecond, SourceReadObserved: true,
		Stream: 4 * time.Millisecond, Total: 5 * time.Millisecond, BytesWritten: 7,
	})
	ram := findCohortWithSource(t, registry.Snapshot(), RecipeScreen, FormatAVIF, RangeFull, SourceRAMCache)
	persistent := findCohortWithSource(t, registry.Snapshot(), RecipeScreen, FormatAVIF, RangeFull, SourcePersistentStore)
	if ram.SuccessCount != 1 || ram.BytesWritten != 7 || ram.CacheLookup.Count != 1 || ram.SourceRead.Count != 1 || ram.SourceOpen.Count != 0 {
		t.Fatalf("RAM-cache cohort = %+v, want lookup/read without source-open", ram)
	}
	if persistent.SuccessCount != 0 || persistent.CacheLookup.Count != 0 || persistent.SourceOpen.Count != 0 || persistent.SourceRead.Count != 0 {
		t.Fatalf("persistent cohort was polluted by RAM-cache observation = %+v", persistent)
	}
}

func TestInvalidRangeSourceAndOutcomeAreIgnored(t *testing.T) {
	registry := New(nil)
	for _, observation := range []Observation{
		{Recipe: RecipeMicro, Format: FormatJPEG, Range: "partial", Source: SourcePersistentStore, Outcome: OutcomeSuccess, BytesWritten: 5},
		{Recipe: RecipeMicro, Format: FormatJPEG, Range: RangeFull, Source: "remote", Outcome: OutcomeSuccess, BytesWritten: 5},
		{Recipe: RecipeMicro, Format: FormatJPEG, Range: RangeFull, Source: SourcePersistentStore, Outcome: "unknown", BytesWritten: 5},
	} {
		registry.Observe(observation)
	}
	cohort := findCohort(t, registry.Snapshot(), RecipeMicro, FormatJPEG, RangeFull)
	if cohort.SuccessCount != 0 || cohort.OpenFailureCount != 0 || cohort.StreamFailureCount != 0 || cohort.BytesWritten != 0 {
		t.Fatalf("invalid observations changed cohort=%+v", cohort)
	}
}

func TestSnapshotOrderTimesAndCopySafety(t *testing.T) {
	clock := time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)
	registry := New(func() time.Time { return clock })
	registry.Observe(Observation{Recipe: RecipeZoom, Format: FormatJXL, Range: RangeFull, Source: SourcePersistentStore, Outcome: OutcomeSuccess})
	first := registry.Snapshot()
	clock = clock.Add(time.Second)
	second := registry.Snapshot()
	if !first.StartedAt.Equal(time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)) ||
		!second.SnapshotAt.Equal(first.SnapshotAt.Add(time.Second)) {
		t.Fatalf("snapshot times first=%+v second=%+v", first, second)
	}
	if !sort.SliceIsSorted(first.Cohorts, func(left, right int) bool {
		return cohortLess(first.Cohorts[left], first.Cohorts[right])
	}) {
		t.Fatal("cohorts are not deterministically sorted")
	}
	if !reflect.DeepEqual(first.Cohorts, second.Cohorts) && first.SnapshotAt.Equal(second.SnapshotAt) {
		t.Fatal("equal-time snapshots unexpectedly differ")
	}
	mutable := registry.Snapshot()
	cohort := findCohort(t, mutable, RecipeZoom, FormatJXL, RangeFull)
	cohort.SuccessCount = math.MaxUint64
	cohort.Total.Buckets[0].Count = math.MaxUint64
	// Mutating a copied cohort returned by findCohort must not mutate the
	// snapshot or registry; take a direct copy mutation as well.
	mutable.Cohorts[0].Total.Buckets[0].Count = math.MaxUint64
	untouched := registry.Snapshot()
	if findCohort(t, untouched, RecipeZoom, FormatJXL, RangeFull).SuccessCount != 1 || untouched.Cohorts[0].Total.Buckets[0].Count == math.MaxUint64 {
		t.Fatal("snapshot mutation changed registry state")
	}
}

func TestSnapshotClockIsSampledWhileReadLockIsHeld(t *testing.T) {
	base := time.Date(2026, time.August, 22, 12, 0, 0, 0, time.UTC)
	clockCalls := 0
	clockEntered := make(chan struct{})
	clockContinue := make(chan struct{})
	now := func() time.Time {
		clockCalls++
		if clockCalls == 2 {
			close(clockEntered)
			<-clockContinue
		}
		return base
	}
	registry := New(now)
	snapshotDone := make(chan Snapshot, 1)
	go func() { snapshotDone <- registry.Snapshot() }()
	<-clockEntered

	observeDone := make(chan struct{})
	go func() {
		registry.Observe(Observation{
			Recipe: RecipeScreen, Format: FormatJPEG, Range: RangeFull, Source: SourcePersistentStore, Outcome: OutcomeSuccess,
			BytesWritten: 1,
		})
		close(observeDone)
	}()
	select {
	case <-observeDone:
		t.Fatal("observation committed while snapshot clock was blocked")
	case <-time.After(time.Second):
	}
	close(clockContinue)
	snapshot := <-snapshotDone
	<-observeDone
	if got := findCohort(t, snapshot, RecipeScreen, FormatJPEG, RangeFull).SuccessCount; got != 0 {
		t.Fatalf("snapshot included observation committed after its clock sample: %d", got)
	}
	if got := findCohort(t, registry.Snapshot(), RecipeScreen, FormatJPEG, RangeFull).SuccessCount; got != 1 {
		t.Fatalf("registry success count=%d, want=1", got)
	}
}

func TestSaturatingCountersSumsAndInvalidDurations(t *testing.T) {
	registry := New(func() time.Time { return time.Unix(0, 0) })
	index := registry.indexes[cohortKey{recipe: RecipeMicro, format: FormatJPEG, byteRange: RangeFull, source: SourcePersistentStore}]
	registry.mutex.Lock()
	cohort := &registry.cohorts[index]
	cohort.SuccessCount = math.MaxUint64
	cohort.BytesWritten = math.MaxUint64
	cohort.Total.Count = math.MaxUint64
	cohort.Total.SumNanoseconds = math.MaxUint64
	for bucket := range cohort.Total.Buckets {
		cohort.Total.Buckets[bucket].Count = math.MaxUint64
	}
	registry.mutex.Unlock()
	registry.Observe(Observation{
		Recipe: RecipeMicro, Format: FormatJPEG, Range: RangeFull, Source: SourcePersistentStore, Outcome: OutcomeSuccess,
		Authorization: -time.Second, SourceOpen: -time.Second, SourceOpenObserved: true,
		SourceRead: -time.Second, SourceReadObserved: true, Stream: -time.Second, Total: -time.Second,
		BytesWritten: -1,
	})
	saturated := findCohort(t, registry.Snapshot(), RecipeMicro, FormatJPEG, RangeFull)
	if saturated.SuccessCount != math.MaxUint64 || saturated.BytesWritten != math.MaxUint64 || saturated.Total.Count != math.MaxUint64 || saturated.Total.SumNanoseconds != math.MaxUint64 {
		t.Fatalf("values did not saturate: %+v", saturated)
	}
}

func TestConcurrentObserveAndSnapshot(t *testing.T) {
	registry := New(time.Now)
	var wait sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wait.Add(1)
		go func(worker int) {
			defer wait.Done()
			for iteration := 0; iteration < 200; iteration++ {
				registry.Observe(Observation{
					Recipe: recipes[worker%len(recipes)], Format: formats[worker%len(formats)], Range: ranges[iteration%len(ranges)],
					Source: SourcePersistentStore, Outcome: OutcomeSuccess, BytesWritten: 1,
				})
			}
		}(worker)
	}
	for iteration := 0; iteration < 100; iteration++ {
		_ = registry.Snapshot()
	}
	wait.Wait()
	if totalSuccesses(registry.Snapshot()) != 8*200 {
		t.Fatalf("success count=%d, want=%d", totalSuccesses(registry.Snapshot()), 8*200)
	}
}

func TestExportedStructsAreNotDirectlyJSONVisible(t *testing.T) {
	snapshot := New(nil).Snapshot()
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != "{}" {
		t.Fatalf("snapshot JSON=%s, want empty object requiring explicit projection", encoded)
	}
}

func findCohort(t *testing.T, snapshot Snapshot, recipe, format, byteRange string) Cohort {
	return findCohortWithSource(t, snapshot, recipe, format, byteRange, SourcePersistentStore)
}

func findCohortWithSource(t *testing.T, snapshot Snapshot, recipe, format, byteRange, source string) Cohort {
	t.Helper()
	for _, cohort := range snapshot.Cohorts {
		if cohort.Recipe == recipe && cohort.Format == format && cohort.Range == byteRange && cohort.Source == source {
			return cohort
		}
	}
	t.Fatalf("cohort %s/%s/%s not found", recipe, format, byteRange)
	return Cohort{}
}

func cohortLess(left, right Cohort) bool {
	if left.Recipe != right.Recipe {
		return left.Recipe < right.Recipe
	}
	if left.Format != right.Format {
		return left.Format < right.Format
	}
	if left.Range != right.Range {
		return left.Range < right.Range
	}
	return left.Source < right.Source
}

func totalSuccesses(snapshot Snapshot) uint64 {
	var total uint64
	for _, cohort := range snapshot.Cohorts {
		if math.MaxUint64-total < cohort.SuccessCount {
			return math.MaxUint64
		}
		total += cohort.SuccessCount
	}
	return total
}
