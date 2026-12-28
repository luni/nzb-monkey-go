// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package nntp

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func TestSanityChecks(t *testing.T) {
	if _, err := Dial("", ""); err == nil {
		t.Fatal("Dial should require at least a destination address.")
	}
}

type faker struct {
	io.Writer
}

func (f faker) Close() error {
	return nil
}

type stagedReader struct {
	lines [][]byte
	next  int
}

func newStagedReader(s string) *stagedReader {
	parts := strings.SplitAfter(s, "\n")
	lines := make([][]byte, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			lines = append(lines, []byte(part))
		}
	}
	return &stagedReader{lines: lines}
}

func (r *stagedReader) Read(p []byte) (int, error) {
	if r.next >= len(r.lines) {
		return 0, io.EOF
	}
	n := copy(p, r.lines[r.next])
	if n == len(r.lines[r.next]) {
		r.next++
		return n, nil
	}
	r.lines[r.next] = r.lines[r.next][n:]
	return n, nil
}

func TestSetDeadlines(t *testing.T) {
	deadline := time.Now().Add(time.Minute)

	conn := &Conn{conn: faker{}}
	if err := conn.SetDeadline(deadline); err == nil {
		t.Fatal("SetDeadline should report when the underlying connection does not support deadlines")
	}
	if err := conn.SetReadDeadline(deadline); err == nil {
		t.Fatal("SetReadDeadline should report when the underlying connection does not support deadlines")
	}
	if err := conn.SetWriteDeadline(deadline); err == nil {
		t.Fatal("SetWriteDeadline should report when the underlying connection does not support deadlines")
	}

	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()

	conn = &Conn{conn: client}
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatalf("SetDeadline failed: %v", err)
	}
	if err := conn.SetReadDeadline(deadline); err != nil {
		t.Fatalf("SetReadDeadline failed: %v", err)
	}
	if err := conn.SetWriteDeadline(deadline); err != nil {
		t.Fatalf("SetWriteDeadline failed: %v", err)
	}
}

func TestBasics(t *testing.T) {
	srvScript := strings.Join(strings.Split(basicServer, "\n"), "\r\n")
	clientScript := strings.Join(strings.Split(basicClient, "\n"), "\r\n")

	var cmdbuf bytes.Buffer
	var fake faker
	fake.Writer = &cmdbuf

	conn := &Conn{conn: fake, r: bufio.NewReader(newStagedReader(srvScript))}

	// Test some global commands that don't take arguments
	if _, err := conn.Capabilities(); err != nil {
		t.Fatal("should be able to request CAPABILITIES after connecting: " + err.Error())
	}

	_, err := conn.Date()
	if err != nil {
		t.Fatal("should be able to send DATE: " + err.Error())
	}

	/*
		 Test broken until time.Parse adds this format.
		cdate := time.UTC()
		if sdate.Year != cdate.Year || sdate.Month != cdate.Month || sdate.Day != cdate.Day {
			t.Fatal("DATE seems off, probably erroneous: " + sdate.String())
		}
	*/

	// Test LIST (implicit ACTIVE)
	if _, err = conn.List(); err != nil {
		t.Fatal("LIST should work: " + err.Error())
	}

	tt := time.Date(2010, time.March, 01, 00, 0, 0, 0, time.UTC)

	const grp = "gmane.comp.lang.go.general"
	_, l, h, err := conn.Group(grp)
	if err != nil {
		t.Fatal("Group shouldn't error: " + err.Error())
	}

	// test STAT, NEXT, and LAST
	if _, _, err = conn.Stat(""); err != nil {
		t.Fatal("should be able to STAT after selecting a group: " + err.Error())
	}
	if _, _, err = conn.Next(); err != nil {
		t.Fatal("should be able to NEXT after selecting a group: " + err.Error())
	}
	if _, _, err = conn.Last(); err != nil {
		t.Fatal("should be able to LAST after a NEXT selecting a group: " + err.Error())
	}

	// Can we grab articles?
	a, err := conn.Article(fmt.Sprintf("%d", l))
	if err != nil {
		t.Fatal("should be able to fetch the low article: " + err.Error())
	}
	body, err := io.ReadAll(a.Body)
	if err != nil {
		t.Fatal("error reading reader: " + err.Error())
	}

	// Test that the article body doesn't get mangled.
	expectedbody := `Blah, blah.
.A single leading .
Fin.
`
	if !bytes.Equal([]byte(expectedbody), body) {
		t.Fatalf("article body read incorrectly; got:\n%s\nExpected:\n%s", body, expectedbody)
	}

	// Test articleReader
	expectedart := `Message-Id: <b@c.d>

Body.
`
	a, err = conn.Article(fmt.Sprintf("%d", l+1))
	if err != nil {
		t.Fatal("shouldn't error reading article low+1: " + err.Error())
	}
	var abuf bytes.Buffer
	_, err = a.WriteTo(&abuf)
	if err != nil {
		t.Fatal("shouldn't error writing out article: " + err.Error())
	}
	actualart := abuf.String()
	if actualart != expectedart {
		t.Fatalf("articleReader broke; got:\n%s\nExpected\n%s", actualart, expectedart)
	}

	// Just headers?
	if _, err = conn.Head(fmt.Sprintf("%d", h)); err != nil {
		t.Fatal("should be able to fetch the high article: " + err.Error())
	}

	// Without an id?
	if _, err = conn.Head(""); err != nil {
		t.Fatal("should be able to fetch the selected article without specifying an id: " + err.Error())
	}

	// How about bad articles? Do they error?
	if _, err = conn.Head(fmt.Sprintf("%d", l-1)); err == nil {
		t.Fatal("shouldn't be able to fetch articles lower than low")
	}
	if _, err = conn.Head(fmt.Sprintf("%d", h+1)); err == nil {
		t.Fatal("shouldn't be able to fetch articles higher than high")
	}

	// Just the body?
	r, err := conn.Body(fmt.Sprintf("%d", l))
	if err != nil {
		t.Fatal("should be able to fetch the low article body" + err.Error())
	}
	if _, err = io.ReadAll(r); err != nil {
		t.Fatal("error reading reader: " + err.Error())
	}

	if _, err = conn.NewNews(grp, tt); err != nil {
		t.Fatal("newnews should work: " + err.Error())
	}

	// NewGroups
	if _, err = conn.NewGroups(tt); err != nil {
		t.Fatal("newgroups shouldn't error " + err.Error())
	}

	// Overview
	overviews, err := conn.Overview(10, 11)
	if err != nil {
		t.Fatal("overview shouldn't error: " + err.Error())
	}
	expectedOverviews := []MessageOverview{
		{10, "Subject10", "Author <author@server>", time.Date(2003, 10, 18, 18, 0, 0, 0, time.FixedZone("", 1800)), "<d@e.f>", []string{}, 1000, 9, []string{}},
		{11, "Subject11", "", time.Date(2003, 10, 18, 19, 0, 0, 0, time.FixedZone("", 1800)), "<e@f.g>", []string{"<d@e.f>", "<a@b.c>"}, 2000, 18, []string{"Extra stuff"}},
	}

	if len(overviews) != len(expectedOverviews) {
		t.Fatalf("returned %d overviews, expected %d", len(overviews), len(expectedOverviews))
	}

	for i, o := range overviews {
		if fmt.Sprint(o) != fmt.Sprint(expectedOverviews[i]) {
			t.Fatalf("in place of %dth overview expected %v, got %v", i, expectedOverviews[i], o)
		}
	}

	if err = conn.Quit(); err != nil {
		t.Fatal("Quit shouldn't error: " + err.Error())
	}

	actualcmds := cmdbuf.String()
	if clientScript != actualcmds {
		t.Fatalf("Got:\n%s\nExpected\n%s", actualcmds, clientScript)
	}
}

var basicServer = `101 Capability list:
VERSION 2
.
111 20100329034158
215 Blah blah
foo 7 3 y
bar 000008 02 m
.
211 100 1 100 gmane.comp.lang.go.general
223 1 <a@b.c> status
223 2 <b@c.d> Article retrieved
223 1 <a@b.c> Article retrieved
220 1 <a@b.c> article
Path: fake!not-for-mail
From: Someone
Newsgroups: gmane.comp.lang.go.general
Subject: [go-nuts] What about base members?
Message-ID: <a@b.c>

Blah, blah.
..A single leading .
Fin.
.
220 2 <b@c.d> article
Message-ID: <b@c.d>

Body.
.
221 100 <c@d.e> head
Path: fake!not-for-mail
Message-ID: <c@d.e>
.
221 100 <c@d.e> head
Path: fake!not-for-mail
Message-ID: <c@d.e>
.
423 Bad article number
423 Bad article number
222 1 <a@b.c> body
Blah, blah.
..A single leading .
Fin.
.
230 list of new articles by message-id follows
<d@e.c>
.
231 New newsgroups follow
.
224 Overview information for 10-11 follows
10	Subject10	Author <author@server>	Sat, 18 Oct 2003 18:00:00 +0030	<d@e.f>		1000	9
11	Subject11		18 Oct 2003 19:00:00 +0030	<e@f.g>	<d@e.f> <a@b.c>	2000	18	Extra stuff
.
205 Bye!
`

var basicClient = `CAPABILITIES
DATE
LIST
GROUP gmane.comp.lang.go.general
STAT
NEXT
LAST
ARTICLE 1
ARTICLE 2
HEAD 100
HEAD
HEAD 0
HEAD 101
BODY 1
NEWNEWS gmane.comp.lang.go.general 20100301 000000 GMT
NEWGROUPS 20100301 000000 GMT
OVER 10-11
QUIT
`

// TestNoGreeting: a server that closes the connection before the first byte of
// its greeting is the silent-refusal case some providers show instead of 502;
// it must be recognizable as ErrNoGreeting. A greeting that breaks off in the
// middle is a different failure and must not carry the sentinel.
func TestNoGreeting(t *testing.T) {
	t.Run("close before any byte", func(t *testing.T) {
		server, client := net.Pipe()
		server.Close() // closed without a single byte
		_, err := newConn(client)
		if !errors.Is(err, ErrNoGreeting) {
			t.Fatalf("want ErrNoGreeting, got %v", err)
		}
	})

	t.Run("greeting breaks off mid-line", func(t *testing.T) {
		server, client := net.Pipe()
		go func() {
			fmt.Fprint(server, "200 read")
			server.Close()
		}()
		_, err := newConn(client)
		if err == nil {
			t.Fatal("truncated greeting should fail")
		}
		if errors.Is(err, ErrNoGreeting) {
			t.Fatalf("a truncated greeting is not the silent-refusal case: %v", err)
		}
	})
}

// A server over its connection limit can answer the greeting itself with a
// refusal code instead of 200/201. That must surface as the coded error, not
// as a healthy connection whose first command then fails unclassifiably.
func TestRefusalGreeting(t *testing.T) {
	t.Run("502 greeting", func(t *testing.T) {
		server, client := net.Pipe()
		go func() {
			fmt.Fprint(server, "502 too many connections\r\n")
		}()
		conn, err := newConn(client)
		if conn != nil {
			t.Fatal("a 502 greeting must not yield a connection")
		}
		if err == nil || len(err.Error()) < 3 || err.Error()[0:3] != "502" {
			t.Fatalf("want a 502 error the pool can classify, got %v", err)
		}
		// the underlying connection is closed: the refusal leaves nothing to reuse
		if _, werr := client.Write([]byte("x")); werr == nil {
			// net.Pipe writes only fail once the local end is closed; a write
			// error is the proof, no error means the close never happened
			t.Fatal("the connection was not closed after the refusal greeting")
		}
	})

	t.Run("healthy greeting still works", func(t *testing.T) {
		server, client := net.Pipe()
		go func() {
			fmt.Fprint(server, "200 posting allowed\r\n")
		}()
		conn, err := newConn(client)
		if err != nil {
			t.Fatalf("healthy greeting failed: %v", err)
		}
		if conn == nil {
			t.Fatal("no connection for a healthy greeting")
		}
	})
}
