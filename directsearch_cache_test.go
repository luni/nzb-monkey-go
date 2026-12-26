package main

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tensai75/nntpPool"
)

type fakeXZVERFormat int

const (
	fakeXZVERDiablo fakeXZVERFormat = iota
	fakeXZVERAstraweb
	fakeXZVERCorrupt
	fakeXZVERTruncatedZlib
)

// fakeNNTPServer implements the minimal NNTP subset used by the pool: greeting,
// AUTHINFO, MODE, GROUP, DATE and OVER for a fixed message range.
type fakeNNTPServer struct {
	listener    net.Listener
	overRanges  atomic.Int64
	overLog     chan string
	overHandler func(first, last int) []string
	// xhdr counters and log exercise the subject/date reads of the fast scanner
	xhdrSubjectRequests atomic.Int64
	xhdrDateRequests    atomic.Int64
	xhdrLog             chan string
	// xfeature enables XFEATURE COMPRESS GZIP TERMINATOR compression
	xfeature         atomic.Bool
	xfeatureRequests atomic.Int64
	// xzver reports whether the server answers XZVER. xzverFormat selects
	// the wire dialect sent when it does.
	xzver       atomic.Bool
	xzverCalls  atomic.Int64
	xzverFormat atomic.Value
	// group low/high article numbers reported by the GROUP command -
	// atomic because tests may grow the high-water mark mid-scan
	groupLow  atomic.Int64
	groupHigh atomic.Int64
	// overResponder, when set, takes over writing the OVER response
	// completely (including the terminator) - used to simulate broken
	// transfers
	overResponder atomic.Value
	// stallPrefix, when non-empty, makes the server go silent once it
	// receives a command starting with the prefix - it keeps the connection
	// open and drains client input but never answers again.
	stallPrefix atomic.Value
}

func newFakeNNTPServer(t *testing.T, overHandler func(first, last int) []string) *fakeNNTPServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeNNTPServer{
		listener:    listener,
		overLog:     make(chan string, 100),
		overHandler: overHandler,
		xhdrLog:     make(chan string, 100),
	}
	s.groupLow.Store(1)
	s.groupHigh.Store(100000)
	s.stallPrefix.Store("")
	s.xzverFormat.Store(fakeXZVERDiablo)
	go s.serve()
	t.Cleanup(func() {
		s.listener.Close()
	})
	return s
}

func (s *fakeNNTPServer) port() uint32 {
	return uint32(s.listener.Addr().(*net.TCPAddr).Port)
}

func (s *fakeNNTPServer) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *fakeNNTPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "200 fake NNTP server ready\r\n"); err != nil {
		return
	}
	scanner := bufio.NewScanner(conn)
	groupSelected := false
	compressed := false
	for scanner.Scan() {
		cmd := strings.TrimSpace(scanner.Text())
		upper := strings.ToUpper(cmd)
		if prefix, _ := s.stallPrefix.Load().(string); prefix != "" && strings.HasPrefix(upper, prefix) {
			// go silent: read until the client disconnects so the stalled
			// connection stays open without ever answering
			_, _ = io.Copy(io.Discard, conn)
			return
		}
		switch {
		case strings.HasPrefix(upper, "AUTHINFO USER"):
			fmt.Fprintf(conn, "381 password required\r\n")
		case strings.HasPrefix(upper, "AUTHINFO PASS"):
			fmt.Fprintf(conn, "281 authenticated\r\n")
		case strings.HasPrefix(upper, "AUTHINFO"):
			fmt.Fprintf(conn, "281 authenticated\r\n")
		case strings.HasPrefix(upper, "MODE"):
			fmt.Fprintf(conn, "200 hello\r\n")
		case strings.HasPrefix(upper, "DATE"):
			fmt.Fprintf(conn, "111 %s\r\n", time.Now().UTC().Format("20060102150405"))
		case strings.HasPrefix(upper, "CAPABILITIES"):
			fmt.Fprintf(conn, "101 capabilities\r\n.\r\n")
		case strings.HasPrefix(upper, "XFEATURE COMPRESS GZIP"):
			s.xfeatureRequests.Add(1)
			if !s.xfeature.Load() {
				fmt.Fprintf(conn, "500 compression unsupported\r\n")
				continue
			}
			compressed = true
			fmt.Fprintf(conn, "290 compression enabled\r\n")
		case strings.HasPrefix(upper, "GROUP"):
			groupSelected = true
			fmt.Fprintf(conn, "211 1000 %d %d %s\r\n", s.groupLow.Load(), s.groupHigh.Load(), strings.TrimSpace(cmd[5:]))
		case strings.HasPrefix(upper, "XHDR "):
			if !groupSelected {
				fmt.Fprintf(conn, "412 No Group Selected\r\n")
				continue
			}
			parts := strings.Fields(cmd)
			if len(parts) < 3 {
				fmt.Fprintf(conn, "502 error\r\n")
				continue
			}
			rangeParts := strings.SplitN(parts[2], "-", 2)
			first, _ := strconv.Atoi(rangeParts[0])
			last := first
			if len(rangeParts) == 2 {
				last, _ = strconv.Atoi(rangeParts[1])
			}
			if strings.EqualFold(parts[1], "Subject") {
				s.xhdrSubjectRequests.Add(1)
			} else if strings.EqualFold(parts[1], "Date") {
				s.xhdrDateRequests.Add(1)
			}
			select {
			case s.xhdrLog <- parts[1] + " " + parts[2]:
			default:
			}
			field := 1
			if strings.EqualFold(parts[1], "Date") {
				field = 3
			}
			var rows []string
			for _, line := range s.overHandler(first, last) {
				fields := strings.Split(line, "\t")
				if len(fields) > field {
					rows = append(rows, fields[0]+" "+fields[field])
				}
			}
			status := "221 " + parts[1] + " follows"
			if compressed {
				status += " [COMPRESS=GZIP]"
			}
			writeFakeNNTPMultiline(conn, compressed, status, rows)
		case strings.HasPrefix(upper, "XZVER "):
			s.xzverCalls.Add(1)
			if !groupSelected {
				fmt.Fprintf(conn, "412 No Group Selected\r\n")
				continue
			}
			if !s.xzver.Load() {
				fmt.Fprintf(conn, "500 unknown command\r\n")
				continue
			}
			parts := strings.Fields(cmd)
			if len(parts) < 2 {
				fmt.Fprintf(conn, "502 error\r\n")
				continue
			}
			s.overRanges.Add(1)
			s.overLog <- parts[1]
			rangeParts := strings.SplitN(parts[1], "-", 2)
			first, _ := strconv.Atoi(rangeParts[0])
			last := first
			if len(rangeParts) == 2 {
				last, _ = strconv.Atoi(rangeParts[1])
			}
			lines := s.overHandler(first, last)
			format, _ := s.xzverFormat.Load().(fakeXZVERFormat)
			switch format {
			case fakeXZVERAstraweb:
				writeFakeAstrawebXZVER(conn, lines)
			case fakeXZVERCorrupt:
				fmt.Fprintf(conn, "224 Overview Information Follows [COMPRESS=GZIP]\r\nnot a compressed stream\r\n")
			case fakeXZVERTruncatedZlib:
				writeFakeTruncatedZlibXZVER(conn, lines)
				return
			default:
				writeFakeDiabloXZVER(conn, lines)
			}
		case strings.HasPrefix(upper, "OVER ") || strings.HasPrefix(upper, "XOVER "):
			// a real server requires a selected group before overview queries
			if !groupSelected {
				fmt.Fprintf(conn, "412 No Group Selected\r\n")
				continue
			}
			parts := strings.Fields(cmd)
			if len(parts) < 2 {
				fmt.Fprintf(conn, "502 error\r\n")
				continue
			}
			s.overRanges.Add(1)
			s.overLog <- parts[1]
			rangeParts := strings.SplitN(parts[1], "-", 2)
			first, _ := strconv.Atoi(rangeParts[0])
			last := first
			if len(rangeParts) == 2 {
				last, _ = strconv.Atoi(rangeParts[1])
			}
			if responder, _ := s.overResponder.Load().(func(net.Conn, int, int)); responder != nil {
				responder(conn, first, last)
				continue
			}
			status := "224 overview follows"
			if compressed {
				status += " [COMPRESS=GZIP]"
			}
			writeFakeNNTPMultiline(conn, compressed, status, s.overHandler(first, last))
		case strings.HasPrefix(upper, "QUIT"):
			fmt.Fprintf(conn, "205 bye\r\n")
			return
		default:
			fmt.Fprintf(conn, "502 unsupported\r\n")
		}
	}
}

// writeFakeNNTPMultiline writes a plain or XFEATURE-compressed multi-line
// response. Compressed responses carry the terminating dot inside one finished
// zlib stream, as they do with COMPRESS GZIP TERMINATOR.
func writeFakeNNTPMultiline(w io.Writer, compressed bool, status string, lines []string) {
	fmt.Fprintf(w, "%s\r\n", status)
	if !compressed {
		for _, line := range lines {
			fmt.Fprintf(w, "%s\r\n", line)
		}
		fmt.Fprintf(w, ".\r\n")
		return
	}
	zw := zlib.NewWriter(w)
	for _, line := range lines {
		fmt.Fprintf(zw, "%s\r\n", line)
	}
	fmt.Fprintf(zw, ".\r\n")
	zw.Close()
}

func writeFakeDiabloXZVER(w io.Writer, lines []string) {
	fmt.Fprintf(w, "224 Overview Information Follows [COMPRESS=GZIP]\r\n")
	zw := zlib.NewWriter(w)
	for _, line := range lines {
		fmt.Fprintf(zw, "%s\r\n", line)
	}
	fmt.Fprintf(zw, ".\r\n")
	zw.Close()
}

func writeFakeTruncatedZlibXZVER(w io.Writer, lines []string) {
	fmt.Fprintf(w, "224 Overview Information Follows [COMPRESS=GZIP]\r\n")
	var compressed bytes.Buffer
	zw := zlib.NewWriter(&compressed)
	for _, line := range lines {
		fmt.Fprintf(zw, "%s\r\n", line)
	}
	fmt.Fprintf(zw, ".\r\n")
	zw.Close()
	data := compressed.Bytes()
	if len(data) > 4 {
		data = data[:len(data)/2]
	}
	w.Write(data)
}

func writeFakeAstrawebXZVER(w io.Writer, lines []string) {
	var compressed bytes.Buffer
	zw, _ := flate.NewWriter(&compressed, flate.DefaultCompression)
	for _, line := range lines {
		fmt.Fprintf(zw, "%s\r\n", line)
	}
	zw.Close()

	fmt.Fprintf(w, "224 compressed data follows\r\n")
	fmt.Fprintf(w, "=ybegin line=128 size=-1\r\n")
	w.Write(yencEncodeForTest(compressed.Bytes()))
	fmt.Fprintf(w, "=yend crc32=%08x\r\n", crc32.ChecksumIEEE(compressed.Bytes()))
	fmt.Fprintf(w, ".\r\n")
}

func yencEncodeForTest(data []byte) []byte {
	var out bytes.Buffer
	line := make([]byte, 0, 128)
	flush := func() {
		if len(line) == 0 {
			return
		}
		out.Write(line)
		out.WriteString("\r\n")
		line = line[:0]
	}
	for _, b := range data {
		c := b + 42
		if c == 0 || c == '\n' || c == '\r' || c == '=' {
			line = append(line, '=')
			c += 64
		}
		line = append(line, c)
		if len(line) >= 128 {
			flush()
		}
	}
	flush()
	return out.Bytes()
}

// overviewLine builds a minimal RFC 3977 overview line.
func overviewLine(num int, subject string, from string, msgid string, bytes int) string {
	return fmt.Sprintf("%d\t%s\t%s\t%s\t%s\t\t%d\t10", num, subject, from, "Sat, 25 Jan 2025 12:00:00 +0100", msgid, bytes)
}

// noiseHandler generates one noise line per article, with needles at the
// given article numbers.
func noiseHandler(needles map[int]string) func(first, last int) []string {
	return func(first, last int) []string {
		var lines []string
		for i := first; i <= last; i++ {
			subject := fmt.Sprintf("noise-%d [01/01] - \"noise-%d.part01.rar\" yEnc (1/1)", i, i)
			if needle, ok := needles[i]; ok {
				subject = needle
			}
			lines = append(lines, overviewLine(i, subject, "poster@example.com", fmt.Sprintf("<%d@x>", i), 100))
		}
		return lines
	}
}

func testPool(t *testing.T, port uint32) nntpPool.ConnectionPool {
	t.Helper()
	pool, err := nntpPool.New(&nntpPool.Config{
		Host:         "127.0.0.1",
		Port:         port,
		SSL:          false,
		User:         "user",
		Pass:         "pass",
		MaxConns:     4,
		ConnWaitTime: 2 * time.Second,
		IdleTimeout:  5 * time.Second,
		HealthCheck:  false,
	}, 0)
	if err != nil {
		t.Fatalf("failed to create pool: %v", err)
	}
	t.Cleanup(func() {
		pool.Close()
	})
	return pool
}

var (
	testServerKey = namespaceKey("testserver:119")
	testGroup     = "alt.binaries.test"
	testGroupKey  = namespaceKey(testGroup)
)

func testLocalBackend(t *testing.T) *localCacheBackend {
	t.Helper()
	backend, err := newLocalCacheBackend(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return backend
}

func newTestScan(ctx context.Context, pool nntpPool.ConnectionPool, backend cacheBackend, header string, ttl time.Duration) *cachedScan {
	return newCachedScan(ctx, pool, testGroup, backend, testServerKey, testGroupKey, ttl, header, 4, 0, 5, false, nil)
}

// publishTestObject writes a gzipped block object through the backend's
// staging+publish path and returns the resulting object.
func publishTestObject(t *testing.T, backend cacheBackend, block uint64, dateStr string, lines []string) cacheObject {
	t.Helper()
	obj, err := backend.publish(context.Background(), testServerKey, testGroupKey, block, dateStr, writeGzStaging(t, backend, lines))
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// blockLines generates count noise lines starting at article first.
func blockLines(first, count int) []string {
	var lines []string
	for i := first; i < first+count; i++ {
		lines = append(lines, overviewLine(i, fmt.Sprintf("noise-%d [01/01] - \"noise-%d.part01.rar\" yEnc (1/1)", i, i), "poster@example.com", fmt.Sprintf("<%d@x>", i), 100))
	}
	return lines
}

func groupObjects(t *testing.T, backend cacheBackend) []cacheObject {
	t.Helper()
	objects, err := backend.listGroup(context.Background(), testServerKey, testGroupKey)
	if err != nil {
		t.Fatal(err)
	}
	return objects
}

func drainOverLog(s *fakeNNTPServer) []string {
	var requested []string
	for {
		select {
		case r := <-s.overLog:
			requested = append(requested, r)
		default:
			return requested
		}
	}
}

func TestCachedScanFetchesAndCaches(t *testing.T) {
	needles := map[int]string{
		120: "cache-needle [01/01] - \"cache-needle-120.part01.rar\" yEnc (1/1)",
		260: "cache-needle [01/01] - \"cache-needle-260.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newTestScan(context.Background(), pool, backend, "cache-needle", 0)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if server.overRanges.Load() == 0 {
		t.Fatal("expected server OVER requests on first scan")
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 2 {
		t.Fatalf("expected 1 NZB with 2 files, got %+v", nzbFiles)
	}
	// only in-window lines count as progress even though the full block
	// of 19999 articles was transferred
	if scan.messagesRead.Load() != 201 {
		t.Fatalf("expected 201 messages processed, got %d", scan.messagesRead.Load())
	}
	// the activity counter must have observed the whole transfer
	if scan.activity.Load() < 19999 {
		t.Fatalf("expected activity for the full block transfer, got %d", scan.activity.Load())
	}
	// block 0 must have been published
	objects := groupObjects(t, backend)
	if len(objects) != 1 || objects[0].block != 0 {
		t.Fatalf("expected exactly one cache object for block 0, got %+v", objects)
	}
}

func TestCachedScanServesFromCache(t *testing.T) {
	needles := map[int]string{
		120: "first-needle [01/01] - \"first-needle.part01.rar\" yEnc (1/1)",
		140: "second-needle [01/01] - \"second-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newTestScan(context.Background(), pool, backend, "first-needle", 0)
	if _, err := scan.run(100, 200); err != nil {
		t.Fatalf("first scan failed: %v", err)
	}
	server.overRanges.Store(0)

	// second run over the same range with a DIFFERENT needle - must be
	// served entirely from the cache without any new OVER request
	scan2 := newTestScan(context.Background(), pool, backend, "second-needle", 0)
	nzbFiles, err := scan2.run(100, 200)
	if err != nil {
		t.Fatalf("cached scan failed: %v", err)
	}
	if got := server.overRanges.Load(); got != 0 {
		t.Fatalf("expected 0 OVER requests on cache hit, got %d", got)
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the second needle's file from cache, got %+v", nzbFiles)
	}
	if scan2.cachedRead.Load() != 101 {
		t.Fatalf("expected 101 cache-served messages, got %d", scan2.cachedRead.Load())
	}
	if nzbFiles[0].Files[0].Filename != "second-needle.part01.rar" {
		t.Fatalf("unexpected file from cache: %s", nzbFiles[0].Files[0].Filename)
	}
}

// TestCachedScanRoundOutwardCachesOutOfWindow verifies that the rounded-out
// block transfer caches out-of-window lines without letting them into the
// results or progress - and a later wider scan is served from that cache.
func TestCachedScanRoundOutwardCachesOutOfWindow(t *testing.T) {
	needles := map[int]string{
		15000: "wide-needle [01/01] - \"wide-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	// scan1: window [100,300] - the needle at 15000 is inside block 0 but
	// outside the window and must neither match nor count
	scan := newTestScan(context.Background(), pool, backend, "wide-needle", 0)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if len(nzbFiles) != 0 {
		t.Fatalf("out-of-window needle must not match, got %+v", nzbFiles)
	}
	if scan.messagesRead.Load() != 201 {
		t.Fatalf("expected 201 in-window messages, got %d", scan.messagesRead.Load())
	}
	server.overRanges.Store(0)

	// scan2: wider window [100,16000] still inside block 0 - the needle
	// must now be found entirely from cache
	scan2 := newTestScan(context.Background(), pool, backend, "wide-needle", 0)
	nzbFiles, err = scan2.run(100, 16000)
	if err != nil {
		t.Fatalf("second scan failed: %v", err)
	}
	if got := server.overRanges.Load(); got != 0 {
		t.Fatalf("expected 0 OVER requests on cache hit, got %d", got)
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle from the rounded-out cache, got %+v", nzbFiles)
	}
}

// TestCachedScanHighWaterEdgeNotCached verifies that the block containing the
// group's high-water mark is fetched uncached and re-fetched on later scans.
func TestCachedScanHighWaterEdgeNotCached(t *testing.T) {
	server := newFakeNNTPServer(t, noiseHandler(nil))
	server.groupHigh.Store(25000) // block 1 straddles the high-water mark
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newTestScan(context.Background(), pool, backend, "nothing", 0)
	if _, err := scan.run(15000, 25000); err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	requested := drainOverLog(server)
	// block 0 fetched completely, block 1 only as uncached edge up to the
	// scan window end
	if len(requested) != 2 {
		t.Fatalf("expected 2 OVER requests, got %v", requested)
	}
	var fullBlock, edge bool
	for _, r := range requested {
		if r == "1-19999" {
			fullBlock = true
		}
		if r == "20000-25000" {
			edge = true
		}
	}
	if !fullBlock || !edge {
		t.Fatalf("expected requests 1-19999 and 20000-25000, got %v", requested)
	}
	// only block 0 may be cached
	objects := groupObjects(t, backend)
	if len(objects) != 1 || objects[0].block != 0 {
		t.Fatalf("expected only block 0 cached, got %+v", objects)
	}

	// a second scan re-fetches the edge - it was never cached
	server.overRanges.Store(0)
	scan2 := newTestScan(context.Background(), pool, backend, "nothing", 0)
	if _, err := scan2.run(15000, 25000); err != nil {
		t.Fatalf("second scan failed: %v", err)
	}
	requested = drainOverLog(server)
	if len(requested) != 1 || requested[0] != "20000-25000" {
		t.Fatalf("expected exactly the edge re-fetch 20000-25000, got %v", requested)
	}
}

// TestCachedScanGrowingHighWater verifies that articles appearing later in
// the open-ended block are found by a subsequent scan - they must never be
// hidden by a stale cache entry.
func TestCachedScanGrowingHighWater(t *testing.T) {
	server := newFakeNNTPServer(t, nil)
	server.groupHigh.Store(25000)
	// the handler respects the current high-water mark: articles beyond
	// it do not exist yet
	server.overHandler = func(first, last int) []string {
		var lines []string
		high := int(server.groupHigh.Load())
		for i := first; i <= last && i <= high; i++ {
			subject := fmt.Sprintf("noise-%d [01/01] - \"noise-%d.part01.rar\" yEnc (1/1)", i, i)
			if i == 26000 {
				subject = "growth-needle [01/01] - \"growth-needle.part01.rar\" yEnc (1/1)"
			}
			lines = append(lines, overviewLine(i, subject, "poster@example.com", fmt.Sprintf("<%d@x>", i), 100))
		}
		return lines
	}
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newTestScan(context.Background(), pool, backend, "growth-needle", 0)
	nzbFiles, err := scan.run(15000, 25000)
	if err != nil {
		t.Fatalf("first scan failed: %v", err)
	}
	if len(nzbFiles) != 0 {
		t.Fatalf("needle must not exist yet, got %+v", nzbFiles)
	}

	// the group grows: articles up to 45000 appear, including the needle
	server.groupHigh.Store(45000)
	scan2 := newTestScan(context.Background(), pool, backend, "growth-needle", 0)
	nzbFiles, err = scan2.run(15000, 30000)
	if err != nil {
		t.Fatalf("second scan failed: %v", err)
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle from the grown group, got %+v", nzbFiles)
	}
	// block 1 is now fully inside the bounds and must have been cached
	var block1 bool
	for _, obj := range groupObjects(t, backend) {
		if obj.block == 1 {
			block1 = true
		}
	}
	if !block1 {
		t.Fatal("expected block 1 to be cached after it entered the group bounds")
	}
}

// TestCachedScanEmptyBlockCached verifies that a complete but empty block
// response is a valid cacheable object served without re-fetching later.
func TestCachedScanEmptyBlockCached(t *testing.T) {
	server := newFakeNNTPServer(t, func(first, last int) []string {
		return nil // the group has no articles in any requested range
	})
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newTestScan(context.Background(), pool, backend, "nothing", 0)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if len(nzbFiles) != 0 {
		t.Fatalf("expected no results, got %+v", nzbFiles)
	}
	objects := groupObjects(t, backend)
	if len(objects) != 1 || objects[0].block != 0 {
		t.Fatalf("expected the empty block to be cached, got %+v", objects)
	}
	// the advisory date of an empty block is the fallback
	if !strings.Contains(filepath.Base(objects[0].key), ".d00000000.") {
		t.Fatalf("expected d00000000 advisory date, got %s", objects[0].key)
	}

	server.overRanges.Store(0)
	scan2 := newTestScan(context.Background(), pool, backend, "nothing", 0)
	if _, err := scan2.run(100, 300); err != nil {
		t.Fatalf("second scan failed: %v", err)
	}
	if got := server.overRanges.Load(); got != 0 {
		t.Fatalf("expected the empty block served from cache, got %d OVER requests", got)
	}
}

// TestCachedScanCorruptCacheObjectRefetched verifies that a corrupt cache
// object is treated as a miss: the block is re-fetched and results are
// complete without duplicates.
func TestCachedScanCorruptCacheObjectRefetched(t *testing.T) {
	needles := map[int]string{
		120: "corrupt-needle [01/01] - \"corrupt-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	// seed a truncated gzip object for block 0
	dir := filepath.Join(backend.root, testServerKey, testGroupKey)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	corrupt := filepath.Join(dir, blockKey(0, "20250125", "0123456789abcdef"))
	if err := os.WriteFile(corrupt, []byte("\x1f\x8b\x08\x00\x00\x00\x00\x00 truncated"), 0644); err != nil {
		t.Fatal(err)
	}

	scan := newTestScan(context.Background(), pool, backend, "corrupt-needle", 0)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle from the re-fetch, got %+v", nzbFiles)
	}
	if got := len(nzbFiles[0].Files[0].Segments); got != 1 {
		t.Fatalf("expected exactly 1 segment (no duplicates), got %d", got)
	}
	if scan.messagesRead.Load() != 201 {
		t.Fatalf("expected exactly 201 counted messages (no double counting), got %d", scan.messagesRead.Load())
	}
	// the corrupt object must be gone, replaced by the fresh generation
	if _, err := os.Stat(corrupt); !os.IsNotExist(err) {
		t.Fatal("corrupt cache object was not removed")
	}
	var found bool
	for _, obj := range groupObjects(t, backend) {
		if obj.block == 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("expected a fresh cache object for block 0")
	}
}

// TestCachedScanInterruptedFetchRetry verifies that a transfer dying
// mid-stream is retried without partial results or premature publication.
func TestCachedScanInterruptedFetchRetry(t *testing.T) {
	needles := map[int]string{
		120: "retry-needle [01/01] - \"retry-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	// the first OVER request dies after 50 lines without a terminator
	var interrupted atomic.Int64
	server.overResponder.Store(func(conn net.Conn, first, last int) {
		if interrupted.Add(1) == 1 {
			fmt.Fprintf(conn, "224 overview follows\r\n")
			handler := noiseHandler(needles)
			for _, line := range handler(first, first+49) {
				fmt.Fprintf(conn, "%s\r\n", line)
			}
			conn.Close() // abrupt death mid-transfer
			return
		}
		fmt.Fprintf(conn, "224 overview follows\r\n")
		for _, line := range noiseHandler(needles)(first, last) {
			fmt.Fprintf(conn, "%s\r\n", line)
		}
		fmt.Fprintf(conn, ".\r\n")
	})

	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "retry-needle", 4, 2, 5, false, nil)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle after retry, got %+v", nzbFiles)
	}
	// no partial results or progress from the interrupted attempt
	if scan.messagesRead.Load() != 201 {
		t.Fatalf("expected exactly 201 messages, got %d", scan.messagesRead.Load())
	}
	// exactly one valid object - the interrupted attempt published nothing
	objects := groupObjects(t, backend)
	if len(objects) != 1 {
		t.Fatalf("expected exactly 1 cache object, got %d", len(objects))
	}
	// no leftover staging files
	entries, _ := os.ReadDir(backend.stagingDir())
	for _, e := range entries {
		t.Fatalf("unexpected staging file left behind: %s", e.Name())
	}
}

// TestCachedScanStalledOverviewFailsInsteadOfHanging reproduces the stall
// seen in the wild: the server accepts the connection and answers GROUP,
// but never responds to the OVER command. Without a command timeout the
// fetch worker blocks forever in a bare ReadString and the scan freezes
// with no error. With the fix, run() must return an error in bounded time.
func TestCachedScanStalledOverviewFailsInsteadOfHanging(t *testing.T) {
	server := newFakeNNTPServer(t, nil)
	server.stallPrefix.Store("OVER ")
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	// timeoutSeconds=1 -> command timeout of 3s, retries=0 -> a single attempt
	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "needle", 4, 0, 1, false, nil)
	done := make(chan error, 1)
	go func() {
		_, err := scan.run(100, 200)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error for a stalled server, got nil")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("scan hung on a server that stopped answering - regression")
	}
}

// TestCachedScanPoolAcquireTimeout covers the other half of the stall: the
// server accepts TCP connections but never sends the greeting, so pool.Get
// waits forever for a connection that is never established. The bounded
// acquire timeout must surface an error instead of freezing the scan.
func TestCachedScanPoolAcquireTimeout(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn) // accept and go silent
			}()
		}
	}()
	pool := testPool(t, uint32(listener.Addr().(*net.TCPAddr).Port))
	backend := testLocalBackend(t)

	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "needle", 4, 0, 5, false, nil)
	scan.acquireTimeout = 500 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, err := scan.run(100, 200)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected an error when connections can never be established, got nil")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("scan hung waiting for a pooled connection - regression")
	}
}

// TestCachedScanConcurrentScans verifies that two scans sharing one cache
// both produce complete correct results even when they overlap - concurrent
// publications create separate generations but never corrupt either scan.
func TestCachedScanConcurrentScans(t *testing.T) {
	needles := map[int]string{
		120: "conc-needle [01/01] - \"conc-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	type scanResult struct {
		files int
		err   error
	}
	results := make(chan scanResult, 2)
	for i := range 2 {
		go func(i int) {
			scan := newTestScan(context.Background(), pool, backend, "conc-needle", 0)
			nzbFiles, err := scan.run(100, 300)
			files := 0
			if len(nzbFiles) > 0 {
				files = len(nzbFiles[0].Files)
			}
			results <- scanResult{files, err}
		}(i)
	}
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatalf("concurrent scan failed: %v", r.err)
		}
		if r.files != 1 {
			t.Fatalf("expected the needle in every concurrent scan, got %d files", r.files)
		}
	}
}

// TestCachedScanNamespaceIsolation verifies that objects of a different
// server or group are never served - article numbers are per-server and
// cross-server reuse would silently poison results.
func TestCachedScanNamespaceIsolation(t *testing.T) {
	needles := map[int]string{
		120: "iso-needle [01/01] - \"iso-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	// seed the block fully - but under a DIFFERENT server identity
	foreignServer := namespaceKey("other-server:119")
	tmp := writeGzStaging(t, backend, blockLines(1, 19999))
	if _, err := backend.publish(context.Background(), foreignServer, testGroupKey, 0, "20250125", tmp); err != nil {
		t.Fatal(err)
	}
	// and under a different group of the same server
	tmp = writeGzStaging(t, backend, blockLines(1, 19999))
	if _, err := backend.publish(context.Background(), testServerKey, namespaceKey("alt.other.group"), 0, "20250125", tmp); err != nil {
		t.Fatal(err)
	}

	scan := newTestScan(context.Background(), pool, backend, "iso-needle", 0)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	// the foreign objects must be ignored: fetched fresh from the server
	if server.overRanges.Load() == 0 {
		t.Fatal("foreign cache objects must not be served - expected OVER requests")
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle, got %+v", nzbFiles)
	}
	if scan.cachedRead.Load() != 0 {
		t.Fatalf("no line may come from foreign namespaces, got %d", scan.cachedRead.Load())
	}
}

func writeGzStaging(t *testing.T, backend cacheBackend, lines []string) string {
	t.Helper()
	tmp, err := os.CreateTemp(backend.stagingDir(), ".fetch-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(tmp)
	for _, l := range lines {
		if _, err := gz.Write([]byte(l + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tmp.Close(); err != nil {
		t.Fatal(err)
	}
	return tmp.Name()
}

// TestPoolConnCloseDuringOverviewRead locks in the crash fix for the
// vendored nntpPool: closing a pooled connection while its overview
// reader is still active must neither panic nor leave the reader
// goroutine blocked. Upstream Close() spawned `go Conn.Quit()`, and
// Quit() reads the QUIT reply on the same bufio.Reader the overview
// reader is parked on - concurrent use corrupts the reader and crashes
// with "slice bounds out of range". Under -race this test also flags the
// bufio access race on the unfixed code.
func TestPoolConnCloseDuringOverviewRead(t *testing.T) {
	server := newFakeNNTPServer(t, nil)
	// stream slowly forever so the client read is in-flight at Close time
	server.overResponder.Store(func(conn net.Conn, first, last int) {
		if _, err := fmt.Fprintf(conn, "224 overview follows\r\n"); err != nil {
			return
		}
		for i := first; ; i++ {
			if _, err := fmt.Fprintf(conn, "%s\r\n", overviewLine(i, "noise", "a@b.c", "<x>", 100)); err != nil {
				return
			}
			time.Sleep(time.Millisecond)
		}
	})
	pool := testPool(t, server.port())

	conn, err := pool.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = conn.Group(testGroup); err != nil {
		t.Fatal(err)
	}
	reader, err := conn.OverviewReader(1, 100000)
	if err != nil {
		t.Fatal(err)
	}

	readErr := make(chan error, 1)
	go func() {
		for {
			if _, err := reader.ReadString('\n'); err != nil {
				readErr <- err
				return
			}
		}
	}()

	// let the reader park inside ReadString on the streaming body
	time.Sleep(100 * time.Millisecond)
	conn.Close()

	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("reader should have failed after connection close")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader goroutine still blocked after connection close")
	}
	pool.Put(conn)
}

// TestFetchBlockCompressed verifies that overview blocks are fetched via
// XZVER when compression is enabled and the server supports it, and that
// decompressed lines flow through the normal pipeline unchanged.
func TestFetchBlockCompressed(t *testing.T) {
	needles := map[int]string{
		150: "zip-needle [01/01] - \"zip-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	server.xzver.Store(true)
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "zip-needle", 4, 0, 5, true, nil)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("compressed scan failed: %v", err)
	}
	if got := server.xzverCalls.Load(); got == 0 {
		t.Fatal("expected XZVER requests but none were made")
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle from the compressed body, got %+v", nzbFiles)
	}
	if scan.messagesRead.Load() != 201 {
		t.Fatalf("expected 201 messages processed, got %d", scan.messagesRead.Load())
	}
}

func TestFetchBlockCompressedAstraweb(t *testing.T) {
	needles := map[int]string{
		150: "zip-needle [01/01] - \"zip-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	server.xzver.Store(true)
	server.xzverFormat.Store(fakeXZVERAstraweb)
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "zip-needle", 4, 0, 5, true, nil)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("Astraweb-format compressed scan failed: %v", err)
	}
	if got := server.xzverCalls.Load(); got == 0 {
		t.Fatal("expected XZVER requests but none were made")
	}
	if len(nzbFiles) != 1 || len(nzbFiles[0].Files) != 1 {
		t.Fatalf("expected the needle from the compressed body, got %+v", nzbFiles)
	}
}

// TestFetchBlockCompressionCorruptFallback verifies that a broken compressed
// response disables compression and the next attempt retries uncompressed.
func TestFetchBlockCompressionCorruptFallback(t *testing.T) {
	needles := map[int]string{
		150: "fb-needle [01/01] - \"fb-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	server.xzver.Store(true)
	server.xzverFormat.Store(fakeXZVERCorrupt)
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "fb-needle", 4, 1, 5, true, nil)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("corrupt-compression fallback scan failed: %v", err)
	}
	if len(nzbFiles) != 1 {
		t.Fatalf("expected the needle via the uncompressed fallback, got %+v", nzbFiles)
	}
	if got := server.xzverCalls.Load(); got != 1 {
		t.Fatalf("expected exactly one broken XZVER attempt, got %d", got)
	}
	if got := server.overRanges.Load(); got != 2 {
		t.Fatalf("expected one XZVER attempt plus one plain retry, got %d overview requests", got)
	}
	if scan.compressOK.Load() {
		t.Fatal("compression should be disabled after the broken compressed response")
	}
}

// TestFetchBlockCompressionReadErrorFallback verifies that a failure while
// reading compressed data also disables compression for the retry.
func TestFetchBlockCompressionReadErrorFallback(t *testing.T) {
	needles := map[int]string{
		150: "fb-needle [01/01] - \"fb-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	server.xzver.Store(true)
	server.xzverFormat.Store(fakeXZVERTruncatedZlib)
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "fb-needle", 4, 1, 5, true, nil)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("read-error fallback scan failed: %v", err)
	}
	if len(nzbFiles) != 1 {
		t.Fatalf("expected the needle via the uncompressed fallback, got %+v", nzbFiles)
	}
	if got := server.xzverCalls.Load(); got != 1 {
		t.Fatalf("expected exactly one truncated XZVER attempt, got %d", got)
	}
	if scan.compressOK.Load() {
		t.Fatal("compression should be disabled after the compressed read error")
	}
}

// TestFetchBlockCompressionFallback verifies that a server refusing XZVER
// makes the scan fall back to plain overview requests, and that the refusal
// disables compression for all later requests.
func TestFetchBlockCompressionFallback(t *testing.T) {
	needles := map[int]string{
		150: "fb-needle [01/01] - \"fb-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	// xzver stays false - the fake refuses XZVER with "500 unknown command"
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "fb-needle", 4, 0, 5, true, nil)
	nzbFiles, err := scan.run(100, 300)
	if err != nil {
		t.Fatalf("fallback scan failed: %v", err)
	}
	if len(nzbFiles) != 1 {
		t.Fatalf("expected the needle via the uncompressed fallback, got %+v", nzbFiles)
	}
	if server.overRanges.Load() == 0 {
		t.Fatal("expected plain OVER/XOVER requests after the XZVER refusal")
	}
	if scan.compressOK.Load() {
		t.Fatal("compression should be disabled after the first refusal")
	}
}

// TestCompressedSequentialBlocksSameConn fetches two blocks over a
// single-connection pool - if the compressed reader over-read into the
// next response, the second request on the reused connection would fail.
func TestCompressedSequentialBlocksSameConn(t *testing.T) {
	formats := []struct {
		name   string
		format fakeXZVERFormat
	}{
		{name: "diablo binary zlib", format: fakeXZVERDiablo},
		{name: "astraweb yenc deflate", format: fakeXZVERAstraweb},
	}
	for _, tt := range formats {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeNNTPServer(t, noiseHandler(nil))
			server.xzver.Store(true)
			server.xzverFormat.Store(tt.format)
			pool, err := nntpPool.New(&nntpPool.Config{
				Host:         "127.0.0.1",
				Port:         server.port(),
				SSL:          false,
				User:         "user",
				Pass:         "pass",
				MaxConns:     1,
				ConnWaitTime: 2 * time.Second,
				IdleTimeout:  5 * time.Second,
				HealthCheck:  false,
			}, 0)
			if err != nil {
				t.Fatalf("failed to create pool: %v", err)
			}
			t.Cleanup(pool.Close)
			backend := testLocalBackend(t)

			scan := newCachedScan(context.Background(), pool, testGroup, backend, testServerKey, testGroupKey, 0, "nothing", 1, 0, 5, true, nil)
			// two blocks serialised on the single connection
			if _, err := scan.run(100, 20100); err != nil {
				t.Fatalf("sequential compressed fetch failed: %v", err)
			}
			if got := server.xzverCalls.Load(); got != 2 {
				t.Fatalf("expected exactly 2 XZVER calls on the reused connection, got %d", got)
			}
		})
	}
}

// TestResultCacheHitAndMiss stores both outcomes through storeResult and
// verifies lookupSearchResult reports them, and that a stored hit replays
// into the same NZB set a live scan produced.
func TestResultCacheHitAndMiss(t *testing.T) {
	oldStart, oldEnd := startDate, endDate
	startDate, endDate = 111, 222
	t.Cleanup(func() { startDate, endDate = oldStart, oldEnd })

	needles := map[int]string{
		150: "rc-needle [01/01] - \"rc-needle.part01.rar\" yEnc (1/1)",
	}
	server := newFakeNNTPServer(t, noiseHandler(needles))
	pool := testPool(t, server.port())
	backend := testLocalBackend(t)

	// hit case
	scan := newTestScan(context.Background(), pool, backend, "rc-needle", 0)
	live, err := scan.run(100, 200)
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	scan.storeResult()
	hit, lines, found := lookupSearchResult(backend, testServerKey, testGroup, "rc-needle")
	if !found || !hit || len(lines) == 0 {
		t.Fatalf("expected stored hit with lines, got hit=%v lines=%d found=%v", hit, len(lines), found)
	}
	replayed := replayMatchedLines(testGroup, "rc-needle", lines)
	if len(replayed) != len(live) {
		t.Fatalf("replay produced %d nzbs, live scan %d", len(replayed), len(live))
	}
	if replayed[0].Files[0].Filename != live[0].Files[0].Filename {
		t.Fatalf("replay mismatch: %q vs %q", replayed[0].Files[0].Filename, live[0].Files[0].Filename)
	}

	// miss case
	scanMiss := newTestScan(context.Background(), pool, backend, "rc-absent", 0)
	if _, err := scanMiss.run(100, 200); err != nil {
		t.Fatalf("miss scan failed: %v", err)
	}
	scanMiss.storeResult()
	hit, _, found = lookupSearchResult(backend, testServerKey, testGroup, "rc-absent")
	if !found || hit {
		t.Fatalf("expected stored miss, got hit=%v found=%v", hit, found)
	}

	// unrelated search must not be found
	if _, _, found = lookupSearchResult(backend, testServerKey, testGroup, "rc-other"); found {
		t.Fatal("unrelated search must not hit the result cache")
	}
}

// fakeAcquirePool implements nntpPool.ConnectionPool with test-controlled
// Get behavior: it either hands out shared fake connections immediately or
// blocks until the test releases one.
type fakeAcquirePool struct {
	block    chan struct{}
	release  chan *nntpPool.NNTPConn
	puts     chan *nntpPool.NNTPConn
	getCalls atomic.Int64
}

func newFakeAcquirePool() *fakeAcquirePool {
	return &fakeAcquirePool{
		block:   make(chan struct{}),
		release: make(chan *nntpPool.NNTPConn, 16),
		puts:    make(chan *nntpPool.NNTPConn, 16),
	}
}

func (p *fakeAcquirePool) Conns() (uint32, uint32) { return 0, 1 }
func (p *fakeAcquirePool) MaxConns() uint32        { return 1 }
func (p *fakeAcquirePool) Close()                  {}

func (p *fakeAcquirePool) Get(ctx context.Context) (*nntpPool.NNTPConn, error) {
	p.getCalls.Add(1)
	select {
	case <-p.block:
		// a zero-value NNTPConn is enough - getConn never uses it
		return &nntpPool.NNTPConn{}, nil
	default:
	}
	select {
	case conn := <-p.release:
		return conn, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *fakeAcquirePool) Put(conn *nntpPool.NNTPConn) {
	p.puts <- conn
}

// getConn must deliver fast pool answers instead of dropping them. With the
// old unbuffered delivery channel a fast pool.Get could win against the
// caller reaching its select, hit the default branch and go back to the
// pool - the caller then stalled for the full acquire timeout even though a
// connection was available.
func TestGetConnFastAcquireIsDelivered(t *testing.T) {
	pool := newFakeAcquirePool()
	close(pool.block) // every Get succeeds immediately
	scan := newCachedScan(context.Background(), pool, testGroup, nil, testServerKey, testGroupKey, 0, "needle", 4, 0, 5, false, nil)
	scan.acquireTimeout = 200 * time.Millisecond

	for i := 0; i < 2000; i++ {
		conn, err := scan.getConn()
		if err != nil {
			t.Fatalf("iteration %d: fast acquire failed: %v", i, err)
		}
		if conn == nil {
			t.Fatalf("iteration %d: fast acquire returned no connection", i)
		}
	}
}

// when getConn times out but the abandoned pool.Get later delivers a
// connection, it must go back to the pool rather than leak
func TestGetConnTimeoutReclaimsLateConnection(t *testing.T) {
	pool := newFakeAcquirePool() // Get blocks: block channel never closes
	scan := newCachedScan(context.Background(), pool, testGroup, nil, testServerKey, testGroupKey, 0, "needle", 4, 0, 5, false, nil)
	scan.acquireTimeout = 100 * time.Millisecond

	start := time.Now()
	if _, err := scan.getConn(); err == nil {
		t.Fatal("expected acquire timeout error, got nil")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("acquire timeout was not bounded: %v", elapsed)
	}

	// the abandoned Get eventually delivers - the reaper must Put it back
	pool.release <- &nntpPool.NNTPConn{}
	select {
	case <-pool.puts:
	case <-time.After(5 * time.Second):
		t.Fatal("late connection was not returned to the pool")
	}
}

// canceling the scan context while waiting must also reclaim a late answer
func TestGetConnCancelReclaimsLateConnection(t *testing.T) {
	pool := newFakeAcquirePool()
	ctx, cancel := context.WithCancel(context.Background())
	scan := newCachedScan(ctx, pool, testGroup, nil, testServerKey, testGroupKey, 0, "needle", 4, 0, 5, false, nil)

	done := make(chan error, 1)
	go func() {
		_, err := scan.getConn()
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("expected cancellation error, got nil")
	}

	pool.release <- &nntpPool.NNTPConn{}
	select {
	case <-pool.puts:
	case <-time.After(5 * time.Second):
		t.Fatal("late connection was not returned to the pool after cancel")
	}
}

// scanGzLines must reject objects that cannot have come from a real scan:
// more lines than a block has article numbers, or an oversized decompressed
// payload - otherwise replaying them could exhaust memory
func TestScanGzLinesRejectsOversizedObjects(t *testing.T) {
	scan := newCachedScan(context.Background(), nil, testGroup, nil, "", "", 0, "needle", 0, 0, 0, false, nil)

	gzipData := func(lines int, lineLen int) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		line := strings.Repeat("x", lineLen) + "\n"
		for i := 0; i < lines; i++ {
			gz.Write([]byte(line))
		}
		gz.Close()
		return buf.Bytes()
	}

	// too many lines: cacheBlockSize + 1 short lines
	if _, err := scan.scanGzLines(bytes.NewReader(gzipData(int(cacheBlockSize)+1, 10))); err == nil {
		t.Fatal("expected line-count overflow to be rejected")
	}

	// exactly cacheBlockSize short lines is valid
	if lines, err := scan.scanGzLines(bytes.NewReader(gzipData(int(cacheBlockSize), 10))); err != nil {
		t.Fatalf("valid full block rejected: %v", err)
	} else if len(lines) != int(cacheBlockSize) {
		t.Fatalf("expected %d lines, got %d", cacheBlockSize, len(lines))
	}

	// too many bytes: few lines but huge ones (line cap is 1 MiB, so use 900 KiB lines)
	if _, err := scan.scanGzLines(bytes.NewReader(gzipData(100, 900*1024))); err == nil {
		t.Fatal("expected byte-size overflow to be rejected")
	}
}

func TestNormalizedScanContainsNonASCIIOnlyHeader(t *testing.T) {
	ms := newCachedScan(context.Background(), nil, "alt.binaries.test", nil, "", "", 0, "日本語", 0, 0, 0, false, nil)
	if !ms.normalizedScanContains("1\t日本語-file.rar\tposter") {
		t.Fatal("exact non-ASCII subject did not match")
	}
	if ms.normalizedScanContains("noise only") {
		t.Fatal("non-ASCII-only header matched unrelated noise")
	}
}

func TestNormalizedScanContainsEntityEscapedSubject(t *testing.T) {
	ms := newCachedScan(context.Background(), nil, "alt.binaries.test", nil, "", "", 0, "A&B", 0, 0, 0, false, nil)
	if !ms.normalizedScanContains("A&amp;B-file.rar") {
		t.Fatal("entity-escaped subject did not match")
	}
}
