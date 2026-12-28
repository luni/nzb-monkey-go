## Change log

#### Unreleased

- pool: a connection cut in the middle of an answer keeps its dial slot for 3 s so the server has time to stop counting it before a replacement is attempted, and a 482/502 refusal within 10 s of an own cut is treated as settling - retried shortly without lowering the connection limit - instead of evidence of a smaller account plan

- directsearch: subject scans that may stop early now read in 2500-article chunks instead of 5000; measurements against a latency model fitted from a real provider show this roughly halves the subject traffic per search (in-flight chunks read past the post dominate the waste), while full scans keep the larger request size that suits them

- security: reject links whose group names carry command-injection characters (a line break in g= could run commands over the logged-in connection), and refuse to send any command holding a line break or NUL at the wire; control characters are dropped from link titles and passwords

- synced with upstream v0.4.0: category resolution now happens per target with strict modes - configured per-target categories only apply with `categorize = "default"` (previously they were silently applied as fallback in any mode), and a category given as argument now applies to all targets including EXECUTE category folders
- nzb validation: NZBs with zero total segments or negative byte sizes are rejected as invalid instead of being processed with tolerance guards
- upstream v0.4.0 also brings macOS App bundle support, per-server connection validation and the merged versions of the pull requests #52-#65 series
- nzbking: add support for authenticated searches after NZBKing became login-only
- nzbking: persist the authenticated session and rate-limit backoff per config so web-service jobs do not sign in repeatedly (`persist_session`, `session_path` in section NZBKING)
- nzbking: honor capped `Retry-After` delays on authenticated searches/downloads and avoid treating NZB content containing the sign-in notice as a login page
- nzbking: make the opt-in live integration test use a stable Big Buck Bunny result instead of the first hit for a generic query
- directsearch: optional subject-first fast scanner (`fast_scan`, `stop_when_complete` in section DIRECTSEARCH) adapted from nzblnk-turbo: date-positioned parallel window lookup, compressed subject scanning outward from the NZBLNK date, early completion detection, duplicated slow requests and full overview fetches only for matching articles
- directsearch: normalized header matching now tolerates whitespace differences and non-ASCII characters dropped or mangled by posting tools, in both fast and cached/classic scan paths
- nntp: support compressed XHDR/XOVER line streaming via XFEATURE COMPRESS GZIP TERMINATOR, larger read buffers, fewer pool health-check round trips, correct parsing of Date headers with trailing zone comments and a read-free idempotent QUIT close path
- nntpPool: fix cancellation of one caller closing the shared connection pool and blocking forever while waiting for a new connection
- directsearch: fast-scan results participate in the exact-result cache when `cache` is enabled; corrupt result objects are treated as misses and decompressed result objects are size-capped
- directsearch: harden fast scanning against cancellation stalls, permanently unavailable connections and probe retries that must not affect scan coverage
- directsearch: ignore implausibly spread or date-inconsistent partial posts when narrowing later groups, and reject impossible file/segment counters during fast-scan completion detection
- directsearch: split repeatedly failing fast-scan ranges into smaller pieces before dropping coverage, so one broken compressed or backend response does not make a post look incomplete
- nntpDirectSearch: bound the initial GROUP selection and discard the connection when it fails, matching the timeout handling of later scan commands
- nntp: drop a duplicated Adler-32 stream checksum that some servers append after compressed answers (would corrupt the next response), and treat a connection closed before the greeting as a refusal - not a failure - when other connections are already open (both quirks documented by nzblnk-turbo)
- nntp: hand-parse the usual overview date form instead of trying 48 layouts per line - about 60x faster on the common forms, ~20x overall on a large read (nzblnk-turbo)
- directsearch: the fast scan orders its remaining chunks around the first hit of the scan itself, not only around probe hits - fewer chunks read until a post completes (nzblnk-turbo)
- directsearch: fast-scan date lookup is now continuous (algorithm adapted from nzblnk-turbo): single-article probes refine the date brackets in place with 5-article median end checks and duplicated slow probes, replacing the round-based boundary scan
- directsearch: scans now overlap pending date lookups - a group's scan starts once its window is verified and provably the smallest, while lookups still running yield connections to the scanner
- directsearch: persistent per-server/group date-point cache for the fast scanner (`date_cache`, `date_cache_path`, `date_cache_size` in section DIRECTSEARCH, on by default); cached points seed probe placement, are re-verified on the server, and groups whose article numbering was reset are detected automatically
- directsearch: narrowing lookups for later groups after an incomplete post now run in the background instead of blocking the scan
- nntp: recover compressed answers the server cuts without finishing the stream (the 4,096-byte fault documented by nzblnk-turbo): every compressed request is followed by a pipelined DATE whose answer ends the stream early when cut - the missing tail is then asked for again at a different size, or the range is halved, instead of stalling and disabling compression for the rest of the scan
- nntpPool: a connection refused by closing before the greeting is retried once a minute instead of every conn_wait_time - the provider answering that way blocks the account for a while, and immediate redials make the block longer (nzblnk-turbo)
- nntp: use the compressed XZHDR/XZVER variants when a server refuses XFEATURE COMPRESS GZIP but lists them in CAPABILITIES - the fast scanner's subject reads and hit-range overview fetches then stay compressed on such servers; a server refusing them anyway falls back to plain requests (nzblnk-turbo)
#### v0.4.1

#### v0.4.0

- categorize: resolve categories per target and add a default categorization mode
- darwin: updated build settings for macOS compatibility creating a proper App bundle (thanks @dailytrap and @Houtek)
- general: several general improvements and fixes (thanks @luni)
- searchengines: add support for authenticated NZBKing search
- directsearch: several improvements and fixes for better handling of overview timeouts and cancellation
- general: update dependencies and Go version to 1.26.0
- service: new `--serve` web service mode with embedded single-page UI and JSON API (SERVE config section): accepts NZBLNK URIs and runs each job as a subprocess through the regular pipeline
- service: SABnzbd integration - the SABnzbd queue is paused while a directsearch job runs (sabnzbd_pause) and the resulting NZB is pushed via the SABnzbd API; authentication reuses the SABnzbd web UI login when available, with an optional static token (sabnzbd_auth, token)
- browser: Violentmonkey userscript for sending NZBLNK links or selected NZBLNK text directly to the web service via a right-click menu, with configurable service URL/access token and manual completion of missing group/date parameters
- config: sabnzbd.ini import (`ini`, `use_server_credentials` in section SABNZBD): credentials of all enabled usenet servers (in priority order) and the SABnzbd API settings fill unset configuration fields
- directsearch: multi-server fallback - when several servers are configured (e.g. all enabled servers imported from sabnzbd.ini), a miss or failure on one server retries the search on the next; each server keeps its own connection limit and cache namespace
- deploy: generic systemd unit template with JoinsNamespaceOf support so the service can run in the same network namespace as SABnzbd
- directsearch: fix missing GROUP selection and pool poisoning on cancellation in the overview cache path, fix `~` expansion for cache_path
- directsearch: new optional local overview cache (`cache`, `cache_path`, `cache_size` in section DIRECTSEARCH): scanned message ranges are stored gzip compressed and skipped on subsequent searches, for any search term and for partially overlapping ranges
- searchengines: generic Newznab support - any Newznab indexer can be registered via the NEWZNAB config section and weighted in SEARCHENGINES
- directsearch: compressed overview fetches via XZVER in the cached scanner (`compression` in section DIRECTSEARCH, default on) - cuts transferred overview data roughly 3-8x on supporting servers, supports the Astraweb yEnc-deflate and Diablo zlib-stream variants, and falls back to plain requests when compression is unsupported or broken
- directsearch: result cache - each finished search stores its outcome (hit lines or miss marker) per server+group+header+date-window; an identical search is answered instantly for 24h, skipping even the boundary scan
- new `--no-wait` flag to skip the end-of-program countdown (used automatically by jobs submitted via the web interface)
- directsearch: fix panic on connection close during in-flight overview reads - vendored nntp/nntpPool now close sockets without reading the QUIT reply (bufio.Reader is unsafe for concurrent use)
- various bug fixes, stability improvements and extended test coverage including full pipeline integration tests
- CI: GitHub Actions workflow running gofmt, go vet, race-enabled tests and cross-platform builds; dependabot enabled

#### v0.3.3

- directsearch: fix: avoid overview reader restart deadlock on simultaneous timeouts during message scan
- directsearch: fix: handled exact-match case during boundary scan with new withinBoundaryTolerance() function

#### v0.3.2

- easynews: new option to use subject search instead of keyword search (may be more accurate but does not find obfuscated uploads)
- easynews: change result sort order to newest (instead of alphabetically) and new option to sort by oldest (instead of newest)
- easynews: group results by Easynews' setID instead of using a custom grouping routine

#### v0.3.1

- fix: update easynews search url to get more than 100 results (unfortunately, API is limited by easynews to 1000 results)
- refactor: consolidate HTTP helpers into http.go with improved error handling for search engines
- fix: minor fixes

### v0.3.0

#### New features

- directsearch logic moved to a separate package for better modularity and maintainability with the following changes:
  - switch to parallel boundary scan for improved performance in finding first and last message numbers
  - highly improved scanner robustness and boundary date detection using average dates over a range of messages instead of relying on single messages
  - rate measurement and logging for directsearch operations
- new option to limit directsearch to one instance at a time to avoid potential too many connections errors
- new option to make the progress bar counter optional
- reduced line size and switch to ANSI codes for progress bar display for better visual appearance with optional deactivation
- Easynews added as a new search engine option (requires an Easynews account to work)

#### v0.2.1

- fix: fix for nil pointer panic during first and last message search
- fix: fix for additional potential race conditions during first and last message search

### v0.2.0

#### New feature: improved directsearch with streaming overview reading for better reliability and performance

##### Main changes

- Replaced directsearch batch overview processing with streaming line-by-line reading
- Added overviewReader() function that reads individual overview lines from NNTP server
- Decoupled reading lines from processing of matching lines for better concurrency
- Added OverviewTimeout configuration parameter (default: 5 seconds)
- Added OverviewRetries configuration parameter (default: 3 retries)
- Implemented timeout handling with automatic restart of failed overview readers
- Added recovery mechanism for partial failures via maybeRestartOverviewSearch()

##### Additional changes

- Added Debug() function to Logger struct for debug-level logging
- Debug messages only written to log file (not console) when debug mode enabled
- Added debug logging for connection pool status (every 5 seconds)
- Improved warning filtering (502 errors logged as debug instead of warnings)
- Updated Go version from 1.24.0 to 1.25.0
- Updated multiple dependencies (nntp, nntpPool, progressbar, etc.)
- Various transitive dependency updates

#### v0.1.19

- fix: sanitize filenname before writing the NZB file (closes #35)
- refactor: use `Terminal=true` in the linux desktop file to open user's default terminal and run the app executable directly (should fix the issue where nzb-monkey-go does not start on some linux distributions)(closes #34)
- fix: provide NZBLNK argument in single quotes in the linux desktop file in order to avoid problems with special characters in the NZBLNK interpreted by the shell

#### v0.1.18

- refactoring of the search for the first and last message of the NZB direct search (should hopefully help to avoid errors in some strange edge cases)
- fix: remove nzbindex_beta from default config

#### v0.1.17

- fix: update nzbindex and remove nzbindex_beta

#### v0.1.16

- fix: don't panic on null values in json responses
- new feature: zip compression support for NZB file uploads to SABnzbd (thanks @BearsWithPasta)

#### v0.1.15

- adding new search engine nzbindex_beta

#### v0.1.14

- clean search string for NZBKing & url encode search string (should fix some issues with NZBKing)
- use cyan instead of blue
- use nntpPool instead of nntp
- use strings.Contains instead of regexp for directsearch
- update subjectparser to v0.1.1
- fix: actually set defaults as given in config comments (thanks @wilriker)
- complete rewrite of the start and end message search functions

#### v0.1.13

- fix for directsearch not working on some usenet servers which actually return the correct error response for unknown commands
- better color output support for windows
- update of all dependencies
- 32bit builds removed from build script

#### v0.1.12

- new option to have several targets, seperated by commas
- new option for category subfolders when using EXECUTE
- update of cleanup routine for better error handling and taking into account the category subfolders
- fix for success messages not written to the log file

#### v0.1.11

- update of binsearch.info urls (new API)
- removal of binsearch alternative servers (no longer available)
- fix for panic if an NZB file with no file entries is returned
- fix for panic if no searchengine is set in the configuration file
- new behavior: don't exit in case of unknown values for the searchengines

#### v0.1.10

- fix for wrong error "start date of search range is newer than latest message" [fixes https://github.com/Tensai75/nzb-monkey-go/issues/20]
- new behavior: the program stops searching after a 100% complete NZB file has been found if best_nzb = true (Thanks @[wilriker](https://github.com/wilriker)). This makes perfectly sense because the first NZB who was found to be 100% complete would be used anyway also if all further search engines were searched as well.

#### v0.1.9

- fix for Basic Auth not working after code refactoring

#### v0.1.8

- fix for wrong category assignment [fixes https://github.com/Tensai75/nzb-monkey-go/issues/18]
- fix for the "not well-formed (invalid token)" error when the inner XML text contains special HTML characters
- fix for the wrong search interval and other problems when searching for first and last message number
- additional output of information during scanning (first/last found message number and message number scan range)
- addition of the time zone when displaying date and time
- minor changes

#### v0.1.7

- fix for panic upon connection errors and various problems with connection pool (Thanks @[wilriker](https://github.com/wilriker)) [fixes https://github.com/Tensai75/nzb-monkey-go/issues/14]
- minor code refactoring and clean-ups (Thanks @[wilriker](https://github.com/wilriker))
- addition of a GitHub Action for automatic builds for several architectures, including debian packages for linux and darwin builds (Thanks @[reloxx13](https://github.com/reloxx13))

#### v0.1.6

- possible bug fix for the occasional "too many connections" errors
- bug fix for the progress bar not progressing for further groups after first group was scanned
- improved indexing of message subjects (improved hashing of file names for better differentiation)

#### v0.1.5

- Linux version: the config file is moved to `~/.config/nzb-monkey-go.conf` for better compatibility with packed distribution (an existing config.txt file in the application directory will be automatically moved to the new location during the first execution)
- Linux version: if debug is enabled, the log file is now created as `/tmp/nzb-monkey-go.log` for better compatibility with packed distribution
- All versions: the `nzbsavepath` in the `[EXECUTE]` section of the config file must now be an absolute path or a relative path to the user's home directory
- All versions: default path for `nzbsavepath` in the `[EXECUTE]` section of the config file changed to `./Downloads/nzb`.
- some minor bug fixes and typo fixes (thanks @nzb-tuxxx)
- executables are now named `nzb-monkey-go(.exe)` (previously `nzbmonkey-go(.exe)`)

#### v0.1.4

- Fix: progress bar not updating when scanning for messages

#### v0.1.3

- Fix: in some circumstances when more the one group was specified, only the first group was searched
- The user is now informed if a NZB file is skipped due to incompleteness
- NZBLNKs are now checked whether several groups are specified within a single 'g' parameter (to account for malformed NZBLNKs, e.g. where groups are separated by a space or a comma)
- Addition of 'forward_hours' config parameter for direct search (to account for that unix timestamps sometimes are the start time of the upload and not the end time)
- Addition of 'debug' also as a config file parameter (if set to true the cmd line output will be saved to logfile.txt)
- Addition of 'first_group_only' config file parameter to search first group only during direct search (based on how messages are stored on news servers, the chance to get different results in different groups is virtually zero)

#### v0.1.2

- Fix: Move arguments and config functions to main() to avoid blocking of SIGINT
- Graceful handling of manual aborts

#### v0.1.1

- Fix: ignore case if checking for categories (THX @shyper)

#### v0.1.0

- New flag '--register' to force registering the NZBLNK

#### v0.1.0-rc1

- Make SSL check skip a configurable option

#### v0.1.0-beta4

- Fix panic on NNTP connection errors and empty connectionGuard channel if no connection was established.

#### v0.1.0-beta3

- directsearch: new configuration parameter "skip" (default true). If set to true directsearch is skipped if a valid NZB file was already found.
- Fix for the message scan getting stuck on errors.
- Fix for incorrect parsing of the configuration file for values containing a "#" character.
- Reduced default threshold for missing files and segments.

#### v0.1.0-beta2

- Waiting time before exiting the programme is now configurable
- directsearch: Change of the configurable time span for the search backwards from days to hours.

  If the parameter date is specified as Unix timestamp, the search starts from date minus the configured number of hours and goes up to date plus 1 hour (as buffer).
  If the parameter date is specified as DD.MM.YYYY, the search will cover the whole day plus the configured number of hours of the previous day.

- Bug fixes and elimination of race conditions

#### v0.1.0-beta1

- first public release
