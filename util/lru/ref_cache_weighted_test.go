package lru

import (
	"fmt"
	"io"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/eluv-io/common-go/format/structured"
)

type weighedResource struct {
	key         string
	weight      atomic.Uint32
	constructed atomic.Int64
	closed      atomic.Int64
	cache       any // the cache holding the resource, if the resource references it
}

func newWeighedResource(key string, weight uint32) *weighedResource {
	r := &weighedResource{key: key}
	r.weight.Store(weight)
	return r
}

func (r *weighedResource) constructor() (*weighedResource, error) {
	r.constructed.Add(1)
	return r, nil
}

func (r *weighedResource) Close() error {
	r.closed.Add(1)
	return nil
}

func weigh(r *weighedResource) uint32 { return r.weight.Load() }

func newTestWeightedCache(t *testing.T, maxWeight uint64) *TypedRefCache[string, *weighedResource] {
	c, err := NewWeightedRefCache[string, *weighedResource](maxWeight, 0, weigh, nil)
	require.NoError(t, err)
	return c
}

func get(t *testing.T, c *TypedRefCache[string, *weighedResource], r *weighedResource) {
	got, err := c.GetOrCreate(r.key, r.constructor)
	require.NoError(t, err)
	require.Same(t, r, got)
}

// settle runs otter's pending maintenance, which applies the buffered hits, and closes the evicted entries.
func (c *TypedRefCache[K, V]) settle() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.weighted.CleanUp()
	c.closeEvicted()
}

func TestNewWeightedRefCacheInvalid(t *testing.T) {
	_, err := NewWeightedRefCache[string, *weighedResource](0, 0, weigh, nil)
	require.Error(t, err)
	_, err = NewWeightedRefCache[string, *weighedResource](100, 0, nil, nil)
	require.Error(t, err)
}

// TestWeightedRefCacheCollected verifies that a weighted cache is garbage collected once it is no longer referenced,
// also if its resources reference it. Before v2.4.0, otter kept a cache forever if a cached value referenced the cache.
func TestWeightedRefCacheCollected(t *testing.T) {
	var collected atomic.Bool
	func() {
		c := newTestWeightedCache(t, 100)
		r := newWeighedResource("r", 10)
		r.cache = c
		get(t, c, r)
		c.Release(r.key)
		runtime.AddCleanup(c, func(collected *atomic.Bool) { collected.Store(true) }, &collected)
	}()
	require.Eventually(t, func() bool {
		runtime.GC()
		return collected.Load()
	}, 5*time.Second, 10*time.Millisecond)
}

func TestWeightedRefCacheHits(t *testing.T) {
	c := newTestWeightedCache(t, 100)
	rs := make([]*weighedResource, 5)
	for i := range rs {
		rs[i] = newWeighedResource(fmt.Sprint("r", i), 10)
		get(t, c, rs[i])
		c.Release(rs[i].key)
	}
	for _, r := range rs {
		get(t, c, r)
		c.Release(r.key)
	}
	c.settle()
	for _, r := range rs {
		require.EqualValues(t, 1, r.constructed.Load())
		require.EqualValues(t, 0, r.closed.Load())
	}

	m := c.Metrics()
	require.EqualValues(t, 5, m.Hits.Load())
	require.EqualValues(t, 5, m.Misses.Load())
	require.EqualValues(t, 50, m.Weight.Load())

	generic := structured.Wrap(c.CollectMetrics().MarshalGeneric())
	require.Equal(t, 100, generic.At("config/max_weight").Int())
	require.Equal(t, 50, generic.At("weight").Int())
}

func TestWeightedRefCacheEvictsByWeight(t *testing.T) {
	c := newTestWeightedCache(t, 100)
	rs := make([]*weighedResource, 30)
	for i := range rs {
		rs[i] = newWeighedResource(fmt.Sprint("r", i), 10)
		get(t, c, rs[i])
		c.Release(rs[i].key)
	}
	c.settle()

	m := c.Metrics()
	require.LessOrEqual(t, m.Weight.Load(), int64(100))
	closed := 0
	for _, r := range rs {
		require.LessOrEqual(t, r.closed.Load(), int64(1))
		closed += int(r.closed.Load())
	}
	require.Equal(t, len(rs)-int(m.Weight.Load()/10), closed)
	require.EqualValues(t, closed, m.Removed.Load())

	c.Purge()
	for _, r := range rs {
		require.EqualValues(t, 1, r.closed.Load())
	}
}

func TestWeightedRefCacheOversize(t *testing.T) {
	c := newTestWeightedCache(t, 100)
	r := newWeighedResource("big", 101)
	get(t, c, r)
	require.EqualValues(t, 0, r.closed.Load())
	c.Release(r.key)
	require.EqualValues(t, 1, r.closed.Load())
}

func TestWeightedRefCacheActiveNotClosed(t *testing.T) {
	c := newTestWeightedCache(t, 100)
	a := newWeighedResource("a", 50)
	get(t, c, a)
	c.Release(a.key)
	// a is active again and stays in the weighted cache while active
	get(t, c, a)

	// enough weight to evict a, used often enough to be admitted
	others := make([]*weighedResource, 20)
	for i := range others {
		others[i] = newWeighedResource(fmt.Sprint("o", i), 30)
		for j := 0; j < 5; j++ {
			get(t, c, others[i])
			c.Release(others[i].key)
		}
	}
	c.settle()
	require.EqualValues(t, 0, a.closed.Load(), "active resource closed")

	c.Release(a.key)
	c.settle()
	c.Purge()
	require.EqualValues(t, 1, a.closed.Load())
	require.EqualValues(t, 1, a.constructed.Load())
	for _, r := range others {
		require.EqualValues(t, r.constructed.Load(), r.closed.Load())
	}
}

func TestWeightedRefCacheReweigh(t *testing.T) {
	c := newTestWeightedCache(t, 100)
	r := newWeighedResource("r", 10)
	get(t, c, r)
	c.Release(r.key)
	c.settle()
	require.EqualValues(t, 10, c.Metrics().Weight.Load())

	r.weight.Store(40)
	c.Reweigh(r.key)
	c.settle()
	require.EqualValues(t, 40, c.Metrics().Weight.Load())
	require.EqualValues(t, 0, r.closed.Load())

	// a resource in use is weighed again on its release
	get(t, c, r)
	r.weight.Store(60)
	c.Reweigh(r.key)
	require.EqualValues(t, 40, c.Metrics().Weight.Load())
	c.Release(r.key)
	require.EqualValues(t, 60, c.Metrics().Weight.Load())

	r.weight.Store(200)
	c.Reweigh(r.key)
	require.EqualValues(t, 1, r.closed.Load())
	require.EqualValues(t, 0, c.Metrics().Weight.Load())

	// unknown keys are ignored
	c.Reweigh("unknown")
}

// TestWeightedRefCacheScanResistance verifies that scans over many resources used once don't evict the resources that
// are used frequently. Between two uses of the hot resources, the scan uses more resources than fit into the cache, so
// a plain LRU loses all hot resources. The hot resources fill less than half of the cache, where otter does not count
// uses unless its sketch is sized up front.
func TestWeightedRefCacheScanResistance(t *testing.T) {
	keptHot := func(c *TypedRefCache[string, *weighedResource], settle func()) int {
		use := func(r *weighedResource) {
			get(t, c, r)
			c.Release(r.key)
		}
		hot := make([]*weighedResource, 10)
		for i := range hot {
			hot[i] = newWeighedResource(fmt.Sprint("hot", i), 3)
		}
		for round := 0; round < 20; round++ {
			for _, r := range hot {
				use(r)
			}
			settle()
		}

		minKept := len(hot)
		for round := 0; round < 3; round++ {
			for i := 0; i < 150; i++ {
				use(newWeighedResource(fmt.Sprint("scan", round, "-", i), 1))
			}
			settle()

			// a hot resource is still cached if using it again doesn't construct it again
			kept := 0
			for _, r := range hot {
				constructed := r.constructed.Load()
				use(r)
				if r.constructed.Load() == constructed {
					kept++
				}
			}
			settle()
			minKept = min(minKept, kept)
		}
		return minKept
	}

	weighted := newTestWeightedCache(t, 100)
	require.GreaterOrEqual(t, keptHot(weighted, weighted.settle), 9, "hot resources evicted by the scan")

	plain := NewTypedRefCache[string, *weighedResource](100, nil)
	require.Equal(t, 0, keptHot(plain, func() {}))
}

// TestWeightedRefCacheCountsActiveUses verifies that the uses of a resource that is always in use count, so that scans
// don't evict it once it is released. The resource is in use from its creation, and the cache does not hold it until
// its second use.
func TestWeightedRefCacheCountsActiveUses(t *testing.T) {
	c := newTestWeightedCache(t, 100)
	use := func(r *weighedResource) {
		get(t, c, r)
		c.Release(r.key)
	}
	hot := newWeighedResource("hot", 10)
	get(t, c, hot)
	for round := 0; round < 5; round++ {
		// further uses while the resource is in use
		for i := 0; i < 20; i++ {
			use(hot)
		}
		for i := 0; i < 5000; i++ {
			use(newWeighedResource(fmt.Sprint("scan", round, "-", i), 1))
		}
		c.settle()
	}
	c.Release(hot.key)
	c.settle()
	for i := 0; i < 500; i++ {
		use(newWeighedResource(fmt.Sprint("final", i), 1))
	}
	c.settle()
	require.EqualValues(t, 0, hot.closed.Load(), "resource in use evicted on its release")
	require.EqualValues(t, 1, hot.constructed.Load())
}

// TestWeightedRefCacheCountsUsesAfterEviction verifies that the uses of a resource in use count also after the cache
// evicted it, so that scans don't evict it once it is released.
func TestWeightedRefCacheCountsUsesAfterEviction(t *testing.T) {
	c := newTestWeightedCache(t, 100)
	use := func(r *weighedResource) {
		get(t, c, r)
		c.Release(r.key)
	}
	hot := newWeighedResource("hot", 10)
	get(t, c, hot)
	use(hot)

	// resources used more often than hot so far evict it
	warm := make([]*weighedResource, 20)
	for i := range warm {
		warm[i] = newWeighedResource(fmt.Sprint("warm", i), 10)
		for j := 0; j < 5; j++ {
			use(warm[i])
		}
	}
	c.settle()
	_, held := c.weighted.GetEntryQuietly(hot.key)
	require.False(t, held, "resource in use not evicted")

	for round := 0; round < 3; round++ {
		for i := 0; i < 20; i++ {
			use(hot)
		}
		for i := 0; i < 300; i++ {
			use(newWeighedResource(fmt.Sprint("scan", round, "-", i), 1))
		}
		c.settle()
	}
	c.Release(hot.key)
	c.settle()
	for i := 0; i < 300; i++ {
		use(newWeighedResource(fmt.Sprint("final", i), 1))
	}
	c.settle()
	require.EqualValues(t, 0, hot.closed.Load(), "resource in use evicted on its release")
	require.EqualValues(t, 1, hot.constructed.Load())
}

func TestWeightedRefCacheConcurrent(t *testing.T) {
	c, err := NewWeightedRefCache[string, *weighedResource](200, 0, weigh, nil)
	require.NoError(t, err)

	const keys = 100
	var mutex sync.Mutex
	created := map[*weighedResource]bool{}
	wg := sync.WaitGroup{}
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rnd := rand.New(rand.NewSource(seed))
			for i := 0; i < 2000; i++ {
				key := fmt.Sprint("k", rnd.Intn(keys))
				res, err := c.GetOrCreate(key, func() (*weighedResource, error) {
					r := newWeighedResource(key, uint32(1+rnd.Intn(20)))
					mutex.Lock()
					created[r] = true
					mutex.Unlock()
					return r, nil
				})
				require.NoError(t, err)
				require.EqualValues(t, 0, res.closed.Load(), "closed resource returned")
				if rnd.Intn(4) == 0 {
					res.weight.Store(uint32(1 + rnd.Intn(40)))
					c.Reweigh(key)
				}
				c.Release(key)
			}
		}(int64(g))
	}
	wg.Wait()

	c.Purge()
	m := c.Metrics()
	require.EqualValues(t, len(created), m.Added.Load())
	require.EqualValues(t, len(created), m.Removed.Load())
	for r := range created {
		require.EqualValues(t, 1, r.closed.Load(), "resource %s", r.key)
	}
}

// BenchmarkRefCacheHit measures a hit on an idle resource and its release, in a plain and in a weighted cache.
func BenchmarkRefCacheHit(b *testing.B) {
	weighted, err := NewWeightedRefCache[string, *weighedResource](1000, 0, weigh, nil)
	require.NoError(b, err)
	caches := map[string]*TypedRefCache[string, *weighedResource]{
		"plain":    NewTypedRefCache[string, *weighedResource](1000, nil),
		"weighted": weighted,
	}
	for name, c := range caches {
		b.Run(name, func(b *testing.B) {
			keys := make([]string, 100)
			for i := range keys {
				r := newWeighedResource(fmt.Sprint("r", i), 1)
				keys[i] = r.key
				_, err := c.GetOrCreate(r.key, r.constructor)
				require.NoError(b, err)
				c.Release(r.key)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				key := keys[i%len(keys)]
				_, err := c.GetOrCreate(key, nil)
				if err != nil {
					b.Fatal(err)
				}
				c.Release(key)
			}
		})
	}
}

var _ io.Closer = (*weighedResource)(nil)
