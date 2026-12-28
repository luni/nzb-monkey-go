package nntp

// Tests for the XZHDR/XZVER fallback: a server that refuses XFEATURE COMPRESS
// but lists the compressed variants in CAPABILITIES. The header and overview
// readers then use XZHDR/XZVER transparently - same dialects, same DATE
// sentinel, same cut recovery as XZVER.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"testing"
)

func xzhdrTestConn(t *testing.T, response []byte) (*Conn, *bytes.Buffer) {
	t.Helper()
	var commands bytes.Buffer
	conn := &Conn{
		conn: faker{Writer: &commands},
		r:    bufio.NewReader(bytes.NewReader(response)),
	}
	return conn, &commands
}

// yencStatusResponse is yencResponse with a caller-chosen status line (XZHDR
// answers 221, XZVER 224).
func yencStatusResponse(status string, payload []byte, crc uint32) []byte {
	var out bytes.Buffer
	out.WriteString(status)
	out.WriteString("=ybegin line=128 size=-1\r\n")
	out.Write(yencForTest(payload))
	fmt.Fprintf(&out, "=yend crc=%08x\r\n", crc)
	out.WriteString(".\r\n")
	return out.Bytes()
}

func headerPayload(pairs ...string) string {
	var b strings.Builder
	for i, subj := range pairs {
		fmt.Fprintf(&b, "%d %s\r\n", i+1, subj)
	}
	return b.String()
}

func TestEnableCompressionProbesXZCapabilities(t *testing.T) {
	response := "500 XFEATURE unsupported\r\n" +
		"101 capability list follows\r\n" +
		"VERSION 2\r\n" +
		"XZHDR\r\n" +
		"XZVER\r\n" +
		".\r\n"
	conn, commands := xzhdrTestConn(t, []byte(response))
	if conn.EnableCompression() {
		t.Fatal("XFEATURE was refused but EnableCompression reported success")
	}
	if !conn.xzhdr || !conn.xzver {
		t.Fatalf("capabilities not probed: xzhdr=%v xzver=%v", conn.xzhdr, conn.xzver)
	}
	if !conn.Compressed() {
		t.Fatal("Compressed() must cover the XZHDR/XZVER fallback")
	}
	log := commands.String()
	if !strings.Contains(log, "XFEATURE COMPRESS GZIP TERMINATOR") || !strings.Contains(log, "CAPABILITIES") {
		t.Fatalf("unexpected commands: %q", log)
	}
}

func TestEnableCompressionNoXZCapabilities(t *testing.T) {
	// CAPABILITIES itself refused: the connection stays usable, uncompressed.
	response := "500 XFEATURE unsupported\r\n" +
		"500 no CAPABILITIES\r\n" +
		"221 ok\r\n1 first\r\n.\r\n"
	conn, commands := xzhdrTestConn(t, []byte(response))
	if conn.EnableCompression() {
		t.Fatal("XFEATURE was refused but EnableCompression reported success")
	}
	if conn.xzhdr || conn.xzver || conn.Compressed() {
		t.Fatalf("unexpected flags: xzhdr=%v xzver=%v", conn.xzhdr, conn.xzver)
	}
	var lines int
	if err := conn.HeaderLines("Subject", 1, 1, func(n int, v []byte) error {
		lines++
		return nil
	}); err != nil {
		t.Fatalf("plain XHDR after failed probe: %v", err)
	}
	if lines != 1 || !strings.Contains(commands.String(), "XHDR Subject 1-1\r\n") {
		t.Fatalf("plain read failed, commands: %q", commands.String())
	}
}

func TestEnableCompressionAcceptedSkipsProbe(t *testing.T) {
	conn, commands := xzhdrTestConn(t, []byte("290 ok\r\n"))
	if !conn.EnableCompression() {
		t.Fatal("XFEATURE accepted but EnableCompression failed")
	}
	if strings.Contains(commands.String(), "CAPABILITIES") {
		t.Fatal("CAPABILITIES probed although XFEATURE was accepted")
	}
}

func TestXZHDRZlibDialect(t *testing.T) {
	payload := headerPayload("subject one", "subject two", "subject three")
	response := "221 Subject follows\r\n" +
		string(zlibForTest(t, []byte(payload+".\r\n"))) +
		xzverTestDateResponse + // the DATE pipelined after XZHDR
		xzverTestDateResponse // the verification DATE below
	conn, commands := xzhdrTestConn(t, []byte(response))
	conn.xzhdr = true
	var got []string
	if err := conn.HeaderLines("Subject", 1, 3, func(n int, v []byte) error {
		got = append(got, fmt.Sprintf("%d=%s", n, v))
		return nil
	}); err != nil {
		t.Fatalf("XZHDR read: %v", err)
	}
	if want := []string{"1=subject one", "2=subject two", "3=subject three"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !strings.Contains(commands.String(), "XZHDR Subject 1-3\r\nDATE\r\n") {
		t.Fatalf("unexpected commands: %q", commands.String())
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection out of sync after XZHDR: %v", err)
	}
}

func TestXZHDRYEncDialect(t *testing.T) {
	payload := headerPayload("subject one", "subject two")
	compressed := deflateForTest(t, []byte(payload))
	response := append(
		yencStatusResponse("221 Subject follows\r\n", compressed, crc32.ChecksumIEEE(compressed)),
		xzverTestDateResponse+xzverTestDateResponse...)
	conn, commands := xzhdrTestConn(t, response)
	conn.xzhdr = true
	var got []string
	if err := conn.HeaderLines("Subject", 1, 2, func(n int, v []byte) error {
		got = append(got, fmt.Sprintf("%d=%s", n, v))
		return nil
	}); err != nil {
		t.Fatalf("XZHDR yEnc read: %v", err)
	}
	if want := []string{"1=subject one", "2=subject two"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
	if !strings.Contains(commands.String(), "XZHDR Subject 1-2\r\nDATE\r\n") {
		t.Fatalf("unexpected commands: %q", commands.String())
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection out of sync after XZHDR yEnc: %v", err)
	}
}

func TestXZHDRYEncMultiBlock(t *testing.T) {
	// two yEnc blocks in one answer: servers split large answers into
	// independent blocks, only the last is followed by the NNTP terminator
	block1 := deflateForTest(t, []byte(headerPayload("subject one")))
	block2 := deflateForTest(t, []byte("2 subject two\r\n"))
	var body bytes.Buffer
	body.WriteString("=ybegin line=128 size=-1\r\n")
	body.Write(yencForTest(block1))
	fmt.Fprintf(&body, "=yend crc=%08x\r\n", crc32.ChecksumIEEE(block1))
	body.WriteString("=ybegin line=128 size=-1\r\n")
	body.Write(yencForTest(block2))
	fmt.Fprintf(&body, "=yend crc=%08x\r\n", crc32.ChecksumIEEE(block2))
	body.WriteString(".\r\n")
	response := "221 Subject follows\r\n" + body.String() + xzverTestDateResponse + xzverTestDateResponse
	conn, _ := xzhdrTestConn(t, []byte(response))
	conn.xzhdr = true
	var got []string
	if err := conn.HeaderLines("Subject", 1, 2, func(n int, v []byte) error {
		got = append(got, fmt.Sprintf("%d=%s", n, v))
		return nil
	}); err != nil {
		t.Fatalf("XZHDR multi-block read: %v", err)
	}
	if want := []string{"1=subject one", "2=subject two"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection out of sync after multi-block XZHDR: %v", err)
	}
}

func TestXZHDRPipelined(t *testing.T) {
	var response bytes.Buffer
	// range 1-2: zlib answer; range 3-4: empty (420); range 5-6: zlib answer
	response.WriteString("221 Subject follows\r\n")
	response.Write(zlibForTest(t, []byte(headerPayload("s1", "s2")+".\r\n")))
	response.WriteString(xzverTestDateResponse)
	response.WriteString("420 no articles\r\n")
	response.WriteString(xzverTestDateResponse)
	response.WriteString("221 Subject follows\r\n")
	response.Write(zlibForTest(t, []byte("5 s5\r\n6 s6\r\n.\r\n")))
	response.WriteString(xzverTestDateResponse)
	conn, commands := xzhdrTestConn(t, response.Bytes())
	conn.xzhdr = true
	got := map[int][]int{}
	ranges := [][2]int{{1, 2}, {3, 4}, {5, 6}}
	results, err := conn.HeaderLinesPipelinedDetailed("Subject", ranges, func(i, n int, v []byte) error {
		got[i] = append(got[i], n)
		return nil
	})
	if err != nil {
		t.Fatalf("pipelined call: %v", err)
	}
	for i, res := range results {
		if res != nil {
			t.Fatalf("range %d: %v", i, res)
		}
	}
	if len(got[0]) != 2 || len(got[1]) != 0 || len(got[2]) != 2 {
		t.Fatalf("wrong article distribution: %v", got)
	}
	log := commands.String()
	if !strings.Contains(log, "XZHDR Subject 1-2\r\nDATE\r\nXZHDR Subject 3-4\r\nDATE\r\nXZHDR Subject 5-6\r\nDATE\r\n") {
		t.Fatalf("unexpected commands: %q", log)
	}
}

func TestXZHDRRefusalDowngrades(t *testing.T) {
	// a server that listed XZHDR in CAPABILITIES but refuses it anyway: the
	// range errors out once, the connection falls back to plain XHDR
	response := "500 no XZHDR after all\r\n" +
		xzverTestDateResponse + // the DATE pipelined behind the refused request
		"221 ok\r\n1 s1\r\n2 s2\r\n.\r\n"
	conn, commands := xzhdrTestConn(t, []byte(response))
	conn.xzhdr = true
	err := conn.HeaderLines("Subject", 1, 2, func(n int, v []byte) error { return nil })
	var nntpErr Error
	if !errors.As(err, &nntpErr) || nntpErr.Code != 500 {
		t.Fatalf("expected 500 error, got %v", err)
	}
	if conn.xzhdr {
		t.Fatal("refused XZHDR did not downgrade the connection")
	}
	var lines int
	if err := conn.HeaderLines("Subject", 1, 2, func(n int, v []byte) error {
		lines++
		return nil
	}); err != nil {
		t.Fatalf("plain retry after downgrade: %v", err)
	}
	if lines != 2 {
		t.Fatalf("got %d lines, want 2", lines)
	}
	if !strings.HasSuffix(commands.String(), "XHDR Subject 1-2\r\n") {
		t.Fatalf("expected plain XHDR retry, commands: %q", commands.String())
	}
}

func TestXZVERDelegationAndRefusal(t *testing.T) {
	// OverviewLines on a conn whose server offers XZVER uses it; a refusal
	// falls back to plain overview commands like a missing capability
	overview := "1\tsubject one\tposter\tdate\t<id1>\t\t100\t1\r\n"
	var response bytes.Buffer
	response.WriteString("224 compressed data follows\r\n")
	response.Write(zlibForTest(t, []byte(overview+".\r\n")))
	response.WriteString(xzverTestDateResponse)
	// second call: XZVER refused, plain OVER refused (existing fallback), XOVER works
	response.WriteString("500 no XZVER\r\n")
	response.WriteString(xzverTestDateResponse)
	response.WriteString("400 Unrecognized command\r\n")
	response.WriteString("224 ok\r\n" + overview + ".\r\n")
	conn, commands := xzhdrTestConn(t, response.Bytes())
	conn.xzver = true
	var lines []string
	if err := conn.OverviewLines(1, 1, func(l []byte) error {
		lines = append(lines, string(l))
		return nil
	}); err != nil {
		t.Fatalf("XZVER read: %v", err)
	}
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "1\tsubject one") {
		t.Fatalf("wrong overview lines: %v", lines)
	}
	lines = lines[:0]
	err := conn.OverviewLines(1, 1, func(l []byte) error {
		lines = append(lines, string(l))
		return nil
	})
	var nntpErr Error
	if !errors.As(err, &nntpErr) || nntpErr.Code != 500 {
		t.Fatalf("expected 500 from refused XZVER, got %v", err)
	}
	if conn.xzver {
		t.Fatal("refused XZVER did not downgrade the connection")
	}
	lines = lines[:0]
	if err := conn.OverviewLines(1, 1, func(l []byte) error {
		lines = append(lines, string(l))
		return nil
	}); err != nil {
		t.Fatalf("plain overview after downgrade: %v", err)
	}
	if len(lines) != 1 {
		t.Fatalf("got %d lines, want 1", len(lines))
	}
	log := commands.String()
	i1 := strings.Index(log, "XZVER")
	i2 := strings.Index(log, "\r\nOVER 1-1") // plain OVER only, not XOVER
	i3 := strings.Index(log, "XOVER 1-1")
	if i1 < 0 || i2 < 0 || i3 < 0 || !(i1 < i2 && i2 < i3) {
		t.Fatalf("expected XZVER -> OVER -> XOVER fallback, commands: %q", log)
	}
}

func TestXZHDREmptyRange(t *testing.T) {
	response := "423 no articles in range\r\n" +
		xzverTestDateResponse + // the DATE pipelined behind XZHDR
		xzverTestDateResponse // the verification DATE below
	conn, _ := xzhdrTestConn(t, []byte(response))
	conn.xzhdr = true
	var lines int
	if err := conn.HeaderLines("Subject", 5, 6, func(n int, v []byte) error {
		lines++
		return nil
	}); err != nil {
		t.Fatalf("empty XZHDR range: %v", err)
	}
	if lines != 0 {
		t.Fatalf("got %d lines, want 0", lines)
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection out of sync after empty XZHDR range: %v", err)
	}
}
