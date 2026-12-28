package nntp

// Line readers for header scans: one header field (XHDR) or the overview (OVER/XOVER) of
// a range, streamed line by line, compressed where the server supports it.
//
// Compression: XFEATURE COMPRESS GZIP TERMINATOR. The server then compresses multi-line
// answers (the status line ends with "[COMPRESS=GZIP]") into one zlib or gzip stream that
// contains the whole body including the terminating "." line and is always finished, so
// the answer ends where the stream ends. Measured on one large provider: XHDR Subject for
// 20,000 articles in 0.64 s instead of 7.85 s.
// Plain "XFEATURE COMPRESS GZIP" is not used: one large provider sometimes cuts those
// answers off without finishing the stream, so the end of the answer cannot be found.
//
// A server refusing XFEATURE but listing XZHDR or XZVER in CAPABILITIES gets the
// compressed variants of these commands instead (same requests, compressed
// answers by definition; see xzver.go for the wire dialects).
//
// Once compression is enabled, read multi-line answers only with the functions in this
// file: the other functions of this package do not decompress.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"hash/adler32"
	"io"
	"strconv"
	"strings"
	"time"
)

// ErrStop can be returned by a line callback to skip the remaining lines; the rest of the
// answer is still read, so the connection stays usable.
var ErrStop = errors.New("stop")

// EnableCompression asks the server to compress multi-line answers. It returns false if
// the server does not support XFEATURE COMPRESS GZIP TERMINATOR; the connection then
// keeps working - uncompressed, or through the compressed XZHDR/XZVER variants when
// CAPABILITIES lists them (see xzver.go).
func (c *Conn) EnableCompression() bool {
	if _, _, err := c.cmd(290, "XFEATURE COMPRESS GZIP TERMINATOR"); err != nil {
		c.xzCapabilities()
		return false
	}
	c.compress = true
	return true
}

// xzCapabilities asks CAPABILITIES whether XZHDR and XZVER are offered. It runs
// once, when XFEATURE compression was refused; any failure leaves the
// connection as it is - usable, just uncompressed.
func (c *Conn) xzCapabilities() {
	caps, err := c.Capabilities()
	if err != nil {
		return
	}
	for _, cap := range caps {
		if f := strings.Fields(cap); len(f) > 0 {
			switch strings.ToUpper(f[0]) {
			case "XZHDR":
				c.xzhdr = true
			case "XZVER":
				c.xzver = true
			}
		}
	}
}

// Compressed reports whether compression is enabled on this connection:
// XFEATURE COMPRESS GZIP TERMINATOR, or the XZHDR/XZVER fallback offered in
// CAPABILITIES instead.
func (c *Conn) Compressed() bool { return c.compress || c.xzhdr || c.xzver }

// CurrentGroup returns the group selected by the last successful Group call ("" if none),
// so a caller can skip a GROUP command for a connection already in that group.
func (c *Conn) CurrentGroup() string { return c.group }

// HeaderLines streams one header field (e.g. "Subject", "Date") of articles begin..end
// to fn as (article number, value), in ascending order and exactly once per article. An
// empty range (420/423) is not an error. A compressed answer the server never
// finishes is recovered transparently (see OverviewLines and fence.go).
func (c *Conn) HeaderLines(header string, begin, end int, fn func(number int, value []byte) error) error {
	return c.headerLinesRanged(header, begin, end, fn)
}

// headerLinesRanged reads one header field of a range and recovers cut
// compressed answers: the missing tail is asked for again at a different size,
// or the range is halved when nothing arrived at all.
func (c *Conn) headerLinesRanged(header string, begin, end int, fn func(number int, value []byte) error) error {
	if begin > end {
		return nil
	}
	todo := []span{{begin, end}}
	recoveries := 0
	for len(todo) > 0 {
		s := todo[0]
		todo = todo[1:]
		seen := s.a - 1
		err := c.headerLinesOnce(header, s.a, s.b, func(n int, v []byte) error {
			if n <= seen || n > s.b {
				return nil // out of order or already delivered
			}
			seen = n
			return fn(n, v)
		})
		if !errors.Is(err, errTruncated) {
			if err != nil {
				return err
			}
			continue
		}
		if recoveries++; recoveries > maxRecoveries {
			return fmt.Errorf("%w: %d times in XHDR %s %d-%d", ErrStreamCut, recoveries, header, begin, end)
		}
		spans, ok := recoverSpans(s, seen)
		if !ok {
			return fmt.Errorf("%w: XHDR %s %d", ErrStreamCut, header, s.a)
		}
		todo = append(spans, todo...)
	}
	return nil
}

// headerLinesOnce reads one header field of one range in a single request.
func (c *Conn) headerLinesOnce(header string, begin, end int, fn func(number int, value []byte) error) error {
	xz := !c.compress && c.xzhdr
	var werr error
	if xz {
		// XZHDR answers are compressed by definition, so the DATE sentinel is
		// unconditional - independent of XFEATURE negotiation (fence.go)
		werr = c.writeRangedCompressed(fmt.Sprintf("XZHDR %s %d-%d", header, begin, end))
	} else {
		werr = c.writeRanged(fmt.Sprintf("XHDR %s %d-%d", header, begin, end))
	}
	if werr != nil {
		return werr
	}
	code, status, err := c.readStatus()
	if err != nil {
		return err
	}
	var bodyErr error
	switch {
	case code == 221 && xz:
		// the pipelined DATE answer is consumed by the compressed reader
		return c.readXZLines(func(line []byte) error {
			sp := bytes.IndexByte(line, ' ')
			if sp <= 0 {
				return nil
			}
			n, err := strconv.Atoi(string(line[:sp]))
			if err != nil {
				return nil
			}
			return fn(n, line[sp+1:])
		})
	case code == 221:
		bodyErr = c.readLines(status, func(line []byte) error {
			sp := bytes.IndexByte(line, ' ')
			if sp <= 0 {
				return nil
			}
			n, err := strconv.Atoi(string(line[:sp]))
			if err != nil {
				return nil
			}
			return fn(n, line[sp+1:])
		})
	case code == 420 || code == 423:
		// no articles in this range
	default:
		if xz && (code == 500 || code == 501 || code == 502) {
			// refuses XZHDR although it advertised it: plain requests from here
			c.xzhdr = false
		}
		bodyErr = Error{code, status}
	}
	if c.compress || xz {
		if serr := c.consumeSentinel(); serr != nil {
			return serr
		}
	}
	if code == 420 || code == 423 {
		return nil
	}
	return bodyErr
}

// HeaderLinesPipelined sends one XHDR per range at once (pipelining, RFC 3977 3.5) and
// reads the answers in order; fn gets the index of the range with every line. This hides
// the server's waiting time per request without opening more connections. A server error
// for one range is returned after all answers have been read, so the connection stays in
// sync. On a connection whose server offers XZHDR instead of XFEATURE compression the
// requests go out as XZHDR - same pipelining, same results.
func (c *Conn) HeaderLinesPipelined(header string, ranges [][2]int, fn func(rangeIndex, number int, value []byte) error) error {
	results, err := c.HeaderLinesPipelinedDetailed(header, ranges, fn)
	if err != nil {
		return err
	}
	for _, err := range results {
		if err != nil {
			return err
		}
	}
	return nil
}

// HeaderLinesPipelinedDetailed is HeaderLinesPipelined with one result per
// range. A range the server rejects does not make the successful ranges around
// it look failed. A transport error is repeated for the range it happened in
// and all following ranges, because their answers can no longer be read.
func (c *Conn) HeaderLinesPipelinedDetailed(header string, ranges [][2]int, fn func(rangeIndex, number int, value []byte) error) ([]error, error) {
	if c.isClosed() {
		return nil, ProtocolError("connection closed")
	}
	if c.br != nil {
		if err := c.br.discard(); err != nil {
			return nil, err
		}
		c.br = nil
	}
	xz := !c.compress && c.xzhdr
	command := "XHDR"
	if xz {
		command = "XZHDR"
	}
	var b strings.Builder
	for _, r := range ranges {
		fmt.Fprintf(&b, "%s %s %d-%d\r\n", command, header, r[0], r[1])
		if c.compress || xz {
			// a DATE after every compressed request: its answer ends a stream
			// the server cut, so the cut is recognised at once (see fence.go)
			b.WriteString("DATE\r\n")
		}
	}
	if _, err := io.WriteString(c.conn, b.String()); err != nil {
		return nil, err
	}
	results := make([]error, len(ranges))
	type cut struct {
		i    int
		a, b int
	}
	var cuts []cut
	desynced := false
	for i := range ranges {
		code, status, err := c.readStatus()
		if err != nil {
			for j := i; j < len(ranges); j++ {
				results[j] = err
			}
			return results, nil
		}
		seen := ranges[i][0] - 1
		var bodyErr error
		sentinelDone := false
		switch {
		case code == 420 || code == 423:
			// no articles in this range
		case code != 221:
			if xz && (code == 500 || code == 501 || code == 502) {
				// refuses XZHDR although it advertised it: plain requests from here
				c.xzhdr = false
			}
			results[i] = Error{code, status}
		default:
			idx := i
			cb := func(line []byte) error {
				sp := bytes.IndexByte(line, ' ')
				if sp <= 0 {
					return nil
				}
				n, err := strconv.Atoi(string(line[:sp]))
				if err != nil {
					return nil
				}
				if n <= seen || n > ranges[idx][1] {
					return nil // out of order or already delivered
				}
				seen = n
				return fn(idx, n, line[sp+1:])
			}
			if xz {
				// the pipelined DATE answer is consumed by the compressed reader
				bodyErr = c.readXZLines(cb)
				sentinelDone = true
			} else {
				bodyErr = c.readLines(status, cb)
			}
		}
		if c.compress || (xz && !sentinelDone) {
			if serr := c.consumeSentinel(); serr != nil {
				// the connection is out of sync: the answers behind this one
				// can no longer be read
				for j := i; j < len(ranges); j++ {
					results[j] = serr
				}
				desynced = true
				break
			}
		}
		switch {
		case errors.Is(bodyErr, errTruncated):
			// the lines up to the cut were delivered; what is missing is
			// asked for again after the pipeline, one range at a time
			if seen < ranges[i][1] {
				cuts = append(cuts, cut{i, seen + 1, ranges[i][1]})
			}
		case bodyErr != nil:
			results[i] = bodyErr
			for j := i + 1; j < len(ranges); j++ {
				results[j] = bodyErr
			}
			return results, nil
		}
	}
	if desynced {
		return results, nil
	}
	for _, ct := range cuts {
		idx := ct.i
		if err := c.headerLinesRanged(header, ct.a, ct.b, func(n int, v []byte) error {
			return fn(idx, n, v)
		}); err != nil {
			results[idx] = err
		}
	}
	return results, nil
}

// OverviewLines streams the overview lines of articles begin..end to fn, raw (tab
// separated, see ParseOverviewLine), in ascending order and exactly once per
// article. OVER is tried once per connection; a server that rejects it gets
// XOVER directly afterwards, saving a round trip per request. On a connection
// whose server offers XZVER instead of XFEATURE compression the request goes
// out as XZVER - same contract, compressed (see xzver.go). A compressed
// answer the server never finishes (the 4,096-byte fault, see fence.go) is
// recovered transparently: the missing tail is asked for again at a different
// size, or the range is halved when nothing arrived at all.
func (c *Conn) OverviewLines(begin, end int, fn func(line []byte) error) error {
	if begin > end {
		return nil
	}
	if !c.compress && c.xzver {
		// the server refused XFEATURE but offers XZVER: the same lines and
		// the same ordering/recovery contract, compressed
		return c.CompressedOverviewLines(begin, end, fn)
	}
	todo := []span{{begin, end}}
	recoveries := 0
	for len(todo) > 0 {
		s := todo[0]
		todo = todo[1:]
		seen := s.a - 1
		err := c.overviewLinesOnce(s.a, s.b, func(line []byte) error {
			n, ok := leadingNumber(line)
			if !ok || n <= seen || n > s.b {
				return nil // not ours, out of order or already delivered
			}
			seen = n
			return fn(line)
		})
		if !errors.Is(err, errTruncated) {
			if err != nil {
				return err
			}
			continue
		}
		if recoveries++; recoveries > maxRecoveries {
			return fmt.Errorf("%w: %d times in XOVER %d-%d", ErrStreamCut, recoveries, begin, end)
		}
		spans, ok := recoverSpans(s, seen)
		if !ok {
			return fmt.Errorf("%w: XOVER %d", ErrStreamCut, s.a)
		}
		todo = append(spans, todo...)
	}
	return nil
}

// overviewLinesOnce reads the overview of one range in a single request. OVER
// is tried once per connection; a server that rejects it gets XOVER directly
// afterwards.
func (c *Conn) overviewLinesOnce(begin, end int, fn func(line []byte) error) error {
	for {
		command := "XOVER"
		if !c.noOver {
			command = "OVER"
		}
		if err := c.writeRanged(fmt.Sprintf("%s %d-%d", command, begin, end)); err != nil {
			return err
		}
		code, status, err := c.readStatus()
		if err != nil {
			return err
		}
		var bodyErr error
		switch {
		case code == 224:
			bodyErr = c.readLines(status, fn)
		case code == 420 || code == 423:
			// no articles in this range
		default:
			bodyErr = Error{code, status}
		}
		if c.compress {
			if serr := c.consumeSentinel(); serr != nil {
				return serr
			}
		}
		if !c.noOver && (code == 500 || code == 400) {
			// 400: wrong answer of some providers for "unknown"
			c.noOver = true
			continue
		}
		if code == 420 || code == 423 {
			return nil
		}
		return bodyErr
	}
}

// writeRanged writes a ranged request in a single write, followed by DATE when
// compression is in use: the DATE answer ends a stream the server cut, so the
// cut is recognised at once instead of after a stall timeout (see fence.go).
func (c *Conn) writeRanged(cmdline string) error {
	if c.isClosed() {
		return ProtocolError("connection closed")
	}
	if c.br != nil {
		if err := c.br.discard(); err != nil {
			return err
		}
		c.br = nil
	}
	if strings.ContainsAny(cmdline, "\r\n\x00") {
		word, _, _ := strings.Cut(cmdline, " ")
		return fmt.Errorf("%w (%.20q)", ErrBadCommand, word)
	}
	if c.compress {
		cmdline += "\r\nDATE"
	}
	_, err := io.WriteString(c.conn, cmdline+"\r\n")
	return err
}

// readStatus reads one status line (like cmd, without sending anything).
func (c *Conn) readStatus() (code uint, line string, err error) {
	c.dropRepeatedSum()
	line, err = c.r.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimSpace(line)
	if len(line) < 4 || line[3] != ' ' {
		return 0, "", ProtocolError("short response: " + line)
	}
	i, err := strconv.ParseUint(line[0:3], 10, 0)
	if err != nil {
		return 0, "", ProtocolError("invalid response code: " + line)
	}
	return uint(i), line[4:], nil
}

// readLines reads a multi-line body, compressed if the status line says so, and calls fn
// for every line without CRLF and dot-unstuffed.
func (c *Conn) readLines(status string, fn func([]byte) error) error {
	if !c.compress || !strings.Contains(strings.ToUpper(status), "COMPRESS=GZIP") {
		return scanBody(c.r, fn)
	}
	head, err := c.r.Peek(2)
	if err != nil {
		return err
	}
	// the guard feeds the stream to the decompressor byte by byte - flate then
	// reads no further than its stream, so the next answer stays in c.r - and
	// stops where the pipelined DATE answer begins if the server cut the stream
	g := &guard{r: c.r}
	defer g.sync() // the bytes handed out leave c.r before anyone reads on
	var zr io.ReadCloser
	if head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(g)
		if err != nil {
			return err
		}
		gz.Multistream(false)
		zr = gz
	} else if zr, err = zlib.NewReader(g); err != nil {
		return err
	}
	sum := adler32.New() // of the decompressed data, to know a doubled checksum (see Conn.lastSum)
	dr := bufio.NewReaderSize(io.TeeReader(zr, sum), 256*1024)
	cbErr := scanBody(dr, fn)
	if g.hit {
		// a cut stream: the partial last line is dropped, the rest was delivered
		return errTruncated
	}
	if _, err := io.Copy(io.Discard, dr); err != nil { // checksum, end of stream
		if g.hit {
			return errTruncated
		}
		return err
	}
	zr.Close()
	c.lastSum = sum.Sum(nil)
	return cbErr
}

// scanBody reads lines until the terminating "." line. After fn returned an error, the
// remaining lines are read and dropped, and that error is returned.
func scanBody(r *bufio.Reader, fn func([]byte) error) error {
	var cbErr error
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull { // very long line: assemble it
			buf := append([]byte(nil), line...)
			for err == bufio.ErrBufferFull {
				line, err = r.ReadSlice('\n')
				buf = append(buf, line...)
			}
			line = buf
		}
		if err != nil {
			return err // a body ends with the "." line, also inside a compressed stream
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 1 && line[0] == '.' {
			if cbErr == ErrStop {
				return nil
			}
			return cbErr
		}
		if cbErr != nil {
			continue
		}
		if len(line) > 1 && line[0] == '.' && line[1] == '.' {
			line = line[1:]
		}
		cbErr = fn(line)
	}
}

// ParseDate parses a date as found in Date headers.
func ParseDate(date string) (time.Time, error) {
	return parseDate(strings.TrimSpace(date))
}
