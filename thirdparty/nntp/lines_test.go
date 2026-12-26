package nntp

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"net"
	"strings"
	"testing"
)

// lineServer answers XHDR and XOVER for articles 1..n on one side of a pipe. With
// terminator it accepts XFEATURE COMPRESS GZIP TERMINATOR and then sends every answer as
// one finished stream (zlib, or gzip when useGzip) that contains the "." line. OVER is
// rejected with 400 like some providers do; XHDR for article 666 fails with 430.
func lineServer(srv net.Conn, n int, terminator, useGzip bool, overCalls *int) {
	r := bufio.NewReader(srv)
	fmt.Fprint(srv, "200 ready\r\n")
	compress := false
	for {
		cmd, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd = strings.TrimSpace(cmd)
		f := strings.Fields(cmd)
		switch {
		case cmd == "XFEATURE COMPRESS GZIP TERMINATOR" && terminator:
			compress = true
			fmt.Fprint(srv, "290 ok\r\n")
		case strings.HasPrefix(cmd, "OVER "):
			*overCalls++
			fmt.Fprint(srv, "400 Unrecognized command\r\n")
		case strings.HasPrefix(cmd, "XHDR "), strings.HasPrefix(cmd, "XOVER "):
			var a, b int
			fmt.Sscanf(f[len(f)-1], "%d-%d", &a, &b)
			if a == 666 {
				fmt.Fprint(srv, "430 no such article\r\n")
				continue
			}
			code := "221"
			if f[0] == "XOVER" {
				code = "224"
			}
			var body strings.Builder
			for i := a; i <= b && i <= n; i++ {
				if f[0] == "XOVER" {
					fmt.Fprintf(&body, "%d\tsubject %d\tposter\tdate\t<id%d>\t\t100\t1\r\n", i, i, i)
				} else {
					fmt.Fprintf(&body, "%d %s %d\r\n", i, f[1], i)
				}
			}
			body.WriteString("..dotstuffed\r\n.\r\n")
			if !compress {
				fmt.Fprintf(srv, "%s data follows\r\n%s", code, body.String())
				continue
			}
			var buf bytes.Buffer
			var w interface {
				Write([]byte) (int, error)
				Close() error
			}
			if useGzip {
				w = gzip.NewWriter(&buf)
			} else {
				w = zlib.NewWriter(&buf)
			}
			w.Write([]byte(body.String()))
			w.Close()
			fmt.Fprintf(srv, "%s data follows [COMPRESS=GZIP]\r\n", code)
			srv.Write(buf.Bytes())
		case cmd == "DATE":
			fmt.Fprint(srv, "111 20261205010203\r\n")
		default:
			fmt.Fprint(srv, "500 what\r\n")
		}
	}
}

func TestLines(t *testing.T) {
	for _, tc := range []struct {
		name               string
		terminator, gzipIt bool
	}{
		{"server without compression", false, false},
		{"TERMINATOR, zlib", true, false},
		{"TERMINATOR, gzip", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cli, srv := net.Pipe()
			overCalls := 0
			go lineServer(srv, 5000, tc.terminator, tc.gzipIt, &overCalls)
			c, err := newConn(cli)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Quit()
			if got := c.EnableCompression(); got != tc.terminator || c.Compressed() != tc.terminator {
				t.Fatalf("EnableCompression = %v, want %v", got, tc.terminator)
			}

			// pipelined XHDR: three ranges, the middle one fails; all others arrive
			count := map[int]int{}
			err = c.HeaderLinesPipelined("Subject", [][2]int{{1, 2000}, {666, 700}, {2001, 5000}}, func(i, n int, v []byte) error {
				if string(v) == ".dotstuffed" {
					return nil
				}
				if want := fmt.Sprintf("Subject %d", n); string(v) != want {
					t.Fatalf("article %d: %q, want %q", n, v, want)
				}
				count[i]++
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "430") {
				t.Fatalf("want the 430 of the middle range, got %v", err)
			}
			if count[0] != 2000 || count[1] != 0 || count[2] != 3000 {
				t.Fatalf("lines per range %v", count)
			}

			// the detailed variant reports the failing middle range without implicating its neighbours
			results, err := c.HeaderLinesPipelinedDetailed("Subject", [][2]int{{1, 2}, {666, 700}, {2001, 2002}}, func(i, n int, v []byte) error { return nil })
			if err != nil {
				t.Fatalf("detailed pipelined call: %v", err)
			}
			if len(results) != 3 || results[0] != nil || results[1] == nil || !strings.Contains(results[1].Error(), "430") || results[2] != nil {
				t.Fatalf("detailed range results %v", results)
			}

			// ErrStop skips the rest, the connection stays in sync
			seen := 0
			if err := c.HeaderLines("Date", 1, 5000, func(n int, v []byte) error { seen++; return ErrStop }); err != nil || seen != 1 {
				t.Fatalf("ErrStop: err %v, %d lines", err, seen)
			}
			if _, err := c.Date(); err != nil {
				t.Fatalf("connection out of sync after ErrStop: %v", err)
			}

			// overviews: OVER is rejected once, then XOVER is used directly
			for round := 0; round < 2; round++ {
				lines := 0
				if err := c.OverviewLines(10, 19, func(l []byte) error {
					if _, err := ParseOverviewLine(string(l)); err == nil {
						lines++
					}
					return nil
				}); err != nil || lines != 10 {
					t.Fatalf("round %d: err %v, %d overview lines", round, err, lines)
				}
			}
			if overCalls != 1 {
				t.Fatalf("OVER sent %d times, want 1", overCalls)
			}
		})
	}
}
