package main

// The fast direct search (fast_scan = true): the search window of all groups is
// looked up in parallel, the group with the fewest articles is searched first,
// outward from the date in the link, and a complete post can end the search.
// If a post is incomplete, later groups are narrowed to its time span.

import (
	"context"
	"fmt"
	"sort"
	"sync"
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

func (p *fastPlan) size() uint { return p.last - p.first + 1 }

func fastSearchGroups(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, name string) error {
	searchCtx, cancel := context.WithCancel(ctx)
	var logForwarders sync.WaitGroup
	defer func() {
		cancel()
		logForwarders.Wait()
	}()

	cacheEnabled := conf.Directsearch.Cache && cacheStore != nil
	if cacheEnabled {
		defer maintainDirectsearchCache()
	}

	centerDate := args.UnixDate
	if !args.IsTimestamp {
		centerDate += 12 * 60 * 60 // a day-precision date is closest to noon on average
	}
	targets := []time.Time{time.Unix(startDate, 0), time.Unix(centerDate, 0), time.Unix(endDate, 0)}
	Log.Info("Looking up the search window from %s to %s in %d group(s) ...",
		targets[0].Format("02.01.2006 15:04 MST"), targets[2].Format("02.01.2006 15:04 MST"), len(args.Groups))
	t0 := time.Now()
	plans := planGroups(searchCtx, cfg, targets, &logForwarders)
	Log.Info("Search window found in %s", time.Since(t0).Round(100*time.Millisecond))

	usablePlans := 0
	for _, p := range plans {
		if p.err == nil {
			usablePlans++
		}
	}
	if usablePlans == 0 {
		for _, p := range plans {
			Log.Error("Group '%s': %v", p.group, p.err)
		}
		return fmt.Errorf("date lookup failed in all %d group(s)", len(plans))
	}

	var span []int64 // earliest and latest file date of a post found incomplete
	searched := false
	lastScanOK := false
	for _, p := range plans {
		if searched && conf.Directsearch.FirstGroupOnly && lastScanOK {
			Log.Info("Skipping other groups based on config settings.")
			return nil
		}
		if p.err != nil {
			Log.Error("Group '%s': %v", p.group, p.err)
			lastScanOK = false
			continue
		}
		if span != nil {
			narrow(p, span)
		}
		searched = true
		Log.Info("Searching in group '%s' (%s articles) ...", p.group, FormatNumberWithApostrophe(p.size()))
		nzbs, err := fastScanGroupCached(p)
		lastScanOK = err == nil
		if err != nil {
			Log.Error("Group '%s': %v", p.group, err)
			continue
		}
		if len(nzbs) == 0 {
			Log.Warn("No result found in group '%s'", p.group)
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
			Log.Info("Complete post found in '%s': skipping the remaining groups", p.group)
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
	return nil
}

// planGroups looks up the window of every group at the same time, each with its own
// DirectSearch on the shared pool. Unless first_group_only preserves the NZBLNK
// group order, the groups are returned smallest window first, failed lookups last.
func planGroups(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, targets []time.Time, logForwarders *sync.WaitGroup) []*fastPlan {
	plans := make([]*fastPlan, len(args.Groups))
	var wg sync.WaitGroup
	for i, g := range args.Groups {
		p := &fastPlan{group: g}
		plans[i] = p
		wg.Go(func() {
			var err error
			p.ds, err = nntpDirectSearch.New(pool, ctx)
			if err != nil {
				p.err = err
				return
			}
			logForwarders.Go(func() { forwardDirectSearchLog(ctx, p.ds) })
			c := cfg
			c.Connections = max(4, cfg.Connections/uint(len(args.Groups)))
			if err = p.ds.SetConfig(c); err != nil {
				p.err = err
				return
			}
			if err = p.ds.SwitchToGroup(g); err != nil {
				p.err = err
				return
			}
			res, err := p.ds.FastBoundaries(targets, fastBoundaryTolerance())
			if err != nil {
				p.err = fmt.Errorf("date lookup failed: %v", err)
				return
			}
			p.first, p.center, p.last = res[0].Low, res[1].Low, res[2].High
			p.ds.SetConfig(cfg) // the scan uses all connections
		})
	}
	wg.Wait()
	if conf.Directsearch.FirstGroupOnly {
		return plans
	}
	sort.SliceStable(plans, func(i, j int) bool {
		if (plans[i].err == nil) != (plans[j].err == nil) {
			return plans[i].err == nil
		}
		return plans[i].size() < plans[j].size()
	})
	return plans
}

// narrow limits a group to the time span of a post found incomplete in another group.
func narrow(p *fastPlan, span []int64) {
	from, to := time.Unix(span[0], 0).Add(-narrowMargin), time.Unix(span[1], 0).Add(narrowMargin)
	res, err := p.ds.FastBoundaries([]time.Time{from, time.Unix(span[0], 0), to}, fastBoundaryTolerance())
	if err != nil {
		Log.Debug("Narrowing the search in '%s' failed: %v", p.group, err)
		return
	}
	p.first, p.center, p.last = res[0].Low, res[1].Low, res[2].High
	p.narrowed = true
	Log.Info("Post found incomplete: searching '%s' only from %s to %s", p.group,
		from.Format("02.01.2006 15:04 MST"), to.Format("02.01.2006 15:04 MST"))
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
