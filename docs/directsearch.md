# Direct search

Besides the indexer-based search engines, NZB Monkey Go can search **directly on
your usenet server** and build the NZB file from the article headers - the
functionality of [NZBSearcher](https://github.com/Tensai75/nzbsearcher). No indexer
account is needed, only your usenet provider credentials.

Enable it like any other engine:

```ini
[SEARCHENGINES]
directsearch = 5
```

## Requirements

The NZBLNK must contain:

- `g` - the group(s) the post was uploaded to
- `d` - the date the post was uploaded (`DD.MM.YYYY` or a Unix timestamp)

Indexers know nothing about groups; these parameters exist exactly so the post can
be located on the server.

## How it works

There are two scanner implementations. The classic scanner is the default;
`fast_scan = true` enables the subject-first scanner adapted from nzblnk-turbo.

### Classic scanner

For every group in the NZBLNK:

1. **Boundary scan** - the date window (`date - hours` to `date + forward_hours`,
   plus 24 h for day-precision dates) is located within the group's article numbers
   by a parallel scan that homes in on the first and last message of the window.
2. **Header scan** - overview data (subjects, message IDs, ...) for that message
   range is streamed from the server in chunks of `step` articles over
   `connections` parallel NNTP connections. Subjects matching the header are
   collected.
3. **NZB build** - matching articles are grouped into files and a real NZB file is
   assembled, which then goes through the usual completeness check and target
   pipeline.

### Fast scanner

With `fast_scan = true`:

1. **Date lookup** - the article windows of all groups are located at once and
   continuously: every `XHDR Date` answer immediately refines the date brackets
   and the next probe goes where it helps most (single-article probes inside,
   5-article median checks at bracket ends, duplicated slow probes). A group's
   scan starts as soon as its window is verified and provably the smallest -
   lookups still running in the background yield connections to it. A
   persistent per-server/group date cache (`date_cache`, one point per day)
   seeds later lookups; cached points are only hints and are re-verified on the
   server, so a stale entry costs time, never a wrong result, and groups whose
   article numbering was reset are detected and discarded automatically.
2. **Subject scan** - only `XHDR Subject` data is read, in chunks ordered by
   their distance to the article closest to the NZBLNK date. Large windows are
   additionally sampled on a coarse grid so a large post far from that date is
   found early. Slow chunks are duplicated instead of letting one stalled
   response dominate the scan.
3. **Early stop** - with `stop_when_complete = true`, subject counters such as
   `[3/13]` and `(12/40)` are tracked and the scan stops once one complete post
   is known.
4. **Hit-only overview scan** - full overview lines are fetched only for the
   matching articles, then assembled into the same NZB structure as the classic
   scanner.

The fast scanner usually transfers far less data than the classic scanner,
especially in large groups or wide date windows. It does not use or populate the
block overview cache; the exact-result cache described below still applies.
Set `fast_scan = false` to return to the classic scanner.

Both scanners report progress while running (`use_ansi_codes`, `show_counter`).

## Important options

See the [configuration reference](configuration.md#directsearch) for all keys.

- `connections` - parallel NNTP connections for header/overview requests (default 20).
  This must fit within your provider's simultaneous connection limit; if you share
  the account with a downloader, keep headroom or use `sabnzbd_pause` in
  [web service mode](web-service.md).
- `fast_scan` - use the subject-first scanner (default false). This is the
  recommended mode for large groups and wide windows once it has been verified
  against your provider; the classic scanner remains available as a fallback.
- `stop_when_complete` - let the fast scanner stop as soon as the matched
  subjects form a complete post (default true).
- `hours` / `forward_hours` - the search window around the provided date
  (default ±12 h). Widen it when posts are frequently found outside the default
  window; a wider window means more headers to scan.
- `step` - articles per overview request of the classic scanner (default 20000).
- `overview_timeout` / `overview_retries` - per-request timeout and retry count.
- `skip` - skip the direct search when `best_nzb` already produced a complete NZB
  (default true). Direct search is the most expensive engine, so it is listed last
  and skipped when earlier engines succeeded.
- `first_group_only` - only search the first listed group; results virtually never
  differ between groups.
- `one_instance_only` - a per-user lock file prevents two direct searches from
  running at the same time, which would multiply the connection usage.
- `boundaries_scanner_step` / `boundaries_scanner_tolerance` - tuning of the
  classic boundary scan / fast date lookup (defaults 500 / 30 s) - normally no
  need to change.
- `date_cache` / `date_cache_path` / `date_cache_size` - the persistent
  date-point cache used by the fast scanner's date lookup (defaults: on, inside
  `cache_path`/`datecache`, 1 MB). It is independent of the `cache` overview
  store and its backend; points expire only with the article itself and are
  evicted oldest-first once the size limit is exceeded.
- `compression` - request compressed NNTP bodies when the server supports it
  (default true). Fast scans use `XFEATURE COMPRESS GZIP`; on a server that
  refuses it but lists `XZHDR`/`XZVER` in CAPABILITIES, the compressed XZHDR/
  XZVER variants are used instead. The cached classic scanner uses XZVER.
  XZVER is not standardized; both the Astraweb yEnc-framed deflate variant and
  the binary zlib-stream variant used by Diablo-based servers are supported.
  Unsupported compression falls back automatically.
  If a server has the rare bug of cutting compressed answers short, the
  missing tail is asked for again transparently; disable `compression` if
  results are missing on such a server.

## Multiple servers (fallback)

The direct search can try more than one usenet server. Right now the list is
populated by the [sabnzbd.ini import](configuration.md#sabnzbdini-import) -
every enabled server lands in it, sorted by ascending SABnzbd priority (0
first). The flat `DIRECTSEARCH` credentials act as the single-server setup;
configuring a `host` there disables the import entirely.

Each server is tried in order with its own credentials and its own
`connections` limit. When a server fails or finds nothing in any group, the
search moves on to the next one - useful because retention and completion
differ per provider. Overview caches are namespaced per server, so a backup
provider builds its own cache (article numbers are never shared across
providers).

## Overview cache

The classic scanner can cache downloaded overview data so subsequent searches
skip message ranges that were downloaded before. The fast scanner does not use
or populate these overview blocks - its subject-first pipeline normally needs
only a small fraction of them - but both scanners use the exact-result cache
described below when `cache = true`:

```ini
[DIRECTSEARCH]
cache = true
cache_backend = "local"   # local (default) or s3
cache_path = ""           # local backend only: defaults to the OS user cache dir
cache_size = 500          # local backend only: maximum cache size in MB
cache_ttl = 0             # hours after publication a cached block expires (0 = never)
```

- The cache stores raw overview data (gzip compressed), so cached ranges are
  reused for **any** search term - not only for repeated identical searches.
- The cache is organized in fixed blocks of 20,000 article numbers, aligned in
  the article-number space of the group. Blocks are immutable, never merged and
  never overlap, which keeps eviction granular and makes the format safe to
  share between machines.
- Fetches are rounded outward to full block boundaries: articles outside your
  search window are downloaded once and cached, but they never affect results
  or progress - a later overlapping search is served entirely from the cache.
- **Freshness limitation:** a block is only cached when it lies completely
  inside the group's current article bounds. The block containing the
  high-water mark (where new articles keep appearing) and the low edge are
  always fetched fresh. Articles that the server fills into cached blocks
  later, or removes from them, can remain stale until the block expires or is
  evicted - the same limitation the cache has always had. Set `cache_ttl` to
  bound this staleness; with the default `0`, indefinitely stale data is
  possible.
- `cache_ttl` counts hours since the block was **published to the cache**, not
  since the articles were posted. It does not know your provider's retention -
  it bounds cache memory/disk usage and worst-case staleness, nothing more.
- Cache data is namespaced by a hash of the exact server host:port and group
  name, so data is never shared across servers or groups (article numbers are
  per-server - reuse would silently corrupt results). If your provider resets
  article numbering on the same host/port, delete its namespace in the cache.
- The cache never affects correctness of a scan beyond the staleness caveat
  above: corrupt or unreadable cache data is treated as a miss and re-fetched,
  and cache failures degrade to uncached scanning with a warning instead of
  failing the search.
- `step` does not apply to cached scans: complete cacheable blocks are always
  fetched as one request of 20,000 articles. `step` still governs the non-cache
  scanner.
- The `cache` layout changed in this version. Files of the previous cache
  format are removed automatically on startup (only strictly recognized cache
  files - unrelated files in the cache directory are never touched).

### Result cache

On top of the overview blocks, each finished search stores its outcome in the
namespace's `results/` directory: the matched overview lines on a hit, a bare
marker on a miss. An identical search (same server, group, header and date
window) can then skip the header scan. The classic scanner also skips its
boundary scan; the fast scanner still performs its small date lookup before
serving the cached outcome. Result objects expire after 24 hours so delayed
message propagation can still surface, and they are excluded from `cache_size`
accounting (they are usually small).

### Local backend

The default backend stores the cache below `cache_path` (OS user cache dir when
empty, `~` is expanded). `cache_size` bounds the whole cache across all
server/group namespaces; the oldest blocks are evicted first. As a rule of
thumb, 500 MB covers roughly 20-25 million message headers.

### S3 backend

`cache_backend = "s3"` stores blocks in S3-compatible object storage, which
allows sharing one cache between several machines:

```ini
[DIRECTSEARCH]
cache = true
cache_backend = "s3"
cache_ttl = 720    # expire blocks 30 days after publication
cache_s3_endpoint = "https://s3.example.com:3902"   # empty for AWS
cache_s3_region = "garage"
cache_s3_bucket = "nzb-cache"
cache_s3_prefix = "nzb-monkey-go"
cache_s3_access_key = "..."
cache_s3_secret_key = "..."
cache_s3_path_style = true
```

- Works with AWS S3 and S3-compatible storage such as garage or SeaweedFS
  through the endpoint override. Most compatible implementations require
  `cache_s3_path_style = true` (the default); AWS also accepts path style.
- Bucket, access key and secret key are mandatory; for invalid or incomplete
  S3 configuration the local backend is used instead (with a warning).
- The credentials are stored in plaintext in the configuration file - prefer a
  key pair restricted to this bucket. The backend needs the `s3:ListBucket`,
  `s3:GetObject`, `s3:PutObject` and `s3:DeleteObject` permissions on the
  bucket/prefix. Use HTTPS endpoints; HTTP endpoints expose the credentials.
- Several machines can safely share the bucket: blocks are immutable, writes
  never conflict, and each machine serves what others already scanned.
- `cache_size` does not apply to S3 - use `cache_ttl` (and optionally a bucket
  lifecycle policy as a supplement) to bound storage. Expiry is application
  driven after scans, so unused prefixes can remain indefinitely.
- Runtime S3 failures degrade to uncached scanning of the affected blocks -
  the search itself never fails because of the cache.
