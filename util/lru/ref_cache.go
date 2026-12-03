package lru

import (
	"io"
	"sync"

	"github.com/maypok86/otter/v2"

	"github.com/eluv-io/common-go/util/jsonutil"
	"github.com/eluv-io/common-go/util/stringutil"
	"github.com/eluv-io/common-go/util/traceutil"
	"github.com/eluv-io/errors-go"
	"github.com/eluv-io/log-go"
)

// NewRefCache creates a new untyped RefCache with the given max size and optional callback.
func NewRefCache(
	maxSize int,
	callback Callback) *RefCache {

	return NewTypedRefCache[string, io.Closer](maxSize, callback)
}

// NewTypedRefCache creates a new TypedRefCache with the given max size and optional callback.
func NewTypedRefCache[K comparable, V io.Closer](
	maxSize int,
	callback Callback) *TypedRefCache[K, V] {

	if callback == nil {
		callback = NoopCallback{}
	}

	c := &TypedRefCache[K, V]{
		callback: callback,
		active:   make(map[K]*entry[V]),
		metrics:  MakeMetrics(),
	}
	if maxSize > 0 {
		c.lru = newSimpleLRU[K, *entry[V]](maxSize, c.closeEntry)
	}
	c.metrics.Config.MaxItems = maxSize
	return c
}

// minExpectedCount and maxExpectedCount bound the number of resources a weighted cache allocates for up front. Otter
// panics if it cannot allocate them.
const (
	minExpectedCount = 1024
	maxExpectedCount = 1 << 20
)

// NewWeightedRefCache creates a TypedRefCache whose idle resources are bounded by their total weight instead of their
// number. The weigh function returns the weight of a resource in the unit of maxWeight, e.g. its approximate size in
// bytes. A resource weighs at most math.MaxUint32, so a caller with heavier resources weighs them in a coarser unit. A
// weight of 0 counts as 1.
//
// A resource is weighed when its last reference is released, and again with Reweigh. A resource in use is also weighed
// when it is used again while the cache does not hold it, so that the cache counts these uses. The weight of a resource
// in use counts toward maxWeight while the cache holds it.
//
// The idle resources are kept in a W-TinyLFU cache (github.com/maypok86/otter), which admits a released resource only
// if it is used more frequently than the resources it would displace. A scan over many resources that are used once
// therefore does not evict the frequently used ones. A resource heavier than maxWeight is closed when it is released.
//
// The expectedCount is the number of resources the cache is expected to hold, from 1024 to 1048576. The cache counts
// how often each resource is used, to decide which resources to keep. It allocates these counts for expectedCount
// resources. Each time the number of resources doubles beyond that, the counts are reallocated and start over.
//
// Evictions happen during the call that causes them, and the evicted resources are closed before it returns. The weigh
// function is called holding the cache's lock, also on a resource that other goroutines use. It must be safe for that
// and must not call the cache. A slow one delays all callers of the cache.
func NewWeightedRefCache[K comparable, V io.Closer](
	maxWeight uint64,
	expectedCount int,
	weigh func(V) uint32,
	callback Callback) (*TypedRefCache[K, V], error) {

	e := errors.Template("NewWeightedRefCache", errors.K.Invalid)
	if maxWeight == 0 {
		return nil, e("reason", "max weight is 0")
	}
	if weigh == nil {
		return nil, e("reason", "weigh function is nil")
	}
	if callback == nil {
		callback = NoopCallback{}
	}

	c := &TypedRefCache[K, V]{
		callback:  callback,
		active:    make(map[K]*entry[V]),
		metrics:   MakeMetrics(),
		evictions: &evictionQueue[K, V]{},
	}
	c.maxWeight = maxWeight
	// a weight of 0 would exempt the entry from eviction
	c.weigh = func(res V) uint32 { return max(1, weigh(res)) }
	var err error
	c.weighted, err = otter.New(&otter.Options[K, *entry[V]]{
		MaximumWeight:    maxWeight,
		InitialCapacity:  min(max(expectedCount, minExpectedCount), maxExpectedCount),
		Weigher:          func(_ K, ent *entry[V]) uint32 { return ent.weight },
		OnAtomicDeletion: c.evictions.onDeletion,
		// All calls to otter hold c.mutex, so its maintenance runs right away rather than on goroutines of its own.
		Executor: func(fn func()) { fn() },
	})
	if err != nil {
		return nil, e(err)
	}
	c.metrics.Config.MaxWeight = maxWeight
	return c, nil
}

// Constructor is a function to create values.
type Constructor[V io.Closer] func() (V, error)

type Callback interface {
	OnOpen()    // called when a new resource is created (and added to the cache)
	OnClose()   // called when a resource is closed (evicted from the cache)
	OnGet()     // called when a resource is retrieved from the cache (also called on creation of resource)
	OnRelease() // called when a resource is release
}

// RefCache is an untyped version of TypedRefCache.
type RefCache = TypedRefCache[string, io.Closer]

// TypedRefCache implements a two-tier cache for shared resources that implement an
// explicit open/close semantic.
//
// A client opens (or creates) a resource with a call to GetOrCreate(). The
// client then uses the resource for a period of time and finally releases it
// with a call to Release(). Multiple clients (running on different goroutines)
// may request and use the same resource concurrently. As long as the resource
// is actively used by at least one client, it remains in the first tier of the
// cache, implemented with a map ("active").
//
// When the resource is released by the last client, it is moved into the second
// tier: an LRU cache of limited size. If it is requested again, it is moved
// back to tier 1.
//
// The resource is only closed once it gets evicted from the LRU cache (i.e. due
// to size restrictions).
//
// A cache created with NewWeightedRefCache keeps the second tier in a W-TinyLFU
// cache bounded by the weight of its resources instead.
//
// Resources are created through a constructor function passed to GetOrCreate()
// and closed with a call to their Close() function (resources must implement
// the io.Closer interface).
type TypedRefCache[K comparable, V io.Closer] struct {
	active    map[K]*entry[V]            // all active entries
	lru       *simpleLRU[K, *entry[V]]   // the LRU cache for inactive entries
	weighted  *otter.Cache[K, *entry[V]] // the cache for inactive entries of a weighted cache, instead of lru
	weigh     func(V) uint32             // the weigher of a weighted cache
	maxWeight uint64                     // the maximum weight of a weighted cache
	mutex     sync.Mutex                 // mutex for access to active map
	callback  Callback
	metrics   Metrics
	evictions *evictionQueue[K, V] // the entries evicted from weighted, to be closed
}

type entry[V io.Closer] struct {
	mutex    sync.Mutex
	resource V
	refCount int
	error    error  // a creation error
	created  bool   // true once the resource is created, guarded by the cache's mutex
	closed   bool   // true once the resource is closed, guarded by the cache's mutex
	weight   uint32 // the weight in a weighted cache, set before adding it, guarded by the cache's mutex
}

// evicted is an entry evicted from the weighted cache.
type evicted[K comparable, V io.Closer] struct {
	key K
	ent *entry[V]
}

// evictionQueue collects the entries evicted from the weighted cache. Otter reports an eviction from its maintenance,
// in the middle of a call to the cache. The entry is closed once that call is done with otter.
//
// The queue is guarded by the cache's mutex. Otter runs its maintenance on the calling goroutine, and every call to
// otter holds the cache's mutex.
type evictionQueue[K comparable, V io.Closer] struct {
	evicted []evicted[K, V]
}

// onDeletion is called by the weighted cache when it deletes an entry. It collects the entries evicted for their
// weight.
func (q *evictionQueue[K, V]) onDeletion(e otter.DeletionEvent[K, *entry[V]]) {
	if !e.WasEvicted() {
		// an invalidation by Purge, or a replacement by Release or Reweigh
		return
	}
	q.evicted = append(q.evicted, evicted[K, V]{key: e.Key, ent: e.Value})
}

func (e *entry[V]) validate() (resource V, err error) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	return e.resource, e.error
}

func (c *TypedRefCache[K, V]) WithName(name string) {
	c.metrics.Name = name
}

func (c *TypedRefCache[K, V]) GetOrCreate(key K, constructor Constructor[V]) (V, error) {
	var err error

	span := traceutil.StartSpan("lru.TypedRefCache.GetOrCreate")
	defer span.End()
	if span.IsRecording() {
		orgConstructor := constructor
		constructor = func() (V, error) {
			span := traceutil.StartSpan("constructor")
			defer span.End()
			return orgConstructor()
		}
		if c != nil {
			span.Attribute("cache", c.metrics.Name)
			span.Attribute("key", stringutil.ToString(key))
		}
	}

	ent, exists := c.getOrAddEntry(key)

	if exists {
		// the entry could still be created by another goroutine - since
		// validate() locks the mutex, this waits until the creation has
		// finished. If there is an error in the (concurrent) creation, we
		// return that error as well.
		res, err := ent.validate()
		c.mutex.Lock()
		if err != nil {
			c.metrics.Error()
		} else {
			c.metrics.Hit()
			c.callback.OnGet()
		}
		c.mutex.Unlock()
		return res, err
	}

	// the wrapper entry now exists, but not the resource... create it
	// we still have the lock on the entry
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = errors.E("TypedRefCache entry constructor", errors.K.Internal, "panic", r)
			}
		}()
		ent.resource, err = constructor()
	}()

	if err != nil {
		// mark the entry as failed
		ent.error = err
		ent.mutex.Unlock()

		// and remove it again from the active map, unless a Purge removed it and another call added a new entry
		c.mutex.Lock()
		if c.active[key] == ent {
			delete(c.active, key)
		}
		c.metrics.Error()
		c.mutex.Unlock()

		var zero V
		return zero, err
	}

	ent.mutex.Unlock()

	if c.weighted != nil {
		c.mutex.Lock()
		ent.created = true
		c.mutex.Unlock()
	}

	c.callback.OnOpen()
	c.callback.OnGet()
	return ent.resource, nil
}

// getOrAddEntry returns the entry of the given key and takes a reference on it. It returns false if the entry does not
// exist. It then adds a new entry, locked until its resource is created.
func (c *TypedRefCache[K, V]) getOrAddEntry(key K) (ent *entry[V], exists bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	// a lookup in the weighted cache may run its maintenance. The entry is active by now and stays open.
	defer c.closeEvicted()

	// first check whether it's an active resource
	ent, exists = c.active[key]
	if exists {
		ent.refCount++
		c.countActiveUse(key, ent)
		return ent, true
	}

	if c.lru != nil {
		ent, exists = c.lru.Get(key)
	} else if c.weighted != nil {
		// The entry stays in the weighted cache while active, like in the LRU. Otter removes an evicted entry from its
		// map before it is closed, so a closed entry is not expected here.
		ent, exists = c.weighted.GetIfPresent(key)
		exists = exists && !ent.closed
	}
	if exists {
		// it's a cached resource in the LRU
		ent.refCount = 1
		// add it back to the active map
		c.active[key] = ent
		return ent, true
	}

	// it doesn't exist - create the wrapper entry, lock it and add it to the active map. The actual resource is created
	// by the caller.
	ent = &entry[V]{refCount: 1}
	ent.mutex.Lock()
	c.active[key] = ent
	c.metrics.Add()
	c.metrics.Miss()
	return ent, false
}

// countActiveUse counts a use of an active entry in the weighted cache, so that a resource that is always in use is not
// evicted on its release for lack of uses. Otter counts the uses of an entry it holds, and the addition of an entry.
// An active entry it does not hold, because it was evicted or not released yet, is therefore added. Must be called
// holding c.mutex.
func (c *TypedRefCache[K, V]) countActiveUse(key K, ent *entry[V]) {
	if c.weighted == nil {
		return
	}
	if _, found := c.weighted.GetIfPresent(key); found || !ent.created {
		// an entry under construction has no resource to weigh yet, and its uses until then are not counted
		return
	}
	weight := c.weigh(ent.resource)
	if uint64(weight) > c.maxWeight {
		// otter would evict it right away
		return
	}
	ent.weight = weight
	c.weighted.Set(key, ent)
}

// Release releases the given resource. Returns true if an eviction from the
// cache occurred (usually another entry than the one being released...). A
// weighted cache always returns false.
func (c *TypedRefCache[K, V]) Release(key K) (evicted bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	defer c.closeEvicted()

	ent, found := c.active[key]
	if !found {
		// a cache usage error
		log.Warn("TypedRefCache: release called for unknown resource!",
			"key", key,
			"stack", errors.E("RefCache.Release"))
		return
	}

	_, err := ent.validate()
	if err != nil {
		// the entry is in the process of being created... that's similar to the
		// error above
		log.Warn("TypedRefCache: release called for resource under construction!",
			"key", key,
			"stack", errors.E("RefCache.Release"))
		return
	}

	c.callback.OnRelease()
	ent.refCount--
	if ent.refCount > 0 {
		// still in use
		return
	}

	if ent.refCount < 0 {
		// that should never happen and would indicate a bug in the cache implementation
		log.Error("TypedRefCache: reference count negative!",
			"key", key,
			"ref_count", ent.refCount,
			"stack", errors.E("RefCache.Release"))
		ent.refCount = 0
	}

	// remove from the active map
	// the resource is closed on LRU cache eviction only!
	delete(c.active, key)

	if c.lru != nil {
		evicted = c.lru.Add(key, ent)
	} else if c.weighted != nil {
		// An entry stays in the weighted cache while active. It is added only if the cache does not hold it, or set
		// again if its weight changed. Each use in GetOrCreate already counted, so a resource used once counts once.
		weight := c.weigh(ent.resource)
		if e, found := c.weighted.GetEntryQuietly(key); !found || e.Value != ent || weight != ent.weight {
			ent.weight = weight
			c.weighted.Set(key, ent)
		}
	} else {
		c.closeEntry(key, ent)
	}

	return evicted
}

// Reweigh weighs the resource of the given key again, if the key is cached and not in use. Use it when the weight of
// a resource changed after its release, which may evict other resources. A resource in use is weighed again on its
// release. Reweigh does nothing in a cache that is not weighted.
//
// A change of weight counts as a use of the resource, like a hit. A resource reweighed often is therefore less likely
// to be evicted.
func (c *TypedRefCache[K, V]) Reweigh(key K) {
	if c.weighted == nil {
		return
	}
	c.mutex.Lock()
	defer c.mutex.Unlock()
	defer c.closeEvicted()

	if _, active := c.active[key]; active {
		return
	}
	e, found := c.weighted.GetEntryQuietly(key)
	if !found {
		return
	}
	if weight := c.weigh(e.Value.resource); weight != e.Value.weight {
		e.Value.weight = weight
		c.weighted.Set(key, e.Value)
	}
}

func (c *TypedRefCache[K, V]) Purge() {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	for key, ent := range c.active {
		delete(c.active, key)
		c.closeEntry(key, ent)
	}
	if c.lru != nil {
		c.lru.Purge()
	}
	if c.weighted != nil {
		var idle []evicted[K, V]
		for key, ent := range c.weighted.All() {
			idle = append(idle, evicted[K, V]{key: key, ent: ent})
		}
		c.weighted.InvalidateAll()
		for _, ev := range idle {
			c.closeEntry(ev.key, ev.ent)
		}
		c.closeEvicted()
	}
}

// Metrics returns a copy of the cache's runtime properties.
func (c *TypedRefCache[K, V]) Metrics() Metrics {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if c.weighted != nil {
		// WeightedSize may run otter's maintenance, which may evict entries
		weight := c.weighted.WeightedSize()
		c.closeEvicted()
		c.metrics.Weight.Store(int64(weight))
	}
	return c.metrics.Copy()
}

// CollectMetrics returns a copy of the cache's runtime properties.
func (c *TypedRefCache[K, V]) CollectMetrics() jsonutil.GenericMarshaler {
	m := c.Metrics()
	return &m
}

func (c *TypedRefCache[K, V]) closeEntry(key K, ent *entry[V]) {
	// close entry is always called holding c.mutex!
	if ent.closed {
		return
	}
	res, err := ent.validate()
	if err != nil {
		log.Warn("TypedRefCache: closeEntry called for invalid resource!", "key", key)
		return
	}
	// the resource is only removed from the cache if it's gone from the lru AND the active map. A different entry
	// under the same key was created after this one was evicted, and does not keep this one open.
	if active, found := c.active[key]; found && active == ent {
		return
	}
	if c.weighted != nil {
		// an entry evicted while active is added again on its release, and must not be closed then
		if e, found := c.weighted.GetEntryQuietly(key); found && e.Value == ent {
			return
		}
	}
	ent.closed = true
	_ = res.Close()
	c.metrics.Remove()
	c.callback.OnClose()
}

// closeEvicted closes the entries evicted from the weighted cache. Must be called holding c.mutex.
func (c *TypedRefCache[K, V]) closeEvicted() {
	if c.weighted == nil {
		return
	}
	// closeEntry does not run otter's maintenance, which therefore adds no entries to the slice while it is closed
	queue := c.evictions.evicted
	for i, ev := range queue {
		c.closeEntry(ev.key, ev.ent)
		// the slice is reused and must not keep the closed entries
		queue[i] = evicted[K, V]{}
	}
	c.evictions.evicted = queue[:0]
}

// ---------------------------------------------------------------------------------------------------------------------

type NoopCallback struct{}

func (q NoopCallback) OnOpen()    {}
func (q NoopCallback) OnClose()   {}
func (q NoopCallback) OnGet()     {}
func (q NoopCallback) OnRelease() {}
