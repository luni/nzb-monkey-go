# Configuration

NZB Monkey Go is configured through a single INI-style configuration file. If the
file does not exist it is created with defaults on the first run.

Default locations:

- Windows: `config.txt` in the same directory as the binary
- Linux: `~/.config/nzb-monkey-go.conf`
- macOS: `~/Library/Application Support/nzb-monkey-go/config.txt`
- Any other file can be selected with `--config /path/to/file`

Sections are marked `[LIKE_THIS]`, values are assigned with `key = value`. Strings may
be quoted. `#` starts a comment.

## [GENERAL]

| Key | Default | Description |
| --- | ------- | ----------- |
| `target` | `"EXECUTE"` | Where to send the NZB file: `EXECUTE`, `SABNZBD`, `NZBGET` or `SYNOLOGYDLS`. Multiple targets can be comma-separated, e.g. `"EXECUTE,SABNZBD"`. |
| `categorize` | `"off"` | Category handling: `off`, `auto` (match title against the `[CATEGORIZER]` regexes) or `manual` (pick from the target's category list). |
| `success_wait_time` | `3` | Seconds to wait before closing the window after success. |
| `error_wait_time` | `10` | Seconds to wait before closing the window after an error. |
| `debug` | `false` | Write a debug log (`logfile.txt` next to the binary on Windows, `/tmp/nzb-monkey-go.log` on Linux, `~/Library/Logs/nzb-monkey-go.log` on macOS). |

## [EXECUTE]

Saves the NZB file to disk. Optionally opens it with the default application for
`.nzb` files.

| Key | Default | Description |
| --- | ------- | ----------- |
| `passtofile` | `true` | Append the password to the filename as `{{password}}`. |
| `passtoclipboard` | `false` | Copy the password to the clipboard. |
| `nzbsavepath` | `"./Downloads/nzb"` | Where to save NZB files - absolute path or relative to the user's home directory. |
| `category_folder` | `false` | Save into a sub-folder named after the category. |
| `dontexecute` | `true` | Don't open the saved file with the default application. |
| `save_as_zip` | `false` | Save the NZB as a `.zip` instead of `.nzb`. |
| `clean_up_enable` | `false` | Delete old NZB files from `nzbsavepath` before saving a new one. |
| `clean_up_max_age` | `2` | Files older than this many days are deleted (`.nzb` and `.zip` only). |

## [SABNZBD]

Uploads the NZB to SABnzbd via its API.

| Key | Default | Description |
| --- | ------- | ----------- |
| `host` | `"localhost"` | SABnzbd hostname. |
| `port` | `8080` | SABnzbd port. |
| `ssl` | `false` | Use HTTPS. |
| `skip_check` | `false` | Skip TLS certificate verification (e.g. self-signed certificates). |
| `nzbkey` | `""` | SABnzbd API key (NZB key). |
| `basicauth_username` / `basicauth_password` | `""` | HTTP basic auth credentials, if the web server in front of SABnzbd requires them. |
| `basepath` | `""` | URL base path if SABnzbd is behind a reverse proxy path prefix. |
| `category` | `""` | SABnzbd category for the upload. |
| `addpaused` | `false` | Add the NZB paused to the queue. |
| `compression` | `"none"` | Upload compression: `none` or `zip` (gzip). |
| `timeout` | `30` | Connection timeout in seconds. |
| `ini` | `""` | Path to a `sabnzbd.ini` file to import settings from (see below). |
| `use_server_credentials` | `true` | Fill empty `DIRECTSEARCH` credentials from the enabled usenet servers in `sabnzbd.ini` (in priority order, used as fallbacks). |

### sabnzbd.ini import

When `ini` points to a `sabnzbd.ini` file, the following values are imported - but
only into fields that are empty in the nzb-monkey-go configuration; explicitly
configured values always win:

- API key and web interface host/port/SSL into `SABNZBD`
- all enabled usenet servers in priority order (host, port, SSL, username,
  password, connection limit each) into `DIRECTSEARCH` when
  `use_server_credentials = true`. The lowest-priority-number server is tried
  first; on a miss or failure the direct search falls back to the next one.

```ini
[SABNZBD]
ini = "/path/to/sabnzbd.ini"
use_server_credentials = true
```

## [SERVE]

Settings for the web service started with `--serve`. See
[Web service mode](web-service.md) for details.

| Key | Default | Description |
| --- | ------- | ----------- |
| `listen` | `"127.0.0.1:8085"` | Listen address. Keep it on loopback unless the service shares a protected network namespace with its target. |
| `token` | `""` | Optional static access token (bearer token or login page). |
| `sabnzbd_auth` | `true` | Reuse the SABnzbd web UI login when SABnzbd requires one. |
| `sabnzbd_pause` | `true` | Pause the SABnzbd queue while a direct search is running. |

## [NZBGET]

Uploads the NZB to NZBGet via its API.

| Key | Default | Description |
| --- | ------- | ----------- |
| `host` | `"localhost"` | NZBGet host. |
| `port` | `6789` | NZBGet port. |
| `ssl` | `false` | Use HTTPS. |
| `skip_check` | `false` | Skip TLS certificate verification. |
| `user` / `pass` | `""` | NZBGet username/password. |
| `basepath` | `""` | URL base path behind a reverse proxy. |
| `category` | `""` | NZBGet category for the upload. |
| `addpaused` | `false` | Add the NZB paused to the queue. |
| `timeout` | `30` | Connection timeout in seconds. |

## [SYNOLOGYDLS]

Uploads the NZB to a Synology DownloadStation.

| Key | Default | Description |
| --- | ------- | ----------- |
| `host` | `"localhost"` | DownloadStation host. |
| `port` | `5000` | DownloadStation port. |
| `ssl` | `false` | Use HTTPS. |
| `skip_check` | `false` | Skip TLS certificate verification. |
| `user` / `pass` | `""` | DownloadStation username/password. |
| `basepath` | `""` | URL base path. |
| `timeout` | `30` | Connection timeout in seconds. |

## [NZBCheck]

Every downloaded/created NZB is checked for completeness before it is used.

| Key | Default | Description |
| --- | ------- | ----------- |
| `skip_failed` | `true` | Skip NZBs that exceed the missing file/segment limits below. |
| `max_missing_segments_percent` | `1` | Maximum allowed percentage of missing segments. |
| `max_missing_files` | `1` | Maximum number of missing files. |
| `best_nzb` | `true` | Always run all search engines and use the best NZB. Stops early once a 100 % complete NZB is found. |

## [CATEGORIZER]

Used when `categorize = "auto"`. Each key is a category name, each value a regex that
is matched case-insensitively against the title. The first matching category wins.

```ini
[CATEGORIZER]
series = "(s\d+e\d+|s\d+ complete)"
movies = "(x264|xvid|bluray|720p|1080p|untouched)"
```

With `categorize = "manual"` the category list is fetched from the first configured
target that supports it (SABnzbd, NZBGet) and you pick one interactively.

## [SEARCHENGINES]

Each engine gets a weight of `0-9`. `0` disables the engine, `1-9` enables it and
defines the order in which engines are tried. Several engines may share a weight
(they then run in alphabetical order).

| Engine | Default weight | Notes |
| ------ | -------------- | ----- |
| `nzbindex` | 1 | NZBIndex |
| `nzbking` | 2 | Needs a free NZBKing account, see `[NZBKING]` |
| `binsearch` | 3 | Binsearch |
| `easynews` | 4 | Needs an Easynews account, see `[EASYNEWS]` |
| `directsearch` | 5 | Searches your own usenet server, see `[DIRECTSEARCH]` and [Direct search](directsearch.md) |

If `best_nzb = true`, all enabled engines are used and the best NZB wins; a 100 %
complete result ends the search early. Otherwise the first acceptable NZB is used.

### [NEWZNAB] - generic Newznab indexers

Any Newznab-compatible indexer (DrunkenSlug, NZBGeek, NZBPlanet, abNZB, altHUB,
Usenet Crawler, ...) can be added. Register an account at the indexer and copy the
API key from your profile.

```ini
[NEWZNAB]
drunkenslug = "https://api.drunkenslug.com,YOUR_API_KEY"
nzbgeek = "https://api.nzbgeek.info,YOUR_API_KEY"

[SEARCHENGINES]
drunkenslug = 6
```

Each entry registers a search engine under the given name (`host,apikey` per line,
`https://` is assumed when no scheme is given) which can then be weighted in
`[SEARCHENGINES]` like the built-in engines.

## [NZBKING]

NZBKing requires a free account before it exposes NZB download links.
Create one through the "Create a free account" link on NZBKing's sign-in page.
Without configured credentials the engine reports that an account is required;
set `nzbking = 0` in `[SEARCHENGINES]` to disable it instead. The credentials
are used only to sign in to NZBKing. By default, the signed-in session and
active rate-limit backoff are kept in an owner-only state file under the OS
user cache directory. The path is keyed by the configuration file, so separate
configs do not share NZBKing sessions. This also lets web-service subprocess
jobs reuse the same state. The file stores the auth cookie and a credential
fingerprint; changing the username or password invalidates it. Session cookies
without a server expiry are reused until NZBKing rejects them.

Set `persist_session = false` to keep the old process-local behavior and remove
state previously created by nzb-monkey-go. Use `session_path` to choose a
different file; relative paths are resolved next to the config file and `~/` is
supported. The cookie in this file is a bearer token, so keep it readable only
by the service account.

NZBKing does not offer password recovery. Accounts expire after 30 days without
authenticated activity.

| Key | Default | Description |
| --- | ------- | ----------- |
| `username` | `""` | NZBKing username. |
| `password` | `""` | NZBKing password. |
| `persist_session` | `true` | Reuse the signed-in session and rate-limit backoff between runs. |
| `session_path` | `""` | Optional state file path; empty uses the per-config user-cache location. |

## [EASYNEWS]

| Key | Default | Description |
| --- | ------- | ----------- |
| `username` | `""` | Easynews username. |
| `password` | `""` | Easynews password. |
| `subject_search_only` | `false` | Search only in subjects instead of the keyword search. More accurate in some cases but will not find obfuscated uploads. |
| `oldest_result` | `false` | Use the oldest result instead of the newest. |

## [DIRECTSEARCH]

Searches article headers directly on your usenet server and builds the NZB file
itself - no indexer needed. Requires a NZBLNK with groups (`g`) and a date (`d`).
See [Direct search](directsearch.md) for how it works and tuning advice.

| Key | Default | Description |
| --- | ------- | ----------- |
| `host` | `"news-eu.newshosting.com"` | Usenet server host name. |
| `port` | `119` | Usenet server port (`563` for SSL). |
| `ssl` | `false` | Use SSL/TLS. |
| `skip_check` | `true` | Skip TLS certificate verification. |
| `username` / `password` | `""` | Usenet account credentials. |
| `connections` | `20` | Number of NNTP connections used by the scan. Must not exceed your provider's connection limit. |
| `hours` | `12` | Hours to search backwards from the provided date. |
| `forward_hours` | `12` | Hours to search forward from the provided date. |
| `step` | `20000` | Articles per overview request of the classic scanner. |
| `overview_timeout` | `5` | Timeout in seconds for overview requests of the classic scanner and for group commands. Fast-scan data requests use adaptive stall detection. |
| `overview_retries` | `3` | Retries per overview request. |
| `skip` | `true` | Skip the direct search when `best_nzb` already found a complete NZB. |
| `first_group_only` | `false` | Only search the first group when the NZBLNK lists several (results are virtually always identical across groups). |
| `use_ansi_codes` | `true` | Use ANSI codes for the progress bar. |
| `show_counter` | `true` | Show a counter in the progress bar. |
| `one_instance_only` | `true` | Only allow one direct search at a time (avoids exceeding the connection limit). |
| `boundaries_scanner_step` | `500` | Step size of the classic boundary scan that locates the first/last message for the date range. |
| `boundaries_scanner_tolerance` | `30` | Tolerance in seconds for boundary/date lookup to consider a date close enough. |
| `fast_scan` | `false` | Use the subject-first fast scanner: locate the window by date, scan subjects outward from the NZBLNK date and fetch full overview data only for matching articles. `false` keeps the classic overview scanner. |
| `stop_when_complete` | `true` | Fast scanner only: stop scanning a group once the matched subjects form a complete post. |
| `compression` | `true` | Request NNTP data compressed when supported. Fast scans use `XFEATURE COMPRESS GZIP`, or the compressed XZHDR/XZVER variants when a server refuses XFEATURE but lists them in CAPABILITIES; cached overview scans use XZVER (typically 3-8x less transferred data, with Astraweb yEnc-deflate and Diablo zlib-stream variants supported). Unsupported compression falls back automatically; rare truncated compressed answers are recovered transparently. |
| `cache` | `false` | Cache scanned overview data for the classic scanner - subsequent searches reuse it. Also stores per-search results, so an identical search is answered without the header scan for 24h (including fast scans). |
| `cache_path` | `""` | Local backend: cache directory; defaults to the OS user cache dir (e.g. `~/.cache/nzb-monkey-go`). `~/` is expanded. |
| `cache_size` | `500` | Local backend only: maximum cache size in MB; oldest blocks are evicted first. |
| `cache_backend` | `"local"` | Cache backend: `local` or `s3`. |
| `cache_ttl` | `0` | Hours after publication when a cached block expires (0 = never). Applies to both backends. |
| `cache_s3_endpoint` | `""` | S3 endpoint override for S3-compatible storage (garage, SeaweedFS); empty for AWS. |
| `cache_s3_region` | `"us-east-1"` | S3 region (e.g. `garage` for garage). |
| `cache_s3_bucket` | `""` | S3 bucket - required for the S3 backend. |
| `cache_s3_prefix` | `"nzb-monkey-go"` | Key prefix inside the bucket. |
| `cache_s3_access_key` / `cache_s3_secret_key` | `""` | S3 credentials - required for the S3 backend, stored in plaintext. |
| `cache_s3_path_style` | `true` | Path-style bucket addressing (required by most S3-compatible storage). |
| `date_cache` | `true` | Fast scanner only: keep a persistent per-server/group date-point cache so later date lookups need far fewer probes. Cached points are re-verified on the server, so they only save time - they can never produce a wrong window. |
| `date_cache_path` | `""` | Directory for the date cache; empty uses a `datecache` subdirectory inside `cache_path` (or the OS user cache dir). `~/` is expanded. Independent of `cache` and its backend. |
| `date_cache_size` | `1` | Maximum date cache size in MB; the oldest group files are evicted first. |
