package nntpDirectSearch

// FastMessageScanner: a faster alternative to MessageScanner for finding one post.
//
// Phase 1 reads only the Subject header (XHDR, compressed if the connection supports it)
// in chunks ordered by their distance to a start article, usually the one posted at the
// date in the link, and stops as soon as the hits form a complete post. Phase 2 reads the
// full overview lines of the matching articles only and builds the NZBs with the line
// scanner of MessageScanner, so the result is the same.
//
// Measured on one large provider (40 connections): a small post 1.5 h from the date in a
// group with ~12 M articles a day took 309 s with MessageScanner (3.3 GB of overview
// lines) and 11-22 s with FastMessageScanner.

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Tensai75/nntpPool"
	"github.com/Tensai75/nzbparser"
	"github.com/Tensai75/subjectparser"
)

// FastScanOptions controls FastMessageScanner.
type FastScanOptions struct {
	// Center: the article to start from; chunks are read in order of their distance to it
	// (0 = newest first).
	Center uint
	// StopWhenComplete ends the scan as soon as the hits form a complete post.
	StopWhenComplete bool
	// ProbeSpacing > 0: before scanning a large range, all connections read small samples
	// of subjects on a grid with this spacing around Center ("battleship" probing). A
	// large post far from Center is hit within seconds; the scan then continues outward
	// from the hit. Good value: about 5 minutes of the group's volume in articles.
	ProbeSpacing uint
}

// variables only so that tests can shorten them
var (
	fastHedge = 4 * time.Second  // a request without an answer this long is sent again
	fastStall = 20 * time.Second // a request that receives nothing this long fails
	// articles per XHDR request. A request has a large fixed cost on typical
	// providers, but a scan that can stop early wastes whatever the in-flight
	// chunks cover beyond the post - so searches read with small chunks and
	// full scans (which must cover everything anyway) with large ones.
	fastChunk       uint = 5000 // full scans
	fastSearchChunk uint = 2500 // scans that may stop when the post completes
)

const (
	fastDepth     = 2      // XHDR requests pipelined per connection
	fastCopies    = 2      // copies of a request at the same time
	probeSize     = 100    // subjects per probe
	probeMinRange = 250000 // probe only ranges of at least this many articles
	probeMax      = 400    // probes per scan at most
	overviewChunk = 2000   // articles per XOVER request in phase 2
)

// fastItem is one range to read: a chunk of the scan, a probe, or a range of overviews.
type fastItem struct {
	first, last uint
	probe       bool
	piece       bool // part of a chunk that kept failing (not split again)
	done        bool
	queued      bool // waiting to be sent (first time or again after a failure)
	hedged      bool // this attempt already got its extra copy
	fails       int
	reqs        []*fastReq // copies in flight
	sent        time.Time  // when the newest copy was sent
}

// fastReq is one request in flight on one connection.
type fastReq struct {
	items     []*fastItem
	conn      *nntpPool.NNTPConn
	cancelled bool // another copy finished first, or the scan stopped
}

// fastQueue hands out ranges to the workers: copies of slow requests first, then
// probes, then failed ranges, then new chunks in order of distance to the center.
type fastQueue struct {
	mu             sync.Mutex
	cond           *sync.Cond
	items          []*fastItem // chunks, sorted by distance to the center
	next           int         // first chunk in items that may still be unsent
	probes         []*fastItem
	retry          []*fastItem
	open           int  // items not done yet
	coverageOpen   int  // chunks (not probes) whose coverage is not decided yet
	stopped        bool // complete post found, coverage finished, or fatal error
	retries        int
	failed         int
	failedArticles uint64
	inFlight       map[*fastReq]struct{}
}

// fastRescueParts/fastRescueMin: a chunk that keeps failing is split into
// this many pieces (at least fastRescueMin articles each) before its coverage is
// given up. Different request bounds often avoid a broken compressed response or
// a slow backend range.
const (
	fastRescueParts = 4
	fastRescueMin   = 100
)

// splitFastItem returns the range of it as pieces queued for another attempt.
func splitFastItem(it *fastItem) []*fastItem {
	span := int(it.last - it.first + 1)
	size := max(fastRescueMin, (span+fastRescueParts-1)/fastRescueParts)
	var out []*fastItem
	for a := it.first; a <= it.last; {
		remaining := it.last - a + 1
		n := min(uint(size), remaining)
		out = append(out, &fastItem{first: a, last: a + n - 1, piece: true, queued: true})
		if n == remaining {
			break
		}
		a += n
	}
	return out
}

func newFastQueue(items, probes []*fastItem, retries int) *fastQueue {
	q := &fastQueue{items: items, probes: probes, retries: retries, inFlight: map[*fastReq]struct{}{}}
	q.cond = sync.NewCond(&q.mu)
	q.open = len(items) + len(probes)
	q.coverageOpen = len(items)
	for _, it := range items {
		it.queued = true
	}
	for _, it := range probes {
		it.queued = true
	}
	return q
}

// take blocks until up to n ranges can be sent, and returns nil when the scan is over.
func (q *fastQueue) take(n int) []*fastItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.stopped || q.open == 0 {
			return nil
		}
		var batch []*fastItem
		now := time.Now()
		pick := func(it *fastItem) {
			it.queued = false
			it.sent = now
			batch = append(batch, it)
		}
		// a copy of the oldest slow request
		var slow *fastItem
		for r := range q.inFlight {
			for _, it := range r.items {
				if !it.done && !it.hedged && len(it.reqs) < fastCopies && now.Sub(it.sent) > fastHedge && (slow == nil || it.sent.Before(slow.sent)) {
					slow = it
				}
			}
		}
		if slow != nil {
			// one extra copy per attempt: a copy that fails while the other still runs must
			// not start the next one, or a range the server never answers is never given up
			slow.hedged = true
			pick(slow)
		}
		for len(batch) < n {
			it := q.pop()
			if it == nil {
				break
			}
			pick(it)
		}
		if len(batch) > 0 {
			return batch
		}
		// nothing to send now: wait for a request to finish, or for one to become slow
		t := time.AfterFunc(time.Second, func() {
			q.mu.Lock()
			q.cond.Broadcast()
			q.mu.Unlock()
		})
		q.cond.Wait()
		t.Stop()
	}
}

func (q *fastQueue) pop() *fastItem {
	for len(q.probes) > 0 {
		it := q.probes[0]
		q.probes = q.probes[1:]
		if it.queued && !it.done {
			return it
		}
	}
	for len(q.retry) > 0 {
		it := q.retry[0]
		q.retry = q.retry[1:]
		if it.queued && !it.done {
			return it
		}
	}
	for ; q.next < len(q.items); q.next++ {
		if it := q.items[q.next]; it.queued && !it.done {
			q.next++
			return it
		}
	}
	return nil
}

func (q *fastQueue) start(r *fastReq) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.inFlight[r] = struct{}{}
	for _, it := range r.items {
		it.reqs = append(it.reqs, r)
	}
	if q.stopped {
		q.cancel(r)
	}
}

// coverageFinished stops the queue when every real scan chunk has either
// completed or been given up. Probes are only acceleration samples and must not
// keep a scan alive after their coverage has already been read as chunks.
func (q *fastQueue) coverageFinished() {
	if q.coverageOpen != 0 || q.stopped {
		return
	}
	q.stopped = true
	for r := range q.inFlight {
		q.cancel(r)
	}
	q.cond.Broadcast()
}

// cancel interrupts a request in flight (caller holds q.mu); its worker discards the
// connection.
func (q *fastQueue) cancel(r *fastReq) {
	if !r.cancelled {
		r.cancelled = true
		if r.conn != nil && r.conn.Conn != nil {
			r.conn.SetDeadline(time.Now())
			// The worker may not have installed its own read deadline yet and would
			// otherwise overwrite the interrupting deadline. Closing is safe because
			// cancelled requests never return their connection to the reusable pool.
			go r.conn.Conn.Quit()
		}
	}
}

// finish records the end of a request: ok[i] tells whether its i-th range was read
// completely. It returns whether the connection may be reused.
func (q *fastQueue) finish(r *fastReq, ok []bool, err error, log func(string)) (reuse bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	defer q.cond.Broadcast()
	delete(q.inFlight, r)
	for i, it := range r.items {
		for j, x := range it.reqs {
			if x == r {
				it.reqs = append(it.reqs[:j], it.reqs[j+1:]...)
				break
			}
		}
		if it.done {
			continue
		}
		if ok[i] {
			it.done = true
			q.open--
			if !it.probe {
				q.coverageOpen--
			}
			for _, other := range it.reqs { // the slower copies are not needed any more
				q.cancel(other)
			}
			continue
		}
		if len(it.reqs) > 0 || it.queued {
			continue // another copy is still running, or it is already queued again
		}
		if !r.cancelled {
			it.fails++
		}
		if it.fails > q.retries {
			// A range the server keeps failing is first read again in pieces:
			// different bounds produce a different compressed stream and often a
			// different backend request. Only a piece that fails as well is given up.
			if !it.probe && !it.piece && it.last-it.first+1 > fastRescueMin {
				pieces := splitFastItem(it)
				it.done = true
				q.open--
				q.coverageOpen--
				for _, piece := range pieces {
					q.open++
					q.coverageOpen++
					q.retry = append(q.retry, piece)
				}
				log(fmt.Sprintf("Fast scan: splitting articles %d-%d into %d pieces after %d failures: %v", it.first, it.last, len(pieces), it.fails, err))
				continue
			}
			// give the range up and go on: one range the server keeps failing must not cost
			// the whole search. Probes are only an acceleration hint: their articles are
			// still covered by the regular chunks, so they do not count as dropped coverage.
			it.done = true
			q.open--
			if !it.probe {
				q.failed++
				q.failedArticles += uint64(it.last - it.first + 1)
				q.coverageOpen--
			}
			log(fmt.Sprintf("Fast scan: giving up articles %d-%d after %d failures: %v", it.first, it.last, it.fails, err))
			continue
		}
		it.queued = true
		it.hedged = false
		q.retry = append(q.retry, it)
	}
	q.coverageFinished()
	return err == nil && !r.cancelled
}

// stop ends the scan: nothing new is handed out and all requests in flight are cancelled.
func (q *fastQueue) stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stopped = true
	for r := range q.inFlight {
		q.cancel(r)
	}
	q.cond.Broadcast()
}

// recenter orders the chunks not sent yet by their distance to c and drops the remaining
// probes (a probe hit: the post is there).
func (q *fastQueue) recenter(c uint) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range q.probes {
		if it.queued && !it.done {
			it.done = true
			q.open--
		}
	}
	q.probes = nil
	rest := q.items[q.next:]
	sort.SliceStable(rest, func(i, j int) bool { return absDiff(chunkMid(rest[i]), c) < absDiff(chunkMid(rest[j]), c) })
}

// work runs requests until the queue is done. read sends one request for the ranges and
// reports which of them were read completely.
func (ds *DirectSearch) fastWorkers(ctx context.Context, q *fastQueue, depth int, read func(conn *nntpPool.NNTPConn, items []*fastItem, ok []bool) error) {
	var wg sync.WaitGroup
	for range int(ds.config.Connections) {
		wg.Go(func() {
			connFailures := 0
			for {
				items := q.take(depth)
				if items == nil {
					return
				}
				conn, err := ds.scanConn(ctx)
				ok := make([]bool, len(items))
				if err != nil {
					if ctx.Err() != nil {
						q.stop()
						return
					}
					connFailures++
					if connFailures > q.retries {
						ds.reportMessageScannerError(fmt.Errorf("acquiring a scanning connection failed %d times: %w", connFailures, err))
						q.stop()
						return
					}
					q.requeue(items)
					select {
					case <-time.After(time.Second):
					case <-ctx.Done():
						q.stop()
						return
					}
					continue
				}
				connFailures = 0
				r := &fastReq{items: items, conn: conn}
				q.start(r)
				conn.SetReadDeadline(time.Now().Add(fastStall))
				stop := closeOnCancel(ctx, conn)
				err = read(conn, items, ok)
				stop()
				if ctx.Err() != nil {
					q.stop()
				}
				if q.finish(r, ok, err, ds.log) {
					conn.SetDeadline(time.Time{})
				} else {
					conn.SetDeadline(time.Now())
					conn.Close()
				}
				ds.pool.Put(conn)
			}
		})
	}
	wg.Wait()
}

// requeue puts ranges back that could not be sent because no connection was
// available. This is not a failed attempt at reading the range: connection or
// GROUP errors must not consume the per-range retries and drop coverage.
func (q *fastQueue) requeue(items []*fastItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	defer q.cond.Broadcast()
	for _, it := range items {
		if it.done || it.queued || len(it.reqs) > 0 {
			continue
		}
		it.queued = true
		it.hedged = false
		q.retry = append(q.retry, it)
	}
}

// scanConn gets a connection in the current group; GROUP is sent only if the connection
// is in another group.
func (ds *DirectSearch) scanConn(ctx context.Context) (*nntpPool.NNTPConn, error) {
	conn, err := ds.pool.Get(ctx)
	if err != nil {
		return nil, err
	}
	if conn.CurrentGroup() == ds.group {
		return conn, nil
	}
	conn.SetDeadline(time.Now().Add(time.Duration(ds.config.OverviewTimeout) * time.Second))
	stop := closeOnCancel(ctx, conn)
	_, _, _, err = conn.Group(ds.group)
	stop()
	if err != nil {
		conn.SetDeadline(time.Now())
		conn.Close()
		ds.pool.Put(conn)
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// FastMessageScanner searches articles firstMessage..lastMessage of the current group for
// subjects containing header (compared after NormalizeHeader) and returns the matching
// posts as NZBs, like MessageScanner. iterationFunc is called for every subject read.
func (ds *DirectSearch) FastMessageScanner(header string, firstMessage, lastMessage uint, opts FastScanOptions, iterationFunc func()) ([]*nzbparser.Nzb, error) {
	if ds.group == "" {
		return nil, ErrNoGroupSelected
	}
	if firstMessage == 0 || lastMessage == 0 || firstMessage > lastMessage {
		return nil, ErrInvalidMessageRange
	}
	if !ds.messageScannerRunning.CompareAndSwap(false, true) {
		return nil, ErrMessageScannerAlreadyRunning
	}
	defer ds.messageScannerRunning.Store(false)
	if iterationFunc == nil {
		iterationFunc = func() {}
	}
	ctx, cancel := context.WithCancel(ds.ctx)
	defer cancel()
	ms := &messageScanner{
		header:              header,
		ctx:                 ctx,
		ctxCancel:           cancel,
		firstMessage:        firstMessage,
		lastMessage:         lastMessage,
		linesScannerChannel: make(chan string, 10000),
		results:             make(map[string]map[string]nzbparser.NzbFile),
		preselected:         true,
	}
	ms.iterationNotifier = newCallbackNotifier(ctx, iterationFunc)
	defer ms.iterationNotifier.Stop()
	ds.messageScanner = ms

	t0 := time.Now()
	hits, err := ds.fastSubjects(ctx, header, firstMessage, lastMessage, opts)
	if err != nil {
		return nil, err
	}
	ds.log(fmt.Sprintf("Fast scan: %d subjects read, %d hits, %s", ms.messagesRead.Load(), len(hits), time.Since(t0).Round(time.Millisecond)))
	if len(hits) == 0 {
		return nil, nil
	}
	if err := ds.fastOverviews(ctx, hits); err != nil {
		return nil, err
	}
	return ms.nzbs(), nil
}

// phase 1: subjects
func (ds *DirectSearch) fastSubjects(ctx context.Context, header string, first, last uint, opts FastScanOptions) (map[uint]struct{}, error) {
	center := opts.Center
	if center < first || center > last {
		center = last
	}
	chunkSize := fastChunk
	if opts.StopWhenComplete {
		chunkSize = fastSearchChunk
	}
	var chunks []*fastItem
	for a := first; a <= last; a += chunkSize {
		chunks = append(chunks, &fastItem{first: a, last: min(a+chunkSize-1, last)})
		if a+chunkSize < a { // overflow
			break
		}
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		return absDiff(chunkMid(chunks[i]), center) < absDiff(chunkMid(chunks[j]), center)
	})
	var probes []*fastItem
	if opts.ProbeSpacing > 0 && last-first+1 >= probeMinRange {
		for k := uint(1); len(probes) < probeMax; k++ {
			added := false
			if d := k * opts.ProbeSpacing; d <= center-first {
				probes = append(probes, &fastItem{first: center - d, last: min(center-d+probeSize-1, last), probe: true})
				added = true
			}
			if d := k * opts.ProbeSpacing; center+d <= last {
				probes = append(probes, &fastItem{first: center + d, last: min(center+d+probeSize-1, last), probe: true})
				added = true
			}
			if !added {
				break
			}
		}
	}
	q := newFastQueue(chunks, probes, int(ds.config.OverviewRetries))
	var mu sync.Mutex
	hits := map[uint]struct{}{}
	posts := &completeness{posts: map[string]*postFiles{}}
	recentered := false
	ms := ds.messageScanner

	ds.fastWorkers(ctx, q, fastDepth, func(conn *nntpPool.NNTPConn, items []*fastItem, ok []bool) error {
		matcher := newHeaderMatcher(header)
		ranges := make([][2]int, len(items))
		for i, it := range items {
			ranges[i] = [2]int{int(it.first), int(it.last)}
		}
		lines := 0
		results, callErr := conn.HeaderLinesPipelinedDetailed("Subject", ranges, func(i, n int, v []byte) error {
			if lines++; lines%500 == 0 {
				conn.SetReadDeadline(time.Now().Add(fastStall))
			}
			ms.messagesRead.Add(1)
			ms.bytesRead.Add(uint64(len(v)))
			ms.iterationNotifier.Enqueue()
			if !matchFastSubject(matcher, v) {
				return nil
			}
			mu.Lock()
			defer mu.Unlock()
			if _, seen := hits[uint(n)]; seen {
				return nil
			}
			hits[uint(n)] = struct{}{}
			posts.add(fastSubjectString(v))
			// The first hit orders the remaining chunks around it, a probe hit
			// and a scan hit alike: with the post found, the chunks near it are
			// the ones most likely to hold the rest of it.
			if !recentered {
				recentered = true
				if items[i].probe {
					ds.log(fmt.Sprintf("Fast scan: probe hit at article %d", n))
				} else {
					ds.log(fmt.Sprintf("Fast scan: scan hit at article %d", n))
				}
				go q.recenter(uint(n))
			}
			if opts.StopWhenComplete && posts.complete() {
				go q.stop()
			}
			return nil
		})
		if callErr != nil {
			return callErr
		}
		var firstErr error
		for i, err := range results {
			if err == nil {
				ok[i] = true
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	})
	if lastErr := ms.lastError.Load(); lastErr != nil {
		return nil, lastErr.(error)
	}
	if ctx.Err() != nil {
		return nil, ErrMessageScannerCancelled
	}
	ms.droppedRanges.Store(int64(q.failed))
	totalArticles := uint64(last - first + 1)
	if q.failedArticles*2 > totalArticles {
		return nil, ErrRetrievingMessageOverview(first, last, fmt.Errorf("%d of %d articles unread after %d ranges failed", q.failedArticles, totalArticles, q.failed))
	}
	return hits, nil
}

// phase 2: the overview lines of the hits, built into NZBs by the line scanner
func (ds *DirectSearch) fastOverviews(ctx context.Context, hits map[uint]struct{}) error {
	nums := make([]uint, 0, len(hits))
	for n := range hits {
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	var ranges []*fastItem
	for _, n := range nums { // ranges of at most overviewChunk articles, gaps included
		if len(ranges) > 0 && n-ranges[len(ranges)-1].first < overviewChunk {
			ranges[len(ranges)-1].last = n
			continue
		}
		ranges = append(ranges, &fastItem{first: n, last: n})
	}
	ms := ds.messageScanner
	for range 5 {
		ms.linesScannerWG.Go(ds.lineScanner)
	}
	q := newFastQueue(ranges, nil, int(ds.config.OverviewRetries))
	var mu sync.Mutex
	seen := map[uint]struct{}{} // a line that arrives twice (two copies) is used once
	ds.fastWorkers(ctx, q, 1, func(conn *nntpPool.NNTPConn, items []*fastItem, ok []bool) error {
		lines := 0
		var batch []string
		err := conn.OverviewLines(int(items[0].first), int(items[0].last), func(l []byte) error {
			if lines++; lines%500 == 0 {
				conn.SetReadDeadline(time.Now().Add(fastStall))
			}
			n, err := strconv.ParseUint(string(l[:max(0, indexTab(l))]), 10, 64)
			if err != nil {
				return nil
			}
			if _, hit := hits[uint(n)]; hit {
				batch = append(batch, string(l))
			}
			return nil
		})
		if err != nil {
			return err
		}
		ok[0] = true
		mu.Lock()
		defer mu.Unlock()
		for _, l := range batch {
			n, _ := strconv.ParseUint(l[:indexTab([]byte(l))], 10, 64)
			if _, dup := seen[uint(n)]; dup {
				continue
			}
			seen[uint(n)] = struct{}{}
			select {
			case ms.linesScannerChannel <- l:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	close(ms.linesScannerChannel)
	ms.linesScannerWG.Wait()
	if lastErr := ms.lastError.Load(); lastErr != nil {
		return lastErr.(error)
	}
	if ctx.Err() != nil {
		return ErrMessageScannerCancelled
	}
	if q.failed > 0 {
		return ErrRetrievingMessageOverview(ranges[0].first, ranges[len(ranges)-1].last, fmt.Errorf("%d of %d ranges failed", q.failed, len(ranges)))
	}
	return nil
}

// nzbs collects the results of the line scanner, as MessageScanner does.
func (ms *messageScanner) nzbs() []*nzbparser.Nzb {
	var out []*nzbparser.Nzb
	for _, hit := range ms.results {
		nzb := &nzbparser.Nzb{}
		for _, f := range hit {
			nzb.Files = append(nzb.Files, f)
		}
		nzbparser.MakeUnique(nzb)
		nzbparser.ScanNzbFile(nzb)
		sort.Sort(nzb.Files)
		for id := range nzb.Files {
			sort.Sort(nzb.Files[id].Segments)
		}
		out = append(out, nzb)
	}
	return out
}

// fastSubjectString applies the same cleanup as the overview line scanner so
// completeness tracking and cross-group narrowing understand escaped or mangled
// subjects, not just the final NZB parser.
func fastSubjectString(subject []byte) string {
	text := string(subject)
	if bytes.ContainsRune(subject, '&') || !utf8.Valid(subject) {
		text = html.UnescapeString(strings.ToValidUTF8(text, ""))
	}
	return text
}

// matchFastSubject applies the fast normalized match first and retries with
// the same HTML/UTF-8 cleanup as the classic line scanner only when the raw
// subject can contain entities or invalid UTF-8. This keeps the common scan
// allocation-free without making the fast prefilter narrower than the classic one.
func matchFastSubject(matcher *headerMatcher, subject []byte) bool {
	if matcher.match(subject) {
		return true
	}
	if !bytes.ContainsRune(subject, '&') && utf8.Valid(subject) {
		return false
	}
	clean := html.UnescapeString(strings.ToValidUTF8(string(subject), ""))
	return matcher.match([]byte(clean))
}

// completeness tracks the file and segment counters of the hits ("[3/13]", "(12/40)").
type completeness struct {
	posts map[string]*postFiles
}

type postFiles struct {
	totalFiles int
	files      map[string]*fileSegs
}

type fileSegs struct {
	total int
	segs  map[int]struct{}
}

func (c *completeness) add(subject string) {
	s, err := subjectparser.Parse(subject)
	if err != nil || s.TotalFiles == 0 || s.TotalSegments == 0 {
		return // without counters completeness cannot be judged
	}
	if s.File < 1 || s.File > s.TotalFiles || s.Segment < 1 || s.Segment > s.TotalSegments {
		return // impossible counters must not satisfy completeness
	}
	key := s.Header + "\x00" + strconv.Itoa(s.TotalFiles)
	p := c.posts[key]
	if p == nil {
		p = &postFiles{totalFiles: s.TotalFiles, files: map[string]*fileSegs{}}
		c.posts[key] = p
	}
	fk := s.Filename + "\x00" + strconv.Itoa(s.File)
	f := p.files[fk]
	if f == nil {
		f = &fileSegs{total: s.TotalSegments, segs: map[int]struct{}{}}
		p.files[fk] = f
	}
	f.segs[s.Segment] = struct{}{}
}

// complete reports whether one post has all its files with all their segments.
func (c *completeness) complete() bool {
	for _, p := range c.posts {
		if len(p.files) < p.totalFiles {
			continue
		}
		ok := true
		for _, f := range p.files {
			if len(f.segs) < f.total {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func absDiff(a, b uint) uint {
	if a > b {
		return a - b
	}
	return b - a
}

func chunkMid(c *fastItem) uint { return c.first + (c.last-c.first)/2 }

func indexTab(b []byte) int {
	for i, c := range b {
		if c == '\t' {
			return i
		}
	}
	return -1
}
