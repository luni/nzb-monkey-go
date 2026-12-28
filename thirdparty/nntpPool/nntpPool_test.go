package nntpPool

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestGetCancelledWhileWaiting covers cancellation after Get has started a new
// connection attempt and is waiting for a pooled connection.
func TestGetCancelledWhileWaiting(t *testing.T) {
	pool, err := New(&Config{
		Host:         "127.0.0.1",
		Port:         1,
		User:         "u",
		Pass:         "p",
		MaxConns:     1,
		ConnWaitTime: time.Hour,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := pool.Get(ctx)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Get returned %v, want context.Canceled", err)
		}
		if pool.(*connectionPool).closed {
			t.Fatal("caller cancellation closed the shared pool")
		}
	case <-time.After(time.Second):
		t.Fatal("Get did not unblock after context cancellation")
	}
}

// TestRetryWait covers the retry delay after refused connections: a refusal by
// closing before the greeting is probed far less often than a 502/482 answer,
// because the provider blocks the account for a while and immediate redials
// make the block longer.
func TestRetryWait(t *testing.T) {
	pool := &connectionPool{connWaitTime: 10 * time.Second, abortGrace: abortGrace}
	if got := pool.retryWait(false, false); got != 10*time.Second {
		t.Fatalf("busy refusal retry wait = %v, want connWaitTime", got)
	}
	if got := pool.retryWait(true, false); got != silentRefusalWait {
		t.Fatalf("silent refusal retry wait = %v, want %v", got, silentRefusalWait)
	}
	if silentRefusalWait < time.Minute {
		t.Fatalf("silent refusal wait %v is too short for a 15-30 minute account block", silentRefusalWait)
	}
	// settling: the server just needs a moment to stop counting the cut
	// connections, so the retry comes after the grace time regardless of the
	// normal cadence - waiting connWaitTime would only stall the scan
	if got := pool.retryWait(false, true); got != abortGrace {
		t.Fatalf("settling retry wait = %v, want abortGrace %v", got, abortGrace)
	}
	pool.connWaitTime = time.Second
	if got := pool.retryWait(false, true); got != abortGrace {
		t.Fatalf("settling retry wait = %v, want abortGrace %v", got, abortGrace)
	}
	// a silent refusal right after own cuts still gets the long wait: a quick
	// redial would only extend the provider's account block
	if got := pool.retryWait(true, true); got != silentRefusalWait {
		t.Fatalf("silent settling refusal = %v, want %v", got, silentRefusalWait)
	}
}

// lingerServer is a minimal NNTP server that keeps counting a closed
// connection for a while, like a provider that has not yet noticed an aborted
// answer stream. Connections beyond limit are refused with 502.
type lingerServer struct {
	ln      net.Listener
	limit   int32
	counted atomic.Int32
	refused atomic.Int32
	linger  time.Duration
}

func newLingerServer(t *testing.T, limit int32, linger time.Duration) *lingerServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s := &lingerServer{ln: ln, limit: limit, linger: linger}
	go s.accept()
	return s
}

func (s *lingerServer) addr() string { return s.ln.Addr().(*net.TCPAddr).String() }

func (s *lingerServer) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		if s.counted.Load() >= s.limit {
			s.refused.Add(1)
			go s.refuse(c)
			continue
		}
		s.counted.Add(1)
		go s.serve(c)
	}
}

// refuse answers every command with 502, like a server over the connection
// limit. The greeting is sent normally: a 502 greeting line is swallowed by
// the dial path, the refusal only surfaces when the first command is answered.
func (s *lingerServer) refuse(c net.Conn) {
	defer c.Close()
	c.Write([]byte("200 welcome\r\n"))
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		c.Write([]byte("502 too many connections\r\n"))
	}
}

func (s *lingerServer) serve(c net.Conn) {
	defer func() {
		c.Close()
		if s.linger > 0 {
			time.AfterFunc(s.linger, func() { s.counted.Add(-1) })
		} else {
			s.counted.Add(-1)
		}
	}()
	c.Write([]byte("200 welcome\r\n"))
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		f := strings.Fields(strings.ToUpper(line))
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "AUTHINFO":
			if f[1] == "USER" {
				c.Write([]byte("381 more\r\n"))
			} else {
				c.Write([]byte("281 ok\r\n"))
			}
		case "DATE":
			c.Write([]byte("111 20261205000000\r\n"))
		case "QUIT":
			return // the close still lingers - that is what this server simulates
		}
	}
}

func lingerPool(t *testing.T, s *lingerServer, maxConns uint32, maxTooMany uint32) (*connectionPool, func()) {
	t.Helper()
	host, port, _ := net.SplitHostPort(s.addr())
	var p uint32
	fmt.Sscanf(port, "%d", &p)
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-LogChan:
			case <-WarnChan:
			case <-DebugChan:
			case <-stop:
				return
			}
		}
	}()
	pool, err := New(&Config{
		Host: host, Port: p, User: "u", Pass: "p",
		MaxConns: maxConns, ConnWaitTime: 50 * time.Millisecond,
		MaxTooManyConnsErrors: maxTooMany,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return pool.(*connectionPool), func() { close(stop); pool.Close() }
}

func shortGrace(t *testing.T, grace, settle time.Duration) {
	t.Helper()
	g, st := abortGrace, settleTime
	abortGrace, settleTime = grace, settle
	t.Cleanup(func() { abortGrace, settleTime = g, st })
}

// A cut connection keeps its dial slot for abortGrace, so a replacement is not
// refused while the server still counts the old one.
func TestCutHoldsSlotForGrace(t *testing.T) {
	shortGrace(t, 400*time.Millisecond, 10*time.Second)
	s := newLingerServer(t, 1, 150*time.Millisecond)
	cp, done := lingerPool(t, s, 1, 0)
	defer done()

	conn, err := cp.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	conn.Close() // cut mid-use, like an aborted scan request
	cp.Put(conn)

	if cp.lastCut.IsZero() {
		t.Fatal("cut did not set lastCut")
	}
	if cp.connAttempts != 1 {
		t.Fatalf("cut released the slot at once: connAttempts = %d", cp.connAttempts)
	}
	if cp.conns != 0 {
		t.Fatalf("cut connection still counted open: conns = %d", cp.conns)
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn2, err := cp.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Fatalf("replacement dialled after %v, before abortGrace", elapsed)
	}
	if n := s.refused.Load(); n != 0 {
		t.Fatalf("grace did not prevent the refusal: %d refusals", n)
	}
	cp.Put(conn2)
}

// Refusals while the server still counts own cut connections are settling:
// they retry soon and never count towards the lowered connection limit.
func TestRefusalsAfterCutAreSettling(t *testing.T) {
	shortGrace(t, 150*time.Millisecond, 5*time.Second)
	s := newLingerServer(t, 2, 700*time.Millisecond)
	cp, done := lingerPool(t, s, 3, 2)
	defer done()

	c1, err := cp.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c2, err := cp.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c1.Close() // abrupt cut: the server counts it for 700 ms longer
	cp.Put(c1)
	defer cp.Put(c2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := cp.Get(ctx) // refused a few times, then served once the cut drains
	if err != nil {
		t.Fatal(err)
	}
	cp.Put(conn)

	if n := s.refused.Load(); n == 0 {
		t.Fatal("expected refusals while the cut connection still counted")
	}
	if cp.tooManyConnsErrors != 0 {
		t.Fatalf("settling refusals counted towards the limit: %d", cp.tooManyConnsErrors)
	}
	if cp.serverLimit != 3 {
		t.Fatalf("settling lowered the connection limit to %d", cp.serverLimit)
	}
}

// Refusals without own recent cuts are counted as before and lower the limit.
func TestRefusalsWithoutCutCount(t *testing.T) {
	shortGrace(t, 150*time.Millisecond, 200*time.Millisecond)
	s := newLingerServer(t, 2, 0)
	cp, done := lingerPool(t, s, 3, 2)
	defer done()

	c1, _ := cp.Get(context.Background())
	c2, _ := cp.Get(context.Background())
	defer cp.Put(c1)
	defer cp.Put(c2)

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	cp.Get(ctx) // refused until the context ends; never reaches a connection

	if cp.tooManyConnsErrors < 2 {
		t.Fatalf("unrelated refusals not counted: %d", cp.tooManyConnsErrors)
	}
	if cp.serverLimit != 2 {
		t.Fatalf("limit not lowered to the connections held, got %d", cp.serverLimit)
	}
}

// Every connection of the pool cut, the replacement dial closed before the
// greeting: the server can still be counting the cuts, so this is a refusal,
// not a genuine dial failure - connErrors must stay clear of the fatal count.
func TestSilentRefusalAfterCutIsNotFatal(t *testing.T) {
	shortGrace(t, 5*time.Second, 10*time.Second) // no release during the test: the dial happens with the slot held
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	silent := atomic.Bool{}
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			if silent.Load() {
				c.Close() // over the limit: closed without a word
				continue
			}
			go func(c net.Conn) {
				defer c.Close()
				c.Write([]byte("200 welcome\r\n"))
				r := bufio.NewReader(c)
				for {
					line, rerr := r.ReadString('\n')
					if rerr != nil {
						return
					}
					f := strings.Fields(strings.ToUpper(line))
					if len(f) == 0 {
						continue
					}
					switch f[0] {
					case "AUTHINFO":
						if f[1] == "USER" {
							c.Write([]byte("381 more\r\n"))
						} else {
							c.Write([]byte("281 ok\r\n"))
						}
					case "DATE":
						c.Write([]byte("111 20261205000000\r\n"))
					case "QUIT":
						return
					}
				}
			}(c)
		}
	}()

	host, port, _ := net.SplitHostPort(ln.Addr().String())
	var p uint32
	fmt.Sscanf(port, "%d", &p)
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-LogChan:
			case <-WarnChan:
			case <-DebugChan:
			case <-stop:
				return
			}
		}
	}()
	cp, cerr := New(&Config{
		Host: host, Port: p, User: "u", Pass: "p",
		MaxConns: 2, ConnWaitTime: 50 * time.Millisecond, MaxConnErrors: 1,
	}, 0)
	if cerr != nil {
		t.Fatal(cerr)
	}
	defer func() { close(stop); cp.Close() }()

	c1, cerr := cp.Get(context.Background())
	if cerr != nil {
		t.Fatalf("initial get: %v", cerr)
	}
	c1.Close()
	cp.Put(c1) // cut: conns drops to zero at once, the slot stays taken
	silent.Store(true)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	cp.Get(ctx) // the redial is silently closed; never reaches a connection

	got := cp.(*connectionPool).connErrors
	if got != 0 {
		t.Fatalf("silent refusal after own cuts counted as genuine failure: connErrors=%d", got)
	}
}
