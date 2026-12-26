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
// Once compression is enabled, read multi-line answers only with the functions in this
// file: the other functions of this package do not decompress.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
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
// keeps working uncompressed.
func (c *Conn) EnableCompression() bool {
	if _, _, err := c.cmd(290, "XFEATURE COMPRESS GZIP TERMINATOR"); err != nil {
		return false
	}
	c.compress = true
	return true
}

// Compressed reports whether compression is enabled on this connection.
func (c *Conn) Compressed() bool { return c.compress }

// CurrentGroup returns the group selected by the last successful Group call ("" if none),
// so a caller can skip a GROUP command for a connection already in that group.
func (c *Conn) CurrentGroup() string { return c.group }

// HeaderLines streams one header field (e.g. "Subject", "Date") of articles begin..end to
// fn as (article number, value). An empty range (420/423) is not an error.
func (c *Conn) HeaderLines(header string, begin, end int, fn func(number int, value []byte) error) error {
	return c.HeaderLinesPipelined(header, [][2]int{{begin, end}}, func(_ int, n int, v []byte) error { return fn(n, v) })
}

// HeaderLinesPipelined sends one XHDR per range at once (pipelining, RFC 3977 3.5) and
// reads the answers in order; fn gets the index of the range with every line. This hides
// the server's waiting time per request without opening more connections. A server error
// for one range is returned after all answers have been read, so the connection stays in
// sync.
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
	var b strings.Builder
	for _, r := range ranges {
		fmt.Fprintf(&b, "XHDR %s %d-%d\r\n", header, r[0], r[1])
	}
	if _, err := io.WriteString(c.conn, b.String()); err != nil {
		return nil, err
	}
	results := make([]error, len(ranges))
	for i := range ranges {
		code, status, err := c.readStatus()
		if err != nil {
			for j := i; j < len(ranges); j++ {
				results[j] = err
			}
			return results, nil
		}
		if code == 420 || code == 423 {
			continue // no articles in this range
		}
		if code != 221 {
			results[i] = Error{code, status}
			continue
		}
		idx := i
		err = c.readLines(status, func(line []byte) error {
			sp := bytes.IndexByte(line, ' ')
			if sp <= 0 {
				return nil
			}
			n, err := strconv.Atoi(string(line[:sp]))
			if err != nil {
				return nil
			}
			return fn(idx, n, line[sp+1:])
		})
		if err != nil {
			results[i] = err
			for j := i + 1; j < len(ranges); j++ {
				results[j] = err
			}
			return results, nil
		}
	}
	return results, nil
}

// OverviewLines streams the overview lines of articles begin..end to fn, raw (tab
// separated, see ParseOverviewLine). OVER is tried once per connection; a server that
// rejects it gets XOVER directly afterwards, saving a round trip per request.
func (c *Conn) OverviewLines(begin, end int, fn func(line []byte) error) error {
	if !c.noOver {
		code, status, err := c.cmd(224, "OVER %d-%d", begin, end)
		if err == nil {
			return c.readLines(status, fn)
		}
		if code == 420 || code == 423 {
			return nil
		}
		if code != 500 && code != 400 { // 400: wrong answer of some providers for "unknown"
			return err
		}
		c.noOver = true
	}
	code, status, err := c.cmd(224, "XOVER %d-%d", begin, end)
	if err != nil {
		if code == 420 || code == 423 {
			return nil
		}
		return err
	}
	return c.readLines(status, fn)
}

// readStatus reads one status line (like cmd, without sending anything).
func (c *Conn) readStatus() (code uint, line string, err error) {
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
	var zr io.ReadCloser
	if head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(c.r)
		if err != nil {
			return err
		}
		gz.Multistream(false)
		zr = gz
	} else if zr, err = zlib.NewReader(c.r); err != nil {
		return err
	}
	// Go's decompressors stop exactly at the end of a finished stream, so the next answer
	// stays in c.r
	dr := bufio.NewReaderSize(zr, 256*1024)
	cbErr := scanBody(dr, fn)
	if _, err := io.Copy(io.Discard, dr); err != nil { // checksum, end of stream
		return err
	}
	zr.Close()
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
