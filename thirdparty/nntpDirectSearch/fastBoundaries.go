package nntpDirectSearch

// FastBoundaries: dates to article numbers in a few parallel rounds, as an alternative to
// BoundariesScanner. Every probe reads the Date header of 5 articles (XHDR, compressed
// where supported) and takes the median, because single posters have wrong clocks.
//
// Round 1 probes both ends of the group and galloping distances from the newest article
// (1k, 4k, 16k, ... back), which brackets every date without knowing the posting rate.
// Later rounds probe each open bracket at the position the date is expected at (linear
// interpolation) and in its middle, plus evenly spread points while connections are free.
// A probe without an answer after 1.5 s gets a second copy on another connection: a probe
// into a range the server has not cached can take seconds, and a round waits for its
// slowest probe.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Tensai75/nntp"
)

// FastBoundary: the known articles around one target date.
type FastBoundary struct {
	Target    time.Time
	Low, High uint      // Low is posted before (or at) Target, High after it
	LowDate   time.Time // dates of Low and High (medians)
	HighDate  time.Time
}

// ErrNoDates: no article date could be read.
var ErrNoDates = errors.New("no article dates found")

var probeHedge = 1500 * time.Millisecond // variable only so that tests can change it

const (
	dateWindow = 5  // articles per date probe (median)
	dateRounds = 30 // rounds at most
)

// FastBoundaries finds, for every target, the last article posted before it and the first
// posted after it in the current group. A bracket counts as found when it spans at most one
// scan chunk or tolerance.
func (ds *DirectSearch) FastBoundaries(targets []time.Time, tolerance time.Duration) ([]FastBoundary, error) {
	if ds.group == "" {
		return nil, ErrNoGroupSelected
	}
	first, last := ds.groupFirstArticle, ds.groupLastArticle
	known := map[uint]time.Time{}
	probe := func(arts []uint) {
		dates := ds.probeDates(ds.ctx, arts)
		for a, d := range dates {
			known[a] = d
		}
	}
	// round 1: the ends and galloping from the newest article
	arts := []uint{first, last - min(last-first, dateWindow-1)}
	for d := uint(1000); d < last-first; d *= 4 {
		arts = append(arts, last-d)
	}
	probe(arts)
	if len(known) == 0 {
		return nil, ErrNoDates
	}
	conns := int(ds.config.Connections)
	for round := 2; round <= dateRounds; round++ {
		if ds.ctx.Err() != nil {
			return nil, ds.ctx.Err()
		}
		// open brackets, each with its target (targets in one bracket share it)
		var opens []FastBoundary
		seen := map[[2]uint]bool{}
		for _, t := range targets {
			b := bracket(known, t, first, last)
			if b.High-b.Low > fastChunk && b.HighDate.Sub(b.LowDate) > tolerance && !seen[[2]uint{b.Low, b.High}] {
				seen[[2]uint{b.Low, b.High}] = true
				opens = append(opens, b)
			}
		}
		if len(opens) == 0 {
			break
		}
		per := max(2, conns/len(opens)) // probes per bracket
		next := map[uint]struct{}{}
		for _, b := range opens {
			// the expected position, then evenly spread points (the middle among them)
			if b.HighDate.After(b.LowDate) {
				f := float64(b.Target.Sub(b.LowDate)) / float64(b.HighDate.Sub(b.LowDate))
				next[b.Low+uint(f*float64(b.High-b.Low))] = struct{}{}
			}
			for k := 1; k < per; k++ {
				next[b.Low+uint(uint64(b.High-b.Low)*uint64(k)/uint64(per))] = struct{}{}
			}
		}
		arts = arts[:0]
		for a := range next {
			if _, ok := known[a]; !ok && a >= first && a <= last {
				arts = append(arts, a)
			}
		}
		if len(arts) == 0 {
			break
		}
		probe(arts)
		ds.log(fmt.Sprintf("Date lookup round %d: %d probes, %d open brackets", round, len(arts), len(opens)))
	}
	out := make([]FastBoundary, len(targets))
	for i, t := range targets {
		out[i] = bracket(known, t, first, last)
	}
	return out, nil
}

// bracket returns the known articles around t (the group ends if t is outside).
func bracket(known map[uint]time.Time, t time.Time, first, last uint) FastBoundary {
	arts := make([]uint, 0, len(known))
	for a := range known {
		arts = append(arts, a)
	}
	sort.Slice(arts, func(i, j int) bool { return arts[i] < arts[j] })
	b := FastBoundary{Target: t, Low: first, High: last}
	for _, a := range arts {
		if !known[a].After(t) {
			b.Low, b.LowDate = a, known[a]
		}
	}
	for _, a := range arts {
		if a > b.Low && known[a].After(t) {
			b.High, b.HighDate = a, known[a]
			break
		}
	}
	if b.LowDate.IsZero() {
		b.LowDate = t // before the first known date: the window starts at the group's start
	}
	if b.HighDate.IsZero() {
		b.HighDate = t
	}
	return b
}

// probeDates reads the median date of dateWindow articles from each start article, in
// parallel; probes that fail are left out.
func (ds *DirectSearch) probeDates(ctx context.Context, arts []uint) map[uint]time.Time {
	var mu sync.Mutex
	var wg sync.WaitGroup
	out := map[uint]time.Time{}
	for _, a := range arts {
		wg.Go(func() {
			if d, err := ds.probeDateHedged(ctx, a); err == nil {
				mu.Lock()
				out[a] = d
				mu.Unlock()
			} else {
				ds.log(fmt.Sprintf("Date probe at %d failed: %v", a, err))
			}
		})
	}
	wg.Wait()
	return out
}

// probeDateHedged sends a second copy of a probe that has no answer after probeHedge and
// takes the first answer.
func (ds *DirectSearch) probeDateHedged(ctx context.Context, a uint) (time.Time, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // interrupts the slower copy
	type res struct {
		d   time.Time
		err error
	}
	ch := make(chan res, 2)
	run := func() {
		d, err := ds.probeDate(ctx, a)
		ch <- res{d, err}
	}
	go run()
	timer := time.NewTimer(probeHedge)
	defer timer.Stop()
	running, lastErr := 1, error(nil)
	for {
		select {
		case <-timer.C: // one extra copy
			running++
			go run()
		case r := <-ch:
			running--
			if r.err == nil {
				return r.d, nil
			}
			lastErr = r.err
			if running == 0 {
				return time.Time{}, lastErr
			}
		}
	}
}

// probeDate reads the Date of dateWindow articles from a and returns their median.
func (ds *DirectSearch) probeDate(ctx context.Context, a uint) (time.Time, error) {
	conn, err := ds.scanConn(ctx)
	if err != nil {
		return time.Time{}, err
	}
	conn.SetReadDeadline(time.Now().Add(fastStall))
	stop := closeOnCancel(ctx, conn)
	var dates []time.Time
	err = conn.HeaderLines("Date", int(a), int(a+dateWindow-1), func(_ int, v []byte) error {
		if d, err := nntp.ParseDate(string(v)); err == nil {
			dates = append(dates, d)
		}
		return nil
	})
	stop()
	if err != nil || ctx.Err() != nil {
		conn.SetDeadline(time.Now())
		conn.Close()
		ds.pool.Put(conn)
		if err == nil {
			err = ctx.Err()
		}
		return time.Time{}, err
	}
	conn.SetDeadline(time.Time{})
	ds.pool.Put(conn)
	if len(dates) == 0 {
		return time.Time{}, ErrNoDates
	}
	sort.Slice(dates, func(i, j int) bool { return dates[i].Before(dates[j]) })
	return dates[len(dates)/2], nil
}
