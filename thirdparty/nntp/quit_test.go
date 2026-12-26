package nntp

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// TestQuitDuringRead: Quit from another goroutine while an answer is still being read
// must not touch the reader (it used to read the QUIT answer with the same buffered
// reader, a data race that crashed with "slice bounds out of range"). The read in
// progress ends with an error, the server gets QUIT, and the connection is not reused.
func TestQuitDuringRead(t *testing.T) {
	cli, srv := net.Pipe()
	gotQuit := make(chan struct{})
	go func() {
		r := bufio.NewReader(srv)
		fmt.Fprint(srv, "200 ready\r\n")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			switch strings.TrimSpace(line) {
			case "DATE":
				fmt.Fprint(srv, "111 2026") // the rest of the line never comes
			case "QUIT":
				close(gotQuit)
				srv.Close()
				return
			}
		}
	}()
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	readErr := make(chan error, 1)
	go func() {
		_, err := c.Date()
		readErr <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the read block on the half line
	go c.Quit()
	select {
	case <-gotQuit:
	case <-time.After(3 * time.Second):
		t.Fatal("server got no QUIT")
	}
	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("read in progress succeeded after Quit")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read in progress did not end after Quit")
	}
	if !c.isClosed() {
		t.Fatal("connection not marked as closed")
	}
	if _, err := c.Date(); err == nil {
		t.Fatal("command after Quit succeeded")
	}
	if err := c.Quit(); err != nil {
		t.Fatalf("second Quit: %v", err)
	}
}
