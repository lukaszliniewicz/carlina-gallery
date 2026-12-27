package derivativecache

import (
	"crypto/sha256"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func testKey(name string, size int64) Key {
	return Key{BackendKey: "derivatives", ObjectKey: name, SHA256: sha256.Sum256([]byte(name)), Bytes: size}
}

func bodyKey(name, body string) Key {
	key := testKey(name, int64(len(body)))
	key.SHA256 = sha256.Sum256([]byte(body))
	return key
}

func cacheWith(t *testing.T, capacity, maxEntry int64) *Cache {
	t.Helper()
	c, err := New(capacity, maxEntry)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func cacheWithOptions(t *testing.T, options Options) *Cache {
	t.Helper()
	c, err := NewWithOptions(options)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func fillBody(t *testing.T, c *Cache, key Key, body string, class ...AdmissionClass) {
	t.Helper()
	if key.SHA256 != sha256.Sum256([]byte(body)) {
		t.Fatalf("test key %q does not hash its body", key.ObjectKey)
	}
	f, err := c.BeginFill(key, class...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(); err != nil {
		t.Fatal(err)
	}
}

func readLookup(t *testing.T, c *Cache, key Key, offset, length int64) string {
	t.Helper()
	r, err := c.Lookup(key, offset, length)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestNewValidatesCapacityAndEntryBounds(t *testing.T) {
	for name, values := range map[string]struct {
		capacity int64
		maxEntry int64
	}{
		"negative capacity":   {-1, 1},
		"capacity ceiling":    {MaxCapacity + 1, 1},
		"zero entry":          {1, 0},
		"entry ceiling":       {MaxCapacity, MaxEntry + 1},
		"entry over capacity": {1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := New(values.capacity, values.maxEntry); err == nil {
				t.Fatalf("New(%d, %d) unexpectedly succeeded", values.capacity, values.maxEntry)
			}
		})
	}
}

func TestNewWithOptionsValidatesProtectedTargets(t *testing.T) {
	for name, options := range map[string]Options{
		"negative small target":    {Capacity: 8, MaxEntry: 8, CurationSmallTarget: -1, CurationLightboxTarget: 1},
		"negative lightbox target": {Capacity: 8, MaxEntry: 8, CurationSmallTarget: 1, CurationLightboxTarget: -1},
		"target sum":               {Capacity: 8, MaxEntry: 8, CurationSmallTarget: 5, CurationLightboxTarget: 4},
		"disabled target":          {Capacity: 0, MaxEntry: 1, CurationSmallTarget: 1, CurationLightboxTarget: 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := NewWithOptions(options); err == nil {
				t.Fatalf("NewWithOptions(%+v) unexpectedly succeeded", options)
			}
		})
	}
}

func TestNewDefaultTargetsUseExact75And25Arithmetic(t *testing.T) {
	for _, capacity := range []int64{0, 1, 2, 3, 4, 100} {
		capacity := capacity
		t.Run(strconv.FormatInt(capacity, 10), func(t *testing.T) {
			cache := cacheWith(t, capacity, 1)
			stats := cache.Stats()
			wantSmall := capacity * 3 / 4
			if stats.CurationSmallTarget != wantSmall || stats.CurationLightboxTarget != capacity-wantSmall ||
				stats.CurationSmallTarget+stats.CurationLightboxTarget != capacity {
				t.Fatalf("capacity %d targets = %+v", capacity, stats)
			}
		})
	}
}

func TestDisabledBehavior(t *testing.T) {
	c := cacheWith(t, 0, 4)
	key := testKey("disabled", 4)
	if _, err := c.Lookup(key, 0, key.Bytes); !errors.Is(err, ErrDisabled) {
		t.Fatalf("Lookup error = %v, want ErrDisabled", err)
	}
	if _, err := c.BeginFill(key); !errors.Is(err, ErrDisabled) {
		t.Fatalf("BeginFill error = %v, want ErrDisabled", err)
	}
	stats := c.Stats()
	if stats.Enabled || stats.Capacity != 0 || stats.MaxEntry != 4 || stats.Hits != 0 || stats.Misses != 0 ||
		stats.FillStarted != 0 || stats.FillRejected != 0 || stats.ResidentBytes != 0 || stats.ReservedBytes != 0 {
		t.Fatalf("disabled stats contain activity: %+v", stats)
	}
}

func TestCompositeKeyIsolation(t *testing.T) {
	c := cacheWith(t, 32, 16)
	key := bodyKey("same", "same")
	fillBody(t, c, key, "same")

	variants := []Key{
		{BackendKey: "other-backend", ObjectKey: key.ObjectKey, SHA256: key.SHA256, Bytes: key.Bytes},
		{BackendKey: key.BackendKey, ObjectKey: "other-object", SHA256: key.SHA256, Bytes: key.Bytes},
		{BackendKey: key.BackendKey, ObjectKey: key.ObjectKey, SHA256: sha256.Sum256([]byte("other-hash")), Bytes: key.Bytes},
		{BackendKey: key.BackendKey, ObjectKey: key.ObjectKey, SHA256: key.SHA256, Bytes: key.Bytes + 1},
	}
	for _, variant := range variants {
		if _, err := c.Lookup(variant, 0, variant.Bytes); !errors.Is(err, ErrCacheMiss) {
			t.Fatalf("variant %+v lookup error = %v, want miss", variant, err)
		}
	}
	if got := readLookup(t, c, key, 0, key.Bytes); got != "same" {
		t.Fatalf("original lookup = %q", got)
	}
}

func TestFullAndRangedLeaseReads(t *testing.T) {
	c := cacheWith(t, 32, 16)
	key := bodyKey("range", "abcdef")
	fillBody(t, c, key, "abcdef")

	full, err := c.Lookup(key, 0, 6)
	if err != nil {
		t.Fatal(err)
	}
	part, err := c.Lookup(key, 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	fullBody, _ := io.ReadAll(full)
	partBody, _ := io.ReadAll(part)
	if string(fullBody) != "abcdef" || string(partBody) != "cde" {
		t.Fatalf("full/range reads = %q/%q", fullBody, partBody)
	}
	if err := full.Close(); err != nil {
		t.Fatal(err)
	}
	if err := full.Close(); err != nil {
		t.Fatal(err)
	}
	if err := part.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Lookup(key, 6, 1); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("out-of-range lookup error = %v", err)
	}
}

func TestPinnedEntryBlocksEvictionPressure(t *testing.T) {
	c := cacheWith(t, 6, 6)
	a := bodyKey("pinned", "123456")
	b := bodyKey("replacement", "x")
	fillBody(t, c, a, "123456")
	lease, err := c.Lookup(a, 0, a.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.BeginFill(b); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("pinned pressure error = %v, want insufficient", err)
	}
	if stats := c.Stats(); stats.ResidentBytes != 6 || stats.Entries != 1 || stats.FillRejected != 1 {
		t.Fatalf("pinned pressure stats = %+v", stats)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	fillBody(t, c, b, "x")
	if _, err := c.Lookup(a, 0, a.Bytes); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("evicted pinned entry lookup = %v", err)
	}
	if got := readLookup(t, c, b, 0, b.Bytes); got != "x" {
		t.Fatalf("replacement body = %q", got)
	}
}

func TestLRUTouchAndEviction(t *testing.T) {
	c := cacheWith(t, 4, 4)
	a, b, d := bodyKey("a", "aa"), bodyKey("b", "bb"), bodyKey("d", "dd")
	fillBody(t, c, a, "aa")
	fillBody(t, c, b, "bb")
	_ = readLookup(t, c, a, 0, 2)
	fillBody(t, c, d, "dd")
	if _, err := c.Lookup(b, 0, b.Bytes); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("least-recently-used lookup = %v, want miss", err)
	}
	if got := readLookup(t, c, a, 0, 2); got != "aa" {
		t.Fatalf("touched entry body = %q", got)
	}
	if c.Stats().Evictions != 1 {
		t.Fatalf("evictions = %d, want 1", c.Stats().Evictions)
	}
}

func TestInspectDoesNotTouchLRUOrActivity(t *testing.T) {
	c := cacheWith(t, 4, 4)
	a, b, replacement := bodyKey("inspect-a", "aa"), bodyKey("inspect-b", "bb"), bodyKey("inspect-replacement", "rr")
	fillBody(t, c, a, "aa")
	fillBody(t, c, b, "bb")
	before := c.Stats()
	for i := 0; i < 3; i++ {
		class, ok := c.Inspect(a)
		if !ok || class != Ordinary {
			t.Fatalf("Inspect(a) = %v, %v", class, ok)
		}
	}
	after := c.Stats()
	if before.Hits != after.Hits || before.Misses != after.Misses || before.FillStarted != after.FillStarted ||
		before.FillCommitted != after.FillCommitted || before.FillAborted != after.FillAborted ||
		before.FillRejected != after.FillRejected || before.Evictions != after.Evictions {
		t.Fatalf("Inspect changed activity counters: before=%+v after=%+v", before, after)
	}
	if err := c.Promote(b); err != nil {
		t.Fatal(err)
	}
	if class, ok := c.Inspect(b); !ok || class != CurationSmall {
		t.Fatalf("Inspect(promoted b) = %v, %v", class, ok)
	}
	if _, ok := c.Inspect(testKey("missing", 2)); ok {
		t.Fatal("Inspect reported a nonresident key")
	}
	if _, ok := c.Inspect(Key{}); ok {
		t.Fatal("Inspect reported an invalid key")
	}
	if _, ok := cacheWith(t, 0, 4).Inspect(a); ok {
		t.Fatal("Inspect reported a disabled entry")
	}
	// Inspection does not make a old ordinary entry recent. The replacement
	// evicts a, while b remains available despite its class promotion.
	fillBody(t, c, replacement, "rr", Ordinary)
	if _, ok := c.Inspect(a); ok {
		t.Fatal("Inspect changed LRU order; a should have been evicted")
	}
	if class, ok := c.Inspect(b); !ok || class != CurationSmall {
		t.Fatalf("Inspect(b) after replacement = %v, %v", class, ok)
	}
}

func TestClassEntryCountsRemainCorrectAcrossReclassificationAndEviction(t *testing.T) {
	c := cacheWith(t, 6, 6)
	ordinary := bodyKey("count-ordinary", "oo")
	lightbox := bodyKey("count-lightbox", "ll")
	small := bodyKey("count-small", "ss")
	fillBody(t, c, ordinary, "oo")
	fillBody(t, c, lightbox, "ll", CurationLightbox)
	fillBody(t, c, small, "ss", CurationSmall)
	stats := c.Stats()
	if stats.OrdinaryEntries != 1 || stats.CurationSmallEntries != 1 || stats.CurationLightboxEntries != 1 {
		t.Fatalf("initial class counts = %+v", stats)
	}
	if err := c.Promote(ordinary); err != nil {
		t.Fatal(err)
	}
	if err := c.Demote(small); err != nil {
		t.Fatal(err)
	}
	stats = c.Stats()
	if stats.OrdinaryEntries != 1 || stats.CurationSmallEntries != 1 || stats.CurationLightboxEntries != 1 {
		t.Fatalf("reclassified class counts = %+v", stats)
	}
	// The new small entry is under its target and the ordinary entry is the
	// deterministic first eviction candidate. This exercises count removal.
	replacement := bodyKey("count-replacement", "rr")
	fillBody(t, c, replacement, "rr", CurationSmall)
	stats = c.Stats()
	if stats.OrdinaryEntries != 0 || stats.CurationSmallEntries != 2 || stats.CurationLightboxEntries != 1 || stats.Entries != 3 {
		t.Fatalf("post-eviction class counts = %+v", stats)
	}
}

func TestClassPriorityPromotionDemotion(t *testing.T) {
	c := cacheWith(t, 8, 8)
	ordinary := bodyKey("ordinary", "oooo")
	curated := bodyKey("curated", "cccc")
	fillBody(t, c, ordinary, "oooo")
	fillBody(t, c, curated, "cccc", CurationSmall)

	// Curation admission may displace ordinary bytes before touching its own
	// class, while the ordinary class cannot displace curated bytes.
	third := bodyKey("third", "x")
	fillBody(t, c, third, "x", CurationSmall)
	if _, err := c.Lookup(ordinary, 0, ordinary.Bytes); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("ordinary after curated admission = %v, want miss", err)
	}
	if err := c.Demote(curated); err != nil {
		t.Fatal(err)
	}
	if err := c.Promote(third); err != nil {
		t.Fatal(err)
	}
	stats := c.Stats()
	if stats.CurationSmallEntries != 1 || stats.CurationSmallBytes != 1 || stats.OrdinaryEntries != 1 || stats.OrdinaryBytes != 4 {
		t.Fatalf("class stats = %+v", stats)
	}
}

func TestCurationClassPriorityKeepsSmallBeforeLightbox(t *testing.T) {
	c := cacheWith(t, 8, 8)
	small := bodyKey("small", "ssss")
	lightbox := bodyKey("lightbox", "ll")
	lightboxSecond := bodyKey("lightbox-second", "mm")
	fillBody(t, c, small, "ssss", CurationSmall)
	fillBody(t, c, lightbox, "ll", CurationLightbox)
	fillBody(t, c, lightboxSecond, "mm", CurationLightbox)

	// A small-cohort admission may reclaim lower-priority lightbox bytes when
	// the small class is under target, but only down to the lightbox target.
	newSmall := bodyKey("new-small", "ss")
	fillBody(t, c, newSmall, "ss", CurationSmall)
	if _, err := c.Lookup(lightbox, 0, lightbox.Bytes); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("lightbox after small admission = %v, want miss", err)
	}
	stats := c.Stats()
	if stats.CurationSmallBytes != 6 || stats.CurationLightboxBytes != 2 {
		t.Fatalf("priority stats = %+v", stats)
	}
}

func TestSoftTargetsBorrowAndReclaimSmallFromLightbox(t *testing.T) {
	c := cacheWithOptions(t, Options{Capacity: 100, MaxEntry: 10, CurationSmallTarget: 75, CurationLightboxTarget: 25})
	for i := 0; i < 14; i++ {
		key := bodyKey("small-"+strconv.Itoa(i), "small")
		fillBody(t, c, key, "small", CurationSmall)
	}
	for i := 0; i < 6; i++ {
		key := bodyKey("lightbox-"+strconv.Itoa(i), "light")
		fillBody(t, c, key, "light", CurationLightbox)
	}
	// Small is under target while lightbox has borrowed 5 bytes. The new
	// reservation reclaims that excess and reaches the small target.
	fill, err := c.BeginFill(testKey("small-reserved", 10), CurationSmall)
	if err != nil {
		t.Fatal(err)
	}
	stats := c.Stats()
	if stats.CurationSmallBytes+stats.ReservedCurationSmallBytes != 75 ||
		stats.CurationLightboxBytes != 25 || stats.ReservedCurationSmallBytes != 10 {
		t.Fatalf("small reclaim accounting = %+v", stats)
	}
	if err := fill.Abort(); err != nil {
		t.Fatal(err)
	}
}

func TestSoftTargetsBorrowAndReclaimLightboxFromSmall(t *testing.T) {
	c := cacheWithOptions(t, Options{Capacity: 100, MaxEntry: 10, CurationSmallTarget: 75, CurationLightboxTarget: 25})
	for i := 0; i < 16; i++ {
		key := bodyKey("small-"+strconv.Itoa(i), "small")
		fillBody(t, c, key, "small", CurationSmall)
	}
	for i := 0; i < 4; i++ {
		key := bodyKey("lightbox-"+strconv.Itoa(i), "light")
		fillBody(t, c, key, "light", CurationLightbox)
	}
	fill, err := c.BeginFill(testKey("lightbox-reserved", 10), CurationLightbox)
	if err != nil {
		t.Fatal(err)
	}
	stats := c.Stats()
	if stats.CurationLightboxBytes+stats.ReservedCurationLightboxBytes != 25 ||
		stats.CurationSmallBytes != 75 || stats.ReservedCurationLightboxBytes != 10 {
		t.Fatalf("lightbox reclaim accounting = %+v", stats)
	}
	if err := fill.Abort(); err != nil {
		t.Fatal(err)
	}
}

func TestSoftTargetReservationsCountByClass(t *testing.T) {
	c := cacheWithOptions(t, Options{Capacity: 100, MaxEntry: 100, CurationSmallTarget: 75, CurationLightboxTarget: 25})
	small, err := c.BeginFill(testKey("small-in-flight", 60), CurationSmall)
	if err != nil {
		t.Fatal(err)
	}
	lightbox, err := c.BeginFill(testKey("lightbox-in-flight", 40), CurationLightbox)
	if err != nil {
		t.Fatal(err)
	}
	stats := c.Stats()
	if stats.ReservedBytes != 100 || stats.ReservedCurationSmallBytes != 60 || stats.ReservedCurationLightboxBytes != 40 {
		t.Fatalf("class reservation gauges = %+v", stats)
	}
	// Reserved bytes are not evictable. A second small reservation cannot
	// overclaim the target or displace the in-flight lightbox body.
	if _, err := c.BeginFill(testKey("small-overclaim", 1), CurationSmall); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("in-flight target overclaim error = %v", err)
	}
	if err := small.Abort(); err != nil {
		t.Fatal(err)
	}
	if err := lightbox.Abort(); err != nil {
		t.Fatal(err)
	}
	if stats := c.Stats(); stats.ReservedBytes != 0 || stats.ReservedCurationSmallBytes != 0 || stats.ReservedCurationLightboxBytes != 0 {
		t.Fatalf("reservation cleanup = %+v", stats)
	}
}

func TestSoftTargetPinnedSiblingCannotBeReclaimed(t *testing.T) {
	c := cacheWithOptions(t, Options{Capacity: 100, MaxEntry: 100, CurationSmallTarget: 75, CurationLightboxTarget: 25})
	small := bodyKey("pinned-small", strings.Repeat("s", 80))
	lightbox := bodyKey("pinned-lightbox", strings.Repeat("l", 20))
	fillBody(t, c, small, strings.Repeat("s", 80), CurationSmall)
	fillBody(t, c, lightbox, strings.Repeat("l", 20), CurationLightbox)
	smallLease, err := c.Lookup(small, 0, small.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	defer smallLease.Close()
	lightboxLease, err := c.Lookup(lightbox, 0, lightbox.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	defer lightboxLease.Close()
	if _, err := c.BeginFill(testKey("lightbox-cannot-reclaim", 10), CurationLightbox); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("pinned sibling error = %v", err)
	}
}

func TestOrdinaryAdmissionRejectsWhenOnlyCuratedAndPinnedCapacityRemains(t *testing.T) {
	c := cacheWith(t, 8, 8)
	curated := bodyKey("curated-pinned", "cccc")
	fillBody(t, c, curated, "cccc", CurationSmall)
	lease, err := c.Lookup(curated, 0, curated.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	ordinary := testKey("ordinary-too-large", 5)
	if _, err := c.BeginFill(ordinary); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("ordinary pinned rejection = %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedReservationDoesNotPartiallyEvict(t *testing.T) {
	c := cacheWith(t, 8, 8)
	ordinary := bodyKey("ordinary-retained", "oooo")
	curated := bodyKey("curated-pinned", "cccc")
	fillBody(t, c, ordinary, "oooo")
	fillBody(t, c, curated, "cccc", CurationSmall)
	lease, err := c.Lookup(curated, 0, curated.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err := c.BeginFill(testKey("cannot-fit", 5)); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("partial reservation error = %v", err)
	}
	if got := readLookup(t, c, ordinary, 0, ordinary.Bytes); got != "oooo" {
		t.Fatalf("ordinary entry was partially evicted: %q", got)
	}
	if stats := c.Stats(); stats.Evictions != 0 || stats.ResidentBytes != 8 {
		t.Fatalf("rejected reservation stats = %+v", stats)
	}
}

func TestResidentAndReservedCapacity(t *testing.T) {
	c := cacheWith(t, 10, 10)
	resident := bodyKey("resident", "1234")
	fillBody(t, c, resident, "1234")
	lease, err := c.Lookup(resident, 0, resident.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	reserved := testKey("reserved", 4)
	f, err := c.BeginFill(reserved)
	if err != nil {
		t.Fatal(err)
	}
	stats := c.Stats()
	if stats.ResidentBytes+stats.ReservedBytes > stats.Capacity || stats.ResidentBytes != 4 || stats.ReservedBytes != 4 {
		t.Fatalf("capacity accounting = %+v", stats)
	}
	third := testKey("third", 3)
	if _, err := c.BeginFill(third); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("reserved capacity rejection = %v", err)
	}
	if err := f.Abort(); err != nil {
		t.Fatal(err)
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestEntryCapAndDuplicateFill(t *testing.T) {
	c := cacheWith(t, 16, 4)
	tooLarge := testKey("too-large", 5)
	if _, err := c.BeginFill(tooLarge); !errors.Is(err, ErrEntryTooLarge) {
		t.Fatalf("entry cap error = %v", err)
	}
	key := testKey("duplicate", 4)
	f, err := c.BeginFill(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.BeginFill(key); !errors.Is(err, ErrFillInFlight) {
		t.Fatalf("duplicate fill error = %v", err)
	}
	if err := f.Abort(); err != nil {
		t.Fatal(err)
	}
	if stats := c.Stats(); stats.FillStarted != 1 || stats.FillRejected != 2 || stats.FillAborted != 1 || stats.ReservedBytes != 0 {
		t.Fatalf("fill rejection stats = %+v", stats)
	}
}

func TestBeginFillAllocationDoesNotHoldCacheMutex(t *testing.T) {
	c := cacheWith(t, 16, 16)
	seed := bodyKey("seed", "seed")
	fillBody(t, c, seed, "seed")

	started := make(chan struct{})
	allow := make(chan struct{})
	previousAllocator := c.allocateBuffer
	c.allocateBuffer = func(size int64) []byte {
		close(started)
		<-allow
		return make([]byte, int(size))
	}
	released := false
	defer func() {
		if !released {
			close(allow)
		}
		c.allocateBuffer = previousAllocator
	}()

	key := bodyKey("allocation", "allocate")
	type fillResult struct {
		fill *Fill
		err  error
	}
	result := make(chan fillResult, 1)
	go func() {
		fill, err := c.BeginFill(key)
		result <- fillResult{fill: fill, err: err}
	}()
	<-started

	duplicateDone := make(chan error, 1)
	go func() {
		_, err := c.BeginFill(key)
		duplicateDone <- err
	}()
	select {
	case err := <-duplicateDone:
		if !errors.Is(err, ErrFillInFlight) {
			t.Fatalf("duplicate BeginFill while allocation was paused: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("duplicate BeginFill waited for fill buffer allocation")
	}

	lookupDone := make(chan error, 1)
	go func() {
		reader, err := c.Lookup(seed, 0, seed.Bytes)
		if err == nil {
			_ = reader.Close()
		}
		lookupDone <- err
	}()
	select {
	case err := <-lookupDone:
		if err != nil {
			t.Fatalf("Lookup while fill allocation was paused: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Lookup waited for fill buffer allocation")
	}

	close(allow)
	released = true
	fill := <-result
	if fill.err != nil {
		t.Fatal(fill.err)
	}
	if err := fill.fill.Abort(); err != nil {
		t.Fatal(err)
	}
}

func TestCommitIncompleteOverflowAbortAndIdempotence(t *testing.T) {
	c := cacheWith(t, 16, 8)
	key := bodyKey("exact", "abcd")
	f, err := c.BeginFill(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("abcde")); !errors.Is(err, ErrFillOverflow) {
		t.Fatalf("overflow error = %v", err)
	}
	if err := f.Commit(); !errors.Is(err, ErrFillIncomplete) {
		t.Fatalf("incomplete commit error = %v", err)
	}
	if _, err := f.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := f.Abort(); err != nil {
		t.Fatal(err)
	}
	if got := readLookup(t, c, key, 0, key.Bytes); got != "abcd" {
		t.Fatalf("committed body = %q", got)
	}
	abortKey := testKey("abort", 3)
	abortFill, err := c.BeginFill(abortKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := abortFill.Abort(); err != nil {
		t.Fatal(err)
	}
	if err := abortFill.Abort(); err != nil {
		t.Fatal(err)
	}
	if stats := c.Stats(); stats.ReservedBytes != 0 || stats.InFlightFills != 0 || stats.FillCommitted != 1 || stats.FillAborted != 1 {
		t.Fatalf("terminal fill stats = %+v", stats)
	}
}

func TestCommitHashMismatchAbortsAndReleasesReservation(t *testing.T) {
	c := cacheWith(t, 16, 8)
	key := testKey("hash-mismatch", 4)
	fill, err := c.BeginFill(key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fill.Write([]byte("abcd")); err != nil {
		t.Fatal(err)
	}
	if err := fill.Commit(); !errors.Is(err, ErrFillHashMismatch) {
		t.Fatalf("mismatched commit error = %v", err)
	}
	if err := fill.Commit(); err != nil {
		t.Fatalf("repeated mismatched commit = %v", err)
	}
	if err := fill.Abort(); err != nil {
		t.Fatalf("abort after mismatched commit = %v", err)
	}
	stats := c.Stats()
	if stats.Entries != 0 || stats.ResidentBytes != 0 || stats.ReservedBytes != 0 || stats.InFlightFills != 0 ||
		stats.FillStarted != 1 || stats.FillCommitted != 0 || stats.FillAborted != 1 {
		t.Fatalf("mismatched commit cleanup = %+v", stats)
	}
	if _, err := c.Lookup(key, 0, key.Bytes); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("mismatched key lookup = %v, want miss", err)
	}
	// The exact key can be retried after the failed publication because its
	// reservation and in-flight token were both released.
	retry, err := c.BeginFill(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := retry.Abort(); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentLookupFillAndSnapshot(t *testing.T) {
	c := cacheWith(t, 512, 32)
	keys := make([]Key, 32)
	for i := range keys {
		keyName := strings.Repeat(string(rune('a'+i%26)), 1) + string(rune('0'+i/26))
		keys[i] = bodyKey(keyName, "12345678")
	}
	var group sync.WaitGroup
	for _, key := range keys {
		key := key
		group.Add(1)
		go func() {
			defer group.Done()
			f, err := c.BeginFill(key)
			if err != nil {
				return
			}
			_, _ = f.Write([]byte("12345678"))
			_ = f.Commit()
		}()
	}
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for _, key := range keys {
				reader, err := c.Lookup(key, 0, key.Bytes)
				if err == nil {
					_, _ = io.Copy(io.Discard, reader)
					_ = reader.Close()
				}
				_ = c.Stats()
			}
		}()
	}
	group.Wait()
	stats := c.Stats()
	if stats.ResidentBytes+stats.ReservedBytes > stats.Capacity || stats.InFlightFills != 0 {
		t.Fatalf("concurrent final stats = %+v", stats)
	}
	if stats.OrdinaryEntries+stats.CurationSmallEntries+stats.CurationLightboxEntries != stats.Entries ||
		stats.OrdinaryBytes+stats.CurationSmallBytes+stats.CurationLightboxBytes != stats.ResidentBytes {
		t.Fatalf("concurrent class snapshot = %+v", stats)
	}
}

func TestStatsHaveNoPrivateFacts(t *testing.T) {
	type allowed struct {
		Enabled, Capacity, MaxEntry, Hits, Misses, FillStarted, FillCommitted,
		FillAborted, FillRejected, Evictions, ResidentBytes, Entries,
		OrdinaryBytes, OrdinaryEntries, CurationSmallBytes, CurationSmallEntries,
		CurationLightboxBytes, CurationLightboxEntries,
		CurationSmallTarget, CurationLightboxTarget, ReservedBytes,
		ReservedOrdinaryBytes, ReservedCurationSmallBytes,
		ReservedCurationLightboxBytes, InFlightFills interface{}
	}
	statsType := reflect.TypeOf(Stats{})
	allowedType := reflect.TypeOf(allowed{})
	if statsType.NumField() != allowedType.NumField() {
		t.Fatalf("Stats gained non-aggregate fields: %d", statsType.NumField())
	}
	for i := 0; i < statsType.NumField(); i++ {
		if statsType.Field(i).Name != allowedType.Field(i).Name {
			t.Fatalf("unexpected Stats field %q", statsType.Field(i).Name)
		}
	}
	c := cacheWith(t, 8, 8)
	fillBody(t, c, bodyKey("private-path-must-not-escape", "x"), "x")
	if stats := c.Stats(); stats.Entries != 1 || stats.ResidentBytes != 1 {
		t.Fatalf("aggregate snapshot = %+v", stats)
	}
}
