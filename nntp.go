package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/Tensai75/nntpPool"
)

var (
	pool nntpPool.ConnectionPool
)

// the pool message channels are global and shared by every pool instance of
// the process, so a single forwarder covers all of them - starting one per
// pool would leak a goroutine per scan in serve mode
var poolLogOnce sync.Once

func startPoolLogForwarder() {
	poolLogOnce.Do(func() {
		go func() {
			for {
				select {
				case v := <-nntpPool.LogChan:
					Log.Debug("NNTPPool%v", v)
				case w := <-nntpPool.WarnChan:
					warning := w.Error()
					if strings.Contains(warning, "502") {
						Log.Debug("NNTPPool%v", warning)
					} else {
						Log.Warn("NNTPPool%v", warning)
					}
				}
			}
		}()
	})
}

func initNntpPool(server *UsenetServer) error {
	var err error

	pool, err = nntpPool.New(&nntpPool.Config{
		Name:                  server.Name,
		Host:                  server.Host,
		Port:                  uint32(server.Port),
		SSL:                   server.SSL,
		SkipSSLCheck:          server.SkipCheck,
		User:                  server.Username,
		Pass:                  server.Password,
		ConnWaitTime:          time.Duration(10) * time.Second,
		MaxConns:              uint32(server.Connections),
		IdleTimeout:           30 * time.Second,
		HealthCheck:           true,
		MaxConnErrors:         3,
		MaxTooManyConnsErrors: 0,
		Compression:           conf.Directsearch.FastScan && conf.Directsearch.Compression,
	}, 0)
	if err != nil {
		return err
	}
	startPoolLogForwarder()

	return nil
}

// logPoolUsage reports pool usage statistics every few seconds until the
// scan context ends. It captures the pool instance so repeated scans of the
// multi-server fallback neither race on the global variable nor accumulate
// goroutines.
func logPoolUsage(ctx context.Context, p nntpPool.ConnectionPool) {
	go func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				used, total := p.Conns()
				Log.Debug("NNTPPool: %d of %d connections in use", used, total)
			}
		}
	}()
}
