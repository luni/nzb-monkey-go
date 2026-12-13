package main

import (
	"strings"
	"time"

	"github.com/Tensai75/nntpPool"
)

var (
	pool nntpPool.ConnectionPool
)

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
	}, 0)
	if err != nil {
		return err
	}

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

	go func() {
		for {
			time.Sleep(5 * time.Second)
			used, total := pool.Conns()
			Log.Debug("NNTPPool: %d of %d connections in use", used, total)
		}
	}()

	return nil
}
