package nntp

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"errors"
	"fmt"
	"hash"
	"hash/adler32"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
)

const xzverYBegin = "=ybegin"

type xzverFormat int

const (
	xzverFormatBinaryZlib xzverFormat = iota
	xzverFormatYEnc
)

// OverviewReaderCompressed is like OverviewReader but requests compressed
// overview data via the unstandardized XZVER command. It supports the
// yEnc-framed deflate variant documented by Astraweb and the binary
// zlib-stream variant used by Diablo-based servers.
// The returned reader yields the decompressed body - including the terminating
// "." line - so the contract matches the uncompressed variant exactly.
func (c *Conn) OverviewReaderCompressed(begin, end int) (*bufio.Reader, error) {
	if err := c.writeRangedCompressed(fmt.Sprintf("XZVER %d-%d", begin, end)); err != nil {
		return nil, err
	}
	code, status, err := c.readStatus()
	if err != nil {
		return nil, err
	}
	if code != 224 {
		// the DATE answer still has to be read: the server answered it even
		// though the request itself was refused
		if serr := c.consumeSentinel(); serr != nil {
			return nil, serr
		}
		if code == 500 || code == 501 || code == 502 {
			// the server refuses XZVER outright (it does not have to list it
			// in CAPABILITIES to be asked): uncompressed requests from here
			c.xzver = false
		}
		return nil, Error{code, status}
	}
	reader, err := newCompressedLinesReader(c, c.r)
	if err != nil {
		return nil, err
	}
	return bufio.NewReaderSize(reader, 128*1024), nil
}

// writeRangedCompressed writes one compressed-variant request (XZVER) followed
// by DATE: the answer of the DATE ends a stream the server cut, so the cut is
// recognised at once instead of after a stall timeout (see fence.go). Unlike
// writeRanged the DATE is unconditional: XZVER answers are compressed by
// definition, independent of XFEATURE negotiation.
func (c *Conn) writeRangedCompressed(cmdline string) error {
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
	_, err := io.WriteString(c.conn, cmdline+"\r\nDATE\r\n")
	return err
}

// compressedLinesReader converts the supported XZVER/XZHDR wire dialects into
// the same response shape as an uncompressed OVER/XHDR response: data lines
// followed by a terminating dot line. XZVER and XZHDR were never standardized:
// Astraweb documented them as yEnc-encoded deflate data with a plaintext NNTP
// terminator, while Diablo-based servers send a binary zlib stream with the
// terminator inside the compressed data.
type compressedLinesReader struct {
	conn      *Conn
	wire      *bufio.Reader
	format    xzverFormat
	inflate   io.ReadCloser
	transport io.Reader
	lines     *bufio.Reader
	pending   []byte
	finished  bool
	sum       hash.Hash32 // adler32 of the payload, binary zlib format only
	guard     *guard      // the cut-stream fence, binary zlib format only
	sentinel  bool        // the DATE answer was consumed
}

func newCompressedLinesReader(conn *Conn, wire *bufio.Reader) (*compressedLinesReader, error) {
	magic, err := wire.Peek(len(xzverYBegin))
	if err != nil {
		return nil, err
	}

	if bytes.Equal(magic, []byte(xzverYBegin)) {
		chain := newYEncBlockChainReader(wire)
		// The yEnc-framed Astraweb dialect carries raw deflate data. Do not
		// sniff for a zlib header here: a raw deflate stream can legitimately
		// start with bytes that satisfy the zlib header checksum, making the
		// two formats fundamentally ambiguous without out-of-band knowledge.
		stream := newCompressedLinesStream(conn, wire, xzverFormatYEnc, chain)
		stream.transport = chain
		return stream, nil
	}

	// the guard feeds the stream to the decompressor byte by byte - flate then
	// reads no further than its stream, so the next answer stays in the wire -
	// and stops where the pipelined DATE answer begins if the server cut the
	// stream (the 4,096-byte fault hits XZVER as it hits XFEATURE)
	g := &guard{r: wire}
	zr, err := zlib.NewReader(g)
	if err != nil {
		return nil, err
	}
	stream := newCompressedLinesStream(conn, wire, xzverFormatBinaryZlib, zr)
	stream.guard = g
	// The yEnc dialect is delimited by its framing, but the binary zlib stream
	// ends with an Adler-32 checksum - and a server may send that checksum
	// twice (see Conn.lastSum). Tee the payload so the copy can be told apart
	// from the next response.
	stream.sum = adler32.New()
	stream.lines = bufio.NewReaderSize(io.TeeReader(zr, stream.sum), 128*1024)
	return stream, nil
}

func newCompressedLinesStream(conn *Conn, wire *bufio.Reader, format xzverFormat, inflate io.ReadCloser) *compressedLinesReader {
	r := &compressedLinesReader{
		conn:    conn,
		wire:    wire,
		format:  format,
		inflate: inflate,
	}
	r.lines = bufio.NewReaderSize(inflate, 128*1024)
	return r
}

// storeSum records the finished stream's checksum on the connection so a
// duplicated copy sent by the server can be dropped before the next status.
func (r *compressedLinesReader) storeSum() {
	if r.sum != nil && r.conn != nil {
		r.conn.lastSum = r.sum.Sum(nil)
	}
}

func (r *compressedLinesReader) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.finished {
			return 0, io.EOF
		}
		if err := r.nextLine(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *compressedLinesReader) nextLine() error {
	line, err := r.lines.ReadString('\n')
	if r.cutByServer() {
		return r.finishCut()
	}
	if len(line) > 0 {
		if err != nil {
			if err == io.EOF && !strings.HasSuffix(line, "\n") {
				// Some servers omit the line ending on the last overview row
				// when the NNTP terminator is carried outside the compressed
				// payload. The compressed stream itself is complete and
				// checksummed in that case, so canonicalize the row instead
				// of treating it as a truncation.
				line = strings.TrimRight(line, "\r\n") + "\r\n"
			} else if err != io.EOF {
				return err
			}
		}

		if isNNTPDotLine(line) {
			if err := r.finishEmbeddedTerminator(); err != nil {
				if r.cutByServer() {
					return r.finishCut()
				}
				return err
			}
			r.storeSum()
			if err := r.consumeSentinel(); err != nil {
				return err
			}
			r.pending = []byte(".\r\n")
			r.finished = true
			return nil
		}
		r.pending = []byte(line)
		return nil
	}

	if err == nil {
		return nil
	}
	if err != io.EOF {
		if r.cutByServer() {
			return r.finishCut()
		}
		return err
	}
	if err := r.finishCompressedPayload(); err != nil {
		if r.cutByServer() {
			return r.finishCut()
		}
		return err
	}
	r.storeSum()
	if err := r.consumeSentinel(); err != nil {
		return err
	}
	r.pending = []byte(".\r\n")
	r.finished = true
	return nil
}

// cutByServer reports whether the guard stopped the compressed stream at the
// pipelined DATE answer: the server ended the answer without finishing the
// stream (the 4,096-byte fault).
func (r *compressedLinesReader) cutByServer() bool {
	return r.guard != nil && r.guard.hit
}

// finishCut completes a cut answer: the DATE status line the guard stopped at
// is read, so the connection stays synchronized. The lines decompressed before
// the cut were delivered already; the partial one is dropped. errTruncated
// tells the caller to ask for the missing tail again at a different size.
func (r *compressedLinesReader) finishCut() error {
	r.finished = true
	if err := r.consumeSentinel(); err != nil {
		return err
	}
	return errTruncated
}

// consumeSentinel reads the answer of the DATE pipelined after the XZVER
// request. The guard's handed-out bytes leave the wire first: they still sit
// ahead of the status line there.
func (r *compressedLinesReader) consumeSentinel() error {
	if r.sentinel || r.conn == nil {
		return nil
	}
	r.sentinel = true
	if r.guard != nil {
		r.guard.sync()
	}
	return r.conn.consumeSentinel()
}

func isNNTPDotLine(line string) bool {
	return strings.TrimRight(line, "\r\n") == "."
}

// finishEmbeddedTerminator drains the compressed stream after the terminator
// line. The checksum bytes of a zlib stream do not produce output, so stopping
// as soon as the dot line appears would leave those bytes on the NNTP
// connection and corrupt the next response.
func (r *compressedLinesReader) finishEmbeddedTerminator() error {
	if _, err := io.Copy(io.Discard, r.lines); err != nil {
		return err
	}
	if err := r.drainTransport(); err != nil {
		return err
	}
	return r.inflate.Close()
}

// finishCompressedPayload completes a response whose compressed payload does
// not contain the NNTP terminator. yEnc-framed XZVER has already consumed its
// plaintext terminator as part of the yEnc trailer handling; a binary zlib
// response carries the plaintext terminator after the compressed stream.
func (r *compressedLinesReader) finishCompressedPayload() error {
	if err := r.drainTransport(); err != nil {
		return err
	}
	if err := r.inflate.Close(); err != nil {
		return err
	}
	if r.format == xzverFormatBinaryZlib {
		if r.guard != nil {
			r.guard.sync()
		}
		return consumeNNTPDotLine(r.wire)
	}
	return nil
}

// drainTransport consumes the rest of the yEnc transport framing after the
// compressed bitstream ends. Deflate and zlib both terminate before their input
// reaches EOF, so without this step the =yend line and plaintext NNTP
// terminator would remain queued as if they were the next response.
func (r *compressedLinesReader) drainTransport() error {
	if r.transport == nil {
		return nil
	}
	_, err := io.Copy(io.Discard, r.transport)
	if err == io.EOF {
		err = nil
	}
	return err
}

func consumeNNTPDotLine(r *bufio.Reader) error {
	line, err := r.ReadBytes('\n')
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return err
	}
	if !bytes.Equal(bytes.TrimRight(line, "\r\n"), []byte(".")) {
		return ProtocolError("expected NNTP terminator after compressed overview data")
	}
	return nil
}

// yEncBlockChainReader concatenates the inflated payloads of a possibly
// multi-block yEnc-framed compressed response. Servers split long answers
// into independent blocks (for example one block per 10,000 articles), each
// with its own =ybegin header, deflate stream and CRC checksum; only after
// the last block does the plaintext NNTP terminator follow. It implements
// io.ReadCloser so it can serve as the inflation layer of the overview
// reader, and draining it consumes all remaining blocks in order.
type yEncBlockChainReader struct {
	wire           *bufio.Reader
	transport      *yEncCompressedReader
	buffered       *bufio.Reader
	inflate        io.ReadCloser
	headerConsumed bool
	finished       bool
}

func newYEncBlockChainReader(wire *bufio.Reader) *yEncBlockChainReader {
	return &yEncBlockChainReader{wire: wire}
}

func (c *yEncBlockChainReader) Read(p []byte) (int, error) {
	for {
		if c.finished {
			return 0, io.EOF
		}
		if c.inflate == nil {
			c.startBlock()
		}
		n, err := c.inflate.Read(p)
		if n > 0 {
			return n, nil
		}
		if err != io.EOF {
			return 0, err
		}
		if err := c.endBlock(); err != nil {
			return 0, err
		}
	}
}

// startBlock begins decoding the next yEnc block. For continuation blocks the
// =ybegin line has already been consumed by endBlock.
func (c *yEncBlockChainReader) startBlock() {
	c.transport = newYEncCompressedReader(c.wire)
	c.transport.headerRead = c.headerConsumed
	c.headerConsumed = false
	c.buffered = bufio.NewReaderSize(c.transport, 32*1024)
	c.inflate = flate.NewReader(c.buffered)
}

// endBlock finishes the current block and decides how the response continues:
// a dot line ends the answer, another =ybegin starts the next block.
func (c *yEncBlockChainReader) endBlock() error {
	if err := c.inflate.Close(); err != nil {
		return err
	}
	c.inflate = nil
	// drain the rest of the compressed bitstream of this block. Deflate
	// terminates before its input reaches EOF, so the final bytes may still
	// sit inside the reader pipeline; draining also validates the block CRC.
	if _, err := io.Copy(io.Discard, c.buffered); err != nil {
		return err
	}

	line, err := c.wire.ReadBytes('\n')
	if err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		c.finished = true
		return err
	}
	trimmed := bytes.TrimRight(line, "\r\n")
	if bytes.Equal(trimmed, []byte(".")) {
		c.finished = true
		return nil
	}
	if bytes.HasPrefix(trimmed, []byte(xzverYBegin)) {
		c.headerConsumed = true
		return nil
	}
	c.finished = true
	return ProtocolError("expected NNTP terminator or next yEnc block after compressed overview data")
}

// Close closes the flate reader of the block currently in flight, if any.
func (c *yEncBlockChainReader) Close() error {
	if c.inflate != nil {
		return c.inflate.Close()
	}
	return nil
}

// yEncCompressedReader decodes the yEnc-framed compressed payload used by the
// original XZVER/XZHDR implementations. It consumes the =yend line and the
// plaintext NNTP terminator before reporting EOF, so a fully consumed response
// leaves the connection synchronized for the next command.
type yEncCompressedReader struct {
	wire       *bufio.Reader
	headerRead bool
	ended      bool
	buf        []byte
	crc        uint32
}

func newYEncCompressedReader(wire *bufio.Reader) *yEncCompressedReader {
	return &yEncCompressedReader{wire: wire}
}

func (r *yEncCompressedReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.ended {
			return 0, io.EOF
		}
		if err := r.fill(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (r *yEncCompressedReader) fill() error {
	for len(r.buf) == 0 {
		line, err := r.wire.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			r.ended = true
			return err
		}
		line = bytes.TrimRight(line, "\r\n")

		if !r.headerRead {
			if !bytes.HasPrefix(line, []byte(xzverYBegin)) {
				r.ended = true
				return ProtocolError("invalid XZVER yEnc header")
			}
			r.headerRead = true
			continue
		}

		if bytes.HasPrefix(line, []byte("=yend")) {
			r.ended = true
			if err := r.finish(line); err != nil {
				return err
			}
			return io.EOF
		}

		decoded, err := decodeYEncTransportLine(line)
		if err != nil {
			r.ended = true
			return err
		}
		r.crc = crc32.Update(r.crc, crc32.IEEETable, decoded)
		r.buf = decoded
	}
	return nil
}

func (r *yEncCompressedReader) finish(endLine []byte) error {
	if expected, ok := yEncCRC(endLine); ok && expected != r.crc {
		return ProtocolError("XZVER yEnc CRC mismatch")
	}
	// the plaintext NNTP terminator is not consumed here: long answers are
	// split into several independent yEnc blocks, so the next line may be
	// another =ybegin instead of the terminator. The block chain reader
	// owning the wire makes that decision.
	return nil
}

func yEncCRC(endLine []byte) (uint32, bool) {
	for _, field := range bytes.Fields(endLine) {
		s := string(field)
		for _, prefix := range []string{"crc=", "crc32="} {
			if strings.HasPrefix(s, prefix) {
				value, err := strconv.ParseUint(s[len(prefix):], 16, 32)
				if err == nil {
					return uint32(value), true
				}
			}
		}
	}
	return 0, false
}

func decodeYEncTransportLine(line []byte) ([]byte, error) {
	if bytes.Equal(line, []byte(".")) {
		return nil, ProtocolError("unexpected NNTP terminator inside XZVER yEnc data")
	}
	if bytes.HasPrefix(line, []byte("..")) {
		// NNTP dot-stuffs lines starting with a dot. Some yEnc encoders rely
		// on that transport-layer escaping instead of encoding the leading dot.
		line = line[1:]
	}
	return decodeYEncLine(line)
}

func decodeYEncLine(line []byte) ([]byte, error) {
	decoded := make([]byte, 0, len(line))
	for i := 0; i < len(line); i++ {
		c := line[i]
		if c == '=' {
			i++
			if i >= len(line) {
				return nil, ProtocolError("truncated yEnc escape sequence")
			}
			c = line[i] - 64
		}
		decoded = append(decoded, c-42)
	}
	return decoded, nil
}

// CompressedOverviewLines streams the overview lines of articles first..last to
// fn via XZVER, raw (tab separated), in ascending order and exactly once per
// article - the same contract as OverviewLines, compressed. A compressed answer
// the server never finishes (the 4,096-byte fault, see fence.go) is recovered
// transparently: the missing tail is asked for again at a different size, or
// the range is halved when nothing arrived at all.
func (c *Conn) CompressedOverviewLines(first, last int, fn func(line []byte) error) error {
	if first > last {
		return nil
	}
	todo := []span{{first, last}}
	recoveries := 0
	for len(todo) > 0 {
		s := todo[0]
		todo = todo[1:]
		seen := s.a - 1
		err := c.compressedOverviewLinesOnce(s.a, s.b, func(line []byte) error {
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
			return fmt.Errorf("%w: %d times in XZVER %d-%d", ErrStreamCut, recoveries, first, last)
		}
		spans, ok := recoverSpans(s, seen)
		if !ok {
			return fmt.Errorf("%w: XZVER %d", ErrStreamCut, s.a)
		}
		todo = append(spans, todo...)
	}
	return nil
}

// compressedOverviewLinesOnce reads the overview lines of one range in a single
// XZVER request through the streaming reader API.
func (c *Conn) compressedOverviewLinesOnce(first, last int, fn func(line []byte) error) error {
	reader, err := c.OverviewReaderCompressed(first, last)
	if err != nil {
		// an empty range is answered 420/423 as with plain OVER, not an error
		var e Error
		if errors.As(err, &e) && (e.Code == 420 || e.Code == 423) {
			return nil
		}
		return err
	}
	return scanXZLines(reader, fn)
}

// readXZLines reads the compressed body of an accepted XZHDR or XZVER answer
// and calls fn for every line without CRLF, in order. Both wire dialects are
// detected by the shared compressed reader. The DATE answer pipelined behind
// the request is consumed by the reader, so the connection stays in sync; a
// stream the server cut surfaces as errTruncated.
func (c *Conn) readXZLines(fn func([]byte) error) error {
	reader, err := newCompressedLinesReader(c, c.r)
	if err != nil {
		return err
	}
	return scanXZLines(bufio.NewReaderSize(reader, 128*1024), fn)
}

// scanXZLines reads decompressed lines from the compressed-lines reader of one
// answer and calls fn for every line without CRLF, in order. A callback error
// drains the rest of the answer before it is returned, so the connection stays
// usable (like scanBody); ErrStop is swallowed the same way. A stream the
// server cut surfaces as errTruncated.
func scanXZLines(lines *bufio.Reader, fn func([]byte) error) error {
	var cbErr error
	for {
		line, err := lines.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "." {
			if cbErr == ErrStop {
				return nil
			}
			return cbErr
		}
		if err != nil {
			return err // includes errTruncated
		}
		if trimmed == "" || cbErr != nil {
			continue
		}
		cbErr = fn([]byte(trimmed))
	}
}
