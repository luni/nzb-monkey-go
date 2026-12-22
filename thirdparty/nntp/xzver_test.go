package nntp

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"
)

const xzverTestDateResponse = "111 20261222120000\r\n"

func xzverTestConn(t *testing.T, response []byte) (*Conn, *bytes.Buffer) {
	t.Helper()
	var commands bytes.Buffer
	conn := &Conn{
		conn: faker{Writer: &commands},
		r:    bufio.NewReader(bytes.NewReader(response)),
	}
	return conn, &commands
}

func deflateForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func zlibForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zlib.NewWriter(&out)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func yencForTest(data []byte) []byte {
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
		if c == 0 || c == '\t' || c == '\n' || c == '\r' || c == '=' || c == '.' {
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

func yencResponse(payload []byte, crc uint32) []byte {
	var out bytes.Buffer
	out.WriteString("224 compressed data follows\r\n")
	out.WriteString("=ybegin line=128 size=-1\r\n")
	out.Write(yencForTest(payload))
	fmt.Fprintf(&out, "=yend crc=%08x\r\n", crc)
	out.WriteString(".\r\n")
	return out.Bytes()
}

func readXZVEROverview(t *testing.T, conn *Conn) (string, error) {
	t.Helper()
	reader, err := conn.OverviewReaderCompressed(1, 2)
	if err != nil {
		return "", err
	}
	data, err := io.ReadAll(reader)
	return string(data), err
}

func TestOverviewReaderCompressedWireFormats(t *testing.T) {
	payload := "1\ttest subject one\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n" +
		"2\ttest subject two\tposter@example.org\t22 Dec 2026 12:01:00 +0000\t<2@example.org>\t\t456\t20\r\n"

	tests := []struct {
		name     string
		response func(t *testing.T) []byte
	}{
		{
			name: "yenc raw deflate plaintext terminator",
			response: func(t *testing.T) []byte {
				compressed := deflateForTest(t, []byte(payload))
				return yencResponse(compressed, crc32.ChecksumIEEE(compressed))
			},
		},
		{
			name: "diablo binary zlib embedded terminator",
			response: func(t *testing.T) []byte {
				return append([]byte("224 compressed data follows\r\n"), zlibForTest(t, []byte(payload+".\r\n"))...)
			},
		},
		{
			name: "binary zlib plaintext terminator",
			response: func(t *testing.T) []byte {
				response := append([]byte("224 compressed data follows\r\n"), zlibForTest(t, []byte(payload))...)
				return append(response, ".\r\n"...)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := append(tt.response(t), xzverTestDateResponse...)
			conn, commands := xzverTestConn(t, response)
			got, err := readXZVEROverview(t, conn)
			if err != nil {
				t.Fatalf("reading compressed overview: %v", err)
			}
			if want := payload + ".\r\n"; got != want {
				t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
			}
			if _, err := conn.Date(); err != nil {
				t.Fatalf("connection is not synchronized after compressed response: %v", err)
			}
			if !strings.Contains(commands.String(), "XZVER 1-2\r\nDATE\r\n") {
				t.Fatalf("unexpected commands sent: %q", commands.String())
			}
		})
	}
}

func TestOverviewReaderCompressedEmptyResponse(t *testing.T) {
	tests := []struct {
		name     string
		response func(t *testing.T) []byte
	}{
		{
			name: "yenc raw deflate",
			response: func(t *testing.T) []byte {
				compressed := deflateForTest(t, nil)
				return yencResponse(compressed, crc32.ChecksumIEEE(compressed))
			},
		},
		{
			name: "binary zlib plaintext terminator",
			response: func(t *testing.T) []byte {
				response := append([]byte("224 compressed data follows\r\n"), zlibForTest(t, nil)...)
				return append(response, ".\r\n"...)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := append(tt.response(t), xzverTestDateResponse...)
			conn, _ := xzverTestConn(t, response)
			got, err := readXZVEROverview(t, conn)
			if err != nil {
				t.Fatalf("reading empty compressed overview: %v", err)
			}
			if got != ".\r\n" {
				t.Fatalf("wrong empty response %q", got)
			}
			if _, err := conn.Date(); err != nil {
				t.Fatalf("connection is not synchronized after compressed response: %v", err)
			}
		})
	}
}

func TestOverviewReaderCompressedYEncRawDeflateZlibLookingPrefix(t *testing.T) {
	// This is a valid raw deflate stream consisting of a non-final stored
	// block followed by a final empty stored block. Its first two bytes also
	// satisfy all zlib header checks, so header sniffing would misdecode it.
	payload := []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaa\r\n")
	compressed := append([]byte{0x08, 0x1d, 0x00, 0xe2, 0xff}, payload...)
	compressed = append(compressed, 0x01, 0x00, 0x00, 0xff, 0xff)
	response := append(yencResponse(compressed, crc32.ChecksumIEEE(compressed)), xzverTestDateResponse...)
	conn, _ := xzverTestConn(t, response)
	got, err := readXZVEROverview(t, conn)
	if err != nil {
		t.Fatalf("reading compressed overview: %v", err)
	}
	if want := string(payload) + ".\r\n"; got != want {
		t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection is not synchronized after compressed response: %v", err)
	}
}

func TestOverviewReaderCompressedFinalLineWithoutCRLF(t *testing.T) {
	payload := "1\ttest subject one\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n" +
		"2\ttest subject two\tposter@example.org\t22 Dec 2026 12:01:00 +0000\t<2@example.org>\t\t456\t20"
	compressed := deflateForTest(t, []byte(payload))
	response := append(yencResponse(compressed, crc32.ChecksumIEEE(compressed)), xzverTestDateResponse...)
	conn, _ := xzverTestConn(t, response)
	got, err := readXZVEROverview(t, conn)
	if err != nil {
		t.Fatalf("reading compressed overview: %v", err)
	}
	if want := payload + "\r\n.\r\n"; got != want {
		t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection is not synchronized after compressed response: %v", err)
	}
}

func TestDecodeYEncTransportLineUnstuffsLeadingDot(t *testing.T) {
	// After NNTP dot-unstuffing, the initial dot decodes to byte 4 and the
	// second byte decodes to 160.
	decoded, err := decodeYEncTransportLine([]byte("..\xca"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, []byte{4, 160}) {
		t.Fatalf("wrong decoded bytes: %v", decoded)
	}
}

func TestOverviewReaderCompressedYEncCRCError(t *testing.T) {
	payload := []byte("1\ttest subject\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n")
	compressed := deflateForTest(t, payload)
	conn, _ := xzverTestConn(t, yencResponse(compressed, crc32.ChecksumIEEE(compressed)^1))
	_, err := readXZVEROverview(t, conn)
	if err == nil || !strings.Contains(err.Error(), "CRC mismatch") {
		t.Fatalf("expected yEnc CRC mismatch, got %v", err)
	}
}

func TestOverviewReaderCompressedRejectsTruncatedRawStream(t *testing.T) {
	payload := []byte("1\ttest subject\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n.\r\n")
	compressed := zlibForTest(t, payload)
	response := append([]byte("224 compressed data follows\r\n"), compressed[:len(compressed)/2]...)
	conn, _ := xzverTestConn(t, response)
	_, err := readXZVEROverview(t, conn)
	if err == nil {
		t.Fatal("expected truncated compressed stream error")
	}
}

func TestOverviewReaderCompressedRejectsInvalidRawStream(t *testing.T) {
	conn, _ := xzverTestConn(t, []byte("224 compressed data follows\r\nnot a zlib stream\r\n"))
	if _, err := conn.OverviewReaderCompressed(1, 2); err == nil {
		t.Fatal("expected invalid compressed stream error")
	}
}
