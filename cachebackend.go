package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// cacheBlockSize is the fixed number of articles per cache block. It is a
// hard constant - not derived from the step config - so that all instances
// sharing a cache use the same grid regardless of their tuning.
const cacheBlockSize = uint64(20000)

// cacheLayoutVersion namespaces all objects of the block-format cache so
// files of the legacy interval format can never collide with it.
const cacheLayoutVersion = "v2"

// cacheObject is one immutable published cache object covering exactly one
// aligned block of articles.
type cacheObject struct {
	key       string    // backend-specific object identifier (s3 key or absolute path)
	block     uint64    // block id; covers [block*cacheBlockSize, block*cacheBlockSize+cacheBlockSize-1]
	size      int64     // object size in bytes
	published time.Time // publication time (local modtime / s3 LastModified) - the TTL clock
}

// cacheBackend abstracts cache object storage. All methods are scoped to the
// backend's root - implementations must never touch keys outside it.
type cacheBackend interface {
	// listGroup returns all recognized cache objects of one server+group
	// namespace.
	listGroup(ctx context.Context, serverKey, groupKey string) ([]cacheObject, error)
	// listAll enumerates all recognized cache objects in every namespace -
	// used by maintenance (TTL expiry, size eviction) and may be paginated.
	listAll(ctx context.Context) ([]cacheObject, error)
	// open streams one exact object.
	open(ctx context.Context, obj cacheObject) (io.ReadCloser, error)
	// publish atomically moves a completed staged temp file into the cache
	// and returns the resulting object. The temp file is consumed either way.
	publish(ctx context.Context, serverKey, groupKey string, block uint64, dateStr string, tmpPath string) (cacheObject, error)
	// openNamed streams one exact object addressed by its plain name inside
	// the namespace's results directory - used for result objects, which are
	// addressed directly instead of being listed. It also returns the
	// object's publication time for TTL checks. A missing object must
	// surface as an error matching errors.Is(err, os.ErrNotExist).
	openNamed(ctx context.Context, serverKey, groupKey, name string) (io.ReadCloser, time.Time, error)
	// publishNamed atomically moves a staged temp file into the namespace's
	// results directory under the given plain name. The temp file is
	// consumed either way.
	publishNamed(ctx context.Context, serverKey, groupKey, name, tmpPath string) error
	// delete removes one exact object. Best effort semantics at call sites.
	delete(ctx context.Context, obj cacheObject) error
	// stagingDir is the local directory for in-progress fetch temp files.
	stagingDir() string
	// description identifies the backend for logs without any secrets.
	description() string
}

// blockRange returns the first and last article number of a block. Article
// numbers are positive, so block 0 effectively starts at 1; arithmetic is
// validated and impossible ranges are rejected rather than wrapping.
func blockRange(block uint64) (uint64, uint64, error) {
	if block > (math.MaxUint64-(cacheBlockSize-1))/cacheBlockSize {
		return 0, 0, fmt.Errorf("block id %d overflows article arithmetic", block)
	}
	first := block * cacheBlockSize
	last := first + cacheBlockSize - 1
	if last > uint64(math.MaxInt) {
		return 0, 0, fmt.Errorf("block range %d-%d exceeds platform int range", first, last)
	}
	// article numbers are positive - block 0 effectively starts at 1
	if first == 0 {
		first = 1
	}
	return first, last, nil
}

// blockOf returns the id of the block containing an article number.
func blockOf(article uint64) uint64 {
	return article / cacheBlockSize
}

// namespaceKey maps an exact string (server host:port or group name) to a
// collision-resistant namespace component. The human-readable prefix is a
// lossy rendering for convenience only - uniqueness comes from the truncated
// sha256 of the exact input. The result never equals "." or ".." and contains
// no characters outside [a-z0-9.-].
func namespaceKey(s string) string {
	sum := sha256.Sum256([]byte(s))
	hash := hex.EncodeToString(sum[:])[:16]
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '.', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	readable := strings.Trim(b.String(), ".-")
	if len(readable) > 40 {
		readable = strings.Trim(readable[:40], ".-")
	}
	if readable == "" {
		readable = "x"
	}
	return fmt.Sprintf("%s-%s", readable, hash)
}

// mintGeneration returns a unique unpredictable object generation suffix.
func mintGeneration() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// fall back to time-based uniqueness - rand.Read never fails on
		// supported platforms, this is only belt and braces
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

// blockKey is the canonical object name for one published block generation.
func blockKey(block uint64, dateStr string, generation string) string {
	return fmt.Sprintf("b%010d.d%s.%s.ov.gz", block, dateStr, generation)
}

var blockKeyRe = regexp.MustCompile(`^b(\d{10})\.d(\d{8})\.([0-9a-f]{16})\.ov\.gz$`)

// parseBlockKey strictly parses a cache object name. ok is false for
// malformed or unrelated names - callers must ignore those objects.
func parseBlockKey(name string) (block uint64, dateStr string, generation string, ok bool) {
	m := blockKeyRe.FindStringSubmatch(name)
	if m == nil {
		return 0, "", "", false
	}
	block, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, "", "", false
	}
	return block, m[2], m[3], true
}

// selectObjects chooses at most one unexpired object per block: newest
// publication time first, key as deterministic tie-breaker. Expired objects
// are filtered before selection when ttl > 0.
func selectObjects(objects []cacheObject, ttl time.Duration, now time.Time) map[uint64]cacheObject {
	selected := make(map[uint64]cacheObject)
	for _, obj := range objects {
		if ttl > 0 && expired(obj, ttl, now) {
			continue
		}
		cur, ok := selected[obj.block]
		if !ok || obj.published.After(cur.published) ||
			(obj.published.Equal(cur.published) && obj.key > cur.key) {
			selected[obj.block] = obj
		}
	}
	return selected
}

// expired reports whether an object is older than the TTL. Objects published
// in the future (clock skew) are treated as not expired - their negative age
// sorts them newest anyway, and deleting them would churn on every scan.
func expired(obj cacheObject, ttl time.Duration, now time.Time) bool {
	if obj.published.After(now) {
		return false
	}
	return now.Sub(obj.published) > ttl
}

// -----------------------------------------------------------------------------
// local filesystem backend
// -----------------------------------------------------------------------------

type localCacheBackend struct {
	root    string // <cache_path>/v2
	staging string // temp dir on the same filesystem for atomic rename
}

func newLocalCacheBackend(cachePath string) (*localCacheBackend, error) {
	root := filepath.Join(cachePath, cacheLayoutVersion)
	if err := os.MkdirAll(root, 0755); err != nil {
		return nil, err
	}
	staging := filepath.Join(cachePath, ".staging")
	if err := os.MkdirAll(staging, 0755); err != nil {
		return nil, err
	}
	return &localCacheBackend{root: root, staging: staging}, nil
}

func (b *localCacheBackend) description() string {
	return fmt.Sprintf("local disk cache at '%s'", b.root)
}

func (b *localCacheBackend) stagingDir() string {
	return b.staging
}

func (b *localCacheBackend) groupDir(serverKey, groupKey string) string {
	return filepath.Join(b.root, serverKey, groupKey)
}

// scanObjects collects recognized block objects in one directory.
func scanObjects(dir string, out *[]cacheObject) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		block, _, _, ok := parseBlockKey(entry.Name())
		if !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		*out = append(*out, cacheObject{
			key:       filepath.Join(dir, entry.Name()),
			block:     block,
			size:      info.Size(),
			published: info.ModTime(),
		})
	}
}

func (b *localCacheBackend) listGroup(ctx context.Context, serverKey, groupKey string) ([]cacheObject, error) {
	var objects []cacheObject
	scanObjects(b.groupDir(serverKey, groupKey), &objects)
	return objects, nil
}

func (b *localCacheBackend) listAll(ctx context.Context) ([]cacheObject, error) {
	var objects []cacheObject
	err := filepath.Walk(b.root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		block, _, _, ok := parseBlockKey(info.Name())
		if !ok || !info.Mode().IsRegular() {
			return nil
		}
		objects = append(objects, cacheObject{
			key:       path,
			block:     block,
			size:      info.Size(),
			published: info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return objects, nil
}

func (b *localCacheBackend) open(ctx context.Context, obj cacheObject) (io.ReadCloser, error) {
	return os.Open(obj.key)
}

// resultsDir is the namespace subdirectory holding named result objects.
// It sits inside the group namespace but is skipped by block listing since
// scanObjects ignores directories.
func (b *localCacheBackend) resultsDir(serverKey, groupKey string) string {
	return filepath.Join(b.groupDir(serverKey, groupKey), "results")
}

func (b *localCacheBackend) openNamed(ctx context.Context, serverKey, groupKey, name string) (io.ReadCloser, time.Time, error) {
	path := filepath.Join(b.resultsDir(serverKey, groupKey), name)
	info, err := os.Stat(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	return file, info.ModTime(), nil
}

func (b *localCacheBackend) publishNamed(ctx context.Context, serverKey, groupKey, name, tmpPath string) error {
	dir := b.resultsDir(serverKey, groupKey)
	if err := os.MkdirAll(dir, 0755); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, name)); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

func (b *localCacheBackend) publish(ctx context.Context, serverKey, groupKey string, block uint64, dateStr string, tmpPath string) (cacheObject, error) {
	dir := b.groupDir(serverKey, groupKey)
	if err := os.MkdirAll(dir, 0755); err != nil {
		os.Remove(tmpPath)
		return cacheObject{}, err
	}
	final := filepath.Join(dir, blockKey(block, dateStr, mintGeneration()))
	if err := os.Rename(tmpPath, final); err != nil {
		os.Remove(tmpPath)
		return cacheObject{}, err
	}
	info, err := os.Stat(final)
	if err != nil {
		return cacheObject{}, err
	}
	return cacheObject{
		key:       final,
		block:     block,
		size:      info.Size(),
		published: info.ModTime(),
	}, nil
}

func (b *localCacheBackend) delete(ctx context.Context, obj cacheObject) error {
	return os.Remove(obj.key)
}

// -----------------------------------------------------------------------------

// legacyCacheFileRe strictly recognizes files of the dropped interval cache
// format: <first>-<last>.ov.gz with 20-digit zero-padded numbers.
var legacyCacheFileRe = regexp.MustCompile(`^\d{20}-\d{20}\.ov\.gz$`)

// cleanLegacyCache removes files of the dropped interval cache format.
// Only strictly recognized regular files directly inside old group
// directories are deleted, and only directories left empty are removed.
// It never recurses into v2, never follows symlinks and never touches
// unrelated files.
func cleanLegacyCache(cachePath string) {
	entries, err := os.ReadDir(cachePath)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == cacheLayoutVersion || name == ".staging" {
			continue
		}
		dir := filepath.Join(cachePath, name)
		info, err := entry.Info()
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		subEntries, err := os.ReadDir(dir)
		if err != nil {
			Log.Warn("Legacy cache cleanup: cannot read '%s': %v", dir, err)
			continue
		}
		removed := 0
		for _, sub := range subEntries {
			subInfo, err := sub.Info()
			if err != nil || !subInfo.Mode().IsRegular() {
				continue
			}
			if !legacyCacheFileRe.MatchString(sub.Name()) {
				continue
			}
			path := filepath.Join(dir, sub.Name())
			if err := os.Remove(path); err != nil {
				Log.Warn("Legacy cache cleanup: failed to remove '%s': %v", path, err)
				continue
			}
			removed++
		}
		if removed > 0 {
			Log.Info("Legacy cache cleanup: removed %d old-format cache file(s) from '%s'", removed, dir)
		}
		// remove the group directory only if it is now empty
		if rest, err := os.ReadDir(dir); err == nil && len(rest) == 0 {
			_ = os.Remove(dir)
		}
	}
}

// cleanStaging removes abandoned temp files older than maxAge from a staging
// directory. Files newer than that may belong to in-progress scans of other
// processes and are never touched.
func cleanStaging(dir string, maxAge time.Duration, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), ".fetch-") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) < maxAge {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := os.Remove(path); err == nil {
			Log.Debug("Removed abandoned cache staging file '%s'", path)
		}
	}
}

// sortObjectsByPublished orders objects oldest-first for eviction.
func sortObjectsByPublished(objects []cacheObject) {
	sort.Slice(objects, func(i, j int) bool {
		if objects[i].published.Equal(objects[j].published) {
			return objects[i].key < objects[j].key
		}
		return objects[i].published.Before(objects[j].published)
	})
}
