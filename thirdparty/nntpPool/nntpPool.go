package nntpPool

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Tensai75/nntp"
)

var (
	// message channels
	WarnChan  = make(chan error, 10)  // warning messages (errors which did not cause the pool to fail)
	LogChan   = make(chan string, 10) // informative messages
	DebugChan = make(chan string, 10) // additional debug messages
)

var (
	errMaxConnsShouldBePositive = errors.New("max conns should be greater than 0")
	errConsIsGreaterThanMax     = errors.New("initial amount of connections should be lower than or equal to max conns")
	errPoolWasClosed            = errors.New("connection pool was closed")
	errConnIsNil                = errors.New("connection is nil")
)

type ConnectionPool interface {
	// Returns number of currently used and total opened connections.
	Conns() (uint32, uint32)
	// Returns the maximum number of simultaneously used connections.
	MaxConns() uint32
	// Retrieves connection from pool if it exists or opens new connection.
	Get(ctx context.Context) (*NNTPConn, error)
	// Returns connection to pool.
	Put(conn *NNTPConn)
	// Closes all connections and pool.
	Close()
}

type Config struct {
	// Name for the usenet server
	Name string
	// Usenet server host name or IP address
	Host string
	// Usenet server port number
	Port uint32
	// Use SSL if set to true
	SSL bool
	// Skip SSL certificate check
	SkipSSLCheck bool
	// Username to connect to the usenet server
	User string
	// Password to connect to the usenet server
	Pass string
	// Max number of opened connections.
	MaxConns uint32
	// Time to wait in seconds before trying to re-connect
	ConnWaitTime time.Duration
	// Duartion after idle connections will be closed
	IdleTimeout time.Duration
	// Check health of connection befor passing it on
	HealthCheck bool
	// Number of max "too many connections" errors after which MaxConns is automatically reduced (0 = disabled)
	MaxTooManyConnsErrors uint32
	// Number of max consecutive connection errors after which the pool fails if no connection could be established at all (0 = disabled)
	MaxConnErrors uint32
	// Ask the server to compress multi-line responses (XFEATURE COMPRESS GZIP); ignored if unsupported
	Compression bool
}

// healthCheckGrace: connections idle for less than this are not pinged on Get.
const healthCheckGrace = 5 * time.Second

// silentRefusalWait is the retry delay after a provider refused a connection by
// closing it before the greeting. One provider answering that way blocks the
// account for 15-30 minutes afterwards, and dialing again at once extends the
// block - so unlike a 502/482 answer, which is retried every connWaitTime, a
// silent refusal is probed only once a minute.
const silentRefusalWait = 60 * time.Second

// abortGrace: a connection cut in the middle of an answer still counts on the
// server for a moment (measured on a real provider: up to 2 s). Its pool slot
// stays taken this long so that an immediate replacement is not refused as
// "too many connections". settleTime: a refusal this soon after an own cut is
// settling - the server still counting the cut connections - not proof of a
// smaller account limit. Variables so that tests can shorten them.
var (
	abortGrace = 3 * time.Second
	settleTime = 10 * time.Second
)

// The pool copies both into its fields at creation, so a test shortening them
// for one pool never writes memory another pool's goroutines can still read.

// retryWait is the delay before the next connection attempt. A silent refusal
// gets a longer wait than a 502/482 answer: the provider blocks the account
// for a while after closing connections without a greeting, and dialing again
// at once makes the block longer. A settling refusal retries after the grace
// time instead of the normal cadence: the server just needs a moment to stop
// counting the connections we cut, so waiting longer only stalls the scan.
func (cp *connectionPool) retryWait(silentRefusal, settling bool) time.Duration {
	switch {
	case silentRefusal:
		return silentRefusalWait
	case settling:
		if cp.abortGrace < time.Second {
			return time.Second
		}
		return cp.abortGrace
	}
	return cp.connWaitTime
}

// commandSetupTimeout bounds authentication and compression negotiation.
const commandSetupTimeout = 30 * time.Second

type NNTPConn struct {
	*nntp.Conn
	timestamp time.Time
	closed    bool
}

type connectionPool struct {
	connsMutex sync.RWMutex
	connsChan  chan NNTPConn

	name                  string
	host                  string
	port                  uint32
	ssl                   bool
	skipSslCheck          bool
	user                  string
	pass                  string
	maxConns              uint32
	connWaitTime          time.Duration
	compression           bool
	idleTimeout           time.Duration
	healthCheck           bool
	maxTooManyConnsErrors uint32
	maxConnErrors         uint32

	conns              uint32
	connAttempts       uint32
	lastCut            time.Time // last abruptly closed connection: the server may still count it
	getWaiters         uint32    // Get calls currently blocked waiting for a connection
	abortGrace         time.Duration
	settleTime         time.Duration
	closed             bool
	fatalError         error
	serverLimit        uint32
	tooManyConnsErrors uint32
	connErrors         uint32
	startupWG          sync.WaitGroup
	created            bool
	maxConnsUsed       uint32
}

// Opens new connection pool.
func New(cfg *Config, initialConns uint32) (ConnectionPool, error) {
	switch {
	case cfg.MaxConns <= 0:
		return nil, errMaxConnsShouldBePositive
	case initialConns > cfg.MaxConns:
		return nil, errConsIsGreaterThanMax
	}

	pool := &connectionPool{
		connsMutex: sync.RWMutex{},
		connsChan:  make(chan NNTPConn, cfg.MaxConns),

		name:                  cfg.Name,
		host:                  cfg.Host,
		port:                  cfg.Port,
		ssl:                   cfg.SSL,
		skipSslCheck:          cfg.SkipSSLCheck,
		user:                  cfg.User,
		pass:                  cfg.Pass,
		maxConns:              cfg.MaxConns,
		connWaitTime:          cfg.ConnWaitTime,
		compression:           cfg.Compression,
		idleTimeout:           cfg.IdleTimeout,
		healthCheck:           cfg.HealthCheck,
		maxTooManyConnsErrors: cfg.MaxTooManyConnsErrors,
		maxConnErrors:         cfg.MaxConnErrors,
		abortGrace:            abortGrace,
		settleTime:            settleTime,

		closed:      false,
		fatalError:  nil,
		serverLimit: cfg.MaxConns,
	}

	for i := uint32(0); i < initialConns; i++ {
		pool.startupWG.Add(1)
		pool.addConn()
	}
	pool.startupWG.Wait()
	if pool.fatalError != nil {
		pool.Close()
		return nil, pool.fatalError
	}
	pool.created = true
	if initialConns > 0 && pool.conns < initialConns {
		pool.log(fmt.Sprintf("pool created with errors (%v of %v requested connections available)", pool.conns, initialConns))
	} else {
		pool.log("pool created successfully")
	}
	return pool, nil
}

func (cp *connectionPool) getFatalError() error {
	cp.connsMutex.RLock()
	defer cp.connsMutex.RUnlock()
	return cp.fatalError
}

// Retrieves connection from the pool if it exists or opens new connection.
func (cp *connectionPool) Get(ctx context.Context) (*NNTPConn, error) {
	defer func() {
		cp.connsMutex.Lock()
		defer cp.connsMutex.Unlock()
		usedConns := cp.conns - uint32(len(cp.connsChan))
		if usedConns > cp.maxConnsUsed {
			cp.maxConnsUsed = usedConns
		}
	}()
	for {
		if fatal := cp.getFatalError(); fatal != nil {
			cp.Close()
			return nil, fatal
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()

		case conn, ok := <-cp.connsChan:
			if !ok {
				if fatal := cp.getFatalError(); fatal != nil {
					return nil, fatal
				}
				return nil, errPoolWasClosed
			}
			if !cp.checkConnIsHealthy(conn) {
				continue
			}
			return &conn, nil

		default:
			// The waiter is registered before the dial attempt, not after:
			// otherwise a cut slot released in between would see no waiter,
			// skip its replacement dial, and this Get would starve though the
			// slot is free.
			cp.connsMutex.Lock()
			cp.getWaiters++
			cp.connsMutex.Unlock()
			go cp.addConn()
			var conn NNTPConn
			var ok bool
			select {
			case <-ctx.Done():
				cp.connsMutex.Lock()
				cp.getWaiters--
				cp.connsMutex.Unlock()
				return nil, ctx.Err()
			case conn, ok = <-cp.connsChan:
			}
			cp.connsMutex.Lock()
			cp.getWaiters--
			cp.connsMutex.Unlock()
			if !ok {
				if fatal := cp.getFatalError(); fatal != nil {
					return nil, fatal
				}
				return nil, errPoolWasClosed
			}
			if !cp.checkConnIsHealthy(conn) {
				continue
			}
			return &conn, nil
		}
	}
}

// Returns connection to the pool.
func (cp *connectionPool) Put(conn *NNTPConn) {
	cp.connsMutex.Lock()
	if !cp.closed {
		if conn.closed {
			cp.debug("closing returned connection because it is already closed")
			cp.connsMutex.Unlock()
			cp.closeConn(conn, true)
			return
		}
		select {
		case cp.connsChan <- NNTPConn{Conn: conn.Conn, timestamp: time.Now()}:
			cp.connsMutex.Unlock()
			return
		default:
			cp.debug("closing returned connection because pool is full")
		}
	} else {
		cp.debug("closing returned connection because pool is closed")
	}
	cp.connsMutex.Unlock()
	cp.closeConn(conn, false)
}

// Closes all connections and pool.
func (cp *connectionPool) Close() {
	cp.connsMutex.Lock()
	defer cp.connsMutex.Unlock()
	if cp.closed {
		// pool is already closed
		return
	}
	cp.debug("closing pool")
	if cp.connsChan != nil {
		cp.debug("closing connection channel")
		close(cp.connsChan)
		cp.debug("closing open connections")
		for conn := range cp.connsChan {
			conn.Close()
		}
	}
	cp.closed = true
	cp.conns = 0
	cp.connAttempts = 0
	cp.debug("pool closed")
}

// Returns number of opened connections.
func (cp *connectionPool) Conns() (uint32, uint32) {
	cp.connsMutex.Lock()
	defer cp.connsMutex.Unlock()
	if cp.closed {
		return 0, 0
	} else {
		conns := cp.conns
		return conns - uint32(len(cp.connsChan)), conns
	}
}

// Returns number of max used connections.
func (cp *connectionPool) MaxConns() uint32 {
	return cp.maxConnsUsed
}

// factory function for the new nntp connections
func (cp *connectionPool) factory() (*nntp.Conn, error) {
	var conn *nntp.Conn
	var err error
	if cp.ssl {
		sslConfig := tls.Config{
			InsecureSkipVerify: cp.skipSslCheck,
		}
		conn, err = nntp.DialTLS("tcp", fmt.Sprintf("%v:%v", cp.host, cp.port), &sslConfig)
	} else {
		conn, err = nntp.Dial("tcp", fmt.Sprintf("%v:%v", cp.host, cp.port))
	}
	if err != nil {
		if conn != nil {
			conn.Quit()
		}
		return nil, err
	}
	conn.SetDeadline(time.Now().Add(commandSetupTimeout))
	if err = conn.Authenticate(cp.user, cp.pass); err != nil {
		if conn != nil {
			conn.Quit()
		}
		return nil, err
	}
	if cp.compression && !conn.EnableCompression() {
		// A normal refusal keeps the connection in sync. A timeout or broken stream
		// is indistinguishable here, though, and a late XFEATURE answer would poison
		// the next command; one DATE round trip verifies the connection before use.
		if _, err := conn.Date(); err != nil {
			conn.Quit()
			return nil, fmt.Errorf("compression negotiation left the connection unusable: %w", err)
		}
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

func (cp *connectionPool) addConn() {
	go func() {
		defer func() {
			if !cp.created {
				cp.startupWG.Done()
			}
		}()

		cp.connsMutex.Lock()
		if cp.closed {
			// pool is already closed
			cp.connsMutex.Unlock()
			return
		}
		if cp.connAttempts >= cp.serverLimit {
			// ignoring the connection attempt if there are already too many attempts
			cp.debug(fmt.Sprintf("ignoring new connection attempt (current connection attempts: %v | current server limit: %v connections)", cp.connAttempts, cp.serverLimit))
			cp.connsMutex.Unlock()
			return
		}

		// try to open the connection
		cp.connAttempts++
		cp.connsMutex.Unlock()
		conn, err := cp.factory()
		cp.connsMutex.Lock()

		// abort function for reducing conAttempts counter and closing the connection
		abort := func() {
			cp.connAttempts--
			if conn != nil {
				conn.Quit()
			}
		}

		if cp.closed {
			// if pool was closed meanwhile, abort
			abort()
			cp.connsMutex.Unlock()
			return
		}

		// connection error
		if err != nil {
			cp.error(err)
			// abort and handle error
			abort()
			msg := err.Error()
			// A server that closes the connection before its greeting instead of
			// answering 502 is refusing it as well, but that is only plausible when
			// the account already holds connections - with none open it is a genuine
			// failure. Cut ones count here: conns drops at once when they close, but
			// the server keeps counting them for a moment (which is what the held
			// slots are for), so a scan restarted right after cutting every
			// connection would otherwise look like a genuine failure.
			recentCut := !cp.lastCut.IsZero() && time.Since(cp.lastCut) < cp.abortGrace
			silentRefusal := errors.Is(err, nntp.ErrNoGreeting) && (cp.conns > 0 || recentCut)
			busy := silentRefusal || len(msg) >= 3 && (msg[0:3] == "482" || msg[0:3] == "502")
			// A coded refusal soon after our own cut connections is most likely the
			// server still counting them: settling, not a smaller plan. Silent
			// refusals are deliberately excluded - a provider closing before the
			// greeting blocks the account for a while, and a quick redial extends it.
			settling := busy && !silentRefusal && !cp.lastCut.IsZero() && time.Since(cp.lastCut) < cp.settleTime
			if busy {
				// "too many connections": another client of the account (a download, a second
				// search) holds them. Not a failure: keep retrying every connWaitTime and work
				// with the connections available; never counted towards maxConnErrors.
				if settling {
					cp.debug("connection refused while settling after own cut connections; retrying soon")
				} else if cp.maxTooManyConnsErrors > 0 && cp.conns > 0 {
					cp.tooManyConnsErrors++
					if cp.tooManyConnsErrors >= cp.maxTooManyConnsErrors && cp.serverLimit > cp.conns {
						cp.serverLimit = cp.conns
						cp.error(fmt.Errorf("reducing max connections to %v due to repeated 'too many connections' error", cp.serverLimit))
					}
				}
			} else {
				// handle any other error
				if cp.maxConnErrors > 0 {
					cp.connErrors++
					if cp.connErrors >= cp.maxConnErrors && cp.conns == 0 {
						cp.fatalError = fmt.Errorf("unable to establish a connection  - last error was: %v", err)
						cp.connsMutex.Unlock()
						cp.error(cp.fatalError)
						cp.Close()
						return
					}
				}
			}
			cp.connsMutex.Unlock()
			// retry to connect - a silent refusal gets a longer wait (see
			// retryWait)
			wait := cp.retryWait(silentRefusal, settling)
			go func() {
				cp.debug(fmt.Sprintf("waiting %v seconds for next connection retry", wait))
				time.Sleep(wait)
				cp.addConn()
			}()
			return
		}

		// connection successfull
		cp.tooManyConnsErrors = 0
		cp.connErrors = 0

		select {
		// try to push connection to the connections channel
		case cp.connsChan <- NNTPConn{
			Conn:      conn,
			timestamp: time.Now(),
		}:
			cp.conns++
			cp.debug(fmt.Sprintf("new connection opened (%v of %v connections available)", cp.conns, cp.serverLimit))

		// if the connection channel is full, abort
		default:
			abort()
		}
		cp.connsMutex.Unlock()
	}()
}

func (cp *connectionPool) closeConn(conn *NNTPConn, cut bool) {
	cp.connsMutex.Lock()
	cp.conns--
	if !cut {
		cp.connAttempts--
		conns, limit := cp.conns, cp.serverLimit
		cp.connsMutex.Unlock()
		conn.Close()
		cp.debug(fmt.Sprintf("connection closed (%v of %v connections available)", conns, limit))
		return
	}
	// An abruptly closed connection keeps counting on the server for a moment:
	// its dial slot is only released by releaseCut after abortGrace.
	cp.lastCut = time.Now()
	conns, limit := cp.conns, cp.serverLimit
	cp.connsMutex.Unlock()
	conn.Close()
	cp.debug(fmt.Sprintf("connection cut (%v of %v connections available)", conns, limit))
	time.AfterFunc(cp.abortGrace, cp.releaseCut)
}

// releaseCut frees the dial slot a cut connection still holds. A blocked Get is
// passed a fresh attempt; without demand the slot frees silently so that no
// unneeded connection is dialled.
func (cp *connectionPool) releaseCut() {
	cp.connsMutex.Lock()
	if cp.closed || cp.connAttempts == 0 {
		cp.connsMutex.Unlock()
		return
	}
	cp.connAttempts--
	waiting := cp.getWaiters > 0
	cp.connsMutex.Unlock()
	if waiting {
		go cp.addConn()
	}
}

func (cp *connectionPool) checkConnIsHealthy(conn NNTPConn) bool {
	// closing already closed connection
	if conn.closed {
		cp.debug("closing already closed connection")
		cp.closeConn(&conn, false)
		return false
	}
	// closing expired connection
	if cp.idleTimeout > 0 &&
		conn.timestamp.Add(cp.idleTimeout).Before(time.Now()) {
		cp.debug("closing expired connection")
		cp.closeConn(&conn, false)
		return false
	}
	// closing unhealthy connection (a connection returned moments ago is healthy:
	// skipping the DATE ping saves a round trip per request in busy scans)
	if cp.healthCheck && conn.timestamp.Add(healthCheckGrace).Before(time.Now()) {
		if err := conn.ping(); err != nil {
			cp.debug("closing unhealthy connection")
			cp.closeConn(&conn, false)
			return false
		}
	}
	return true
}

func (cp *connectionPool) log(text string) {
	select {
	case LogChan <- fmt.Sprintf("%s: %s", cp.name, text):
	default:
	}
}

func (cp *connectionPool) error(err error) {
	select {
	case WarnChan <- fmt.Errorf("%s: %v", cp.name, err):
	default:
	}
}

func (cp *connectionPool) debug(text string) {
	select {
	case DebugChan <- fmt.Sprintf("%s: %v", cp.name, text):
	default:
	}
}

func (c *NNTPConn) Close() {
	if !c.closed {
		if c.Conn != nil {
			go c.Conn.Quit()
		}
		c.closed = true
	}
}

func (c *NNTPConn) ping() error {
	if c.Conn == nil {
		return errConnIsNil
	}
	if err := c.Conn.SetDeadline(time.Now().Add(healthCheckTimeout)); err != nil {
		return err
	}
	_, err := c.Conn.Date()
	if err == nil {
		err = c.Conn.SetDeadline(time.Time{})
	}
	return err
}

// healthCheckTimeout bounds the DATE ping of an idle pooled connection. Without
// it a silently dead connection can block checkout until the TCP stack gives up.
const healthCheckTimeout = 10 * time.Second
