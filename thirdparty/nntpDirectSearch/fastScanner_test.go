package nntpDirectSearch

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tensai75/nntpPool"
	"github.com/Tensai75/nzbparser"
)

// fake NNTP server: articles 1..total; the wanted post (3 files, 2+2+1 segments) is
// spread around article 70,000; one XHDR chunk hangs once to exercise re-requesting.
type fakeNNTP struct {
	total          int
	hits           map[int]string
	hangChunk      int // first article of the chunk that hangs on its first request
	hung           atomic.Bool
	badChunk       int    // first article of a subject chunk the server always fails (0 = none)
	deadChunk      int    // first article of a subject chunk the server never answers (0 = none)
	cutRange       [2]int // exact subject range whose answer stops midway, like the test provider's compressed bug
	overHang       int    // the first XOVER covering this article sends the lines before it, then hangs
	overHung       atomic.Bool
	dateDelay      func(a, b int) time.Duration  // optional: delay of an XHDR Date answer
	subjectDelay   func(a, b int) time.Duration  // optional: delay of an XHDR Subject answer
	dateFunc       func(n int) (time.Time, bool) // optional: custom/missing article date
	dateRequestsMu sync.Mutex
	dateRequests   [][2]int // XHDR Date ranges, for cache verification tests
	noCompress     bool     // the server rejects XFEATURE COMPRESS
	xzCaps         bool     // like noCompress, but CAPABILITIES lists XZHDR/XZVER and those commands work compressed
	compressed     atomic.Int64
	xzReqs         atomic.Int64 // XZHDR/XZVER requests
	plainReads     atomic.Int64 // plain XHDR/XOVER requests (0 on an xz-only server)
	xoverReqs      atomic.Int64
	xhdrCalls      atomic.Int64
	xhdrArts       atomic.Int64
}

func newFakeNNTP() *fakeNNTP {
	f := &fakeNNTP{total: 200000, hits: map[int]string{}, hangChunk: 60001}
	post := []struct {
		name string
		segs int
	}{{"secret.part1.rar", 2}, {"secret.part2.rar", 2}, {"secret.par2", 1}}
	n := 70010
	for i, p := range post {
		for s := 1; s <= p.segs; s++ {
			f.hits[n] = fmt.Sprintf(`[%d/3] - "%s" yEnc (%d/%d)`, i+1, p.name, s, p.segs)
			n += 37
		}
	}
	return f
}

func (f *fakeNNTP) subject(n int) string {
	if s, ok := f.hits[n]; ok {
		return s
	}
	return fmt.Sprintf(`[1/9] - "noise%07d.rar" yEnc (1/1)`, n)
}

// one article per second from fakeEpoch; every 7th article carries a skewed date
var fakeEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func (f *fakeNNTP) date(n int) time.Time {
	d := fakeEpoch.Add(time.Duration(n) * time.Second)
	if n%7 == 0 {
		d = d.Add(-5 * time.Hour) // a poster with a wrong clock
	}
	return d
}

func (f *fakeNNTP) articleDate(n int) (time.Time, bool) {
	if f.dateFunc != nil {
		return f.dateFunc(n)
	}
	return f.date(n), true
}

func (f *fakeNNTP) dateRanges() [][2]int {
	f.dateRequestsMu.Lock()
	defer f.dateRequestsMu.Unlock()
	out := make([][2]int, len(f.dateRequests))
	copy(out, f.dateRequests)
	return out
}

func (f *fakeNNTP) resetDateRanges() {
	f.dateRequestsMu.Lock()
	f.dateRequests = nil
	f.dateRequestsMu.Unlock()
}

func (f *fakeNNTP) serve(t *testing.T, l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeNNTP) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	w := bufio.NewWriter(c)
	compress, terminator := false, false
	fmt.Fprint(w, "200 fake\r\n")
	w.Flush()
	send := func(code, text string) {
		if compress {
			f.compressed.Add(1)
			var buf bytes.Buffer
			z := zlib.NewWriter(&buf)
			z.Write([]byte(text + ".\r\n"))
			z.Close()
			fmt.Fprintf(w, "%s ok [COMPRESS=GZIP]\r\n", code)
			w.Write(buf.Bytes())
			if !terminator { // TERMINATOR mode: the terminator is inside the stream
				w.WriteString(".\r\n")
			}
		} else {
			fmt.Fprintf(w, "%s ok\r\n%s.\r\n", code, text)
		}
	}
	sendXZ := func(code, text string) { // XZHDR/XZVER answer: compressed by definition, no [COMPRESS=GZIP] mark
		f.compressed.Add(1)
		var buf bytes.Buffer
		z := zlib.NewWriter(&buf)
		z.Write([]byte(text + ".\r\n"))
		z.Close()
		fmt.Fprintf(w, "%s data follows\r\n", code)
		w.Write(buf.Bytes())
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.Fields(strings.TrimSpace(line))
		if len(cmd) == 0 {
			continue
		}
		switch strings.ToUpper(cmd[0]) {
		case "AUTHINFO":
			if strings.ToUpper(cmd[1]) == "USER" {
				fmt.Fprint(w, "381 more\r\n")
			} else {
				fmt.Fprint(w, "281 ok\r\n")
			}
		case "XFEATURE":
			if f.noCompress || f.xzCaps {
				fmt.Fprint(w, "500 Unknown command\r\n")
				break
			}
			compress = true
			terminator = strings.Contains(strings.ToUpper(line), "TERMINATOR")
			fmt.Fprint(w, "290 ok\r\n")
		case "CAPABILITIES":
			if !f.xzCaps {
				fmt.Fprint(w, "500 Unknown command\r\n")
				break
			}
			fmt.Fprint(w, "101 capability list follows\r\nVERSION 2\r\nXZHDR\r\nXZVER\r\n.\r\n")
		case "DATE":
			fmt.Fprint(w, "111 20261205000000\r\n")
		case "GROUP":
			fmt.Fprintf(w, "211 %d 1 %d %s\r\n", f.total, f.total, cmd[1])
		case "XHDR", "XZHDR":
			xz := strings.EqualFold(cmd[0], "XZHDR")
			if xz {
				f.xzReqs.Add(1)
			} else {
				f.plainReads.Add(1)
			}
			var a, b int
			fmt.Sscanf(cmd[2], "%d-%d", &a, &b)
			f.xhdrCalls.Add(1)
			isDate := strings.EqualFold(cmd[1], "Date")
			if isDate {
				f.dateRequestsMu.Lock()
				f.dateRequests = append(f.dateRequests, [2]int{a, b})
				f.dateRequestsMu.Unlock()
			}
			if f.badChunk != 0 && a == f.badChunk && !isDate {
				fmt.Fprint(w, "503 internal error\r\n")
				w.Flush()
				continue
			}
			if f.deadChunk != 0 && a == f.deadChunk && !isDate {
				w.Flush()
				time.Sleep(time.Hour) // until the client gives up and closes the connection
				return
			}
			if f.cutRange[0] != 0 && a == f.cutRange[0] && b == f.cutRange[1] && !isDate {
				fmt.Fprintf(w, "221 Subject follows\r\n%d %s\r\n", a, f.subject(a)) // a few lines, then nothing
				w.Flush()
				time.Sleep(time.Hour)
				return
			}
			if f.dateDelay != nil && isDate {
				if d := f.dateDelay(a, b); d > 0 {
					w.Flush()
					time.Sleep(d)
				}
			}
			if f.subjectDelay != nil && !isDate {
				if d := f.subjectDelay(a, b); d > 0 {
					w.Flush()
					time.Sleep(d)
				}
			}
			if a == f.hangChunk && f.hung.CompareAndSwap(false, true) {
				w.Flush()
				time.Sleep(3 * time.Second) // server-side stall
			}
			var sb strings.Builder
			for n := a; n <= b && n <= f.total; n++ {
				if isDate {
					if d, ok := f.articleDate(n); ok {
						fmt.Fprintf(&sb, "%d %s\r\n", n, d.Format(time.RFC1123Z))
					}
				} else {
					fmt.Fprintf(&sb, "%d %s\r\n", n, f.subject(n))
				}
			}
			f.xhdrArts.Add(int64(b - a + 1))
			if xz {
				sendXZ("221", sb.String())
			} else {
				send("221", sb.String())
			}
		case "OVER":
			fmt.Fprint(w, "400 Unrecognized command\r\n")
		case "XOVER", "XZVER":
			xz := strings.EqualFold(cmd[0], "XZVER")
			if xz {
				f.xzReqs.Add(1)
			} else {
				f.plainReads.Add(1)
			}
			var a, b int
			fmt.Sscanf(cmd[1], "%d-%d", &a, &b)
			f.xoverReqs.Add(1)
			hang := f.overHang != 0 && a <= f.overHang && f.overHang <= b && f.overHung.CompareAndSwap(false, true)
			var sb strings.Builder
			for n := a; n <= b && n <= f.total; n++ {
				if hang && n == f.overHang {
					break
				}
				fmt.Fprintf(&sb, "%d\t%s\tposter <p@x>\tSat, 05 Dec 2026 00:00:00 GMT\t<id%d@x>\t\t700000\t5000\r\n", n, f.subject(n), n)
			}
			if hang { // the lines so far, then nothing until the client gives up
				if compress || xz {
					var buf bytes.Buffer
					z := zlib.NewWriter(&buf)
					z.Write([]byte(sb.String()))
					z.Flush()
					if xz {
						fmt.Fprint(w, "224 data follows\r\n")
					} else {
						fmt.Fprint(w, "224 ok [COMPRESS=GZIP]\r\n")
					}
					w.Write(buf.Bytes())
				} else {
					fmt.Fprintf(w, "224 ok\r\n%s", sb.String())
				}
				w.Flush()
				io.Copy(io.Discard, r)
				return
			}
			if xz {
				sendXZ("224", sb.String())
			} else {
				send("224", sb.String())
			}
		case "QUIT":
			fmt.Fprint(w, "205 bye\r\n")
			w.Flush()
			return
		default:
			fmt.Fprint(w, "500 what\r\n")
		}
		w.Flush()
	}
}

func newTestSearch(t *testing.T, f *fakeNNTP) (*DirectSearch, func()) {
	return newTestSearchContext(t, f, context.Background())
}

func newTestSearchContext(t *testing.T, f *fakeNNTP, ctx context.Context) (*DirectSearch, func()) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go f.serve(t, l)
	stop := make(chan struct{})
	go func() { // the pool logs to unbuffered channels
		for {
			select {
			case <-nntpPool.LogChan:
			case <-nntpPool.WarnChan:
			case <-stop:
				return
			}
		}
	}()
	pool, err := nntpPool.New(&nntpPool.Config{
		Host: "127.0.0.1", Port: uint32(l.Addr().(*net.TCPAddr).Port), User: "u", Pass: "p",
		MaxConns: 8, ConnWaitTime: time.Second, IdleTimeout: 30 * time.Second, HealthCheck: true,
		Compression: true,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := New(pool, ctx)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for m := range ds.Log {
			if testing.Verbose() {
				t.Log(m)
			}
		}
	}()
	if err := ds.SetConfig(DirectSearchConfig{Connections: 8, Step: 20000, OverviewTimeout: 5, OverviewRetries: 3,
		BoundariesScannerStep: 1000, BoundariesScannerTolerance: 30}); err != nil {
		t.Fatal(err)
	}
	if err := ds.SwitchToGroup("alt.binaries.test"); err != nil {
		t.Fatal(err)
	}
	return ds, func() { pool.Close(); l.Close(); close(stop) }
}

// shorter hedging and stall times for one test
func quickTimes(t *testing.T, hedge, stall time.Duration) {
	h, s := fastHedge, fastStall
	fastHedge, fastStall = hedge, stall
	t.Cleanup(func() { fastHedge, fastStall = h, s })
}

func checkPost(t *testing.T, nzbs []*nzbparser.Nzb) {
	t.Helper()
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs %+v", len(nzbs), nzbs)
	}
	segs := 0
	for _, fl := range nzbs[0].Files {
		segs += len(fl.Segments)
		if len(fl.Segments) > 0 && fl.Segments[0].Id == "" {
			t.Fatalf("segment without message id: %+v", fl)
		}
	}
	if segs != 5 {
		t.Fatalf("want 5 segments, got %d", segs)
	}
}

func TestFastMessageScanner(t *testing.T) {
	quickTimes(t, 4*time.Second, 20*time.Second)
	cases := []struct {
		name           string
		stop           bool
		noCompress     bool
		xzCaps         bool
		wantCompressed bool
		wantMaxArts    int64
	}{
		// a full scan reads 200,000; chunks in flight when it stops are still answered
		{"outward + early stop", true, false, false, true, 110000},
		{"outward + early stop, server without compression", true, true, false, false, 110000},
		// XFEATURE refused but XZHDR/XZVER in CAPABILITIES: compressed subject
		// and overview reads anyway (issue #16)
		{"outward + early stop, xz-only server", true, false, true, true, 110000},
		{"full scan with a hanging chunk", false, false, false, true, 215000},
		{"full scan, xz-only server", false, false, true, true, 215000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeNNTP()
			f.noCompress = tc.noCompress
			f.xzCaps = tc.xzCaps
			ds, done := newTestSearch(t, f)
			defer done()
			progress := atomic.Int64{}
			nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
				Center: 75000, StopWhenComplete: tc.stop,
			}, func() { progress.Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			checkPost(t, nzbs)
			if got := len(ds.GetMatchedLines()); got != 5 {
				t.Fatalf("got %d matched overview lines, want 5", got)
			}
			a := f.xhdrArts.Load()
			t.Logf("XHDR articles %d, subjects read %d", a, ds.GetLinesRead())
			if a > tc.wantMaxArts {
				t.Fatalf("read %d articles via XHDR, want <= %d", a, tc.wantMaxArts)
			}
			if !tc.stop && ds.GetLinesRead() < uint64(f.total) {
				t.Fatalf("full scan read only %d subjects", ds.GetLinesRead())
			}
			if n := f.compressed.Load(); tc.wantCompressed && n == 0 || !tc.wantCompressed && n != 0 {
				t.Fatalf("%d compressed answers (wantCompressed: %v)", n, tc.wantCompressed)
			}
			if tc.xzCaps {
				if f.xzReqs.Load() == 0 {
					t.Fatal("no XZHDR/XZVER requests on an xz-only server")
				}
				if n := f.plainReads.Load(); n != 0 {
					t.Fatalf("%d plain header/overview reads on an xz-only server, want 0", n)
				}
			}
			if progress.Load() == 0 {
				t.Fatal("no progress reported")
			}
		})
	}
}

// a chunk the server keeps failing is read again in pieces; only the piece
// with the same failing request bounds is given up, the rest is searched
func TestFastScanSplitsFailingChunk(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	f.badChunk = 100001
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if got := ds.GetLinesRead(); got < uint64(f.total)-uint64(fastChunk)/2 {
		t.Fatalf("read %d subjects, want all but one quarter chunk", got)
	}
}

func TestFastQueueSplitsFailingChunk(t *testing.T) {
	chunk := &fastItem{first: 1, last: 1000}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)
	items := q.take(1)
	if len(items) != 1 {
		t.Fatalf("take returned %d items", len(items))
	}
	q.finish(&fastReq{items: items}, make([]bool, len(items)), fmt.Errorf("chunk failed"), func(string) {})

	if !chunk.done {
		t.Fatal("failed parent chunk is still open")
	}
	if len(q.retry) != fastRescueParts {
		t.Fatalf("got %d rescue pieces, want %d", len(q.retry), fastRescueParts)
	}
	wantFirst := uint(1)
	for _, piece := range q.retry {
		if !piece.piece || !piece.queued || piece.done {
			t.Fatalf("invalid rescue piece %+v", piece)
		}
		if piece.first != wantFirst {
			t.Fatalf("piece starts at %d, want %d", piece.first, wantFirst)
		}
		wantFirst = piece.last + 1
	}
	if wantFirst != 1001 {
		t.Fatalf("pieces end at %d, want 1001", wantFirst)
	}
	if q.open != fastRescueParts || q.coverageOpen != fastRescueParts {
		t.Fatalf("coverage after split: open %d coverageOpen %d", q.open, q.coverageOpen)
	}

	for len(q.retry) > 0 {
		batch := q.take(1)
		if len(batch) != 1 {
			t.Fatalf("rescue take returned %d items", len(batch))
		}
		q.finish(&fastReq{items: batch}, []bool{false}, fmt.Errorf("piece failed"), func(string) {})
	}
	if q.failed != fastRescueParts || q.failedArticles != 1000 {
		t.Fatalf("dropped coverage: %d ranges, %d articles", q.failed, q.failedArticles)
	}
	if !q.stopped {
		t.Fatal("queue did not stop after the rescue pieces were given up")
	}
}

// a chunk that never gets an answer is given up after the stall time, nothing waits forever
func TestFastScanAbortsDeadChunk(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 2*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.deadChunk = 100001
	ds, done := newTestSearch(t, f)
	defer done()
	t0 := time.Now()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	t.Logf("done after %s", time.Since(t0).Round(time.Millisecond))
	if time.Since(t0) > 30*time.Second {
		t.Fatal("waited too long for the dead chunk")
	}
}

// a large post far from the center: the coarse probe grid hits it, and the scan goes on
// from there instead of reading everything in between
func TestFastScanProbing(t *testing.T) {
	f := newFakeNNTP()
	f.total = 600000
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 500000, StopWhenComplete: true, ProbeSpacing: 10000, // a probe at 70,000: the post spans 70,010-70,195
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	// outward from 500,000 the scan would read ~860,000 (all) before reaching 70,000
	if a := f.xhdrArts.Load(); a > 250000 {
		t.Fatalf("read %d articles via XHDR: the probe hit did not move the scan", a)
	}
	t.Logf("XHDR articles %d", f.xhdrArts.Load())
}

// phase 2: an overview range that hangs midway is sent again and the NZB is complete
func TestFastOverviewsHedged(t *testing.T) {
	quickTimes(t, 300*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.overHang = 70047
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000, StopWhenComplete: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if f.xoverReqs.Load() < 2 {
		t.Fatalf("hanging overview range was not sent again (%d XOVER)", f.xoverReqs.Load())
	}
}

func TestFastQueueProbeFailureIsNotDroppedCoverage(t *testing.T) {
	probe := &fastItem{first: 1, last: 100, probe: true}
	q := newFastQueue(nil, []*fastItem{probe}, 0)
	items := q.take(1)
	if len(items) != 1 {
		t.Fatalf("take returned %d items", len(items))
	}
	q.finish(&fastReq{items: items}, make([]bool, len(items)), fmt.Errorf("probe failed"), func(string) {})
	if q.failed != 0 {
		t.Fatalf("failed probe counted as dropped coverage: %d", q.failed)
	}
	if q.open != 0 {
		t.Fatalf("probe still open: %d", q.open)
	}

	chunk := &fastItem{first: 1, last: 100}
	q = newFastQueue([]*fastItem{chunk}, nil, 0)
	items = q.take(1)
	q.finish(&fastReq{items: items}, make([]bool, len(items)), fmt.Errorf("chunk failed"), func(string) {})
	if q.failed != 1 {
		t.Fatalf("failed chunk not counted as dropped coverage: %d", q.failed)
	}
}

// cancellation interrupts requests in flight instead of waiting for the stall timeout
func TestFastScanCancellationInterruptsRequests(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 30*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.deadChunk = 100001
	ctx, cancel := context.WithCancel(context.Background())
	ds, done := newTestSearchContext(t, f, ctx)
	defer done()

	finished := make(chan error, 1)
	go func() {
		_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
		finished <- err
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-finished:
		if !errors.Is(err, ErrMessageScannerCancelled) {
			t.Fatalf("scan returned %v, want cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scan was not interrupted by cancellation")
	}
}

func TestFastQueueRequeueWithoutConnectionDoesNotConsumeRetry(t *testing.T) {
	chunk := &fastItem{first: 1, last: 100}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)
	items := q.take(1)
	if len(items) != 1 {
		t.Fatalf("take returned %d items", len(items))
	}
	q.requeue(items)
	if q.failed != 0 || chunk.fails != 0 {
		t.Fatalf("connection failure counted as range failure: failed=%d fails=%d", q.failed, chunk.fails)
	}
	if again := q.take(1); len(again) != 1 || again[0] != chunk {
		t.Fatalf("chunk was not queued again: %+v", again)
	}
}

// connection acquisition errors are retried without dropping coverage, but a
// permanently closed pool must still make the scan fail instead of looping.
func TestFastScanConnectionFailureReturnsError(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	cfg := ds.config
	cfg.Connections = 2
	cfg.OverviewRetries = 1
	if err := ds.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ds.pool.Close()

	t0 := time.Now()
	_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
	if err == nil || errors.Is(err, ErrMessageScannerCancelled) || !strings.Contains(err.Error(), "acquiring a scanning connection") {
		t.Fatalf("scan returned %v, want a connection acquisition error", err)
	}
	if time.Since(t0) > 5*time.Second {
		t.Fatal("connection failure scan took too long")
	}
}

func TestMatchFastSubjectHTMLCleanup(t *testing.T) {
	matcher := newHeaderMatcher("a&b")
	if !matchFastSubject(matcher, []byte(`[1/1] - a&amp;b yEnc (1/1)`)) {
		t.Fatal("HTML-escaped subject did not match")
	}
	if matchFastSubject(matcher, []byte(`[1/1] - noise yEnc (1/1)`)) {
		t.Fatal("noise subject matched")
	}
}

func TestCompletenessRejectsImpossibleCounters(t *testing.T) {
	c := &completeness{posts: map[string]*postFiles{}}
	c.add(`[1/1] - "x.part1.rar" yEnc (0/2)`)
	c.add(`[1/1] - "x.part1.rar" yEnc (3/2)`)
	c.add(`[0/1] - "x.part1.rar" yEnc (1/2)`)
	c.add(`[2/1] - "x.part1.rar" yEnc (2/2)`)
	c.add(`[1/1] - "x.part1.rar" yEnc (1/2)`)
	if c.complete() {
		t.Fatal("impossible counters satisfied completeness")
	}
	c.add(`[1/1] - "x.part1.rar" yEnc (2/2)`)
	if !c.complete() {
		t.Fatal("valid counters did not satisfy completeness")
	}
}

func TestFastQueueProbesDoNotExtendFinishedCoverage(t *testing.T) {
	chunk := &fastItem{first: 1, last: 100}
	probe := &fastItem{first: 50, last: 60, probe: true}
	q := newFastQueue([]*fastItem{chunk}, []*fastItem{probe}, 0)

	probeBatch := q.take(1)
	if len(probeBatch) != 1 || !probeBatch[0].probe {
		t.Fatalf("first batch is not the probe: %+v", probeBatch)
	}
	probeReq := &fastReq{items: probeBatch}
	q.start(probeReq)
	chunkBatch := q.take(1)
	if len(chunkBatch) != 1 || chunkBatch[0].probe {
		t.Fatalf("second batch is not the chunk: %+v", chunkBatch)
	}
	chunkReq := &fastReq{items: chunkBatch}
	q.start(chunkReq)

	if reuse := q.finish(chunkReq, []bool{true}, nil, func(string) {}); !reuse {
		t.Fatal("successful chunk request was not reusable")
	}
	if !q.stopped {
		t.Fatal("queue did not stop after chunk coverage finished")
	}
	if !probeReq.cancelled {
		t.Fatal("unfinished probe was not cancelled")
	}
}

// a hit found by the scan itself (not by a probe) reorders the remaining
// chunks around it, as a probe hit does: the chunks nearest the hit come first.
func TestFastQueueScanHitRecenter(t *testing.T) {
	// 600,000 articles -> 120 chunks, first sorted by distance to center 100,000
	var chunks []*fastItem
	for a := uint(1); a <= 600000; a += fastChunk {
		chunks = append(chunks, &fastItem{first: a, last: a + fastChunk - 1})
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		return absDiff(chunkMid(chunks[i]), 100000) < absDiff(chunkMid(chunks[j]), 100000)
	})
	q := newFastQueue(chunks, nil, 3)

	// consume until the chunk holding the hit article 60,010 has been sent
	for {
		batch := q.take(2)
		for _, it := range batch {
			if it.first <= 60010 && 60010 <= it.last {
				goto sent
			}
		}
	}
sent:
	q.recenter(60010)

	// the remaining chunks now come out in order of their distance to the hit:
	// the post's other chunks (40,001-45,000 and 20,001-25,000) arrive within
	// the first takes, not interleaved with far-side chunks up to article 600,000
	dist := func(it *fastItem) int {
		m := int(chunkMid(it)) - 60010
		return max(m, -m)
	}
	seen := map[uint]bool{}
	lastDist, popped := -1, 0
	for popped < 12 {
		batch := q.take(1)
		if len(batch) == 0 {
			t.Fatal("queue ran dry")
		}
		it := batch[0]
		if d := dist(it); d < lastDist {
			t.Fatalf("chunk %d-%d at distance %d came after distance %d", it.first, it.last, d, lastDist)
		} else {
			lastDist = d
		}
		seen[it.first] = true
		popped++
	}
	if !seen[40001] || !seen[20001] {
		t.Fatalf("post chunks not pulled forward: %v", seen)
	}
}

// TestFastChunkSweep measures scan time and subject traffic at different chunk
// sizes under a latency model fitted from a measured provider (roughly 0.5 s
// fixed per request plus ~61 us per line). Run with NZBLNK_SWEEP=1.
func TestFastChunkSweep(t *testing.T) {
	if os.Getenv("NZBLNK_SWEEP") == "" {
		t.Skip("set NZBLNK_SWEEP=1 to run the chunk-size sweep")
	}
	quickTimes(t, 4*time.Second, 20*time.Second)
	fit := func(lines int) time.Duration {
		return 490*time.Millisecond + time.Duration(lines)*61*time.Microsecond
	}
	for _, spacing := range []int{37, 500, 3000} {
		for _, chunk := range []uint{1000, 2500, 5000, 10000, 20000} {
			f := newFakeNNTP()
			f.hits = map[int]string{}
			post := []struct {
				name string
				segs int
			}{{"secret.part1.rar", 2}, {"secret.part2.rar", 2}, {"secret.par2", 1}}
			n := 70010
			for i, p := range post {
				for s := 1; s <= p.segs; s++ {
					f.hits[n] = fmt.Sprintf(`[%d/3] - "%s" yEnc (%d/%d)`, i+1, p.name, s, p.segs)
					n += spacing
				}
			}
			f.subjectDelay = func(a, b int) time.Duration { return fit(b - a + 1) }
			ds, done := newTestSearch(t, f)
			old := fastSearchChunk
			fastSearchChunk = chunk
			start := time.Now()
			nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
				Center: 75000, StopWhenComplete: true,
			}, func() {})
			elapsed := time.Since(start)
			fastSearchChunk = old
			done()
			if err != nil {
				t.Fatal(err)
			}
			checkPost(t, nzbs)
			t.Logf("post span ~%d, chunk %5d: scan %6.1fs, XHDR reqs %d, articles %d",
				5*spacing, chunk, elapsed.Seconds(), f.xhdrCalls.Load(), f.xhdrArts.Load())
		}
	}
	// full scan: coverage fixed at the whole group, only request count changes
	for _, chunk := range []uint{1000, 2500, 5000, 10000, 20000} {
		f := newFakeNNTP()
		f.subjectDelay = func(a, b int) time.Duration { return fit(b - a + 1) }
		ds, done := newTestSearch(t, f)
		old := fastChunk
		fastChunk = chunk
		start := time.Now()
		_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
			Center: 75000, StopWhenComplete: false,
		}, func() {})
		elapsed := time.Since(start)
		fastChunk = old
		done()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("full scan, chunk %5d: scan %6.1fs, XHDR reqs %d, articles %d",
			chunk, elapsed.Seconds(), f.xhdrCalls.Load(), f.xhdrArts.Load())
	}
}
