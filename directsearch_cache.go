package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Tensai75/nntp"
	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nntpPool"
	"github.com/Tensai75/nzbparser"
	"github.com/Tensai75/subjectparser"
)

// defaultAcquireTimeout bounds how long a fetch worker waits for a pooled
// connection. Legitimate waits are on the order of a block transfer; when
// the server stops answering, connections may never come back (or new ones
// never get established), so the wait is capped to keep the scan from
// hanging forever.
const defaultAcquireTimeout = 2 * time.Minute

// stallTimeout bounds how long the scan may go without any activity before
// it is canceled as a safety net against uninterruptible network stalls.
const stallTimeout = 5 * time.Minute

// stagingMaxAge is the age after which abandoned temp files in the cache
// staging directory are removed. Anything newer may belong to an in-progress
// scan of another process and is never touched.
const stagingMaxAge = 24 * time.Hour

// articleNumber extracts the leading message number of a raw overview line.
// Returns 0 when the line does not start with a number.
func articleNumber(line string) uint {
	numStr, _, found := strings.Cut(line, "\t")
	if !found {
		return 0
	}
	num, err := strconv.ParseUint(numStr, 10, 64)
	if err != nil {
		return 0
	}
	return uint(num)
}

// advisoryDate extracts the date of the last valid overview line as UTC
// YYYYMMDD. It is advisory metadata only - article dates are not ordered, so
// this is neither the newest date nor any kind of expiry clock. Lines are
// probed in reverse because the last line is normally valid, making this a
// single parse in the common case.
func advisoryDate(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		overview, err := nntp.ParseOverviewLine(lines[i])
		if err != nil {
			continue
		}
		if overview.Date.IsZero() {
			continue
		}
		return overview.Date.UTC().Format("20060102")
	}
	return "00000000"
}

// cachedScan holds the state of one cached message scan.
type cachedScan struct {
	ctx            context.Context
	ctxCancel      context.CancelFunc
	pool           nntpPool.ConnectionPool
	group          string
	backend        cacheBackend
	serverKey      string
	groupKey       string
	ttl            time.Duration
	header         string
	headerNorm     []byte
	headerRawLower []byte
	connections    uint
	retries        uint
	timeout        time.Duration
	acquireTimeout time.Duration

	// scan window, set at the start of run
	scanFirst uint64
	scanLast  uint64

	linesChan       chan string
	results         map[string]map[string]nzbparser.NzbFile
	resultsMutex    sync.Mutex
	reportErrorOnce sync.Once
	lastError       atomic.Value

	messagesRead atomic.Uint64
	bytesRead    atomic.Uint64
	cachedRead   atomic.Uint64
	// compressOK reports whether compressed overview requests are usable -
	// false once one was refused or failed, so later block fetches skip it
	compressOK atomic.Bool
	// matchedLines collects the raw overview lines that produced results -
	// they are what the result cache stores and replays
	matchedLines      []string
	matchedLinesMutex sync.Mutex
	// activity ticks on any transfer/replay/dispatch progress and drives
	// the stall watchdog - unlike messagesRead it also advances for
	// out-of-window lines of rounded-out block fetches
	activity  atomic.Uint64
	iteration func()
}

func newCachedScan(ctx context.Context, pool nntpPool.ConnectionPool, group string, backend cacheBackend, serverKey string, groupKey string, ttl time.Duration, header string, connections uint, retries uint, timeoutSeconds uint, compression bool, iterationFunc func()) *cachedScan {
	scanCtx, cancel := context.WithCancel(ctx)
	if iterationFunc == nil {
		iterationFunc = func() {}
	}
	scan := &cachedScan{
		ctx:            scanCtx,
		ctxCancel:      cancel,
		pool:           pool,
		group:          group,
		backend:        backend,
		serverKey:      serverKey,
		groupKey:       groupKey,
		ttl:            ttl,
		header:         header,
		headerNorm:     nntpDirectSearch.NormalizeHeader([]byte(header), nil),
		headerRawLower: bytes.ToLower([]byte(header)),
		connections:    connections,
		retries:        retries,
		timeout:        time.Duration(timeoutSeconds) * time.Second,
		acquireTimeout: defaultAcquireTimeout,
		linesChan:      make(chan string, 10000),
		results:        make(map[string]map[string]nzbparser.NzbFile),
		iteration:      iterationFunc,
	}
	scan.compressOK.Store(compression)
	return scan
}

func (ms *cachedScan) reportError(err error) {
	if err == nil {
		return
	}
	ms.reportErrorOnce.Do(func() {
		ms.lastError.Store(err)
		ms.ctxCancel()
	})
}

// countMessage advances the processed-message counters and progress callback.
func (ms *cachedScan) countMessage() {
	ms.messagesRead.Add(1)
	ms.activity.Add(1)
	ms.iteration()
}

// normalizedContains matches headers and subjects after the same normalization
// used by nntpDirectSearch: ASCII lower case, non-ASCII bytes dropped and
// whitespace collapsed.
func normalizedContains(text string, needle []byte) bool {
	return len(needle) > 0 && bytes.Contains(nntpDirectSearch.NormalizeHeader([]byte(text), nil), needle)
}

func (ms *cachedScan) normalizedScanContainsRaw(text string) bool {
	if len(ms.headerNorm) > 0 {
		return normalizedContains(text, ms.headerNorm)
	}
	if len(ms.headerRawLower) == 0 {
		return true // preserve strings.Contains(text, "") for an empty header
	}
	return bytes.Contains(bytes.ToLower([]byte(text)), ms.headerRawLower)
}

// normalizedScanContains is normalizedContains with the original Unicode-aware
// lowercase match as fallback for headers that normalize to nothing. Entity-
// escaped or invalid UTF-8 text gets the same cleanup as the line parser.
func (ms *cachedScan) normalizedScanContains(text string) bool {
	if ms.normalizedScanContainsRaw(text) {
		return true
	}
	if !strings.Contains(text, "&") && utf8.ValidString(text) {
		return false
	}
	return ms.normalizedScanContainsRaw(html.UnescapeString(strings.ToValidUTF8(text, "")))
}

// lineScanner mirrors nntpDirectSearch's message processing: parse the
// overview line, match the subject and collect results per release.
func (ms *cachedScan) lineScanner() {
	for line := range ms.linesChan {
		overview, err := nntp.ParseOverviewLine(line)
		if err != nil {
			Log.Debug("Failed to parse message line %q: %v", line, err)
			ms.countMessage()
			continue
		}
		subject := html.UnescapeString(strings.ToValidUTF8(overview.Subject, ""))
		if ms.normalizedScanContains(subject) {
			if parsed, err := subjectparser.Parse(subject); err == nil {
				ms.addResult(overview, parsed)
				ms.matchedLinesMutex.Lock()
				ms.matchedLines = append(ms.matchedLines, line)
				ms.matchedLinesMutex.Unlock()
			}
		}
		ms.countMessage()
	}
}

func (ms *cachedScan) addResult(overview nntp.MessageOverview, subject subjectparser.Subject) {
	var date int64
	if date = overview.Date.Unix(); date < 0 {
		date = 0
	}
	poster := strings.ToValidUTF8(overview.From, "")
	escapedGroup := html.EscapeString(ms.group)
	headerHash := nntpDirectSearch.GetMD5Hash(subject.Header + poster + strconv.Itoa(subject.TotalFiles))
	fileHash := nntpDirectSearch.GetMD5Hash(headerHash + subject.Filename + strconv.Itoa(subject.File) + strconv.Itoa(subject.TotalSegments))
	ms.resultsMutex.Lock()
	defer ms.resultsMutex.Unlock()
	if _, ok := ms.results[headerHash]; !ok {
		ms.results[headerHash] = make(map[string]nzbparser.NzbFile)
	}
	if _, ok := ms.results[headerHash][fileHash]; !ok {
		ms.results[headerHash][fileHash] = nzbparser.NzbFile{
			Groups:       []string{escapedGroup},
			Subject:      subject.Subject,
			Poster:       poster,
			Number:       subject.File,
			Filename:     subject.Filename,
			Basefilename: subject.Basefilename,
		}
	}
	file := ms.results[headerHash][fileHash]
	if file.Groups[len(file.Groups)-1] != escapedGroup {
		file.Groups = append(file.Groups, escapedGroup)
	}
	if subject.Segment == 1 {
		file.Subject = subject.Subject
	}
	if int(date) > file.Date {
		file.Date = int(date)
	}
	file.Segments = append(file.Segments, nzbparser.NzbSegment{
		Number: subject.Segment,
		Id:     html.EscapeString(strings.Trim(overview.MessageId, "<>")),
		Bytes:  overview.Bytes,
	})
	ms.results[headerHash][fileHash] = file
}

// dispatchLine applies the same cheap pre-filter the library uses before the
// expensive parse: only lines containing the needle reach the line scanners.
func (ms *cachedScan) dispatchLine(line string) {
	if ms.normalizedScanContains(line) {
		select {
		case <-ms.ctx.Done():
		case ms.linesChan <- line:
		}
	} else {
		ms.countMessage()
	}
}

// dispatchStaged commits a fully validated block of lines to the scanner
// pipeline. Lines outside the scan window are dropped here - they were only
// transferred to fill the cache block and never count toward progress or
// results. Unparseable lines (article number 0) pass through like in the
// original scanner.
func (ms *cachedScan) dispatchStaged(lines []string, fromCache bool) {
	for _, line := range lines {
		if ms.ctx.Err() != nil {
			return
		}
		if num := articleNumber(line); num != 0 && (uint64(num) < ms.scanFirst || uint64(num) > ms.scanLast) {
			continue
		}
		if fromCache {
			ms.cachedRead.Add(1)
		}
		ms.dispatchLine(line)
	}
}

// scanGzLines reads a complete gzip stream into memory. Any corruption,
// truncation or trailing garbage surfaces as an error so callers can treat
// the object as a cache miss instead of committing partial results. The
// memory footprint is bounded by the fixed block size.
func (ms *cachedScan) scanGzLines(r io.Reader) ([]string, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	scanner := bufio.NewScanner(gz)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	// a valid block object holds at most one overview line per article of the
	// fixed block range and a few megabytes in total. Objects beyond these
	// bounds cannot have come from a real scan - without the caps a corrupt or
	// malicious object could expand to unbounded memory during replay.
	var lines []string
	var total int
	for scanner.Scan() {
		line := scanner.Text()
		total += len(line)
		if len(lines) >= int(cacheBlockSize) || total > 64*1024*1024 {
			return nil, fmt.Errorf("cache object exceeds the maximum block content size")
		}
		lines = append(lines, line)
		ms.activity.Add(1)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}

// replayObject stages one cache object and, only after the whole gzip stream
// validated, commits its in-window lines to the pipeline.
func (ms *cachedScan) replayObject(obj cacheObject) error {
	rc, err := ms.backend.open(ms.ctx, obj)
	if err != nil {
		return err
	}
	defer rc.Close()
	lines, err := ms.scanGzLines(rc)
	if err != nil {
		// the object content failed validation - since objects are immutable
		// it can never become valid again, so drop it best effort. Open
		// errors above do not delete: they may be transient backend trouble.
		if derr := ms.backend.delete(ms.ctx, obj); derr != nil {
			Log.Debug("Failed to delete corrupt cache object '%s': %v", obj.key, derr)
		}
		return err
	}
	ms.dispatchStaged(lines, true)
	return nil
}

// publishBlock writes the validated lines of a completed block to a gzipped
// staging file and hands it to the backend for atomic publication. Failure
// here never fails the scan - the caller only warns - because the results
// were already committed from the staged in-memory copy.
func (ms *cachedScan) publishBlock(block uint64, dateStr string, lines []string) error {
	if err := os.MkdirAll(ms.backend.stagingDir(), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(ms.backend.stagingDir(), ".fetch-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	gz := gzip.NewWriter(tmp)
	writeErr := func() error {
		for _, line := range lines {
			if _, err := gz.Write([]byte(line + "\n")); err != nil {
				return err
			}
		}
		if err := gz.Close(); err != nil {
			return err
		}
		return tmp.Close()
	}()
	if writeErr != nil {
		gz.Close()
		tmp.Close()
		os.Remove(tmpPath)
		return writeErr
	}
	_, err = ms.backend.publish(ms.ctx, ms.serverKey, ms.groupKey, block, dateStr, tmpPath)
	return err
}

// fetchBlock downloads one block with retries.
func (ms *cachedScan) fetchBlock(block uint64) {
	var lastErr error
	for attempt := uint(0); attempt <= ms.retries; attempt++ {
		if ms.ctx.Err() != nil {
			return
		}
		if err := ms.fetchBlockOnce(block); err != nil {
			lastErr = err
			Log.Debug("Overview fetch for block %d failed (attempt %d/%d): %v", block, attempt+1, ms.retries+1, err)
			continue
		}
		return
	}
	first, last, _ := blockRange(block)
	ms.reportError(fmt.Errorf("failed to retrieve message overview for range %d-%d after %d attempts: %v", first, last, ms.retries+1, lastErr))
}

// fetchBlockOnce fetches one block in a single OVER request. When the block
// is fully inside the group's current low/high bounds it is cacheable and
// transferred completely - including articles outside the scan window - then
// published. Otherwise only its intersection with the scan window is
// transferred and nothing is published: the block contains the high-water
// mark or the low edge and later articles could still appear in it. Lines
// are staged in memory and committed only after the NNTP response completed
// with a valid terminator, so a failed attempt never leaves partial results.
func (ms *cachedScan) fetchBlockOnce(block uint64) error {
	first, last, err := blockRange(block)
	if err != nil {
		return err
	}
	conn, err := ms.getConn()
	if err != nil {
		return err
	}
	// select the group on every acquired connection - pooled connections
	// keep no group state between users
	var low, high int
	if err := ms.callWithTimeout(conn, 3*ms.timeout, func() error {
		var err error
		_, low, high, err = conn.Group(ms.group)
		return err
	}); err != nil {
		return err
	}

	cacheable := low >= 1 && high >= 1 && first >= uint64(low) && last <= uint64(high)
	fetchFirst, fetchLast := first, last
	if !cacheable {
		fetchFirst = max(first, ms.scanFirst)
		fetchLast = min(last, ms.scanLast)
		if fetchFirst > fetchLast {
			// no intersection with the scan window - cannot happen
			// for scheduled blocks, but never fetch garbage
			ms.pool.Put(conn)
			return nil
		}
	}

	var reader *bufio.Reader
	compressed := false
	if err := ms.callWithTimeout(conn, 3*ms.timeout, func() error {
		var err error
		if ms.compressOK.Load() {
			reader, err = conn.OverviewReaderCompressed(int(fetchFirst), int(fetchLast))
			if err == nil {
				compressed = true
				return nil
			}
			// Any compressed-request failure disables compression for this scan.
			// A clean NNTP refusal leaves the connection synchronized, so plain
			// OVER can be retried immediately. A stream-level failure may leave
			// unread response bytes behind; drop that conn via the caller's error
			// path and let the retry use an uncompressed request on a fresh conn.
			ms.compressOK.Store(false)
			var nntpErr nntp.Error
			if !errors.As(err, &nntpErr) {
				return err
			}
		}
		reader, err = conn.OverviewReader(int(fetchFirst), int(fetchLast))
		return err
	}); err != nil {
		return err
	}
	largeReader := bufio.NewReaderSize(reader, 128*1024)

	resultChan := make(chan readResult, 1)
	done := make(chan struct{})
	go func(r *bufio.Reader, out chan<- readResult, stop <-chan struct{}) {
		defer close(out)
		for {
			line, err := r.ReadString('\n')
			ms.bytesRead.Add(uint64(len(line)))
			ms.activity.Add(1)
			trimmedLine := strings.TrimSpace(line)
			select {
			case <-stop:
				return
			case out <- readResult{line: trimmedLine, err: err}:
			}
			// terminate on NNTP terminator/empty line so the connection can be reused
			if err != nil || trimmedLine == "." || trimmedLine == "" {
				return
			}
		}
	}(largeReader, resultChan, done)
	defer close(done)

	timer := time.NewTimer(ms.timeout)
	stopTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	defer stopTimer()

	var lines []string
transfer:
	for {
		timer.Reset(ms.timeout)
		select {
		case <-ms.ctx.Done():
			go ms.releaseChunkConn(conn, resultChan)
			return ms.ctx.Err()
		case result, ok := <-resultChan:
			stopTimer()
			if !ok || result.err != nil {
				if compressed {
					ms.compressOK.Store(false)
				}
				conn.Close()
				ms.pool.Put(conn)
				if !ok {
					return fmt.Errorf("connection closed while reading overview")
				}
				return result.err
			}
			if result.line == "." || result.line == "" {
				// completed response with valid terminator
				ms.pool.Put(conn)
				break transfer
			}
			lines = append(lines, result.line)
		case <-timer.C:
			if compressed {
				ms.compressOK.Store(false)
			}
			go ms.releaseChunkConn(conn, resultChan)
			return fmt.Errorf("overview reader timeout for range %d-%d", fetchFirst, fetchLast)
		}
	}

	// commit staged lines first - publication is best effort afterwards
	ms.dispatchStaged(lines, false)
	if cacheable {
		if err := ms.publishBlock(block, advisoryDate(lines), lines); err != nil {
			Log.Warn("Failed to publish cache block %d: %v", block, err)
		}
	}
	return nil
}

// getConn retrieves a pooled connection with a bounded wait. The pool
// context intentionally has no cancel attached: pool.Get closes the whole
// pool when its context is done. If the caller gives up waiting but the
// abandoned Get still delivers a connection, it is returned to the pool
// instead of being leaked.
func (ms *cachedScan) getConn() (*nntpPool.NNTPConn, error) {
	type getResult struct {
		conn *nntpPool.NNTPConn
		err  error
	}
	// buffered so the result is always delivered into the channel: with an
	// unbuffered channel a fast pool answer could arrive before the caller
	// reached its own select, hit the default branch and go back to the pool
	// while the caller stalled for the full acquire timeout
	resultChan := make(chan getResult, 1)
	go func() {
		conn, err := ms.pool.Get(context.WithoutCancel(ms.ctx))
		resultChan <- getResult{conn: conn, err: err}
	}()
	// when the caller stops waiting, the delivery happens anyway once the
	// pool answers - the reaper returns that connection to the pool. It runs
	// in its own goroutine because the pool may never answer at all.
	reclaim := func() {
		go func() {
			if result := <-resultChan; result.conn != nil {
				ms.pool.Put(result.conn)
			}
		}()
	}
	timer := time.NewTimer(ms.acquireTimeout)
	defer timer.Stop()
	select {
	case result := <-resultChan:
		return result.conn, result.err
	case <-ms.ctx.Done():
		reclaim()
		return nil, ms.ctx.Err()
	case <-timer.C:
		reclaim()
		return nil, fmt.Errorf("timeout waiting for a pooled connection")
	}
}

// callWithTimeout runs a blocking NNTP command in a goroutine and waits for
// its result. On timeout or cancellation the connection is released
// asynchronously (see releaseStalledConn). conn.Group and conn.OverviewReader
// do bare ReadString calls without any deadline, so a server that stops
// answering would otherwise stall the scan forever. The connection is
// unusable after a timeout either way.
func (ms *cachedScan) callWithTimeout(conn *nntpPool.NNTPConn, timeout time.Duration, fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			// the command already finished - the conn carries no in-flight
			// read, so closing it cannot race inside the nntp lib
			conn.Close()
			ms.pool.Put(conn)
		}
		return err
	case <-ms.ctx.Done():
		go ms.releaseStalledConn(done, conn)
		return ms.ctx.Err()
	case <-timer.C:
		go ms.releaseStalledConn(done, conn)
		return fmt.Errorf("nntp command timeout after %v", timeout)
	}
}

// releaseStalledConn closes the connection of an abandoned command
// goroutine, then waits for it to finish and returns the slot to the pool.
// Closing first is safe (the pool's Close performs no reads) and is what
// unblocks a goroutine parked in a socket read on a dead server - without
// it the goroutine would leak until the server drops the connection.
func (ms *cachedScan) releaseStalledConn(done <-chan error, conn *nntpPool.NNTPConn) {
	conn.Close()
	<-done
	ms.pool.Put(conn)
}

type readResult struct {
	line string
	err  error
}

// releaseChunkConn is the read-loop variant of releaseStalledConn: it
// closes the connection (unblocking a read parked on a dead server), drains
// resultChan until the overview reader goroutine exits (it closes the
// channel on return), then returns the slot to the pool.
func (ms *cachedScan) releaseChunkConn(conn *nntpPool.NNTPConn, resultChan <-chan readResult) {
	conn.Close()
	for range resultChan {
	}
	ms.pool.Put(conn)
}

// run executes the scan over [firstMessage, lastMessage], replaying at most
// one validated object per covered block and fetching the rest from the
// server.
func (ms *cachedScan) run(firstMessage uint, lastMessage uint) ([]*nzbparser.Nzb, error) {

	ms.scanFirst = uint64(firstMessage)
	ms.scanLast = uint64(lastMessage)

	// start line scanners
	var lineWG sync.WaitGroup
	for range 5 {
		lineWG.Go(func() {
			ms.lineScanner()
		})
	}

	// stall watchdog - cancel the scan if no transfer/replay/dispatch
	// activity happens for stallTimeout. Guards against stalls that cannot
	// be interrupted directly, e.g. a worker stuck inside the connection
	// pool. Activity includes out-of-window lines of rounded-out block
	// fetches, so a large boundary transfer cannot be mistaken for a stall.
	watchdogStop := make(chan struct{})
	var watchdogOnce sync.Once
	stopWatchdog := func() { watchdogOnce.Do(func() { close(watchdogStop) }) }
	defer stopWatchdog()
	go func() {
		var last uint64
		timer := time.NewTimer(stallTimeout)
		defer timer.Stop()
		for {
			select {
			case <-watchdogStop:
				return
			case <-ms.ctx.Done():
				return
			case <-timer.C:
				current := ms.activity.Load()
				if current == last {
					ms.reportError(fmt.Errorf("scan made no progress for %v - aborting as stalled", stallTimeout))
					return
				}
				last = current
				timer.Reset(stallTimeout)
			}
		}
	}()

	// list the cache - on failure treat it as empty and scan uncached
	now := time.Now()
	var selected map[uint64]cacheObject
	objects, err := ms.backend.listGroup(ms.ctx, ms.serverKey, ms.groupKey)
	if err != nil {
		Log.Warn("Failed to list cache objects: %v - scanning without cache", err)
		selected = make(map[uint64]cacheObject)
	} else {
		selected = selectObjects(objects, ms.ttl, now)
	}

	firstBlock := blockOf(ms.scanFirst)
	lastBlock := blockOf(ms.scanLast)
	workerCount := 2 * max(uint64(ms.connections), 1)

	// phase 1 - replay cached blocks in parallel; failures are collected
	// for re-fetching, never partially committed
	var replayWG sync.WaitGroup
	limiter := make(chan struct{}, workerCount)
	var missMutex sync.Mutex
	refetch := make(map[uint64]bool)
replay:
	for block := firstBlock; block <= lastBlock; block++ {
		obj, ok := selected[block]
		if !ok {
			continue
		}
		select {
		case <-ms.ctx.Done():
			break replay
		case limiter <- struct{}{}:
			replayWG.Go(func() {
				defer func() { <-limiter }()
				if err := ms.replayObject(obj); err != nil {
					if ms.ctx.Err() != nil {
						return
					}
					Log.Warn("Failed to read cache object '%s': %v - the block will be re-fetched", obj.key, err)
					missMutex.Lock()
					refetch[block] = true
					missMutex.Unlock()
				}
			})
		}
	}
	replayWG.Wait()

	// phase 2 - fetch missing blocks in parallel
	var fetchWG sync.WaitGroup
fetch:
	for block := firstBlock; block <= lastBlock; block++ {
		if _, cached := selected[block]; cached && !refetch[block] {
			continue
		}
		select {
		case <-ms.ctx.Done():
			break fetch
		case limiter <- struct{}{}:
			fetchWG.Go(func() {
				defer func() { <-limiter }()
				ms.fetchBlock(block)
			})
		}
	}
	fetchWG.Wait()
	close(ms.linesChan)
	lineWG.Wait()
	stopWatchdog()

	if err := ms.lastError.Load(); err != nil {
		return nil, err.(error)
	}
	if ms.ctx.Err() != nil {
		return nil, ms.ctx.Err()
	}
	return ms.collectResults(), nil
}

// collectResults assembles the collected raw hits into NZB objects (same
// assembly as nntpDirectSearch.MessageScanner).
func (ms *cachedScan) collectResults() []*nzbparser.Nzb {
	var nzbFiles []*nzbparser.Nzb
	for _, hit := range ms.results {
		var nzb = &nzbparser.Nzb{}
		for _, files := range hit {
			nzb.Files = append(nzb.Files, files)
		}
		nzbparser.MakeUnique(nzb)
		nzbparser.ScanNzbFile(nzb)
		sort.Sort(nzb.Files)
		for id := range nzb.Files {
			sort.Sort(nzb.Files[id].Segments)
		}
		nzbFiles = append(nzbFiles, nzb)
	}
	return nzbFiles
}

// resultTTL bounds how long a stored search result stays valid. It is
// intentionally short: a cached miss suppresses re-scanning, but messages
// can still propagate into the scanned window after the first search.
const resultTTL = 24 * time.Hour

// maxResultObjectSize bounds decompressed exact-result objects. Even very large
// posts are far below this; the cap prevents a corrupt cache object from
// expanding without bound.
const maxResultObjectSize = 64 << 20

// resultCacheMode separates outcomes whose completeness depends on scanner
// behavior. In particular a fast scan with stop_when_complete can contain only
// the first complete post and must not satisfy a later full classic scan.
func resultCacheMode() string {
	if !conf.Directsearch.FastScan {
		return "classic"
	}
	if conf.Directsearch.StopWhenComplete {
		return "fast-stop"
	}
	return "fast-full"
}

// resultName derives the deterministic result object name for one search:
// a 16-hex sha256 prefix over scanner mode + header + date window. The object
// lives in the namespace's results directory, so server and group are covered.
func resultName(header string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d", resultCacheMode(), strings.ToLower(header), startDate, endDate)))
	return fmt.Sprintf("r%s.res.gz", hex.EncodeToString(sum[:])[:16])
}

// lookupSearchResult reports a previously stored outcome of this exact
// search. found=false means no usable result object exists - a missing,
// expired, unreadable or foreign-format object all count as absent.
func lookupSearchResult(backend cacheBackend, serverKey, group, header string) (hit bool, lines []string, found bool) {
	rc, published, err := backend.openNamed(context.Background(), serverKey, namespaceKey(group), resultName(header))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			Log.Warn("Result cache: failed to open result object: %v", err)
		}
		return false, nil, false
	}
	defer rc.Close()
	if time.Since(published) > resultTTL {
		return false, nil, false
	}
	gz, err := gzip.NewReader(rc)
	if err != nil {
		Log.Warn("Result cache: failed to read result object: %v", err)
		return false, nil, false
	}
	content, err := io.ReadAll(io.LimitReader(gz, maxResultObjectSize+1))
	if err != nil {
		Log.Warn("Result cache: failed to read result object: %v", err)
		return false, nil, false
	}
	if len(content) > maxResultObjectSize {
		Log.Warn("Result cache: result object exceeds %d bytes", maxResultObjectSize)
		return false, nil, false
	}
	text := string(content)
	if rest, ok := strings.CutPrefix(text, "hit\n"); ok {
		lines = strings.Split(rest, "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		if len(lines) == 0 {
			Log.Warn("Result cache: hit object contains no overview lines")
			return false, nil, false
		}
		return true, lines, true
	}
	if strings.TrimSpace(text) == "miss" {
		return false, nil, true
	}
	Log.Warn("Result cache: unrecognized result object content")
	return false, nil, false
}

// replayMatchedLines re-runs the normal subject parsing pipeline on cached
// result lines so a stored hit produces exactly the NZB a live scan would.
func replayMatchedLines(group, header string, lines []string) []*nzbparser.Nzb {
	ms := newCachedScan(context.Background(), nil, group, nil, "", "", 0, header, 0, 0, 0, false, nil)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ms.lineScanner()
	}()
	for _, line := range lines {
		ms.linesChan <- line
	}
	close(ms.linesChan)
	wg.Wait()
	return ms.collectResults()
}

// storeResult records the scan outcome in the result cache: the matched raw
// overview lines on a hit, a bare marker on a miss. An identical later
// search can then skip the scan entirely. Best effort - failures warn only.
func (ms *cachedScan) storeResult() {
	ms.matchedLinesMutex.Lock()
	lines := append([]string(nil), ms.matchedLines...)
	ms.matchedLinesMutex.Unlock()
	storeSearchResult(ms.backend, ms.serverKey, ms.groupKey, ms.header, lines)
}

// storeSearchResult writes one exact-search outcome to the result cache. The
// payload format is shared by the cached overview scanner and the fast scanner.
func storeSearchResult(backend cacheBackend, serverKey, groupKey, header string, lines []string) {
	var payload strings.Builder
	if len(lines) == 0 {
		payload.WriteString("miss\n")
	} else {
		payload.WriteString("hit\n")
		for _, line := range lines {
			payload.WriteString(line)
			payload.WriteString("\n")
		}
	}
	tmp, err := os.CreateTemp(backend.stagingDir(), ".fetch-*.tmp")
	if err != nil {
		Log.Warn("Result cache: failed to stage result object: %v", err)
		return
	}
	gz := gzip.NewWriter(tmp)
	if _, err := gz.Write([]byte(payload.String())); err != nil {
		gz.Close()
		tmp.Close()
		os.Remove(tmp.Name())
		Log.Warn("Result cache: failed to write result object: %v", err)
		return
	}
	if err := gz.Close(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		Log.Warn("Result cache: failed to write result object: %v", err)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		Log.Warn("Result cache: failed to write result object: %v", err)
		return
	}
	if err := backend.publishNamed(context.Background(), serverKey, groupKey, resultName(header), tmp.Name()); err != nil {
		Log.Warn("Result cache: failed to publish result object: %v", err)
	}
}

// maintainCache runs best-effort cache maintenance after a scan: delete
// expired objects when a TTL is configured, evict oldest objects until the
// total size is within maxBytes (0 disables size eviction, used for S3) and
// remove abandoned staging files. Nothing here may fail the scan - errors
// surface as warnings only. Maintenance enumerates all server/group
// namespaces of the backend, not just the scanned group.
func maintainCache(ctx context.Context, backend cacheBackend, ttl time.Duration, maxBytes int64) {
	now := time.Now()
	objects, err := backend.listAll(ctx)
	if err != nil {
		Log.Warn("Cache maintenance: failed to list objects: %v", err)
		return
	}
	expiredCount := 0
	var remaining []cacheObject
	var total int64
	for _, obj := range objects {
		if ttl > 0 && expired(obj, ttl, now) {
			if err := backend.delete(ctx, obj); err != nil {
				Log.Warn("Cache maintenance: failed to delete expired object '%s': %v", obj.key, err)
				remaining = append(remaining, obj)
				total += obj.size
				continue
			}
			expiredCount++
			continue
		}
		remaining = append(remaining, obj)
		total += obj.size
	}
	if expiredCount > 0 {
		Log.Debug("Cache maintenance: deleted %d expired object(s)", expiredCount)
	}
	if maxBytes > 0 && total > maxBytes {
		sortObjectsByPublished(remaining)
		evicted := 0
		for _, obj := range remaining {
			if total <= maxBytes {
				break
			}
			if err := backend.delete(ctx, obj); err != nil {
				Log.Warn("Cache maintenance: failed to evict object '%s': %v", obj.key, err)
				continue
			}
			total -= obj.size
			evicted++
		}
		if evicted > 0 {
			Log.Debug("Cache maintenance: evicted %d object(s) to enforce the size limit", evicted)
		}
	}
	cleanStaging(backend.stagingDir(), stagingMaxAge, now)
}
