package main

// Date cache: article number -> date per server and group, one point per day,
// kept between searches so the date lookup can start next to the dates in the
// link instead of galloping in from the newest article. The search checks every
// point it uses again, so stale or wrong entries cost time, never a wrong
// result.
//
// Files are plain text: <root>/<layout version>/<server>/<group>.txt, one
// "article unixtime" per line, sorted by article. A metadata header records the
// article range the points belong to so an article-number reset discards them.

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

const dateCacheLayoutVersion = "v1"
const dateCacheHeader = "# nzb-monkey-go datecache v1"

type dateCacheMeta struct {
	first   int
	last    int
	updated int64
	valid   bool
}

type dateCacheGroup struct {
	meta dateCacheMeta
	days map[int64]nntpDirectSearch.DatePoint
}

// directsearchDateCache is a search.DateCache in files. It is safe for
// concurrent use, also by several programs at once (writes merge what another
// one wrote in the meantime).
type directsearchDateCache struct {
	root      string // <configured root>/v1
	dir       string // root/serverKey
	serverKey string
	limit     int64 // bytes
	mu        sync.Mutex
	groups    map[string]*dateCacheGroup
	// Err, if set, gets errors reading or writing the cache (the search goes
	// on without it).
	Err func(error)
}

type groupDateCache struct {
	store       *directsearchDateCache
	first, last int
}

// Points returns the cached points of a group.
func (c *groupDateCache) Points(group string) []nntpDirectSearch.DatePoint {
	return c.store.points(group, c.first, c.last)
}

// Add stores one point per UTC day.
func (c *groupDateCache) Add(group string, points []nntpDirectSearch.DatePoint) {
	c.store.add(group, c.first, c.last, points)
}

// groupCache returns the DateCache view for one selected group.
func (c *directsearchDateCache) groupCache(group string, first, last int) nntpDirectSearch.DateCache {
	if c == nil {
		return nil
	}
	return &groupDateCache{store: c, first: first, last: last}
}

// initDirectsearchDateCache initializes the independent local date cache for
// one usenet server. Cache problems disable the optimization only.
func initDirectsearchDateCache(server *UsenetServer) *directsearchDateCache {
	if !conf.Directsearch.DateCache {
		return nil
	}
	root, err := directsearchDateCacheRoot()
	if err != nil {
		Log.Warn("Date cache disabled: %v", err)
		return nil
	}
	sizeMB := conf.Directsearch.DateCacheSize
	if sizeMB <= 0 {
		Log.Warn("Invalid date_cache_size %d - using 1 MB", sizeMB)
		sizeMB = 1
	}
	if int64(sizeMB) > math.MaxInt64/(1<<20) {
		Log.Warn("date_cache_size is too large - using 1 MB")
		sizeMB = 1
	}
	serverID := fmt.Sprintf("%s:%d", strings.ToLower(server.Host), server.Port)
	cache := newDirectsearchDateCache(root, serverID, int64(sizeMB)<<20)
	cache.Err = func(err error) { Log.Warn("Date cache: %v", err) }
	if err := cache.maintain(); err != nil {
		Log.Warn("Date cache maintenance failed: %v", err)
	}
	Log.Info("Using date cache at '%s'", cache.dir)
	return cache
}

// directsearchDateCacheRoot resolves the dedicated cache root. An explicit
// date_cache_path is used directly; otherwise the date cache is a subdirectory
// of the normal nzb-monkey-go cache base directory.
func directsearchDateCacheRoot() (string, error) {
	path := strings.TrimSpace(conf.Directsearch.DateCachePath)
	if path == "" {
		path = strings.TrimSpace(conf.Directsearch.CachePath)
		if path == "" {
			cacheDir, err := os.UserCacheDir()
			if err != nil {
				return "", err
			}
			path = filepath.Join(cacheDir, "nzb-monkey-go")
		}
		path = filepath.Join(path, "datecache")
	}
	if path == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = home
	} else if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, rest)
	}
	if path == "" {
		return "", fmt.Errorf("failed to determine a cache path")
	}
	return path, nil
}

// newDirectsearchDateCache returns the cache for a server under root. serverID
// must uniquely identify the provider/article numbering (host:port here).
func newDirectsearchDateCache(root, serverID string, limit int64) *directsearchDateCache {
	serverKey := namespaceKey(strings.ToLower(serverID))
	cacheRoot := filepath.Join(root, dateCacheLayoutVersion)
	return &directsearchDateCache{
		root:      cacheRoot,
		dir:       filepath.Join(cacheRoot, serverKey),
		serverKey: serverKey,
		limit:     limit,
		groups:    map[string]*dateCacheGroup{},
	}
}

func (c *directsearchDateCache) path(group string) string {
	return filepath.Join(c.dir, namespaceKey(group)+".txt")
}

func dayOfDatePoint(p nntpDirectSearch.DatePoint) int64 { return p.Date.Unix() / 86400 }

// read parses a cache file. Malformed lines are ignored; a valid metadata
// header describes the article range of that file generation.
func (c *directsearchDateCache) read(group string) (dateCacheMeta, map[int64]nntpDirectSearch.DatePoint) {
	var meta dateCacheMeta
	days := map[int64]nntpDirectSearch.DatePoint{}
	f, err := os.Open(c.path(group))
	if err != nil {
		return meta, days
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if strings.HasPrefix(line, dateCacheHeader) {
				meta = parseDateCacheMeta(line)
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		n, err1 := strconv.Atoi(fields[0])
		ts, err2 := strconv.ParseInt(fields[1], 10, 64)
		if err1 != nil || err2 != nil || n <= 0 {
			continue
		}
		p := nntpDirectSearch.DatePoint{Article: n, Date: time.Unix(ts, 0)}
		days[dayOfDatePoint(p)] = p
	}
	return meta, days
}

func parseDateCacheMeta(line string) dateCacheMeta {
	var meta dateCacheMeta
	for _, field := range strings.Fields(line) {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 0 || int64(int(n)) != n {
			continue
		}
		switch key {
		case "first":
			meta.first = int(n)
			meta.valid = true
		case "last":
			meta.last = int(n)
			meta.valid = true
		case "updated":
			meta.updated = n
		}
	}
	return meta
}

func formatDateCacheMeta(first, last int) string {
	return fmt.Sprintf("%s first=%d last=%d updated=%d", dateCacheHeader, first, last, time.Now().Unix())
}

// staleGeneration reports whether the file was written for a newer article
// range than the group now has. A lower first or last article means the group
// was reset/recreated; points from the older numbering must not be reused.
func staleGeneration(meta dateCacheMeta, first, last int) bool {
	return meta.valid && (first < meta.first || last < meta.last)
}

func (c *directsearchDateCache) load(group string) *dateCacheGroup {
	if g, ok := c.groups[group]; ok {
		return g
	}
	meta, days := c.read(group)
	g := &dateCacheGroup{meta: meta, days: days}
	c.groups[group] = g
	return g
}

// points returns valid cached points for the group's current article range.
func (c *directsearchDateCache) points(group string, first, last int) []nntpDirectSearch.DatePoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.load(group)
	if staleGeneration(g.meta, first, last) {
		g.meta = dateCacheMeta{first: first, last: last, valid: true}
		g.days = map[int64]nntpDirectSearch.DatePoint{}
		return nil
	}
	out := make([]nntpDirectSearch.DatePoint, 0, len(g.days))
	for _, p := range g.days {
		if p.Article > first && p.Article < last {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Article < out[j].Article })
	return out
}

// add keeps one point per day (the newest observation wins: it was just
// checked on the server) and writes the file, merged with what another program
// may have written since.
func (c *directsearchDateCache) add(group string, first, last int, points []nntpDirectSearch.DatePoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.load(group)
	if staleGeneration(g.meta, first, last) {
		g.days = map[int64]nntpDirectSearch.DatePoint{}
	}
	// Merge unrelated days another process added since this file was loaded.
	diskMeta, diskDays := c.read(group)
	if !staleGeneration(diskMeta, first, last) {
		for d, p := range diskDays {
			if _, ok := g.days[d]; !ok {
				g.days[d] = p
			}
		}
	}
	for _, p := range points {
		if p.Article > 0 && !p.Date.IsZero() {
			g.days[dayOfDatePoint(p)] = p
		}
	}
	g.meta = dateCacheMeta{first: first, last: last, updated: time.Now().Unix(), valid: true}
	if err := c.write(group, first, last, g.days); err != nil && c.Err != nil {
		c.Err(err)
	}
}

func (c *directsearchDateCache) write(group string, first, last int, days map[int64]nntpDirectSearch.DatePoint) error {
	pts := make([]nntpDirectSearch.DatePoint, 0, len(days))
	for _, p := range days {
		pts = append(pts, p)
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Article < pts[j].Article })
	if err := os.MkdirAll(c.dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = os.Remove(tmpName)
		}
	}()
	w := bufio.NewWriter(tmp)
	if _, err = fmt.Fprintln(w, formatDateCacheMeta(first, last)); err == nil {
		for _, p := range pts {
			if _, err = fmt.Fprintf(w, "%d %d\n", p.Article, p.Date.Unix()); err != nil {
				break
			}
		}
	}
	if ferr := w.Flush(); err == nil {
		err = ferr
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmpName, c.path(group)); err != nil {
		return err
	}
	removeTmp = false
	return nil
}

// maintain removes the oldest group files until the cache is below limit. File
// modification time is also the last-use time because every Add rewrites the
// group file.
func (c *directsearchDateCache) maintain() error {
	if c.limit <= 0 {
		return nil
	}
	type file struct {
		path    string
		size    int64
		modTime time.Time
	}
	var files []file
	var total int64
	err := filepath.Walk(c.root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() || !info.Mode().IsRegular() || !strings.HasSuffix(info.Name(), ".txt") {
			return nil
		}
		files = append(files, file{path: path, size: info.Size(), modTime: info.ModTime()})
		total += info.Size()
		return nil
	})
	if err != nil {
		return err
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].modTime.Equal(files[j].modTime) {
			return files[i].path < files[j].path
		}
		return files[i].modTime.Before(files[j].modTime)
	})
	for _, f := range files {
		if total <= c.limit {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
	return nil
}

// estimateWindow estimates the article window of a group from cached points,
// widened by a tenth on each side and clipped to the remembered group range.
// It is used only for group ordering; scan bounds are always verified.
func (c *directsearchDateCache) estimateWindow(group string, from, to time.Time) (int, int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.load(group)
	var pts []nntpDirectSearch.DatePoint
	for _, p := range g.days {
		pts = append(pts, p)
	}
	if len(pts) == 0 {
		return 0, 0, false
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Article < pts[j].Article })
	first, last := g.meta.first, g.meta.last
	if !g.meta.valid || first <= 0 || last <= first {
		first, last = pts[0].Article, pts[len(pts)-1].Article
	}
	a, okA := estimateDateArticle(pts, from)
	b, okB := estimateDateArticle(pts, to)
	if nw := newestDatePoint(pts); okA && !okB && to.After(nw) && time.Since(nw) < to.Sub(from) {
		b, okB = last, true
	}
	if !okA || !okB || b < a {
		return 0, 0, false
	}
	margin := (b - a) / 10
	return max(first, a-margin), min(last, b+margin), true
}

// estimateDateArticle interpolates the article at time t between cached points
// around it (false if t is not between two cached points).
func estimateDateArticle(points []nntpDirectSearch.DatePoint, t time.Time) (int, bool) {
	for i := 1; i < len(points); i++ {
		lo, hi := points[i-1], points[i]
		if lo.Date.Before(t) && !hi.Date.Before(t) {
			f := float64(t.Sub(lo.Date)) / float64(hi.Date.Sub(lo.Date))
			return lo.Article + int(f*float64(hi.Article-lo.Article)), true
		}
	}
	return 0, false
}

func newestDatePoint(points []nntpDirectSearch.DatePoint) time.Time {
	var t time.Time
	for _, p := range points {
		if p.Date.After(t) {
			t = p.Date
		}
	}
	return t
}
