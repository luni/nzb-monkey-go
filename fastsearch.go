package main

// The fast direct search (fast_scan = true): the search window of all groups is
// looked up in the background, the smallest sufficiently certain window is
// searched first, outward from the date in the link, and a complete post can
// end the search. If a post is incomplete, later groups are narrowed to its
// time span.

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nzbparser"
	progressbar "github.com/schollz/progressbar/v3"
)

// narrowMargin: the other groups of a crosspost are searched this far around the post
const narrowMargin = time.Hour

// Limits for using the file dates of a partial find to narrow later groups.
// Files spread over more than postSpanMax are usually reposts of individual
// files, not one upload; files far outside the NZBLNK date belong to another
// upload. Both cases previously narrowed later groups to the wrong articles.
const (
	postSpanMax   = 72 * time.Hour
	linkDateSlack = 7 * 24 * time.Hour
)

type fastPlan struct {
	group               string
	ds                  *nntpDirectSearch.DirectSearch
	first, center, last uint
	narrowed            bool
	err                 error
}

func (p *fastPlan) size() uint {
	if p.last < p.first { // inverted brackets from severely wrong article dates
		return 0
	}
	return p.last - p.first + 1
}

// interpolateCenter places the scan start between the bracket ends by their
// dates: the lookup stops up to a tolerance away from the target, so starting
// at Low would start up to that much early.
func interpolateCenter(b nntpDirectSearch.FastBoundary) uint {
	if b.LowDate.IsZero() || b.HighDate.IsZero() || !b.HighDate.After(b.LowDate) || b.High <= b.Low ||
		b.Target.Before(b.LowDate) || b.Target.After(b.HighDate) {
		return b.Low
	}
	f := float64(b.Target.Sub(b.LowDate)) / float64(b.HighDate.Sub(b.LowDate))
	return b.Low + uint(f*float64(b.High-b.Low))
}

type fastNarrowResult struct {
	first, last, center uint
	err                 error
}

// fastPlanner owns all background date lookups for one fast search. The same
// wait group tracks lookup goroutines and late probes, so cache writes cannot
// race shutdown.
type fastPlanner struct {
	ctx           context.Context
	cfg           nntpDirectSearch.DirectSearchConfig
	targets       []time.Time // start, end, center
	dateCache     *directsearchDateCache
	logForwarders *sync.WaitGroup
	plans         []*fastPlan
	ready         []chan struct{}
	order         []int
	cacheOrder    bool
	lower         map[string]int
	lowerMu       sync.Mutex
	changed       chan struct{}
	lookupCap     atomic.Int32
	wg            sync.WaitGroup
	narrowed      []chan fastNarrowResult
}

func newFastPlanner(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, targets []time.Time, dateCache *directsearchDateCache, logForwarders *sync.WaitGroup) *fastPlanner {
	p := &fastPlanner{
		ctx:           ctx,
		cfg:           cfg,
		targets:       targets,
		dateCache:     dateCache,
		logForwarders: logForwarders,
		lower:         map[string]int{},
		changed:       make(chan struct{}, 1),
	}
	for i, group := range args.Groups {
		p.plans = append(p.plans, &fastPlan{group: group})
		p.ready = append(p.ready, make(chan struct{}))
		p.order = append(p.order, i)
		p.narrowed = append(p.narrowed, nil)
	}
	if !conf.Directsearch.FirstGroupOnly && p.cachedOrder() {
		p.cacheOrder = true
	}
	return p
}

// cachedOrder estimates every group's window from the date cache and sorts the
// initial order by it. The estimate is used only for ordering; every group's
// scan bounds are still verified by its date lookup.
func (p *fastPlanner) cachedOrder() bool {
	if p.dateCache == nil || len(p.order) == 0 {
		return false
	}
	estimates := make(map[int]int, len(p.order))
	for _, i := range p.order {
		first, last, ok := p.dateCache.estimateWindow(args.Groups[i], p.targets[0], p.targets[1])
		if !ok {
			return false
		}
		estimates[i] = last - first + 1
	}
	sort.SliceStable(p.order, func(a, b int) bool { return estimates[p.order[a]] < estimates[p.order[b]] })
	if len(p.order) > 1 {
		for _, i := range p.order {
			Log.Info("Search order from the date cache: %s (~%s articles)", args.Groups[i], FormatNumberWithApostrophe(uint(estimates[i])))
		}
	}
	return true
}

// start begins the date lookup of every group at once.
func (p *fastPlanner) start() {
	for i, group := range args.Groups {
		p.startLookup(i, group)
	}
}

func (p *fastPlanner) startLookup(i int, group string) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer p.signal()
		defer close(p.ready[i])
		plan := p.plans[i]
		var err error
		plan.ds, err = nntpDirectSearch.New(pool, p.ctx)
		if err != nil {
			plan.err = err
			return
		}
		p.logForwarders.Go(func() { forwardDirectSearchLog(p.ctx, plan.ds) })
		if err = plan.ds.SetConfig(p.cfg); err != nil {
			plan.err = err
			return
		}
		if err = plan.ds.SwitchToGroup(group); err != nil {
			plan.err = err
			return
		}
		first, last := plan.ds.GroupRange()
		var stats nntpDirectSearch.FastDateStats
		res, err := plan.ds.FastBoundariesWithOptions(p.targets, nntpDirectSearch.FastDateOptions{
			Workers:   int(p.cfg.Connections),
			Tolerance: fastBoundaryTolerance(),
			Cache:     p.dateCache.groupCache(group, int(first), int(last)),
			Cap:       &p.lookupCap,
			Late:      &p.wg,
			Stats:     &stats,
			Window: func(mn, _ int) {
				p.lowerMu.Lock()
				p.lower[group] = mn
				p.lowerMu.Unlock()
				p.signal()
			},
		})
		if err != nil {
			plan.err = fmt.Errorf("date lookup failed: %v", err)
			return
		}
		plan.first, plan.last, plan.center = res[0].Low, res[1].High, interpolateCenter(res[2])
		Log.Debug("Date lookup in '%s': %d probes (%d checks, %d map)", group, stats.Probes, stats.Checks, stats.Map)
	}()
}

func (p *fastPlanner) signal() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *fastPlanner) isReady(i int) bool {
	select {
	case <-p.ready[i]:
		return true
	default:
		return false
	}
}

func (p *fastPlanner) planOf(i int) (*fastPlan, error) {
	select {
	case <-p.ready[i]:
		return p.plans[i], nil
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}
}

// pick returns the group of rest with the smallest window as soon as that is
// certain: its lookup is done and every lookup still running already knows its
// window is larger. The search starts there while the others go on.
func (p *fastPlanner) pick(rest []int) (int, error) {
	for {
		best := -1
		for _, j := range rest {
			if !p.isReady(j) {
				continue
			}
			if p.plans[j].err != nil {
				return j, nil
			}
			if best < 0 || p.plans[j].size() < p.plans[best].size() {
				best = j
			}
		}
		if best >= 0 {
			size, pending, ok := int64(p.plans[best].size()), 0, true
			p.lowerMu.Lock()
			for _, j := range rest {
				if j == best || p.isReady(j) {
					continue
				}
				pending++
				if mn, has := p.lower[args.Groups[j]]; !has || int64(mn) <= size {
					ok = false
				}
			}
			p.lowerMu.Unlock()
			if ok {
				if pending > 0 {
					Log.Info("Search order: %s next (%s articles); %d more still being looked up, all larger",
						args.Groups[best], FormatNumberWithApostrophe(p.plans[best].size()), pending)
				}
				return best, nil
			}
		}
		select {
		case <-p.changed:
		case <-p.ctx.Done():
			return -1, p.ctx.Err()
		}
	}
}

// startNarrowing looks up the post's narrower time span for all groups in
// indices at once, in the background. Each lookup selects the group on a
// DirectSearch of its own, so it does not wait for the initial lookup of the
// group: while the next group is scanned, every remaining window narrows.
func (p *fastPlanner) startNarrowing(span []int64, indices []int) {
	if span == nil {
		return
	}
	from := time.Unix(span[0], 0).Add(-narrowMargin)
	to := time.Unix(span[1], 0).Add(narrowMargin)
	center := time.Unix(span[0], 0)
	workers := max(2, int(p.cfg.Connections)/4/max(1, len(indices)))
	for _, i := range indices {
		if p.narrowed[i] != nil {
			continue
		}
		if p.isReady(i) && p.plans[i].err != nil {
			continue // the group cannot be searched anyway
		}
		group := args.Groups[i]
		ch := make(chan fastNarrowResult, 1)
		p.narrowed[i] = ch
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			ds, err := nntpDirectSearch.New(pool, p.ctx)
			if err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			p.logForwarders.Go(func() { forwardDirectSearchLog(p.ctx, ds) })
			if err = ds.SetConfig(p.cfg); err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			if err = ds.SwitchToGroup(group); err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			first, last := ds.GroupRange()
			res, err := ds.FastBoundariesWithOptions([]time.Time{from, to, center}, nntpDirectSearch.FastDateOptions{
				Workers:   workers,
				Tolerance: fastBoundaryTolerance(),
				Cache:     p.dateCache.groupCache(group, int(first), int(last)),
				Cap:       &p.lookupCap,
				Late:      &p.wg,
			})
			if err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			ch <- fastNarrowResult{first: res[0].Low, last: res[1].High, center: interpolateCenter(res[2])}
		}()
	}
}

// narrowedPlan waits for a pending narrowed lookup. A narrowing failure keeps
// the original window, as the previous synchronous implementation did.
func (p *fastPlanner) narrowedPlan(i int, base *fastPlan, span []int64) (*fastPlan, error) {
	ch := p.narrowed[i]
	if ch == nil {
		return base, nil
	}
	select {
	case res := <-ch:
		p.narrowed[i] = nil
		if res.err != nil {
			Log.Debug("Narrowing the search in '%s' failed: %v", base.group, res.err)
			return base, nil
		}
		plan := *base
		plan.first, plan.last, plan.center = res.first, res.last, res.center
		plan.narrowed = true
		from, to := time.Unix(span[0], 0).Add(-narrowMargin), time.Unix(span[1], 0).Add(narrowMargin)
		Log.Info("Post found incomplete: searching '%s' only from %s to %s", base.group,
			from.Format("02.01.2006 15:04 MST"), to.Format("02.01.2006 15:04 MST"))
		return &plan, nil
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}
}

func (p *fastPlanner) pendingLookups() int {
	pending := 0
	for i := range p.ready {
		if !p.isReady(i) {
			pending++
		}
	}
	return pending
}

// scan lets remaining date lookups yield to the scanner while it runs.
func (p *fastPlanner) scan(plan *fastPlan) ([]*nzbparser.Nzb, error) {
	pending := p.pendingLookups()
	if pending > 0 {
		p.lookupCap.Store(int32(max(4, int(p.cfg.Connections)/4/pending)))
		defer p.lookupCap.Store(0)
	}
	return fastScanGroupCached(plan)
}

func fastSearchGroups(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, name string, dateCache *directsearchDateCache) error {
	searchCtx, cancel := context.WithCancel(ctx)
	var logForwarders sync.WaitGroup
	centerDate := args.UnixDate
	if !args.IsTimestamp {
		centerDate += 12 * 60 * 60 // a day-precision date is closest to noon on average
	}
	targets := []time.Time{time.Unix(startDate, 0), time.Unix(endDate, 0), time.Unix(centerDate, 0)}
	planner := newFastPlanner(searchCtx, cfg, targets, dateCache, &logForwarders)
	defer func() {
		cancel()
		planner.wg.Wait()
		logForwarders.Wait()
	}()

	cacheEnabled := conf.Directsearch.Cache && cacheStore != nil
	if cacheEnabled {
		defer maintainDirectsearchCache()
	}

	Log.Info("Looking up the search window from %s to %s in %d group(s) ...",
		planner.targets[0].Format("02.01.2006 15:04 MST"), planner.targets[1].Format("02.01.2006 15:04 MST"), len(args.Groups))
	planner.start()

	var span []int64 // earliest and latest file date of a post found incomplete
	searched := false
	lastScanOK := false
	usablePlans := 0
	for len(planner.order) > 0 {
		if searched && conf.Directsearch.FirstGroupOnly && lastScanOK {
			Log.Info("Skipping other groups based on config settings.")
			return nil
		}
		i := planner.order[0]
		if !conf.Directsearch.FirstGroupOnly && !planner.cacheOrder {
			var err error
			if i, err = planner.pick(planner.order); err != nil {
				return err
			}
		}
		for k, j := range planner.order {
			if j == i {
				planner.order = append(planner.order[:k:k], planner.order[k+1:]...)
				break
			}
		}
		base, err := planner.planOf(i)
		if err != nil {
			return err
		}
		if base.err != nil {
			Log.Error("Group '%s': %v", base.group, base.err)
			lastScanOK = false
			continue
		}
		usablePlans++
		plan := base
		if span != nil {
			planner.startNarrowing(span, append([]int{i}, planner.order...))
			plan, err = planner.narrowedPlan(i, base, span)
			if err != nil {
				return err
			}
		}
		searched = true
		Log.Info("Searching in group '%s' (%s articles) ...", plan.group, FormatNumberWithApostrophe(plan.size()))
		nzbs, err := planner.scan(plan)
		lastScanOK = err == nil
		if err != nil {
			Log.Error("Group '%s': %v", plan.group, err)
			continue
		}
		if len(nzbs) == 0 {
			Log.Warn("No result found in group '%s'", plan.group)
			continue
		}
		complete := false
		for _, nzb := range nzbs {
			nzbparser.MakeUnique(nzb)
			nzbparser.ScanNzbFile(nzb)
			sort.Sort(nzb.Files)
			for id := range nzb.Files {
				sort.Sort(nzb.Files[id].Segments)
			}
			processResult(nzb, name)
			if nzb.Files.Len() >= nzb.TotalFiles && nzb.Segments >= nzb.TotalSegments {
				complete = true
			}
		}
		if complete && conf.Directsearch.StopWhenComplete {
			Log.Info("Complete post found in '%s': skipping the remaining groups", plan.group)
			return nil
		}
		if !complete && span == nil {
			if candidate := nzbDateSpan(nzbs); candidate != nil {
				if reason, ok := usablePostSpan(candidate, args.UnixDate, args.IsTimestamp); ok {
					span = candidate
				} else {
					Log.Info("Not narrowing later groups by the incomplete post: %s", reason)
				}
			}
		}
	}
	if usablePlans == 0 {
		return fmt.Errorf("date lookup failed in all %d group(s)", len(args.Groups))
	}
	return nil
}

// fastScanGroupCached serves or stores the exact-search result cache when it is
// enabled. Result objects are keyed to the configured wide date window, so a
// group narrowed around an incomplete crosspost bypasses them deliberately.
func fastScanGroupCached(p *fastPlan) ([]*nzbparser.Nzb, error) {
	cacheEnabled := conf.Directsearch.Cache && cacheStore != nil && !p.narrowed
	if cacheEnabled {
		if hit, lines, found := lookupSearchResult(cacheStore, cacheServerKey, p.group, args.Header); found {
			if !hit {
				Log.Info("Result cache: this exact search already ran - nothing found")
				return nil, nil
			}
			Log.Info("Result cache: this exact search already ran - serving %d cached result(s)", len(lines))
			if nzbs := replayMatchedLines(p.group, args.Header, lines); len(nzbs) > 0 {
				return nzbs, nil
			}
			Log.Warn("Result cache: cached hit lines did not produce a result - scanning again")
		}
	}
	nzbs, err := fastScanGroup(p)
	if err == nil && cacheEnabled && p.ds.GetDroppedRanges() == 0 {
		storeSearchResult(cacheStore, cacheServerKey, namespaceKey(p.group), args.Header, p.ds.GetMatchedLines())
	} else if err == nil && cacheEnabled {
		Log.Debug("Result cache: fast scan dropped subject ranges - outcome not cached")
	}
	return nzbs, err
}

func fastScanGroup(p *fastPlan) ([]*nzbparser.Nzb, error) {
	opts := []progressbar.Option{
		progressbar.OptionSetDescription("   Scanning ... "),
		progressbar.OptionSetRenderBlankState(true),
		progressbar.OptionThrottle(100 * time.Millisecond),
		progressbar.OptionShowElapsedTimeOnFinish(),
		progressbar.OptionUseANSICodes(conf.Directsearch.UseANSICodes),
	}
	if conf.Directsearch.ShowCounter {
		opts = append(opts, progressbar.OptionShowCount())
	}
	bar := progressbar.NewOptions(int(p.size()), opts...)
	t0 := time.Now()
	nzbs, err := p.ds.FastMessageScanner(args.Header, p.first, p.last, nntpDirectSearch.FastScanOptions{
		Center:           p.center,
		StopWhenComplete: conf.Directsearch.StopWhenComplete,
		ProbeSpacing:     probeSpacing(p.size()),
	}, func() { bar.Add(1) })
	bar.ChangeMax64(int64(p.ds.GetLinesRead()))
	bar.Finish()
	fmt.Println()
	Log.Info("Scan completed in %s, %s subjects read", time.Since(t0).Round(100*time.Millisecond),
		FormatNumberWithApostrophe(uint(p.ds.GetLinesRead())))
	if dropped := p.ds.GetDroppedRanges(); dropped > 0 && err == nil {
		Log.Warn("Fast scan skipped %d subject range(s) after repeated failures - results may be incomplete", dropped)
	}
	return nzbs, err
}

// probeSpacing: about 5 minutes of the group's volume, at least 20,000 articles
func probeSpacing(size uint) uint {
	secs := endDate - startDate
	if secs <= 0 {
		return 0
	}
	return max(uint(float64(size)/float64(secs)*300), 20000)
}

func fastBoundaryTolerance() time.Duration {
	return time.Duration(conf.Directsearch.BoundariesScannerTolerance) * time.Second
}

// usablePostSpan reports whether the file dates of a partial find describe
// the upload named by the link closely enough to narrow later groups by them.
func usablePostSpan(span []int64, linkUnix int64, exactTimestamp bool) (string, bool) {
	if len(span) != 2 || span[0] <= 0 || span[1] < span[0] {
		return "the file dates are unusable", false
	}
	if span[1]-span[0] > int64(postSpanMax/time.Second) {
		return "the file dates span more than 72 hours and are probably reposts", false
	}
	linkEnd := linkUnix
	if !exactTimestamp {
		linkEnd += 24 * 60 * 60 // a day-precision link covers the whole day
	}
	slack := int64(linkDateSlack / time.Second)
	if span[0] > linkEnd+slack || span[1] < linkUnix-slack {
		return "the file dates are far from the date of the link", false
	}
	return "", true
}

// nzbDateSpan returns the earliest and latest file date of the largest post.
func nzbDateSpan(nzbs []*nzbparser.Nzb) []int64 {
	var best *nzbparser.Nzb
	for _, n := range nzbs {
		if best == nil || n.Segments > best.Segments {
			best = n
		}
	}
	if best == nil {
		return nil
	}
	var lo, hi int64
	for _, f := range best.Files {
		if d := int64(f.Date); d > 0 {
			if lo == 0 || d < lo {
				lo = d
			}
			hi = max(hi, d)
		}
	}
	if lo == 0 {
		return nil
	}
	return []int64{lo, hi}
}

func forwardDirectSearchLog(ctx context.Context, ds *nntpDirectSearch.DirectSearch) {
	for {
		select {
		case <-ctx.Done():
			return
		case message, ok := <-ds.Log:
			if !ok {
				return
			}
			Log.Debug("NNTPDirectSearch: %s", message)
		}
	}
}
