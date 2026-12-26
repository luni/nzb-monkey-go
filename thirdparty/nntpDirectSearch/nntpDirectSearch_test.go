package nntpDirectSearch

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Tensai75/nntpPool"
)

// A GROUP command on a silently broken connection must not block the setup of
// a scan forever.
func TestSwitchToGroupDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				r := bufio.NewReader(conn)
				fmt.Fprint(conn, "200 test\r\n")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					fields := strings.Fields(line)
					if len(fields) == 0 {
						continue
					}
					switch strings.ToUpper(fields[0]) {
					case "AUTHINFO":
						if len(fields) > 1 && strings.EqualFold(fields[1], "USER") {
							fmt.Fprint(conn, "381 more\r\n")
						} else {
							fmt.Fprint(conn, "281 ok\r\n")
						}
					case "GROUP":
						// never answered: the client deadline must end this command
						io.Copy(io.Discard, conn)
						return
					}
				}
			}()
		}
	}()

	pool, err := nntpPool.New(&nntpPool.Config{
		Host: "127.0.0.1", Port: uint32(listener.Addr().(*net.TCPAddr).Port),
		User: "u", Pass: "p", MaxConns: 1, ConnWaitTime: time.Second,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ds, err := New(pool, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cfg := ds.GetConfig()
	cfg.OverviewTimeout = 1
	if err := ds.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = ds.SwitchToGroup("alt.binaries.test")
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("SwitchToGroup returned %v, want a timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("SwitchToGroup blocked for %s", elapsed)
	}
}
