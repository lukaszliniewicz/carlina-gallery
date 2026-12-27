// Package deliverytelemetry records bounded, process-local observations for
// authorized ordinary derivative delivery. It deliberately has no persistence
// or host/request identity surface; restart resets the registry.
package deliverytelemetry

import (
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	RecipeMicro     = "micro"
	RecipeDense     = "dense"
	RecipeCatalogue = "catalogue"
	RecipeTile      = "tile"
	RecipeScreen    = "screen"
	RecipeLightbox  = "lightbox"
	RecipeZoom      = "zoom"
	RecipeOther     = "other"

	FormatJPEG  = "jpeg"
	FormatJXL   = "jxl"
	FormatAVIF  = "avif"
	FormatOther = "other"

	RangeFull  = "full"
	RangeRange = "range"

	SourcePersistentStore = "persistent_store"
	SourceRAMCache        = "ram_cache"

	OutcomeSuccess       = "success"
	OutcomeOpenFailure   = "open_failure"
	OutcomeStreamFailure = "stream_failure"
)

// Observation is the only input accepted by the registry. The labels are
// normalized against the closed cohorts below; no caller-controlled label can
// create a new series.
type Observation struct {
	Recipe  string `json:"-"`
	Format  string `json:"-"`
	Range   string `json:"-"`
	Source  string `json:"-"`
	Outcome string `json:"-"`

	Authorization       time.Duration `json:"-"`
	CacheLookup         time.Duration `json:"-"`
	CacheLookupObserved bool          `json:"-"`
	SourceOpen          time.Duration `json:"-"`
	SourceOpenObserved  bool          `json:"-"`
	SourceRead          time.Duration `json:"-"`
	SourceReadObserved  bool          `json:"-"`
	Stream              time.Duration `json:"-"`
	Total               time.Duration `json:"-"`
	BytesWritten        int64         `json:"-"`
}

// HistogramBucket is one fixed cumulative duration bucket. The final bucket
// is explicitly unbounded (+Inf); its UpperBound is zero and Unbounded is
// true, so observations beyond 30 seconds cannot be mislabeled as <=30s.
type HistogramBucket struct {
	UpperBound time.Duration `json:"-"`
	Count      uint64        `json:"-"`
	Unbounded  bool          `json:"-"`
}

// Histogram contains a fixed cumulative bucket vector and a saturating sum of
// nanoseconds. All fields are private to JSON so API code must choose a safe
// projection explicitly.
type Histogram struct {
	Count          uint64            `json:"-"`
	SumNanoseconds uint64            `json:"-"`
	Buckets        []HistogramBucket `json:"-"`
}

// Cohort is one normalized recipe/format/range/source aggregate. The registry
// always returns the complete fixed cohort set, including zero-valued cohorts,
// in deterministic label order.
type Cohort struct {
	Recipe string `json:"-"`
	Format string `json:"-"`
	Range  string `json:"-"`
	Source string `json:"-"`

	SuccessCount       uint64 `json:"-"`
	OpenFailureCount   uint64 `json:"-"`
	StreamFailureCount uint64 `json:"-"`
	BytesWritten       uint64 `json:"-"`

	Authorization Histogram `json:"-"`
	CacheLookup   Histogram `json:"-"`
	SourceOpen    Histogram `json:"-"`
	SourceRead    Histogram `json:"-"`
	Stream        Histogram `json:"-"`
	Total         Histogram `json:"-"`
}

// Snapshot is a copy of all process-local telemetry at SnapshotAt. StartedAt
// and SnapshotAt are honest process/window facts, not request timestamps.
type Snapshot struct {
	StartedAt  time.Time `json:"-"`
	SnapshotAt time.Time `json:"-"`
	Cohorts    []Cohort  `json:"-"`
}

var durationBucketBounds = [...]time.Duration{
	100 * time.Microsecond,
	500 * time.Microsecond,
	1 * time.Millisecond,
	2 * time.Millisecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	25 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	250 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

var recipes = [...]string{
	RecipeMicro, RecipeDense, RecipeCatalogue, RecipeTile,
	RecipeScreen, RecipeLightbox, RecipeZoom, RecipeOther,
}

var formats = [...]string{FormatJPEG, FormatJXL, FormatAVIF, FormatOther}
var ranges = [...]string{RangeFull, RangeRange}

type cohortKey struct {
	recipe    string
	format    string
	byteRange string
	source    string
}

// Registry is safe for concurrent Observe and Snapshot calls. Its cardinality
// is fixed at construction from the closed label sets.
type Registry struct {
	mutex   sync.RWMutex
	now     func() time.Time
	started time.Time
	cohorts []Cohort
	indexes map[cohortKey]int
}

// New creates an empty process-local registry. A nil clock uses time.Now.
func New(now func() time.Time) *Registry {
	if now == nil {
		now = time.Now
	}
	registry := &Registry{
		now:     now,
		started: now().UTC(),
		indexes: make(map[cohortKey]int, len(recipes)*len(formats)*len(ranges)*2),
	}
	for _, recipe := range recipes {
		for _, format := range formats {
			for _, byteRange := range ranges {
				for _, source := range []string{SourcePersistentStore, SourceRAMCache} {
					index := len(registry.cohorts)
					registry.indexes[cohortKey{recipe: recipe, format: format, byteRange: byteRange, source: source}] = index
					registry.cohorts = append(registry.cohorts, Cohort{
						Recipe: recipe, Format: format, Range: byteRange, Source: source,
						Authorization: newHistogram(), CacheLookup: newHistogram(), SourceOpen: newHistogram(), SourceRead: newHistogram(),
						Stream: newHistogram(), Total: newHistogram(),
					})
				}
			}
		}
	}
	return registry
}

// Observe adds one authorized ordinary derivative delivery observation. An
// invalid range, source, or outcome has no valid closed cohort and is ignored.
// Failure outcomes update only their counters; success updates bytes and the
// always-present authorization, stream, and total histograms plus whichever
// optional source/cache timings were explicitly observed.
func (registry *Registry) Observe(observation Observation) {
	recipe := normalizeRecipe(observation.Recipe)
	format := normalizeFormat(observation.Format)
	byteRange, validRange := normalizeRange(observation.Range)
	outcome, validOutcome := normalizeOutcome(observation.Outcome)
	source, validSource := normalizeSource(observation.Source)
	if !validRange || !validOutcome || !validSource {
		return
	}
	index := registry.indexes[cohortKey{recipe: recipe, format: format, byteRange: byteRange, source: source}]
	registry.mutex.Lock()
	defer registry.mutex.Unlock()
	cohort := &registry.cohorts[index]
	switch outcome {
	case OutcomeOpenFailure:
		saturatingIncrement(&cohort.OpenFailureCount)
	case OutcomeStreamFailure:
		saturatingIncrement(&cohort.StreamFailureCount)
	case OutcomeSuccess:
		saturatingIncrement(&cohort.SuccessCount)
		if observation.BytesWritten > 0 {
			saturatingAdd(&cohort.BytesWritten, uint64(observation.BytesWritten))
		}
		observeHistogram(&cohort.Authorization, observation.Authorization)
		if observation.CacheLookupObserved {
			observeHistogram(&cohort.CacheLookup, observation.CacheLookup)
		}
		if observation.SourceOpenObserved {
			observeHistogram(&cohort.SourceOpen, observation.SourceOpen)
		}
		if observation.SourceReadObserved {
			observeHistogram(&cohort.SourceRead, observation.SourceRead)
		}
		observeHistogram(&cohort.Stream, observation.Stream)
		observeHistogram(&cohort.Total, observation.Total)
	}
}

// Snapshot returns a deep copy whose cohort order and bucket order are stable.
// Callers may freely mutate the returned slices without affecting the registry.
func (registry *Registry) Snapshot() Snapshot {
	registry.mutex.RLock()
	defer registry.mutex.RUnlock()
	now := registry.now().UTC()
	cohorts := make([]Cohort, len(registry.cohorts))
	for index, cohort := range registry.cohorts {
		cohorts[index] = cohort
		cohorts[index].Authorization = cloneHistogram(cohort.Authorization)
		cohorts[index].CacheLookup = cloneHistogram(cohort.CacheLookup)
		cohorts[index].SourceOpen = cloneHistogram(cohort.SourceOpen)
		cohorts[index].SourceRead = cloneHistogram(cohort.SourceRead)
		cohorts[index].Stream = cloneHistogram(cohort.Stream)
		cohorts[index].Total = cloneHistogram(cohort.Total)
	}
	sort.Slice(cohorts, func(left, right int) bool {
		if cohorts[left].Recipe != cohorts[right].Recipe {
			return cohorts[left].Recipe < cohorts[right].Recipe
		}
		if cohorts[left].Format != cohorts[right].Format {
			return cohorts[left].Format < cohorts[right].Format
		}
		if cohorts[left].Range != cohorts[right].Range {
			return cohorts[left].Range < cohorts[right].Range
		}
		return cohorts[left].Source < cohorts[right].Source
	})
	return Snapshot{StartedAt: registry.started, SnapshotAt: now, Cohorts: cohorts}
}

// DurationBucketBounds returns the finite upper-bound labels used by every
// histogram. Each histogram also has one explicit unbounded (+Inf) bucket
// after these bounds.
func DurationBucketBounds() []time.Duration {
	return append([]time.Duration(nil), durationBucketBounds[:]...)
}

func newHistogram() Histogram {
	buckets := make([]HistogramBucket, len(durationBucketBounds)+1)
	for index, bound := range durationBucketBounds {
		buckets[index].UpperBound = bound
	}
	buckets[len(durationBucketBounds)].Unbounded = true
	return Histogram{Buckets: buckets}
}

func cloneHistogram(histogram Histogram) Histogram {
	histogram.Buckets = append([]HistogramBucket(nil), histogram.Buckets...)
	return histogram
}

func observeHistogram(histogram *Histogram, duration time.Duration) {
	if duration < 0 {
		duration = 0
	}
	saturatingIncrement(&histogram.Count)
	saturatingAdd(&histogram.SumNanoseconds, uint64(duration))
	for index, bound := range durationBucketBounds {
		if duration <= bound {
			saturatingIncrement(&histogram.Buckets[index].Count)
		}
	}
	saturatingIncrement(&histogram.Buckets[len(durationBucketBounds)].Count)
}

func saturatingIncrement(value *uint64) {
	saturatingAdd(value, 1)
}

func saturatingAdd(value *uint64, addition uint64) {
	if ^uint64(0)-*value < addition {
		*value = ^uint64(0)
		return
	}
	*value += addition
}

func normalizeRecipe(value string) string {
	switch value = lowerTrim(value); value {
	case RecipeMicro, RecipeDense, RecipeCatalogue, RecipeTile, RecipeScreen, RecipeLightbox, RecipeZoom:
		return value
	default:
		return RecipeOther
	}
}

func normalizeFormat(value string) string {
	switch value = lowerTrim(value); value {
	case FormatJPEG, FormatJXL, FormatAVIF:
		return value
	default:
		return FormatOther
	}
}

func normalizeRange(value string) (string, bool) {
	switch value = lowerTrim(value); value {
	case RangeFull, RangeRange:
		return value, true
	default:
		return "", false
	}
}

func normalizeSource(value string) (string, bool) {
	if value = lowerTrim(value); value == SourcePersistentStore || value == SourceRAMCache {
		return value, true
	}
	return "", false
}

func normalizeOutcome(value string) (string, bool) {
	switch value = lowerTrim(value); value {
	case OutcomeSuccess, OutcomeOpenFailure, OutcomeStreamFailure:
		return value, true
	default:
		return "", false
	}
}

func lowerTrim(value string) string {
	// Labels are ASCII protocol values. strings.ToLower handles surrounding
	// whitespace and remains deterministic for any accidental Unicode input.
	return strings.ToLower(strings.TrimSpace(value))
}
