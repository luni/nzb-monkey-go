package nntp

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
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
	if _, _, err := c.cmd(224, "XZVER %d-%d", begin, end); err != nil {
		return nil, err
	}
	reader, err := newCompressedOverviewReader(c.r)
	if err != nil {
		return nil, err
	}
	return bufio.NewReaderSize(reader, 128*1024), nil
}

// compressedOverviewReader converts the supported XZVER wire dialects into
// the same response shape as an uncompressed OVER response: overview lines
// followed by a terminating dot line. XZVER was never standardized: Astraweb
// documented it as yEnc-encoded deflate data with a plaintext NNTP terminator,
// while Diablo-based servers send a binary zlib stream with the terminator
// inside the compressed data.
type compressedOverviewReader struct {
	wire      *bufio.Reader
	format    xzverFormat
	inflate   io.ReadCloser
	transport io.Reader
	lines     *bufio.Reader
	pending   []byte
	finished  bool
}

func newCompressedOverviewReader(wire *bufio.Reader) (*compressedOverviewReader, error) {
	magic, err := wire.Peek(len(xzverYBegin))
	if err != nil {
		return nil, err
	}

	if bytes.Equal(magic, []byte(xzverYBegin)) {
		yenc := newYEncCompressedReader(wire)
		compressed := bufio.NewReaderSize(yenc, 32*1024)
		// The yEnc-framed Astraweb dialect carries raw deflate data. Do not
		// sniff for a zlib header here: a raw deflate stream can legitimately
		// start with bytes that satisfy the zlib header checksum, making the
		// two formats fundamentally ambiguous without out-of-band knowledge.
		inflate := flate.NewReader(compressed)
		stream := newCompressedOverviewStream(wire, xzverFormatYEnc, inflate)
		stream.transport = compressed
		return stream, nil
	}

	zr, err := zlib.NewReader(wire)
	if err != nil {
		return nil, err
	}
	return newCompressedOverviewStream(wire, xzverFormatBinaryZlib, zr), nil
}

func newCompressedOverviewStream(wire *bufio.Reader, format xzverFormat, inflate io.ReadCloser) *compressedOverviewReader {
	r := &compressedOverviewReader{
		wire:    wire,
		format:  format,
		inflate: inflate,
	}
	r.lines = bufio.NewReaderSize(inflate, 128*1024)
	return r
}

func (r *compressedOverviewReader) Read(p []byte) (int, error) {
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

func (r *compressedOverviewReader) nextLine() error {
	line, err := r.lines.ReadString('\n')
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
		return err
	}
	if err := r.finishCompressedPayload(); err != nil {
		return err
	}
	r.pending = []byte(".\r\n")
	r.finished = true
	return nil
}

func isNNTPDotLine(line string) bool {
	return strings.TrimRight(line, "\r\n") == "."
}

// finishEmbeddedTerminator drains the compressed stream after the terminator
// line. The checksum bytes of a zlib stream do not produce output, so stopping
// as soon as the dot line appears would leave those bytes on the NNTP
// connection and corrupt the next response.
func (r *compressedOverviewReader) finishEmbeddedTerminator() error {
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
func (r *compressedOverviewReader) finishCompressedPayload() error {
	if err := r.drainTransport(); err != nil {
		return err
	}
	if err := r.inflate.Close(); err != nil {
		return err
	}
	if r.format == xzverFormatBinaryZlib {
		return consumeNNTPDotLine(r.wire)
	}
	return nil
}

// drainTransport consumes the rest of the yEnc transport framing after the
// compressed bitstream ends. Deflate and zlib both terminate before their input
// reaches EOF, so without this step the =yend line and plaintext NNTP
// terminator would remain queued as if they were the next response.
func (r *compressedOverviewReader) drainTransport() error {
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
	return consumeNNTPDotLine(r.wire)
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
