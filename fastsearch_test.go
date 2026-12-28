package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nntpPool"
)

// tinyNNTP: groups with n articles each, one article per second from tinyEpoch;
// "big" has four times as many articles in the same time as "small".
var tinyEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

var tinyGroups = map[string]int{"alt.binaries.small": 100000, "alt.binaries.big": 400000}

func serveTinyNNTP(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r, w := bufio.NewReader(conn), bufio.NewWriter(conn)
				group := ""
				fmt.Fprint(w, "200 tiny\r\n")
				w.Flush()
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					fields := strings.Fields(line)
					if len(fields) == 0 {
						continue
					}
					switch strings.ToUpper(fields[0]) {
					case "AUTHINFO":
						if len(fields) > 1 && strings.EqualFold(fields[1], "USER") {
							fmt.Fprint(w, "381 more\r\n")
						} else {
							fmt.Fprint(w, "281 ok\r\n")
						}
					case "GROUP":
						group = fields[1]
						n := tinyGroups[group]
						fmt.Fprintf(w, "211 %d 1 %d %s\r\n", n, n, group)
					case "XHDR":
						var first, last int
						fmt.Sscanf(fields[2], "%d-%d", &first, &last)
						n := tinyGroups[group]
						fmt.Fprint(w, "221 follows\r\n")
						for i := first; i <= last && i <= n; i++ {
							// the same 100,000 seconds for every group: big posts four articles a second
							date := tinyEpoch.Add(time.Duration(float64(i)*100000/float64(n)) * time.Second)
							if strings.EqualFold(fields[1], "Date") {
								fmt.Fprintf(w, "%d %s\r\n", i, date.Format(time.RFC1123Z))
							} else {
								fmt.Fprintf(w, "%d noise %d\r\n", i, i)
							}
						}
						fmt.Fprint(w, ".\r\n")
					case "DATE":
						fmt.Fprint(w, "111 20261205000000\r\n")
					case "QUIT":
						fmt.Fprint(w, "205 bye\r\n")
						w.Flush()
						return
					default:
						fmt.Fprint(w, "500 what\r\n")
					}
					w.Flush()
				}
			}()
		}
	}()
	return listener
}

func useTinyNNTPPool(t *testing.T) {
	t.Helper()
	listener := serveTinyNNTP(t)
	t.Cleanup(func() { listener.Close() })
	stopLogs := make(chan struct{})
	t.Cleanup(func() { close(stopLogs) })
	go func() {
		for {
			select {
			case <-nntpPool.LogChan:
			case <-nntpPool.WarnChan:
			case <-stopLogs:
				return
			}
		}
	}()

	var err error
	pool, err = nntpPool.New(&nntpPool.Config{
		Host:         "127.0.0.1",
		Port:         uint32(listener.Addr().(*net.TCPAddr).Port),
		User:         "u",
		Pass:         "p",
		MaxConns:     8,
		ConnWaitTime: time.Second,
		IdleTimeout:  30 * time.Second,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
}

// TestFastPlanner verifies that all groups are looked up concurrently, the
// smaller suitable group is picked first, and the windows fit their dates.
func TestFastPlanner(t *testing.T) {
	oldArgs, oldConf, oldPool := args, conf, pool
	t.Cleanup(func() { args, conf, pool = oldArgs, oldConf, oldPool })

	useTinyNNTPPool(t)

	args.Groups = []string{"alt.binaries.big", "alt.binaries.small"}
	conf.Directsearch.BoundariesScannerTolerance = 30
	conf.Directsearch.FirstGroupOnly = false
	cfg := nntpDirectSearch.DirectSearchConfig{
		Connections:                8,
		Step:                       20000,
		OverviewTimeout:            5,
		OverviewRetries:            3,
		BoundariesScannerStep:      500,
		BoundariesScannerTolerance: 30,
	}
	targets := []time.Time{
		tinyEpoch.Add(40000 * time.Second),
		tinyEpoch.Add(60000 * time.Second),
		tinyEpoch.Add(50000 * time.Second),
	}
	ctx, cancel := context.WithCancel(context.Background())
	var forwarders sync.WaitGroup
	planner := newFastPlanner(ctx, cfg, targets, nil, &forwarders)
	planner.start()

	var picked []*fastPlan
	for len(planner.order) > 0 {
		i, err := planner.pick(planner.order)
		if err != nil {
			t.Fatal(err)
		}
		for k, j := range planner.order {
			if j == i {
				planner.order = append(planner.order[:k:k], planner.order[k+1:]...)
				break
			}
		}
		plan, err := planner.planOf(i)
		if err != nil {
			t.Fatal(err)
		}
		picked = append(picked, plan)
	}
	cancel()
	planner.wg.Wait()
	forwarders.Wait()

	for _, p := range picked {
		if p.err != nil {
			t.Fatalf("%s: %v", p.group, p.err)
		}
		n := uint(tinyGroups[p.group])
		// the window is 40%-60% of the group, the center at 50%
		if p.first > n*40/100 || p.first < n*40/100-6000 || p.last < n*60/100 || p.last > n*60/100+6000 ||
			p.center > n/2 || p.center < n/2-6000 {
			t.Errorf("%s: window %d-%d, center %d", p.group, p.first, p.last, p.center)
		}
	}
	if picked[0].group != "alt.binaries.small" || picked[1].size() <= picked[0].size()*3 {
		t.Fatalf("order: %s %d, %s %d", picked[0].group, picked[0].size(), picked[1].group, picked[1].size())
	}

	// first_group_only preserves the NZBLNK group order: scanning stops after
	// the first successful group, so the size optimization must not reorder it.
	conf.Directsearch.FirstGroupOnly = true
	ctx, cancel = context.WithCancel(context.Background())
	planner = newFastPlanner(ctx, cfg, targets, nil, &forwarders)
	planner.start()
	for i := range args.Groups {
		if _, err := planner.planOf(i); err != nil {
			t.Fatal(err)
		}
	}
	cancel()
	planner.wg.Wait()
	forwarders.Wait()
	if planner.order[0] != 0 || planner.plans[0].group != "alt.binaries.big" {
		t.Fatalf("first_group_only order changed: %s first", planner.plans[planner.order[0]].group)
	}
}

func TestFastPlannerCachedOrder(t *testing.T) {
	oldArgs, oldConf := args, conf
	t.Cleanup(func() { args, conf = oldArgs, oldConf })
	args.Groups = []string{"alt.binaries.big", "alt.binaries.small"}
	conf.Directsearch.FirstGroupOnly = false

	cache := newDirectsearchDateCache(t.TempDir(), "news.example", 1<<20)
	for _, group := range []struct {
		name       string
		articles   int
		perSeconds int
	}{
		{"alt.binaries.big", 400000, 4},
		{"alt.binaries.small", 100000, 1},
	} {
		var points []nntpDirectSearch.DatePoint
		for article := 10000; article < group.articles; article += 10000 {
			points = append(points, nntpDirectSearch.DatePoint{
				Article: article,
				Date:    tinyEpoch.AddDate(0, 0, (article/group.perSeconds)*4),
			})
		}
		cache.add(group.name, 1, group.articles, points)
	}
	targets := []time.Time{
		tinyEpoch.AddDate(0, 0, 160000),
		tinyEpoch.AddDate(0, 0, 240000),
		tinyEpoch.AddDate(0, 0, 200000),
	}
	var forwarders sync.WaitGroup
	planner := newFastPlanner(context.Background(), nntpDirectSearch.DirectSearchConfig{}, targets, cache, &forwarders)
	if !planner.cacheOrder || len(planner.order) != 2 || planner.order[0] != 1 || planner.order[1] != 0 {
		t.Fatalf("cached order = %v (cacheOrder %v)", planner.order, planner.cacheOrder)
	}

	// first_group_only deliberately keeps the NZBLNK order even when cached
	// estimates identify a smaller later group.
	conf.Directsearch.FirstGroupOnly = true
	planner = newFastPlanner(context.Background(), nntpDirectSearch.DirectSearchConfig{}, targets, cache, &forwarders)
	if planner.cacheOrder || planner.order[0] != 0 {
		t.Fatalf("first_group_only order = %v (cacheOrder %v)", planner.order, planner.cacheOrder)
	}
}

func TestFastPlannerNarrowing(t *testing.T) {
	oldArgs, oldConf, oldPool := args, conf, pool
	t.Cleanup(func() { args, conf, pool = oldArgs, oldConf, oldPool })
	useTinyNNTPPool(t)
	args.Groups = []string{"alt.binaries.big", "alt.binaries.small"}
	conf.Directsearch.BoundariesScannerTolerance = 30
	conf.Directsearch.FirstGroupOnly = false
	cfg := nntpDirectSearch.DirectSearchConfig{
		Connections:                8,
		Step:                       20000,
		OverviewTimeout:            5,
		OverviewRetries:            3,
		BoundariesScannerStep:      500,
		BoundariesScannerTolerance: 30,
	}
	targets := []time.Time{
		tinyEpoch.Add(40000 * time.Second),
		tinyEpoch.Add(60000 * time.Second),
		tinyEpoch.Add(50000 * time.Second),
	}
	ctx, cancel := context.WithCancel(context.Background())
	var forwarders sync.WaitGroup
	planner := newFastPlanner(ctx, cfg, targets, nil, &forwarders)
	planner.start()

	small, err := planner.planOf(1)
	if err != nil {
		t.Fatal(err)
	}
	span := []int64{tinyEpoch.Add(45000 * time.Second).Unix(), tinyEpoch.Add(55000 * time.Second).Unix()}
	planner.startNarrowing(span, []int{1, 0})
	// the narrowing lookup of the big group starts at once, without waiting
	// for its initial lookup
	if planner.narrowed[0] == nil {
		t.Fatal("narrowing of the big group did not start in the first pass")
	}
	narrowed, err := planner.narrowedPlan(1, small, span)
	if err != nil {
		t.Fatal(err)
	}
	if !narrowed.narrowed || narrowed.ds != small.ds || narrowed.group != small.group {
		t.Fatalf("unexpected narrowed plan: %+v", narrowed)
	}
	if narrowed.first < 41400-6000 || narrowed.first > 41400+6000 || narrowed.last < 58600-6000 || narrowed.last > 58600+6000 {
		t.Fatalf("narrowed small window = %d-%d", narrowed.first, narrowed.last)
	}

	// the big group's narrowing began with the first pass already; a repeat
	// pass does not restart it
	big, err := planner.planOf(0)
	if err != nil {
		t.Fatal(err)
	}
	planner.startNarrowing(span, []int{0})
	narrowed, err = planner.narrowedPlan(0, big, span)
	if err != nil {
		t.Fatal(err)
	}
	if !narrowed.narrowed || narrowed.first < 165600-24000 || narrowed.first > 165600+24000 ||
		narrowed.last < 234400-24000 || narrowed.last > 234400+24000 {
		t.Fatalf("narrowed big window = %d-%d", narrowed.first, narrowed.last)
	}
	cancel()
	planner.wg.Wait()
	forwarders.Wait()
}

func TestFastSearchGroupsNoResult(t *testing.T) {
	oldArgs, oldConf, oldPool, oldStart, oldEnd, oldCache := args, conf, pool, startDate, endDate, cacheStore
	t.Cleanup(func() {
		args, conf, pool = oldArgs, oldConf, oldPool
		startDate, endDate, cacheStore = oldStart, oldEnd, oldCache
	})
	useTinyNNTPPool(t)
	args.Header = "unlikely-subject"
	args.Groups = []string{"alt.binaries.small"}
	args.UnixDate = tinyEpoch.Add(50000 * time.Second).Unix()
	args.IsTimestamp = true
	startDate = tinyEpoch.Add(40000 * time.Second).Unix()
	endDate = tinyEpoch.Add(60000 * time.Second).Unix()
	conf.Directsearch.BoundariesScannerTolerance = 30
	conf.Directsearch.Cache = false
	conf.Directsearch.FirstGroupOnly = false
	conf.Directsearch.StopWhenComplete = false
	conf.Directsearch.UseANSICodes = false
	conf.Directsearch.ShowCounter = false
	cacheStore = nil
	cfg := nntpDirectSearch.DirectSearchConfig{
		Connections:                4,
		Step:                       20000,
		OverviewTimeout:            5,
		OverviewRetries:            3,
		BoundariesScannerStep:      500,
		BoundariesScannerTolerance: 30,
	}
	if err := fastSearchGroups(context.Background(), cfg, "test", nil); err != nil {
		t.Fatal(err)
	}
}

func TestNzbDateSpanAndProbeSpacing(t *testing.T) {
	oldStart, oldEnd := startDate, endDate
	t.Cleanup(func() { startDate, endDate = oldStart, oldEnd })
	startDate, endDate = 0, 86400
	if got := probeSpacing(86400 * 100); got != 30000 {
		t.Errorf("probeSpacing = %d", got)
	}
	if got := probeSpacing(1000); got != 20000 {
		t.Errorf("probeSpacing for a small range = %d", got)
	}
}

func TestUsablePostSpan(t *testing.T) {
	link := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).Unix()
	hour := int64(3600)
	day := 24 * hour

	cases := []struct {
		name  string
		span  []int64
		link  int64
		exact bool
		want  bool
	}{
		{"around an exact link date", []int64{link - hour, link + hour}, link, true, true},
		{"inside a day-precision link", []int64{link + 20*hour, link + 22*hour}, link, false, true},
		{"spread reposts are not one upload", []int64{link - day, link + 4*day}, link, true, false},
		{"far in the future", []int64{link + 9*day, link + 9*day + hour}, link, true, false},
		{"far in the past", []int64{link - 9*day, link - 9*day + hour}, link, true, false},
		{"inverted", []int64{link + hour, link - hour}, link, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, got := usablePostSpan(tc.span, tc.link, tc.exact)
			if got != tc.want {
				t.Fatalf("usablePostSpan = %v (%s), want %v", got, reason, tc.want)
			}
		})
	}
}

func TestResultCacheModeSeparatesScannerBehavior(t *testing.T) {
	oldConf := conf
	oldStart, oldEnd := startDate, endDate
	t.Cleanup(func() { conf, startDate, endDate = oldConf, oldStart, oldEnd })
	startDate, endDate = 100, 200

	conf.Directsearch.FastScan = false
	classic := resultName("header")
	conf.Directsearch.FastScan = true
	conf.Directsearch.StopWhenComplete = true
	fastStop := resultName("header")
	conf.Directsearch.StopWhenComplete = false
	fastFull := resultName("header")
	if classic == fastStop || classic == fastFull || fastStop == fastFull {
		t.Fatalf("scanner modes share result cache keys: %s %s %s", classic, fastStop, fastFull)
	}
}

func TestNormalizedContainsMatchesMangledSubjects(t *testing.T) {
	needle := []byte("hrbuch-sammlung 2023")
	if !normalizedContains("1\tHrbuch-Sammlung   2023 [01/01]\tposter", needle) {
		t.Fatal("normalized whitespace/case mismatch")
	}
	if normalizedContains("noise only", needle) {
		t.Fatal("normalized match false positive")
	}
}

// pick must not scan a group while a pending lookup could still be smaller:
// only a lower bound above the best ready window makes the order certain.
func TestFastPlannerPickCertainty(t *testing.T) {
	oldArgs, oldConf := args, conf
	t.Cleanup(func() { args, conf = oldArgs, oldConf })
	args.Groups = []string{"g.small", "g.pending"}
	conf.Directsearch.FirstGroupOnly = false
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var forwarders sync.WaitGroup
	targets := []time.Time{tinyEpoch, tinyEpoch.Add(time.Hour), tinyEpoch.Add(30 * time.Minute)}
	planner := newFastPlanner(ctx, nntpDirectSearch.DirectSearchConfig{}, targets, nil, &forwarders)

	// g.small is ready with a 1,000-article window; g.pending is still looking up.
	planner.plans[0].first, planner.plans[0].last = 100, 1099
	close(planner.ready[0])

	type pickResult struct {
		idx int
		err error
	}
	picked := make(chan pickResult, 1)
	go func() {
		idx, err := planner.pick([]int{0, 1})
		picked <- pickResult{idx, err}
	}()

	// no lower bound yet: must wait
	select {
	case r := <-picked:
		t.Fatalf("pick returned %d before any lower bound was known", r.idx)
	case <-time.After(50 * time.Millisecond):
	}

	// a lower bound below the best window: still not certain
	planner.lowerMu.Lock()
	planner.lower["g.pending"] = 500
	planner.lowerMu.Unlock()
	planner.signal()
	select {
	case r := <-picked:
		t.Fatalf("pick returned %d though the pending group can still be smaller", r.idx)
	case <-time.After(50 * time.Millisecond):
	}

	// a lower bound above the best window: certain
	planner.lowerMu.Lock()
	planner.lower["g.pending"] = 1500
	planner.lowerMu.Unlock()
	planner.signal()
	select {
	case r := <-picked:
		if r.err != nil || r.idx != 0 {
			t.Fatalf("pick = %d, %v; want 0", r.idx, r.err)
		}
	case <-time.After(time.Second):
		t.Fatal("pick did not return although the order was certain")
	}

	// a lookup error is returned immediately, ahead of pending groups
	planner.plans[1].err = fmt.Errorf("lookup failed")
	close(planner.ready[1])
	idx, err := planner.pick([]int{1})
	if err != nil || idx != 1 {
		t.Fatalf("pick with errored plan = %d, %v; want 1", idx, err)
	}
}

// Two groups, no results: the scan of the small group overlaps the pending
// lookup of the big one; both are searched without error.
func TestFastSearchGroupsTwoGroupsNoResult(t *testing.T) {
	oldArgs, oldConf, oldPool, oldStart, oldEnd, oldCache := args, conf, pool, startDate, endDate, cacheStore
	t.Cleanup(func() {
		args, conf, pool = oldArgs, oldConf, oldPool
		startDate, endDate, cacheStore = oldStart, oldEnd, oldCache
	})
	useTinyNNTPPool(t)
	args.Header = "unlikely-subject"
	args.Groups = []string{"alt.binaries.big", "alt.binaries.small"}
	args.UnixDate = tinyEpoch.Add(50000 * time.Second).Unix()
	args.IsTimestamp = true
	startDate = tinyEpoch.Add(40000 * time.Second).Unix()
	endDate = tinyEpoch.Add(60000 * time.Second).Unix()
	conf.Directsearch.BoundariesScannerTolerance = 30
	conf.Directsearch.Cache = false
	conf.Directsearch.FirstGroupOnly = false
	conf.Directsearch.StopWhenComplete = false
	conf.Directsearch.UseANSICodes = false
	conf.Directsearch.ShowCounter = false
	cacheStore = nil
	cfg := nntpDirectSearch.DirectSearchConfig{
		Connections:                4,
		Step:                       20000,
		OverviewTimeout:            5,
		OverviewRetries:            3,
		BoundariesScannerStep:      500,
		BoundariesScannerTolerance: 30,
	}
	done := make(chan error, 1)
	go func() { done <- fastSearchGroups(context.Background(), cfg, "test", nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("two-group fast search did not terminate")
	}
}
