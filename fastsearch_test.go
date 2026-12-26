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

// TestPlanGroups verifies that all groups are looked up concurrently, the
// smaller suitable group is planned first, and the windows fit their dates.
func TestPlanGroups(t *testing.T) {
	oldArgs, oldConf, oldPool := args, conf, pool
	t.Cleanup(func() { args, conf, pool = oldArgs, oldConf, oldPool })

	listener := serveTinyNNTP(t)
	defer listener.Close()
	stopLogs := make(chan struct{})
	defer close(stopLogs)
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
	defer pool.Close()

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
		tinyEpoch.Add(50000 * time.Second),
		tinyEpoch.Add(60000 * time.Second),
	}
	ctx, cancel := context.WithCancel(context.Background())
	var forwarders sync.WaitGroup
	plans := planGroups(ctx, cfg, targets, &forwarders)
	cancel()
	forwarders.Wait()

	for _, p := range plans {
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
	if plans[0].group != "alt.binaries.small" || plans[1].size() <= plans[0].size()*3 {
		t.Fatalf("order: %s %d, %s %d", plans[0].group, plans[0].size(), plans[1].group, plans[1].size())
	}

	// first_group_only preserves the NZBLNK group order: scanning stops after
	// the first successful group, so the size optimization must not reorder it.
	conf.Directsearch.FirstGroupOnly = true
	ctx, cancel = context.WithCancel(context.Background())
	plans = planGroups(ctx, cfg, targets, &forwarders)
	cancel()
	forwarders.Wait()
	if plans[0].group != "alt.binaries.big" {
		t.Fatalf("first_group_only order changed: %s first", plans[0].group)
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
