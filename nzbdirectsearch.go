package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Tensai75/fslock"
	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nzbparser"
	progressbar "github.com/schollz/progressbar/v3"
)

var directSearch *nntpDirectSearch.DirectSearch
var startDate int64
var endDate int64

// cache backend state, initialized once per directsearch run after the
// effective server settings are known
var cacheStore cacheBackend
var cacheServerKey string
var cacheTTLDuration time.Duration

var FormatNumberWithApostrophe = func(n uint) string {
	return nntpDirectSearch.FormatNumberWithApostrophe(n)
}

func nzbdirectsearch(engine SearchEngine, name string) error {

	if len(results) > 0 && conf.Directsearch.Skip {
		Log.Info("Results already available. Skipping search based on config settings.")
		return nil
	}

	// validate arguments - without both parameters the post can never be
	// located, so make it explicit rather than a generic engine failure
	if len(args.Groups) == 0 {
		return errors.New("no group provided - the direct search needs the 'g' parameter(s) of the NZBLNK to locate the post")
	}
	if args.UnixDate == 0 {
		return errors.New("no date provided - the direct search needs the 'd' parameter of the NZBLNK to locate the post")
	}
	if conf.Directsearch.Hours <= 0 {
		conf.Directsearch.Hours = 12
	}
	if conf.Directsearch.ForwardHours <= 0 {
		conf.Directsearch.ForwardHours = 12
	}
	if conf.Directsearch.Step <= 0 {
		conf.Directsearch.Step = 20000
	}
	if conf.Directsearch.OverviewTimeout <= 0 {
		conf.Directsearch.OverviewTimeout = 5
	}
	if conf.Directsearch.OverviewRetries <= 0 {
		conf.Directsearch.OverviewRetries = 3
	}
	if conf.Directsearch.BoundariesScannerStep <= 0 {
		conf.Directsearch.BoundariesScannerStep = 500
	}
	if conf.Directsearch.BoundariesScannerTolerance <= 0 {
		conf.Directsearch.BoundariesScannerTolerance = 30
	}
	if conf.Directsearch.Cache {
		initCacheBackend()
	}

	// set start and end date for search
	startDate = args.UnixDate - int64(conf.Directsearch.Hours*60*60)
	endDate = args.UnixDate + int64(60*60*conf.Directsearch.ForwardHours)
	if !args.IsTimestamp {
		endDate += 60 * 60 * 24
	}

	// acquire lock if configured to allow only one instance of the direct search
	if conf.Directsearch.OneInstanceOnly {
		lock, err := acquireLock()
		if err != nil {
			return fmt.Errorf("failed to acquire lock: %v", err)
		}
		defer lock.Unlock()
	}

	// try each configured usenet server until one produces results; a miss
	// or a failure on one server falls back to the next (different provider,
	// different retention)
	servers := directSearchServerList()
	resultsBefore := len(results)
	var lastErr error
	for i := range servers {
		server := &servers[i]
		if err := validateUsenetServer(server); err != nil {
			if len(servers) == 1 {
				return err
			}
			Log.Warn("Skipping usenet server '%s': %v", server.Name, err)
			continue
		}
		if len(servers) > 1 {
			Log.Info("Trying usenet server '%s' (%d/%d)", server.Name, i+1, len(servers))
		}
		if err := directSearchOnServer(server, name); err != nil {
			Log.Error("Direct search on usenet server '%s' failed: %v", server.Name, err)
			lastErr = err
			continue
		}
		if len(results) > resultsBefore {
			return nil
		}
		if i+1 < len(servers) {
			Log.Warn("No result on usenet server '%s' - trying next server", server.Name)
		}
	}
	return lastErr
}

// directSearchServerList returns the usenet servers to try in order. Without
// an imported server list the flat DIRECTSEARCH fields form the single entry.
func directSearchServerList() []UsenetServer {
	if len(conf.Directsearch.Servers) > 0 {
		return conf.Directsearch.Servers
	}
	return []UsenetServer{{
		Name:        conf.Directsearch.Host,
		Host:        conf.Directsearch.Host,
		Port:        conf.Directsearch.Port,
		SSL:         conf.Directsearch.SSL,
		SkipCheck:   conf.Directsearch.SkipCheck,
		Username:    conf.Directsearch.Username,
		Password:    conf.Directsearch.Password,
		Connections: conf.Directsearch.Connections,
	}}
}

func validateUsenetServer(s *UsenetServer) error {
	if s.Username == "" || s.Password == "" {
		return errors.New("no or incomplete credentials for usenet server")
	}
	if s.Host == "" {
		return errors.New("no usenet server host provided")
	}
	if s.Port <= 0 || s.Port > 65535 {
		return errors.New("invalid usenet server port")
	}
	if s.Connections <= 0 {
		s.Connections = 20
	}
	return nil
}

// directSearchOnServer runs the boundaries and message scan for every group
// against one usenet server. Per-group scan errors are logged and treated
// like an empty result; an error is returned only when the server itself
// cannot be used (connection or initialization failure).
func directSearchOnServer(server *UsenetServer, name string) error {

	// initialize nntp pool
	if err := initNntpPool(server); err != nil {
		return err
	}
	defer pool.Close()

	if conf.Directsearch.Cache && cacheStore != nil {
		// providers number articles independently - keep the cache
		// namespace per server
		cacheServerKey = namespaceKey(fmt.Sprintf("%s:%d", strings.ToLower(server.Host), server.Port))
	}

	// initialize direct search
	directSearchCtx, directSearchCtxCancel := context.WithCancel(context.Background())
	defer directSearchCtxCancel()
	logPoolUsage(directSearchCtx, pool)
	var err error
	directSearch, err = nntpDirectSearch.New(pool, directSearchCtx)
	if err != nil {
		return err
	}
	directSearchConfig := nntpDirectSearch.DirectSearchConfig{
		Connections:                uint(server.Connections),
		Step:                       uint(conf.Directsearch.Step),
		OverviewRetries:            uint(conf.Directsearch.OverviewRetries),
		OverviewTimeout:            uint(conf.Directsearch.OverviewTimeout),
		BoundariesScannerStep:      uint(conf.Directsearch.BoundariesScannerStep),
		BoundariesScannerTolerance: uint(conf.Directsearch.BoundariesScannerTolerance),
	}
	err = directSearch.SetConfig(directSearchConfig)
	if err != nil {
		return fmt.Errorf("failed to set direct search config: %v", err)
	}

	// start debug log listener
	go func() {
		for {
			select {
			case <-directSearchCtx.Done():
				return
			case debugLog, ok := <-directSearch.Log:
				if !ok {
					return
				}
				Log.Debug("NNTPDirectSearch: %s", debugLog)
			}
		}
	}()

	// iterate over groups
	var searchInGroupError error
	for i, group := range args.Groups {
		if i > 0 && conf.Directsearch.FirstGroupOnly && searchInGroupError == nil {
			Log.Info("Skipping other groups based on config settings.")
			return nil
		}
		Log.Info("Searching in group '%s' ...", group)

		var nzbFiles []*nzbparser.Nzb
		nzbFiles, searchInGroupError = searchInGroup(group, server)
		if searchInGroupError != nil {
			Log.Error(searchInGroupError.Error())
			continue
		}
		if len(nzbFiles) == 0 {
			Log.Warn("No result found in group '%s'", group)
			continue
		}
		for _, nzb := range nzbFiles {
			nzbparser.MakeUnique(nzb)
			nzbparser.ScanNzbFile(nzb)
			sort.Sort(nzb.Files)
			for id := range nzb.Files {
				sort.Sort(nzb.Files[id].Segments)
			}
			processResult(nzb, name)
		}
	}
	return nil
}

// initCacheBackend validates the cache configuration, initializes the cache
// backend and computes the server namespace key. Caching is always optional:
// any unrecoverable problem disables the cache with a warning instead of
// failing the search. Invalid or incomplete S3 configuration falls back to
// the local backend when its path is usable.
func initCacheBackend() {
	cacheStore = nil

	// TTL: hours since publication, 0 disables expiry; negative or
	// overflowing values are rejected by disabling expiry
	cacheTTLDuration = 0
	ttlHours := conf.Directsearch.CacheTTL
	switch {
	case ttlHours < 0:
		Log.Warn("Invalid negative cache_ttl - cache expiry disabled")
	case int64(ttlHours) > math.MaxInt64/int64(time.Hour):
		Log.Warn("cache_ttl overflows the duration range - cache expiry disabled")
	case ttlHours > 0:
		cacheTTLDuration = time.Duration(ttlHours) * time.Hour
	}

	backendName := strings.ToLower(strings.TrimSpace(conf.Directsearch.CacheBackend))
	if backendName == "" {
		backendName = "local"
	}

	useLocal := backendName == "local"
	switch backendName {
	case "s3":
		cfg, err := validateS3Config(s3Config{
			endpoint:  conf.Directsearch.CacheS3Endpoint,
			region:    conf.Directsearch.CacheS3Region,
			bucket:    conf.Directsearch.CacheS3Bucket,
			prefix:    conf.Directsearch.CacheS3Prefix,
			accessKey: conf.Directsearch.CacheS3AccessKey,
			secretKey: conf.Directsearch.CacheS3SecretKey,
			pathStyle: conf.Directsearch.CacheS3PathStyle,
		})
		if err != nil {
			Log.Warn("Invalid S3 cache configuration: %v - falling back to the local cache backend", err)
			useLocal = true
			break
		}
		backend, err := newS3CacheBackend(cfg)
		if err != nil {
			Log.Warn("Failed to initialize the S3 cache backend: %v - falling back to the local cache backend", err)
			useLocal = true
			break
		}
		cacheStore = backend
	case "local":
	default:
		Log.Warn("Unknown cache_backend %q - falling back to the local cache backend", conf.Directsearch.CacheBackend)
		useLocal = true
	}

	if useLocal {
		if conf.Directsearch.CacheSize <= 0 {
			conf.Directsearch.CacheSize = 500
		}
		if conf.Directsearch.CachePath == "" {
			if cacheDir, err := os.UserCacheDir(); err == nil {
				conf.Directsearch.CachePath = filepath.Join(cacheDir, "nzb-monkey-go")
			}
		}
		if rest, ok := strings.CutPrefix(conf.Directsearch.CachePath, "~/"); ok {
			if home, err := os.UserHomeDir(); err == nil {
				conf.Directsearch.CachePath = filepath.Join(home, rest)
			}
		}
		if conf.Directsearch.CachePath == "" {
			Log.Warn("Failed to determine a cache path for the local cache backend - cache disabled")
			conf.Directsearch.Cache = false
			return
		}
		backend, err := newLocalCacheBackend(conf.Directsearch.CachePath)
		if err != nil {
			Log.Warn("Failed to initialize the local cache backend: %v - cache disabled", err)
			conf.Directsearch.Cache = false
			return
		}
		cleanLegacyCache(conf.Directsearch.CachePath)
		cacheStore = backend
	}

	if cacheStore == nil {
		conf.Directsearch.Cache = false
		return
	}
	Log.Info("Using %s", cacheStore.description())
}

func searchInGroup(group string, server *UsenetServer) ([]*nzbparser.Nzb, error) {

	// switch to group
	if err := directSearch.SwitchToGroup(group); err != nil {
		return nil, fmt.Errorf("failed to switch to group '%s': %v", group, err)
	}

	// serve a stored outcome of this exact search (server + group + header +
	// date window) - makes repeated searches instant, skipping even the
	// boundaries scan
	if conf.Directsearch.Cache && cacheStore != nil {
		if hit, lines, found := lookupSearchResult(cacheStore, cacheServerKey, group, args.Header); found {
			if !hit {
				Log.Info("Result cache: this exact search already ran - nothing found")
				return nil, nil
			}
			Log.Info("Result cache: this exact search already ran - serving %d cached result(s)", len(lines))
			if nzbs := replayMatchedLines(group, args.Header, lines); len(nzbs) > 0 {
				return nzbs, nil
			}
			Log.Warn("Result cache: cached hit lines did not produce a result - scanning again")
		}
	}

	// scan for first and last message
	Log.Info("Scanning for first and last message from %s to %s", time.Unix(startDate, 0).Format("02.01.2006 15:04:05 MST"), time.Unix(endDate, 0).Format("02.01.2006 15:04:05 MST"))
	boundaries, err := scanForBoundaries()
	if err != nil {
		return nil, fmt.Errorf("failed to scan for first and last message: %v", err)
	}
	Log.Info("First message ID set to: %s - Average date: %s", FormatNumberWithApostrophe(boundaries.FirstMessage.MessageID), boundaries.FirstMessage.Date.Local().Format("02.01.2006 15:04 MST"))
	Log.Info("Last message ID set to:  %s - Average date: %s", FormatNumberWithApostrophe(boundaries.LastMessage.MessageID), boundaries.LastMessage.Date.Local().Format("02.01.2006 15:04 MST"))

	totalSearchRange := boundaries.LastMessage.MessageID - boundaries.FirstMessage.MessageID + 1
	Log.Debug("Total search range: %s messages", FormatNumberWithApostrophe(totalSearchRange))

	// scan messages for header
	Log.Info("Scanning messages %v to %v (%v messages in total)", FormatNumberWithApostrophe(boundaries.FirstMessage.MessageID), FormatNumberWithApostrophe(boundaries.LastMessage.MessageID), FormatNumberWithApostrophe(totalSearchRange))
	startTime := time.Now()
	nzbFiles, stats, err := scanForHeader(group, boundaries, server)
	if err != nil {
		return nil, fmt.Errorf("failed to scan messages: %v", err)
	}

	// calculate duration
	duration := time.Since(startTime)
	linesRead := stats.linesRead
	bytesRead := stats.bytesRead
	peakMessagesPerSecond := stats.peakMessagesPerSecond
	peakBytesPerSecond := stats.peakBytesPerSecond
	if conf.Directsearch.Cache {
		Log.Info("Cache: %s of %s messages served from cache", FormatNumberWithApostrophe(uint(stats.cachedRead)), FormatNumberWithApostrophe(uint(stats.linesRead)))
	}
	formattedDuration := fmt.Sprintf("%02dm %02ds %03dms", int(duration/time.Minute), int((duration%time.Minute)/time.Second), int((duration%time.Second)/time.Millisecond))
	// get lines read
	formattedLinesRead := FormatNumberWithApostrophe(uint(linesRead))
	// calculate average rates (guard against zero duration)
	var averageMessagesPerSecond uint64
	var averageBytesPerSecond uint64
	if duration.Milliseconds() > 0 {
		averageMessagesPerSecond = uint64((float64(linesRead) / float64(duration.Milliseconds()) * 1000))
		averageBytesPerSecond = uint64((float64(bytesRead) / float64(duration.Milliseconds())) * 1000)
	}
	formattedAverageMessagesPerSecond := FormatNumberWithApostrophe(uint(averageMessagesPerSecond))
	averageMbitPerSecond := float64(averageBytesPerSecond) * 8 / 1000000
	// calculate peake messages per second
	var formatedPeakMessagesPerSecond string
	if peakMessagesPerSecond < averageMessagesPerSecond {
		formatedPeakMessagesPerSecond = formattedAverageMessagesPerSecond
	} else {
		formatedPeakMessagesPerSecond = FormatNumberWithApostrophe(uint(peakMessagesPerSecond))
	}
	// calculate peak Mbit/s
	var peakMbitPerSecond float64
	if peakBytesPerSecond < averageBytesPerSecond {
		peakMbitPerSecond = float64(averageBytesPerSecond) * 8 / 1000000
	} else {
		peakMbitPerSecond = float64(peakBytesPerSecond) * 8 / 1000000
	}
	Log.Info("Scan completed in %s with %s messages processed", formattedDuration, formattedLinesRead)
	Log.Info("Average rate: %s messages/s / %.2f Mbit/s", formattedAverageMessagesPerSecond, averageMbitPerSecond)
	Log.Info("Peak rate:    %s messages/s / %.2f Mbit/s", formatedPeakMessagesPerSecond, peakMbitPerSecond)
	fmt.Println()

	return nzbFiles, nil
}

func scanForBoundaries() (nntpDirectSearch.BoundariesScannerResult, error) {

	maxIterations := directSearch.MaxBoundariesScannerIterations

	// setup progress bar
	bar := progressbar.NewOptions(int(maxIterations),
		progressbar.OptionSetDescription("   Scanning ... "),
		progressbar.OptionSetRenderBlankState(true),
		progressbar.OptionThrottle(time.Millisecond*100),
		progressbar.OptionShowElapsedTimeOnFinish(),
		progressbar.OptionUseANSICodes(conf.Directsearch.UseANSICodes),
	)
	iterationFunc := func() {
		bar.Add(1)
	}

	// scan for boundaries
	boundaries, err := directSearch.BoundariesScanner(time.Unix(startDate, 0), time.Unix(endDate, 0), iterationFunc)
	bar.Finish()
	fmt.Println()
	if err != nil {
		return boundaries, err
	}
	if boundaries.LastMessage.MessageID < boundaries.FirstMessage.MessageID {
		return boundaries, fmt.Errorf("invalid message range: first message ID %d is greater than last message ID %d", boundaries.FirstMessage.MessageID, boundaries.LastMessage.MessageID)
	}

	return boundaries, nil
}

type scanStats struct {
	linesRead             uint64
	bytesRead             uint64
	cachedRead            uint64
	peakMessagesPerSecond uint64
	peakBytesPerSecond    uint64
}

func scanForHeader(group string, boundaries nntpDirectSearch.BoundariesScannerResult, server *UsenetServer) ([]*nzbparser.Nzb, scanStats, error) {

	var stats scanStats
	firstMessageID := boundaries.FirstMessage.MessageID
	lastMessageID := boundaries.LastMessage.MessageID
	maxIterations := int(lastMessageID - firstMessageID + 1)

	// setup progress bar
	progressbarOptions := []progressbar.Option{
		progressbar.OptionSetDescription("   Scanning ... "),
		progressbar.OptionSetRenderBlankState(true),
		progressbar.OptionThrottle(time.Millisecond * 100),
		progressbar.OptionShowElapsedTimeOnFinish(),
		progressbar.OptionUseANSICodes(conf.Directsearch.UseANSICodes),
	}
	if conf.Directsearch.ShowCounter {
		progressbarOptions = append(progressbarOptions, progressbar.OptionShowCount())
	}
	bar := progressbar.NewOptions(maxIterations, progressbarOptions...)
	iterationFunc := func() {
		bar.Add(1)
	}

	// select the counter source and scan implementation
	var getLinesRead, getBytesRead func() uint64
	var nzbFiles []*nzbparser.Nzb
	var scanErr error
	var scan func()
	if conf.Directsearch.Cache && cacheStore != nil {
		scanCtx, scanCancel := context.WithCancel(context.Background())
		defer scanCancel()
		cs := newCachedScan(
			scanCtx,
			pool,
			group,
			cacheStore,
			cacheServerKey,
			namespaceKey(group),
			cacheTTLDuration,
			args.Header,
			uint(server.Connections),
			uint(conf.Directsearch.OverviewRetries),
			uint(conf.Directsearch.OverviewTimeout),
			conf.Directsearch.Compression,
			iterationFunc,
		)
		getLinesRead = cs.messagesRead.Load
		getBytesRead = cs.bytesRead.Load
		scan = func() {
			nzbFiles, scanErr = cs.run(firstMessageID, lastMessageID)
			if scanErr == nil {
				cs.storeResult()
			}
			stats.cachedRead = cs.cachedRead.Load()
		}
	} else {
		getLinesRead = func() uint64 { return directSearch.GetLinesRead() }
		getBytesRead = func() uint64 { return directSearch.GetBytesRead() }
		scan = func() {
			nzbFiles, scanErr = directSearch.MessageScanner(args.Header, firstMessageID, lastMessageID, iterationFunc)
		}
	}

	// start peak rate measurement
	Log.Debug("Starting peak rate measurement.")
	ticker := time.NewTicker(1000 * time.Millisecond)
	peakRatesCtx, stopPeakRates := context.WithCancel(context.Background())
	var peakRatesWg sync.WaitGroup
	peakRatesWg.Go(func() {
		measurePeakRates(peakRatesCtx, ticker, getLinesRead, getBytesRead, &stats.peakMessagesPerSecond, &stats.peakBytesPerSecond)
	})

	scan()
	ticker.Stop()
	stopPeakRates()
	peakRatesWg.Wait()

	stats.linesRead = getLinesRead()
	stats.bytesRead = getBytesRead()
	bar.ChangeMax64(int64(stats.linesRead))
	bar.Finish()
	fmt.Println()
	if scanErr != nil {
		return nzbFiles, stats, scanErr
	}
	if conf.Directsearch.Cache && cacheStore != nil {
		maintainDirectsearchCache()
	}

	return nzbFiles, stats, nil
}

// maintainDirectsearchCache applies the configured local cache size limit and
// TTL after a scan. S3 storage is bounded by cache_ttl alone.
func maintainDirectsearchCache() {
	if cacheStore == nil {
		return
	}
	var maxBytes int64
	if _, isLocal := cacheStore.(*localCacheBackend); isLocal {
		maxBytes = int64(conf.Directsearch.CacheSize) * 1024 * 1024
	}
	maintainCache(context.Background(), cacheStore, cacheTTLDuration, maxBytes)
}

func measurePeakRates(ctx context.Context, ticker *time.Ticker, getLinesRead func() uint64, getBytesRead func() uint64, peakMessagesPerSecond *uint64, peakBytesPerSecond *uint64) {
	var lastMessages uint64
	var lastBytes uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			currentMessages := getLinesRead()
			currentBytes := getBytesRead()
			messagesThisSecond := currentMessages - lastMessages
			bytesThisSecond := currentBytes - lastBytes
			if messagesThisSecond > *peakMessagesPerSecond {
				*peakMessagesPerSecond = messagesThisSecond
			}
			if bytesThisSecond > *peakBytesPerSecond {
				*peakBytesPerSecond = bytesThisSecond
			}
			lastMessages = currentMessages
			lastBytes = currentBytes
		}
	}
}

// directSearchLockPath returns the lock file path for the single-instance
// lock. The file name includes the uid so the lock does not collide with one
// created by another user in the shared temp dir.
func directSearchLockPath() string {
	lockFileName := "directSearch.lock"
	if u, err := user.Current(); err == nil && u.Uid != "" {
		lockFileName = fmt.Sprintf("directSearch-%s.lock", u.Uid)
	}
	return filepath.Join(tempPath, lockFileName)
}

func acquireLock() (*fslock.Lock, error) {
	lock := fslock.New(directSearchLockPath())
	err := lock.TryLock()
	if err == nil {
		return lock, nil
	}
	if !errors.Is(err, fslock.ErrLocked) {
		return nil, err
	}
	Log.Warn("Another instance of the direct search is already running. Waiting for lock to be released...")
	err = lock.Lock()
	if err != nil {
		return nil, err
	}
	return lock, nil
}
