package nntpDirectSearch

import (
	"sync/atomic"
	"testing"
	"time"
)

func checkBrackets(t *testing.T, f *fakeNNTP, targets []time.Time, res []FastBoundary) {
	t.Helper()
	for i, b := range res {
		// article n is posted at fakeEpoch + n s (every 7th one with a wrong clock)
		want := uint(targets[i].Sub(fakeEpoch) / time.Second)
		if b.Low > want || b.High < want || b.High-b.Low > fastChunk+dateWindow {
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
