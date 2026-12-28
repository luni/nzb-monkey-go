package nntpDirectSearch

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func checkBrackets(t *testing.T, f *fakeNNTP, targets []time.Time, res []FastBoundary) {
	t.Helper()
	for i, b := range res {
		// article n is posted at fakeEpoch + n s (every 7th one with a wrong clock).
		// A skewed article next to the target genuinely carries an early date, so
		// the bracket may wobble a few articles past the exact position; only a
		// gross miss or an oversized bracket means the lookup is broken.
		const skewSlack = 20
		want := uint(targets[i].Sub(fakeEpoch) / time.Second)
		if b.Low > want+skewSlack || b.High+skewSlack < want || b.High-b.Low > fastChunk+dateWindow {
			t.Errorf("target %d (article %d): bracket %d-%d", i, want, b.Low, b.High)
		}
	}
}

func TestFastBoundaries(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	targets := []time.Time{fakeEpoch.Add(60000 * time.Second), fakeEpoch.Add(75000 * time.Second), fakeEpoch.Add(190000 * time.Second)}
	res, err := ds.FastBoundaries(targets, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	checkBrackets(t, f, targets, res)
	t.Logf("%d XHDR Date requests", f.xhdrCalls.Load())
}

// a probe that hangs gets a second copy: the lookup does not wait for it
func TestFastBoundariesSlowProbe(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	var slowed atomic.Int32
	f.dateDelay = func(a, b int) time.Duration {
		if a == 1 && slowed.Add(1) == 1 { // the first probe at the group start
			return 10 * time.Second
		}
		return 0
	}
	ds, done := newTestSearch(t, f)
	defer done()
	t0 := time.Now()
	targets := []time.Time{fakeEpoch.Add(60000 * time.Second)}
	res, err := ds.FastBoundaries(targets, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	checkBrackets(t, f, targets, res)
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("lookup took %s: it waited for the slow probe", d)
	}
}

// targets outside the group: the group ends
func TestFastBoundariesOutside(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	res, err := ds.FastBoundaries([]time.Time{fakeEpoch.Add(-time.Hour), fakeEpoch.Add(1000 * time.Hour)}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Low != 1 || res[1].High != uint(f.total) {
		t.Fatalf("got %+v", res)
	}
}

// memoryDateCache keeps one point per UTC day like the persistent cache.
type memoryDateCache struct {
	mu     sync.Mutex
	points map[int64]DatePoint
	adds   int
}

func newMemoryDateCache() *memoryDateCache {
	return &memoryDateCache{points: map[int64]DatePoint{}}
}

func (c *memoryDateCache) Points(string) []DatePoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]DatePoint, 0, len(c.points))
	for _, p := range c.points {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Article < out[j].Article })
	return out
}

func (c *memoryDateCache) Add(_ string, points []DatePoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range points {
		if p.Article > 0 && !p.Date.IsZero() {
			c.points[p.Date.Unix()/86400] = p
		}
	}
	c.adds++
}

func (c *memoryDateCache) set(points ...DatePoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.points = map[int64]DatePoint{}
	for _, p := range points {
		c.points[p.Date.Unix()/86400] = p
	}
}

func (c *memoryDateCache) addsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.adds
}

func checkedRange(requests [][2]int, article int) bool {
	for _, r := range requests {
		if r[0] <= article && article <= r[1] && r[1]-r[0]+1 >= probeWindow {
			return true
		}
	}
	return false
}

func TestFastBoundariesCancellation(t *testing.T) {
	f := newFakeNNTP()
	f.dateDelay = func(a, b int) time.Duration { return 5 * time.Second }
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	ds, done := newTestSearchContext(t, f, ctx)
	defer done()
	_, err := ds.FastBoundaries([]time.Time{fakeEpoch.Add(75000 * time.Second)}, 30*time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline", err)
	}
}

// Cached points are provisional: a wrong cached date is checked with a
// multi-article probe before the bracket may use it.
func TestFastBoundariesVerifiesCachedPoints(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	cache := newMemoryDateCache()
	cache.set(
		DatePoint{Article: 50000, Date: fakeEpoch.Add(10000 * time.Second)},
		DatePoint{Article: 100000, Date: fakeEpoch.Add(140000 * time.Second)},
	)
	target := fakeEpoch.Add(75000 * time.Second)
	res, err := ds.FastBoundariesWithOptions([]time.Time{target}, FastDateOptions{Cache: cache, Tolerance: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	checkBrackets(t, f, []time.Time{target}, res)
	if !res[0].FromCache {
		t.Fatal("lookup did not report cached initial points")
	}
	requests := f.dateRanges()
	for _, article := range []int{50000, 100000} {
		if !checkedRange(requests, article) {
			t.Fatalf("cached article %d was not checked with a multi-article probe: %v", article, requests)
		}
	}
}

// A cached bracket covers the target: the lookup starts from the cache instead
// of galloping over the group, then verifies what it needs.
func TestFastBoundariesCacheReducesWork(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	target := fakeEpoch.Add(75000 * time.Second)

	f.resetDateRanges()
	cold, err := ds.FastBoundaries([]time.Time{target}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	coldRequests := len(f.dateRanges())
	checkBrackets(t, f, []time.Time{target}, cold)

	cache := newMemoryDateCache()
	cache.set(
		DatePoint{Article: 70000, Date: f.date(70000)},
		DatePoint{Article: 100000, Date: f.date(100000)},
	)
	f.resetDateRanges()
	cached, err := ds.FastBoundariesWithOptions([]time.Time{target}, FastDateOptions{Cache: cache, Tolerance: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	checkBrackets(t, f, []time.Time{target}, cached)
	if !cached[0].FromCache {
		t.Fatal("cached lookup did not use the cached bracket")
	}
	if got := len(f.dateRanges()); got >= coldRequests {
		t.Fatalf("cached lookup used %d date requests, cold used %d", got, coldRequests)
	}
}

// A missing/expired cached article is removed from the provisional map; the
// lookup continues from the remaining verified dates.
func TestFastBoundariesExpiredCachedPoint(t *testing.T) {
	f := newFakeNNTP()
	f.dateFunc = func(n int) (time.Time, bool) {
		if n >= 59990 && n <= 60010 {
			return time.Time{}, false
		}
		return f.date(n), true
	}
	ds, done := newTestSearch(t, f)
	defer done()
	cache := newMemoryDateCache()
	cache.set(
		DatePoint{Article: 60000, Date: f.date(60000)},
		DatePoint{Article: 100000, Date: f.date(100000)},
	)
	target := fakeEpoch.Add(75000 * time.Second)
	res, err := ds.FastBoundariesWithOptions([]time.Time{target}, FastDateOptions{Cache: cache, Tolerance: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	checkBrackets(t, f, []time.Time{target}, res)
}

// A range without article dates bounds the bracket but is not treated as a
// date. The lookup must still find the group edges around it.
func TestFastBoundariesNoDateGap(t *testing.T) {
	f := newFakeNNTP()
	f.dateFunc = func(n int) (time.Time, bool) {
		if n >= 70000 && n <= 80000 {
			return time.Time{}, false
		}
		return f.date(n), true
	}
	ds, done := newTestSearch(t, f)
	defer done()
	target := fakeEpoch.Add(75000 * time.Second)
	res, err := ds.FastBoundaries([]time.Time{target}, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := uint(target.Sub(fakeEpoch) / time.Second)
	if res[0].Low > want || res[0].High < want {
		t.Fatalf("no-date gap bracket %d-%d does not contain %d", res[0].Low, res[0].High, want)
	}
}

// A probe that finishes after the lookup result still contributes its date to
// the cache through the Late wait group.
func TestFastBoundariesLateProbeFeedsCache(t *testing.T) {
	var wg sync.WaitGroup
	cache := newMemoryDateCache()
	d := &fastDateSearch{
		o:        FastDateOptions{Cache: cache, Late: &wg},
		group:    "alt.binaries.test",
		flight:   map[int]fastFlying{},
		results:  make(chan fastDateResult), // no receiver: the answer is late
		finished: make(chan struct{}),
		fetch: func(ctx context.Context, a, b int, fn func(number int, value []byte) error) error {
			return fn(a, []byte(fakeEpoch.Add(time.Duration(a)*time.Second).Format(time.RFC1123Z)))
		},
	}
	d.launch(context.Background(), 12345, 12345, 12345, false)
	close(d.finished)
	wg.Wait()
	if got := cache.Points("alt.binaries.test"); len(got) != 1 || got[0].Article != 12345 {
		t.Fatalf("late cache points = %+v", got)
	}
}

// A cached point one article before the group end becomes the high end of a
// bracket. Its check reads fewer than probeWindow articles because the group
// end clips the range; it must still count as a check, or the lookup never
// terminates.
func TestFastBoundariesCheckNearGroupEnd(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	cache := newMemoryDateCache()
	cache.set(
		DatePoint{Article: 150000, Date: f.date(150000)},
		DatePoint{Article: 199999, Date: f.date(199999)},
	)
	target := f.date(199999).Add(-time.Second)

	type result struct {
		res []FastBoundary
		err error
	}
	finished := make(chan result, 1)
	go func() {
		res, err := ds.FastBoundariesWithOptions([]time.Time{target}, FastDateOptions{Cache: cache, Tolerance: 30 * time.Second})
		finished <- result{res, err}
	}()
	select {
	case r := <-finished:
		if r.err != nil {
			t.Fatal(r.err)
		}
		checkBrackets(t, f, []time.Time{target}, r.res)
		if !checkedRange(f.dateRanges(), 199999) {
			t.Fatalf("no check covered article 199999: %v", f.dateRanges())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("lookup did not terminate: the clipped check near the group end was re-launched forever")
	}
}

// Article dates with a deterministic jitter of +-20 minutes per article: local
// order is inverted everywhere. The lookup must still terminate with a bounded
// bracket roughly around the target article.
func TestFastBoundariesJittered(t *testing.T) {
	f := newFakeNNTP()
	f.dateFunc = func(n int) (time.Time, bool) {
		h := int64(uint32(n)*2654435761%2400) - 1200 // deterministic -1200..+1199 s
		return fakeEpoch.Add(time.Duration(n) * time.Second).Add(time.Duration(h) * time.Second), true
	}
	ds, done := newTestSearch(t, f)
	defer done()
	for _, targetSec := range []int{30000, 75000, 150000, 195000} {
		target := fakeEpoch.Add(time.Duration(targetSec) * time.Second)
		res, err := ds.FastBoundaries([]time.Time{target}, 30*time.Second)
		if err != nil {
			t.Fatalf("target %d: %v", targetSec, err)
		}
		b := res[0]
		if b.Low == 0 || b.High == 0 || b.Low > b.High {
			t.Fatalf("target %d: inverted bracket %d-%d", targetSec, b.Low, b.High)
		}
		const slack = 3000
		want := uint(targetSec)
		if b.Low > want+slack || b.High+slack < want {
			t.Fatalf("target %d: bracket %d-%d far from article %d", targetSec, b.Low, b.High, want)
		}
		if b.High-b.Low > fastChunk+dateWindow {
			t.Fatalf("target %d: oversized bracket %d-%d", targetSec, b.Low, b.High)
		}
	}
}

// An empty group (first > last) has no article dates: the lookup fails with
// ErrNoDates instead of returning no results, which callers index into.
func TestFastBoundariesEmptyGroup(t *testing.T) {
	ds := &DirectSearch{
		group:             "alt.binaries.empty",
		groupFirstArticle: 100,
		groupLastArticle:  99,
		ctx:               context.Background(),
	}
	_, err := ds.FastBoundaries([]time.Time{fakeEpoch}, time.Minute)
	if !errors.Is(err, ErrNoDates) {
		t.Fatalf("err = %v, want ErrNoDates", err)
	}
}
