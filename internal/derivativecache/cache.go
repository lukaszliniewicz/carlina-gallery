// Package derivativecache provides a process-local cache for complete encoded
// ordinary derivative bodies.
//
// The cache deliberately knows nothing about authorization, derivative
// policy, or persistent storage. Callers must complete those checks before
// looking up a key or beginning a fill.
package derivativecache

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
)

const (
	// MaxCapacity is the initial supported aggregate cache ceiling.
	MaxCapacity int64 = 4 << 30
	// MaxEntry is the hard per-derivative cache ceiling.
	MaxEntry int64 = 2 << 30
)

// Options configures one cache. The protected targets are soft byte floors,
// not separate hard pools: unused target capacity can be borrowed by either
// protected class, while the aggregate Capacity remains the only hard limit.
// Target bytes may sum to less than Capacity, leaving an additional ordinary
// spare area; they may not exceed Capacity.
type Options struct {
	Capacity               int64
	MaxEntry               int64
	CurationSmallTarget    int64
	CurationLightboxTarget int64
}

var (
	ErrDisabled         = errors.New("derivative cache is disabled")
	ErrInvalidKey       = errors.New("derivative cache key is invalid")
	ErrInvalidRange     = errors.New("derivative cache range is invalid")
	ErrCacheMiss        = errors.New("derivative cache miss")
	ErrEntryTooLarge    = errors.New("derivative cache entry exceeds the configured limit")
	ErrInsufficient     = errors.New("derivative cache has insufficient evictable capacity")
	ErrFillInFlight     = errors.New("derivative cache fill is already in flight")
	ErrAlreadyCached    = errors.New("derivative is already cached")
	ErrFillClosed       = errors.New("derivative cache fill is closed")
	ErrFillIncomplete   = errors.New("derivative cache fill is incomplete")
	ErrFillOverflow     = errors.New("derivative cache fill exceeds its declared length")
	ErrFillHashMismatch = errors.New("derivative cache fill hash does not match its key")
	ErrInvalidClass     = errors.New("derivative cache admission class is invalid")
)

// AdmissionClass is a deliberately small residency hint. It does not encode
// a semantic selector: a later controller may classify a key as part of a
// curated working set without changing the cache's identity or authorization
// model. Both curated classes use symmetric soft protected targets: an
// under-target class may reclaim only its sibling's bytes above that
// sibling's target, while unused target capacity remains borrowable.
type AdmissionClass uint8

const (
	// Ordinary entries use only capacity not occupied by curated entries.
	Ordinary AdmissionClass = iota
	// CurationSmall entries may evict ordinary entries and, while under target,
	// sibling lightbox entries above their target before their own LRU.
	CurationSmall
	// CurationLightbox has the symmetric target-aware behavior with small
	// entries; it has no unconditional priority relationship with small.
	CurationLightbox
)

func (class AdmissionClass) valid() bool {
	return class == Ordinary || class == CurationSmall || class == CurationLightbox
}

// Key is the complete identity of one immutable encoded ordinary derivative.
// BackendKey and ObjectKey are opaque to this package. SHA256 and Bytes bind
// the persistent object contents and declared body length to that identity.
type Key struct {
	BackendKey string
	ObjectKey  string
	SHA256     [sha256.Size]byte
	Bytes      int64
}

func (key Key) valid() bool {
	return key.BackendKey != "" && key.ObjectKey != "" && key.Bytes > 0
}

// Stats is an immutable, aggregate-only cache snapshot. It deliberately has
// no fields that can identify a derivative, backend, path, or error.
type Stats struct {
	Enabled                       bool
	Capacity                      int64
	MaxEntry                      int64
	Hits                          uint64
	Misses                        uint64
	FillStarted                   uint64
	FillCommitted                 uint64
	FillAborted                   uint64
	FillRejected                  uint64
	Evictions                     uint64
	ResidentBytes                 int64
	Entries                       int64
	OrdinaryBytes                 int64
	OrdinaryEntries               int64
	CurationSmallBytes            int64
	CurationSmallEntries          int64
	CurationLightboxBytes         int64
	CurationLightboxEntries       int64
	CurationSmallTarget           int64
	CurationLightboxTarget        int64
	ReservedBytes                 int64
	ReservedOrdinaryBytes         int64
	ReservedCurationSmallBytes    int64
	ReservedCurationLightboxBytes int64
	InFlightFills                 int64
}

type entry struct {
	key   Key
	body  []byte
	pins  int64
	class AdmissionClass
	elem  *list.Element
}

type fillState uint8

const (
	fillOpen fillState = iota
	fillCommitted
	fillAborted
)

// Fill reserves and owns the body buffer until Commit or Abort. Fill is safe
// to close more than once; callers should call Abort on all non-committed
// paths, including cancellation and short reads.
type Fill struct {
	cache *Cache
	key   Key
	class AdmissionClass
	mu    sync.Mutex
	buf   []byte
	wrote int64
	state fillState
}

// Cache is a concurrency-safe, byte-bounded LRU. Its zero value is not ready
// for use; construct it with New.
type Cache struct {
	mu                     sync.Mutex
	capacity               int64
	maxEntry               int64
	entries                map[Key]*entry
	lru                    *list.List
	inflight               map[Key]*Fill
	resident               int64
	residentByClass        [3]int64
	residentEntriesByClass [3]int64
	reserved               int64
	reservedByClass        [3]int64
	stats                  Stats
	allocateBuffer         func(int64) []byte
}

func allocateFillBuffer(size int64) []byte {
	return make([]byte, int(size))
}

// New constructs a cache. capacity==0 is a valid disabled configuration.
// maxEntry remains validated while disabled so an operator can change only
// the aggregate switch without introducing an invalid per-entry setting. The
// enabled default reserves a soft 75/25 target split using integer floor for
// the small cohort and the remainder for lightbox, so the targets sum exactly
// to Capacity even for tiny capacities.
func New(capacity, maxEntry int64) (*Cache, error) {
	smallTarget := capacity * 3 / 4
	return NewWithOptions(Options{
		Capacity:               capacity,
		MaxEntry:               maxEntry,
		CurationSmallTarget:    smallTarget,
		CurationLightboxTarget: capacity - smallTarget,
	})
}

// NewWithOptions constructs a cache with explicit soft protected targets.
func NewWithOptions(options Options) (*Cache, error) {
	capacity, maxEntry := options.Capacity, options.MaxEntry
	if capacity < 0 || capacity > MaxCapacity {
		return nil, fmt.Errorf("capacity must be between 0 and %d: %d", MaxCapacity, capacity)
	}
	if maxEntry < 1 || maxEntry > MaxEntry {
		return nil, fmt.Errorf("max entry must be between 1 and %d: %d", MaxEntry, maxEntry)
	}
	if capacity > 0 && maxEntry > capacity {
		return nil, fmt.Errorf("max entry %d exceeds capacity %d", maxEntry, capacity)
	}
	if options.CurationSmallTarget < 0 || options.CurationLightboxTarget < 0 {
		return nil, fmt.Errorf("curation targets must not be negative")
	}
	if options.CurationSmallTarget+options.CurationLightboxTarget > capacity {
		return nil, fmt.Errorf("curation targets must not exceed capacity %d", capacity)
	}

	return &Cache{
		capacity:       capacity,
		maxEntry:       maxEntry,
		entries:        make(map[Key]*entry),
		lru:            list.New(),
		inflight:       make(map[Key]*Fill),
		allocateBuffer: allocateFillBuffer,
		stats: Stats{
			Enabled:                capacity > 0,
			Capacity:               capacity,
			MaxEntry:               maxEntry,
			CurationSmallTarget:    options.CurationSmallTarget,
			CurationLightboxTarget: options.CurationLightboxTarget,
		},
	}, nil
}

// Lookup returns a pinned, zero-copy reader over [offset, offset+length) of a
// complete cached body. The returned reader's Close releases the pin. A miss,
// including an in-flight fill, never waits for another caller.
func (c *Cache) Lookup(key Key, offset, length int64) (io.ReadCloser, error) {
	if c == nil {
		return nil, ErrDisabled
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.capacity == 0 {
		return nil, ErrDisabled
	}
	if !key.valid() {
		c.inc(&c.stats.Misses)
		return nil, ErrInvalidKey
	}
	if key.Bytes > c.maxEntry || key.Bytes > MaxEntry {
		c.inc(&c.stats.Misses)
		return nil, ErrEntryTooLarge
	}
	if err := validRange(key.Bytes, offset, length); err != nil {
		c.inc(&c.stats.Misses)
		return nil, err
	}
	e, ok := c.entries[key]
	if !ok {
		c.inc(&c.stats.Misses)
		return nil, ErrCacheMiss
	}
	e.pins++
	c.lru.MoveToFront(e.elem)
	c.inc(&c.stats.Hits)
	return &lease{
		reader: bytes.NewReader(e.body[offset : offset+length]),
		release: func() {
			c.release(e)
		},
	}, nil
}

// Inspect reports the admission class of a resident entry without pinning
// it, touching LRU order, or changing hit/miss/fill counters. It is intended
// for bounded reconciliation; callers must still perform ordinary delivery
// authorization separately.
func (c *Cache) Inspect(key Key) (AdmissionClass, bool) {
	if c == nil || c.capacity == 0 || !key.valid() {
		return Ordinary, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return Ordinary, false
	}
	return entry.class, true
}

// BeginFill reserves the entire declared body and returns the sole fill token
// for key. Reservation happens before allocation, and accounts against the
// aggregate limit alongside resident bytes. The optional class defaults to
// Ordinary; passing more than one class is rejected.
func (c *Cache) BeginFill(key Key, classes ...AdmissionClass) (*Fill, error) {
	if c == nil {
		return nil, ErrDisabled
	}
	c.mu.Lock()
	fill, err := c.beginFillLocked(key, classes...)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}

	// The reservation and in-flight registration deliberately precede this
	// allocation, but the cache-wide mutex does not. A duplicate caller sees
	// the registered token and fails immediately while a large buffer is being
	// allocated; no lookup or unrelated cache operation waits for make.
	fill.buf = c.allocateBuffer(key.Bytes)
	return fill, nil
}

// beginFillLocked validates and registers a fill while c.mu is held. It does
// not allocate the body buffer: the reservation must be visible before
// allocation, and the allocation must not hold the cache-wide mutex.
func (c *Cache) beginFillLocked(key Key, classes ...AdmissionClass) (*Fill, error) {
	if c.capacity == 0 {
		return nil, ErrDisabled
	}
	class := Ordinary
	if len(classes) > 1 || (len(classes) == 1 && !classes[0].valid()) {
		c.inc(&c.stats.FillRejected)
		return nil, ErrInvalidClass
	}
	if len(classes) == 1 {
		class = classes[0]
	}
	if !key.valid() {
		c.inc(&c.stats.FillRejected)
		return nil, ErrInvalidKey
	}
	if key.Bytes > c.maxEntry || key.Bytes > MaxEntry {
		c.inc(&c.stats.FillRejected)
		return nil, ErrEntryTooLarge
	}
	if _, ok := c.entries[key]; ok {
		c.inc(&c.stats.FillRejected)
		return nil, ErrAlreadyCached
	}
	if _, ok := c.inflight[key]; ok {
		c.inc(&c.stats.FillRejected)
		return nil, ErrFillInFlight
	}
	if !c.reserve(key.Bytes, class) {
		c.inc(&c.stats.FillRejected)
		return nil, ErrInsufficient
	}

	fill := &Fill{cache: c, key: key, class: class}
	c.inflight[key] = fill
	c.inc(&c.stats.FillStarted)
	c.stats.ReservedBytes = c.reserved
	c.stats.InFlightFills = int64(len(c.inflight))
	return fill, nil
}

// SetClass changes the residency class of an existing entry. It touches the
// entry as a recent item and changes only aggregate class gauges. A pinned
// entry can be reclassified safely; its pin continues to prevent eviction.
func (c *Cache) SetClass(key Key, class AdmissionClass) error {
	if c == nil || c.capacity == 0 {
		return ErrDisabled
	}
	if !class.valid() {
		return ErrInvalidClass
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return ErrCacheMiss
	}
	if e.class == class {
		c.lru.MoveToFront(e.elem)
		return nil
	}
	bytes := int64(len(e.body))
	c.residentByClass[e.class] -= bytes
	c.residentEntriesByClass[e.class]--
	c.residentByClass[class] += bytes
	c.residentEntriesByClass[class]++
	e.class = class
	c.lru.MoveToFront(e.elem)
	return nil
}

// Promote makes an existing entry part of the broad curated residency class.
func (c *Cache) Promote(key Key) error { return c.SetClass(key, CurationSmall) }

// Demote returns an existing entry to ordinary spare-capacity residency.
func (c *Cache) Demote(key Key) error { return c.SetClass(key, Ordinary) }

// Stats returns an immutable aggregate snapshot.
func (c *Cache) Stats() Stats {
	if c == nil {
		return Stats{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	snapshot := c.stats
	snapshot.ResidentBytes = c.resident
	snapshot.Entries = int64(len(c.entries))
	snapshot.OrdinaryBytes = c.residentByClass[Ordinary]
	snapshot.OrdinaryEntries = c.residentEntriesByClass[Ordinary]
	snapshot.CurationSmallBytes = c.residentByClass[CurationSmall]
	snapshot.CurationSmallEntries = c.residentEntriesByClass[CurationSmall]
	snapshot.CurationLightboxBytes = c.residentByClass[CurationLightbox]
	snapshot.CurationLightboxEntries = c.residentEntriesByClass[CurationLightbox]
	snapshot.ReservedBytes = c.reserved
	snapshot.ReservedOrdinaryBytes = c.reservedByClass[Ordinary]
	snapshot.ReservedCurationSmallBytes = c.reservedByClass[CurationSmall]
	snapshot.ReservedCurationLightboxBytes = c.reservedByClass[CurationLightbox]
	snapshot.InFlightFills = int64(len(c.inflight))
	return snapshot
}

// Write appends bytes to the declared body. It never accepts more than the
// exact declared length. Fill's mutex is independent from Cache's mutex, so
// caller I/O is never performed while the cache is locked.
func (f *Fill) Write(p []byte) (int, error) {
	if f == nil {
		return 0, ErrFillClosed
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state != fillOpen {
		return 0, ErrFillClosed
	}
	remaining := f.key.Bytes - f.wrote
	if int64(len(p)) > remaining {
		return 0, ErrFillOverflow
	}
	copy(f.buf[f.wrote:f.wrote+int64(len(p))], p)
	f.wrote += int64(len(p))
	return len(p), nil
}

// Commit publishes a complete body. Repeated Commit and Abort calls are safe
// no-ops after the fill reaches a terminal state. An incomplete Commit leaves
// the fill open so the caller can append more bytes or Abort it.
func (f *Fill) Commit() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state != fillOpen {
		return nil
	}
	if f.wrote != f.key.Bytes {
		return ErrFillIncomplete
	}
	bodyHash := sha256.Sum256(f.buf)

	c := f.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if current, ok := c.inflight[f.key]; !ok || current != f {
		// This can only happen if a future implementation adds explicit cache
		// invalidation. Do not publish a token that lost its reservation.
		f.state = fillAborted
		f.buf = nil
		return ErrFillClosed
	}
	delete(c.inflight, f.key)
	c.reserved -= f.key.Bytes
	c.reservedByClass[f.class] -= f.key.Bytes
	if bodyHash != f.key.SHA256 {
		f.buf = nil
		f.state = fillAborted
		c.inc(&c.stats.FillAborted)
		c.stats.ReservedBytes = c.reserved
		c.stats.InFlightFills = int64(len(c.inflight))
		return ErrFillHashMismatch
	}
	e := &entry{key: f.key, body: f.buf, class: f.class}
	e.elem = c.lru.PushFront(e)
	c.entries[f.key] = e
	c.resident += f.key.Bytes
	c.residentByClass[f.class] += f.key.Bytes
	c.residentEntriesByClass[f.class]++
	f.buf = nil
	f.state = fillCommitted
	c.inc(&c.stats.FillCommitted)
	c.stats.ReservedBytes = c.reserved
	c.stats.ResidentBytes = c.resident
	c.stats.Entries = int64(len(c.entries))
	c.stats.InFlightFills = int64(len(c.inflight))
	return nil
}

// Abort releases an outstanding reservation without publishing bytes.
func (f *Fill) Abort() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.state != fillOpen {
		return nil
	}
	c := f.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if current, ok := c.inflight[f.key]; !ok || current != f {
		f.state = fillAborted
		f.buf = nil
		return ErrFillClosed
	}
	delete(c.inflight, f.key)
	c.reserved -= f.key.Bytes
	c.reservedByClass[f.class] -= f.key.Bytes
	f.buf = nil
	f.state = fillAborted
	c.inc(&c.stats.FillAborted)
	c.stats.ReservedBytes = c.reserved
	c.stats.InFlightFills = int64(len(c.inflight))
	return nil
}

type lease struct {
	reader  *bytes.Reader
	release func()
	once    sync.Once
}

func (l *lease) Read(p []byte) (int, error) { return l.reader.Read(p) }

func (l *lease) Close() error {
	if l == nil {
		return nil
	}
	l.once.Do(l.release)
	return nil
}

func validRange(size, offset, length int64) error {
	if offset < 0 || length < 0 || offset > size || length > size-offset {
		return ErrInvalidRange
	}
	return nil
}

// reserve evicts deterministic least-recently-used unpinned entries until
// resident + reserved + requested fits. Protected classes may reclaim a
// sibling only while they are below their own target, and only from sibling
// bytes above that sibling's target. The caller holds c.mu.
func (c *Cache) reserve(bytes int64, class AdmissionClass) bool {
	needed := c.resident + c.reserved + bytes - c.capacity
	if needed > 0 {
		var evictable int64
		for _, candidateClass := range evictionOrder(class, c) {
			limit := c.evictionLimit(class, candidateClass)
			if limit <= 0 {
				continue
			}
			for element := c.lru.Back(); element != nil; element = element.Prev() {
				candidate := element.Value.(*entry)
				candidateBytes := int64(len(candidate.body))
				if candidate.class == candidateClass && candidate.pins == 0 && candidateBytes <= limit {
					evictable += candidateBytes
					limit -= candidateBytes
					if evictable >= needed {
						break
					}
				}
			}
			if evictable >= needed {
				break
			}
		}
		if evictable < needed {
			return false
		}
	}
	for c.resident+c.reserved+bytes > c.capacity {
		var victim *entry
		for _, candidateClass := range evictionOrder(class, c) {
			limit := c.evictionLimit(class, candidateClass)
			if limit <= 0 {
				continue
			}
			for element := c.lru.Back(); element != nil; element = element.Prev() {
				candidate := element.Value.(*entry)
				if candidate.pins == 0 && candidate.class == candidateClass && int64(len(candidate.body)) <= limit {
					victim = candidate
					break
				}
			}
			if victim != nil {
				break
			}
		}
		if victim == nil {
			return false
		}
		delete(c.entries, victim.key)
		c.lru.Remove(victim.elem)
		c.resident -= int64(len(victim.body))
		c.residentByClass[victim.class] -= int64(len(victim.body))
		c.residentEntriesByClass[victim.class]--
		c.inc(&c.stats.Evictions)
	}
	c.reserved += bytes
	c.reservedByClass[class] += bytes
	return true
}

func (c *Cache) evictionLimit(admission, candidate AdmissionClass) int64 {
	sibling := siblingClass(admission)
	if sibling != candidate {
		return math.MaxInt64
	}
	excess := c.residentByClass[sibling] + c.reservedByClass[sibling] - c.target(sibling)
	if excess < 0 {
		return 0
	}
	return excess
}

func evictionOrder(class AdmissionClass, c *Cache) []AdmissionClass {
	switch class {
	case CurationSmall:
		if c.occupied(class) < c.target(class) {
			return []AdmissionClass{Ordinary, CurationLightbox, CurationSmall}
		}
		return []AdmissionClass{Ordinary, CurationSmall}
	case CurationLightbox:
		if c.occupied(class) < c.target(class) {
			return []AdmissionClass{Ordinary, CurationSmall, CurationLightbox}
		}
		return []AdmissionClass{Ordinary, CurationLightbox}
	default:
		return []AdmissionClass{Ordinary}
	}
}

func siblingClass(class AdmissionClass) AdmissionClass {
	switch class {
	case CurationSmall:
		return CurationLightbox
	case CurationLightbox:
		return CurationSmall
	default:
		return class
	}
}

func (c *Cache) occupied(class AdmissionClass) int64 {
	return c.residentByClass[class] + c.reservedByClass[class]
}

func (c *Cache) target(class AdmissionClass) int64 {
	switch class {
	case CurationSmall:
		return c.stats.CurationSmallTarget
	case CurationLightbox:
		return c.stats.CurationLightboxTarget
	default:
		return 0
	}
}

func (c *Cache) release(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e.pins > 0 {
		e.pins--
	}
}

func (c *Cache) inc(value *uint64) {
	if *value != math.MaxUint64 {
		*value++
	}
}
